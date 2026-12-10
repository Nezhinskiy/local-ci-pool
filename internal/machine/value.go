package machine

import (
	"fmt"
	"regexp"
	"strconv"
)

// valueRE is a heartbeat value, "<epoch> <slots> <free> <arch>", the one shape
// every reader accepts: route/route.sh, the spillover gate and the fleet
// view. Anything else is ignored, so a value a repository writer sets can
// only ever look like a heartbeat.
var valueRE = regexp.MustCompile(`\A([0-9]{1,12}) ([1-8]) ([0-8]) (arm64|amd64)\z`)

// The value's bounds beside maxSlots, which the routing accepts too.
const (
	minSlots = 1 // the pool refuses to start below one slot
	maxEpoch = 999_999_999_999
)

// Value is the heartbeat value of a machine with slots, free of them, at
// epoch: the slots clamped to 1..8 and the free slots to 0..slots. It reports
// false for anything else ParseValue would refuse: an epoch out of range, no
// slot, or an architecture that is not a token (ValidArch).
func Value(epoch int64, slots, free int, arch string) (string, bool) {
	if epoch < 0 || epoch > maxEpoch || slots < minSlots || !ValidArch(arch) {
		return "", false
	}
	slots = min(slots, maxSlots)
	v := fmt.Sprintf("%d %d %d %s", epoch, slots, min(max(free, 0), slots), arch)
	return v, valueRE.MatchString(v)
}

// ParseValue reads a heartbeat value, ok only when it matches the shape
// exactly: no other field count, no surrounding space, no other token.
func ParseValue(v string) (epoch int64, slots, free int, arch string, ok bool) {
	m := valueRE.FindStringSubmatch(v)
	if m == nil {
		return 0, 0, 0, "", false
	}
	epoch, _ = strconv.ParseInt(m[1], 10, 64)
	slots, _ = strconv.Atoi(m[2])
	free, _ = strconv.Atoi(m[3])
	return epoch, slots, free, m[4], true
}
