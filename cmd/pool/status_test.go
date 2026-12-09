package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Nezhinskiy/local-ci-pool/internal/admit"
	"github.com/Nezhinskiy/local-ci-pool/internal/health"
	"github.com/Nezhinskiy/local-ci-pool/internal/supervisor"
)

// statusFixture is a pool with one healthy project and one that is not, whose
// job has been queued for twelve minutes. The version is made up on purpose:
// a real release number would collide with this project's own tags.
func statusFixture() supervisor.Snapshot {
	return supervisor.Snapshot{
		Version: "v9.9.9",
		Commit:  "abc1234",
		Machine: "examplemacbo",
		Slots:   7,
		InUse:   2,
		Docker:  true,
		Login:   true,
		Projects: []supervisor.ProjectHealth{
			{Repo: "example/DNA", Healthy: true},
			{
				Repo:   "example/rubberduck",
				Reason: "image build failed",
				Stuck: []supervisor.StuckJob{{
					RunURL:  "https://github.com/example/rubberduck/actions/runs/1",
					Job:     "build",
					QueuedS: 720,
				}},
			},
		},
	}
}

// statusServices answers every fetch with the given status and snapshot and
// records the address it was asked for.
func statusServices(status int, snap supervisor.Snapshot, asked *string) (services, []byte) {
	body, err := json.Marshal(snap)
	if err != nil {
		panic(err)
	}
	body = append(body, '\n')
	return services{goos: "darwin", fetchHealth: func(_ context.Context, addr string) (int, []byte, error) {
		if asked != nil {
			*asked = addr
		}
		return status, body, nil
	}}, body
}

func TestStatusPrintsProjects(t *testing.T) {
	var asked string
	svc, _ := statusServices(http.StatusOK, statusFixture(), &asked)
	code, stdout, stderr := do(t, svc, "status")
	want := `pool v9.9.9 (abc1234) on examplemacbo: docker ok, login ok, 7 slots, 2 in use
  example/DNA         healthy
  example/rubberduck  unhealthy: image build failed
    queued 12m0s: build https://github.com/example/rubberduck/actions/runs/1
`
	// The fixture's second project is unhealthy, but the pool as a whole is
	// up: 200 exits 0.
	if code != exitOK || stderr != "" {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if stdout != want {
		t.Fatalf("stdout:\n%s\nwant:\n%s", stdout, want)
	}
	if asked != supervisor.DefaultHealthAddr {
		t.Errorf("asked %q, want the default %q", asked, supervisor.DefaultHealthAddr)
	}
}

func TestStatusNamesTheDockerClass(t *testing.T) {
	snap := statusFixture()
	snap.Projects = []supervisor.ProjectHealth{
		{Repo: "example/DNA", Healthy: true},
		{Repo: "example/DNA", DockerClass: true, Reason: "docker base: boom"},
		{Repo: "example/RNA", Healthy: true},
		{Repo: "example/RNA", DockerClass: true, Healthy: true, NotInstalled: true},
	}
	// Off macOS the docker class is not served at all. Mutation: the macOS
	// text on every OS turns the Linux row red.
	for goos, notInstalled := range map[string]string{
		"darwin": "not installed (no limactl)",
		"linux":  "not served here: the docker class runs on macOS only",
	} {
		svc, _ := statusServices(http.StatusOK, snap, nil)
		svc.goos = goos
		_, stdout, _ := do(t, svc, "status")
		want := "  example/DNA           healthy\n  example/DNA (docker)  unhealthy: docker base: boom\n" +
			"  example/RNA           healthy\n  example/RNA (docker)  " + notInstalled + "\n"
		if !strings.Contains(stdout, want) {
			t.Fatalf("%s: stdout lacks %q:\n%s", goos, want, stdout)
		}
	}
}

// The first line shows the cap on jobs when one is set, and a settings file
// the pool cannot use; with neither, nothing.
func TestStatusShowsTheJobsCap(t *testing.T) {
	for _, tc := range []struct {
		jobs   supervisor.JobsHealth
		suffix string
	}{
		{supervisor.JobsHealth{Max: 4}, ", at most 4 jobs"},
		{supervisor.JobsHealth{Max: 4, Error: "config"}, ", at most 4 jobs, config invalid"},
		{supervisor.JobsHealth{Error: "config"}, ", config invalid"},
		{supervisor.JobsHealth{}, ""},
	} {
		snap := statusFixture()
		snap.Jobs = tc.jobs
		svc, _ := statusServices(http.StatusOK, snap, nil)
		_, stdout, _ := do(t, svc, "status")
		first, _, _ := strings.Cut(stdout, "\n")
		if !strings.HasSuffix(first, "2 in use"+tc.suffix) {
			t.Errorf("jobs %+v: first line %q should end with %q", tc.jobs, first, "2 in use"+tc.suffix)
		}
	}
}

func TestStatusUnhealthyExitsOne(t *testing.T) {
	snap := statusFixture()
	snap.Docker = false
	svc, _ := statusServices(http.StatusServiceUnavailable, snap, nil)
	code, stdout, stderr := do(t, svc, "status")
	if code != exitError {
		t.Fatalf("exit %d, want %d; stderr %q", code, exitError, stderr)
	}
	first, _, _ := strings.Cut(stdout, "\n")
	if want := "pool v9.9.9 (abc1234) on examplemacbo: docker down, login ok, 7 slots, 2 in use"; first != want {
		t.Fatalf("first line %q, want %q", first, want)
	}
	snap = statusFixture()
	snap.Login = false
	svc, _ = statusServices(http.StatusServiceUnavailable, snap, nil)
	if _, stdout, _ = do(t, svc, "status"); !strings.Contains(stdout, "docker ok, login lost") {
		t.Errorf("a lost login should read \"login lost\":\n%s", stdout)
	}
}

// A pool that does not answer is looked for where its service manager keeps
// it: launchd on a Mac, systemd and the journal elsewhere. Mutation: one text
// for every OS turns one of the rows red.
func TestStatusNotRunning(t *testing.T) {
	for goos, hint := range map[string]string{
		"darwin": "see launchctl print gui/$(id -u)/com.local-ci-pool.pool",
		"linux":  "see systemctl status local-ci-pool and journalctl -u local-ci-pool",
	} {
		svc := services{goos: goos, fetchHealth: func(context.Context, string) (int, []byte, error) {
			return 0, nil, errors.New("dial tcp 127.0.0.1:9999: connect: connection refused")
		}}
		code, stdout, stderr := do(t, svc, "status", "--health-addr", "127.0.0.1:9999")
		if code != exitNotRunning {
			t.Fatalf("%s: exit %d, want %d", goos, code, exitNotRunning)
		}
		if stdout != "" {
			t.Errorf("%s: stdout %q, want nothing", goos, stdout)
		}
		want := "pool: not running (nothing answers on 127.0.0.1:9999); " + hint + "\n"
		if stderr != want {
			t.Fatalf("%s: stderr %q, want %q", goos, stderr, want)
		}
	}
}

// Off macOS the pool's directory is pinned to HOME, whatever XDG_DATA_HOME a
// shell sets: pool status must find the token the service wrote, and the unit
// passes no XDG variables. Mutation: reading XDG_DATA_HOME gives /elsewhere.
func TestSupportDir(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	t.Setenv("XDG_DATA_HOME", "/elsewhere")
	if got := supportDirOn("linux"); got != "/home/u/.local/share/local-ci-pool" {
		t.Fatalf("linux: %q", got)
	}
	cfg, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if got := supportDirOn("darwin"); got != filepath.Join(cfg, "local-ci-pool") {
		t.Fatalf("darwin: %q, want the configuration directory's", got)
	}
}

func TestStatusJSON(t *testing.T) {
	svc, body := statusServices(http.StatusOK, statusFixture(), nil)
	code, stdout, stderr := do(t, svc, "status", "--json")
	if code != exitOK || stderr != "" {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if stdout != string(body) {
		t.Fatalf("stdout %q, want the body %q verbatim", stdout, body)
	}
}

func TestStatusRejectsArgs(t *testing.T) {
	svc := services{fetchHealth: func(context.Context, string) (int, []byte, error) {
		t.Error("fetched despite a usage error")
		return 0, nil, errors.New("unused")
	}}
	for _, args := range [][]string{
		{"status", "extra"},
		{"status", "--health-addr", "example.com:80"},
		{"status", "--nope"},
	} {
		if code, _, stderr := do(t, svc, args...); code != exitUsage || !strings.Contains(stderr, "usage:") {
			t.Errorf("%v: exit %d, stderr %q, want a usage error", args, code, stderr)
		}
	}
}

func TestStatusUnreadableBodyIsOneLine(t *testing.T) {
	svc := services{fetchHealth: func(context.Context, string) (int, []byte, error) {
		return http.StatusOK, []byte("<html>"), nil
	}}
	code, stdout, stderr := do(t, svc, "status")
	if code != exitError || stdout != "" || strings.Count(stderr, "\n") != 1 || !strings.HasPrefix(stderr, "pool: ") {
		t.Fatalf("exit %d, stdout %q, stderr %q, want one \"pool: …\" line", code, stdout, stderr)
	}
}

// A job's name is chosen by whoever can write to the repository: ESC and
// newlines in it must not reach the terminal or forge a row.
func TestStatusPrintsNoControlCharacters(t *testing.T) {
	snap := statusFixture()
	snap.Machine = "mac\x1b[2J"
	snap.Projects[1].Reason = "bad\r\x9b0m"
	snap.Projects[1].Stuck[0].Job = "\x1b]0;x\x07\n  fake  healthy"
	svc, _ := statusServices(http.StatusOK, snap, nil)
	_, stdout, _ := do(t, svc, "status")
	for i := 0; i < len(stdout); i++ {
		if c := stdout[i]; (c < 0x20 && c != '\n') || c == 0x7f {
			t.Fatalf("control byte %#x in the output:\n%q", c, stdout)
		}
	}
	if strings.Contains(stdout, "\x9b") || strings.Contains(stdout, "\u009b") {
		t.Errorf("a C1 control reached the output: %q", stdout)
	}
	for _, line := range strings.Split(stdout, "\n") {
		if strings.TrimSpace(line) == "fake  healthy" {
			t.Errorf("a job name forged the line %q", line)
		}
	}
	if n := strings.Count(stdout, "\n"); n != 4 {
		t.Errorf("%d lines, want 4 (the layout's own):\n%q", n, stdout)
	}
	if want := `\u001b]0;x\u0007\u000a  fake  healthy`; !strings.Contains(stdout, want) {
		t.Errorf("the escaped job name %q is missing:\n%q", want, stdout)
	}
}

// The C1 branch of clean: a real U+009B reaches the snapshot as the JSON
// escape \u009b (encoding/json writes it as the two bytes C2 9B, which a
// raw 0x9b in a Go string would not be).
func TestStatusEscapesC1InJobNames(t *testing.T) {
	snap := statusFixture()
	snap.Projects[1].Stuck[0].Job = "a\u009bb"
	svc, _ := statusServices(http.StatusOK, snap, nil)
	_, stdout, _ := do(t, svc, "status")
	if strings.ContainsRune(stdout, '\u009b') {
		t.Errorf("a C1 control reached the output: %q", stdout)
	}
	if want := `a\u009bb`; !strings.Contains(stdout, want) {
		t.Errorf("stdout lacks the escaped job name %q:\n%q", want, stdout)
	}
}

// --json prints the body as it is, but only a body that is JSON: anything
// else on the port could carry escape sequences to the terminal.
func TestStatusJSONRefusesAnythingButJSON(t *testing.T) {
	for _, body := range []string{"\x1b[2Jhello", "<html>", ""} {
		svc := services{fetchHealth: func(context.Context, string) (int, []byte, error) {
			return http.StatusOK, []byte(body), nil
		}}
		code, stdout, stderr := do(t, svc, "status", "--json")
		if code != exitError || stdout != "" || strings.Count(stderr, "\n") != 1 || !strings.HasPrefix(stderr, "pool: ") {
			t.Errorf("body %q: exit %d, stdout %q, stderr %q, want one \"pool: …\" line", body, code, stdout, stderr)
		}
	}
}

// JSON that is not the pool's snapshot has no version: that is not the pool,
// with or without --json.
func TestStatusRefusesJSONThatIsNotTheSnapshot(t *testing.T) {
	for _, args := range [][]string{{"status"}, {"status", "--json"}} {
		svc := services{fetchHealth: func(context.Context, string) (int, []byte, error) {
			return http.StatusOK, []byte(`{"ok":true}`), nil
		}}
		code, stdout, stderr := do(t, svc, args...)
		if code != exitError || stdout != "" || strings.Count(stderr, "\n") != 1 || !strings.HasPrefix(stderr, "pool: ") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q, want one \"pool: …\" line", args, code, stdout, stderr)
		}
	}
}

// fetchHealth sends the token the pool on that port wrote, so pool status
// gets the full reasons; without one it sends none.
func TestFetchHealthSendsTheToken(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"version":"v9.9.9"}`))
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	if _, _, err := fetchHealth(context.Background(), addr); err != nil {
		t.Fatal(err)
	}
	path := health.TokenPath(supportDir(), addr)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("cafe\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fetchHealth(context.Background(), addr); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "" || got[1] != "Bearer cafe" {
		t.Fatalf("Authorization headers %q, want none, then the token", got)
	}
}

func TestStatusSaysWhenTheBodyIsRedacted(t *testing.T) {
	snap := supervisor.Snapshot{Version: "v0.1.0", Docker: true, Login: true, Redacted: true,
		Projects: []supervisor.ProjectHealth{{Repo: "example/beta", Reason: "preflight", Class: "preflight"}}}
	body, _ := json.Marshal(snap)
	svc := services{fetchHealth: func(context.Context, string) (int, []byte, error) { return http.StatusOK, body, nil }}
	_, stdout, _ := do(t, svc, "status")
	if !strings.Contains(stdout, "unhealthy: preflight") || !strings.Contains(stdout, "classes only") {
		t.Fatalf("stdout %q", stdout)
	}
}

// fetchHealth does not follow a redirect: the loopback check covers the
// address it was given, not wherever a listener there sends it.
func TestFetchHealthDoesNotFollowRedirects(t *testing.T) {
	var elsewhere bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		elsewhere = true
		_, _ = w.Write([]byte(`{"version":"v9.9.9"}`))
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()
	addr := strings.TrimPrefix(redirector.URL, "http://")

	status, _, err := fetchHealth(context.Background(), addr)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusFound {
		t.Errorf("status %d, want the redirect's own %d", status, http.StatusFound)
	}
	if elsewhere {
		t.Error("fetchHealth followed the redirect")
	}
	svc := services{fetchHealth: fetchHealth}
	if code, _, stderr := do(t, svc, "status", "--health-addr", addr); code != exitError || !strings.Contains(stderr, "not the pool's health endpoint") {
		t.Errorf("status: exit %d, stderr %q, want the not-the-pool line", code, stderr)
	}
}

// An entry with a coreslot gate gets one line under it: the runners parked
// and held, and the runners running without the budget with the last reason;
// a gate that is off says so, why in words for a known reason, and the
// reason /healthz carries; an unknown reason is shown alone. /healthz
// carries the gate as "coreslot" on those entries alone. Mutation: the off
// line without the words (as before) turns the gamma, delta and epsilon rows
// red.
func TestStatusShowsCoreslot(t *testing.T) {
	snap := statusFixture()
	snap.Projects = []supervisor.ProjectHealth{
		{Repo: "example/alpha", Healthy: true},
		{Repo: "example/alpha", DockerClass: true, Healthy: true,
			Coreslot: &admit.Health{State: "parked", Parked: 2, Held: 3}},
		{Repo: "example/beta", DockerClass: true, Healthy: true,
			Coreslot: &admit.Health{State: "held", Held: 1, Unbudgeted: 1, LastUnbudgeted: "timeout"}},
		{Repo: "example/gamma", DockerClass: true, Healthy: true,
			Coreslot: &admit.Health{State: "unbudgeted", Reason: "not-installed"}},
		{Repo: "example/delta", Healthy: true,
			Coreslot: &admit.Health{State: "unbudgeted", Reason: "coreslot-too-old"}},
		{Repo: "example/epsilon", Healthy: true,
			Coreslot: &admit.Health{State: "unbudgeted", Reason: "start"}},
		{Repo: "example/omega", Healthy: true,
			Coreslot: &admit.Health{State: "unbudgeted", Reason: "unknown"}},
	}
	svc, body := statusServices(http.StatusOK, snap, nil)
	_, stdout, _ := do(t, svc, "status")
	want := "  example/alpha           healthy\n" +
		"  example/alpha (docker)  healthy\n    coreslot: parked 2, held 3\n" +
		"  example/beta (docker)   healthy\n    coreslot: parked 0, held 1, unbudgeted 1 (timeout)\n" +
		"  example/gamma (docker)  healthy\n    coreslot: off, jobs run without the memory budget: no coreslot was found, or it could not be run (not-installed)\n" +
		"  example/delta           healthy\n    coreslot: off, jobs run without the memory budget: the installed coreslot is too old for the budget (coreslot-too-old)\n" +
		"  example/epsilon         healthy\n    coreslot: off, jobs run without the memory budget: coreslot could not be started (start)\n" +
		"  example/omega           healthy\n    coreslot: off, jobs run without the memory budget (unknown)\n"
	if !strings.Contains(stdout, want) {
		t.Fatalf("stdout lacks\n%s\ngot:\n%s", want, stdout)
	}

	var back struct {
		Projects []map[string]json.RawMessage `json:"projects"`
	}
	if err := json.Unmarshal(body, &back); err != nil {
		t.Fatal(err)
	}
	if _, ok := back.Projects[0]["coreslot"]; ok {
		t.Errorf("the container class's entry carries coreslot: %s", body)
	}
	for i, want := range []string{
		`{"state":"parked","parked":2,"held":3,"unbudgeted":0}`,
		`{"state":"held","parked":0,"held":1,"unbudgeted":1,"last_unbudgeted":"timeout"}`,
		`{"state":"unbudgeted","reason":"not-installed","parked":0,"held":0,"unbudgeted":0}`,
	} {
		if got := string(back.Projects[i+1]["coreslot"]); got != want {
			t.Errorf("project %d: coreslot %s, want %s", i+1, got, want)
		}
	}
}
