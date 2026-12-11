package shuntman

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// hostedRunsOn is the only form a runs-on value may take: a literal
// GitHub-hosted label. Expressions, lists and self-hosted labels are refused.
var hostedRunsOn = regexp.MustCompile(`^(ubuntu|macos|windows)-[a-z0-9.-]+$`)

var runsOnLine = regexp.MustCompile(`^\s*(?:-\s+)?runs-on:[ \t]*(.*?)[ \t]*$`)

// runsOnViolations returns one message per runs-on line in content whose value
// is not a literal hosted label. A runs-on key with no inline value (a block
// list or mapping on the following lines) is a violation too.
func runsOnViolations(name, content string) []string {
	var out []string
	for i, line := range strings.Split(content, "\n") {
		m := runsOnLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		val := m[1]
		if j := strings.Index(val, " #"); j >= 0 {
			val = strings.TrimRight(val[:j], " \t")
		}
		if !hostedRunsOn.MatchString(val) {
			out = append(out, fmt.Sprintf("%s:%d: runs-on %q is not a literal hosted label", name, i+1, val))
		}
	}
	return out
}

// GitHub runs both .yml and .yaml files under .github/workflows.
func TestWorkflowsUseHostedRunnersOnly(t *testing.T) {
	files, err := filepath.Glob(".github/workflows/*.yml")
	if err != nil {
		t.Fatal(err)
	}
	yaml, err := filepath.Glob(".github/workflows/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, yaml...)
	if len(files) == 0 {
		t.Fatal("no workflow files found: the guard would pass vacuously")
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range runsOnViolations(f, string(b)) {
			t.Error(v)
		}
	}
}
