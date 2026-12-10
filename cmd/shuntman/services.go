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

	"github.com/Nezhinskiy/local-ci-pool/internal/admit"
	"github.com/Nezhinskiy/local-ci-pool/internal/config"
	"github.com/Nezhinskiy/local-ci-pool/internal/ghauth"
	"github.com/Nezhinskiy/local-ci-pool/internal/github"
	"github.com/Nezhinskiy/local-ci-pool/internal/health"
	"github.com/Nezhinskiy/local-ci-pool/internal/machine"
	"github.com/Nezhinskiy/local-ci-pool/internal/mirror"
	"github.com/Nezhinskiy/local-ci-pool/internal/supervisor"
	"github.com/Nezhinskiy/local-ci-pool/internal/vm"
)

// realServices wires the pool to Docker, GitHub and this machine. Nothing here
// talks to either of them yet: the clients connect when first used.
func realServices() services {
	return services{
		newPool:      newRealPool,
		newForgetter: newRealForgetter,
		fetchHealth:  fetchHealth,
		goos:         runtime.GOOS,
		now:          time.Now,
	}
}

func newRealPool(cfg supervisor.Config, log *slog.Logger) (pool, varWriter, error) {
	host, err := machine.HostOf(runtime.GOOS)
	if err != nil {
		return nil, nil, err
	}
	docker, err := newDockerClient()
	if err != nil {
		return nil, nil, fmt.Errorf("creating the Docker client: %w", err)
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
	settings := config.NewFile(nil, log)
	tok := ghauth.NewSource(nil)
	gh := github.New(tok, "")
	var sup *supervisor.Supervisor
	sup = supervisor.New(cfg, supervisor.Deps{
		Docker:  docker,
		GitHub:  gh,
		Token:   tok,
		Clients: supervisor.NewClientFactory(""),
		// The mirrors are derived state: deleting them costs a fetch.
		// git authenticates with the token the pool already holds: a `gh`
		// per git call reads the keychain each time, which a loaded Mac can
		// make time out.
		Mirror: mirror.Mirror{Root: filepath.Join(cache, "local-ci-pool", "mirror"), Token: tok.Token},
		Log:    log,
		Host:   host,
		Serve:  health.Serve(func() supervisor.Snapshot { return sup.Snapshot() }, supportDir(), log),
		// The settings file at its default path, read at start and on every
		// watchdog tick.
		Settings: func() (supervisor.Settings, bool) {
			s, invalid := settings.Load()
			return supervisor.Settings{JobsMax: s.JobsMax, DockerVMs: s.DockerVMs}, invalid
		},
		// The host's memory, which bounds a job's memory share; none on WSL.
		HostMem:  machine.HostMemory(host),
		VM:       vmBackend(host, home),
		StateDir: supportDir(),
		// A docker VM waits for the installed coreslot to admit its room,
		// asked through `pool hold`; without coreslot it starts at once.
		Coreslot:   findCoreslot(home),
		Self:       self,
		AdmitStart: admit.StartProc,
	})
	return sup, gh, nil
}

// vmBackend runs the docker class's VMs (docs/docker-class.md) on macOS only:
// [docker] vms at a time, one unless set; below MinFreeGiB of free disk where
// Lima keeps them none. Nil elsewhere, where the class is not served.
func vmBackend(host machine.Host, home string) *vm.Backend {
	if host != machine.Darwin {
		return nil
	}
	return &vm.Backend{
		Lima: vm.Exec{}, CPUs: 4, MemoryGiB: 6, DiskGiB: 30, MinFreeGiB: 15,
		FreeGiB: vm.FreeGiBAt(vm.Home(home)),
	}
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

func newRealForgetter(*slog.Logger) (forgetter, error) {
	gh := github.New(ghauth.NewSource(nil), "")
	return forgetter{source: gh, deleter: gh, vars: gh, machine: machine.LocalName}, nil
}

// newDockerClient connects the way the docker CLI does: under launchd
// DOCKER_HOST is unset, and the socket of Docker Desktop, OrbStack or Colima
// may be reachable only through the current docker context or a path under
// the home directory.
func newDockerClient() (*client.Client, error) {
	opts := []client.Opt{client.FromEnv}
	if home, err := os.UserHomeDir(); err == nil {
		if h := dockerHost(os.Getenv, home, knownSockets(home)); h != "" {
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
// ~/.local/share/local-ci-pool elsewhere, pinned to HOME rather than
// XDG_DATA_HOME: the service is given no XDG variables, and pool status run
// from a shell that sets one must find the token the service wrote.
func supportDirOn(goos string) string {
	if goos == "darwin" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return ""
		}
		return filepath.Join(dir, "local-ci-pool")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "local-ci-pool")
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
