// Package heartbeat tells GitHub that this machine can take jobs. For every
// project that is healthy it keeps one repository variable,
// CI_POOL_HB_<MACHINE>, at "<unix epoch> <slots> <free> <arch>"
// (machine.Value); the routing action in a workflow treats a fresh value as
// "a machine of that architecture is available". <free> is the slots this
// machine would fill now, which the pools of the other machines of the same
// architecture read to wait while one earlier in the marker's order has room.
// Nothing is written for a project that is not healthy, so its value ages out
// and the workflow falls back to hosted runners.
//
// The heartbeat runs inside the pool process, under the context of the
// process, so when the pool dies the heartbeats stop with it.
package heartbeat

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/Nezhinskiy/local-ci-pool/internal/machine"
	"github.com/Nezhinskiy/local-ci-pool/internal/supervisor"
)

// Prefix starts the name of every heartbeat variable.
const Prefix = "CI_POOL_HB_"

// Every is the heartbeat period.
const Every = 120 * time.Second

// wakeGap is the least time between a beat and one a wake asks for: free slots
// that come and go in a burst cost one write, made at most wakeGap after the
// wake.
const wakeGap = 15 * time.Second

// nameRE is the key shape the routing action (route/route.sh) accepts. The
// heartbeat refuses to write anything else, so a variable the routing would
// skip never reaches GitHub; the value's shape is machine.Value's.
var nameRE = regexp.MustCompile(`^` + Prefix + `[A-Z0-9]{1,12}$`)

// VarName is the heartbeat variable of a machine: CI_POOL_HB_ and the machine
// name in upper case. It fails for a name the routing action would not accept.
func VarName(machine string) (string, error) {
	name := Prefix + strings.ToUpper(machine)
	if !nameRE.MatchString(name) {
		return "", fmt.Errorf("%q is not a machine name the routing accepts (1 to 12 of A-Z and 0-9)", machine)
	}
	return name, nil
}

// VarWriter sets a repository variable. *github.Client satisfies it.
type VarWriter interface {
	SetVariable(ctx context.Context, repo, name, value string) error
}

// Config configures Run.
type Config struct {
	// Every is the period (the package constant Every in production).
	Every time.Duration
	// Snapshot reports the pool's state (supervisor.Supervisor.Snapshot).
	Snapshot func() supervisor.Snapshot
	Vars     VarWriter
	// Wake asks for a beat within wakeGap of each receive
	// (supervisor.Supervisor.Wake: the free slots crossed 0). Nil never wakes.
	Wake <-chan struct{}
	// Now and After are the clock; nil means time.Now and time.After.
	Now   func() time.Time
	After func(d time.Duration) <-chan time.Time
	// Fatal, if set, is asked about every failed write while the context is
	// live. It returns true when err means the GitHub login is lost, GitHub
	// refusing a token read again (supervisor.Supervisor.FailOnLoginLoss),
	// which ends the process; Run then returns, because no later write can
	// succeed. A token gh cannot give just now is not that: the write is
	// logged and the next beat tries again.
	Fatal func(err error) bool
	// Log receives write failures; nil discards them.
	Log *slog.Logger
}

// Run beats once at once and then every cfg.Every, until ctx ends or Fatal
// reports a lost login. A beat writes the variable of this machine to every
// healthy project, and only while Docker answers and the pool is not in probe
// mode (a probe serves a repository under its own names and must not attract
// the real workflows). A docker-class project never counts: the routing
// action routes the <identity>-local jobs only, so a healthy docker class
// must not advertise a container class that is down.
func Run(ctx context.Context, cfg Config) {
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	now, after := cfg.Now, cfg.After
	if now == nil {
		now = time.Now
	}
	if after == nil {
		after = time.After
	}
	next := after(0)
	var soon <-chan time.Time // the beat a wake asked for
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-cfg.Wake:
			if soon == nil {
				soon = after(last.Add(wakeGap).Sub(now()))
			}
			continue
		case <-next:
			next = after(cfg.Every)
		case <-soon:
			soon = nil
		}
		last = now()
		if beat(ctx, cfg, now, log) {
			return
		}
	}
}

// beat writes one round of heartbeats. It reports whether Run must stop.
func beat(ctx context.Context, cfg Config, now func() time.Time, log *slog.Logger) bool {
	snap := cfg.Snapshot()
	if !snap.Docker || snap.Probe {
		return false
	}
	name, err := VarName(snap.Machine)
	if err != nil {
		log.Debug("no heartbeat", "reason", err.Error())
		return false
	}
	v, ok := machine.Value(now().Unix(), snap.Slots, snap.Free, snap.Arch)
	if !ok {
		log.Debug("no heartbeat: nothing the routing accepts", "slots", snap.Slots, "arch", snap.Arch)
		return false
	}
	for _, p := range snap.Projects {
		if !p.Healthy || p.DockerClass {
			continue
		}
		if ctx.Err() != nil {
			return false
		}
		err := cfg.Vars.SetVariable(ctx, p.Repo, name, v)
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return false // the process is stopping; this is not a lost login
		}
		if cfg.Fatal != nil && cfg.Fatal(err) {
			log.Error("heartbeat stopped: the GitHub login is lost", "repo", p.Repo, "error", err.Error())
			return true
		}
		log.Warn("heartbeat write failed", "repo", p.Repo, "variable", name, "error", err.Error())
	}
	return false
}
