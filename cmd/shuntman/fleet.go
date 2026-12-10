package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Nezhinskiy/local-ci-pool/internal/discovery"
	"github.com/Nezhinskiy/local-ci-pool/internal/machine"
)

// The fleet view, pool status --machines: every machine that publishes a
// heartbeat in a served repository, read from GitHub with this machine's gh
// login, so it works while the pool here is down.
//
// Its input is chosen by anyone who can write to a served repository: the
// variables' names and values, and what GitHub answers about the repository.
// A repository writing a hostile variable must not drive the terminal or
// forge a line. So a machine name comes only from a key matching fleetKey, a
// value is used only when machine.ParseValue accepts it, and every other
// string printed passes through clean.

// fleetKey is a heartbeat variable's name as route/route.sh filters it.
var fleetKey = regexp.MustCompile(`\ACI_POOL_HB_([A-Z0-9]{1,12})\z`)

// A heartbeat is fresh at most maxAge old and at most maxAhead ahead, as
// route.sh has it.
const (
	maxAge   = 300
	maxAhead = 30
)

// fleetRepo is one served repository: its marker and its variables.
type fleetRepo struct {
	Repo   string
	Marker discovery.Marker
	Vars   map[string]string
}

// fleetRow is one machine. Free is nil unless the heartbeat is fresh. FreshIn
// of Of: Of counts the repositories whose marker admits the machine's
// architecture, FreshIn those of them where its heartbeat is fresh.
type fleetRow struct {
	Machine string `json:"machine"`
	Arch    string `json:"arch"`
	Epoch   int64  `json:"epoch"`
	Fresh   bool   `json:"fresh"`
	Slots   int    `json:"slots"`
	Free    *int   `json:"free"`
	FreshIn int    `json:"fresh_in"`
	Of      int    `json:"of"`
	age     int64  // seconds since Epoch; below -maxAhead it is in the future
}

type fleetError struct {
	Repo  string `json:"repo"`
	Error string `json:"error"`
}

type fleetJSON struct {
	Machines []fleetRow   `json:"machines"`
	Errors   []fleetError `json:"errors"`
}

// fleetRows is one row per machine, sorted by name. A machine's row is its
// newest value at most maxAhead ahead: a value further ahead, which only a
// forger writes, never hides the real one. A machine with no other value is
// shown with its newest, in the future.
func fleetRows(repos []fleetRepo, now time.Time) []fleetRow {
	type value struct {
		epoch       int64
		slots, free int
		arch        string
	}
	fresh := func(epoch int64) bool { age := now.Unix() - epoch; return age >= -maxAhead && age <= maxAge }
	inTime := func(v *value) bool { return now.Unix()-v.epoch >= -maxAhead }
	seen := map[string][]*value{} // machine -> its value in each repository, by index
	for i, r := range repos {
		for k, v := range r.Vars {
			key := fleetKey.FindStringSubmatch(k)
			epoch, slots, free, arch, ok := machine.ParseValue(v)
			if key == nil || !ok {
				continue
			}
			if seen[key[1]] == nil {
				seen[key[1]] = make([]*value, len(repos))
			}
			seen[key[1]][i] = &value{epoch, slots, free, arch}
		}
	}
	var rows []fleetRow
	for name, per := range seen {
		var best *value
		for _, v := range per {
			if v == nil || best != nil && inTime(best) && !inTime(v) {
				continue
			}
			if best == nil || inTime(v) && !inTime(best) || v.epoch > best.epoch {
				best = v
			}
		}
		row := fleetRow{Machine: name, Arch: best.arch, Epoch: best.epoch, Slots: best.slots, age: now.Unix() - best.epoch}
		if row.Fresh = fresh(best.epoch); row.Fresh {
			row.Free = &best.free
		}
		for i, r := range repos {
			if !r.Marker.Admits(row.Arch) {
				continue
			}
			row.Of++
			if per[i] != nil && fresh(per[i].epoch) {
				row.FreshIn++
			}
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b fleetRow) int { return strings.Compare(a.Machine, b.Machine) })
	return rows
}

// formatFleet lays the rows out as a table under a header.
func formatFleet(rows []fleetRow) string {
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "machine\tarch\theartbeat\tslots\tfree\trepositories")
	for _, r := range rows {
		beat := "in the future"
		if r.age >= -maxAhead {
			state := "stale"
			if r.Fresh {
				state = "fresh"
			}
			beat = fmt.Sprintf("%s, %s ago", state, fmtAge(max(r.age, 0)))
		}
		free := "-"
		if r.Free != nil {
			free = strconv.Itoa(*r.Free)
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%d of %d\n", r.Machine, r.Arch, beat, r.Slots, free, r.FreshIn, r.Of)
	}
	_ = w.Flush()
	return b.String()
}

// fmtAge is route.sh's fmt_age: whole minutes under an hour, "<h>h <m>m"
// under a day, otherwise "<d>d <h>h".
func fmtAge(s int64) string {
	switch {
	case s < 3600:
		return fmt.Sprintf("%dm", s/60)
	case s < 86400:
		return fmt.Sprintf("%dh %dm", s/3600, s%3600/60)
	}
	return fmt.Sprintf("%dd %dh", s/86400, s%86400/3600)
}

// cmdFleet runs one-shot discovery, reads the variables of every served
// repository, and prints the fleet. It exits 1 when discovery or any read
// failed, after printing what it could read.
func cmdFleet(ctx context.Context, asJSON bool, stdout, stderr io.Writer, svc services) int {
	// Discovery's warnings carry a failed repository's reason; its skips of
	// unserved repositories are not this command's business.
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	f, err := svc.newForgetter(log)
	if err != nil {
		log.Error("setting up", "error", err.Error())
		return exitError
	}
	res, err := discovery.Discover(ctx, f.source, discovery.Options{}, log)
	if err != nil {
		log.Error("discovering the repositories", "error", err.Error())
		return exitError
	}
	out := fleetJSON{Machines: []fleetRow{}, Errors: []fleetError{}}
	fail := func(repo, msg string) {
		e := fleetError{Repo: clean(repo), Error: clean(msg)}
		out.Errors = append(out.Errors, e)
		_, _ = fmt.Fprintf(stderr, "pool: %s: %s\n", e.Repo, e.Error)
	}
	for _, r := range slices.Sorted(slices.Values(res.Errored)) {
		fail(r, "discovery could not read its marker or check its visibility; not shown")
	}
	projects := slices.SortedFunc(slices.Values(res.Projects), func(a, b discovery.Project) int { return strings.Compare(a.Repo, b.Repo) })
	var repos []fleetRepo
	for _, p := range projects {
		vars, err := f.vars.Variables(ctx, p.Repo)
		if err != nil {
			fail(p.Repo, "reading the variables failed: "+err.Error())
			continue
		}
		repos = append(repos, fleetRepo{Repo: p.Repo, Marker: p.Marker, Vars: vars})
	}
	rows := fleetRows(repos, svc.now())
	code := exitOK
	if len(out.Errors) > 0 {
		code = exitError
	}
	if !asJSON {
		_, _ = io.WriteString(stdout, formatFleet(rows))
		return code
	}
	out.Machines = append(out.Machines, rows...)
	b, err := json.Marshal(out)
	if err != nil {
		log.Error("encoding the fleet", "error", err.Error())
		return exitError
	}
	_, _ = stdout.Write(append(b, '\n'))
	return code
}
