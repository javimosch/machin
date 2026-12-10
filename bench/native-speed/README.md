# Benchmark — native speed vs C, C++, Rust and Zig

machin compiles MFL **through C** (`cc -O2`) to a native binary, so its runtime
*is* whatever the C optimizer produces. This puts a number on that against **C**,
**C++**, **Rust** and **Zig** on four compute kernels.

Every kernel produces **identical output** in all five languages (verified each
run), so this times the *same computation*.

## Results

machin v0.151.0, gcc 13.3, rustc 1.100.1, zig 0.16.0, in a 4-core Linux container on a shared i5-13400T host, 2026-12-10. Minimum of three runs of 9 interleaved rounds.

| | fib(40) | mandelbrot 1000² | sieve 10⁷ | intsum 10⁹ |
|---|--:|--:|--:|--:|
| **machin** (`cc -O2`) | 162.9 ms | 616.8 ms | **117.9 ms** | **3388.8 ms** |
| C (`gcc -O3`) | **146.9 ms** | 628.2 ms | 119.1 ms | 3438.7 ms |
| C++ (`g++ -O3`) | 154.7 ms | 606.4 ms | 179.3 ms | 3392.5 ms |
| Rust (`-C opt-level=3`) | 280.9 ms | **592.2 ms** | 125.5 ms | 3564.1 ms |
| Zig (`ReleaseFast`) | 254.5 ms | 624.0 ms | 122.2 ms | 3547.1 ms |

The host was shared and loaded (load average 7–11); one of the three runs was
visibly disturbed, and the worst run-to-run spread was over 100% of the minimum.
Minimums are far steadier than that, but treat gaps of a few percent as ties.

### A methodology fix worth knowing about

An earlier version of this benchmark ran all N samples of machin, then all N of
Rust, then all N of Zig. On a laptop that heats up and down-clocks during a
multi-second kernel, **that penalizes whichever language runs last** — an
ordering artifact, not a speed difference. The harness now interleaves: one
round of (machin, rust, zig), then the next, rotating who starts each round.

Re-measuring that way changed the story. The previous README claimed machin won
the integer-sum loop "by ~20–25%"; interleaved, that margin is **3% — a tie**.
The claim has been corrected here and in `machin guide`.

## The honest read

- **C and C++** are the real ceiling: machin emits C. Hand-written C at `-O3` is
  ~11% ahead on `fib` and level elsewhere.
- **Rust and Zig**: machin is well ahead on `fib`, which is gcc against LLVM as
  much as anything, and within about 6% on the other three.
- **C++ on the sieve** is ~1.5x slower here because that kernel grows a
  `std::vector` with `push_back`; it is not a statement about C++ array access.

## The sieve gap was `append`, and it is now largely closed

This README used to explain the sieve loss as *"its slice indexing/layout is less
optimal than a Rust `Vec` or a Zig slice."* **That was wrong.** Phase-timing showed
slice indexing tying Rust exactly, with the whole gap in building the array:

| phase | machin (before) | Rust |
|---|--:|--:|
| build the 10M array by `append` | **70–83 ms** | **27–29 ms** |
| the sieve loop itself | 110 ms | 111 ms |
| the count loop | 5–7 ms | 3 ms |

`mfl_realloc` could only ever *copy* into a fresh arena block, because an arena
frees nothing mid-life — so growing to 10M elements walked ~21 doublings, each
allocating and memcpy'ing and never releasing the previous buffer. `Vec::push`
hands the block to `realloc`, which extends it in place via `mremap`.

**Fixed in #578.** `machin alias` proves, fail-closed, that a local slice has no
other live reference across an append; where it does, codegen grows the block in
place instead. Measured on the CI runner (a quieter machine than this laptop),
before and after, normalized against Rust because the runner drifted ~15% slower
between sessions:

| | machin | Rust | Zig | machin/Rust |
|---|--:|--:|--:|--:|
| before | 96.7 ms | 87.7 ms | 73.0 ms | **1.10×** |
| after | 101.9 ms | 100.6 ms | 86.0 ms | **1.01×** |

**The sieve now ties Rust.** It does *not* tie Zig, which is still ~1.19× faster
on this kernel — down from 1.32×, but a real remaining gap and reported as one.

The tempting version of this fix — hand any arena block straight to `realloc` — is
**unsound**, because slices share backing storage (`b := a` aliases, and so does
passing a slice to a function). That is why it is gated on a proof rather than
done unconditionally, and why an adversarial suite runs under AddressSanitizer in
CI.

## Fairness notes

- C and C++ at `-O3` (machin itself builds its C with `-O2`). The C sieve grows
  by `realloc` doubling, to mirror `append` / `push`.
- Each language at its **standard release** setting; Rust at `opt-level=3` (its real
  release level, not the weaker `-O`/level-2), Zig at `ReleaseFast`. machin has one
  setting: `cc -O2`.
- **No `-march=native`** for anyone — machin's build doesn't use it, so neither do
  the references.
- Same algorithm, same constants, same loop structure; integer kernels use 64-bit
  elements in all three so the sieve compares codegen, not element size.
- Zig's modulo uses `@rem` (truncated, like C/Rust `%`), not `@mod` (Euclidean),
  which would emit extra sign-handling.
- Timing is **interleaved and rotated**, and differences under 3% are reported as
  ties.

## Reproduce

```bash
./run.sh        # builds all 20, checks identical output, prints the timing table
```

Needs `machin`, `cc`, `gcc`, `g++`, `rustc`, `zig`, and `python3`.

See also [`../compile-speed`](../compile-speed) (how long the *build* takes) and
[`../evidence`](../evidence) (what each compiler tells you about a bug).
