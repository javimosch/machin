#!/usr/bin/env bash
# Split the Go suite across CI shards. The test names come from `go test -list`,
# so a new test lands in a shard without anyone registering it.
#
#   tools/ci-shard.sh run I N   run shard I (1..N)
#   tools/ci-shard.sh check N   prove shards 1..N plus DAILY_ONLY cover every
#                               test exactly once
#   tools/ci-shard.sh daily     print the -run regex of the DAILY_ONLY tests
set -euo pipefail
export LC_ALL=C
cd "$(dirname "$0")/.."

# Tests too slow for the 5-minute PR path. .github/workflows/nightly.yml runs
# them. Adding a name here means a PR can break it unnoticed for up to 24h.
DAILY_ONLY=(
  TestTypesCoverageFloor # re-runs the suite under -coverprofile: ~6min alone
)

regex() { echo "^($(paste -sd'|' -))\$"; }

# `go test` links AND runs a test binary. macOS 26's dyld aborts binaries
# without LC_UUID, which Go <=1.22's internal linker does not emit
# (golang/go#68678) — the same reason the ci.yml `macos` job passes
# -ldflags=-linkmode=external. Unquoted on purpose: empty on Linux, two
# words on darwin (bash 3.2 on macOS can't expand an empty array under set -u).
DL=""
[ "$(go env GOOS)" = "darwin" ] && DL="-ldflags=-linkmode=external"

list_all() {
  local out
  out=$(go test $DL -list . .)
  grep -E '^(Test|Fuzz|Example)' <<<"$out" | sort
}

daily_list() { printf '%s\n' "${DAILY_ONLY[@]}" | sort; }

# shard I N: every Nth of the remaining names, starting at the Ith.
shard() { comm -23 <(echo "$ALL") <(daily_list) | awk -v i="$1" -v n="$2" '(NR - 1) % n == i - 1'; }

case "${1:-}" in
  run)
    ALL=$(list_all)
    names=$(shard "$2" "$3")
    echo "shard $2/$3: $(wc -l <<<"$names") of $(wc -l <<<"$ALL") tests"
    # -timeout is a hang detector that fires before the job's timeout-minutes,
    # so a hung test prints its goroutines. MFL_SHARD_TIMEOUT lets a slower
    # runner (the macOS shards) raise it without touching the ubuntu default.
    log=$(mktemp)
    status=0
    # -v only to learn each test's duration; the passing noise is filtered out.
    go test $DL -v -timeout "${MFL_SHARD_TIMEOUT:-4m}" -run "$(regex <<<"$names")" . 2>&1 |
      tee "$log" | { grep -vE '^ *(=== (RUN|PAUSE|CONT|NAME)|--- PASS)' || true; } || status=$?
    echo "slowest tests of this shard:"
    awk '$1 == "---" && $3 !~ "/" { gsub(/[()s]/, "", $4); print $4 "s", $3 }' "$log" |
      sort -rn | awk 'NR <= 10'
    rm -f "$log"
    exit "$status"
    ;;
  check)
    n=$2
    # The shards only cover the root package.
    stray=$(find . -mindepth 2 -name '*_test.go' -not -path './.claude/*')
    if [ -n "$stray" ]; then
      echo "::error::tests outside the root package run in no shard: $stray"
      exit 1
    fi
    ALL=$(list_all)
    missing=$(comm -13 <(echo "$ALL") <(daily_list))
    if [ -n "$missing" ]; then
      echo "::error::DAILY_ONLY names a test that does not exist: $missing"
      exit 1
    fi
    union=$({ for i in $(seq 1 "$n"); do shard "$i" "$n"; done; daily_list; } | sort)
    if ! diff <(echo "$ALL") <(echo "$union"); then
      echo "::error::shards + DAILY_ONLY differ from 'go test -list'"
      exit 1
    fi
    echo "$(wc -l <<<"$ALL") tests = $((  $(wc -l <<<"$ALL") - ${#DAILY_ONLY[@]} )) across $n shards + ${#DAILY_ONLY[@]} daily-only"
    ;;
  daily)
    daily_list | regex
    ;;
  *)
    echo "usage: $0 run I N | check N | daily" >&2
    exit 2
    ;;
esac
