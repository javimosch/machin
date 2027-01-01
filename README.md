<p align="center"><img src="docs/logo.png" width="140" alt="machin"></p>
<p align="center"><img src="docs/love-wordmark.svg" width="210" alt="Love"></p>

<p align="center">
  <img src="https://img.shields.io/badge/version-0.154.1-blue" alt="Version">
  <img src="https://img.shields.io/badge/license-MIT-green" alt="License">
  <img src="https://img.shields.io/badge/go-1.22-00ADD8" alt="Go">
  <img src="https://img.shields.io/badge/backend-C%20%E2%86%92%20native-orange" alt="Native">
  <img src="https://img.shields.io/badge/compiles%20itself-%E2%9C%93%20fixpoint-58e1a5" alt="Compiles itself">
</p>

# Love (machin) ⎯ Machine-First Language (MFL)

**Love is a language.** Love is the name machin is slowly taking on. The `machin` command, packages and repository names are unchanged.

<sub>Love is not [LÖVE](https://love2d.org/), the Lua game framework, and is not affiliated with it.</sub>

A language **shaped for AI agents to write and edit cheaply**: zero type annotations, one canonical declaration per line, every design choice measured for token cost. Compiles through C to a single native binary — C/Rust-class speed, unboxed values, no runtime.

[Benchmarks vs C, C++, Rust, Zig](#performance) · [Spec](SPEC.md) · [Language tour](docs/LANGUAGE.md) · [Agent guide](AGENTS.md) · [Contributing](CONTRIBUTING.md) · [Ecosystem → **awesome-machin**](https://github.com/javimosch/awesome-machin) · [Landing](https://javimosch.github.io/machin/) · [Releases](https://github.com/javimosch/machin/releases)

> ### ▶ [Try machin in your browser → **play.intrane.fr**](https://play.intrane.fr)
> Write MFL, hit Run — it compiles to WebAssembly and runs client-side. No install.

> ### 🧬 machin is **written in machin** — a self-hosting compiler
> The whole toolchain — lexer, parser, type checker, C code generator, *and* `encode` /
> `build` / `run` — is written *in machin* ([`selfhost/`](selfhost/), ~4k lines). It
> compiles its own source back into itself, and the rebuild reproduces itself
> **byte-for-byte** — a genuine compiler **fixpoint** — at ~0.9× the original's speed. A
> language mature enough to build itself from scratch, verified to the byte. Every stage
> was built against a byte-diff oracle, which flushed out three real compiler bugs along
> the way. **CI enforces it on every push** — the fixpoint, a 415-program codegen
> oracle diffed against the reference compiler, and the embedded runtime being in
> sync — so this is a checked claim, not a milestone someone once reached. See
> [`selfhost/`](selfhost/) and [`BOOTSTRAP.md`](selfhost/BOOTSTRAP.md).

<p align="center">
  <img src="docs/machin-demo.gif" alt="machin: write a REST+SQLite service, compile to a tiny native binary, run it" width="760">
</p>

## Same service, measured

The pitch in one table. The **same REST + SQLite API** (`POST` / `GET` / `DELETE
/notes`) written idiomatically in each language, then measured for what actually
costs an AI agent: **tokens to write, and tokens to edit**. All three build and
pass the same CRUD test ([`bench/rest-sqlite`](bench/rest-sqlite)).

| | author tokens | edit tokens | ships as |
|---|--:|--:|---|
| **machin** | **388** | **290** | **44 KB static binary · 0 deps** |
| Go | 527 · 1.36× | 329 · 1.13× | 14.8 MB binary + module deps |
| Python | 383 · 0.99× | 332 · 1.14× | source + CPython interpreter |

machin is **as terse as Python** to write, **~36 % cheaper than Go**, lowest on
edit cost — and the only one that ships as a **single 44 KB native binary with
SQLite, the HTTP server, and the router built in**. No interpreter, no `go mod`,
no container. *Write it like a script, ship it like C.* That combination — not a
raw token count — is the whole idea. (`o200k_base`; `cl100k_base` gives the same
ranking. Reproduce: `python3 bench/rest-sqlite/measure.py`.)

…and then it ships in a way an interpreter can't ([`bench/cold-start`](bench/cold-start)):

| same HTTP server | deployable image | cold start | idle RSS |
|---|--:|--:|--:|
| **machin** (static, `FROM scratch`) | **92.9 kB** | **0.49 ms** | **108 kB** |
| Node (`.js` + `node:alpine`) | 178 MB · 1916× | 28.9 ms · 59× | 51 MB · 477× |
| Python (`.py` + `python:alpine`) | 47.6 MB · 512× | 49.1 ms · 100× | 17.9 MB · 166× |

A 92.9 kB image — the binary and nothing else — that's serving traffic in half a
millisecond on ~0.1 MB of RAM.

## Why

Every mainstream language was designed for **human** ergonomics — readable syntax, explicit types, multi-line formatting. For an AI agent, every output token costs, and that human-friendly ceremony taxes the writer without adding meaning. machin measured this: [`tools/tokcost.py`](tools/tokcost.py) showed base64 source costs ~2.5× the tokens to output; whitespace alone costs ~13%. The canonical one-line-per-declaration form, with every type inferred, is the end of that measurement — the smallest token surface that still produces C/Rust-class native code with zero runtime overhead.

### Measurement

The form should be *measured, not asserted*. [`tools/README.md`](tools/README.md) is the entry point to the instruments behind that: [`tools/tokcost.py`](tools/tokcost.py) (write/edit token cost of a source form), [`tools/tokmin.py`](tools/tokmin.py) (where MFL spends tokens and what a minimization would save), and [`tools/reliability/`](tools/reliability) — the other half of the metric, since real cost is *tokens × tries*: it measures whether a syntax change makes a model write the code wrong more often, not just whether it's shorter.

> **Agents: run `machin guide`** for the complete, version-exact feature surface — every keyword, every builtin with its signature, the core idioms, and the gotchas, as JSON (`--text` for prose). Emitted from the compiler's own catalog; can't drift from the implementation. Depth lives in [`SPEC.md`](SPEC.md) and [`AGENTS.md`](AGENTS.md).

## The form

`.mfl` is plain canonical text: one normalized declaration per line, whitespace tightened. Greppable, diffable, no type annotations. A minimal illustration (not a transcript of any specific file — see [`examples/demo.mfl`](examples/demo.mfl) for a fuller runnable program):

```
func fib(n){if n<2{return n}return fib(n-1)+fib(n-2)}

func main(){println(fib(10))}
```

A dense `machin pack` form exists for distribution; `machin run` reads either.

## Install

```bash
curl -fsSL https://raw.githubusercontent.com/javimosch/machin/main/install.sh | sh
machin guide                             # learn the language (version-exact catalog, JSON)
```

Installs the latest release binary to `~/.local/bin` (override with `MACHIN_INSTALL`).
machin compiles MFL through C, so building programs needs a **C compiler** (`cc`
by default — set `CC` to override it, e.g. `CC=clang machin build app.mfl -o app`); the
`--target wasm`/`windows`/`macos-*` cross targets additionally need
[`zig`](https://ziglang.org). Building
web apps? See the [`machin-web` skill](skills/machin-web/SKILL.md).

Prefer to fetch the binary yourself? Every [release](https://github.com/javimosch/machin/releases)
ships static `linux` `amd64`/`arm64` binaries plus a `SHA256SUMS.txt`:

```bash
curl -fsSLO https://github.com/javimosch/machin/releases/latest/download/machin-<tag>-<os>-<arch>
curl -fsSLO https://github.com/javimosch/machin/releases/latest/download/SHA256SUMS.txt
sha256sum -c SHA256SUMS.txt --ignore-missing        # verify before running
chmod +x machin-<tag>-<os>-<arch>
```

The C compiler requirement above still applies to a downloaded binary — it's needed
at `run`/`build` time regardless of how `machin` itself got installed.

## Use it from Claude Code

Install machin's agent skills as a [Claude Code plugin](https://code.claude.com/docs/en/plugins),
so an AI agent reaches for machin at the right moment — in any project:

```
/plugin marketplace add javimosch/machin
/plugin install machin@machin
```

You get **machin-start** (when to reach for machin, and a zero→running→shipped
quickstart, with the measured benchmarks as decision criteria) plus the web / backend
/ gamedev / deploy how-tos — they auto-activate by intent. For any other agent runtime,
`machin skill install` writes the same skills to a vendor-neutral `~/.agents/skills`.

## Use

```bash
make build                               # …or build from source (needs Go 1.22 + a C compiler)
bin/machin run    examples/demo.mfl      # compile to native + execute
bin/machin build  app.mfl -o app         # standalone native binary
bin/machin build  app.mfl --emit-c       # print the generated C
bin/machin build  app.mfl --safe         # + bounds / div-zero / overflow checks
bin/machin build|run app.mfl --race-safe # refuse to build if a data race is inferred
bin/machin encode a.src b.src > app.mfl  # mint canonical .mfl from loose Go-like text
bin/machin pack   app.mfl                # dense base64 form (distribution)
bin/machin guide  --text                 # print the full feature catalog for agents
```

## Capabilities

- **Concurrency:** goroutines + channels + `select`; per-goroutine arena GC + scoped `arena{}`; `--safe` checks
- **Networking:** TCP client/server, native TLS, WebSocket client (`ws://` + `wss://`) + server (RFC 6455)
- **Databases:** SQLite builtins; pure-MFL Postgres / MySQL / Redis / MongoDB clients — no C libs, connection pooling
- **Web:** [`machweb`](framework/) HTTP framework (router, cookies, SSO, SSE streaming, file uploads, proxy hardening) + reactive wasm frontend
- **CLI:** [`flags.src`](framework/flags.src) — a composable flag parser (short/long flags, bools, `=`/space values)
- **Agent tooling:** [`mcp.src`](framework/mcp.src) — an MCP server over stdio (newline-delimited JSON-RPC) so any MCP host can call your program's tools
- **Crypto:** SHA-256, HMAC, HKDF, Ed25519, X25519, AES-GCM/CBC — binary and text paths
- **Compression:** `zlib_compress` / `zlib_decompress` over raw `bytes`; raw `deflate_*` (zip method 8) + `crc32` for zip-based formats
- **Images:** `image_*` decode/encode/resize/diff over stb (PNG, JPEG, TGA, BMP, GIF…) — screen-frame downscale + change-gating, self-contained (no system image lib)
- **C FFI:** `extern` blocks, by-value structs, opaque handles — real raylib 3D games

Full surface and grammar: [`SPEC.md`](SPEC.md). Runnable programs: [`examples/`](examples/).

## Ecosystem

Public projects built with machin. The full list is [**awesome-machin**](https://github.com/javimosch/awesome-machin).

### Isolation and orchestration

| | |
|---|---|
| [cell](https://github.com/javimosch/cell) | Rootless Linux namespace jail for semi-trusted commands: one small binary, ~4 ms per jail, no daemon, no Docker |
| [spore](https://github.com/javimosch/spore) | Linux KVM guest with its own kernel and only the network reach you list. Early pre-release, **no security claim yet** |
| [colony](https://github.com/javimosch/colony) | Lightweight, Kubernetes-shaped orchestrator whose pods are cell jails. Not Kubernetes-compatible, no security review |

### Developer and agent tools

| | |
|---|---|
| [matest](https://github.com/javimosch/matest) | Language-agnostic test runner (MFL, C, JS, PHP) with one JSON verdict; also a drop-in for `jest` |
| [rafale](https://github.com/javimosch/rafale) | Agent-first download manager: segmented, resumable, verified |
| [linux-use](https://github.com/javimosch/linux-use) | GUI control of Linux desktops through the AT-SPI2 accessibility tree |
| [machin-js](https://github.com/javimosch/machin-js) | Transpiler from a typed JavaScript subset to MFL (alpha) |

### Data and inference

| | |
|---|---|
| [grange](https://github.com/javimosch/grange) | Agent-first document database: crash-safe WAL, O(1) aggregates, cold storage |
| [machin-vk](https://github.com/javimosch/machin-vk) | Vulkan inference engine for Qwen2 GGUF models; see its README for measured speeds against llama.cpp |

Smaller references: [machin-mail](https://github.com/javimosch/machin-mail) (SMTP send and catch), [machin-rooms](https://github.com/javimosch/machin-rooms) (WebSocket chat), [machin-deploy](https://github.com/javimosch/machin-deploy) (systemd, Docker, nginx/Caddy), [machin-healthcheck](https://github.com/javimosch/machin-healthcheck), [machin-ssg](https://github.com/javimosch/machin-ssg).

Built something? Add it to [awesome-machin](https://github.com/javimosch/awesome-machin).

## Performance

machin compiles through C, so it runs in the **native tier**, not the scripting tier.
Four kernels with identical output in C, C++, Rust and Zig, timed interleaved
(min of three runs of 9 rounds each; machin v0.151.0, gcc 13.3, rustc 1.100.1, zig 0.16.0, in a 4-core Linux container on a shared i5-13400T host, 2026-12-10):

| | fib(40) | mandelbrot 1000² | sieve 10⁷ | intsum 10⁹ |
|---|--:|--:|--:|--:|
| **machin** (`cc -O2`) | 162.9 ms | 616.8 ms | **117.9 ms** | **3388.8 ms** |
| C (`gcc -O3`) | **146.9 ms** | 628.2 ms | 119.1 ms | 3438.7 ms |
| C++ (`g++ -O3`) | 154.7 ms | 606.4 ms | 179.3 ms | 3392.5 ms |
| Rust (`-C opt-level=3`) | 280.9 ms | **592.2 ms** | 125.5 ms | 3564.1 ms |
| Zig (`ReleaseFast`) | 254.5 ms | 624.0 ms | 122.2 ms | 3547.1 ms |

- **vs C and C++:** about level, as expected, since machin's backend is C. Hand-written C
  is ~11% ahead on `fib`. C++ trails on the sieve, where the kernel grows a
  `std::vector` with `push_back`.
- **vs Rust and Zig:** machin is well ahead on `fib` (gcc against LLVM on deep recursion);
  the other three kernels are within about 6%.

The host was loaded, so read gaps of a few percent as ties. Reproduce:
[`bench/native-speed/run.sh`](bench/native-speed).

Where machin beats **Rust**: **binary size** — 14 kB stripped vs 335 kB, both dynamic.
Read that as a fixed offset (Rust starts ~320 kB ahead), not a ratio: machin's hello
world and its fib are the same size to the byte, so both numbers measure each
toolchain's floor. It does **not** beat Zig here — Zig 0.15.2's *fully static* binary
is 16 kB, and machin's own `--static` build is 940 kB.

And **compile-time bug reports** — a guaranteed deadlock that `rustc` and `zig`
accept silently and then hang on, machin reports as `DL001` before you run it.

Where it loses: **build time** (Rust ~57 ms vs machin ~100 ms) and **default
runtime safety** (machin, like Zig `ReleaseFast`, omits bounds checks unless you
pass `--safe`; Rust traps by default).

**Full numbers, methodology, and the losses in detail: [`docs/BENCHMARKS.md`](docs/BENCHMARKS.md).**

## License

MIT — <a href="https://www.linkedin.com/in/arancibiajav/">Javier Leandro Arancibia</a>

## Built with machin

- **[Crevisto](https://crevisto.com)** — 100+ AI image tools, pay-per-use, no subscription. CLI + web app.
