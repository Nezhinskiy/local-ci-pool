package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/shuntman/shuntman/internal/runnermount"
)

const (
	// LabelInstance carries the pool instance ("main", or "probe-<owner>") on
	// every runner container; the start-up sweep and the exit watcher key on it.
	LabelInstance = "io.github.shuntman"
	// LabelRunner carries the runner name, so an exit maps back to its runner.
	LabelRunner = "io.github.shuntman.runner"
	// LabelProject carries the project's identity on every runner container.
	LabelProject = "io.github.shuntman.project"
	// LabelPark is "1" on a runner container launched parked, so a restarted
	// pool wakes it, and only it.
	LabelPark = "io.github.shuntman.park"

	entrypoint = runnermount.Target + "/entrypoint.sh"
	parkHook   = runnermount.Target + "/park.sh"
	homeDir    = "/tmp/home"
	shmSize    = 1 << 30
	// DefaultMemory is a job container's memory limit when its spec sets none.
	DefaultMemory = 4 << 30
	// pidsLimit caps a job's processes and threads, so a fork or thread bomb
	// stops in its own container and not at the VM's threads-max, where
	// every other job and Docker itself would fail with it.
	pidsLimit = 4096

	// iccOption turns off traffic between the containers of a bridge.
	iccOption = "com.docker.network.bridge.enable_icc"
	// mtuOption is a bridge's MTU.
	mtuOption = "com.docker.network.driver.mtu"

	// cleanupTimeout bounds removing a container that could not be started.
	cleanupTimeout = 30 * time.Second
	// stdinTimeout bounds writing the JIT configuration to the container.
	stdinTimeout = 30 * time.Second
)

// extraHosts point the host aliases at the container itself. On Docker Desktop
// (macOS, and its WSL backend) the names would lead to the host; on Docker
// Engine they do not exist, and the mapping keeps a job from resolving them
// through the host's DNS search domains. This is hygiene, not a control: it
// stops a tool that defaults to host.docker.internal, while a job still reaches
// the host at the gateway address in its routing table, the residual
// SECURITY.md states for each setup.
var extraHosts = []string{"host.docker.internal:127.0.0.1", "gateway.docker.internal:127.0.0.1"}

// Docker is the part of the Docker API this package uses. *client.Client
// satisfies it.
type Docker interface {
	NetworkInspect(ctx context.Context, networkID string, options client.NetworkInspectOptions) (client.NetworkInspectResult, error)
	NetworkCreate(ctx context.Context, name string, options client.NetworkCreateOptions) (client.NetworkCreateResult, error)
	ContainerCreate(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error)
	ContainerAttach(ctx context.Context, containerID string, options client.ContainerAttachOptions) (client.ContainerAttachResult, error)
	ContainerStart(ctx context.Context, containerID string, options client.ContainerStartOptions) (client.ContainerStartResult, error)
	ContainerRemove(ctx context.Context, containerID string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	Events(ctx context.Context, options client.EventsListOptions) client.EventsResult
}

// ContainerRemover is the part of Docker a Scaler needs to reap runners.
type ContainerRemover interface {
	ContainerRemove(ctx context.Context, containerID string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
}

// ContainerSpec is one runner container. Name is both the runner name and the
// container name; Mount is the runner tree (runnermount.Mount.Spec); User is
// the user the preflight found, never root (image.Preflight). Project is the
// project's identity.
type ContainerSpec struct {
	Image, User, Name, Instance string
	Project                     string
	Mount                       mount.Mount
	JIT                         string
	// CPUs caps the CPUs the container may use (a CFS quota, not a cpuset), so a job that sizes its
	// workers by os.availableParallelism, which follows the quota, takes its share and not the whole VM;
	// nproc and os.cpus() still see every CPU of the VM. 0 sets no cap.
	CPUs int
	// Memory is the container's memory limit in bytes, the tmpfs HOME included; 0 is DefaultMemory.
	Memory int64
	// Park: the runner waits before its job's first step until woken
	// (ContainerWaker), labelled LabelPark.
	Park bool
}

// NetworkName is the bridge network the runners of an instance join.
func NetworkName(instance string) string { return "shuntman-" + instance }

// networkMu keeps two starts from creating the network at once.
var networkMu sync.Mutex

// EnsureNetwork makes sure the instance's network exists: a bridge with
// outbound traffic, where containers cannot reach each other, so a job cannot
// reach a service that a concurrent job, of its own project or another, has
// open. A network of that name with other settings is refused, not used. The
// network takes the default bridge's MTU, which is where Docker applies a
// daemon-wide mtu; a new network would otherwise get 1500.
//
// The network outlives the pool: the runners a previous run left running are
// on it, and it is reused on the next start.
func EnsureNetwork(ctx context.Context, d Docker, instance string) error {
	name := NetworkName(instance)
	networkMu.Lock()
	defer networkMu.Unlock()
	got, err := d.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	switch {
	case err == nil:
		return checkNetwork(name, got.Network.Network)
	case !cerrdefs.IsNotFound(err):
		return fmt.Errorf("inspecting network %s: %w", name, err)
	}
	options := map[string]string{iccOption: "false"}
	if bridge, err := d.NetworkInspect(ctx, "bridge", client.NetworkInspectOptions{}); err == nil {
		if mtu := bridge.Network.Options[mtuOption]; mtu != "" {
			options[mtuOption] = mtu
		}
	}
	_, err = d.NetworkCreate(ctx, name, client.NetworkCreateOptions{
		Driver:  "bridge",
		Options: options,
		Labels:  map[string]string{LabelInstance: instance},
	})
	if cerrdefs.IsConflict(err) {
		// Another process created it since the inspect.
		got, ierr := d.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
		if ierr != nil {
			return fmt.Errorf("creating network %s: %w; inspecting it then: %w", name, err, ierr)
		}
		return checkNetwork(name, got.Network.Network)
	}
	if err != nil {
		return fmt.Errorf("creating network %s: %w", name, err)
	}
	return nil
}

// checkNetwork accepts the instance's network only as EnsureNetwork creates it.
func checkNetwork(name string, n network.Network) error {
	if n.Driver != "bridge" || n.Internal || n.Options[iccOption] != "false" {
		return fmt.Errorf("network %s exists with other settings (driver %s, internal %v, %s=%q); remove it with docker network rm %s", name, n.Driver, n.Internal, iccOption, n.Options[iccOption], name)
	}
	return nil
}

func (s ContainerSpec) validate() error {
	switch {
	case s.Name == "":
		return errors.New("a runner container needs a name")
	case s.Instance == "":
		return errors.New("a runner container needs an instance")
	case s.Project == "":
		return errors.New("a runner container needs a project")
	case s.Image == "":
		return errors.New("a runner container needs an image")
	case s.User == "":
		return errors.New("a runner container needs a user")
	case s.JIT == "":
		return errors.New("a runner container needs a JIT configuration")
	case strings.ContainsAny(s.JIT, "\r\n"):
		return errors.New("the JIT configuration must be one line")
	}
	m := s.Mount
	if m.Type != mount.TypeImage || !m.ReadOnly || m.Target != runnermount.Target || strings.Contains(m.Source, "docker.sock") {
		return fmt.Errorf("the runner mount must be a read-only image mount at %s, got %s %q at %q (read-only %v)", runnermount.Target, m.Type, m.Source, m.Target, m.ReadOnly)
	}
	return nil
}

// StartRunner creates and starts one runner container and hands it the JIT
// configuration on stdin, the only place the configuration ever goes. The
// container mounts the runner tree and nothing else, joins the instance's
// network (EnsureNetwork), and removes itself when it exits. A container that
// was created but could not be started is removed before the error is
// returned.
func StartRunner(ctx context.Context, d Docker, s ContainerSpec) (id string, err error) {
	if err := s.validate(); err != nil {
		return "", err
	}
	if err := EnsureNetwork(ctx, d, s.Instance); err != nil {
		return "", fmt.Errorf("runner %s: %w", s.Name, err)
	}
	labels := map[string]string{LabelInstance: s.Instance, LabelRunner: s.Name, LabelProject: s.Project}
	stdin := s.JIT + "\n"
	if s.Park {
		labels[LabelPark], stdin = "1", stdin+"park\n"
	}
	init := true
	pids := int64(pidsLimit)
	created, err := d.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: s.Name,
		Config: &container.Config{
			Image:       s.Image,
			User:        s.User,
			Entrypoint:  []string{entrypoint},
			Env:         []string{"HOME=" + homeDir},
			OpenStdin:   true,
			StdinOnce:   true,
			AttachStdin: true,
			Labels:      labels,
		},
		HostConfig: &container.HostConfig{
			Init:        &init,
			ShmSize:     shmSize,
			NetworkMode: container.NetworkMode(NetworkName(s.Instance)),
			Resources: container.Resources{
				Memory:    cmp.Or(s.Memory, DefaultMemory),
				PidsLimit: &pids,
				NanoCPUs:  int64(s.CPUs) * 1e9,
			},
			AutoRemove: true,
			Mounts:     []mount.Mount{s.Mount},
			// Docker mounts a tmpfs noexec unless told otherwise, and tools
			// unpack and run binaries under HOME.
			Tmpfs:      map[string]string{homeDir: "exec"},
			ExtraHosts: extraHosts,
		},
	})
	if err != nil {
		return "", fmt.Errorf("creating runner %s: %w", s.Name, err)
	}
	cid := created.ID
	defer func() {
		if err == nil {
			return
		}
		rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if rmErr := RemoveContainer(rmCtx, d, cid); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("removing the unstarted container: %w", rmErr))
		}
	}()

	// Attach before the start, so the entrypoint's read finds the stream.
	attached, err := d.ContainerAttach(ctx, cid, client.ContainerAttachOptions{Stream: true, Stdin: true})
	if err != nil {
		return "", fmt.Errorf("attaching to runner %s: %w", s.Name, err)
	}
	defer attached.Close()
	if _, err := d.ContainerStart(ctx, cid, client.ContainerStartOptions{}); err != nil {
		return "", fmt.Errorf("starting runner %s: %w", s.Name, err)
	}
	if err := writeStdin(attached.HijackedResponse, stdin); err != nil {
		return "", fmt.Errorf("handing runner %s its configuration: %w", s.Name, err)
	}
	return cid, nil
}

// writeStdin writes the lines and closes the container's stdin.
func writeStdin(h client.HijackedResponse, lines string) error {
	_ = h.Conn.SetWriteDeadline(time.Now().Add(stdinTimeout))
	if _, err := h.Conn.Write([]byte(lines)); err != nil {
		return err
	}
	return h.CloseWrite()
}

// RemoveContainer force-removes a runner container by name or id. It removes
// the container only; the runner's GitHub registration is the Registry's. A
// container that no longer exists counts as removed, and so does one Docker is
// already removing: an exited AutoRemove container answers a remove with a
// conflict while its own removal runs.
func RemoveContainer(ctx context.Context, d ContainerRemover, nameOrID string) error {
	if nameOrID == "" {
		return errors.New("removing a runner container needs a name")
	}
	_, err := d.ContainerRemove(ctx, nameOrID, client.ContainerRemoveOptions{Force: true})
	switch {
	case err == nil, cerrdefs.IsNotFound(err):
		return nil
	// Measured on Docker Desktop 4.92.0 (Engine 29.8.0, API 1.56): "removal of
	// container <name> is already in progress", a 409. If a later daemon words
	// it differently, the remove fails and the scaler retries on its next call,
	// when the container is gone and the remove reports not found.
	case cerrdefs.IsConflict(err) && strings.Contains(err.Error(), "already in progress"):
		return nil
	}
	return fmt.Errorf("removing runner container %s: %w", nameOrID, err)
}

// Execer is the part of the Docker API a wake uses. *client.Client satisfies
// it.
type Execer interface {
	ExecCreate(ctx context.Context, containerID string, options client.ExecCreateOptions) (client.ExecCreateResult, error)
	ExecStart(ctx context.Context, execID string, options client.ExecStartOptions) (client.ExecStartResult, error)
	ExecInspect(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error)
}

// ContainerWaker wakes a parked runner container: it runs park.sh --wake from
// the read-only mount in it, as the container's user, detached, so no output
// is read, and then reads the exit status alone.
type ContainerWaker struct{ Docker Execer }

// Wake implements Waker.
func (w ContainerWaker) Wake(ctx context.Context, name string) error {
	ex, err := w.Docker.ExecCreate(ctx, name, client.ExecCreateOptions{Cmd: []string{parkHook, "--wake"}, Env: []string{"HOME=" + homeDir}})
	if err != nil {
		return err
	}
	if _, err := w.Docker.ExecStart(ctx, ex.ID, client.ExecStartOptions{Detach: true}); err != nil {
		return err
	}
	for {
		r, err := w.Docker.ExecInspect(ctx, ex.ID, client.ExecInspectOptions{})
		switch {
		case err != nil:
			return err
		case !r.Running && r.ExitCode != 0:
			return fmt.Errorf("park.sh --wake exited %d", r.ExitCode)
		case !r.Running:
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

var _ Docker = (*client.Client)(nil)
