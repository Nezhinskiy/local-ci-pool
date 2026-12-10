package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Nezhinskiy/local-ci-pool/internal/admit"
	"github.com/Nezhinskiy/local-ci-pool/internal/supervisor"
)

// cmdStatus prints the state of the pool that is running on this machine, read
// from its health endpoint. It exits 0 when the pool is healthy, 1 when the
// endpoint answers 503 (Docker down or the login lost), and exitNotRunning
// when nothing answers. With --machines it shows the fleet instead, read
// from GitHub (fleet.go).
func cmdStatus(ctx context.Context, args []string, stdout, stderr io.Writer, svc services) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "print the endpoint's body as it is")
	addr := fs.String("health-addr", supervisor.DefaultHealthAddr, "the pool's health endpoint address")
	machines := fs.Bool("machines", false, "show every machine of the pool, from the repositories' heartbeats")
	if err := fs.Parse(args); err != nil {
		return usageError(stderr, err.Error())
	}
	if fs.NArg() != 0 {
		return usageError(stderr, fmt.Sprintf("unexpected argument %q", fs.Arg(0)))
	}
	if *machines {
		addrSet := false
		fs.Visit(func(f *flag.Flag) { addrSet = addrSet || f.Name == "health-addr" })
		if addrSet {
			return usageError(stderr, "--machines reads GitHub, not a health endpoint: drop --health-addr")
		}
		return cmdFleet(ctx, *asJSON, stdout, stderr, svc)
	}
	if err := checkHealthAddr(*addr); err != nil {
		return usageError(stderr, err.Error())
	}

	status, body, err := svc.fetchHealth(ctx, *addr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "pool: not running (nothing answers on %s); %s\n", *addr, notRunningHint(svc.goos))
		return exitNotRunning
	}
	if status != http.StatusOK && status != http.StatusServiceUnavailable {
		_, _ = fmt.Fprintf(stderr, "pool: %s answered HTTP %d, which is not the pool's health endpoint\n", *addr, status)
		return exitError
	}
	code := exitOK
	if status == http.StatusServiceUnavailable {
		code = exitError
	}
	// Whatever is listening on the port, only the pool's own snapshot is
	// printed: JSON with a version. Anything else could carry escape
	// sequences to the terminal.
	var snap supervisor.Snapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		_, _ = fmt.Fprintf(stderr, "pool: %s answered something that is not the pool's state: %v\n", *addr, err)
		return exitError
	}
	if snap.Version == "" {
		_, _ = fmt.Fprintf(stderr, "pool: %s answered JSON that is not the pool's state (no version)\n", *addr)
		return exitError
	}
	if *asJSON {
		_, _ = stdout.Write(body)
		return code
	}
	_, _ = io.WriteString(stdout, formatStatus(snap, svc.goos))
	return code
}

// notRunningHint is where a pool that does not answer is looked for: its
// service manager on this OS.
func notRunningHint(goos string) string {
	if goos == "darwin" {
		return "see launchctl print gui/$(id -u)/com.local-ci-pool.pool"
	}
	return "see systemctl status local-ci-pool and journalctl -u local-ci-pool"
}

// clean makes s safe to print on a terminal: every control character (below
// 0x20, 0x7f, and the C1 range 0x80 to 0x9f) becomes its \uXXXX escape. Job
// names come from the GitHub API and are chosen by anyone who can write to a
// served repository; a newline or an escape sequence in one must not forge
// lines or drive the terminal.
func clean(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			fmt.Fprintf(&b, `\u%04x`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// formatStatus lays the snapshot out: one line for the pool, one per project
// with the repository column padded to the longest, a line under a docker
// project for its coreslot gate, and a line under a project for each job that
// waits too long for a runner. Every string from the
// snapshot goes through clean. goos is the client's OS, the pool's own.
func formatStatus(s supervisor.Snapshot, goos string) string {
	var b strings.Builder
	docker, login := "ok", "ok"
	if !s.Docker {
		docker = "down"
	}
	if !s.Login {
		login = "lost"
	}
	fmt.Fprintf(&b, "pool %s (%s) on %s: docker %s, login %s, %d slots, %d in use",
		clean(s.Version), clean(s.Commit), clean(s.Machine), docker, login, s.Slots, s.InUse)
	if s.Jobs.Max > 0 {
		fmt.Fprintf(&b, ", at most %d jobs", s.Jobs.Max)
	}
	if s.Jobs.Error != "" {
		fmt.Fprintf(&b, ", %s invalid", clean(s.Jobs.Error))
	}
	b.WriteByte('\n')

	name := func(p supervisor.ProjectHealth) string {
		if p.DockerClass {
			return clean(p.Repo) + " (docker)"
		}
		return clean(p.Repo)
	}
	width := 0
	for _, p := range s.Projects {
		width = max(width, len(name(p)))
	}
	for _, p := range s.Projects {
		state := "healthy"
		if p.NotInstalled {
			state = "not installed (no limactl)"
			if goos != "darwin" {
				state = "not served here: the docker class runs on macOS only"
			}
		}
		if !p.Healthy {
			state = "unhealthy: " + clean(p.Reason)
		}
		fmt.Fprintf(&b, "  %-*s  %s\n", width, name(p), state)
		if p.Coreslot != nil {
			fmt.Fprintf(&b, "    coreslot: %s\n", coreslotLine(*p.Coreslot))
		}
		for _, j := range p.Stuck {
			fmt.Fprintf(&b, "    queued %s: %s %s\n", time.Duration(j.QueuedS)*time.Second, clean(j.Job), clean(j.RunURL))
		}
	}
	if s.Redacted {
		b.WriteString("reasons shown as classes only: the pool's health token could not be read; run pool status as the user the pool runs as\n")
	}
	return b.String()
}

// offReasons words the reasons a coreslot gate turns off. The reason itself
// follows in parentheses, as /healthz carries it.
var offReasons = map[string]string{
	admit.ReasonTooOld:       "the installed coreslot is too old for the budget",
	admit.ReasonNotInstalled: "no coreslot was found, or it could not be run",
	admit.ReasonStart:        "coreslot could not be started",
}

// coreslotLine is a project's coreslot gate: that it is off and why, or its
// runners parked and held, and the runners running without the budget with
// the last reason.
func coreslotLine(c admit.Health) string {
	if c.State == "unbudgeted" {
		if why, ok := offReasons[c.Reason]; ok {
			return fmt.Sprintf("off, jobs run without the memory budget: %s (%s)", why, c.Reason)
		}
		return fmt.Sprintf("off, jobs run without the memory budget (%s)", clean(c.Reason))
	}
	line := fmt.Sprintf("parked %d, held %d", c.Parked, c.Held)
	if c.Unbudgeted > 0 {
		line += fmt.Sprintf(", unbudgeted %d (%s)", c.Unbudgeted, clean(c.LastUnbudgeted))
	}
	return line
}
