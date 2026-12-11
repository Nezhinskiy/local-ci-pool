package shuntman

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The module is pinned to one exact version, and the notice and the README
// name it: a dependency bump that changes only go.mod goes red here.
func TestDocsNameTheScalesetPin(t *testing.T) {
	b, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*github\.com/actions/scaleset (v\d+\.\d+\.\d+)$`).FindSubmatch(b)
	if m == nil {
		t.Fatal("go.mod has no github.com/actions/scaleset vX.Y.Z line")
	}
	for file, want := range map[string]string{
		"third_party/NOTICE": "github.com/actions/scaleset (" + string(m[1]) + ")",
		"README.md":          "Supported upstream: `actions/scaleset " + string(m[1]) + "`",
	} {
		doc, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(doc), want) {
			t.Errorf("%s does not name %q", file, want)
		}
	}
}
