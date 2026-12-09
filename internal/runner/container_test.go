package runner

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

const testJIT = "eyJzZWNyZXQiOiJqaXQtY29uZmlnIn0="

func testSpec() ContainerSpec {
	return ContainerSpec{
		Image:    "local-ci/alpha:0123456789ab",
		User:     "1001",
		Name:     "local-ci-alpha-1",
		Instance: "main",
		Project:  "alpha",
		Mount:    mount.Mount{Type: mount.TypeImage, Source: "local-ci-pool/runner:2.338.0", Target: "/opt/local-ci", ReadOnly: true},
		JIT:      testJIT,
		CPUs:     3,
	}
}

func TestStartRunnerContract(t *testing.T) {
	d := newFakeDocker()
	s := testSpec()
	id, err := StartRunner(context.Background(), d, s)
	if err != nil {
		t.Fatal(err)
	}
	if id != "id-1" {
		t.Fatalf("id %q, want the created container's id", id)
	}
	if got := d.callLog(); !slices.Equal(got, []string{"network-inspect:local-ci-pool-main", "network-inspect:bridge", "network-create", "create", "attach", "start"}) {
		t.Fatalf("calls %v, want the network ensured, then create, attach, start", got)
	}
	if len(d.creates) != 1 {
		t.Fatalf("%d creates, want 1", len(d.creates))
	}
	o := d.creates[0]
	c, hc := o.Config, o.HostConfig
	if c == nil || hc == nil {
		t.Fatal("create without a config or a host config")
	}

	if o.Name != s.Name || c.Image != s.Image || c.User != s.User {
		t.Fatalf("name %q image %q user %q", o.Name, c.Image, c.User)
	}
	if !slices.Equal(c.Env, []string{"HOME=/tmp/home"}) {
		t.Fatalf("Env %q, want only HOME", c.Env)
	}
	if !slices.Equal(c.Entrypoint, []string{"/opt/local-ci/entrypoint.sh"}) {
		t.Fatalf("Entrypoint %q", c.Entrypoint)
	}
	if len(c.Cmd) != 0 {
		t.Fatalf("Cmd %q, want empty", c.Cmd)
	}
	for _, arg := range slices.Concat(c.Cmd, c.Entrypoint, c.Env) {
		if strings.Contains(arg, s.JIT) {
			t.Fatalf("the JIT configuration is in the command line or environment: %q", arg)
		}
	}
	if !c.OpenStdin || !c.StdinOnce || !c.AttachStdin || c.Tty {
		t.Fatalf("stdin: open %v once %v attach %v tty %v", c.OpenStdin, c.StdinOnce, c.AttachStdin, c.Tty)
	}

	if len(hc.Mounts) != 1 || hc.Mounts[0] != s.Mount || !hc.Mounts[0].ReadOnly {
		t.Fatalf("Mounts %+v, want exactly the read-only runner mount", hc.Mounts)
	}
	if len(hc.Binds) != 0 || len(hc.VolumesFrom) != 0 || len(c.Volumes) != 0 {
		t.Fatalf("Binds %q VolumesFrom %q Volumes %v, want none", hc.Binds, hc.VolumesFrom, c.Volumes)
	}
	if want := map[string]string{"/tmp/home": "exec"}; !maps.Equal(hc.Tmpfs, want) {
		t.Fatalf("Tmpfs %v, want %v", hc.Tmpfs, want)
	}
	if hc.Init == nil || !*hc.Init {
		t.Fatal("Init is not set")
	}
	if hc.ShmSize != 1<<30 || hc.Memory != 4<<30 || !hc.AutoRemove {
		t.Fatalf("ShmSize %d Memory %d AutoRemove %v", hc.ShmSize, hc.Memory, hc.AutoRemove)
	}
	if hc.Privileged || len(hc.CapAdd) != 0 || len(hc.Devices) != 0 || hc.NetworkMode.IsHost() || hc.PidMode.IsHost() {
		t.Fatalf("the container is not confined: %+v", hc)
	}
	// Every runner of the instance joins its own bridge, where containers
	// cannot reach each other (L1 of the security review).
	if hc.NetworkMode != "local-ci-pool-main" {
		t.Fatalf("NetworkMode %q, want the instance's network", hc.NetworkMode)
	}
	if hc.PidsLimit == nil || *hc.PidsLimit != 4096 {
		t.Fatalf("PidsLimit %v, want 4096", hc.PidsLimit)
	}
	// The spec's CPUs, as a quota: a job sizes its workers to its share, not to the whole VM.
	if hc.NanoCPUs != 3_000_000_000 || hc.CPUQuota != 0 || hc.CpusetCpus != "" {
		t.Fatalf("NanoCPUs %d, CPUQuota %d, CpusetCpus %q, want the spec's 3 CPUs", hc.NanoCPUs, hc.CPUQuota, hc.CpusetCpus)
	}
	if want := []string{"host.docker.internal:127.0.0.1", "gateway.docker.internal:127.0.0.1"}; !slices.Equal(hc.ExtraHosts, want) {
		t.Fatalf("ExtraHosts %q, want %q", hc.ExtraHosts, want)
	}
	if want := map[string]string{"local-ci-pool": "main", "local-ci-pool.runner": s.Name, "local-ci-pool.project": "alpha"}; !maps.Equal(c.Labels, want) {
		t.Fatalf("Labels %v, want %v", c.Labels, want)
	}
	if want := []string{"HOME=/tmp/home"}; !slices.Equal(c.Env, want) {
		t.Fatalf("Env %q, want %q", c.Env, want)
	}

	raw, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "docker.sock") {
		t.Fatalf("the create call mentions docker.sock: %s", raw)
	}
	if strings.Contains(string(raw), s.JIT) {
		t.Fatalf("the JIT configuration is in the create call: %s", raw)
	}

	if got := d.stdinOf(t, id); got != s.JIT+"\n" {
		t.Fatalf("stdin %q, want the JIT and a newline", got)
	}
}

func TestStartRunnerRemovesTheContainerWhenItCannotStart(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(*fakeDocker)
		calls []string
	}{
		{"attach", func(d *fakeDocker) { d.attachErr = errors.New("attach refused") }, []string{"network-inspect:local-ci-pool-main", "network-inspect:bridge", "network-create", "create", "attach", "remove"}},
		{"start", func(d *fakeDocker) { d.startErr = errors.New("start refused") }, []string{"network-inspect:local-ci-pool-main", "network-inspect:bridge", "network-create", "create", "attach", "start", "remove"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := newFakeDocker()
			c.setup(d)
			if _, err := StartRunner(context.Background(), d, testSpec()); err == nil {
				t.Fatal("StartRunner reported success")
			}
			if got := d.callLog(); !slices.Equal(got, c.calls) {
				t.Fatalf("calls %v, want %v", got, c.calls)
			}
			if got := d.removed(); !slices.Equal(got, []string{"id-1"}) {
				t.Fatalf("removed %v, want a forced remove of id-1", got)
			}
		})
	}
}

func TestStartRunnerCreatesTheNetworkOnce(t *testing.T) {
	d := newFakeDocker()
	for range 2 {
		if _, err := StartRunner(context.Background(), d, testSpec()); err != nil {
			t.Fatal(err)
		}
	}
	if len(d.networkCreates) != 1 {
		t.Fatalf("%d network creates, want 1", len(d.networkCreates))
	}
	o := d.networkCreates[0]
	if o.Driver != "bridge" || o.Internal || o.Options["com.docker.network.bridge.enable_icc"] != "false" {
		t.Fatalf("network %+v, want a bridge with outbound traffic and no traffic between containers", o)
	}
	if o.Labels["local-ci-pool"] != "main" {
		t.Fatalf("network labels %v, want the instance", o.Labels)
	}
}

// The network takes the default bridge's MTU, where Docker puts a
// daemon-wide mtu; without one it sets none.
func TestStartRunnerNetworkTakesTheBridgeMTU(t *testing.T) {
	d := newFakeDocker()
	d.networks = map[string]network.Inspect{"bridge": {Network: network.Network{Driver: "bridge", Options: map[string]string{"com.docker.network.driver.mtu": "1400"}}}}
	if _, err := StartRunner(context.Background(), d, testSpec()); err != nil {
		t.Fatal(err)
	}
	if got := d.networkCreates[0].Options["com.docker.network.driver.mtu"]; got != "1400" {
		t.Fatalf("mtu %q, want the bridge's 1400", got)
	}
	d = newFakeDocker()
	if _, err := StartRunner(context.Background(), d, testSpec()); err != nil {
		t.Fatal(err)
	}
	if got, ok := d.networkCreates[0].Options["com.docker.network.driver.mtu"]; ok {
		t.Fatalf("mtu %q without a bridge to take it from", got)
	}
}

// Another process creating the network between the inspect and the create is
// not a failure: the network it made is inspected and checked like any.
func TestStartRunnerNetworkCreatedElsewhereMeanwhile(t *testing.T) {
	for name, c := range map[string]struct {
		made    network.Network
		wantErr bool
	}{
		"as the pool makes it": {network.Network{Driver: "bridge", Options: map[string]string{"com.docker.network.bridge.enable_icc": "false"}}, false},
		"with icc on":          {network.Network{Driver: "bridge", Options: map[string]string{}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			d := newFakeDocker()
			d.networkCreateHook = func(n string) error {
				d.networks = map[string]network.Inspect{n: {Network: c.made}}
				return cerrdefs.ErrConflict.WithMessage("network with name " + n + " already exists")
			}
			_, err := StartRunner(context.Background(), d, testSpec())
			if (err != nil) != c.wantErr {
				t.Fatalf("StartRunner: %v, want an error %v", err, c.wantErr)
			}
			if !c.wantErr && !slices.Contains(d.callLog(), "start") {
				t.Fatalf("calls %v, want the runner started", d.callLog())
			}
			if c.wantErr && slices.Contains(d.callLog(), "create") {
				t.Fatalf("calls %v, want no container", d.callLog())
			}
		})
	}
}

// A network of that name that lets containers talk to each other, or has no
// way out, is not used.
func TestStartRunnerRefusesAForeignNetwork(t *testing.T) {
	for name, n := range map[string]network.Network{
		"icc on":   {Driver: "bridge", Options: map[string]string{}},
		"internal": {Driver: "bridge", Internal: true, Options: map[string]string{"com.docker.network.bridge.enable_icc": "false"}},
		"overlay":  {Driver: "overlay", Options: map[string]string{"com.docker.network.bridge.enable_icc": "false"}},
	} {
		t.Run(name, func(t *testing.T) {
			d := newFakeDocker()
			d.networks = map[string]network.Inspect{"local-ci-pool-main": {Network: n}}
			_, err := StartRunner(context.Background(), d, testSpec())
			if err == nil || !strings.Contains(err.Error(), "local-ci-pool-main") {
				t.Fatalf("StartRunner on a %s network: %v", name, err)
			}
			if slices.Contains(d.callLog(), "create") {
				t.Fatalf("a container was created: %v", d.callLog())
			}
		})
	}
}

func TestStartRunnerNetworkInspectFailure(t *testing.T) {
	d := newFakeDocker()
	d.networkErr = errors.New("daemon gone")
	if _, err := StartRunner(context.Background(), d, testSpec()); err == nil || !strings.Contains(err.Error(), "daemon gone") {
		t.Fatalf("got %v", err)
	}
	if slices.Contains(d.callLog(), "create") {
		t.Fatalf("a container was created: %v", d.callLog())
	}
}

func TestStartRunnerRefusesABadSpec(t *testing.T) {
	for name, mutate := range map[string]func(*ContainerSpec){
		"no name":            func(s *ContainerSpec) { s.Name = "" },
		"no instance":        func(s *ContainerSpec) { s.Instance = "" },
		"no project":         func(s *ContainerSpec) { s.Project = "" },
		"no image":           func(s *ContainerSpec) { s.Image = "" },
		"no user":            func(s *ContainerSpec) { s.User = "" },
		"no jit":             func(s *ContainerSpec) { s.JIT = "" },
		"multi-line jit":     func(s *ContainerSpec) { s.JIT = "a\nb" },
		"writable mount":     func(s *ContainerSpec) { s.Mount.ReadOnly = false },
		"mount elsewhere":    func(s *ContainerSpec) { s.Mount.Target = "/opt" },
		"docker socket":      func(s *ContainerSpec) { s.Mount.Source = "/var/run/docker.sock" },
		"bind of a host dir": func(s *ContainerSpec) { s.Mount.Type = mount.TypeBind },
	} {
		t.Run(name, func(t *testing.T) {
			d := newFakeDocker()
			s := testSpec()
			mutate(&s)
			if _, err := StartRunner(context.Background(), d, s); err == nil {
				t.Fatal("StartRunner accepted the spec")
			}
			if len(d.callLog()) != 0 {
				t.Fatalf("Docker was called: %v", d.callLog())
			}
		})
	}
}

// A parked runner gets the park line after its JIT and LabelPark; its
// config is otherwise the same.
func TestStartRunnerParked(t *testing.T) {
	d := newFakeDocker()
	s := testSpec()
	s.Park = true
	id, err := StartRunner(context.Background(), d, s)
	if err != nil {
		t.Fatal(err)
	}
	if got := d.stdinOf(t, id); got != s.JIT+"\npark\n" {
		t.Fatalf("stdin %q, want the JIT, then park", got)
	}
	if l := d.creates[0].Config.Labels; l[LabelPark] != "1" || len(l) != 4 {
		t.Fatalf("labels %v, want LabelPark beside the three", l)
	}
}

// fakeExec is the Docker exec API as a wake uses it.
type fakeExec struct {
	create client.ExecCreateOptions
	exit   int
}

func (f *fakeExec) ExecCreate(_ context.Context, _ string, o client.ExecCreateOptions) (client.ExecCreateResult, error) {
	f.create = o
	return client.ExecCreateResult{ID: "e1"}, nil
}

func (f *fakeExec) ExecStart(_ context.Context, _ string, o client.ExecStartOptions) (client.ExecStartResult, error) {
	if !o.Detach {
		return client.ExecStartResult{}, errors.New("attached")
	}
	return client.ExecStartResult{}, nil
}

func (f *fakeExec) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	return client.ExecInspectResult{ExitCode: f.exit}, nil
}

// The wake runs the read-only mount's park.sh --wake with the runner's HOME;
// a non-zero exit is an error.
func TestContainerWakerRunsParkWake(t *testing.T) {
	f := &fakeExec{}
	if err := (ContainerWaker{f}).Wake(context.Background(), "local-ci-alpha-1"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.create.Cmd, []string{"/opt/local-ci/park.sh", "--wake"}) || !slices.Equal(f.create.Env, []string{"HOME=/tmp/home"}) || f.create.AttachStdout || f.create.User != "" {
		t.Fatalf("exec %+v", f.create)
	}
	f.exit = 1
	if err := (ContainerWaker{f}).Wake(context.Background(), "local-ci-alpha-1"); err == nil {
		t.Fatal("no error for exit 1")
	}
}
