#!/usr/bin/env bash
# Run every fuzz target in turn, each for the given number of seconds.
# Usage: scripts/fuzz.sh [seconds]   (default: 20)
# Uses the go on PATH, else scripts/go.sh. Every target runs even after one
# failed; the exit code is then not 0. A failing input is written to the
# package's testdata/fuzz/: commit it with the fix, as a regression test.
set -euo pipefail
cd "$(dirname "$0")/.."

# package:target. "go test -fuzz" takes one package and one target at a time.
targets=(
  internal/s3api:FuzzParseAuthorizationHeader
  internal/s3api:FuzzParsePresignedQuery
  internal/s3api:FuzzChunkedBody
  internal/cluster:FuzzClusterVerify
  internal/xz:FuzzReader
  internal/zstd:FuzzReader
  internal/saml:FuzzParseResponse
)

secs="${1:-20}"
if ! [[ "$secs" =~ ^[1-9][0-9]*$ ]]; then
  echo "usage: $0 [seconds]" >&2
  exit 2
fi

if command -v go >/dev/null 2>&1; then
  go=(go)
else
  go=(bash scripts/go.sh)
fi

failed=()
for t in "${targets[@]}"; do
  pkg="${t%:*}" name="${t#*:}"
  echo "=== $pkg $name (${secs}s)"
  # "go test -fuzz" with no matching target passes silently: a renamed one must fail.
  if ! "${go[@]}" test -list="^${name}\$" "./${pkg}" | tr -d '\r' | grep -x "$name" >/dev/null; then
    echo "no fuzz target $name in $pkg" >&2
    failed+=("$t")
    continue
  fi
  "${go[@]}" test -run='^$' -fuzz="^${name}\$" -fuzztime="${secs}s" "./${pkg}" || failed+=("$t")
done

if [ "${#failed[@]}" -gt 0 ]; then
  echo "fuzz failed: ${failed[*]}" >&2
  exit 1
fi
