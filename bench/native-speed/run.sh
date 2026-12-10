#!/usr/bin/env bash
# Build the same four kernels in machin, C, C++, Rust, and Zig — each at its standard
# release optimization — then verify identical output and time them.
#
#   machin : machin build  (cc -O2, machin's only setting)
#   C      : gcc -O3
#   C++    : g++ -O3
#   Rust   : rustc -C opt-level=3   (Rust's real release level — no sandbagging)
#   Zig    : -OReleaseFast          (Zig's fastest mode)
#
# No -march=native for anyone (machin doesn't use it, so neither do the others).
set +e
cd "$(dirname "$0")"
KERNELS="fib mandel sieve intsum"

echo "== build machin (cc -O2) =="
for k in $KERNELS; do
  machin encode machin/$k.src > machin/$k.mfl 2>/dev/null \
    && machin build machin/$k.mfl -o machin/$k 2>/dev/null && echo "  machin/$k ok" || echo "  machin/$k FAIL"
done

echo "== build C (gcc -O3) =="
for k in $KERNELS; do gcc -O3 c/$k.c -o c/$k && echo "  c/$k ok" || echo "  c/$k FAIL"; done

echo "== build C++ (g++ -O3) =="
for k in $KERNELS; do g++ -O3 cpp/$k.cpp -o cpp/$k && echo "  cpp/$k ok" || echo "  cpp/$k FAIL"; done

echo "== build Rust (rustc -C opt-level=3) =="
for k in $KERNELS; do rustc -C opt-level=3 rust/$k.rs -o rust/$k 2>/dev/null && echo "  rust/$k ok" || echo "  rust/$k FAIL"; done

echo "== build Zig (-OReleaseFast) =="
( cd zig && for k in $KERNELS; do zig build-exe -OReleaseFast $k.zig 2>/dev/null && echo "  zig/$k ok" || echo "  zig/$k FAIL"; done )

echo "== verify identical output =="
for k in $KERNELS; do
  m=$(./machin/$k 2>&1); bad=""
  for l in c cpp rust zig; do [ "$(./$l/$k 2>&1)" = "$m" ] || bad="$bad $l"; done
  [ -z "$bad" ] && echo "  $k: $m (match)" || echo "  $k: MISMATCH vs machin=$m:$bad"
done

echo "== timing =="
python3 measure.py
