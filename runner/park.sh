#!/bin/sh
# The job-started hook of a runner launched with "park": wait, before the job's
# first step, until the marker $HOME/.shuntman/go exists, checking every second.
# The pool runs "park.sh --wake" from the host to create it; an early one is
# harmless: the hook then passes at once.
set -eu
dir=$HOME/.shuntman
if [ "${1:-}" = --wake ]; then
	mkdir -p "$dir"
	touch "$dir/go"
	exit 0
fi
while [ ! -e "$dir/go" ]; do
	sleep 1
done
