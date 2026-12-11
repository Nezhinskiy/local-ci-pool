// Package supervisor runs the pool. It serves every discovered project with a
// scale set, a session and a listener, keeps the machine-wide slots, drains a
// project that leaves, and exits when Docker changes under it so launchd can
// start it again with the slots derived anew.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/actions/scaleset"
	"github.com/moby/moby/client"

	"github.com/shuntman/shuntman/internal/admit"
	"github.com/shuntman/shuntman/internal/config"
	"github.com/shuntman/shuntman/internal/discovery"
	"github.com/shuntman/shuntman/internal/github"
	"github.com/shuntman/shuntman/internal/image"
	"github.com/shuntman/shuntman/internal/machine"
	"github.com/shuntman/shuntman/internal/runner"
	"github.com/shuntman/shuntman/internal/runnermount"
	"github.com/shuntman/shuntman/internal/vm"
)

const (
	// nameLimit is the scale set name limit measured on github.com.
	nameLimit       = 64
	defaultInstance = "main"
	// runnerGroupID is the default runner group.
	runnerGroupID = 1

	defaultDiscoverEvery = 10 * time.Minute
	// A first discovery pass that fails is retried after firstDiscoverRetry,
	// doubling up to the discovery period, until one succeeds.
	firstDiscoverRetry = 30 * time.Second
	// DefaultDrain bounds how long a stopping pool waits for its running jobs.
	// It is not above every served job's timeout: a job still running at the
	// bound is stopped (its container removed) on an upgrade or an uninstall,
	// and needs a re-run. With afterBound it stays below 45 minutes, inside
	// the installer's wait (2760 s): install.sh sends the SIGTERM itself and
	// waits for the process. launchd does not give it that long: macOS clamps
	// a LaunchAgent's exit timeout to 60 s, so a stop that comes from launchd
	// (a bootout by hand, a logout, a shutdown) kills a pool still draining
	// a minute later, and the next start keeps the jobs it left running
	// (survivors.go).
	DefaultDrain = 40 * time.Minute
	// DefaultAfterBound is afterBound's value: the budget, as a whole, of the
	// work after a drain. DefaultDrain plus DefaultAfterBound is the longest
	// a stop takes, which the installer's wait and its messages assume.
	DefaultAfterBound = 3 * time.Minute
	// DefaultHealthAddr is where the health endpoint listens, and so the
	// address whose binding is the single-instance lock.
	DefaultHealthAddr = "127.0.0.1:8737"

	// A 409 on session create is retried for conflictWindow: a stale session
	// of this Mac cleared in 21–39 s when measured.
	conflictWindow    = 3 * time.Minute
	conflictFirstWait = 3 * time.Second
	conflictMaxWait   = 30 * time.Second

	restartMin = 5 * time.Second
	restartMax = 5 * time.Minute
	// requestBudget bounds one scale set request with its retries, and the
	// Retry-After waits between them, which the client otherwise waits out
	// in full: a throttled message poll fails, its listener restarts, and the
	// project is unhealthy meanwhile, instead of silent and healthy.
	requestBudget = 5 * time.Minute

	watchdogEvery   = 30 * time.Second
	maxPingFailures = 3
	releaseEvery    = time.Hour
	authWindow      = 10 * time.Minute
	// A token read that fails at start is retried until one succeeds,
	// waiting tokenRetryFirst doubling to tokenRetryMax between reads.
	tokenRetryFirst = 2 * time.Second
	tokenRetryMax   = 5 * time.Minute
	deleteRetry     = 10 * time.Second
	drainPoll       = time.Second
	inUsePoll       = time.Second
	callTimeout     = 30 * time.Second
	// noJobLimit runners in a row that go away without reporting a job mark
	// the project unhealthy: its image or the runner is broken.
	noJobLimit = 3
)

// afterBound caps, as a whole, the work a drain does once its runners are
// gone or its bound has passed: stopping an in-flight start, removing the
// runners left, closing the session and deleting the scale set. Every project
// drains at once, so the drain bound plus afterBound is the longest a stop
// takes. A variable so tests can shorten it.
var afterBound = DefaultAfterBound

// visibleFor is how long GitHub's answer that a repository is private lets
// its runners start (project.vet): the longest a repository that turned
// public can still get a runner. A variable so tests can change it.
var visibleFor = time.Minute

// Config configures a Supervisor. Zero durations take their defaults.
type Config struct {
	// HealthAddr is bound first; binding it is the single-instance lock
	// (DefaultHealthAddr).
	HealthAddr string
	// DiscoverEvery is the discovery period (10 min).
	DiscoverEvery time.Duration
	// Drain bounds a drain, from its start to the last scale set delete
	// (DefaultDrain).
	Drain time.Duration
	// Probe serves OnlyRepo alone, under probe- names and the probe instance.
	Probe     bool
	OnlyRepo  string
	MarkerRef string
	// Instance labels this pool's containers ("main"). Probe mode always
	// uses "probe-<owner>".
	Instance string
	// Version and Commit are reported in the Snapshot.
	Version, Commit string
}

// TokenSource is the GitHub token the pool reads from gh. *ghauth.Source
// satisfies it.
type TokenSource interface {
	github.TokenSource
	// ReadErr is the error of the last read, nil once one succeeded. It
	// does not wait for a read in progress.
	ReadErr() error
}

// Docker is the part of the Docker API the pool uses. *client.Client
// satisfies it.
type Docker interface {
	runner.Docker
	image.Docker
	runnermount.Docker
	runnermount.TreeDocker
	runner.Execer
	Info(ctx context.Context, options client.InfoOptions) (client.SystemInfoResult, error)
}

// GitHub is the part of the GitHub client the pool uses. *github.Client
// satisfies it.
type GitHub interface {
	discovery.Source
	runnermount.ReleaseSource
	// QueuedJobs lists the queued jobs of a repository's newest runs, for
	// the queued-job watch (queued.go).
	QueuedJobs(ctx context.Context, full string) ([]github.QueuedJob, error)
	// Variables reads a repository's Actions variables, for the spillover
	// gate (spill.go).
	Variables(ctx context.Context, full string) (map[string]string, error)
}

// Session is an open message session of one scale set.
// *scaleset.MessageSessionClient satisfies it.
type Session interface {
	GetMessage(ctx context.Context, lastMessageID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error)
	DeleteMessage(ctx context.Context, messageID int) error
	AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error)
	Session() scaleset.RunnerScaleSetSession
	Close(ctx context.Context) error
}

// ScaleSets is the scale set API of one repository.
type ScaleSets interface {
	runner.JITSource
	runner.Registry
	GetRunnerScaleSet(ctx context.Context, runnerGroupID int, name string) (*scaleset.RunnerScaleSet, error)
	CreateRunnerScaleSet(ctx context.Context, ss *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	UpdateRunnerScaleSet(ctx context.Context, id int, ss *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	DeleteRunnerScaleSet(ctx context.Context, id int) error
	OpenSession(ctx context.Context, scaleSetID int, owner string) (Session, error)
}

// ClientFactory builds the scale set client of a repository (owner/name)
// with a token.
type ClientFactory func(repo, token string) (ScaleSets, error)

// NewClientFactory returns a ClientFactory over *scaleset.Client for the
// GitHub at baseURL ("" is https://github.com).
func NewClientFactory(baseURL string, opts ...scaleset.HTTPOption) ClientFactory {
	if baseURL == "" {
		baseURL = "https://github.com"
	}
	baseURL = strings.TrimRight(baseURL, "/")
	retry := scaleset.DefaultRetryConfig()
	retry.MaxElapsed = requestBudget
	opts = append([]scaleset.HTTPOption{scaleset.WithRetry(retry)}, opts...)
	return func(repo, token string) (ScaleSets, error) {
		c, err := scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
			GitHubConfigURL:     baseURL + "/" + repo,
			PersonalAccessToken: token,
			SystemInfo:          scaleset.SystemInfo{System: "shuntman"},
		}, opts...)
		if err != nil {
			return nil, err
		}
		return scaleSetClient{c}, nil
	}
}

type scaleSetClient struct{ *scaleset.Client }

func (c scaleSetClient) OpenSession(ctx context.Context, id int, owner string) (Session, error) {
	s, err := c.MessageSessionClient(ctx, id, owner)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Clock is time as the supervisor sees it; tests run it faster.
type Clock = runner.Clock

// Image is a project's job image and the user its jobs run as.
type Image struct{ Ref, User string }

// Deps are what the supervisor consumes. The function fields are seams with
// the real behaviour as their default.
type Deps struct {
	Docker  Docker
	GitHub  GitHub
	Token   TokenSource
	Clients ClientFactory
	Mirror  image.Mirror
	Clock   Clock
	Log     *slog.Logger
	// Host is the kind of machine (machine.HostOf); the zero value is macOS.
	Host machine.Host

	// Detect derives the machine and the runner architecture
	// (machine.Detect over Docker's Info).
	Detect func(ctx context.Context) (machine.Machine, string, error)
	// Mount ensures the newest runner mount (runnermount.Ensure).
	Mount func(ctx context.Context, arch string) (runnermount.Mount, error)
	// Prune removes the runner mounts other than the versions kept
	// (runnermount.Prune).
	Prune func(ctx context.Context, keep []string) error
	// Ensure makes a project's image available (image.Ensure).
	Ensure func(ctx context.Context, p discovery.Project) (string, error)
	// Check preflights an image with the mount and returns its run user,
	// never root (image.Preflight).
	Check func(ctx context.Context, ref string, m runnermount.Mount) (string, error)
	// Caffeinate keeps the Mac awake until stop is called
	// (caffeinate -i -w <pid>). Off macOS the default does nothing.
	Caffeinate func() (stop func(), err error)
	// Serve, if set, serves the health endpoint on the bound listener until
	// ctx is cancelled.
	Serve func(ctx context.Context, ln net.Listener)
	// Settings reads the settings file at start and on every watchdog tick:
	// the machine-wide cap on jobs and the docker VMs at once, and whether
	// the file was one the pool could not use, whose last valid settings stay
	// in force (config.File.Load). Nil: no cap, one docker VM.
	Settings func() (s config.Settings, invalid bool)
	// HostMem reads the host's physical memory in bytes
	// (machine.HostMemory), once at start: a job's memory share never counts
	// on more of it than there is (memoryPerJob). Nil or an error: the share
	// follows Docker alone.
	HostMem func() (int64, error)
	// VM runs the docker class's base VMs and job clones (dockerclass.go).
	// Nil: a docker-class project fails its setup.
	VM *vm.Backend
	// StateDir keeps the pool's state across runs: the docker bases' keys.
	StateDir string
	// Coreslot is the installed coreslot's path, "" when none was found;
	// Self is the pool's executable, which a request runs as `<Self> hold`.
	// Each docker VM waits for coreslot to admit its room before it starts
	// (internal/admit); without coreslot it starts at once.
	Coreslot, Self string
	// AdmitStart starts one coreslot request (admit.StartProc, the default).
	AdmitStart func(path string, args []string) (admit.Proc, error)
}

// Snapshot is the pool's state for the health endpoint and the heartbeat.
type Snapshot struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Machine string `json:"machine"`
	// Arch is the machine's architecture token (machine.LabelArch): the
	// heartbeat's fourth field. The health endpoint leaves it out.
	Arch  string `json:"-"`
	Slots int    `json:"slots"`
	InUse int    `json:"in_use"`
	Busy  int    `json:"busy"`
	// Free is the container slots a job could take now, within the cap on
	// jobs: the heartbeat's third field. The health endpoint leaves it out.
	Free int `json:"-"`
	// VMSlots and VMInUse are the docker class's VM slots, after the cap on
	// jobs, and those in use (docs/docker-class.md).
	VMSlots int  `json:"vm_slots"`
	VMInUse int  `json:"vm_in_use"`
	Docker  bool `json:"docker"`
	// Login is false while the last read of the token from gh failed: the
	// pool waits for gh and takes no jobs meanwhile.
	Login bool `json:"login"`
	Probe bool `json:"probe"`
	// Jobs is the cap on jobs from the settings file.
	Jobs     JobsHealth      `json:"jobs"`
	Projects []ProjectHealth `json:"projects"`
	// Redacted is set on the body /healthz serves without the pool's token:
	// each reason is cut to its Class, and images and stuck jobs are left out.
	Redacted bool `json:"redacted,omitempty"`
}

// ProjectHealth is one project's state. Healthy means its listener runs on an
// open session and its image passed the preflight.
type ProjectHealth struct {
	Repo     string `json:"repo"`
	Identity string `json:"identity"`
	Image    string `json:"image"`
	Reason   string `json:"reason"`
	// Class is the kind of Reason, one of a fixed set: starting, draining,
	// setup, down, image, preflight, vm, runners. Empty while healthy.
	Class   string `json:"class,omitempty"`
	Healthy bool   `json:"healthy"`
	// DockerClass marks the repository's docker-class project
	// (docs/docker-class.md), which no heartbeat advertises.
	DockerClass bool `json:"docker_class,omitempty"`
	// NotInstalled marks a docker-class entry without limactl (or, on Linux
	// and WSL2, without /dev/kvm): it serves no docker jobs, and that is no
	// fault (Healthy stays true).
	NotInstalled bool `json:"not_installed,omitempty"`
	// NotServed marks the /dev/kvm case in NotInstalled: Linux and WSL2
	// serve the docker class only with KVM.
	NotServed bool `json:"not_served,omitempty"`
	// Stuck is the jobs the queued-job watch reports (queued.go); absent
	// when there are none.
	Stuck []StuckJob `json:"stuck,omitempty"`
	// Coreslot is the entry's coreslot gate (internal/admit); absent on the
	// container class without coreslot, and before the class is set up.
	Coreslot *admit.Health `json:"coreslot,omitempty"`
}

// JobsHealth is the machine-wide cap on jobs, container jobs and docker VMs
// together ([jobs] max in config.toml). Max 0 is no cap beyond the slots.
// Error is "config" while the settings file is invalid; the last valid cap
// stays in force.
type JobsHealth struct {
	Max   int    `json:"max"`
	Error string `json:"error,omitempty"`
}

// Supervisor runs the pool; see Run.
type Supervisor struct {
	cfg  Config
	deps Deps
	log  *slog.Logger

	fatal     chan error
	reconcile chan struct{}
	// capacity asks capacities to advertise every project's capacity again.
	capacity chan struct{}
	// wake tells the heartbeat that the free slots crossed 0 (Wake).
	wake chan struct{}
	// wg counts the project goroutines: runs, drains and image refreshes.
	wg sync.WaitGroup

	mu      sync.Mutex
	life    context.Context // the projects' parent context, set by Run
	machine machine.Machine
	// arch is the machine's architecture token (machine.LabelArch), set by
	// Run beside machine.
	arch     string
	instance string
	slots    *runner.Slots
	// vmSlots is the docker class's slots, one per docker VM at a time;
	// dockerVMs is their number as read (readSettings).
	vmSlots   *runner.Slots
	dockerVMs int
	// jobs holds every container slot and VM slot taken, within the cap on
	// jobs; jobsMax is that cap as read, 0 for none, and configInvalid
	// whether the last read failed (readSettings).
	jobs          *runner.Slots
	jobsMax       int
	configInvalid bool
	// hostMem is the Mac's physical memory in bytes, 0 when unknown (Deps.HostMem).
	hostMem int64
	// admitsMiB is coreslot's last mem.admits_mib, read at admitsAt; zero
	// admitsAt for none (readAdmits).
	admitsMiB int64
	admitsAt  time.Time
	// vmLeak is set when a docker VM may still run (a delete, or the start-up
	// sweep, failed): no docker VM starts until a restart.
	vmLeak string
	mount  runnermount.Mount
	// mounting is held by each Deps.Mount after the start, so at most one
	// runs at a time (releases, remount).
	mounting sync.Mutex
	dockerOK bool
	projects map[string]*project // by project key: owner/name, plus dockerKey for the docker class
	// public lists, by project key, the projects drained because their
	// repository turned public, until the repository is served again.
	public map[string]ProjectHealth
	// survivors are the runners of a previous run still running at start, by
	// runner name (survivors.go).
	survivors map[string]*survivor
	// notServed lists what was logged as not served here (firstNotServed).
	notServed map[string]bool
	// markers is discovery's cache of marker reads, kept across passes.
	markers  *discovery.Cache
	tokenGen int
	lastAuth time.Time
}

// New returns a Supervisor; Run starts it.
func New(cfg Config, deps Deps) *Supervisor {
	if cfg.DiscoverEvery <= 0 {
		cfg.DiscoverEvery = defaultDiscoverEvery
	}
	if cfg.Drain <= 0 {
		cfg.Drain = DefaultDrain
	}
	if cfg.HealthAddr == "" {
		cfg.HealthAddr = DefaultHealthAddr
	}
	if cfg.Instance == "" {
		cfg.Instance = defaultInstance
	}
	if deps.Clock == nil {
		deps.Clock = runner.WallClock{}
	}
	if deps.Log == nil {
		deps.Log = slog.New(slog.DiscardHandler)
	}
	s := &Supervisor{
		cfg:       cfg,
		deps:      deps,
		log:       deps.Log,
		fatal:     make(chan error, 1),
		reconcile: make(chan struct{}, 1),
		capacity:  make(chan struct{}, 1),
		wake:      make(chan struct{}, 1),
		projects:  map[string]*project{},
		public:    map[string]ProjectHealth{},
		survivors: map[string]*survivor{},
		notServed: map[string]bool{},
	}
	s.markers = discovery.NewCache(s.deps.Clock.Now)
	if s.deps.Detect == nil {
		s.deps.Detect = s.detect
	}
	if s.deps.Mount == nil {
		s.deps.Mount = func(ctx context.Context, arch string) (runnermount.Mount, error) {
			return runnermount.Ensure(ctx, s.deps.Docker, s.deps.GitHub, arch)
		}
	}
	if s.deps.Prune == nil {
		s.deps.Prune = func(ctx context.Context, keep []string) error {
			return runnermount.Prune(ctx, s.deps.Docker, keep...)
		}
	}
	if s.deps.Ensure == nil {
		s.deps.Ensure = func(ctx context.Context, p discovery.Project) (string, error) {
			return image.Ensure(ctx, s.deps.Docker, s.deps.Mirror, p)
		}
	}
	if s.deps.Check == nil {
		s.deps.Check = s.checkImage
	}
	if s.deps.Caffeinate == nil {
		s.deps.Caffeinate = caffeinate
		if s.deps.Host != machine.Darwin {
			s.deps.Caffeinate = func() (func(), error) { return func() {}, nil }
		}
	}
	if s.deps.AdmitStart == nil {
		s.deps.AdmitStart = admit.StartProc
	}
	return s
}

// Run serves until ctx is cancelled, then drains every project and returns
// nil. It returns an error matching ErrTerminal for a cause that will not fix
// itself, and any other error when the pool must be restarted.
func (s *Supervisor) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.HealthAddr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return terminal("already running: %s is in use", s.cfg.HealthAddr)
		}
		// A loopback address that cannot be bound for another reason is a
		// configuration error.
		return terminal("binding the health address %s: %v", s.cfg.HealthAddr, err)
	}
	// The health endpoint answers from here on, through the drain, so a pool
	// that waits for its token says why.
	serving, stopServing := context.WithCancel(context.WithoutCancel(ctx))
	var served sync.WaitGroup
	if s.deps.Serve != nil {
		served.Go(func() { s.deps.Serve(serving, ln) })
	}
	defer func() {
		stopServing()
		_ = ln.Close()
		served.Wait()
	}()

	// The token cache is empty at start, so this reads it from gh. gh may
	// not produce one for a while (right after boot, or when its keychain
	// lookup times out on a stalled Mac), so the read is retried until it
	// succeeds; the heartbeat stays silent meanwhile.
	err = s.retryTokenRead(ctx, func() error {
		_, err := s.deps.Token.Token(ctx)
		return err
	})
	switch {
	case ctx.Err() != nil:
		return nil
	case err != nil:
		return fmt.Errorf("reading the GitHub token: %w", err)
	}
	m, arch, labelArch, err := s.CheckStart(ctx)
	if err != nil {
		return err
	}
	if s.cfg.Probe && s.cfg.OnlyRepo == "" {
		return terminal("probe mode needs the repository to serve")
	}
	instance := s.cfg.Instance
	if s.cfg.Probe {
		instance = "probe-" + m.Owner
	}
	if s.deps.VM != nil {
		// Every docker VM's name carries the instance, so a probe and the main pool never touch each
		// other's VMs.
		s.deps.VM.Instance = instance
		s.deps.VM.Log = s.log
	}
	var mount runnermount.Mount
	err = s.retryTokenRead(ctx, func() error {
		var err error
		mount, err = s.deps.Mount(ctx, arch)
		return err
	})
	if ctx.Err() != nil {
		return nil
	}
	if t := loginRejected(err); t != nil {
		return t
	}
	if err != nil {
		return fmt.Errorf("preparing the runner mount: %w", err)
	}
	s.mu.Lock()
	s.machine, s.arch, s.instance, s.mount = m, labelArch, instance, mount
	s.slots = runner.NewSlots(m.Slots)
	s.slots.OnChange(s.requestCapacity)
	s.dockerVMs = 1
	s.vmSlots = runner.NewSlots(s.dockerVMs)
	s.vmSlots.OnChange(s.requestCapacity)
	// Without a cap, every slot of both kinds: no limit beyond theirs.
	s.jobs = runner.NewSlots(m.Slots + s.dockerVMs)
	s.slots.Within(s.jobs)
	s.vmSlots.Within(s.jobs)
	s.dockerOK = true
	s.mu.Unlock()
	if s.deps.HostMem != nil {
		mem, err := s.deps.HostMem()
		if err != nil {
			s.log.Warn("reading the host's memory; a job's memory share follows Docker alone", "error", err.Error())
		}
		s.mu.Lock()
		s.hostMem = max(mem, 0)
		s.mu.Unlock()
	}
	s.readSettings()
	s.log.Info("a job's share", "memory_gib", s.memoryPerJob()>>30, "cpus", s.cpusPerJob(), "host_memory_gib", s.hostMem>>30)
	// The pid lets the installer tell this process's lines in the shared log
	// from an earlier run's: it must not send a second SIGTERM to a pool that
	// is already draining (cmd/shuntman restores the default action after the
	// first, so a second one kills it).
	s.log.Info("pool starting", "pid", os.Getpid(), "machine", m.Name, "slots", m.Slots, "instance", instance, "runner", mount.Version, "probe", s.cfg.Probe)
	s.prune(ctx)
	if err := s.sweep(ctx); err != nil {
		return err
	}
	s.sweepVMs(ctx)

	// The projects live on until they are drained, so a SIGTERM (ctx) does
	// not cancel them; life ends after the drain.
	life, stopLife := context.WithCancel(context.WithoutCancel(ctx))
	defer stopLife()
	s.mu.Lock()
	s.life = life
	s.mu.Unlock()
	var bg sync.WaitGroup
	start := bg.Go
	exits := subscribeHook{Docker: s.deps.Docker, onSubscribe: s.requestReconcile}
	start(func() { runner.WatchExits(life, exits, instance, s.exited) })
	start(func() { s.watchdog(life) })
	start(func() { s.watchQueued(life) })
	start(func() { s.capacities(life) })
	start(func() { s.releases(life, arch) })
	start(func() { s.caffeinate(life) })
	if s.deps.Coreslot != "" {
		start(func() { s.readAdmits(life) })
	}

	err = s.loop(ctx, life, stopLife)

	stopLife()
	s.wg.Wait()
	s.closeSessions()
	bg.Wait()
	return err
}

// retryTokenRead calls f until it returns an error that is not a failed token
// read, waiting tokenRetryFirst doubling to tokenRetryMax between calls. It has
// no deadline: a read can fail for longer than any window (one gh call that
// hung for 26 minutes once used up a two-minute one on its own), and gh logged
// in again recovers the pool without a restart. A token rejection
// (ErrUnauthorized after the GitHub client's own re-read) is never retried: it
// returns at once. It returns f's last error, or nil once ctx ends.
func (s *Supervisor) retryTokenRead(ctx context.Context, f func() error) error {
	wait := tokenRetryFirst
	for {
		err := f()
		if !isTokenRead(err) {
			return err
		}
		s.log.Warn("gh gives no token; retrying (run gh auth login if gh is logged out)", "error", err.Error(), "in", wait)
		select {
		case <-ctx.Done():
			return nil
		case <-s.deps.Clock.After(wait):
		}
		wait = min(wait*2, tokenRetryMax)
	}
}

// loop runs discovery until ctx ends or a fatal error arrives. Until a pass
// has succeeded (a listing failed at start, say), the next pass comes after
// firstDiscoverRetry, doubling up to the discovery period.
func (s *Supervisor) loop(ctx, life context.Context, stopLife context.CancelFunc) error {
	served := s.discover(ctx, life)
	retry := min(firstDiscoverRetry, s.cfg.DiscoverEvery)
	for {
		next := s.cfg.DiscoverEvery
		if !served {
			next = retry
			retry = min(retry*2, s.cfg.DiscoverEvery)
		}
		select {
		case <-ctx.Done():
			return s.shutdown(life, stopLife)
		case err := <-s.fatal:
			return err
		case <-s.deps.Clock.After(next):
			if s.discover(ctx, life) {
				served = true
			}
		}
	}
}

// shutdown drains every project. A fatal error during the drain aborts it.
func (s *Supervisor) shutdown(life context.Context, stopLife context.CancelFunc) error {
	s.log.Info("stopping: draining every project")
	deadline := s.deps.Clock.Now().Add(s.cfg.Drain)
	s.mu.Lock()
	for _, pr := range s.projects {
		s.drainLocked(life, pr, deadline)
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		s.log.Info("drained")
		return nil
	case err := <-s.fatal:
		stopLife()
		<-done
		return err
	}
}

// readSettings reads the settings file (Deps.Settings) and applies the cap
// on jobs to the slots of both kinds together, and the docker VMs to the VM
// slots: at start and on every watchdog tick, so an edit of the settings file
// takes effect without a restart. A lowered cap stops no job or VM: it only
// starts none until enough have ended.
func (s *Supervisor) readSettings() {
	if s.deps.Settings == nil {
		return
	}
	set, invalid := s.deps.Settings()
	n, vms := set.JobsMax, max(set.DockerVMs, 1)
	s.mu.Lock()
	s.configInvalid = invalid
	changed := n != s.jobsMax || vms != s.dockerVMs
	s.jobsMax, s.dockerVMs = n, vms
	limit := s.machine.Slots + vms
	s.mu.Unlock()
	if !changed {
		return
	}
	if n > 0 {
		limit = n
	}
	s.vmSlots.SetCap(vms)
	s.jobs.SetCap(limit)
	s.log.Info("cap on jobs", "max", n, "slots", s.slots.Cap(), "docker_vms", s.vmSlots.Cap(), "job_memory_gib", s.memoryPerJob()>>30, "job_cpus", s.cpusPerJob())
	s.requestCapacity()
}

// cpusPerJob is the CPUs one container job may use (JobCPUs). The docker VM
// keeps its own CPUs and counts as one job. The pool never starts with fewer
// than 1 slot.
func (s *Supervisor) cpusPerJob() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	jobs := s.jobsAtOnceLocked()
	return JobCPUs(s.machine.FP.CPUs, jobs, JobMemory(s.machine.FP.Mem, s.hostMem, s.moreVMsGiBLocked(), jobs))
}

// gibPerCPU is the memory a job's limit holds for each CPU it is given.
const gibPerCPU = 2

// JobCPUs is the CPU quota of one of jobs container jobs running at once,
// whose memory limit is memory bytes:
//
//	max(1, min(floor(cpus / jobs), floor(memory GiB / 2)))
//
// The Docker VM's CPUs are shared, so all jobs together never ask for more
// than there are. A job sizes its workers by the CPUs it sees: jest starts
// os.availableParallelism() - 1 of them, and that follows the quota. Each
// worker needs memory, so a job never gets more CPUs than its memory backs:
// 10 cores beside 4 GiB start 9 workers that the cgroup's OOM killer then
// takes.
func JobCPUs(cpus, jobs int, memory int64) int {
	return max(min(cpus/max(jobs, 1), int(memory>>30)/gibPerCPU), 1)
}

// jobsAtOnceLocked is how many container jobs can run at once: the cap on
// jobs, never more than the slots. The pool never starts with fewer than 1 slot.
func (s *Supervisor) jobsAtOnceLocked() int {
	if s.jobsMax > 0 {
		return min(s.jobsMax, s.machine.Slots)
	}
	return s.machine.Slots
}

// memoryPerJob is the memory limit of one container job (JobMemory).
func (s *Supervisor) memoryPerJob() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return JobMemory(s.machine.FP.Mem, s.hostMem, s.moreVMsGiBLocked(), s.jobsAtOnceLocked())
}

// moreVMsGiBLocked is the Mac's memory that the docker VMs beyond the first
// take, which no container job's share may count on ([docker] vms). The first
// VM's is not counted.
func (s *Supervisor) moreVMsGiBLocked() int64 {
	if s.deps.VM == nil {
		return 0
	}
	return int64(max(s.dockerVMs-1, 0) * s.deps.VM.MemoryGiB)
}

// What a job's memory share leaves alone, in GiB: of the Docker VM, what
// Slots leaves to Docker itself; of the Mac, room for macOS and its apps. The
// docker class's VM counts as one of the jobs.
const (
	dockerReserveGiB = machine.VMReserveGiB
	hostReserveGiB   = machine.HostReserveGiB
	jobMemoryMinGiB  = 4 // what every job had before the share: never less
)

// JobMemory is the memory limit of one of jobs container jobs running at once:
//
//	max(4 GiB, floor(min(Docker VM GiB - 2, Mac GiB - 8 - moreVMsGiB) / jobs))
//
// with both sizes rounded to the nearest GiB as Slots rounds them (Docker
// Desktop reports MemTotal slightly below its slider). The Docker VM term
// keeps all jobs inside the VM; the Mac's term keeps them inside the Mac when
// the VM is given nearly all of it, since the VM keeps the memory its guests
// touch, and beside the docker VMs beyond the first (moreVMsGiB), which take
// the Mac's memory outside Docker. hostBytes 0 (unknown) leaves the Mac's
// term out.
func JobMemory(dockerBytes, hostBytes, moreVMsGiB int64, jobs int) int64 {
	const gib = 1 << 30
	avail := (dockerBytes+gib/2)/gib - dockerReserveGiB
	if hostBytes > 0 {
		avail = min(avail, (hostBytes+gib/2)/gib-hostReserveGiB-moreVMsGiB)
	}
	return max(avail/int64(max(jobs, 1)), jobMemoryMinGiB) * gib
}

// FailOnLoginLoss ends Run with a terminal error if err means the GitHub login
// is gone (a token GitHub refuses after it was read again), the same
// classification every other GitHub call of the pool gets. It reports whether
// it did. Callers outside the supervisor, such as the heartbeat, use it so that
// a lost login ends the process with exit 0 instead of being logged forever. A
// token gh cannot give is not a lost login: the caller's next attempt reads it
// again.
func (s *Supervisor) FailOnLoginLoss(err error) bool {
	t := loginRejected(err)
	if t == nil {
		return false
	}
	s.fail(t)
	return true
}

// fail reports a fatal error to Run; the first one wins.
func (s *Supervisor) fail(err error) {
	select {
	case s.fatal <- err:
	default:
	}
}

func (s *Supervisor) requestReconcile() {
	select {
	case s.reconcile <- struct{}{}:
	default:
	}
}

// discover runs one discovery pass and applies it: a new project starts, a
// project positively gone (absent, public, without a valid marker) drains, a
// project whose repository errored is left exactly as it is, and a failed
// listing changes nothing, unless it failed because the login is gone. It
// reports whether the listing succeeded.
func (s *Supervisor) discover(ctx, life context.Context) bool {
	res, err := discovery.Discover(ctx, s.deps.GitHub, discovery.Options{OnlyRepo: s.cfg.OnlyRepo, MarkerRef: s.cfg.MarkerRef, Cache: s.markers}, s.log)
	if err != nil {
		if ctx.Err() != nil {
			return false
		}
		if t := loginRejected(err); t != nil {
			s.fail(t)
			return false
		}
		s.log.Warn("discovery failed; keeping the current projects", "error", err.Error())
		return false
	}
	want := map[string]bool{}
	s.mu.Lock()
	arch := s.arch
	s.mu.Unlock()
	admitted := res.Projects[:0:0]
	for _, p := range res.Projects {
		// The marker's "arch" keeps a repository off the machines of other
		// architectures: a project it does not admit stays out, so a running
		// one drains like a repository that left discovery.
		if !p.Marker.Admits(arch) {
			if s.firstNotServed(p.Repo + "\x00arch") { // once per run, apart from the docker class's line
				s.log.Info("not served here: the marker's arch lists "+strings.Join(p.Marker.Arch, ", "), "repo", p.Repo)
			}
			continue
		}
		admitted = append(admitted, p)
	}
	res.Projects = admitted
	for _, p := range res.Projects {
		want[p.Repo] = true
		want[p.Repo+dockerKey] = s.servesDocker(p)
	}
	errored := map[string]bool{}
	for _, r := range res.Errored {
		errored[r] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, pr := range s.projects {
		if want[key] || errored[pr.repo] || pr.isDraining() {
			continue
		}
		pr.log.Info("the project left discovery; draining")
		s.drainLocked(life, pr, s.deps.Clock.Now().Add(s.cfg.Drain))
	}
	for _, p := range res.Projects {
		s.applyLocked(life, p, false)
		if s.servesDocker(p) {
			s.applyLocked(life, p, true)
		}
	}
	return true
}

// applyLocked starts the project of p's class, or refreshes it.
func (s *Supervisor) applyLocked(life context.Context, p discovery.Project, docker bool) {
	key := p.Repo
	if docker {
		key += dockerKey
	}
	pr := s.projects[key]
	switch {
	case pr == nil || pr.isFailed():
		s.startLocked(life, p, docker)
	case pr.isDraining():
		// It starts again on the first pass after its drain ends.
	default:
		s.goLocked(func() { pr.refresh(p) }, pr.claimRefresh())
	}
}

func (s *Supervisor) startLocked(life context.Context, p discovery.Project, docker bool) {
	pr := newProject(s, life, p, docker)
	if old := s.projects[pr.key]; old != nil {
		old.cancel() // a failed project; its goroutine has returned
	}
	delete(s.public, pr.key)
	s.projects[pr.key] = pr
	pr.log.Info("serving the project")
	s.goLocked(pr.run, true)
	s.goLocked(pr.spill, !docker)
}

func (s *Supervisor) drainLocked(life context.Context, pr *project, deadline time.Time) {
	if !pr.markDraining() {
		return
	}
	s.goLocked(func() {
		if pr.drain(life, deadline) {
			h := pr.health()
			s.mu.Lock()
			if s.projects[pr.key] == pr {
				delete(s.projects, pr.key)
				if pr.isPublic() {
					s.public[pr.key] = ProjectHealth{Repo: h.Repo, Identity: h.Identity, Image: h.Image, Reason: h.Reason, DockerClass: h.DockerClass}
				}
			}
			s.mu.Unlock()
		}
	}, true)
}

// requestDrain drains a project from its own goroutine's request, such as a
// repository found public (a drain already running then ends at once).
func (s *Supervisor) requestDrain(pr *project) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.projects[pr.key] == pr && s.life != nil {
		s.drainLocked(s.life, pr, s.deps.Clock.Now().Add(s.cfg.Drain))
	}
}

// goLocked runs f as a project goroutine if ok.
func (s *Supervisor) goLocked(f func(), ok bool) {
	if ok {
		s.wg.Go(f)
	}
}

// closeSessions closes every session still open, after the projects stopped
// without a drain. Scale sets are left for the next start.
func (s *Supervisor) closeSessions() {
	s.mu.Lock()
	prs := s.projectList()
	s.mu.Unlock()
	for _, pr := range prs {
		pr.closeSession(context.Background())
	}
}

func (s *Supervisor) projectList() []*project {
	prs := make([]*project, 0, len(s.projects))
	for _, pr := range s.projects {
		prs = append(prs, pr)
	}
	slices.SortFunc(prs, func(a, b *project) int { return strings.Compare(a.key, b.key) })
	return prs
}

// exited releases the slot of a runner whose container died. Runner names are
// unique, so only the survivor entry or the scaler holding it releases.
func (s *Supervisor) exited(name string) {
	if s.releaseSurvivor(name) {
		s.log.Info("a runner left from the previous run exited", "runner", name)
		return
	}
	for _, sc := range s.scalers() {
		sc.Exited(name)
	}
}

// scalers are the container class's scalers, whose runners have containers:
// a docker-class runner has none, so no die event or reconcile releases it.
func (s *Supervisor) scalers() []*runner.Scaler {
	s.mu.Lock()
	prs := s.projectList()
	s.mu.Unlock()
	var out []*runner.Scaler
	for _, pr := range prs {
		if sc := pr.getScaler(); sc != nil && !pr.docker {
			out = append(out, sc)
		}
	}
	return out
}

// authFailure counts an authentication failure of a client built with token
// generation gen. The first drops the cached token so the next client reads
// it again; a second within authWindow is terminal. A failure of a token that
// was already replaced does not count.
func (s *Supervisor) authFailure(gen int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen < s.tokenGen {
		return nil
	}
	now := s.deps.Clock.Now()
	if !s.lastAuth.IsZero() && now.Sub(s.lastAuth) < authWindow {
		return terminal("gh login rejected: GitHub refused the token twice within %s; run gh auth login", authWindow)
	}
	s.lastAuth = now
	s.tokenGen++
	s.deps.Token.Invalidate()
	s.log.Warn("GitHub refused the token; reading it again")
	return nil
}

// newClient builds a repository's scale set client with the current token
// and returns the token generation it was built with.
func (s *Supervisor) newClient(ctx context.Context, repo string) (ScaleSets, int, error) {
	s.mu.Lock()
	gen := s.tokenGen
	s.mu.Unlock()
	tok, err := s.deps.Token.Token(ctx)
	if err != nil {
		// The token is cached, so a read happens only after a refusal
		// dropped it. A read that fails is retried with the listener's
		// restart, or with the project's on the next discovery pass.
		return nil, gen, fmt.Errorf("building the scale set client: %w", err)
	}
	c, err := s.deps.Clients(repo, tok)
	if err != nil {
		return nil, gen, fmt.Errorf("building the scale set client: %w", err)
	}
	return c, gen, nil
}

func (s *Supervisor) currentMount() runnermount.Mount {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mount
}

// Snapshot returns the pool's current state.
func (s *Supervisor) Snapshot() Snapshot {
	s.mu.Lock()
	snap := Snapshot{
		Version: s.cfg.Version,
		Commit:  s.cfg.Commit,
		Machine: s.machine.Name,
		Arch:    s.arch,
		Docker:  s.dockerOK,
		Login:   s.deps.Token == nil || s.deps.Token.ReadErr() == nil,
		Probe:   s.cfg.Probe,
	}
	snap.Jobs.Max = s.jobsMax
	if s.configInvalid {
		snap.Jobs.Error = "config"
	}
	slots, vmSlots := s.slots, s.vmSlots
	prs := s.projectList()
	var gone []ProjectHealth
	for _, key := range slices.Sorted(maps.Keys(s.public)) {
		if s.projects[key] == nil {
			gone = append(gone, s.public[key])
		}
	}
	s.mu.Unlock()
	if slots != nil {
		snap.Slots, snap.Free, snap.InUse, snap.Busy = slots.Cap(), s.free(slots), slots.InUse(), slots.Busy()
	}
	if vmSlots != nil {
		snap.VMSlots, snap.VMInUse = vmSlots.Cap(), vmSlots.InUse()
	}
	for _, pr := range prs {
		snap.Projects = append(snap.Projects, pr.health())
	}
	snap.Projects = append(snap.Projects, gone...)
	return snap
}

// caffeinate keeps the Mac awake while any slot, a docker VM's included, is in
// use. JobStarted reaches
// the listener late, so slots in use, not busy runners, are the signal.
func (s *Supervisor) caffeinate(ctx context.Context) {
	var stop func()
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	for {
		inUse := s.slots.InUse() + s.vmSlots.InUse()
		switch {
		case inUse > 0 && stop == nil:
			st, err := s.deps.Caffeinate()
			if err != nil {
				s.log.Warn("starting caffeinate", "error", err.Error())
			} else {
				stop = st
			}
		case inUse == 0 && stop != nil:
			stop()
			stop = nil
		}
		select {
		case <-ctx.Done():
			return
		case <-s.deps.Clock.After(inUsePoll):
		}
	}
}

func caffeinate() (func(), error) {
	cmd := exec.Command("caffeinate", "-i", "-w", strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}, nil
}

// firstNotServed reports whether key is reported as not served here for the
// first time in this run: a repository's docker class off macOS, or the
// repository plus "\x00arch" when its marker's "arch" leaves this machine out.
func (s *Supervisor) firstNotServed(repo string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	first := !s.notServed[repo]
	s.notServed[repo] = true
	return first
}

// checkLimits refuses a Docker that cannot apply a job's limits: Docker
// drops --memory and --pids-limit with only a warning when the cgroup
// controller is missing, and fails every create with --cpus without CPU CFS.
// No adversary: a precondition like the slots, not a control. It stops the
// owner's own jobs from running unbounded on a shared host by mistake; its
// anchor is docker info, which only the daemon's root operator can change.
// Docker Desktop reports all three.
func (s *Supervisor) checkLimits(ctx context.Context) error {
	info, err := s.info(ctx)
	if err != nil {
		return fmt.Errorf("reading Docker's limits: %w", err)
	}
	var missing []string
	for _, c := range []struct {
		name string
		ok   bool
	}{{"memory", info.MemoryLimit}, {"pids", info.PidsLimit}, {"CPU quota", info.CPUCfsQuota}} {
		if !c.ok {
			missing = append(missing, c.name)
		}
	}
	if len(missing) > 0 {
		return terminal("Docker cannot apply the job limits: the memory, pids or CPU quota cgroup controller is missing (%s); see the runbook", strings.Join(missing, ", "))
	}
	return nil
}

// CheckStart is the pool's start-up check: it derives the machine, its runner
// architecture and that architecture's label token, and refuses a host name
// without letters or digits, an architecture without runners, Docker with no
// slot and Docker that cannot apply the job limits. A refusal matches
// ErrTerminal; any other error, such as Docker not answering, is one a
// restart may fix. Run calls it, and so does print-defaults.
func (s *Supervisor) CheckStart(ctx context.Context) (m machine.Machine, arch, labelArch string, err error) {
	m, arch, err = s.deps.Detect(ctx)
	if errors.Is(err, machine.ErrHostName) {
		fix := "set a host name with letters or digits (hostnamectl set-hostname, or [network] hostname in /etc/wsl.conf)"
		if s.deps.Host == machine.Darwin {
			fix = "set a LocalHostName with letters or digits in System Settings > General > Sharing"
		}
		return m, "", "", terminal("%v: %s", err, fix)
	}
	if err != nil {
		return m, "", "", fmt.Errorf("detecting the machine: %w", err)
	}
	if labelArch, err = machine.LabelArch(arch); err != nil {
		return m, "", "", terminal("%v", err)
	}
	if m.Slots < 1 {
		need := "one slot needs 6 GB of memory and 2 CPUs; raise the Docker VM's memory limit"
		switch s.deps.Host {
		case machine.Linux:
			need = "on Linux one slot needs 12 GB of memory and 2 CPUs, since 8 GB stays with the host"
		case machine.WSL:
			need = "one slot needs 6 GB of memory and 2 CPUs in the WSL VM; raise memory= and processors= in .wslconfig"
		}
		return m, "", "", terminal("Docker gives the pool %.1f GB of memory and %d CPUs, too little for one runner slot: %s",
			float64(m.FP.Mem)/(1<<30), m.FP.CPUs, need)
	}
	return m, arch, labelArch, s.checkLimits(ctx)
}

// detect is the default Deps.Detect.
func (s *Supervisor) detect(ctx context.Context) (machine.Machine, string, error) {
	var arch string
	m, err := machine.Detect(ctx, s.deps.Host, func(ctx context.Context) (machine.Fingerprint, error) {
		info, err := s.info(ctx)
		if err != nil {
			return machine.Fingerprint{}, err
		}
		arch = info.Architecture
		return fingerprintOf(info), nil
	})
	if err != nil {
		return machine.Machine{}, "", err
	}
	runnerArch, err := machine.RunnerArch(arch)
	if err != nil {
		return machine.Machine{}, "", terminal("%v", err)
	}
	return m, runnerArch, nil
}

// prune removes the runner mounts no project uses: it keeps the newest and
// every older one a project still runs on.
func (s *Supervisor) prune(ctx context.Context) {
	s.mu.Lock()
	keep := []string{s.mount.Version}
	prs := s.projectList()
	s.mu.Unlock()
	for _, pr := range prs {
		if v := pr.mountVersion(); v != "" && !slices.Contains(keep, v) {
			keep = append(keep, v)
		}
	}
	if err := s.deps.Prune(ctx, keep); err != nil {
		s.log.Warn("pruning old runner mounts", "error", err.Error())
	}
}

// checkImage is the default Deps.Check.
func (s *Supervisor) checkImage(ctx context.Context, ref string, m runnermount.Mount) (string, error) {
	user, _, err := image.Preflight(ctx, s.deps.Docker, ref, m)
	if err != nil {
		return "", fmt.Errorf("preflight failed: %w", err)
	}
	return user, nil
}

// subscribeHook asks for a reconcile whenever WatchExits subscribes: die
// events lost while the stream was down (a Docker restart) are then found by
// comparing the held runners with the live containers.
type subscribeHook struct {
	runner.Docker
	onSubscribe func()
}

func (h subscribeHook) Events(ctx context.Context, o client.EventsListOptions) client.EventsResult {
	res := h.Docker.Events(ctx, o)
	h.onSubscribe()
	return res
}

var _ Docker = (*client.Client)(nil)
var _ GitHub = (*github.Client)(nil)
var _ Session = (*scaleset.MessageSessionClient)(nil)
var _ ScaleSets = scaleSetClient{}
