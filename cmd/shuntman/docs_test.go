package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shuntman/shuntman/internal/supervisor"
)

// The README's quickstart and the runbook's "CI went hosted" quote what
// `shuntman status` prints. A reader compares their own output with those blocks,
// so each must be what formatStatus prints for the state it describes,
// character for character. The quickstart's pool runs without a cap on jobs,
// which is what a plain ./install.sh gives. docker-class.md quotes a Linux
// pool, where the docker class is not served.
func TestDocsQuoteStatusOutput(t *testing.T) {
	base := func() supervisor.Snapshot {
		return supervisor.Snapshot{
			Version: "v0.9.0",
			Commit:  "9a7290a",
			Machine: "examplemacbo",
			Slots:   3,
			Docker:  true,
			Login:   true,
			Projects: []supervisor.ProjectHealth{
				{Repo: "alice/alpha", Healthy: true},
				{Repo: "alice/beta", Healthy: true},
			},
		}
	}
	quickstart := base()

	starting := base()
	starting.Projects = starting.Projects[:1]
	starting.Projects[0] = supervisor.ProjectHealth{Repo: "alice/alpha", Reason: "starting", Class: "starting"}

	hosted := base()
	hosted.Jobs = supervisor.JobsHealth{Max: 4}
	hosted.Projects[1] = supervisor.ProjectHealth{
		Repo:   "alice/beta",
		Reason: "draining",
		Stuck: []supervisor.StuckJob{{
			RunURL:  "https://github.com/alice/beta/actions/runs/1",
			Job:     "test",
			QueuedS: 720,
		}},
	}

	linux := base()
	linux.Machine, linux.Slots = "examplehost", 6
	linux.Projects = []supervisor.ProjectHealth{
		{Repo: "alice/alpha", Healthy: true},
		{Repo: "alice/alpha", DockerClass: true, NotInstalled: true, Healthy: true},
	}

	for _, c := range []struct {
		file, goos string
		snap       supervisor.Snapshot
	}{
		{"README.md", "darwin", quickstart},
		{"README.md", "darwin", starting},
		{filepath.Join("docs", "runbook.md"), "darwin", hosted},
		{filepath.Join("docs", "docker-class.md"), "linux", linux},
	} {
		doc, err := os.ReadFile(filepath.Join("..", "..", c.file))
		if err != nil {
			t.Fatal(err)
		}
		// A block inside a list item is indented with the item; compare
		// with that indent removed too.
		want := formatStatus(c.snap, c.goos)
		if !strings.Contains(string(doc), want) && !strings.Contains(dedent(string(doc)), want) {
			t.Errorf("%s does not quote what shuntman status prints:\n%s", c.file, want)
		}
	}
}

// The runbook's fleet section quotes spec §6's example, which is what
// formatFleet prints for fleetExample.
func TestRunbookQuotesTheFleet(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "runbook.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := formatFleet(fleetRows(fleetExample(), fleetNow)); !strings.Contains(string(doc), want) {
		t.Errorf("docs/runbook.md does not quote what shuntman status --machines prints:\n%s", want)
	}
}

// dedent removes up to three leading spaces from every line, the indent of a
// fenced block inside a numbered list item.
func dedent(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		for range 3 {
			if !strings.HasPrefix(l, " ") {
				break
			}
			l = l[1:]
		}
		lines[i] = l
	}
	return strings.Join(lines, "\n")
}

// Uninstalling the pool leaves nothing in coreslot: the runbook's coreslot
// section says that the holds end with the pool and that the pool keeps no
// file in coreslot's state directory.
func TestRunbookNamesUninstall(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "runbook.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(doc), "\n## coreslot\n")
	if !ok {
		t.Fatal("the runbook has no coreslot section")
	}
	section, _, _ = strings.Cut(section, "\n## ")
	section = strings.Join(strings.Fields(section), " ") // a phrase may wrap
	for _, want := range []string{"**Uninstall.**", "the holds end with the pool", "no file in coreslot's state directory"} {
		if !strings.Contains(section, want) {
			t.Errorf("the runbook's coreslot section lacks %q", want)
		}
	}
}
