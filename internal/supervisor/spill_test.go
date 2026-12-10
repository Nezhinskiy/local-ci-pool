package supervisor

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shuntman/shuntman/internal/fakeactions"
)

func TestHeld(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	hb := func(age int, slots, free string) string {
		return fmt.Sprintf("%d %s %s arm64", now.Unix()-int64(age), slots, free)
	}
	order := []string{"ALPHA", "BETA"}
	room := func(m string, age int, free string) map[string]string {
		return map[string]string{"SHUNTMAN_HB_" + m: hb(age, "2", free)}
	}
	for _, c := range []struct {
		name     string
		order    []string
		self     string
		selfArch string
		vars     map[string]string
		want     bool
	}{
		{"no_order_no_gate", nil, "BETA", "", room("ALPHA", 0, "1"), false},
		{"first_in_order_never_held", order, "ALPHA", "", room("BETA", 0, "2"), false},
		{"held_while_earlier_has_room/free_1", order, "BETA", "", room("ALPHA", 0, "1"), true},
		{"held_while_earlier_has_room/free_0", order, "BETA", "", room("ALPHA", 0, "0"), false},
		{"held_while_earlier_has_room/300_old", order, "BETA", "", room("ALPHA", 300, "1"), true},
		{"held_while_earlier_has_room/30_ahead", order, "BETA", "", room("ALPHA", -30, "1"), true},
		{"stale_or_full_earlier_does_not_hold/301_old", order, "BETA", "", room("ALPHA", 301, "1"), false},
		{"stale_or_full_earlier_does_not_hold/31_ahead", order, "BETA", "", room("ALPHA", -31, "1"), false},
		{"unlisted_after_listed_by_name/listed_first", order, "GAMMA", "", room("ALPHA", 0, "1"), true},
		{"unlisted_after_listed_by_name/by_name", order, "GAMMA", "", room("DELTA", 0, "1"), true},
		{"unlisted_after_listed_by_name/later_by_name", order, "DELTA", "", room("GAMMA", 0, "1"), false},
		{"unlisted_after_listed_by_name/after_self", order, "BETA", "", room("DELTA", 0, "1"), false},
		{"other_architecture_does_not_hold", order, "BETA", "amd64", room("ALPHA", 0, "1"), false},
		{"same_architecture_holds/amd64", order, "BETA", "amd64", map[string]string{"SHUNTMAN_HB_ALPHA": fmt.Sprintf("%d 2 1 amd64", now.Unix())}, true},
		{"malformed_does_not_hold/three_fields", order, "BETA", "arm64", map[string]string{"SHUNTMAN_HB_ALPHA": fmt.Sprintf("%d 2 1", now.Unix())}, false},
		{"malformed_does_not_hold/trailing_space", order, "BETA", "arm64", map[string]string{"SHUNTMAN_HB_ALPHA": hb(0, "2", "1") + " "}, false},
		{"malformed_does_not_hold/upper_case_arch", order, "BETA", "arm64", map[string]string{"SHUNTMAN_HB_ALPHA": fmt.Sprintf("%d 2 1 ARM64", now.Unix())}, false},
		{"spill_ignores_malformed_and_future", order, "GAMMA", "arm64", map[string]string{
			"SHUNTMAN_HB_alpha": hb(0, "2", "1"), "SHUNTMAN_HB_ALPHA": hb(0, "2", "9"), "SHUNTMAN_HB_ALPHA\n": hb(0, "2", "1"),
			"SHUNTMAN_HB_ABCDEFGHIJKLM": hb(0, "2", "1"), "SHUNTMAN_HB_DELTA": hb(0, "2", "1") + "\n", "SHUNTMAN_HB_BETA": hb(-100000, "2", "1"),
		}, false},
	} {
		if c.selfArch == "" {
			c.selfArch = "arm64"
		}
		if got := held(c.order, c.self, c.selfArch, c.vars, now); got != c.want {
			t.Errorf("%s: held = %v, want %v", c.name, got, c.want)
		}
	}
}

// spillHarness serves alpha, whose marker orders the machines when order is
// set.
func spillHarness(t *testing.T, factor time.Duration, order string) *harness {
	h := newHarness(t, 2, factor, "alpha")
	if order != "" {
		h.gh.repos[alphaRepo].marker = strings.Replace(marker(), `{`, `{"machines":`+order+`,`, 1)
	}
	return h
}

// A fresh ALPHA heartbeat with room, at the clock's time.
func (h *harness) alphaHasRoom(string) (map[string]string, error) {
	return map[string]string{"SHUNTMAN_HB_ALPHA": fmt.Sprintf("%d 2 1 arm64", h.clock.Now().Unix())}, nil
}

// Without a machine order nothing reads the variables, and the capacity is
// the free slots, an earlier Mac with room or not.
func TestSpillNoOrderNoReader(t *testing.T) {
	h := spillHarness(t, 1000, "")
	h.gh.variables = h.alphaHasRoom
	h.start()
	h.eventually("alpha advertises 2", func() bool { return h.actions.Capacity(alphaSet) == "2" })
	h.eventually("several reads' time", func() bool { return h.actions.Polls(alphaSet) >= 5 })
	if n := h.gh.reads(alphaRepo); n != 0 || h.actions.Capacity(alphaSet) != "2" {
		t.Fatalf("%d reads, capacity %s; want none and 2", n, h.actions.Capacity(alphaSet))
	}
}

// A failed read holds nothing back.
func TestSpillReadErrorFallsOpen(t *testing.T) {
	h := spillHarness(t, 1000, `["ALPHA"]`)
	h.gh.variables = func(string) (map[string]string, error) { return nil, errors.New("github: server error") }
	h.start()
	h.eventually("two reads", func() bool { return h.gh.reads(alphaRepo) >= 2 })
	h.eventually("alpha advertises 2", func() bool { return h.actions.Capacity(alphaSet) == "2" })
	if n := strings.Count(h.logs.String(), "reading the repository's variables failed"); n != 1 {
		t.Fatalf("the failure was logged %d times, want once", n)
	}
}

// While ALPHA, earlier in alpha's order, has room, this Mac advertises 0 at
// every poll; once ALPHA's heartbeat is stale, the next read frees it.
func TestSpillHoldsTheCapacity(t *testing.T) {
	var stale atomic.Bool
	h := spillHarness(t, 100, `["ALPHA"]`)
	h.gh.variables = func(full string) (map[string]string, error) {
		vars, err := h.alphaHasRoom(full)
		if stale.Load() {
			vars["SHUNTMAN_HB_ALPHA"] = fmt.Sprintf("%d 2 1 arm64", h.clock.Now().Unix()-301)
		}
		return vars, err
	}
	h.start()
	h.eventually("alpha healthy, holding", func() bool { return h.healthy(alphaRepo) && h.actions.Capacity(alphaSet) == "0" })
	for polls := h.actions.Polls(alphaSet); h.actions.Polls(alphaSet) < polls+5; time.Sleep(fakeactions.DefaultPoll / 4) {
		if c := h.actions.Capacity(alphaSet); c != "0" {
			t.Fatalf("a poll advertised %s while ALPHA has room", c)
		}
	}
	before := h.gh.reads(alphaRepo)
	stale.Store(true)
	h.eventually("alpha advertises 2", func() bool { return h.actions.Capacity(alphaSet) == "2" })
	if n := h.gh.reads(alphaRepo) - before; n > 2 {
		t.Fatalf("%d reads before the capacity returned, want the next one", n)
	}
}

// The docker class publishes no heartbeat and is never held: with machines in
// the marker and ALPHA with room, it advertises its VM slot, while the
// container class beside it advertises 0.
func TestSpillDockerClassNeverHeld(t *testing.T) {
	h := newHarness(t, 2, 1000, "alpha")
	h.withDocker("alpha")
	h.gh.repos[alphaRepo].marker = strings.Replace(dockerMarker(), `{`, `{"machines":["ALPHA"],`, 1)
	h.gh.variables = h.alphaHasRoom
	h.start()
	h.eventually("container 0, docker 1", func() bool {
		return h.actions.Capacity(alphaSet) == "0" && h.actions.Capacity(alphaDockerSet) == "1"
	})
	h.eventually("several polls", func() bool { return h.actions.Polls(alphaDockerSet) >= 5 })
	if c := h.actions.Capacity(alphaDockerSet); c != "1" {
		t.Fatalf("the docker class advertises %s, want 1", c)
	}
}
