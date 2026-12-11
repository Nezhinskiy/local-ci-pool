package shuntman

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The release job does not restore a build cache that a pull request could
// have written.
func TestReleaseWorkflowRestoresNoCache(t *testing.T) {
	b, err := os.ReadFile(".github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\s+cache:\s*false\s*$`).Match(b) {
		t.Error("release.yml: setup-go must set cache: false")
	}
}

// scripts/real-docker-tests.sh, which CI's docker-linux job runs, fails unless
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
}
