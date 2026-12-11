package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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
		thisMachine:  thisMachine,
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
		Mirror: mirror.Mirror{Root: filepath.Join(cache, "shuntman", "mirror"), Token: tok.Token},
		Log:    log,
		Host:   host,
		Serve:  health.Serve(func() supervisor.Snapshot { return sup.Snapshot() }, supportDir(), log),
		// The settings file at its default path, read at start and on every
		// watchdog tick.
		Settings: config.NewFile(nil, log).Load,
		// The host's memory, which bounds a job's memory share; none on WSL.
		HostMem:  machine.HostMemory(host),
		VM:       vmBackend(host, home),
		StateDir: supportDir(),
		// A docker VM waits for the installed coreslot to admit its room,
		// asked through `shuntman hold`; without coreslot it starts at once.
		Coreslot: findCoreslot(home),
		Self:     self,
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

func newRealForgetter() (forgetter, error) {
	gh := github.New(ghauth.NewSource(nil), "")
	return forgetter{source: gh, deleter: gh, vars: gh}, nil
}

// newDockerClient connects to DOCKER_HOST, else to the first socket of
// knownSockets that exists: under launchd DOCKER_HOST is unset, and the socket
// of Docker Desktop, OrbStack or Colima may be reachable only at a path under
// the home directory.
func newDockerClient() (*client.Client, error) {
	opts := []client.Opt{client.FromEnv}
	if home, err := os.UserHomeDir(); err == nil {
		if h := dockerHost(os.Getenv, knownSockets(home)); h != "" {
			opts = append(opts, client.WithHost(h))
		}
	}
	return client.New(opts...)
}

// thisMachine derives this machine's name and slots as the pool does at
// start, from the host name and Docker's memory and CPUs, with the reasons
// the pool would refuse them.
func thisMachine(ctx context.Context) machineDefaults {
	var d machineDefaults
	var why []string
	host, err := machine.HostOf(runtime.GOOS)
	if err != nil {
		why = append(why, err.Error())
	}
	if d.Machine, err = machine.LocalName(ctx); err != nil {
		if errors.Is(err, machine.ErrHostName) {
			err = fmt.Errorf("%w: %s", err, machine.HostNameFix(host))
		}
		why = append(why, err.Error())
	}
	if fp, err := dockerFingerprint(ctx); err != nil {
		why = append(why, "reading Docker: "+err.Error())
	} else if d.Slots = machine.Slots(host, fp.Mem, fp.CPUs); d.Slots < 1 {
		why = append(why, machine.TooSmall(host, fp))
	}
	d.Reason = strings.Join(why, "; ")
	return d
}

// dockerFingerprint is Docker's memory and CPUs, asked within 10 seconds.
func dockerFingerprint(ctx context.Context) (machine.Fingerprint, error) {
	docker, err := newDockerClient()
	if err != nil {
		return machine.Fingerprint{}, err
	}
	defer func() { _ = docker.Close() }()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := docker.Info(ctx, client.InfoOptions{})
	if err != nil {
		return machine.Fingerprint{}, err
	}
	return machine.Fingerprint{Mem: res.Info.MemTotal, CPUs: res.Info.NCPU}, nil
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
