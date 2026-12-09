#!/usr/bin/env bash
# Run the real-Docker tests (build tag docker) and fail unless every one of them
# ran and passed. A green job that tested nothing would prove nothing, so a
# test that skips (an image not pulled, a runner tree not built) fails the job
# like a test that fails.
#
#   scripts/real-docker-tests.sh [LOG]
set -euo pipefail

log="${1:-docker-tests.log}"
go test -tags docker -count=1 -v -run Real \
  ./internal/runner/... ./internal/image/... ./internal/runnermount/... 2>&1 | tee "$log"

if grep -E -- '--- (FAIL|SKIP):' "$log"; then
  echo "::error::a real-Docker test failed or skipped (the lines above)"
  exit 1
fi
if ! grep -q -- '--- PASS:' "$log"; then
  echo "::error::no real-Docker test passed"
  exit 1
fi
