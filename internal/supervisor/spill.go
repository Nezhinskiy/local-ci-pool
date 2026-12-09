package supervisor

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The spillover gate. A repository's marker may order the Macs ("machines");
// a Mac then advertises a capacity of 0 for its container class while a Mac
// earlier in that order has a fresh heartbeat with free slots, so GitHub
// assigns the job to that Mac and this one takes only what spills over. Each
// Mac reads the repository's variables every spillEvery; a read that fails
// holds nothing back.
const spillEvery = 30 * time.Second

// The heartbeat as route/route.sh filters it, with the free slots required:
// a two-field value says nothing about room.
var (
	spillKey   = regexp.MustCompile(`^CI_POOL_HB_([A-Z0-9]{1,12})$`)
	spillValue = regexp.MustCompile(`^([0-9]{1,12}) [1-8] ([0-8])$`)
)

// held reports whether a Mac earlier than self in order has a fresh
// three-field heartbeat with free > 0 at now. Fresh is as route.sh has it: at
// most 300 s old and 30 s ahead. Machines the order does not list come after
// the listed ones, by name. A nil order holds nothing back.
func held(order []string, self string, vars map[string]string, now time.Time) bool {
	if order == nil {
		return false
	}
	rank := func(m string) int {
		if i := slices.Index(order, m); i >= 0 {
			return i
		}
		return len(order)
	}
	for k, v := range vars {
		key, val := spillKey.FindStringSubmatch(k), spillValue.FindStringSubmatch(v)
		if key == nil || val == nil || key[1] == self || val[2] == "0" {
			continue
		}
		epoch, _ := strconv.ParseInt(val[1], 10, 64)
		if age := now.Unix() - epoch; age < -30 || age > 300 {
			continue
		}
		m, r, s := key[1], rank(key[1]), rank(self)
		if r < s || (r == s && m < self) {
			return true
		}
	}
	return false
}

// spill keeps pr.spillHeld current until pr ends: every spillEvery it reads
// the repository's variables while the marker orders the machines, and asks
// for the capacity to be advertised again when the answer changes. A failed
// read clears the hold and is logged when the reads start or stop failing.
func (pr *project) spill() {
	s := pr.s
	s.mu.Lock()
	self := strings.ToUpper(s.machine.Name)
	s.mu.Unlock()
	failing := false
	for {
		pr.mu.Lock()
		order := pr.p.Marker.Order()
		pr.mu.Unlock()
		hold := false
		if order != nil {
			ctx, cancel := context.WithTimeout(pr.ctx, callTimeout)
			vars, err := s.deps.GitHub.Variables(ctx, pr.repo)
			cancel()
			if (err != nil) != failing && pr.ctx.Err() == nil {
				failing = err != nil
				if failing {
					pr.log.Warn("reading the repository's variables failed; no machine earlier in its order holds this one back", "error", err.Error())
				} else {
					pr.log.Info("reading the repository's variables again")
				}
			}
			hold = err == nil && held(order, self, vars, s.deps.Clock.Now())
		}
		if pr.spillHeld.Swap(hold) != hold {
			pr.log.Info("spillover", "held", hold)
			s.requestCapacity()
		}
		select {
		case <-pr.ctx.Done():
			return
		case <-s.deps.Clock.After(spillEvery):
		}
	}
}
