package machine

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// VarPrefix starts the name of every heartbeat variable,
// SHUNTMAN_HB_<MACHINE>.
const VarPrefix = "SHUNTMAN_HB_"

// varMachineRE is the <MACHINE> of a heartbeat variable's name, the one shape
// route/route.sh, the spillover gate, the fleet view and a marker's machines
// accept.
var varMachineRE = regexp.MustCompile(`\A[A-Z0-9]{1,12}\z`)

// ValidVarMachine reports whether m is the <MACHINE> of a heartbeat
// variable's name: 1 to 12 of A-Z and 0-9.
func ValidVarMachine(m string) bool { return varMachineRE.MatchString(m) }

// VarName is the heartbeat variable of the machine called name: VarPrefix and
// the name in upper case. It fails for a name the routing would not accept.
func VarName(name string) (string, error) {
	m := strings.ToUpper(name)
	if !ValidVarMachine(m) {
		return "", fmt.Errorf("%q is not a machine name the routing accepts (1 to 12 of A-Z and 0-9)", name)
	}
	return VarPrefix + m, nil
}

// VarMachine is the <MACHINE> of the heartbeat variable called key; false for
// any other name.
func VarMachine(key string) (string, bool) {
	m, ok := strings.CutPrefix(key, VarPrefix)
	return m, ok && ValidVarMachine(m)
}

// A heartbeat is fresh at most MaxAge seconds old and at most MaxAhead
// seconds ahead, as route/route.sh has it.
const (
	MaxAge   = 300
	MaxAhead = 30
)

// Fresh reports whether a heartbeat written at epoch is fresh at now, both in
// Unix seconds.
func Fresh(epoch, now int64) bool {
	age := now - epoch
	return age >= -MaxAhead && age <= MaxAge
}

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
