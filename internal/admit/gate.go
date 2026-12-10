// Package admit asks coreslot, the Mac's memory admission, for room for a
// runner that took its job and is parked before the job's first step. Each
// parked runner gets one request: `coreslot run` with the class's size, whose
// command, `shuntman hold`, reports the admission on one stdout line and then waits
// on its stdin, so the room stays held until the pool closes that pipe.
//
// A request can only fail towards waking the runner without the budget, never
// towards a job left parked: a grant coreslot gives outside the budget and a
// request that ends before it is admitted each wake that one runner
// unbudgeted. Only what the pool reads itself, a coreslot it cannot start or
// one too old for the flags or the status, latches the gate off until the
// binary changes.
package admit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
)

// GiveUp is how long a request may wait: GitHub's timeout-minutes counts the
// parked time but does not end the park, so past it the request is withdrawn
// and the runner stopped (Bind returns false), never woken.
const GiveUp = 360 * time.Minute

// exitUsage is coreslot's exit status for a command line it does not accept:
// a coreslot older than the flags the gate passes.
const exitUsage = 64

// Latch reasons.
const (
	ReasonNotInstalled = "not-installed"
	ReasonStart        = "start"
	ReasonTooOld       = "coreslot-too-old"
	// ReasonHoldLost is Health's reason while a held runner's hold has ended
	// before its Unbind.
	ReasonHoldLost = "hold-lost"
)

// Grant is the line a request's hold printed when coreslot ran it.
type Grant struct {
	// Hold is coreslot's id for the hold (CORESLOT_HOLD).
	Hold string
	// DockerHost is the hold's DOCKER_HOST.
	DockerHost string
	// Unbudgeted is non-empty when coreslot ran the hold outside the budget
	// (CORESLOT_UNBUDGETED); its text is shown, never interpreted.
	Unbudgeted string
}

// Proc is one running request.
type Proc interface {
	// Admitted yields one value on admission; it is closed empty when the
	// child ended first.
	Admitted() <-chan Grant
	// Done yields the child's exit status (-1 when killed by a signal).
	Done() <-chan int
	// Withdraw asks a waiting request to give up (SIGINT; coreslot withdraws
	// and exits 130).
	Withdraw()
	// Close closes the hold's stdin; the hold ends.
	Close()
}

// Config configures one Gate.
type Config struct {
	// Coreslot is the path of the installed coreslot; "" means none was
	// found, and the gate stays latched.
	Coreslot string
	// Label is the request's label, <identity>:<class>.
	Label string
	// Self is the pool executable, run as `<Self> hold`.
	Self string
	// Size returns the size flags, read per request, such as ["--mem", "4G"].
	Size func() []string
	// Env is extra environment for the child.
	Env []string
	// Start starts a request's process; StartProc is the real one.
	Start func(ctx context.Context, path string, args, env []string) (Proc, error)
	// Clock is the gate's time, nil time.Now; After its timer, nil time.After.
	Clock func() time.Time
	After func(time.Duration) <-chan time.Time
	Log   *slog.Logger
}

// Health is the gate's state for /healthz, with its field names.
type Health struct {
	// State is "unbudgeted" (latched), "parked", "held" or "idle", in that
	// precedence.
	State string `json:"state"`
	// Reason is the latch's reason while latched, else "hold-lost" while a
	// held runner's hold has ended, else "".
	Reason string `json:"reason,omitempty"`
	// Parked is the number of runners whose request waits for coreslot.
	Parked int `json:"parked"`
	// Held is the number of bound runners.
	Held int `json:"held"`
	// Unbudgeted is the number of bound runners running without the budget.
	Unbudgeted int `json:"unbudgeted"`
	// LastUnbudgeted is the reason of the last runner bound without the
	// budget.
	LastUnbudgeted string `json:"last_unbudgeted,omitempty"`
}

// held is one bound runner. proc is nil when the request ended before it was
// admitted; unbudgeted is the reason it runs without the budget, if it does.
type held struct {
	proc       Proc
	grant      Grant
	granted    bool
	unbudgeted string
	lost       bool
}

// Gate makes one coreslot request per runner.
type Gate struct {
	cfg   Config
	clock func() time.Time
	after func(time.Duration) <-chan time.Time
	log   *slog.Logger
	// wake (under mu) is closed by Stop and while latched: Binds wake on it.
	wake chan struct{}

	mu       sync.Mutex
	stopped  bool
	latched  bool
	reason   string
	binary   os.FileInfo // the binary's stat when the latch was set; nil if it had none
	parked   int
	held     map[string]*held
	lastUnbg string
}

// New returns a gate. With no coreslot found it starts latched. With one, it
// first cancels, by id, every ticket of its label that still waits: those of
// a previous pool, whose runners are gone or parked unseen.
func New(cfg Config) *Gate {
	g := &Gate{
		cfg:   cfg,
		clock: cfg.Clock,
		after: cfg.After,
		log:   cfg.Log,
		wake:  make(chan struct{}),
		held:  map[string]*held{},
	}
	if g.clock == nil {
		g.clock = time.Now
	}
	if g.after == nil {
		g.after = time.After
	}
	if g.log == nil {
		g.log = slog.New(slog.DiscardHandler)
	}
	if cfg.Coreslot == "" {
		g.latched, g.reason = true, ReasonNotInstalled
		close(g.wake)
		g.log.Warn("coreslot is not installed; runners start without the memory budget")
		return g
	}
	g.sweep(context.Background())
	return g
}

// args is the request's command line after the coreslot path: --age is the
// time since the job was queued at GitHub, so the request takes its place in
// coreslot's arrival order; none for a zero queued.
func (g *Gate) args(queued time.Time) []string {
	a := []string{"run", "--restart=no", "--label", g.cfg.Label}
	if g.cfg.Size != nil {
		a = append(a, g.cfg.Size()...)
	}
	if !queued.IsZero() {
		a = append(a, "--age", fmt.Sprint(max(g.clock().Sub(queued).Milliseconds(), 0)))
	}
	return append(a, "--", g.cfg.Self, "hold")
}

// Bind waits, beside a parked runner, until coreslot admits it, and reports
// whether to wake it: true once admitted, and on every path that fails open
// (the gate latched, the request could not start or ended before it was
// admitted) and on Stop. ctx is the runner's own: when it ends, or after
// GiveUp, the request is withdrawn and Bind returns false. An admission that
// arrives after that is closed at once.
func (g *Gate) Bind(ctx context.Context, runner string, queued time.Time) bool {
	g.mu.Lock()
	stopped := g.stopped
	g.mu.Unlock()
	if stopped || !g.Budgeted() {
		return ctx.Err() == nil
	}
	p, err := g.cfg.Start(ctx, g.cfg.Coreslot, g.args(queued), g.cfg.Env)
	if err != nil {
		reason := ReasonStart
		if errors.Is(err, os.ErrNotExist) {
			reason = ReasonNotInstalled
		}
		g.latch(reason, err)
		return ctx.Err() == nil
	}
	g.mu.Lock()
	g.parked++
	wake := g.wake
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.parked--
		g.mu.Unlock()
	}()
	select {
	case grant, ok := <-p.Admitted():
		if !ok {
			return g.endedFirst(runner, <-p.Done())
		}
		return g.admitted(ctx, runner, p, grant)
	case <-ctx.Done():
		g.abandon(p)
		return false
	case <-wake: // Stop, or a latch
		g.abandon(p)
		return ctx.Err() == nil
	case <-g.after(GiveUp):
		g.log.Warn("coreslot did not admit the runner within 6 hours; withdrawing its request", slog.String("runner", runner))
		g.abandon(p)
		return false
	}
}

// admitted records an admission, unless ctx ended first: then the hold is
// closed at once.
func (g *Gate) admitted(ctx context.Context, runner string, p Proc, grant Grant) bool {
	g.mu.Lock()
	if ctx.Err() != nil {
		g.mu.Unlock()
		p.Close()
		return false
	}
	h := &held{proc: p, grant: grant, granted: true, unbudgeted: grant.Unbudgeted}
	g.held[runner] = h
	if grant.Unbudgeted != "" {
		g.lastUnbg = grant.Unbudgeted
	}
	g.mu.Unlock()
	if grant.Unbudgeted != "" {
		g.log.Warn("coreslot ran the hold without the budget", slog.String("runner", runner), slog.String("unbudgeted", grant.Unbudgeted))
	} else {
		g.log.Info("coreslot admitted the runner", slog.String("runner", runner), slog.String("hold", grant.Hold))
	}
	go g.watch(runner, h)
	return true
}

// endedFirst handles a request whose child ended before it was admitted. A
// usage exit latches the gate; any other status (75: the owner cancelled the
// ticket) wakes this runner without the budget. Either way it is woken.
func (g *Gate) endedFirst(runner string, status int) bool {
	if status == exitUsage {
		g.latch(ReasonTooOld, fmt.Errorf("coreslot exited %d: it does not accept the flags the pool passes", status))
		return true
	}
	reason := fmt.Sprintf("exit %d", status)
	g.log.Warn("the coreslot request ended before it was admitted; waking the runner without the budget",
		slog.String("runner", runner), slog.String("reason", reason))
	g.mu.Lock()
	defer g.mu.Unlock()
	g.held[runner] = &held{unbudgeted: reason}
	g.lastUnbg = reason
	return true
}

// abandon withdraws a request nobody waits for any more, and closes the hold
// if coreslot admits it anyway.
func (g *Gate) abandon(p Proc) {
	p.Withdraw()
	go func() {
		admitted := p.Admitted()
		for {
			select {
			case _, ok := <-admitted:
				if ok {
					p.Close()
				}
				admitted = nil
			case <-p.Done():
				return
			}
		}
	}()
}

// watch marks a held runner's hold lost when its child ends before Unbind.
func (g *Gate) watch(runner string, h *held) {
	<-h.proc.Done()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held[runner] == h {
		h.lost = true
		g.log.Warn("the runner's hold ended before the runner", slog.String("runner", runner))
	}
}

// TooOld latches the gate, unless it is latched: coreslot's status lacks
// mem.admits_mib (ErrTooOld).
func (g *Gate) TooOld(err error) {
	if g.Budgeted() {
		g.latch(ReasonTooOld, err)
	}
}

// latch sets the unbudgeted latch with the binary's stat as it is now.
func (g *Gate) latch(reason string, err error) {
	fi, _ := os.Stat(g.cfg.Coreslot)
	g.mu.Lock()
	if !g.stopped && !g.latched {
		close(g.wake)
	}
	g.latched, g.reason, g.binary = true, reason, fi
	g.mu.Unlock()
	g.log.Error("coreslot is off: jobs run without its memory budget until the coreslot binary changes",
		slog.String("reason", reason), slog.String("error", err.Error()))
}

// Budgeted reports whether runners park for coreslot. While latched it checks
// the binary's stat (device, inode, size, mtime) and clears the latch when it
// changed. With no coreslot found it never clears.
func (g *Gate) Budgeted() bool {
	g.mu.Lock()
	if !g.latched {
		g.mu.Unlock()
		return true
	}
	path, before := g.cfg.Coreslot, g.binary
	g.mu.Unlock()
	if path == "" {
		return false
	}
	now, _ := os.Stat(path)
	if sameBinary(before, now) {
		return false
	}
	g.mu.Lock()
	if g.latched && g.binary == before {
		g.latched, g.reason, g.binary = false, "", nil
		if !g.stopped {
			g.wake = make(chan struct{})
		}
		g.log.Info("coreslot changed; runners park for the memory budget again")
	}
	g.mu.Unlock()
	return true
}

// sameBinary reports whether two stats name the same, unchanged file; two
// missing files are the same.
func sameBinary(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// Unbind closes runner's hold. An unknown or still-waiting name is a no-op.
func (g *Gate) Unbind(runner string) {
	g.mu.Lock()
	h, ok := g.held[runner]
	delete(g.held, runner)
	g.mu.Unlock()
	if ok && h.proc != nil {
		h.proc.Close()
	}
}

// Grant is the grant runner was bound with, if coreslot ran its hold.
func (g *Gate) Grant(runner string) (Grant, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	h, ok := g.held[runner]
	if !ok || !h.granted {
		return Grant{}, false
	}
	return h.grant, true
}

// Stop withdraws every waiting request, as a latch does: each Bind returns
// true, so its runner is woken without the budget. Later Binds start none.
func (g *Gate) Stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.stopped && !g.latched {
		close(g.wake)
	}
	g.stopped = true
}

// Close stops the gate, then unbinds every held runner.
func (g *Gate) Close() {
	g.Stop()
	g.mu.Lock()
	names := make([]string, 0, len(g.held))
	for name := range g.held {
		names = append(names, name)
	}
	g.mu.Unlock()
	for _, name := range names {
		g.Unbind(name)
	}
}

// Health is the gate's state now.
func (g *Gate) Health() Health {
	g.mu.Lock()
	defer g.mu.Unlock()
	h := Health{Parked: g.parked, Held: len(g.held), LastUnbudgeted: g.lastUnbg}
	lost := false
	for _, r := range g.held {
		if r.unbudgeted != "" {
			h.Unbudgeted++
		}
		lost = lost || r.lost
	}
	switch {
	case g.latched:
		h.State, h.Reason = "unbudgeted", g.reason
	case h.Parked > 0:
		h.State = "parked"
	case h.Held > 0:
		h.State = "held"
	default:
		h.State = "idle"
	}
	if !g.latched && lost {
		h.Reason = ReasonHoldLost
	}
	return h
}
