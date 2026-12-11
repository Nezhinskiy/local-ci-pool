package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/shuntman/shuntman/internal/discovery"
	"github.com/shuntman/shuntman/internal/health"
	"github.com/shuntman/shuntman/internal/heartbeat"
	"github.com/shuntman/shuntman/internal/machine"
	"github.com/shuntman/shuntman/internal/supervisor"
)

// Exit codes. The service manager restarts the pool on a non-zero status only
// (launchd's KeepAlive { SuccessfulExit = false }, systemd's
// Restart=on-failure), so a cause that restarting cannot fix
// exits 0: a token GitHub refuses after it was read again, a second pool, too
// few resources for one slot, a bad host name. A token gh cannot give is none
// of those: the supervisor waits for it and never returns for it.
const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
	// exitNotRunning is status finding nothing at the health address.
	exitNotRunning = 3
)

const usage = `usage: shuntman <command>

commands:
  run [--probe --only-repo OWNER/NAME [--marker-ref BRANCH] [--health-addr ADDR]]
                 serve the private repositories that opted in
  status [--json] [--health-addr ADDR]  show the running pool's state
  status --machines [--json]
                 show every machine of the pool, from the repositories' heartbeats
  forget         delete this machine's heartbeat variable from every repository
  version        print the version and the commit
  print-defaults print the built-in defaults as JSON
  hold           (internal) wait as a coreslot request's command
`

// pool is the supervisor as run needs it. *supervisor.Supervisor satisfies it.
type pool interface {
	Run(ctx context.Context) error
	Snapshot() supervisor.Snapshot
	FailOnLoginLoss(err error) bool
	Wake() <-chan struct{}
}

// varWriter writes the heartbeat variables. *github.Client satisfies it.
type varWriter = heartbeat.VarWriter

// varDeleter removes a repository variable; a missing one counts as success.
// *github.Client satisfies it.
type varDeleter interface {
	DeleteVariable(ctx context.Context, repo, name string) error
}

// varReader reads a repository's variables. *github.Client satisfies it.
type varReader interface {
	Variables(ctx context.Context, repo string) (map[string]string, error)
}

// forgetter is what forget and the fleet view consume: the repositories to
// look at, and the way to delete and to read variables.
type forgetter struct {
	source  discovery.Source
	deleter varDeleter
	vars    varReader
}

// services are the seams between the command line and the outside world; main
// passes the real ones and the tests pass fakes.
type services struct {
	newPool      func(cfg supervisor.Config, log *slog.Logger) (pool, varWriter, error)
	newForgetter func() (forgetter, error)
	// localName is this machine's name (machine.LocalName).
	localName func(ctx context.Context) (string, error)
	// startDeps are what the pool's start-up check reads, found as the
	// service finds them.
	startDeps func() (supervisor.Deps, error)
	// fetchHealth asks the health endpoint at addr for the pool's state. It
	// returns the status and the body for any answer, and an error only when
	// nothing answers.
	fetchHealth func(ctx context.Context, addr string) (status int, body []byte, err error)
	// goos is the OS the client runs on, the pool's own (runtime.GOOS): status
	// words its hints for it.
	goos string
	// now is the time the fleet view judges heartbeats at.
	now func() time.Time
}

// run executes one command line and returns the process exit code.
func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, svc services) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return exitUsage
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "run":
		return cmdRun(ctx, rest, stderr, svc)
	case "status":
		return cmdStatus(ctx, rest, stdout, stderr, svc)
	case "forget":
		return cmdForget(ctx, rest, stdout, stderr, svc)
	case "version":
		if len(rest) != 0 {
			return usageError(stderr, "version takes no arguments")
		}
		ver, rev := buildIdentity()
		_, _ = fmt.Fprintf(stdout, "%s %s\n", ver, rev)
		return exitOK
	case "print-defaults":
		if len(rest) != 0 {
			return usageError(stderr, "print-defaults takes no arguments")
		}
		return cmdPrintDefaults(ctx, stdout, stderr, svc)
	case "hold":
		if len(rest) != 0 {
			return usageError(stderr, "hold takes no arguments")
		}
		return hold(os.Getenv, stdin, stdout)
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, usage)
		return exitOK
	}
	return usageError(stderr, fmt.Sprintf("unknown command %q", cmd))
}

func usageError(stderr io.Writer, msg string) int {
	_, _ = fmt.Fprintf(stderr, "shuntman: %s\n\n%s", msg, usage)
	return exitUsage
}

// defaults are what the installer reads from the pool rather than keep a
// copy of: its wait for a stopping pool must exceed the longest stop (the
// drain plus the work after it), it probes the health address, and it names
// this machine and its slots as the pool's start-up check finds them
// (supervisor.Supervisor.CheckStart): zero when the check refused before it
// derived them, with Reason, the refusal.
type defaults struct {
	StopSeconds int    `json:"stop_seconds"`
	HealthAddr  string `json:"health_addr"`
	Slots       int    `json:"slots"`
	Machine     string `json:"machine"`
	Reason      string `json:"reason,omitempty"`
}

// cmdPrintDefaults runs the pool's start-up check. A refusal is printed as
// the reason; any other error, such as Docker not answering, is one waiting
// may fix, and exits 1 with nothing printed on stdout.
func cmdPrintDefaults(ctx context.Context, stdout, stderr io.Writer, svc services) int {
	d := defaults{
		StopSeconds: int((supervisor.DefaultDrain + supervisor.DefaultAfterBound).Seconds()),
		HealthAddr:  supervisor.DefaultHealthAddr,
	}
	deps, err := svc.startDeps()
	if err == nil {
		var m machine.Machine
		m, _, _, err = supervisor.New(supervisor.Config{}, deps).CheckStart(ctx)
		d.Slots, d.Machine = m.Slots, m.Name
		if errors.Is(err, supervisor.ErrTerminal) {
			d.Reason, err = err.Error(), nil
		}
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "shuntman: %v\n", err)
		return exitError
	}
	b, _ := json.Marshal(d)
	_, _ = fmt.Fprintf(stdout, "%s\n", b)
	return exitOK
}

// checkHealthAddr accepts a loopback host and a port from 1 to 65535. The
// endpoint shows what the pool is doing and must not face the network.
func checkHealthAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("--health-addr %q is not host:port: %v", addr, err)
	}
	if !health.LoopbackHost(host) {
		return fmt.Errorf("--health-addr %q: the host must be localhost or a loopback address", addr)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("--health-addr %q: the port must be a number from 1 to 65535", addr)
	}
	return nil
}

func newLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

func cmdRun(ctx context.Context, args []string, stderr io.Writer, svc services) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	probe := fs.Bool("probe", false, "serve one repository under probe names")
	onlyRepo := fs.String("only-repo", "", "with --probe: the repository (OWNER/NAME) to serve")
	markerRef := fs.String("marker-ref", "", "with --probe: read the marker at this branch instead of the default branch")
	healthAddr := fs.String("health-addr", supervisor.DefaultHealthAddr, "with --probe: health endpoint address; binding it is the single-instance lock")
	if err := fs.Parse(args); err != nil {
		return usageError(stderr, err.Error())
	}
	switch {
	case fs.NArg() != 0:
		return usageError(stderr, fmt.Sprintf("unexpected argument %q", fs.Arg(0)))
	case *probe && *onlyRepo == "":
		return usageError(stderr, "--probe needs --only-repo")
	case !*probe && (*onlyRepo != "" || *markerRef != ""):
		return usageError(stderr, "--only-repo and --marker-ref belong to --probe")
	case !*probe && flagSet(fs, "health-addr"):
		// The default address is the lock that keeps a second main instance
		// from starting; one that skipped it would sweep the installed pool's
		// containers. A probe has its own instance label.
		return usageError(stderr, "--health-addr belongs to --probe")
	}
	if err := checkHealthAddr(*healthAddr); err != nil {
		return usageError(stderr, err.Error())
	}

	log := newLogger(stderr)
	ver, rev := buildIdentity()
	p, vars, err := svc.newPool(supervisor.Config{
		HealthAddr: *healthAddr,
		Probe:      *probe,
		OnlyRepo:   *onlyRepo,
		MarkerRef:  *markerRef,
		Version:    ver,
		Commit:     rev,
	}, log)
	if err != nil {
		log.Error("setting up the pool", "error", err.Error())
		return exitError
	}

	// The heartbeat lives and dies with the pool's signal context, not with
	// the drain: once the pool is told to stop it claims no new jobs, so it
	// stops advertising itself at once.
	hbCtx, stopHeartbeat := context.WithCancel(ctx)
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		heartbeat.Run(hbCtx, heartbeat.Config{
			Every:    heartbeat.Every,
			Snapshot: p.Snapshot,
			Wake:     p.Wake(),
			Vars:     vars,
			Fatal:    p.FailOnLoginLoss,
			Log:      log,
		})
	}()
	runErr := p.Run(ctx)
	stopHeartbeat()
	<-hbDone

	switch {
	case runErr == nil:
		log.Info("stopped")
		return exitOK
	case errors.Is(runErr, supervisor.ErrTerminal):
		log.Error("terminal: " + runErr.Error())
		return exitOK
	}
	log.Error("exiting so that the service manager starts the pool again", "error", runErr.Error())
	return exitError
}

// flagSet reports whether the flag was given on the command line.
func flagSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

// discover sets up the GitHub side and runs one-shot discovery; false once it
// has logged why it could not.
func discover(ctx context.Context, svc services, log *slog.Logger) (forgetter, discovery.Result, bool) {
	f, err := svc.newForgetter()
	if err != nil {
		log.Error("setting up", "error", err.Error())
		return forgetter{}, discovery.Result{}, false
	}
	res, err := discovery.Discover(ctx, f.source, discovery.Options{}, log)
	if err != nil {
		log.Error("discovering the repositories", "error", err.Error())
		return forgetter{}, discovery.Result{}, false
	}
	return f, res, true
}

func cmdForget(ctx context.Context, args []string, stdout, stderr io.Writer, svc services) int {
	if len(args) != 0 {
		return usageError(stderr, "forget takes no arguments")
	}
	log := newLogger(stderr)
	self, err := svc.localName(ctx)
	if err != nil {
		log.Error("reading the machine name", "error", err.Error())
		return exitError
	}
	name, err := machine.VarName(self)
	if err != nil {
		log.Error("no heartbeat variable for this machine", "error", err.Error())
		return exitError
	}
	f, res, ok := discover(ctx, svc, log)
	if !ok {
		return exitError
	}
	// A repository discovery could not judge just now may still hold the
	// variable; deleting what is already gone is not an error.
	repos := slices.Clone(res.Errored)
	for _, p := range res.Projects {
		repos = append(repos, p.Repo)
	}
	slices.Sort(repos)
	repos = slices.Compact(repos)
	failed := 0
	for _, repo := range repos {
		if err := f.deleter.DeleteVariable(ctx, repo, name); err != nil {
			log.Error("deleting the heartbeat variable", "repo", repo, "variable", name, "error", err.Error())
			failed++
			continue
		}
		_, _ = fmt.Fprintf(stdout, "forgot %s in %s\n", name, repo)
	}
	if failed > 0 {
		return exitError
	}
	_, _ = fmt.Fprintf(stdout, "forgot %s in %d repositories\n", name, len(repos))
	return exitOK
}
