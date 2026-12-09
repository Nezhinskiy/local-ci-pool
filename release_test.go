package localcipool

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The released binary is built with the toolchain CI tests and scans with
// (setup-go "stable"), not with the older one go.mod names, and the release
// job does not restore a build cache that a pull request could have written.
func TestReleaseWorkflowBuildsWithStableGoAndNoCache(t *testing.T) {
	b, err := os.ReadFile(".github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	release := string(b)
	if !regexp.MustCompile(`(?m)^\s+go-version:\s*stable\s*$`).MatchString(release) {
		t.Error("release.yml: setup-go must use go-version: stable")
	}
	if strings.Contains(release, "go-version-file") {
		t.Error("release.yml: go-version-file would pick the go.mod toolchain, not the one CI scans with")
	}
	if !regexp.MustCompile(`(?m)^\s+cache:\s*false\s*$`).MatchString(release) {
		t.Error("release.yml: setup-go must set cache: false")
	}
	ci, err := os.ReadFile(".github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\s+go-version:\s*stable\s*$`).Match(ci) {
		t.Error("ci.yml no longer uses go-version: stable, so the release job's premise changed")
	}
}

// A release is built only after the CI checks passed on the tagged commit:
// release.yml calls ci.yml and its release job needs that call.
func TestReleaseRunsTheChecksFirst(t *testing.T) {
	b, err := os.ReadFile(".github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	release := string(b)
	if !regexp.MustCompile(`(?m)^  ci:\n    uses: \./\.github/workflows/ci\.yml$`).MatchString(release) {
		t.Error("release.yml: a job named ci must call ./.github/workflows/ci.yml")
	}
	if !regexp.MustCompile(`(?m)^  release:\n    needs: ci$`).MatchString(release) {
		t.Error("release.yml: the release job must need ci")
	}
	ci, err := os.ReadFile(".github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^  workflow_call:$`).Match(ci) {
		t.Error("ci.yml cannot be called: it lacks on.workflow_call")
	}
}

// Every tool version a workflow pins outside a uses: line (go install
// <module>/cmd/<tool>@v..., goreleaser-action's version:) is found by one of
// Renovate's custom managers, with the version as its current value.
func TestRenovateTracksEveryToolPin(t *testing.T) {
	var cfg struct {
		EnabledManagers []string `json:"enabledManagers"`
		CustomManagers  []struct {
			MatchStrings []string `json:"matchStrings"`
		} `json:"customManagers"`
		PackageRules []map[string]any `json:"packageRules"`
	}
	b, err := os.ReadFile(".github/renovate.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cfg.EnabledManagers, "custom.regex") {
		t.Error("enabledManagers lacks custom.regex, so the custom managers never run")
	}
	for _, r := range cfg.PackageRules {
		if v, ok := r["groupName"]; ok && v == nil {
			t.Error("a package rule sets groupName to null; the schema wants a string")
		}
	}
	var res []*regexp.Regexp
	for _, m := range cfg.CustomManagers {
		for _, s := range m.MatchStrings {
			res = append(res, regexp.MustCompile(s))
		}
	}
	pin := regexp.MustCompile(`go install \S+@(v\S+)|version: (v[0-9]\S*)`)
	files, _ := filepath.Glob(".github/workflows/*.yml")
	found := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range pin.FindAllStringSubmatch(string(b), -1) {
			found++
			want := m[1] + m[2]
			tracked := false
			for _, re := range res {
				for _, hit := range re.FindAllStringSubmatch(string(b), -1) {
					if v := hit[re.SubexpIndex("currentValue")]; v == want && strings.Contains(hit[0], strings.TrimSpace(m[0])) {
						tracked = true
					}
				}
			}
			if !tracked {
				t.Errorf("%s: %q is not tracked by any Renovate custom manager", f, m[0])
			}
		}
	}
	if found < 5 {
		t.Fatalf("found %d tool pins, want at least the three go install pins and two goreleaser versions", found)
	}
}

// The docker-linux job runs scripts/real-docker-tests.sh, which fails unless
// every real-Docker test ran and passed: go test's own status, a FAIL line
// beside a PASS line, a SKIP line (an image not pulled, a tree not built) and a
// run with no PASS line each fail it. Mutations: drop pipefail from the script
// and "go test failed" passes; drop SKIP from its pattern and "a skip" passes.
func TestRealDockerGuard(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	for _, c := range []struct {
		name, out string
		code      int
		ok        bool
	}{
		{"all passed", "=== RUN   TestRealA\n--- PASS: TestRealA (1.00s)\nok\n", 0, true},
		{"a failure beside a pass", "--- PASS: TestRealA (1.00s)\n--- FAIL: TestRealB (1.00s)\n", 0, false},
		{"go test failed", "--- PASS: TestRealA (1.00s)\n", 1, false},
		{"a skip", "--- PASS: TestRealA (1.00s)\n    --- SKIP: TestRealA/outbound (0.00s)\n", 0, false},
		{"nothing ran", "ok  \texample\t0.01s [no tests to run]\n", 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, filepath.Join(dir, "go"), "#!/bin/sh\necho \"$*\" > \"$FAKE_ARGS\"\nprintf '%s' \"$FAKE_OUT\"\nexit \"$FAKE_CODE\"\n", 0o755)
			args := filepath.Join(dir, "args")
			cmd := exec.Command(bash, "scripts/real-docker-tests.sh", filepath.Join(dir, "docker-tests.log"))
			cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "FAKE_OUT=" + c.out, "FAKE_ARGS=" + args, fmt.Sprintf("FAKE_CODE=%d", c.code)}
			out, err := cmd.CombinedOutput()
			if (err == nil) != c.ok {
				t.Fatalf("guard exit %v, want ok=%v:\n%s", err, c.ok, out)
			}
			if b, _ := os.ReadFile(args); !strings.Contains(string(b), "test -tags docker -count=1") {
				t.Errorf("the script ran go %q, want go test -tags docker -count=1", b)
			}
		})
	}
	ci, err := os.ReadFile(".github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?s)\n  docker-linux:\n.*?\n        run: bash scripts/real-docker-tests\.sh\n`).Match(ci) {
		t.Error("ci.yml: the docker-linux job does not run scripts/real-docker-tests.sh")
	}
}

// The release builds darwin and linux for arm64 and amd64, and every archive
// carries both service templates, each under the path install.sh reads.
// Mutation: drop linux from goos, or the systemd files entry, and this fails.
func TestReleaseBuildsLinuxWithTheSystemdTemplate(t *testing.T) {
	b, err := os.ReadFile(".goreleaser.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`(?m)^    goos:\n      - darwin\n      - linux\n`,
		`(?m)^    goarch:\n      - arm64\n      - amd64\n`,
		`(?m)^      - src: launchd/com\.local-ci-pool\.pool\.plist\.tmpl\n        dst: launchd/com\.local-ci-pool\.pool\.plist\.tmpl\n`,
		`(?m)^      - src: systemd/local-ci-pool\.service\.tmpl\n        dst: systemd/local-ci-pool\.service\.tmpl\n`,
	} {
		if !regexp.MustCompile(want).Match(b) {
			t.Errorf(".goreleaser.yaml lacks %q", want)
		}
	}
	if _, err := os.Stat("systemd/local-ci-pool.service.tmpl"); err != nil {
		t.Error(err)
	}
}
