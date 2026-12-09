//go:build docker

package runner_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/Nezhinskiy/local-ci-pool/internal/runner"
)

// TestRealHostReachability measures what a job on the pool's network reaches
// of a Linux host running rootful Docker Engine, as SECURITY.md states it:
//
//   - the bridge's route_localnet is 0, so the kernel drops packets for 127/8
//     that arrive on it and the host's loopback services are out of a job's
//     reach. Docker sets it to 1 only with userland-proxy=false; a daemon
//     configured so turns this check red;
//   - a host service bound to 0.0.0.0 is reachable at the network's gateway.
//     That is the residual SECURITY.md documents, not one the pool prevents; a
//     host firewall that drops input from the bridge turns this check red.
//
// Docker Desktop runs the daemon in a VM, so neither holds for it.
func TestRealHostReachability(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("these are the residuals of Docker Engine on a Linux host; Docker Desktop's daemon runs in a VM")
	}
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if _, err := cli.ImageInspect(ctx, pythonAlpine); err != nil {
		t.Skipf("%s is not pulled here: %v", pythonAlpine, err)
	}

	instance := "probe-reach-" + time.Now().Format("150405000")
	if err := runner.EnsureNetwork(ctx, cli, instance); err != nil {
		t.Fatal(err)
	}
	name := runner.NetworkName(instance)
	var started []string
	defer func() {
		bg := context.WithoutCancel(ctx)
		for _, id := range started {
			_, _ = cli.ContainerRemove(bg, id, client.ContainerRemoveOptions{Force: true})
		}
		if _, err := cli.NetworkRemove(bg, name, client.NetworkRemoveOptions{}); err != nil {
			t.Errorf("removing the test network: %v", err)
		}
	}()
	made, err := cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Docker names a user-defined bridge br-<the first 12 hex digits of its id>.
	bridge := "br-" + made.Network.ID[:12]
	b, err := os.ReadFile("/proc/sys/net/ipv4/conf/" + bridge + "/route_localnet")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(b)); got != "0" {
		t.Errorf("%s route_localnet = %s, want 0: jobs on it may reach the host's loopback services", bridge, got)
	}

	var gateway string
	for _, c := range made.Network.IPAM.Config {
		if c.Gateway.Is4() {
			gateway = c.Gateway.String()
		}
	}
	if gateway == "" {
		t.Fatalf("network %s has no IPv4 gateway: %+v", name, made.Network.IPAM.Config)
	}
	ln, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port

	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image: pythonAlpine, User: "1001", Labels: map[string]string{runner.LabelInstance: instance},
			Cmd: []string{"python3", "-c", fmt.Sprintf("import socket; socket.create_connection((%q, %d), timeout=5)", gateway, port)},
		},
		HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(name)},
	})
	if err != nil {
		t.Fatal(err)
	}
	started = append(started, created.ID)
	if _, err := cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	w := cli.ContainerWait(ctx, created.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case res := <-w.Result:
		if res.StatusCode != 0 {
			t.Errorf("a job could not reach a host listener on 0.0.0.0:%d at the gateway %s (exit %d); SECURITY.md says it can", port, gateway, res.StatusCode)
		}
	case err := <-w.Error:
		t.Fatal(err)
	}
}
