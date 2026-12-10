package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
)

var fleetNow = time.Unix(1_800_000_000, 0)

// hb is a heartbeat value written age seconds before fleetNow.
func hb(age int64, rest string) string { return fmt.Sprintf("%d %s", fleetNow.Unix()-age, rest) }

// fleetExample is spec §6's example: six served repositories, the last two
// of them arm64 only; a Mac fresh in all six, a PC fresh in the four that
// admit amd64, and a Mac last seen two days ago.
func fleetExample() []fleetRepo {
	var repos []fleetRepo
	for i := range 6 {
		r := fleetRepo{Repo: fmt.Sprintf("alice/r%d", i), Vars: map[string]string{
			"SHUNTMAN_HB_EXAMPLEMACBO": hb(120, "3 1 arm64"),
		}}
		if i == 5 {
			r.Vars["SHUNTMAN_HB_EXAMPLEMACBO"] = hb(60, "3 2 arm64") // the newest is the row
		}
		if i < 4 {
			r.Vars["SHUNTMAN_HB_EXAMPLEPC"] = hb(180, "6 4 amd64")
		} else {
			r.Marker.Arch = []string{"arm64"}
		}
		if i == 0 {
			r.Vars["SHUNTMAN_HB_OLDMAC"] = hb(2*86400+3*3600, "2 1 arm64")
		}
		repos = append(repos, r)
	}
	return repos
}

const fleetExampleTable = `machine       arch   heartbeat         slots  free  repositories
EXAMPLEMACBO  arm64  fresh, 1m ago     3      2     6 of 6
EXAMPLEPC     amd64  fresh, 3m ago     6      4     4 of 4
OLDMAC        arm64  stale, 2d 3h ago  2      -     0 of 6
`

// EXAMPLEPC counts four repositories: two markers list arm64 only. OLDMAC is
// stale, so its free slots are not shown.
func TestFleetRendersTheSpecExample(t *testing.T) {
	if got := formatFleet(fleetRows(fleetExample(), fleetNow)); got != fleetExampleTable {
		t.Fatalf("got:\n%s\nwant:\n%s", got, fleetExampleTable)
	}
}

// The same format as route.sh's fmt_age, so the fleet view and the route's
// annotations say the same age the same way.
func TestFmtAge(t *testing.T) {
	for s, want := range map[int64]string{0: "0m", 59: "0m", 60: "1m", 3599: "59m", 3600: "1h 0m", 86399: "23h 59m", 90000: "1d 1h"} {
		if got := fmtAge(s); got != want {
			t.Errorf("fmtAge(%d) = %q, want %q", s, got, want)
		}
	}
}

// A repository writer chooses the variables' names and values. Only a key of
// route's pattern names a machine and only a value of §3's shape is read, so
// nothing they write reaches the terminal.
func TestFleetIgnoresHostileVariables(t *testing.T) {
	repos := []fleetRepo{{Repo: "alice/alpha", Vars: map[string]string{
		"SHUNTMAN_HB_lower":          hb(10, "3 1 arm64"),
		"SHUNTMAN_HB_\x1b[2J":        hb(10, "3 1 arm64"),
		"SHUNTMAN_HB_TOOLONGNAME123": hb(10, "3 1 arm64"),
		"SHUNTMAN_HB_ESC":            hb(10, "3 1 arm64\x1b[2J"),
		"SHUNTMAN_HB_TRAIL":          hb(10, "3 1 arm64 "),
		"SHUNTMAN_HB_NEWLINE":        hb(10, "3 1 arm64\n"),
		"SHUNTMAN_HB_THREE":          hb(10, "3 1"),
		"SHUNTMAN_HB_TWO":            hb(10, "3"),
		"SHUNTMAN_HB_GOOD":           hb(10, "3 1 arm64"),
	}}}
	got := formatFleet(fleetRows(repos, fleetNow))
	want := "machine  arch   heartbeat      slots  free  repositories\nGOOD     arm64  fresh, 0m ago  3      1     1 of 1\n"
	if got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
}

// Review focus 5: a value further than 30 s ahead never becomes the row, so a
// forged future value cannot hide a machine's real one.
func TestFleetFutureValues(t *testing.T) {
	repos := []fleetRepo{
		{Repo: "alice/alpha", Vars: map[string]string{
			"SHUNTMAN_HB_ALPHA": hb(-3600, "8 8 amd64"),
			"SHUNTMAN_HB_BETA":  hb(-3600, "3 3 arm64"),
			"SHUNTMAN_HB_GAMMA": hb(-30, "3 3 arm64"),
		}},
		{Repo: "alice/beta", Vars: map[string]string{
			"SHUNTMAN_HB_ALPHA": hb(60, "3 1 arm64"),
		}},
	}
	rows := fleetRows(repos, fleetNow)
	got := formatFleet(rows)
	want := `machine  arch   heartbeat      slots  free  repositories
ALPHA    arm64  fresh, 1m ago  3      1     1 of 2
BETA     arm64  in the future  3      -     0 of 2
GAMMA    arm64  fresh, 0m ago  3      3     1 of 2
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if rows[0].Epoch != fleetNow.Unix()-60 || rows[1].Fresh || rows[1].Free != nil {
		t.Errorf("rows %+v: ALPHA's row is its real value, BETA is not fresh and has no free", rows)
	}
}

type fakeVars struct {
	vars map[string]map[string]string
	fail map[string]error
	read []string
}

func (v *fakeVars) Variables(_ context.Context, repo string) (map[string]string, error) {
	v.read = append(v.read, repo)
	if err := v.fail[repo]; err != nil {
		return nil, err
	}
	return v.vars[repo], nil
}

// fleetServices serve status --machines from src and vars at fleetNow. The
// health endpoint must not be asked.
func fleetServices(t *testing.T, src *fakeSource, vars *fakeVars) services {
	return services{
		goos: "darwin",
		now:  func() time.Time { return fleetNow },
		newForgetter: func(*slog.Logger) (forgetter, error) {
			return forgetter{source: src, vars: vars}, nil
		},
		fetchHealth: func(context.Context, string) (int, []byte, error) {
			t.Error("status --machines asked the health endpoint")
			return 0, nil, errors.New("not here")
		},
	}
}

func fresh(names ...string) map[string]string {
	m := map[string]string{}
	for _, n := range names {
		m["SHUNTMAN_HB_"+n] = hb(60, "3 1 arm64")
	}
	return m
}

// Review focus 5: the second of three reads fails. The other two
// repositories' data is shown, the failed one is named, and the exit is 1.
func TestFleetReadFailingInTheMiddle(t *testing.T) {
	src := &fakeSource{repos: map[string]fakeRepo{
		"example/alpha": {private: true, marker: goodMarker},
		"example/beta":  {private: true, marker: goodMarker},
		"example/gamma": {private: true, marker: goodMarker},
	}}
	vars := &fakeVars{
		vars: map[string]map[string]string{"example/alpha": fresh("EXAMPLEMAC"), "example/beta": fresh("EXAMPLEMAC"), "example/gamma": fresh("EXAMPLEMAC")},
		fail: map[string]error{"example/beta": errors.New("HTTP 502")},
	}
	code, stdout, stderr := do(t, fleetServices(t, src, vars), "status", "--machines")
	if code != exitError {
		t.Fatalf("exit %d, want 1; stderr %q", code, stderr)
	}
	if !slices.Equal(vars.read, []string{"example/alpha", "example/beta", "example/gamma"}) {
		t.Errorf("read %v, want all three in order", vars.read)
	}
	if !strings.Contains(stdout, "EXAMPLEMAC  arm64  fresh, 1m ago  3      1     2 of 2\n") {
		t.Errorf("stdout:\n%s\nwant EXAMPLEMAC 2 of 2 from the two repositories read", stdout)
	}
	if !strings.Contains(stderr, "example/beta") || !strings.Contains(stderr, "HTTP 502") || strings.Contains(stderr, "example/gamma") {
		t.Errorf("stderr %q, want example/beta and its error named, and nothing else", stderr)
	}
}

// A repository discovery reports as errored is not read. It is named on
// stderr and in the JSON's errors, and the exit is 1. Its name passes through
// clean on the way.
func TestFleetErroredRepository(t *testing.T) {
	src := &fakeSource{repos: map[string]fakeRepo{
		"example/alpha":     {private: true, marker: goodMarker},
		"example/fl\x1baky": {private: true, marker: goodMarker, recheck: errors.New("HTTP 502")},
	}}
	vars := &fakeVars{vars: map[string]map[string]string{"example/alpha": fresh("EXAMPLEMAC")}}
	code, stdout, stderr := do(t, fleetServices(t, src, vars), "status", "--machines", "--json")
	if code != exitError {
		t.Fatalf("exit %d, want 1; stderr %q", code, stderr)
	}
	if !slices.Equal(vars.read, []string{"example/alpha"}) {
		t.Errorf("read %v, want example/alpha only", vars.read)
	}
	if !strings.Contains(stderr, `example/fl\u001baky`) || strings.ContainsRune(stderr+stdout, 0x1b) {
		t.Errorf("stderr %q: want the repository named, with the escape made harmless", stderr)
	}
	var got fleetJSON
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("stdout %q: %v", stdout, err)
	}
	if len(got.Errors) != 1 || got.Errors[0].Repo != `example/fl\u001baky` || got.Errors[0].Error == "" {
		t.Errorf("errors %+v, want example/fl\\u001baky with a reason", got.Errors)
	}
	if len(got.Machines) != 1 || got.Machines[0].Machine != "EXAMPLEMAC" {
		t.Errorf("machines %+v, want EXAMPLEMAC from example/alpha", got.Machines)
	}
}

// --json is spec §6's shape, field for field; free is null when stale.
func TestFleetJSON(t *testing.T) {
	src := &fakeSource{repos: map[string]fakeRepo{
		"example/alpha": {private: true, marker: goodMarker},
		"example/beta":  {private: true, marker: `{"arch":["amd64"],` + goodMarker[1:]},
	}}
	vars := &fakeVars{vars: map[string]map[string]string{
		"example/alpha": {"SHUNTMAN_HB_EXAMPLEMAC": hb(60, "3 2 arm64"), "SHUNTMAN_HB_OLDMAC": hb(4000, "2 1 arm64")},
		"example/beta":  {},
	}}
	code, stdout, stderr := do(t, fleetServices(t, src, vars), "status", "--machines", "--json")
	want := `{"machines":[` +
		`{"machine":"EXAMPLEMAC","arch":"arm64","epoch":1799999940,"fresh":true,"slots":3,"free":2,"fresh_in":1,"of":1},` +
		`{"machine":"OLDMAC","arch":"arm64","epoch":1799996000,"fresh":false,"slots":2,"free":null,"fresh_in":0,"of":1}` +
		`],"errors":[]}` + "\n"
	if code != exitOK || stderr != "" || stdout != want {
		t.Fatalf("exit %d, stderr %q, stdout:\n%s\nwant:\n%s", code, stderr, stdout, want)
	}
	if err := json.Unmarshal([]byte(stdout), &fleetJSON{}); err != nil {
		t.Fatal(err)
	}
}

func TestFleetUsage(t *testing.T) {
	src := &fakeSource{repos: map[string]fakeRepo{}}
	if code, _, _ := do(t, fleetServices(t, src, &fakeVars{}), "status", "--machines", "--health-addr", "127.0.0.1:1"); code != exitUsage {
		t.Errorf("--machines --health-addr: exit %d, want the usage exit", code)
	}
	code, stdout, stderr := do(t, fleetServices(t, src, &fakeVars{}), "status", "--machines")
	if code != exitOK || stdout != "machine  arch  heartbeat  slots  free  repositories\n" || stderr != "" {
		t.Errorf("no machine: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}
