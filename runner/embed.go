// Package runner carries the pool's job entrypoint and its park hook, which
// the runner image ships next to the runner itself.
package runner

import _ "embed"

// Entrypoint is runner/entrypoint.sh.
//
//go:embed entrypoint.sh
var Entrypoint []byte

// Park is runner/park.sh, the job-started hook of a parked runner.
//
//go:embed park.sh
var Park []byte
