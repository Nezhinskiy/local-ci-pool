package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
)

// namePrefix starts every runner name and container name the pool creates.
const namePrefix = "shuntman-"

// Every call the scaler makes runs under the listener's context, which the
// Adapter strips of cancellation while it handles a message, so each is
// bounded here instead. They are variables so tests can shorten them.
var (
	// launchTimeout bounds one runner's start: minting its JIT configuration,
	// then creating, attaching to and starting its container. A start that
	// times out is a failed start, and its slot is released.
	launchTimeout = 2 * time.Minute
	// reapTimeout bounds reaping one idle runner: unregistering it, then
	// removing its container. A reap that times out leaves the runner idle,
	// still holding its slot, for the next call.
	reapTimeout = time.Minute
	// forgetTimeout bounds the best-effort unregistration of a runner that
	// never started.
	forgetTimeout = 30 * time.Second
	// vetTimeout bounds Desired's vet.
	vetTimeout = 30 * time.Second
)

// A failed wake is retried every wakeRetry; past wakeGiveUp the runner is
// stopped, so its hold closes and its job fails visibly.
const (
	wakeRetry, wakeGiveUp = 5 * time.Second, 2 * time.Minute
	wakeTimeout           = 10 * time.Second
)

// JITSource mints a runner's JIT configuration. *scaleset.Client satisfies it.
type JITSource interface {
	GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
}

// Registry is the part of the scale set API a Scaler uses to unregister
// runners. *scaleset.Client satisfies it. GetRunnerByName returns nil and no
// error when no runner has the name.
type Registry interface {
	GetRunnerByName(ctx context.Context, runnerName string) (*scaleset.RunnerReference, error)
	RemoveRunner(ctx context.Context, runnerID int64) error
}

// ScalerConfig configures one scale set's Scaler.
type ScalerConfig struct {
	ScaleSetID int
	// Slots is the machine-wide limit, shared by every Scaler.
	Slots *Slots
	// Start starts a runner container with the given name and JIT
	// configuration, parked before its job's first step when park is set;
	// the supervisor binds it to StartRunner with the project's image, user
	// and the runner mount.
	Start func(ctx context.Context, name, jit string, park bool) error
	JIT   JITSource
	// Registry unregisters runners before they are reaped, and runners whose
	// start failed after their JIT configuration was minted.
	Registry Registry
	// Docker removes reaped runners.
	Docker ContainerRemover
	Log    *slog.Logger
	// Survivors counts the project's runners of the previous run that still
	// run. Their jobs count in the scale set's assigned jobs, but no runner of
	// this Scaler takes them, so Desired subtracts them from the count. Nil
	// means none.
	Survivors func() int
	// Vet is asked right before each runner's JIT configuration is minted,
	// and by every Desired call while the scale set has assigned jobs, so a
	// job that lands on a runner already started is noticed too. An error
	// refuses: the runner is not minted (its slot is released, and it is no
	// no-job exit), and that Desired call starts no runner. The supervisor
	// binds it to the repository's visibility, cached. Nil vets nothing.
	Vet func(ctx context.Context) error
	// Admit, while Budgeted at a launch, parks the runner before its job's
	// first step; Bind runs beside it under the runner's own context (ended at
	// its Completed or Exited), then Wake lets it go. *admit.Gate satisfies it.
	Admit Admitter
	Wake  Waker
	// Clock times the wake's retries; nil is the wall clock.
	Clock Clock
}

// Admitter is the coreslot gate as a Scaler uses it. Bind reports whether to
// wake the parked runner: false when its context ended, or when it gave up,
// and the runner is stopped. Unbind is called for every runner the scaler
// forgets; an unknown name is a no-op. The gate never calls back into the
// scaler.
type Admitter interface {
	Bind(ctx context.Context, name string, queued time.Time) bool
	Unbind(name string)
	Budgeted() bool
}

// Waker lets a parked runner go: one call, its output discarded.
type Waker interface {
	Wake(ctx context.Context, runner string) error
}

// Clock is time as the scaler sees it.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type wallClock struct{}

func (wallClock) Now() time.Time                         { return time.Now() }
func (wallClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

type runnerState int

const (
	// stateStarting: the slot is taken and the container is being started.
	// The zero value is no state, so a missing name never reads as one.
	stateStarting runnerState = iota + 1
	// stateIdle: the container was started and has not reported a job.
	stateIdle
	// stateBusy: the runner reported a job.
	stateBusy
	// stateReaping: an idle runner being unregistered and removed.
	stateReaping
	// stateDone: the job completed; the container is on its way out.
	stateDone
)

// Scaler keeps one scale set's runners. Every runner it knows holds one slot,
// given back exactly once, when release forgets the runner (Exited, a failed
// start, a reaped runner).
type Scaler struct {
	scaleSetID int
	slots      *Slots
	start      func(ctx context.Context, name, jit string, park bool) error
	jit        JITSource
	registry   Registry
	docker     ContainerRemover
	log        *slog.Logger
	survivors  func() int
	vet        func(ctx context.Context) error
	admit      Admitter
	waker      Waker
	clock      Clock
	names      func() (string, error)

	// wg joins the parked runners' goroutines; see Wait.
	wg sync.WaitGroup

	// abort ends every launch and reap in flight; see Abort.
	abort   context.Context
	aborted context.CancelFunc

	mu       sync.Mutex
	runners  map[string]runnerState
	draining bool
	// parked ends each parked runner's context, by name.
	parked map[string]context.CancelFunc
	// noJob counts the runners in a row that went away without ever
	// reporting a job: a container that exited idle, or a start that failed
	// after its JIT configuration was minted. Any job report clears it.
	noJob int
}

// NewScaler returns a Scaler for one scale set.
func NewScaler(cfg ScalerConfig) *Scaler {
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	abort, aborted := context.WithCancel(context.Background())
	clock := cfg.Clock
	if clock == nil {
		clock = wallClock{}
	}
	return &Scaler{
		abort:      abort,
		aborted:    aborted,
		scaleSetID: cfg.ScaleSetID,
		slots:      cfg.Slots,
		start:      cfg.Start,
		jit:        cfg.JIT,
		registry:   cfg.Registry,
		docker:     cfg.Docker,
		log:        log.With(slog.Int("scaleSetID", cfg.ScaleSetID)),
		survivors:  cfg.Survivors,
		vet:        cfg.Vet,
		admit:      cfg.Admit,
		waker:      cfg.Wake,
		clock:      clock,
		names:      newName,
		runners:    map[string]runnerState{},
		parked:     map[string]context.CancelFunc{},
	}
}

// countLocked counts the runners in the given states. s.mu is held.
func (s *Scaler) countLocked(states ...runnerState) int {
	n := 0
	for _, st := range s.runners {
		for _, want := range states {
			if st == want {
				n++
			}
		}
	}
	return n
}

// activeLocked counts the runners that can still take a job. s.mu is held.
func (s *Scaler) activeLocked() int {
	return s.countLocked(stateStarting, stateIdle, stateBusy)
}

// Desired brings the scale set towards count runners. While draining it adds
// none. Otherwise it adds runners, each taking a slot, until the starting,
// idle and busy ones reach min(slots, count) or no slot is free, and then
// removes the idle ones beyond count. It never waits for a slot: a count the
// global limit blocks is retried on the listener's next call. It returns the
// number of starting, idle and busy runners, and never an error.
//
// count is the scale set's assigned jobs, which include the jobs the
// project's survivors run: Desired counts those survivors against it, so a
// survivor's job gets no idle runner beside it.
//
// A start that fails ends this call's starts and is retried on the next.
//
// While Admit is budgeted each new runner is launched parked; this call never
// waits for coreslot. queued are the GitHub queue times of the jobs this
// call's message assigned, one per new runner, oldest first.
func (s *Scaler) Desired(ctx context.Context, count int, queued ...time.Time) (int, error) {
	// Budgeted may stat a file: once per call, never under s.mu.
	park := s.admit != nil && s.admit.Budgeted()
	// A survivor's job is vetted too: an idle survivor could take any job
	// the count holds.
	refused := count > 0 && !s.vetted(ctx)
	// survivors takes the supervisor's lock: once per call, never under s.mu.
	if s.survivors != nil {
		count -= s.survivors()
	}
	count = max(count, 0)
	s.mu.Lock()
	need := min(s.slots.Cap(), count) - s.activeLocked()
	s.mu.Unlock()
	if refused {
		need = 0
	}
	// need is fixed up front, so a runner that dies while it starts is not
	// replaced within the same call.
	for i := range max(need, 0) {
		name, ok := s.reserve(ctx, count)
		if !ok || !s.launch(ctx, name, park) {
			break
		}
		if park {
			var q time.Time
			if i < len(queued) {
				q = queued[i]
			}
			s.park(name, q)
		}
	}
	s.reap(ctx, count)

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeLocked(), nil
}

// vetted asks Vet, within vetTimeout, and reports whether it passed. A refusal
// is logged.
func (s *Scaler) vetted(ctx context.Context) bool {
	if s.vet == nil {
		return true
	}
	ctx, cancel := s.bounded(ctx, vetTimeout)
	defer cancel()
	if err := s.vet(ctx); err != nil {
		s.log.Warn("refusing new runners", slog.String("error", err.Error()))
		return false
	}
	return true
}

// reserve names a new runner, takes a slot for it and records it starting,
// if the scale set is below its target.
func (s *Scaler) reserve(ctx context.Context, count int) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return "", false
	}
	if s.draining || s.activeLocked() >= min(s.slots.Cap(), count) {
		return "", false
	}
	name, err := s.names()
	if err != nil {
		s.log.Error("naming a runner", slog.String("error", err.Error()))
		return "", false
	}
	if _, taken := s.runners[name]; taken {
		return "", false
	}
	if !s.slots.TryAcquire() {
		return "", false
	}
	s.runners[name] = stateStarting
	return name, true
}

// park runs a parked runner's Bind beside it, under the runner's own
// context, and wakes the runner once Bind says so. A Bind that returns false
// while the runner lives has given up: the runner is stopped, never woken.
func (s *Scaler) park(name string, queued time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.runners[name]; !ok {
		return // it exited already
	}
	ctx, cancel := context.WithCancel(s.abort)
	s.parked[name] = cancel
	s.wg.Go(func() {
		defer cancel()
		switch {
		case s.admit.Bind(ctx, name, queued):
			s.wake(ctx, name)
		case ctx.Err() == nil:
			s.stop(name, "coreslot did not admit the parked runner in time; stopping it")
		}
	})
}

// wake writes the runner's marker, retrying every wakeRetry until a call
// succeeds or the runner ends; past wakeGiveUp it stops the runner.
func (s *Scaler) wake(ctx context.Context, name string) {
	began := s.clock.Now()
	for {
		call, cancel := context.WithTimeout(ctx, wakeTimeout)
		err := s.waker.Wake(call, name)
		cancel()
		switch {
		case err == nil || ctx.Err() != nil:
			return
		case s.clock.Now().Sub(began) >= wakeGiveUp:
			s.stop(name, "waking the parked runner kept failing; stopping it")
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-s.clock.After(wakeRetry):
		}
	}
}

// stop removes a parked runner's container or VM, retrying every wakeRetry
// while the runner is held and the scaler neither drains nor aborts, then
// releases it (its slot and its hold) whatever the removal did.
func (s *Scaler) stop(name, why string) {
	s.log.Warn(why, slog.String("runner", name))
	for {
		ctx, cancel := context.WithTimeout(context.Background(), reapTimeout)
		err := RemoveContainer(ctx, s.docker, name)
		cancel()
		if err == nil || !s.stillStopping(name) {
			break
		}
		s.log.Warn("removing a parked runner", slog.String("runner", name), slog.String("error", err.Error()))
		select {
		case <-s.abort.Done():
		case <-s.clock.After(wakeRetry):
			continue
		}
		break
	}
	s.release(name, false)
}

// stillStopping reports whether a failed stop of name should try again.
func (s *Scaler) stillStopping(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, held := s.runners[name]
	return held && !s.draining && s.abort.Err() == nil
}

// launch mints the runner's JIT configuration and starts its container,
// parked if park, within launchTimeout. A runner Vet refuses is released without a mint. On
// failure it unregisters the runner if its configuration was minted, then
// releases its slot through Exited. A Drain that lands while the configuration
// is minted is honoured the same way: the runner is unregistered and released
// instead of started.
func (s *Scaler) launch(ctx context.Context, name string, park bool) bool {
	ctx, cancel := s.bounded(ctx, launchTimeout)
	defer cancel()
	minted, err := s.startRunner(ctx, name, park)
	if err != nil {
		drained := errors.Is(err, errDrained)
		switch {
		case drained:
			s.log.Info("draining; not starting the runner", slog.String("runner", name))
		case errors.Is(err, ErrRefused):
			s.log.Warn("refusing the runner", slog.String("runner", name), slog.String("error", err.Error()))
		default:
			s.log.Error("starting a runner", slog.String("runner", name), slog.String("error", err.Error()))
		}
		if minted {
			s.forget(ctx, name)
		}
		// A runner that was registered and then could not start counts
		// towards the no-job exits: a missing image fails every start. A
		// refused start does not: nothing was tried.
		s.release(name, minted && !drained && !errors.Is(err, ErrRefused))
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The container may already have exited and been forgotten.
	if st, ok := s.runners[name]; ok && st == stateStarting {
		s.runners[name] = stateIdle
	}
	s.log.Info("runner started", slog.String("runner", name))
	return true
}

// errDrained stops a start whose scaler began draining while it minted.
var errDrained = errors.New("the scaler is draining")

// ErrRefused stops a start that Vet refused before its mint, or that Start
// refused before it made anything: a state of the machine, logged as a
// warning and not counted as a failed start.
var ErrRefused = errors.New("refused the runner")

// startRunner reports whether the JIT configuration was minted, which
// registers the runner on GitHub, and any error.
func (s *Scaler) startRunner(ctx context.Context, name string, park bool) (minted bool, err error) {
	if s.vet != nil {
		if err := s.vet(ctx); err != nil {
			return false, fmt.Errorf("%w: %w", ErrRefused, err)
		}
	}
	s.mu.Lock()
	id := s.scaleSetID
	s.mu.Unlock()
	cfg, err := s.jit.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name}, id)
	if err != nil {
		return false, fmt.Errorf("minting the JIT configuration: %w", err)
	}
	if cfg == nil || cfg.EncodedJITConfig == "" {
		return true, errors.New("minting the JIT configuration: the response is empty")
	}
	// reserve checked draining before the mint; check again before a
	// container exists.
	s.mu.Lock()
	draining := s.draining
	s.mu.Unlock()
	if draining {
		return true, errDrained
	}
	return true, s.start(ctx, name, cfg.EncodedJITConfig, park)
}

// forget unregisters a runner that never started, so no unused registration
// is left behind. It is best effort: a failure is logged.
func (s *Scaler) forget(ctx context.Context, name string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forgetTimeout)
	defer cancel()
	if err := s.unregister(ctx, name); err != nil {
		s.log.Warn("unregistering a runner that did not start", slog.String("runner", name), slog.String("error", err.Error()))
	}
}

// unregister removes the runner's registration on GitHub. A runner GitHub does
// not know counts as unregistered. A runner that is running a job is refused
// with an error matching scaleset.JobStillRunningError.
func (s *Scaler) unregister(ctx context.Context, name string) error {
	if s.registry == nil {
		return errors.New("no runner registry is configured")
	}
	ref, err := s.registry.GetRunnerByName(ctx, name)
	if err != nil {
		return fmt.Errorf("looking up the runner: %w", err)
	}
	if ref == nil {
		return nil
	}
	if err := s.registry.RemoveRunner(ctx, int64(ref.ID)); err != nil && !errors.Is(err, scaleset.RunnerNotFoundError) {
		return fmt.Errorf("unregistering runner %d: %w", ref.ID, err)
	}
	return nil
}

// reap removes idle runners beyond count. An idle runner may already be running
// a job, because JobStarted reaches the listener late, so each one is
// unregistered on GitHub first: GitHub refuses that for a runner with a job,
// and the runner is then kept and marked busy. Only an unregistered runner's
// container is removed. A removed container is gone, so its slot is released
// at once; its die event then finds nothing to release. Any other failure
// leaves the runner idle for the next call.
func (s *Scaler) reap(ctx context.Context, count int) {
	s.mu.Lock()
	excess := min(s.countLocked(stateStarting, stateIdle), s.activeLocked()-count)
	var victims []string
	for name, st := range s.runners {
		if len(victims) >= excess {
			break
		}
		if st == stateIdle {
			s.runners[name] = stateReaping
			victims = append(victims, name)
		}
	}
	s.mu.Unlock()

	for _, name := range victims {
		s.reapOne(ctx, name)
	}
}

// reapOne unregisters one idle runner and removes its container, within
// reapTimeout.
func (s *Scaler) reapOne(ctx context.Context, name string) {
	ctx, cancel := s.bounded(ctx, reapTimeout)
	defer cancel()
	err := s.unregister(ctx, name)
	switch {
	case errors.Is(err, scaleset.JobStillRunningError):
		s.log.Info("idle runner is running a job; keeping it", slog.String("runner", name))
		s.keepBusy(name)
		return
	case err != nil:
		s.log.Warn("unregistering an idle runner", slog.String("runner", name), slog.String("error", err.Error()))
		s.keepIdle(name)
		return
	}
	if err := RemoveContainer(ctx, s.docker, name); err != nil {
		s.log.Warn("removing an idle runner", slog.String("runner", name), slog.String("error", err.Error()))
		s.keepIdle(name)
		return
	}
	s.log.Info("idle runner removed", slog.String("runner", name))
	s.release(name, false)
}

// bounded limits ctx to d and to Abort.
func (s *Scaler) bounded(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, d)
	stop := context.AfterFunc(s.abort, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// keepBusy marks a runner GitHub reports as running a job busy, unless its
// container exited meanwhile.
func (s *Scaler) keepBusy(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.runners[name]; ok && st == stateReaping {
		s.runners[name] = stateBusy
		s.slots.SetBusy(1)
	}
}

// keepIdle returns a runner whose reaping failed to idle, for the next call,
// unless its container exited meanwhile.
func (s *Scaler) keepIdle(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.runners[name]; ok && st == stateReaping {
		s.runners[name] = stateIdle
	}
}

// Started marks a runner busy. An unknown or empty name is logged and ignored:
// after a restart the first message can name runners of the previous process.
func (s *Scaler) Started(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A job report, even a late one for a runner already gone, proves that
	// runners can take jobs.
	s.noJob = 0
	st, ok := s.runners[name]
	switch {
	case !ok:
		s.log.Info("job started on a runner this scaler does not know", slog.String("runner", name))
	case st == stateBusy:
	case st == stateDone:
		s.log.Info("job started on a runner that already completed", slog.String("runner", name))
	default:
		s.runners[name] = stateBusy
		s.slots.SetBusy(1)
	}
}

// Completed clears a runner's busy mark and ends a parked runner's context:
// a request still waiting is withdrawn. The runner keeps its slot, and any
// hold, until its container exits. An unknown or empty name is logged and
// ignored.
func (s *Scaler) Completed(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noJob = 0
	if cancel, ok := s.parked[name]; ok {
		cancel()
	}
	st, ok := s.runners[name]
	switch {
	case !ok:
		s.log.Info("job completed on a runner this scaler does not know", slog.String("runner", name))
	case st == stateDone:
	default:
		if st == stateBusy {
			s.slots.SetBusy(-1)
		}
		s.runners[name] = stateDone
	}
}

// Exited forgets a runner whose container is gone and releases its slot. It is
// idempotent per name: every Scaler on the machine hears every exit, and a name
// it does not hold is logged and ignored.
// A runner that exits after its start and before any job report counts
// towards NoJobExits.
func (s *Scaler) Exited(name string) { s.release(name, false) }

// release forgets a runner and gives its slot back. The runner counts towards
// NoJobExits if it was idle (started, no job reported) or if failedStart says
// it was registered and could not start.
func (s *Scaler) release(name string, failedStart bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.runners[name]
	if !ok {
		s.log.Debug("exit of a runner this scaler does not hold", slog.String("runner", name))
		return
	}
	if (st == stateIdle || failedStart) && !s.draining {
		s.noJob++
	}
	delete(s.runners, name)
	if cancel, ok := s.parked[name]; ok {
		cancel()
		delete(s.parked, name)
	}
	if st == stateBusy {
		s.slots.SetBusy(-1)
	}
	s.slots.Release()
	// The lock order is scaler, then gate; the gate never calls back.
	if s.admit != nil {
		s.admit.Unbind(name)
	}
}

// NoJobExits is the number of runners in a row that went away without
// reporting a job. A job report on this scale set, or ResetNoJobExits after a
// passed preflight, clears it.
func (s *Scaler) NoJobExits() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.noJob
}

// ResetNoJobExits clears NoJobExits.
func (s *Scaler) ResetNoJobExits() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noJob = 0
}

// Abort ends every launch and reap in flight, and makes later ones fail at
// once: a drain past its bound uses it so that nothing waits on a start or an
// unregistration it is about to undo. A start already minted still forgets
// its runner, within forgetTimeout. Abort never blocks.
func (s *Scaler) Abort() { s.aborted() }

// Wait returns once every parked runner's goroutine has ended. After Abort
// each Bind returns at once and each wake ends, so Wait is bounded by one
// wake call and, for a runner stopped, one removal.
func (s *Scaler) Wait() { s.wg.Wait() }

// Drain stops new starts: Desired starts nothing from now on, and a start
// whose JIT configuration is being minted is unregistered and released instead
// of started. A start already creating its container completes. Desired still
// reaps idle runners, and Exited still releases slots; the supervisor's drain
// waits for Held() to be empty.
func (s *Scaler) Drain() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.draining = true
}

// SetScaleSetID points the scaler at a scale set recreated under a new ID;
// later starts mint their JIT configuration for it. Held runners keep their
// slots.
func (s *Scaler) SetScaleSetID(id int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scaleSetID = id
}

// Idle is the number of runners started, or starting, that have not reported
// a job.
func (s *Scaler) Idle() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.countLocked(stateStarting, stateIdle)
}

// HeldRunner is one runner a Scaler holds a slot for. Starting is true while
// its container may not exist yet.
type HeldRunner struct {
	Name     string
	Starting bool
}

// Held lists every runner holding a slot, in any state, sorted by name. A
// drain waits for it to be empty; the supervisor's reconcile releases a held
// runner that is not Starting and whose container is gone.
func (s *Scaler) Held() []HeldRunner {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]HeldRunner, 0, len(s.runners))
	for name, st := range s.runners {
		out = append(out, HeldRunner{Name: name, Starting: st == stateStarting})
	}
	slices.SortFunc(out, func(a, b HeldRunner) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// BusyCount is the number of this scale set's runners running a job.
func (s *Scaler) BusyCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.countLocked(stateBusy)
}

func newName() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return namePrefix + hex.EncodeToString(b), nil
}

var (
	_ JITSource = (*scaleset.Client)(nil)
	_ Registry  = (*scaleset.Client)(nil)
)
