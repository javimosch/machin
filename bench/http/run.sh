#!/usr/bin/env bash
# HTTP throughput of a hello server: machweb before and after keep-alive, Go and Node.
# BASE is a git ref for the "before" machweb and compiler. Needs go, node, wrk.
# The load generator shares the machine with the server, so compare rows, not hosts.
set -eu
cd "$(dirname "$0")"
root=$(cd ../.. && pwd)
base=${BASE:-cd7245d}
dur=${DUR:-5s}
mkdir -p build/base
git -C "$root" archive "$base" | tar x -C build/base
(cd build/base && go build -o ../machin-before .)
(cd "$root" && go build -o bench/http/build/machin-after .)
build/machin-before encode build/base/framework/machweb.src hello.src > build/before.mfl
build/machin-before build build/before.mfl -o build/before
build/machin-after encode "$root/framework/machweb.src" hello.src > build/after.mfl
build/machin-after build build/after.mfl -o build/after
go build -o build/go hello.go

run() { # name port command...
  name=$1 port=$2; shift 2
  "$@" >/dev/null 2>&1 &
  pid=$!
  sleep 1
  for conns in 8 64 256; do
    for mode in keep-alive close; do
      hdr="Connection: $mode"
      best=0
      for _ in 1 2 3; do
        out=$(wrk -t2 -c$conns -d$dur --latency -H "$hdr" "http://127.0.0.1:$port/")
        rps=$(echo "$out" | awk '/^Requests\/sec/ {print int($2)}')
        if [ "$rps" -gt "$best" ]; then
          best=$rps
          p99=$(echo "$out" | awk '$1=="99%" {print $2}')
          errs=$(echo "$out" | awk '/Socket errors|Non-2xx/' | tr -s ' ' | tr '\n' ' ')
        fi
      done
      printf '%-8s c=%-4s %-10s %8s req/s  p99 %-8s %s\n' "$name" "$conns" "$mode" "$best" "$p99" "$errs"
    done
  done
  kill $pid
  wait $pid 2>/dev/null || true
}
run before 8090 build/before
run after  8090 build/after
run go     8091 build/go
run node   8092 node hello.js
