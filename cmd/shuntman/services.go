package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/moby/moby/client"

	"github.com/shuntman/shuntman/internal/config"
	"github.com/shuntman/shuntman/internal/ghauth"
	"github.com/shuntman/shuntman/internal/github"
	"github.com/shuntman/shuntman/internal/health"
	"github.com/shuntman/shuntman/internal/machine"
	"github.com/shuntman/shuntman/internal/mirror"
	"github.com/shuntman/shuntman/internal/supervisor"
	"github.com/shuntman/shuntman/internal/vm"
)

// realServices wires the pool to Docker, GitHub and this machine. Nothing here
// talks to either of them yet: the clients connect when first used.
func realServices() services {
	return services{
		newPool:      newRealPool,
		newForgetter: newRealForgetter,
		localName:    machine.LocalName,
		startDeps:    func() (supervisor.Deps, error) { return startDeps(false) },
		fetchHealth:  fetchHealth,
		goos:         runtime.GOOS,
		now:          time.Now,
	}
}

// startDeps are what the pool's start-up check reads (CheckStart): the host
// and Docker, found as newDockerClient does with env.
func startDeps(env bool) (supervisor.Deps, error) {
	host, err := machine.HostOf(runtime.GOOS)
	if err != nil {
		return supervisor.Deps{}, err
	}
	docker, err := newDockerClient(env)
	if err != nil {
		return supervisor.Deps{}, fmt.Errorf("creating the Docker client: %w", err)
	}
	return supervisor.Deps{Host: host, Docker: docker}, nil
}

func newRealPool(cfg supervisor.Config, log *slog.Logger) (pool, varWriter, error) {
	deps, err := startDeps(true)
	if err != nil {
		return nil, nil, err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, nil, fmt.Errorf("finding the cache directory: %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil, fmt.Errorf("finding the home directory: %w", err)
	}
	self, err := os.Executable()
	if err != nil {
		return nil, nil, fmt.Errorf("finding the pool's executable: %w", err)
	}
	tok := ghauth.NewSource(nil)
	gh := github.New(tok, "")
	var sup *supervisor.Supervisor
	deps.GitHub, deps.Token, deps.Clients, deps.Log = gh, tok, supervisor.NewClientFactory(""), log
	// The mirrors are derived state: deleting them costs a fetch. git
	// authenticates with the token the pool already holds: a `gh` per git call
	// reads the keychain each time, which a loaded Mac can make time out.
	deps.Mirror = mirror.Mirror{Root: filepath.Join(cache, "shuntman", "mirror"), Token: tok.Token}
	deps.Serve = health.Serve(func() supervisor.Snapshot { return sup.Snapshot() }, supportDir(), log)
	// The settings file at its default path, read at start and on every
	// watchdog tick.
	deps.Settings = config.NewFile(nil, log).Load
	// The host's memory, which bounds a job's memory share; none on WSL.
	deps.HostMem = machine.HostMemory(deps.Host)
	deps.VM, deps.StateDir = vmBackend(deps.Host, home), supportDir()
	// A docker VM waits for the installed coreslot to admit its room, asked
	// through `shuntman hold`; without coreslot it starts at once.
	deps.Coreslot, deps.Self = findCoreslot(home), self
	sup = supervisor.New(cfg, deps)
	return sup, gh, nil
}

// vmBackend runs the docker class's VMs (docs/docker-class.md): [docker] vms
// at a time, one unless set; below MinFreeGiB of free disk where Lima keeps
// them none. A Mac needs only Lima; Linux and WSL2 also need /dev/kvm for
// Lima's QEMU VMs, so the class is not served without it.
func vmBackend(host machine.Host, home string) *vm.Backend {
	if host != machine.Darwin && !kvmAvailable() {
		return nil
	}
	return &vm.Backend{
		Lima: vm.Exec{}, CPUs: 4, MemoryGiB: 6, DiskGiB: 30, MinFreeGiB: 15,
		FreeGiB: vm.FreeGiBAt(vm.Home(home)),
	}
}

// kvmAvailable reports whether this host can give Lima a KVM accelerator:
// /dev/kvm exists and this user can open it read-write. It is false on a Mac,
// where Lima uses vz instead, and on Linux or WSL2 without nested
// virtualisation.
func kvmAvailable() bool { return kvmAt("/dev/kvm") }

func kvmAt(path string) bool {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// findCoreslot is the installed coreslot, "" when there is none: the first
// executable coreslot in ~/.local/bin, /opt/homebrew/bin and /usr/local/bin,
// then on PATH, which under launchd holds few directories. The pool runs the
// installed one and carries no copy of its protocol.
func findCoreslot(home string) string {
	for _, dir := range []string{filepath.Join(home, ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin"} {
		path := filepath.Join(dir, "coreslot")
		if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return path
		}
	}
	path, err := exec.LookPath("coreslot")
	if err != nil {
		return ""
	}
	return path
}

func newRealForgetter() (forgetter, error) {
	gh := github.New(ghauth.NewSource(nil), "")
	return forgetter{source: gh, deleter: gh, vars: gh}, nil
}

// newDockerClient connects to DOCKER_HOST, else to the first socket of
// knownSockets that exists: under launchd DOCKER_HOST is unset, and the socket
// of Docker Desktop, OrbStack or Colima may be reachable only at a path under
// the home directory. Without env it reads no DOCKER_ variable, as the pool
// under launchd or systemd, which is given none, finds Docker.
func newDockerClient(env bool) (*client.Client, error) {
	var opts []client.Opt
	getenv := func(string) string { return "" }
	if env {
		opts, getenv = append(opts, client.FromEnv), os.Getenv
	}
	if home, err := os.UserHomeDir(); err == nil {
		if h := dockerHost(getenv, knownSockets(home)); h != "" {
			opts = append(opts, client.WithHost(h))
		}
	}
	return client.New(opts...)
}

// supportDir is the pool's directory, where the installer puts the binary and
// the pool its health token; "" when it is unknown.
func supportDir() string {
	return supportDirOn(runtime.GOOS)
}

// supportDirOn is the directory under Application Support on a Mac, and
// ~/.local/share/shuntman elsewhere, pinned to HOME rather than
// XDG_DATA_HOME: the service is given no XDG variables, and shuntman status run
// from a shell that sets one must find the token the service wrote.
func supportDirOn(goos string) string {
	if goos == "darwin" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return ""
		}
		return filepath.Join(dir, "shuntman")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "shuntman")
}

// fetchHealth is GET http://<addr>/healthz, with the pool's health token when
// it can be read, for the body with the full reasons. A 503 is an answer, with
// the body that says why; only a pool that does not answer is an error.
func fetchHealth(ctx context.Context, addr string) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/healthz", nil)
	if err != nil {
		return 0, nil, err
	}
	if dir := supportDir(); dir != "" {
		if token := health.ReadToken(dir, addr); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	// A redirect is an answer, not something to follow: the address was
	// checked to be loopback, and wherever it sends us was not.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, body, nil
}
