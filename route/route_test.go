package route

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	now           = "1000000"
	identity      = "alpha"
	hostedLabel   = "ubuntu-24.04"
	hostedShards  = "4"
	localLabel    = "alpha-local"
	outputLinePat = `^(label|shards|local|skip)=[a-z0-9.-]+$`
)

var outputLine = regexp.MustCompile(outputLinePat)

type result struct {
	exit    int
	stdout  string
	stderr  string
	output  string // contents of the GITHUB_OUTPUT file
	workdir string
}

// runRoute runs route.sh in a fresh working directory with a controlled
// environment. env entries override the defaults; an entry with the value
// "\x00unset" removes the variable.
func runRoute(t *testing.T, env map[string]string) result {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("route.sh")
	if err != nil {
		t.Fatal(err)
	}
	// Read the script so that go test's result cache sees it: it is otherwise
	// only executed, and an edit to it would replay a stale pass.
	if _, err := os.ReadFile(script); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	outFile := filepath.Join(work, "github_output")
	if err := os.WriteFile(outFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// The script runs in a subdirectory so that stray files it creates are
	// distinguishable from the output file.
	cwd := filepath.Join(work, "cwd")
	if err := os.Mkdir(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{
		"PATH":           os.Getenv("PATH"),
		"HOME":           work,
		"ROUTE_TEST_NOW": now,
		"IDENTITY":       identity,
		"HOSTED_LABEL":   hostedLabel,
		"HOSTED_SHARDS":  hostedShards,
		"MODE":           "auto",
		"VARS_JSON":      "{}",
		"GITHUB_OUTPUT":  outFile,
	}
	for k, v := range env {
		if v == "\x00unset" {
			delete(vars, k)
		} else {
			vars[k] = v
		}
	}
	cmd := exec.Command(bash, script)
	cmd.Dir = cwd
	for k, v := range vars {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	exit := 0
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		exit = ee.ExitCode()
	}
	out, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	return result{exit, stdout.String(), stderr.String(), string(out), cwd}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// parseOutputs checks the GITHUB_OUTPUT contract (exactly four lines, in
// order, each matching the safe pattern) and returns them as a map.
func parseOutputs(t *testing.T, r result) map[string]string {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(r.output, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("want exactly 4 output lines, got %d: %q", len(lines), r.output)
	}
	got := map[string]string{}
	for i, key := range []string{"label", "shards", "local", "skip"} {
		if !outputLine.MatchString(lines[i]) {
			t.Fatalf("output line %q does not match %s", lines[i], outputLinePat)
		}
		if !strings.HasPrefix(lines[i], key+"=") {
			t.Fatalf("output line %d: want key %s, got %q", i, key, lines[i])
		}
		got[key] = strings.TrimPrefix(lines[i], key+"=")
	}
	return got
}

func TestRouteSelection(t *testing.T) {
	hosted := [3]string{hostedLabel, hostedShards, "false"}
	local := func(shards string) [3]string { return [3]string{localLabel, shards, "true"} }
	cases := []struct {
		name    string
		fixture string
		mode    string // empty means auto
		noNow   bool
		want    [3]string
	}{
		{"real_fixture", "real_fresh", "", false, local("2")},
		{"real_fixture_verbatim_is_stale", "real", "", false, hosted},
		{"real_fixture_default_now", "real", "", true, hosted},
		{"no_heartbeat", "empty", "", false, hosted},
		{"stale", "stale", "", false, hosted},
		{"boundary_300", "boundary_300", "", false, local("2")},
		{"skew_ok", "skew_ok", "", false, local("2")},
		{"skew_too_far", "skew_too_far", "", false, hosted},
		{"two_machines", "two_machines", "", false, local("4")},
		{"tie_fresher", "tie_fresher", "", false, local("4")},
		{"one_fresh_one_stale", "one_fresh_one_stale", "", false, local("3")},
		{"shards_capped_at_4", "many_slots", "", false, local("4")},
		{"forced_hosted", "real_fresh", "hosted", false, hosted},
		{"malformed_value", "malformed_value", "", false, hosted},
		{"malformed_slots_0", "malformed_slots_0", "", false, hosted},
		{"malformed_slots_9", "malformed_slots_9", "", false, hosted},
		{"malformed_name", "malformed_name", "", false, hosted},
		{"malformed_name_nospace", "malformed_name_nospace", "", false, hosted},
		{"newline_in_name", "newline_in_name", "", false, hosted},
		{"lower_name", "lower_name", "", false, hosted},
		{"prefixed_name", "prefixed_name", "", false, hosted},
		{"long_name_13", "long_name_13", "", false, hosted},
		{"long_epoch_13", "long_epoch_13", "", false, hosted},
		{"leading_zero_epoch", "leading_zero_epoch", "", false, local("2")},
		{"trailing_space_value", "trailing_space_value", "", false, hosted},
		{"trailing_newline_value", "trailing_newline_value", "", false, hosted},
		{"trailing_newline_name", "trailing_newline_name", "", false, hosted},
		{"newline_escaped", "newline_escaped", "", false, hosted},
		{"newline_raw", "newline_raw", "", false, hosted},
		{"other_vars_ignored", "other_vars_ignored", "", false, local("2")},
		{"non_heartbeat_only", "non_heartbeat_only", "", false, hosted},
		{"not_string", "not_string", "", false, hosted},
		{"not_string_alongside_valid", "not_string_alongside_valid", "", false, local("2")},
		{"array_json", "array", "", false, hosted},
		{"blank_json", "blank", "", false, hosted},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{"VARS_JSON": fixture(t, c.fixture)}
			if c.mode != "" {
				env["MODE"] = c.mode
			}
			if c.noNow {
				env["ROUTE_TEST_NOW"] = "\x00unset"
			}
			r := runRoute(t, env)
			if r.exit != 0 {
				t.Fatalf("exit %d\nstdout: %s\nstderr: %s", r.exit, r.stdout, r.stderr)
			}
			got := parseOutputs(t, r)
			if got["label"] != c.want[0] || got["shards"] != c.want[1] || got["local"] != c.want[2] {
				t.Errorf("got label=%s shards=%s local=%s, want label=%s shards=%s local=%s",
					got["label"], got["shards"], got["local"], c.want[0], c.want[1], c.want[2])
			}
			// The selected: line is the last stdout line and the only one that is
			// not a workflow-command annotation (a fallback prints one first).
			lines := strings.Split(strings.TrimSuffix(r.stdout, "\n"), "\n")
			if !strings.HasPrefix(lines[len(lines)-1], "selected: ") {
				t.Errorf("want the last stdout line to start with %q, got %q", "selected: ", r.stdout)
			}
			if len(lines) > 2 {
				t.Errorf("want at most one annotation before the selected: line, got %q", r.stdout)
			}
			for _, l := range lines[:len(lines)-1] {
				if !strings.HasPrefix(l, "::warning title=local-ci-pool::") && !strings.HasPrefix(l, "::notice title=local-ci-pool::") {
					t.Errorf("unexpected stdout line %q", l)
				}
			}
			if _, err := os.Stat(filepath.Join(r.workdir, "x")); err == nil {
				t.Error("file x exists: a key was executed as shell")
			}
			entries, err := os.ReadDir(r.workdir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Errorf("script left files in its working directory: %v", entries)
			}
		})
	}
}

// The table above fixes the clock with ROUTE_TEST_NOW. These two run the
// script's real default clock (`date +%s`) against a heartbeat stamped now.
func TestRouteDefaultClockSeesFreshHeartbeat(t *testing.T) {
	vars := fmt.Sprintf("{\n  \"CI_POOL_HB_ALPHA\": \"%d 2\"\n}\n", time.Now().Unix())
	for name, extra := range map[string]map[string]string{
		"clock_override_unset": {},
		// A caller workflow's own NOW must not skew freshness.
		"caller_now_env_ignored": {"NOW": "1"},
	} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{"VARS_JSON": vars, "ROUTE_TEST_NOW": "\x00unset"}
			for k, v := range extra {
				env[k] = v
			}
			r := runRoute(t, env)
			if r.exit != 0 {
				t.Fatalf("exit %d: %s", r.exit, r.stderr)
			}
			got := parseOutputs(t, r)
			if got["label"] != localLabel || got["shards"] != "2" || got["local"] != "true" {
				t.Errorf("got %v, want label=%s shards=2 local=true", got, localLabel)
			}
		})
	}
}

func TestRouteInvalidJSONIsLoggedOnce(t *testing.T) {
	r := runRoute(t, map[string]string{"VARS_JSON": fixture(t, "newline_raw")})
	if r.exit != 0 {
		t.Fatalf("exit %d: %s", r.exit, r.stderr)
	}
	if n := len(strings.Split(strings.TrimSpace(r.stderr), "\n")); n != 1 || strings.TrimSpace(r.stderr) == "" {
		t.Errorf("want exactly one log line on stderr, got %q", r.stderr)
	}
}

func TestRouteRejectsBadInputs(t *testing.T) {
	cases := map[string]map[string]string{
		"identity_newline":       {"IDENTITY": "alpha\nlabel=evil"},
		"identity_uppercase":     {"IDENTITY": "Alpha"},
		"identity_empty":         {"IDENTITY": ""},
		"hosted_label_newline":   {"HOSTED_LABEL": "ubuntu-24.04\nlocal=true"},
		"hosted_label_empty":     {"HOSTED_LABEL": ""},
		"hosted_shards_text":     {"HOSTED_SHARDS": "four"},
		"hosted_shards_newline":  {"HOSTED_SHARDS": "4\nlocal=true"},
		"hosted_shards_zero":     {"HOSTED_SHARDS": "0"},
		"mode_unknown":           {"MODE": "per-machine"},
		"mode_newline":           {"MODE": "auto\n"},
		"now_not_a_number":       {"ROUTE_TEST_NOW": "abc"},
		"github_output_empty":    {"GITHUB_OUTPUT": ""},
		"github_output_unset":    {"GITHUB_OUTPUT": "\x00unset"},
		"identity_unset_in_step": {"IDENTITY": "\x00unset"},
		"local_label_underscore": {"LOCAL_LABEL": "Bad_Label"},
		"local_label_65_chars":   {"LOCAL_LABEL": strings.Repeat("a", 65)},
		"local_label_newline":    {"LOCAL_LABEL": "mac\nlocal=true"},
		"fallback_unknown":       {"FALLBACK": "queue"},
		"fallback_newline":       {"FALLBACK": "wait\nskip=true"},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			env["VARS_JSON"] = fixture(t, "real_fresh")
			r := runRoute(t, env)
			if r.exit == 0 {
				t.Fatalf("want a non-zero exit\nstdout: %s", r.stdout)
			}
			if r.output != "" {
				t.Errorf("outputs were written despite the failure: %q", r.output)
			}
			if strings.TrimSpace(r.stderr) == "" {
				t.Error("want an explanation on stderr")
			}
			if strings.HasPrefix(name, "local_label") && !strings.Contains(r.stderr, "route: local-label must match [a-z0-9.-]{1,64}") {
				t.Errorf("want the local-label message on stderr, got %q", r.stderr)
			}
			if strings.HasPrefix(name, "fallback") && !strings.Contains(r.stderr, "route: fallback must be hosted, wait or skip") {
				t.Errorf("want the fallback message on stderr, got %q", r.stderr)
			}
			if strings.HasPrefix(name, "local_label") && r.exit != 1 {
				t.Errorf("want exit 1, got %d", r.exit)
			}
		})
	}
}

func TestRouteNeedsJq(t *testing.T) {
	empty := t.TempDir()
	r := runRoute(t, map[string]string{"PATH": empty, "VARS_JSON": fixture(t, "real_fresh")})
	if r.exit != 1 {
		t.Fatalf("want exit 1, got %d\nstderr: %s", r.exit, r.stderr)
	}
	if !strings.Contains(r.stderr, "jq") {
		t.Errorf("message does not name jq: %q", r.stderr)
	}
	if r.output != "" {
		t.Errorf("outputs written without jq: %q", r.output)
	}
}

// The action file is data to the Go toolchain, so these checks read it as
// text: inputs reach the script only through env:, never through the run: body.
func TestActionWiring(t *testing.T) {
	b, err := os.ReadFile("action.yml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)

	// Every variable the script reads must be fed from an input (or, for the
	// script's own location, from github.action_path).
	wiring := map[string]string{
		"VARS_JSON":     "inputs.vars-json",
		"IDENTITY":      "inputs.identity",
		"HOSTED_LABEL":  "inputs.hosted-label",
		"HOSTED_SHARDS": "inputs.hosted-shards",
		"MODE":          "inputs.mode",
		"FALLBACK":      "inputs.fallback",
		"LOCAL_LABEL":   "inputs.local-label",
		"ACTION_PATH":   "github.action_path",
	}
	for env, expr := range wiring {
		want := regexp.MustCompile(`(?m)^\s+` + env + `: \$\{\{ ` + regexp.QuoteMeta(expr) + ` \}\}$`)
		if !want.MatchString(text) {
			t.Errorf("env %s is not set from ${{ %s }}", env, expr)
		}
	}

	// The outputs map through steps.route, so the step must carry that id.
	if !regexp.MustCompile(`(?m)^\s+- id: route$`).MatchString(text) {
		t.Error("the run step does not have id: route")
	}

	runLine := regexp.MustCompile(`(?m)^\s+run:\s*(.*)$`)
	runs := runLine.FindAllStringSubmatch(text, -1)
	if len(runs) != 1 {
		t.Fatalf("want exactly one run: step, found %d", len(runs))
	}
	if strings.Contains(runs[0][1], "${{") {
		t.Errorf("run: body splices an expression: %q", runs[0][1])
	}
	if !strings.Contains(runs[0][1], `"$ACTION_PATH/route.sh"`) {
		t.Errorf("run: does not call route.sh through ACTION_PATH: %q", runs[0][1])
	}

	for _, name := range []string{"label", "shards", "local", "skip"} {
		want := "value: ${{ steps.route.outputs." + name + " }}"
		if !strings.Contains(text, want) {
			t.Errorf("output %s is not wired to the step output (%s)", name, want)
		}
	}
	if !regexp.MustCompile(`(?s)\n  local-label:\n.*?required: false\n\s+default: ""`).MatchString(text) {
		t.Error(`input local-label is not declared with required: false and default: ""`)
	}
	if !regexp.MustCompile(`(?s)mode:.*?default: auto`).MatchString(text) {
		t.Error("input mode does not default to auto")
	}
	if !regexp.MustCompile(`(?s)fallback:.*?default: hosted`).MatchString(text) {
		t.Error("input fallback does not default to hosted")
	}
	if strings.Contains(text, "fromJSON") {
		t.Error("the action must not require fromJSON")
	}
}

// annotations returns the workflow-command lines (::warning / ::notice) on
// stdout.
func annotations(stdout string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSuffix(stdout, "\n"), "\n") {
		if strings.HasPrefix(l, "::") {
			out = append(out, l)
		}
	}
	return out
}

func wantOneAnnotation(t *testing.T, r result, want string) {
	t.Helper()
	if r.exit != 0 {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", r.exit, r.stdout, r.stderr)
	}
	got := annotations(r.stdout)
	if len(got) != 1 || got[0] != want {
		t.Errorf("annotations = %q, want exactly [%q]\nstdout: %s", got, want, r.stdout)
	}
	if !strings.Contains(r.stdout, "selected: ") {
		t.Errorf("the selected: line is gone from stdout: %q", r.stdout)
	}
}

func TestRouteWarnsWhenHeartbeatsAreStale(t *testing.T) {
	r := runRoute(t, map[string]string{
		"VARS_JSON": `{"CI_POOL_HB_M1":"992800 4","CI_POOL_HB_M2":"900000 2"}`, // newest 7200 s old
	})
	wantOneAnnotation(t, r, "::warning title=local-ci-pool::no fresh Mac heartbeat (the newest, CI_POOL_HB_M1, is 2h 0m old); running on ubuntu-24.04")
	got := parseOutputs(t, r)
	if got["label"] != hostedLabel || got["local"] != "false" {
		t.Errorf("got %v, want the hosted label", got)
	}
}

func TestRouteNoticeWhenNoHeartbeats(t *testing.T) {
	r := runRoute(t, map[string]string{"VARS_JSON": "{}"})
	wantOneAnnotation(t, r, "::notice title=local-ci-pool::no Mac heartbeat found; running on ubuntu-24.04")
	if got := parseOutputs(t, r); got["label"] != hostedLabel || got["local"] != "false" {
		t.Errorf("got %v, want the hosted label", got)
	}
}

func TestRouteStaleHeartbeatFromTheFuture(t *testing.T) {
	r := runRoute(t, map[string]string{"VARS_JSON": `{"CI_POOL_HB_M1":"1000100 4"}`}) // 100 s ahead, beyond the 30 s skew
	wantOneAnnotation(t, r, "::warning title=local-ci-pool::no fresh Mac heartbeat (the newest, CI_POOL_HB_M1, is in the future); running on ubuntu-24.04")
	if got := parseOutputs(t, r); got["label"] != hostedLabel || got["local"] != "false" {
		t.Errorf("got %v, want the hosted label", got)
	}
}

func TestRouteNoAnnotationWhenLocal(t *testing.T) {
	r := runRoute(t, map[string]string{"VARS_JSON": `{"CI_POOL_HB_M1":"1000000 3"}`})
	if r.exit != 0 {
		t.Fatalf("exit %d: %s", r.exit, r.stderr)
	}
	if got := parseOutputs(t, r); got["local"] != "true" {
		t.Errorf("got %v, want local=true", got)
	}
	if strings.Contains(r.stdout, "::warning") || strings.Contains(r.stdout, "::notice") {
		t.Errorf("annotation printed for a local selection: %q", r.stdout)
	}
}

func TestRouteNoAnnotationWhenForcedHosted(t *testing.T) {
	r := runRoute(t, map[string]string{"VARS_JSON": `{"CI_POOL_HB_M1":"1000000 3"}`, "MODE": "hosted"})
	if r.exit != 0 {
		t.Fatalf("exit %d: %s", r.exit, r.stderr)
	}
	if got := parseOutputs(t, r); got["local"] != "false" || got["label"] != hostedLabel {
		t.Errorf("got %v, want the hosted label", got)
	}
	if strings.Contains(r.stdout, "::warning") || strings.Contains(r.stdout, "::notice") {
		t.Errorf("annotation printed for mode hosted: %q", r.stdout)
	}
}

func TestFmtAge(t *testing.T) {
	cases := []struct {
		age  int
		want string
	}{
		{301, "5m"},
		{3599, "59m"},
		{3600, "1h 0m"},
		{86400, "1d 0h"},
		{151200, "1d 18h"},
	}
	for _, c := range cases {
		t.Run(c.want, func(t *testing.T) {
			vars := fmt.Sprintf(`{"CI_POOL_HB_M1":"%d 2"}`, 1000000-c.age)
			r := runRoute(t, map[string]string{"VARS_JSON": vars})
			wantOneAnnotation(t, r, "::warning title=local-ci-pool::no fresh Mac heartbeat (the newest, CI_POOL_HB_M1, is "+c.want+" old); running on ubuntu-24.04")
		})
	}
}

func TestRouteLocalLabelOverride(t *testing.T) {
	r := runRoute(t, map[string]string{"LOCAL_LABEL": "mac-runner", "VARS_JSON": `{"CI_POOL_HB_M1":"1000000 3"}`})
	if r.exit != 0 {
		t.Fatalf("exit %d: %s", r.exit, r.stderr)
	}
	got := parseOutputs(t, r)
	if got["label"] != "mac-runner" || got["local"] != "true" {
		t.Errorf("got %v, want label=mac-runner local=true", got)
	}
}

func TestRouteLocalLabelDefault(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"unset": {},
		"empty": {"LOCAL_LABEL": ""},
	} {
		t.Run(name, func(t *testing.T) {
			env["VARS_JSON"] = `{"CI_POOL_HB_M1":"1000000 3"}`
			r := runRoute(t, env)
			if r.exit != 0 {
				t.Fatalf("exit %d: %s", r.exit, r.stderr)
			}
			if got := parseOutputs(t, r); got["label"] != localLabel || got["local"] != "true" {
				t.Errorf("got %v, want label=%s local=true", got, localLabel)
			}
		})
	}
}

// The pool writes "<epoch> <slots> <free>", a plain heartbeat.sh "<epoch>
// <slots>": both count, and only the slots add up. A fourth field or a free
// count above 8 is no heartbeat.
func TestRouteAcceptsTwoAndThreeFields(t *testing.T) {
	for vars, want := range map[string]string{
		`{"CI_POOL_HB_ALPHA":"1000000 1 1","CI_POOL_HB_BETA":"1000000 2"}`: "3",
		`{"CI_POOL_HB_ALPHA":"1000000 2 3 4"}`:                             "",
		`{"CI_POOL_HB_ALPHA":"1000000 2 9"}`:                               "",
	} {
		r := runRoute(t, map[string]string{"VARS_JSON": vars})
		got := parseOutputs(t, r)
		if want == "" {
			wantOneAnnotation(t, r, "::notice title=local-ci-pool::no Mac heartbeat found; running on ubuntu-24.04")
			if got["local"] != "false" {
				t.Errorf("%s: got %v, want the hosted label", vars, got)
			}
			continue
		}
		if got["label"] != localLabel || got["shards"] != want || got["local"] != "true" {
			t.Errorf("%s: got %v, want label=%s shards=%s local=true", vars, got, localLabel, want)
		}
	}
}

// fallback decides what auto does when no Mac is fresh, and nothing else.
func TestRouteFallbackModes(t *testing.T) {
	for _, c := range []struct {
		fallback, label, shards, local, skip, note string
	}{
		{"hosted", hostedLabel, hostedShards, "false", "false", "no Mac heartbeat found; running on ubuntu-24.04"},
		{"wait", localLabel, "1", "true", "false", "no fresh Mac; jobs wait for one on alpha-local"},
		{"skip", hostedLabel, hostedShards, "false", "true", "no fresh Mac; skip is true"},
	} {
		t.Run(c.fallback, func(t *testing.T) {
			r := runRoute(t, map[string]string{"FALLBACK": c.fallback})
			wantOneAnnotation(t, r, "::notice title=local-ci-pool::"+c.note)
			got := parseOutputs(t, r)
			if got["label"] != c.label || got["shards"] != c.shards || got["local"] != c.local || got["skip"] != c.skip {
				t.Errorf("no fresh Mac: got %v, want label=%s shards=%s local=%s skip=%s", got, c.label, c.shards, c.local, c.skip)
			}
			r = runRoute(t, map[string]string{"FALLBACK": c.fallback, "VARS_JSON": `{"CI_POOL_HB_ALPHA":"1000000 2 0"}`})
			if got := parseOutputs(t, r); got["label"] != localLabel || got["shards"] != "2" || got["skip"] != "false" || len(annotations(r.stdout)) != 0 {
				t.Errorf("a fresh Mac: got %v and %q, want the local label, skip=false and no annotation", got, r.stdout)
			}
		})
	}
}
