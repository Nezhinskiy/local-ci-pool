// Package heartbeat tells GitHub that this Mac can take jobs. For every
// project that is healthy it keeps one repository variable,
// CI_POOL_HB_<MACHINE>, at "<unix epoch> <slots>"; the routing action in a
// workflow treats a fresh value as "a Mac is available". Where the marker
// orders the machines, a third field, <free>, is the slots this Mac would fill
// now, which the pools of the other Macs read to wait while a Mac earlier in
// that order has room; elsewhere it is left out, because a route action older
// than the three-field form rejects the value. Nothing is written
// for a project that is not healthy, so its value ages out and the workflow
// falls back to hosted runners.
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

const (
	minSlots = 1 // the pool refuses to start below one slot
	maxSlots = 8 // the routing action accepts 1..8
	maxEpoch = 999_999_999_999
)

// nameRE and valueRE are the shapes the routing action (route/route.sh)
// accepts. The heartbeat refuses to write anything else, so a value the
// routing would skip never reaches GitHub.
var (
	nameRE  = regexp.MustCompile(`^` + Prefix + `[A-Z0-9]{1,12}$`)
	valueRE = regexp.MustCompile(`^[0-9]{1,12} [1-8] [0-8]$`)
)

// VarName is the heartbeat variable of a machine: CI_POOL_HB_ and the machine
// name in upper case. It fails for a name the routing action would not accept.
func VarName(machine string) (string, error) {
	name := Prefix + strings.ToUpper(machine)
	if !nameRE.MatchString(name) {
		return "", fmt.Errorf("%q is not a machine name the routing accepts (1 to 12 of A-Z and 0-9)", machine)
	}
	return name, nil
}

// value is "<epoch> <slots> <free>", with the slots clamped to 1..8 and the
// free slots to 0..slots. It reports false when the result is not one the
// routing accepts.
func value(epoch int64, slots, free int) (string, bool) {
	if epoch < 0 || epoch > maxEpoch || slots < minSlots {
		return "", false
	}
	slots = min(slots, maxSlots)
	v := fmt.Sprintf("%d %d %d", epoch, slots, min(max(free, 0), slots))
	return v, valueRE.MatchString(v)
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
	v, ok := value(now().Unix(), snap.Slots, snap.Free)
	if !ok {
		log.Debug("no heartbeat: nothing the routing accepts", "slots", snap.Slots)
		return false
	}
	for _, p := range snap.Projects {
		if !p.Healthy || p.DockerClass {
			continue
		}
		if ctx.Err() != nil {
			return false
		}
		pv := v
		if !p.Ordered {
			pv = v[:strings.LastIndexByte(v, ' ')] // "<epoch> <slots>"
		}
		err := cfg.Vars.SetVariable(ctx, p.Repo, name, pv)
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
