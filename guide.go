package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// The domain how-to guides, embedded into the binary so an agent that installed via
// curl|sh (no repo checkout) can read them offline: `machin guide --skill web|gamedev`.
//
//go:embed skills/machin-start/SKILL.md
var skillStart string

//go:embed skills/machin-web/SKILL.md
var skillWeb string

//go:embed skills/machin-gamedev/SKILL.md
var skillGamedev string

//go:embed skills/machin-backend/SKILL.md
var skillBackend string

//go:embed skills/machin-deploy/SKILL.md
var skillDeploy string

// machinVersion is the single version string for the toolchain. Bump it when
// cutting a release (alongside README badge / SPEC / CHANGELOG).
const machinVersion = "0.154.1"

// ---- the source-of-truth feature catalog ----
//
// This catalog IS the machine-readable reference an agent loads to master machin
// in one call: `machin guide` emits it as JSON (default) or `--text` (dense
// prose). It lives in the binary so it is always version-exact and cannot drift
// from the implementation; a test (guide_test.go) asserts every builtin here
// actually type-checks, so the catalog stays honest.

type guideBuiltin struct {
	Name     string `json:"name"`
	Sig      string `json:"sig"`
	Summary  string `json:"summary"`
	Category string `json:"category"`
}

// MarshalJSON emits the structured form of Sig (params, variadic, returns)
// beside it, derived at output time so the table stays the single source (#712).
func (b guideBuiltin) MarshalJSON() ([]byte, error) {
	sig, err := parseGuideSig(b.Sig)
	if err != nil {
		return nil, fmt.Errorf("builtin %s: %w", b.Name, err)
	}
	return json.Marshal(struct {
		Name     string `json:"name"`
		Sig      string `json:"sig"`
		Summary  string `json:"summary"`
		Category string `json:"category"`
		guideSignature
	}{b.Name, b.Sig, b.Summary, b.Category, sig})
}

type guideIdiom struct {
	Name string `json:"name"`
	Code string `json:"code"`
}

type guideNote struct {
	Topic string `json:"topic"`
	Note  string `json:"note"`
}

type guideDomain struct {
	Name    string `json:"name"`
	Skill   string `json:"skill"` // run `machin guide --skill <this>` for the full how-to ("" = none yet)
	Howto   string `json:"howto"` // where the how-to lives
	Summary string `json:"summary"`
}

// guideBenchmark is one measured (not claimed) comparison — see bench/ in the
// repo. Reproduce is the exact command an agent (or a skeptical human) runs to
// re-derive the number itself, not just a pointer to trust.
type guideBenchmark struct {
	Axis      string `json:"axis"`
	Result    string `json:"result"`
	Reproduce string `json:"reproduce"`
}

// guideProof is the "why trust these claims" section — deliberately structured
// data, not prose, so another agent evaluating machin (for itself or on behalf
// of its principal) can read and relay it, the same way it reads Builtins or
// Idioms. Every number here is reproducible from the repo (see Reproduce on
// each benchmark), not asserted.
type guideProof struct {
	SelfHosting string           `json:"selfHosting"`
	Benchmarks  []guideBenchmark `json:"benchmarks"`
}

// guideCommand is one CLI subcommand — so an agent can enumerate the whole tool
// surface, not just the language.
type guideCommand struct {
	Name    string `json:"name"`
	Usage   string `json:"usage"`
	Summary string `json:"summary"`
}

type guideCatalog struct {
	Version  string         `json:"version"`
	Schema   string         `json:"schema"`
	Tagline  string         `json:"tagline"`
	Keywords []string       `json:"keywords"`
	Commands []guideCommand `json:"commands"`
	Domains  []guideDomain  `json:"domains"`
	Proof    guideProof     `json:"proof"`
	Types    []guideNote    `json:"types"`
	Builtins []guideBuiltin `json:"builtins"`
	Idioms   []guideIdiom   `json:"idioms"`
	Gotchas  []guideNote    `json:"gotchas"`
	// Frameworks are the modules `guide --framework <name>` describes (#712).
	Frameworks []string `json:"frameworks"`
}

// guideDomains routes an agent from `machin guide` (the language) to the per-domain
// how-to. Embedded skills are printable offline via `machin guide --skill <name>`.
var guideDomains = []guideDomain{
	{"start", "start", "machin guide --skill start", "START HERE — decide whether machin fits the task and bootstrap it fast: when it wins (with measured numbers) vs Go/Node/Python, when NOT to use it, and a zero→running→shipped quickstart (install → a REST+SQLite service → a 92.9 kB FROM-scratch image). Routes to the domain skills below."},
	{"web", "web", "machin guide --skill web", "Full-stack web: a native HTTP server (machweb), SSR, a reactive WebAssembly UI (signals + keyed lists), a client-side router, cookies + signed sessions, and OAuth2/OIDC SSO — one language both ends, no Node/bundler."},
	{"gamedev", "gamedev", "machin guide --skill gamedev", "Native games: terminal TUI (raw_mode/read_key + ANSI) and raylib GUI/audio/3D through the C FFI — sprites, sound, 3D cameras, GPU meshes (pointer/array FFI), instancing, shaders, procedural worlds (noise)."},
	{"backend", "backend", "machin guide --skill backend", "Single-binary backends: HTTP/JSON APIs, pure-MFL drivers for SQLite, PostgreSQL (SCRAM), MySQL/MariaDB, Redis, and MongoDB (all connection-pooled, uniform JSON rows → parse([]T{})), signed sessions, OAuth2/OIDC SSO, agent-first CLIs, and daemons."},
	{"deploy", "deploy", "machin guide --skill deploy", "Ship a machin web app to production: run it behind a reverse proxy (nginx/Caddy/Traefik/Cloudflare) correctly and safely — proxy-awareness (X-Forwarded-Proto/For → scheme/client_ip/base_url, Secure cookies), hardening (body cap, read timeout, access logs), a systemd unit, and a slim Docker image."},
}

// builtinNames is the set of builtin function names (from the catalog), memoized.
// Used to reject a user function that would silently shadow a builtin.
var builtinNames map[string]bool

func isBuiltinName(n string) bool {
	if builtinNames == nil {
		builtinNames = map[string]bool{}
		for _, b := range machinGuide().Builtins {
			builtinNames[b.Name] = true
		}
	}
	return builtinNames[n]
}

func machinGuide() guideCatalog {
	return guideCatalog{
		Frameworks: guideFrameworks(),

		Version: machinVersion,
		Schema:  "machin.guide/v3",
		Tagline: "Go-flavored, type-inferred, machine-first language; MFL compiles through C to a single native binary. Plain-text source, one declaration per line.",
		Keywords: []string{
			"func", "return", "if", "else", "while", "for", "range", "break", "continue",
			"select", "go", "chan", "make", "map", "struct", "type", "var", "arena",
			"extern", "export", "true", "false", "nil",
			// extern-block-only: `fn` declares a foreign function (distinct from `func`),
			// `cstruct` declares a C struct layout, and header/link/cflags are directives.
			"fn", "cstruct", "header", "link", "cflags",
		},
		Commands: []guideCommand{
			{"run", "machin run <file.mfl> [--safe] [--record <trace>|--replay <trace>] [--verify]", "compile to native and execute in one step. --record <trace> writes a deterministic-replay trace (the goroutine schedule + I/O log); --replay <trace> re-executes it byte-for-byte, feeding the recorded schedule and I/O instead of the real clock/stdin. SOUND because machin proves the program race-free — replay records the channel-op order, not memory accesses. A program that uses FFI leaves the determinism boundary, so its trace is flagged best-effort (replay warns, and --verify never certifies it FAITHFUL). Everything else that varies is captured — the channel schedule, concurrent prints, time, stdin, rand_bytes, file reads, raw fd sockets, and the HTTP/TLS/WebSocket reads (a recorded API response replays offline) — and `select` is gated, so those stay faithful and self-contained. (Interactive read_key/raw_mode TTY input is not yet captured.) DEADLOCK DETECTION is always on: machin channels are unbounded (send never blocks), so a deadlock is every live goroutine parked in a receive with no one left to send — the runtime detects that (quiescence: all parked + no channel send/close across a short window) and exits 2 instead of hanging forever. The report is a causal wait-cycle — each blocked goroutine (by its stable id path) and the channel id it can never receive from — so you see the cycle, not just a count; `machin run --json` (or MFL_RR_JSON) emits it as {\"deadlock\":true,\"goroutines\":N,\"blocked\":[{\"goroutine\":\"0\",\"recvOnChannel\":1},...]} an agent reads instead of reproduces. Correct concurrent programs are never flagged. Covers a blocking receive and a select-spin (a no-default select whose cases can never fire busy-polls, counted as parked so an all-parked program is caught). Blocking READS (socket/stdin) are NOT counted by default — an idle server waiting on accept/read must not be mistaken for a deadlock — but `machin run --deadlock-strict` (env MFL_DL_STRICT) opts a program in: a read that stalls with no progress across the window then counts as a park too, so a batch job/test/tool stuck on I/O is reported instead of hanging (an active reader still makes progress and is never flagged). Not covered even in strict: an infinite compute loop (undecidable) or a blocking FFI call."},
			{"replay", "machin replay <trace> [--json] [--verify] [--print <var>[,<var>...]]", "re-execute a recorded trace (from `machin run --record`). The trace embeds its program path + build flags, so you replay without re-naming the source; a recorded CRASH reproduces exactly. --json turns a crash into a structured causal report {panic, goroutine, scheduleOp, causalChain:[goroutine-ids of the channel ops that led here]} an agent reads instead of reproduces. --verify certifies the replay stayed faithful (see `run`). --print <var> is the value-query debugger: it rebuilds with a probe after each assignment to <var> and prints that variable's value history (deterministic, since replay is) as `probe <goroutine> <var> = <value> @op<n>` on stderr — the last line before a panic is the variable's value at the crash. Scalars/strings only; a normal build emits no probes."},
			{"build", "machin build <file.mfl> [-o out] [--target native|wasm|wasm-freestanding|windows|macos-arm64|macos-x86_64|android-lib] [--java-package <pkg>] [--abi <list>] [--static] [--emit-c] [--safe] [--race-safe] [--cflags \"...\"] [--ldflags \"...\"] [--static-link <name>]", "compile to a native binary. (or a wasm module with --target wasm, mark exports with `export func`; or a Windows x86-64 .exe with --target windows). --static bundles SQLite for a FROM-scratch binary (pair with CC=musl-gcc). On glibc a --static binary resolves hostnames itself — /etc/hosts then A/AAAA queries over UDP to the nameservers in /etc/resolv.conf, no NSS — because glibc's getaddrinfo() dlopen()s host libc modules and dies on a glibc-version mismatch (#764); MFL_HOSTS_FILE / MFL_RESOLV_CONF relocate those two files. musl builds keep musl's own resolver; --emit-c prints the generated C and stops; --safe inserts bounds/div-zero/overflow checks; --race-safe refuses to build if a data race is inferred (see `check`). The windows target (needs zig; override with ZIG=) cross-compiles the POSIX-independent core — stdio, strings/maps/slices, arena + arena_reset, goroutines/channels/select (winpthreads — and CI now RUNS a goroutine fan-in plus a select on a real windows runner, rather than only compiling one), math, file I/O, plus SQLITE and ZLIB (each compiled in from vendored source rather than needing a library the user must find; SQLite is the same amalgamation the native --static build uses — it carries its own Win32 VFS, so no external DLL; verified by CI running the cross-compiled .exe on a real windows-latest runner, not merely compiling it); TERMINAL RAW MODE (raw_mode/read_key) maps onto the console API (SetConsoleMode + _kbhit/_getch, peeking a redirected stdin so it never blocks) and CI runs the cross-compiled .exe off a tty, where it must match POSIX exactly; regex works too — mingw-w64 has no <regex.h>, so it compiles the vendored TRE (see the windows-target entry). For a vendored C library keep paths out of the source: --cflags \"-I<dir>\" --ldflags \"-L<dir>\" (repeatable, space-split; the CFLAGS/LDFLAGS env vars are NOT read), and --static-link <name> swaps -l<name> for lib<name>.a (fails if there is no archive; the library's own dependencies still need their link lines). The macos-arm64/macos-x86_64 targets (needs zig; override with ZIG=) cross-compile to a Mach-O via zig's bundled macOS SDK sysroot — no Apple SDK needed (#858); same feature set as native (the emitted C is identical — __APPLE__ branches do the work), with SQLite/zlib compiled in from vendored source and TLS/crypto/XEdDSA needing a macOS OpenSSL/libsodium via MACHIN_MACOS_OPENSSL/MACHIN_MACOS_SODIUM; --static is rejected (no static libSystem). On a macOS host, TLS/crypto/XEdDSA builds find Homebrew's keg-only openssl@3/libsodium automatically (#852) — brew install openssl@3 is the usual prerequisite."},
			{"encode", "machin encode [--no-check] <src...>", "mint canonical MFL (one declaration/line) from loose Go-like .src; multiple files concatenate (compose a framework with an app); framework/*.src resolve from the binary. --no-check only canonicalizes (no parse/typecheck), so a library file with no main encodes alone."},
			{"check", "machin check [--json] [--all] <src...>|--stdin", "lex/parse/typecheck + inferred data-race analysis + advisory falsification — no cc, milliseconds — the fast write→check→fix loop. By default only functions reachable from main/exported roots are typechecked; --all makes EVERY declared function a root instead (library files with no main are fine under --all) — use it to verify declarations before callers exist. --json returns {ok, errorCount, diagnostics:[{severity, phase, code, message, decl, line, snippet}], warnings:[...]}, exit 0 iff no errors. Branch on the stable `code` (type-mismatch/undefined-name/undefined-field/arity-mismatch/parse-*/no-main/unsupported-construct/...), NOT the message text; `decl` is the function to fix. The `race` phase reports inferred data races with NO annotations (the guarantee Rust needs Send/Sync for): RACE001 write/write, RACE002 read/write, RACE004 use-after-move (value used after `ch <- v` moved it), each with a counterexample in `message`. The `falsify` phase (in `warnings`, advisory — never fails check/build) reports bounded bug counterexamples: FALS001 index out of range, FALS002 divide/modulo by zero, FALS010 postcondition (`ensures`) violated, each with the exact failing input. The `deadlock` phase (also advisory `warnings`) reports DL001: a receive on a channel that nothing ever sends to or closes — a guaranteed deadlock, found at COMPILE time (machin channels are unbounded, so such a receive blocks in every schedule). False-positive-free: a channel is treated as fed unless the analysis PROVES it's never fed (following the channel through goroutines/calls via a per-function fixpoint; a use it can't account for is conservatively a feed), so a clean result is not a proof of deadlock-freedom — the runtime detector catches the rest. The `arena` phase (also advisory `warnings`) reports two codes. ARENA001: a value ALLOCATED INSIDE an `arena { }` block that escapes to a location outliving the block (assigned to an outer variable / named return, stored into an outer slice/struct) — after the block's bulk memory reclamation that reference DANGLES. This includes a CLOSURE that captures an arena-tainted variable and then escapes: the capture is read inside the block but stored in the closure's block-outliving environment, so calling it after reclamation reads freed memory (a captureless closure, or one capturing only a parameter, is safe). ARENA002: ANY `return` inside an arena block — the generated code returns before the block's cleanup runs, so it leaks the block's allocations AND leaves the current-arena pointer dangling into the freed stack frame (later allocations corrupt); this fires regardless of the returned value, so move the `return` after the arena block. Unlike the falsify/deadlock passes this is SOUND + conservative (like the race pass): a clean result PROVES nothing escapes, so the arena's reclamation is safe — memory safety without a borrow checker or lifetime annotations, all inferred. Taint tracks provenance (only values allocated inside the block; parameters/outer variables/globals are pre-existing and safe) with a result-kind gate (a scalar like `len(s)` never carries arena memory, so the `total = total + len(s)` accumulator stays clean); channel sends are not escapes for ordinary values (the runtime deep-copies them) — but a value that CARRIES a channel (chan T, or a struct/slice/map containing one) IS an escape through a send, select send, or go-argument, because a chan crosses those boundaries as a bare mfl_chan* that would dangle after reclamation. Provenance is INTERPROCEDURAL: a per-function return summary (computed to a call-graph fixpoint) records whether a function returns freshly-allocated heap or passes a parameter through, so a pass-through helper (r = s) called on a pre-existing value inside the block does NOT report an escape, while a helper that allocates (r = a concatenation of s) still does. Reserve a full `build` for when you actually need the binary."},
			{"certify", "machin certify [--json] <src...>", "translation validation — the self-certifying compiler. Every other guarantee (race-freedom, falsify, replay) assumes the compiler faithfully implemented your source; this checks that assumption per build. It runs each function through machin's own concrete interpreter (the SOURCE semantics) AND the actually-compiled binary (the CODEGEN semantics) over the same bounded input space (the falsifier's domain: ints [0,1,-1,2,3], slice len ≤ 3) and confirms they produce identical results — or reports the EXACT input where the compiler diverged (a TRV001 miscompilation, with source-value vs compiled-value). Per-function verdict: `certified` (finite domain, whole space agreed), `certified-bounded` (agreed up to the bounds), `partial` (agreed on the modeled inputs; some not modeled), `unknown` (not validatable — e.g. a non-scalar return in this version), `miscompiled`. Honest, falsifier-style: a clean result means 'no miscompilation found within bounds', NEVER 'the compiler is proven correct'; unsound-complete, so every divergence reported is real. Exits non-zero on a miscompilation. Only instantiated (actually-compiled) functions are validated. Validates int/float/bool/string returns, structs, and []int (built via literal + append) — via the json() canonical form; a return json() can't serialize (closure/channel/map) stays unknown."},
			{"alias", "machin alias [--json] <src...>", "REPORT ONLY (#578 step 1) — which local slices are provably UNALIASED, and why the rest are not. A slice whose backing array no other live reference observes could be grown in place by `append` instead of the current allocate-fresh-and-memcpy, which is the whole of machin's remaining gap to Rust on the array-heavy sieve (79ms of appends vs Rust's 27ms; an in-place prototype hit parity). NO CODEGEN CONSUMES THIS YET — it exists so the proof is reviewable before anything depends on it. FAIL-CLOSED: every operation on a candidate must be on a whitelist of forms that cannot leak a reference (append-to-self, index read/write, len, range); anything else, INCLUDING an AST node the analysis does not recognise, refuses the slice. The rejected alternative was a dynamic `shared` bit on the slice header, which fails OPEN — a header-copy site nobody thought of leaves an alias unmarked, and an unmarked alias is silent corruption. FLOW-SENSITIVE: an alias created AFTER the last append cannot observe a moved array, so it does not disqualify; that is not a nicety, since a first flow-insensitive version was sound but fired on almost nothing real (\"build it, then use it\" is the dominant shape). Every refusal names the disqualifying construct, so it is auditable."},
			{"falsify", "machin falsify [--json] [--repro <dir>] [--strict] <src...>|--stdin", "bounded bug-finder: enumerates small concrete inputs and returns the EXACT input that breaks a function (FALS001 index out of range, FALS002 divide/modulo by zero, FALS010 postcondition violated); reaches through calls (interprocedural) and struct fields. Design-by-contract: a function may carry declarative `requires <expr>` / `ensures <expr>` clauses on its signature (after the return list, before the body) — `requires b != 0` is a precondition that FILTERS the input domain (inputs failing it are not counterexamples, so it suppresses a would-be FALS002); `ensures r >= 0` (references named returns) is a postcondition, and an input satisfying every `requires` that makes an `ensures` false is a FALS010. Unsound-complete — finds bugs, never proves absence — so a clean result means 'no bug within bounds', not 'correct'; the `--json` envelope {ok, counterexamples, findings, coverage, functions:[{fn, verdict, tried}], bounds:{sliceLenMax, intDomain, callDepth}} NEVER claims proved. False-positive-free by construction. --repro <dir> writes one runnable .mfl per finding (FALS001/002 panic under --safe at the predicted trap; a regression test). --strict exits non-zero on any counterexample (for CI; advisory by default). --prove switches from the sparse bug-finding sample to a DENSE, fully-covered bounded space: exhausting it clean earns an honest `proved` verdict (finite/bool-only domains — a total proof) or `proved-bounded` (int/[]int — proof only up to the reported `bounds`, NEVER 'correct'); float/string params (infinite domains) and any unmodeled path block a proof (verdict stays clean/unknown). --prove also finds bugs the sparse sample misses."},
			{"equiv", "machin equiv <f> <g> [--json] <src...>", "bounded equivalence oracle — prove two functions are observationally equivalent, or return the exact input where they diverge. Runs BOTH functions through machin's own interpreter (the same evaluator certify and the falsifier use) over f's bounded input domain (the falsifier's: ints [0,1,-1,2,3], slice len ≤ 3) and compares canonical outputs. This is the verification step behind provable superoptimization (accept a faster rewrite only when it's proven equivalent) AND a standalone 'did my refactor change behavior?' tool: `machin equiv sum_loop sum_formula prog.mfl` proves a loop equals its closed form, or catches a wrong rewrite as `DIVERGES: sum_loop(1)=1 but sum_bad(1)=0`. Verdicts: `equivalent` (finite domain e.g. bool-only — whole space agreed, a total result), `equivalent-bounded` (agreed on every checked input up to the int/slice bounds — NOT a total proof), `diverges` (a hard counterexample: the exact input + both values; exits non-zero), `inconclusive` (arity mismatch, unbounded param domain, or a body the interpreter can't model — never a silent 'equivalent'). f and g must take the same number of params. Honest/falsifier-style: a clean `equivalent-bounded` means 'no divergence found within the bounds', never 'proven equal for all inputs'. --json emits {f, g, verdict, tried, compared, input?, fValue?, gValue?}."},
			{"optimize", "machin optimize [--json] <src...>", "provable superoptimization — propose faster equivalent code and keep ONLY the rewrites the equivalence oracle (see `equiv`) proves. For every instantiated, bounded-domain function it tries semantics-preserving rewrites — constant folding (a + 2*3 -> a + 6), algebraic identity elimination (a*1 + 0 -> a, x - x -> 0, x*0 -> 0 for pure x), strength reduction (x*8 -> x<<3) — and GATES each through the bounded equivalence check before accepting it. What makes it 'provable': unlike a classic optimizer whose rules you must trust, each applied rewrite carries an equivalence verdict, and a speculative-but-unsound rule is CAUGHT, not shipped. E.g. lowering signed x/2 to x>>1 is refuted with the exact input — `halve(-1) would change from 0 to -1` — and dropped. Per function it reports each pass (✓ proven equivalent[-bounded] / ✗ rejected-by-oracle with the counterexample / · skipped-not-certifiable), the rendered optimized function, and a static COST estimate `before → after (−N%)` quantifying the rewrite. Cost = latency-weighted operation count (mul=4, div/mod=5, shift/add/bitwise/cmp=1; loop bodies ×10), the deterministic, backend-independent proxy superoptimizers rank equivalent sequences by — NOT a wall-clock claim. It is a cost model on purpose: `machin build` compiles through `cc -O2`, so the C backend already applies these same peephole rewrites and micro-benchmarking them would measure noise; the model ranks the rewrites honestly, and the large wall-clock wins come from algorithmic rewrites. Honest/bounded like the rest of the evidence tools: `equivalent-bounded` means agreed over the falsifier's bounded domain (ints [0,1,-1,2,3], slice len ≤ 3), not a proof for all inputs. --json emits {funcs:[{fn, passes:[{rule, verdict, detail}], optimized, note, costBefore, costAfter}], applied, rejected, costBefore, costAfter}. Rewrites only arithmetic/control-flow bodies (not closures/channels); functions with an unbounded param domain are noted, not optimized."},
			{"superopt", "machin superopt <fn> [--json] <src...>", "search-driven rewrite DISCOVERY — where `optimize` applies a fixed catalog of peephole rules, this SEARCHES for a cheaper equivalent of <fn> from scratch via bottom-up enumerative synthesis over an arithmetic grammar (params, small constants, + - * / % and, for one-parameter functions, shifts << >>), enumerated in COST order and pruned by observational equivalence (one representative per distinct behavior — the first, hence cheapest, in cost order). It finds rewrites the fixed rules cannot: strength reduction (a*8 → a<<3), reassociation/factoring (a*3+a*5 → a<<3), and even LOOP ELIMINATION — a constant-count loop `for i<3 { s=s+a }` is discovered to equal `a+(a+a)`, cost −90%. The result is the provably cost-minimal form within the grammar (e.g. tripling is `a+(a+a)`, cost 2, not the costlier `a*3`). Two-parameter functions use a leaner grammar (no shifts) so the squared search space stays tractable. Int→int functions with 1–2 params (others declined with a note). Two overfitting guards, because synthesis-from-examples can match the samples yet differ elsewhere: (1) the sample domain is DENSE (ints −6..6, or −4..4 per param for 2 params), far more constraining than a few points — this is what correctly REFUSES sum-to-n → n(n+1)/2, which disagrees on negatives (the loop returns 0 for n≤0); (2) the winning candidate is re-checked over a WIDER domain (−20..20) and discarded on any disagreement, then certified through the same equivalence oracle as `equiv`/`optimize`. Honest/bounded: the verdict is `equivalent-bounded` (agrees over the checked inputs), NEVER 'equivalent for all inputs' — a synthesized rewrite is an evidence-backed SUGGESTION to review, not a structural proof, and the output says so. Only a STRICTLY cheaper (by the cost model) equivalent is reported. --json emits {fn, found, expr, optimized, verdict, costBefore, costAfter, explored, distinct, widePoints, note}."},
			{"test", "machin test [--json] [--cover] <src...>", "run MFL test files: composes framework/test.src ahead of the given sources (same multi-file compose as `encode` — pass a framework module alongside its test file to test it), builds+runs the result as one program, reports the pass/fail tally. framework/test.src provides `assert(cond, msg)`, `assert_eq_int(got, want, name)`, `assert_eq_str(got, want, name)`, and `test_summary()` (call last in main() — prints the tally, exits 1 on any failure). --json returns {ok, passed, failed, files}. One composed program per invocation — run it once per test suite, not once for a whole tree. --cover adds FUNCTION-ENTRY coverage (#589): per source file, which declared functions were entered at least once, plus the names of those that were not. The verdict names its own granularity (\"kind\":\"function\") because entry coverage is much weaker than statement or branch coverage and must never be quoted as either. The DENOMINATOR comes from the parsed AST, not from emitted code: machin only instantiates functions something calls, so counting emitted functions would report 100% while silently excluding every function no test reaches. A function that IS compiled but never entered (called only from a branch that does not run) reports uncovered too — the metric is entry, not instantiation — and a generic's monomorphized instances collapse to the one function you wrote. --cover changes instrumentation only; the pass/fail tally is identical with and without it. --cover also emits a SEPARATE statement-coverage block (\"kind\":\"statement\") listing the functions containing at least one unexecuted statement — because a function can read 100% covered at function level while whole branches go unexercised, and the two numbers answer different questions (\"was this ever called\" vs \"did this code run\"). Never quote the function number as if it were the statement one."},
			{"pack", "machin pack <file.mfl>", "emit the dense base64 distribution form (`run` reads either plain or packed)"},
			{"guide", "machin guide [--text] [--skill <name>] [--framework <name>]", "this version-exact catalog as JSON (--text for prose; each builtin has sig plus structured params/variadic/returns); --framework <name> (names are in the top-level frameworks list, e.g. machweb) emits that module's functions and structs with types inferred from its source; --skill <start|web|gamedev|backend|deploy> prints a domain how-to"},
			{"framework", "machin framework list|<name>|--vendor", "inspect the embedded framework modules (machweb, db drivers, …); --vendor writes a local copy"},
			{"skill", "machin skill install", "register the agent skills where coding agents look (~/.agents/skills + detected editor dirs)"},
		},
		Domains: guideDomains,
		Proof: guideProof{
			SelfHosting: "The compiler is written in machin: it compiles its own source (lex -> parse -> typecheck -> codegen) and the result reproduces itself byte-for-byte — a full bootstrap fixpoint, zero Go in the toolchain. See CHANGELOG v0.84.0 (compiles itself) and v0.85.0 (the no-Go bootstrap).",
			Benchmarks: []guideBenchmark{
				{
					Axis:      "agent write cost",
					Result:    "a REST+SQLite API: 388 tokens to author (ties Python's 383, ~36% fewer than Go's 527), ships as a 44 KB dependency-free static binary",
					Reproduce: "bench/rest-sqlite: ./run.sh (build+smoke-test); python3 measure.py (token counts, needs tiktoken)",
				},
				{
					Axis:      "native runtime speed",
					Result:    "vs C and C++ (-O3), Rust -O3 and Zig ReleaseFast on 4 kernels with identical output, timed interleaved (2026-12-10, shared loaded host, so a few percent is a tie): about level with C (hand-written C is ~11% ahead on recursive fib(40), ties elsewhere); fib(40) ~40% faster than Rust and ~35% faster than Zig; mandelbrot, sieve and integer sum within ~6% of Rust and Zig. The C++ sieve is ~1.5x slower there because it grows a std::vector with push_back. machin's sieve gap was append copying on growth, fixed in #578 (`machin alias` proves a local slice unaliased, then codegen grows it in place)",
					Reproduce: "bench/native-speed: ./run.sh (needs machin, cc, gcc, g++, rustc, zig, python3)",
				},
				{
					Axis:      "cold start & ship size",
					Result:    "92.9 kB static binary, 0.49 ms cold start, 108 kB resident memory serving the same HTTP hello endpoint as Node (178 MB / 28.9 ms / 51 MB) — 1916x smaller, 59x faster start, 477x less RAM. Note: that figure is the libc+SQLite case only — see the next row for a TLS-calling app, which is bigger and has its own honest number",
					Reproduce: "bench/cold-start: ./build.sh (sizes); python3 measure.py (cold-start + RSS); ./images.sh (Docker image sizes, needs Docker)",
				},
				{
					Axis:      "TLS-calling app, FROM scratch",
					Result:    "a program using http_get/https_get: 26.5 kB dynamic vs 5.28 MB fully static (OpenSSL + an embedded ~245 KB CA root bundle) — verified in a genuine empty `FROM scratch` container: a real HTTPS request with full certificate verification succeeds, and a known self-signed/untrusted cert is correctly rejected (proving verification is active, not disabled)",
					Reproduce: "bench/tls-static: ./run.sh (build+measure+run; verifies the FROM-scratch case too if Docker is installed)",
				},
				{
					Axis:      "data-race safety",
					Result:    "a textbook shared-counter race (4 threads, no sync): `machin check` catches it at compile time on the untouched code (RACE001) and `--race-safe` refuses the build; Go's compiler accepts it silently (and visibly corrupted the output on this run — confirmed an independent bug, not a false claim, via `go run -race`); Rust's naive translation fails to compile (E0133), and its safe fix needs `Arc<AtomicI64>`/`Ordering` wrapper types machin's zero-annotation channel-based fix doesn't. Numeric output alone is NOT reliable evidence of a race either way (machin's racy build printed the correct sum here too) — which is exactly why compile-time detection beats hoping a test run exposes it",
					Reproduce: "bench/race-freedom: ./run.sh (needs machin, go, rustc)",
				},
				{
					Axis:      "compile-time bug reports vs Rust & Zig",
					Result:    "the differentiator is WHEN you learn about the bug, not speed. A guaranteed deadlock (receive on a channel nothing sends to): machin reports DL001 at compile time AND exits 2 at runtime with a causal wait-cycle; rustc and zig both accept it silently and the program HANGS FOREVER (killed at 5s) — Rust prevents data races, it has never prevented deadlocks. An out-of-range index: `machin falsify` reports FALS001 with a concrete failing input before the program runs; rustc and zig say nothing. HONEST COUNTERWEIGHT: at RUNTIME Rust wins — it keeps bounds checks in release and traps (exit 101), while machin's DEFAULT build omits them exactly like Zig ReleaseFast (machin printed a silent wrong `0`, Zig read `281479271677952` out of adjacent memory, both exit 0); both need an opt-in (--safe / ReleaseSafe). So the claim is 'machin tells you earlier', NOT 'machin is safer than Rust'",
					Reproduce: "bench/evidence: ./run.sh (needs machin, rustc, zig)",
				},
				{
					Axis:      "build time & binary size vs Rust & Zig",
					Result:    "build time is NOT a machin win: bare `rustc -C opt-level=3` builds these single-file kernels in ~57ms vs machin's ~87-122ms (machin's number includes its cc -O2 backend run). Binary size IS: stripped and both dynamically linked, machin is ~14 kB vs Rust's ~335 kB, because there is no std runtime to link. Read that as a FIXED OFFSET (~320 kB), not a ratio — machin's hello world and its fib(40) are byte-identical in size and Rust's differ by 2%, so both numbers measure each toolchain's floor rather than the program; real code adds real bytes to both (machin's JSON+HTTP example is ~12 kB above its own floor). Against ZIG machin does NOT win on size: zig 0.15.2's FULLY STATIC stripped binary is ~16 kB — about the size of machin's DYNAMIC one, and ~60x smaller than machin's own --static build (~940 kB, which bundles SQLite). An earlier version of this claimed Zig was only ~2x better statically (491 kB); that figure came from zig 0.16.0, which inflates it ~32x. The size win is over Rust, not over Zig. Against Zig, machin wins build time: ~3x faster than a WARM Zig build and ~35x faster than a cold one (Zig 0.15.2: 290ms warm, 3.5s cold). Which Zig matters — 0.16.0 (current stable, NOT a beta as an earlier version of this claimed) does not reuse its cache for these builds and takes ~13s warm, a ~45x regression vs 0.15.2 reproduced on official ziglang.org binaries; quoting that would credit machin with a ~130x win that is really someone elses caching bug",
					Reproduce: "bench/compile-speed: ./run.sh (needs machin, rustc, zig, python3)",
				},
			},
		},
		Types: []guideNote{
			{"int", "64-bit signed"},
			{"float", "double"},
			{"bool", "true/false"},
			{"string", "immutable UTF-8 bytes; zero value \"\""},
			{"bytes", "NUL-safe binary buffer (ptr+len); from bytes()/from_hex(); inspect with len/byte_at/to_hex. For binary protocols & crypto (strings truncate at NUL)"},
			{"[]T", "slice. make([]T, n) preallocates n ZEROED elements (not n slots of garbage — index straight in); make([]T, len, cap) also reserves capacity, so an append loop never reallocates AT ALL — reach for it whenever you know roughly how many elements you are about to append, since not growing beats the in-place growth of #578. A capacity below the length is raised to the length rather than trusted (a slice whose len exceeds its allocation makes the next index a heap overrun); a negative size clamps to 0. Otherwise append to grow; for i, v := range. T can be a struct, another slice, or `func` (`[]func{}` — a slice of closures, for dispatch tables / effect lists). Slice-range s[lo:hi] / s[lo:] / s[:hi] (lo defaults 0, hi defaults len(s)) ALWAYS returns a fresh COPY, never a view sharing s's backing storage — matches substr's copy semantics on strings and means mutating the result (e.g. via append or index-assign) never affects s. Bounds (0 <= lo <= hi <= len(s)) are checked unconditionally, like s[i] under --safe; a violation panics the same way. The same s[lo:hi] / s[lo:] / s[:hi] form works on a string — it IS substr(s, lo, hi), so bounds clamp instead of panicking and the result is a fresh NUL-terminated copy — and on bytes (bytes_sub(b, lo, hi), same clamping). On any other type it is a compile-time error, not broken C (#814)"},
			{"map[K]V", "K is int or string; make(map[K]V); has/delete/keys"},
			{"struct", "type T struct { f T ... }; value semantics; T{f: v}"},
			{"chan T", "make(chan T); ch <- v; <-ch; close; for v := range ch; v, ok := <-ch"},
			{"func", "first-class closures; captured by reference"},
		},
		Builtins: []guideBuiltin{
			// io
			{"print", "(...) ->", "write args, no trailing newline", "io"},
			{"println", "(...) ->", "write args + trailing newline", "io"},
			{"eprint", "(...) ->", "print to STDERR (no trailing newline, flushed) — progress/diagnostics that must not pollute a JSON stdout. Writes to the process stderr stream; NEVER write_file(\"/dev/stderr\", ...), which re-opens with O_TRUNC and wipes a redirected log on every call (#662)", "io"},
			{"eprintln", "(...) ->", "println to STDERR: args + trailing newline on the process stderr stream. The agent-first CLI contract (JSON on stdout, progress on stderr) — a per-step log line, a warning, a progress counter (#662)", "io"},
			{"input", "() -> string", "read one stdin line (newline stripped; \"\" at EOF)", "io"},
			{"read_stdin", "() -> string", "read all of stdin verbatim until EOF (exact bytes; no line splitting)", "io"},
			{"flush", "() ->", "flush buffered stdout (prompt output through a pipe)", "io"},
			{"raw_mode", "(int) -> int", "put the terminal in cbreak/no-echo mode (1), the same with signal keys off so Ctrl-C arrives as a byte (2), or restore it (0). Also restored on exit and on SIGINT/SIGTERM/SIGHUP/SIGQUIT, not on SIGKILL (for TUIs/games)", "io"},
			{"read_key", "() -> string", "non-blocking single-key read: a 1-char string, or \"\" if no key is waiting (needs raw_mode for live input)", "io"},
			{"read_file", "(string) -> string", "read a whole file (\"\" on error)", "io"},
			{"read_file_bytes", "(string) -> bytes", "read a whole file's raw bytes, NUL-safe (empty on error) — for binary assets", "io"},
			{"read_file_at", "(string, int, int) -> bytes", "read nbytes at a byte OFFSET in a file -> bytes (short at EOF, empty on error). The positional READ, mirroring write_file_at: pull ONE range out of a large file without copying the whole thing. Reading N ranges of a file with read_file_bytes is quadratic in its size — verifying a 264 MB torrent piece by piece read 279 GB — so use this whenever the range, not the file, is what you want", "io"},
			{"mmap_file", "(string) -> (int, int)", "memory-map a file read-only -> (pointer-as-int, byte size), or (0,0) on error. MULTI-ASSIGN ONLY: p, n := mmap_file(path). Zero-copy: read the mapped bytes with peek_i8/peek_u8/peek_i32/peek_f32 (pages fault in lazily) instead of read_file_bytes + a copy — for large on-disk buffers like a model checkpoint. Read-only, native only; the mapping lives until the process exits", "io"},
			{"write_file", "(string, string) -> int", "write a file (text; -1 on error)", "io"},
			{"write_file_bytes", "(string, bytes) -> int", "write raw bytes to a file, NUL-safe (-1 on error) — for binary uploads/assets", "io"},
			{"write_file_at", "(string, int, bytes) -> int", "write bytes at a byte OFFSET in a file, creating it if absent and extending it (with a hole) past the end -> bytes written (-1 on error). The positional write: fill a file OUT OF ORDER — a torrent piece, a block in a paged store — without buffering the whole file in RAM. Note mmap_file is read-only, so this is the only random-access write", "io"},
			{"write_file_raw", "(string, int, int) -> int", "write a raw memory region (ptr, nbytes) to a file in one fwrite; for large buffers a bytes value cant hold (e.g. a KV-cache snapshot)", "io"},
			{"read_file_raw", "(string, int, int) -> int", "read a file into a raw memory region (ptr, nbytes) in one fread; returns bytes read, -1 on open error", "io"},
			{"remove", "(string) -> int", "delete a file (0 ok; -1 error)", "io"},
			{"rename", "(string, string) -> int", "move/rename a file (0 ok; -1 error): atomic on one filesystem and replaces an existing target -- the stage-then-swap primitive (write x.tmp, then rename it over x; also swaps a running binary without ETXTBSY). Across filesystems it fails: copy then rename", "io"},
			{"list_dir", "(string) -> []string", "directory entries (excludes . / ..)", "io"},
			{"stat", "(string) -> (int, int, int)", "file metadata in ONE syscall -> (kind, size, mtime). MULTI-ASSIGN ONLY: kind, size, mtime := stat(path). kind: 0 missing, 1 file, 2 directory, 3 other; size -1 and mtime 0 when the path cannot be stat'd; mtime is Unix seconds. Follows symlinks (like Go's os.Stat). This is what makes a recursive walk writable: every list_dir() entry may be a subdirectory", "io"},
			{"is_dir", "(string) -> bool", "true if the path is a directory (follows symlinks); false if missing", "io"},
			{"file_size", "(string) -> int", "size in bytes, or -1 if the path cannot be stat'd — the cheap way to skip a huge file without reading it", "io"},
			{"is_symlink", "(string) -> bool", "true if the path itself is a symlink (lstat — does NOT follow). The cycle guard for a recursive walk: a link back up the tree makes a following walk loop forever. Always false on Windows (no lstat)", "io"},
			{"mkdir", "(string) -> int", "create a directory (0 ok; -1 error)", "io"},
			{"fsync", "(string) -> int", "flush a file (or a DIRECTORY) to the storage device (0 ok; -1 error). write_file returns when the data is only in the page cache, so a power loss can still lose it. Durable write = write_file -> fsync(file) -> fsync(dir), because creating the file is a directory change that must be synced too", "io"},
			{"proc_spawn", "(string) -> int", "start a shell command with stdin/stdout piped (stderr inherited) and return a handle (>0; -1 on failure). Unlike exec it streams: pair with proc_write/proc_read_line, then proc_wait. POSIX only (Windows returns -1)", "cli"},
			{"proc_write", "(int, bytes) -> int", "write all of a bytes value to the process's stdin (0 ok; -1 error/closed)", "cli"},
			{"proc_close_stdin", "(int) -> int", "close the process's stdin so it sees EOF (0 ok; -1 error)", "cli"},
			{"proc_read_line", "(int) -> string", "read one line of the process's stdout, INCLUDING the trailing newline; blocks until a line or EOF. \"\" means EOF", "cli"},
			{"proc_kill", "(int) -> int", "send SIGTERM to the process (0 ok; -1 error)", "cli"},
			{"proc_wait", "(int) -> int", "close stdin, reap the process, free the handle; returns its exit code (128+signal if killed; -1 bad handle)", "cli"},
			// cli / process
			{"args", "() -> []string", "command-line args (args()[0] is program path)", "cli"},
			{"env", "(string) -> string", "environment variable (\"\" if unset)", "cli"},
			{"exit", "(int) ->", "terminate the process with a status code", "cli"},
			{"system", "(string) -> int", "run a shell command, return its exit code (-1 if unlaunchable). For process orchestration, e.g. spawning a detached daemon: system(\"./app serve >log 2>&1 &\")", "cli"},
			{"exec", "(string) -> (int, string, string)", "run a shell command and CAPTURE its output (via temp files in $TMPDIR, default /tmp; Windows ignores TMPDIR) -> (exit_code, stdout, stderr). MULTI-ASSIGN ONLY: code, out, err := exec(\"ssh host mongodump ...\"). Captured text is NUL-terminated (redirect binary output to a file in the command). For SSH/mongodump/gzip pipelines and any tool whose output you need", "cli"},
			// time
			{"now", "() -> int", "wall-clock Unix seconds", "time"},
			{"now_ms", "() -> int", "wall-clock milliseconds", "time"},
			{"mono_ns", "() -> int", "monotonic nanoseconds for measuring durations (subtract two readings; the zero point is unspecified, so it is not a timestamp). Real resolution depends on the OS", "time"},
			{"sleep", "(int) ->", "pause for N milliseconds", "time"},
			{"time_fields", "(int) -> []int", "decompose a unix timestamp (local) -> [year,month,day,hour,min,sec,weekday(0=Sun),yearday]", "time"},
			{"time_format", "(int, string) -> string", "format a unix timestamp (local) with a strftime pattern (%Y %m %d %H %M %S %A %B %z %Z %F %T ...)", "time"},
			{"time_format_utc", "(int, string) -> string", "like time_format but in UTC (gmtime) — the form .ics / RFC-3339 stamps want", "time"},
			{"time_make", "(int, int, int, int, int, int) -> int", "build a unix timestamp from local calendar fields (year,month,day,hour,min,sec); inverse of time_fields, normalizes overflow", "time"},
			// convert
			{"str", "(int|float|bool|string) -> string", "format a value: number, bool (\"true\"/\"false\"), or string (identity)", "convert"},
			{"int", "(number) -> int", "truncate to int", "convert"},
			{"float", "(number) -> float", "int -> float (identity on float). MFL has no implicit int->float, so a concrete int (fn return, byte_at, len, ...) needs this to enter float math", "convert"},
			{"parse_int", "(string) -> int", "parse an integer (0 if non-numeric)", "convert"},
			{"parse_float", "(string) -> float", "parse a floating-point number (strtod; 0.0 if non-numeric)", "convert"},
			{"ult", "(int, int) -> bool", "a < b with both read as unsigned 64-bit", "convert"},
			{"udiv", "(int, int) -> int", "unsigned 64-bit a / b. b == 0 behaves as / does (--safe panics)", "convert"},
			{"urem", "(int, int) -> int", "unsigned 64-bit a % b. b == 0 behaves as % does (--safe panics)", "convert"},
			{"umulh", "(int, int) -> int", "high 64 bits of the unsigned 128-bit product a * b (the low 64 are a * b)", "convert"},
			{"ushr", "(int, int) -> int", "logical (zero-filling) right shift; >> is arithmetic and copies the sign bit. A count outside 0..63 (negative included) gives 0 (for << also 0; for >> the sign fill, 0 or -1). For hashes, binary formats, emulators", "convert"},
			{"f64_bits", "(float) -> int", "reinterpret a double's IEEE-754 bits as an int64 (for byte-level (de)serialization, e.g. BSON doubles); inverse f64_from_bits", "convert"},
			{"f64_from_bits", "(int) -> float", "reinterpret an int64 bit pattern as a double (inverse of f64_bits)", "convert"},
			// math (libm, linked -lm only when used; numeric in, float out)
			{"sqrt", "(number) -> float", "square root", "math"},
			{"cbrt", "(number) -> float", "cube root", "math"},
			{"pow", "(number, number) -> float", "x raised to y", "math"},
			{"exp", "(number) -> float", "e^x", "math"},
			{"log", "(number) -> float", "natural log; also log2, log10", "math"},
			{"sin", "(number) -> float", "sine (radians); also cos, tan", "math"},
			{"asin", "(number) -> float", "arcsine; also acos, atan", "math"},
			{"atan2", "(number, number) -> float", "atan(y/x) with quadrant (y, x)", "math"},
			{"hypot", "(number, number) -> float", "sqrt(x*x+y*y) without overflow", "math"},
			{"floor", "(number) -> float", "round toward -inf; also ceil, round, trunc", "math"},
			{"abs", "(number) -> float", "absolute value (float; fabs)", "math"},
			{"fmod", "(number, number) -> float", "floating-point remainder of x/y", "math"},
			{"pi", "() -> float", "the constant pi", "math"},
			{"noise2", "(number, number) -> float", "Perlin gradient noise (2D), deterministic, ~[-1,1], smooth. Layer it (fbm) by summing octaves at scaled freq/amp", "math"},
			{"noise3", "(number, number, number) -> float", "Perlin gradient noise (3D) — animate 2D noise over time, or volumetric", "math"},
			// raw memory (pointers are ints) — build C buffers/structs for the FFI
			{"arena_reset", "() -> int", "free the CURRENT goroutine's value-arena chain in place, without ending the goroutine — hands all strings/slice-backings/closure-envs allocated so far back to the OS. The escape hatch for a long-running SINGLE-ACTOR server (one that can't run each request in its own goroutine, e.g. a non-thread-safe store): the main goroutine's arena otherwise grows forever, so call arena_reset() at a quiescent point to keep RSS flat. UNCHECKED, unlike an `arena { }` block (whose escape analysis PROVES nothing escapes): you assert NO arena-allocated value is still reachable — a survivor dangles. Keep any cross-reset state in malloc-backed maps/channels or on disk. Prefer `arena { }` when the lifetime is a lexical scope; reach for arena_reset() only across the request loop of a persistent single-actor server. On glibc it also runs malloc_trim(0) so the freed pages are RETURNED TO THE OS (RSS actually drops, not just the C heap free-list); no-op on musl/macOS (their allocators already release freed spans). PERSISTENCE RULE: string literals, env() values, and args() values SURVIVE arena_reset() (their backing memory is not on the arena chain), but COMPUTED values (concatenation, append, a built slice) are CORRUPTED — freed pages may be reused, no crash, exit 0. This applies to LOCALS as well as globals: `x := \"a\" + env(\"T\")` read after a reset comes back as garbage exactly like a global does. ARENA003 now reports it (advisory): a global still holding arena memory at the reset, or a local that is READ after it. Re-derive any computed value from args()/env()/literals after each reset. Returns 0", "memory"},
			{"escape", "(T) -> T", "inside an arena { } block: copy a value into the ENCLOSING arena so it survives the block's bulk reclamation — the one sanctioned way to carry an answer out. Without it a scoped arena is all-or-nothing (useful for pure side-effect work, useless for \"do heavy transient work, return one result\"), which is exactly a request handler in a long-running single-actor server whose goroutine arena never returns. Wrap the work, escape the answer: `body := \"\"  arena { ...heavy...  body = escape(built) }` — everything else is freed, `body` stays valid. ARENA001 treats an escaped value as untainted (it provably outlives the block) and still fires on any OTHER assignment out of the block, so the proof keeps its teeth. Compile error outside an arena block. v1 copies string/bytes (and passes scalars through); build an aggregate into a string (json()/join()) before escaping it. Prefer this over the UNCHECKED arena_reset() whenever the lifetime is a lexical scope", "memory"},
			{"alloc", "(int) -> int", "allocate n zeroed bytes; returns a pointer (as int). For C buffers/structs to hand to an extern fn", "memory"},
			{"free", "(int) ->", "free a pointer returned by alloc", "memory"},
			{"madvise_free", "(int, int) ->", "drop resident pages of an mmap region (MADV_DONTNEED); re-faults lazily on next access", "memory"},
			{"chan_free", "(chan T) ->", "hand a channel's memory back — the channel counterpart of free(), for the leak a long-running loop of make(chan) otherwise is (#724). Channels are malloc'd and were never freed, not even by close(): ~156 bytes each, forever. chan_free(c) frees the channel AND any messages still queued in it. THE CHANNEL MUST NOT BE USED AFTERWARDS — this is free(), not a hint: no later send/recv/close, and NO OTHER GOROUTINE MAY HOLD IT. Misuse panics where the runtime can see it (#740): a double chan_free; freeing while a goroutine is blocked in a plain receive OR spinning in a select that names the channel; and — while the freed header sits in a bounded quarantine (the last ~1024 chan_free calls keep it allocated but dead, so its address cannot be recycled) — a stale second chan_free or any later send/recv/close/select on it. Past that window the address can be reused and the checks are blind, like free() on a raw pointer; --safe keeps every chan_free'd header (~150 bytes each) so the checks never expire — channels reclaimed by an arena { } block exit still use the bounded ring in every build. Supported by both the Go and the self-hosted compiler. AUTOMATIC FREEING: a channel made inside an `arena { }` block is reclaimed at block exit (ARENA001 rejects the escape routes — a chan crosses go/send/select as a bare pointer, not a deep copy), so `while ... { arena { c := make(chan int)  ... } }` needs no chan_free at all; chan_free remains for channels outside arena blocks. For a channel created and consumed inside one iteration — `while ... { c := make(chan int)  ...  chan_free(c) }` — it is exactly right; for a channel handed to workers or stored for later, leave it (or restructure so each worker frees its own end of ownership). Queued values are discarded, frozen string/bytes payloads included", "memory"},
			{"poke_f32", "(int, int, number) ->", "write a 32-bit float at ptr+byteoffset (also poke_f64)", "memory"},
			{"poke_i32", "(int, int, int) ->", "write an int at ptr+byteoffset: poke_i8/i16/i32/i64 and poke_u8/u16/u32/u64 (sign/width); poke_ptr writes an 8-byte pointer", "memory"},
			{"poke_ptr", "(int, int, int) ->", "write an 8-byte pointer value at ptr+byteoffset (e.g. a buffer into a struct field)", "memory"},
			{"peek_f32", "(int, int) -> float", "read a float at ptr+byteoffset: peek_f32 (32-bit) or peek_f64 (64-bit)", "memory"},
			{"peek_i32", "(int, int) -> int", "read an int at ptr+byteoffset: peek_i8/i16/i32/i64 and peek_u8/u16/u32/u64 (sign/width); peek_ptr reads an 8-byte pointer", "memory"},
			{"peek_i8", "(int, int) -> int", "read a signed byte at ptr+byteoffset, sign-extended (also peek_u8, zero-extended) — int8 kernels / binary formats", "memory"},
			{"dot_i8", "(int, int, int) -> int", "signed-byte dot product of two raw buffers (ptr a, ptr b, count) with a 32-bit accumulator — the quantized-matmul group kernel; exact while |sum| < 2^31 (any count <= ~133k of i8*i8), vectorizes where an i64 reduction cannot", "memory"},
			{"dot_q8", "(int, int, int, int, int, int) -> float", "grouped, dual-scaled int8 dot product: (xq, xs, wq, ws, n, gs) -> sum over length-gs groups of (int32 group dot) * xs[g] * ws[g]. xq/wq are int8 buffers (n bytes); xs/ws are fp32 group-scale buffers (n/gs floats). The ENTIRE Q8_0 quantized-matmul inner product in one vectorized call — replaces a per-group dot_i8 + two peek_f32 MFL loop whose call overhead capped throughput (LLM inference). n must be a multiple of gs", "memory"},
			{"matmul_q8_batch", "(int ob, int ostride, int xq, int xs, int wq, int ws, int n, int gs, int B, int lo, int hi) ->", "batched Q8_0 matmul: B activations x one weight-row range, weight read once (prefill GEMM)", "memory"},
			{"matmul_q4_batch", "(int ob, int ostride, int xq, int xs, int wq, int ws, int n, int gs, int B, int lo, int hi) ->", "batched Q4 matmul: like matmul_q8_batch but split-nibble int4 weights (n/2 bytes per row)", "memory"},
			{"matmul_q2_batch", "(int ob, int ostride, int xq, int xs, int wq, int ws, int n, int gs, int B, int lo, int hi) ->", "batched ternary/Q2_0 matmul: like matmul_q8_batch but 2-bit packed weights (n/4 bytes per row, w=(q-1)*scale)", "memory"},
			{"dot_q4", "(int, int, int, int, int, int) -> float", "grouped, dual-scaled int4 dot (LLM matmul kernel): like dot_q8 but split-nibble int4 weights (gs weights in gs/2 bytes; byte k = w[k] low nibble | w[k+gs/2] high nibble, each value+8). Activations int8. Halves weight bytes moved for a memory-bound decode. wq has n/2 packed bytes", "memory"},
			{"dot_q2", "(int, int, int, int, int, int) -> float", "grouped, dual-scaled ternary/Q2_0 dot: 4×2-bit codes per byte (low bits first), w=(q-1)*scale with q in {0,1,2}. Activations int8. wq has n/4 packed bytes", "memory"},
			{"dot_f32", "(int, int, int) -> float", "float32 dot product of two raw f32 buffers (ptr a, ptr b, count), fp32 accumulator — the vectorized inner product for attention scores (q·k) and dense float kernels, where an MFL peek_f32*peek_f32 loop is scalar and call-bound", "memory"},
			{"axpy_f32", "(int, float, int, int) -> void", "AXPY over raw f32 buffers: y[k] += s*x[k] for k<n (ptr y, scale s, ptr x, count n). The attention value accumulation (weighted sum of V rows) and any scaled-add; vectorizes where an MFL peek/poke loop cannot", "memory"},
		{"matmul_f32", "(int, int, int, int, int, int, int) -> void", "fp32 batched matmul: (out, x, w, bias, n_in, n_out, batch) -> out[b*n_out+o] = dot(x+b*n_in, w+o*n_in, n_in) + bias[o]. w is [n_out,n_in] row-major. Replaces n_out*batch dot_f32 calls — weight row reused across batch. For QKV/FFN/projection layers", "memory"},
		{"gemm_f32", "(int, int, int, int, int, int, int, int, int) -> void", "fp32 GEMM for training: (c, a, b, m, n, k, ta, tb, accumulate) -> C[m×n] (+)= op(A)[m×k] @ op(B)[k×n], row-major. ta=1 -> A stored [k×m] used transposed; tb=1 -> B stored [n×k]. accumulate=1 adds into C else overwrites. Multithreaded (MFL_GEMM_THREADS, default online CPUs cap 64), cache-blocked MC/KC/NC + 4×8 register-tiled AVX2/FMA micro-kernel (portable scalar fallback), packed A/B panels. Backward passes: dX=dY@W (tb=1), dW=dY^T@X (ta=1). No aliasing C with A/B. matmul_f32(out,x,w,0,n_in,n_out,batch) == gemm_f32(out,x,w,batch,n_out,n_in,0,1,0). Matches naive ref within 1e-4 rel (fp32, accum order differs). Small (m*n*k<64k) runs single-threaded. CPU path even when OpenCL ready (TODO gemm-gpu)", "memory"},
		{"attn_causal_fwd_f32", "(int, int, int, int, int, int, int, int, int, int, int) -> void", "causal multi-head attention forward (MTLM trainer): (q, k, v, probs, out, B, T, dim, kv_dim, heads, kv_heads) -> out. q:[bt,dim] k,v:[bt,kv_dim] (already RoPE'd), out:[bt,dim], probs:[B*heads*T*T] softmax probs saved for backward (layout probs[((b*heads+h)*T+t)*T+s], only s<=t written). scale=1/sqrt(head_size), head_size=dim/heads; GQA: head h uses kv head h/(heads/kv_heads). Multithreaded over (b,head) via the elem pool (MFL_GEMM_THREADS); small runs single-threaded. fp32 accumulation, same op order as mtlm m_attn_fwd_chunk. Replaces the 4.5s/step scalar-MFL attention loop", "memory"},
		{"attn_causal_bwd_f32", "(int, int, int, int, int, int, int, int, int, int, int, int, int, int) -> void", "causal multi-head attention backward (MTLM): (q, k, v, probs, d_out, dq, dk, dv, B, T, dim, kv_dim, heads, kv_heads) -> ACCUMULATES into dq/dk/dv (caller zeroes). d_raw[s]=d_out_t·v_s; d_score=p*(d_raw−Σp*d_raw); dq_t+=scale*d_score*k_s; dk_s+=scale*d_score*q_t; dv_s+=p*d_out_t. Parallel over (b,kv_head) GROUPS so the heads/kv_heads query heads sharing a kv row are one task -> dk/dv writes disjoint (no GQA data race). fp32, same op order as mtlm m_attn_back_chunk", "memory"},
		{"rmsnorm_fwd_f32", "(int, int, int, int, int, int, float) -> void", "RMSNorm forward (MTLM): (out, x, w, normed, n, rows, eps) -> out=w*x*rsqrt(mean(x²)+eps), normed=x*rsqrt(...) (saved for bwd). rows rows of length n. eps=1e-5. Multithreaded over rows. Matches mtlm m_rmsnorm (op order)", "memory"},
		{"rmsnorm_bwd_f32", "(int, int, int, int, int, int, int, int, float) -> void", "RMSNorm backward (MTLM): (dx, dout, w, x, normed, dw, n, rows, eps) -> dx ACCUMULATES (caller may pre-fill residual grad), dw accumulates. dx+=rms*(dout*w−normed*mean(dout*w*normed)); dw+=dout*normed. rms recomputed from x. dw uses per-thread private slabs reduced after (race-free). Matches mtlm m_rmsnorm_back2 (op order)", "memory"},
		{"silu_mul_f32", "(int, int, int, int) -> void", "fused SiLU*MUL forward (MTLM FFN gate): (out, h1, h3, n) -> out=silu(h1)*h3, silu(x)=x/(1+exp(-x)), n elements. Multithreaded over 1024-element chunks. Replaces the scalar MFL gate loop", "memory"},
		{"silu_mul_bwd_f32", "(int, int, int, int, int, int) -> void", "fused SiLU*MUL backward (MTLM FFN gate): (dh1, dh3, dout, h1, h3, n) -> WRITES (overwrite) dh1=dout*h3*silu_grad(h1), dh3=dout*silu(h1); silu_grad(x)=s+x*s*(1−s), s=silu(x). Multithreaded over 1024-element chunks. Matches mtlm m_backward gate grad", "memory"},
		{"softmax_xent_f32", "(int, int, int, int, int, int) -> float", "softmax + cross-entropy (MTLM head): (logits, targets_i32, probs, dlogits, rows, vocab) -> mean cross-entropy over rows; writes probs (stable softmax, max-subtract) and dlogits=(probs−onehot)/rows. targets_i32 is an i32 buffer of row target ids. Multithreaded over rows; double intermediates for the softmax sum + loss to match the MFL reference's loss to 1e-6 (probs/dlogits stored fp32). Matches mtlm m_forward's loss", "memory"},
		{"conv2d_f32", "(int, int, int, int, int, int, int, int, int, int, int, int) -> void", "2D convolution (NCHW): (out, in, w, bias, c_in, c_out, h, w_dim, kh, kw, pad, stride). w is [c_out,c_in,kh,kw]. Auto-vectorized C — replaces scalar MFL conv2d for ResNet/VAE convolutions", "memory"},
		{"add_vec_spatial_f32", "(int, int, int, int) -> void", "Broadcast add vector to spatial tensor (NCHW): (out, vec, channels, hw). out[c,pos] += vec[c] for all positions. GPU dispatch via OpenCL. Replaces scalar MFL peek/poke loop for time-embedding addition in UNet resnet blocks", "memory"},
		{"transpose_chw_f32", "(int, int, int, int, int) -> void", "Transpose [C,H,W] → [H*W,C]: (out, in, channels, h, w). GPU dispatch via OpenCL. Replaces scalar triple-nested MFL loop in attention reshape", "memory"},
		{"transpose_add_chw_f32", "(int, int, int, int, int, int) -> void", "Transpose [H*W,C] → [C,H,W] + add residual: (out, residual, in, channels, h, w). GPU dispatch via OpenCL. Replaces scalar triple-nested MFL loop in attention reshape-back + residual", "memory"},
		{"geglu_f32", "(int, int, int, int) -> void", "GeGLU activation: (out, in, inner, seq). out[i*inner+j] = in[i*inner2+j] * gelu(in[i*inner2+inner+j]). tanh approximation. Vectorized C, replaces scalar MFL loop with exp in transformer feed-forward", "memory"},
		{"concat_chw_f32", "(int, int, int, int, int, int) -> void", "Concatenate two NCHW tensors along channel dim: (out, a, b, a_ch, b_ch, hw). Vectorized C memcpy. Replaces scalar triple-nested MFL loop in UNet up-block skip concatenation", "memory"},
		{"group_norm_f32", "(int, int, int, int, int, int, int, int, float) -> void", "GroupNorm (NCHW): (out, in, weight, bias, channels, h, w_dim, groups, eps). Normalizes each group over (C/G, H, W). Auto-vectorized C — replaces scalar MFL group_norm (VAE/UNet bottleneck at high res)", "memory"},
		{"group_norm_silu_f32", "(int, int, int, int, int, int, int, int, float) -> void", "Fused GroupNorm+SiLU (NCHW): same args as group_norm_f32 but applies SiLU activation in the same GPU kernel pass. Eliminates the separate CPU silu_f32 pass (4-8s saved in VAE). GPU dispatch via OpenCL, CPU fallback", "memory"},
		{"attention_f32", "(int, int, int, int, int, int, int, int, float) -> void", "Fused multi-head attention: (q, k, v, out, seq, ctx_seq, channels, heads, scale). Online softmax (flash-attention-lite). q/k/v: [seq/ctx_seq, channels], out: [seq, channels]. GPU dispatch via OpenCL, CPU fallback. Replaces scalar dot_f32/axpy_f32 attention loops", "memory"},
		{"attention_causal_f32", "(int, int, int, int, int, int, int, int, float) -> void", "Fused causal multi-head attention: same signature as attention_f32 but position i only attends to positions j <= i (causal mask). Used by CLIP text encoders. GPU dispatch via OpenCL, CPU fallback", "memory"},
		{"silu_f32", "(int, int) -> void", "SiLU in-place: x[k] = x[k]/(1+exp(-x[k])) for k<n. Auto-vectorized C — replaces scalar MFL silu_buf", "memory"},
		{"ocl_init", "() -> int", "Initialize OpenCL GPU backend (loads OpenCL.dll, creates context+queue, compiles kernels). Returns 1 on success, 0 on failure. After init, conv2d_f32/matmul_f32/group_norm_f32 dispatch to GPU automatically. Windows only — no-op on other platforms", "memory"},
		{"prof_print", "() -> void", "Print OpenCL per-kernel GPU time summary to stderr (sorted by total time desc). Enable by setting MFL_PROF=1 in env before ocl_init — creates the queue with CL_QUEUE_PROFILING_ENABLE and each kernel dispatch records CL_PROFILING_COMMAND_START/END. No-op if profiling not enabled. Call after inference completes", "memory"},
			{"poke_bytes", "(ptr, byteOffset int, b bytes) -> void", "copy all of a bytes value into raw memory at ptr+byteOffset in one memcpy (NULs included) — the way to hand bytes to a C function that takes a pointer, instead of a poke_u8 loop. The caller must ensure len(b) bytes are writable there; a null pointer or empty bytes copies nothing", "ffi"},
			{"ptr_bytes", "(ptr, n int) -> bytes", "copy n bytes of raw memory (alloc, FFI) into bytes, NULs included (bytes(s) and ptr_str stop at the first NUL). A null pointer or n <= 0 gives empty; the caller must ensure n bytes are readable. To write them: flush() first if print output must come before, since write_bytes(fd, b) bypasses print's buffer", "ffi"},
			{"ptr_str", "(int) -> string", "read a NUL-terminated string from a raw pointer into an MFL string — the host->wasm string direction (host writes UTF-8+NUL into wasm memory at an alloc'd ptr, passes it to an export). Pairs with alloc/free.", "memory"},
			// collections
			{"len", "(string|slice|map) -> int", "length", "collection"},
			{"append", "([]T, T) -> []T", "grow a slice", "collection"},
			{"has", "(map, K) -> bool", "key membership", "collection"},
			{"delete", "(map, K) ->", "remove a key", "collection"},
			{"keys", "(map[K]V) -> []K", "a map's keys", "collection"},
			{"map_free", "(map) ->", "hand a map's memory back, for the one case the arena cannot reach. A map made inside a goroutine or an arena { } block is arena-allocated and freed with it, so this is unnecessary AND a no-op there. A map made on the MAIN goroutine's arena is malloc-backed instead — because a long-lived map has to survive arena_reset(), and nothing at make() distinguishes it from a transient one — so it lives until the process exits. That only bites one shape: a single-actor server whose request loop runs on main because its engine is not goroutine-safe, allocating a lookup table per request. 200k such maps cost 104 MB and arena_reset() does not touch them; with map_free the same workload stays flat. THE MAP MUST NOT BE USED AFTERWARDS — this is free(), not a hint (#667)", "collection"},
			{"copy", "(T) -> T", "a value sharing NO backing storage with its argument — the opt-out from MFL's (Go's) sharing rules. A slice is a header, so `b := a` copies the header and shares the elements; so does passing one to a function and assigning a struct that contains one. copy() rebuilds slices, maps and structs RECURSIVELY (a slice inside a struct inside a slice is detached all the way down; a self-referential type terminates). Scalars and strings come back as they are — strings are immutable, so sharing is unobservable. A channel or a function value is refused at compile time, because a copy of either would be the alias you already had. GOTCHA THIS EXISTS FOR: a struct assignment looks like a copy of everything and is not — three shipped bugs in one game codebase came from it, and none of the symptoms (bodies drifting upward each frame, a rematch that was an instant win) pointed anywhere near the cause", "collection"},
			{"freeze", "(T) -> T", "mark a value READ-ONLY-SHARED for `go` arguments (issue #873): its arena-backed payload is copied ONCE into the immortal main arena, and every goroutine the value is passed to shares that one copy instead of deep-copying per worker. This is the answer to 'N workers each read the same huge scene/table': without it each `go f(big)` pays a full JSON round-trip of big, so 8 workers over a 100 MB slice cost ~900 MB and ~15x slowdown; with `shared := freeze(big)` the peak is ~one copy total. The type is unchanged (identity, like copy) — what changes is the hand-off: the compiler tracks which variables hold frozen values and emits the arg struct field directly instead of the marshal blob. THE CONTRACT: a frozen value must never be written — `shared[i] = v`, `shared.f = v`, `append(shared, x)`, `delete(shared, k)`, and passing it to ANY function that writes through the parameter are all compile errors (the call-graph access summary proves the callee writes). Rebinding the name (`shared = other`) ends the mark. freeze() ALWAYS copies, even when the source already lives in the main arena (a global, a main-goroutine channel receive) — 'already immortal' is not 'immutable', and the copy is what keeps the frozen payload distinct from every writable alias. Scope: `go` arguments and frozen captures inside closure arguments only — channel sends still deep-copy, because a received value loses the mark and a receiver write must stay private. Scalars pass through unchanged; a function value is a compile error (its captures live behind env boxes freeze cannot see). A frozen value passed to a function value, or to a callee that forwards it to one, is rejected too (the callee is unknown and may write). A name frozen on only SOME paths (`if c { v = freeze(v) }`) is treated as frozen for write checks. The mark does not survive laundering — `v := <-ch`, `return shared`, or embedding it in a fresh aggregate and writing through THAT is outside what the analysis proves; keep frozen values read-only by discipline there, exactly like arena_reset()'s contract", "collection"},
			{"sort", "([]T) -> []T", "ascending sort of an int/float/string slice. Returns a NEW slice — MFL slices share backing storage (b := a aliases, and so does passing one to a function), so sorting in place would silently reorder every alias; this matches slice-range, which also always copies. Stable. An element type with no natural ordering (a struct) is refused at compile time and points you at sort_by", "collection"},
			{"sort_by", "([]T, func(T, T) bool) -> []T", "like sort but you supply less(a, b): a NEW slice ordered by it. STABLE — elements where neither is less than the other keep their input order, so sorting by one key then another composes the way you expect. The comparator is an ordinary closure and may capture (sort_by(keys(m), func(a, b) { return m[a] > m[b] }) orders keys by their map value)", "collection"},
			// strings
			{"substr", "(string, int, int) -> string", "substring [start,end), bounds-clamped — also written s[i:j] on a string", "string"},
			{"index", "(string, string) -> int", "first index, or -1", "string"},
			{"contains", "(string, string) -> bool", "substring test", "string"},
			{"has_prefix", "(string, string) -> bool", "prefix test", "string"},
			{"has_suffix", "(string, string) -> bool", "suffix test", "string"},
			{"charat", "(string, int) -> string", "1-character string", "string"},
			{"to_upper", "(string) -> string", "uppercase", "string"},
			{"to_lower", "(string) -> string", "lowercase", "string"},
			{"trim", "(string) -> string", "trim surrounding whitespace", "string"},
			{"replace", "(string, string, string) -> string", "replace all", "string"},
			{"split", "(string, string) -> []string", "split on a separator", "string"},
			{"join", "([]string, string) -> string", "join with a separator", "string"},
			{"base64_encode", "(string) -> string", "base64-encode text (standard, padded)", "string"},
			{"base64_decode", "(string) -> string", "base64-decode (lenient: standard + url-safe; ignores padding)", "string"},
			{"base64_encode_bytes", "(bytes) -> string", "base64-encode raw bytes (binary-safe, unlike base64_encode) — for crypto/wire payloads", "bytes"},
			{"base64_decode_bytes", "(string) -> bytes", "base64-decode to raw bytes (binary-safe; lenient) — e.g. a SCRAM salt or a binary token", "bytes"},
			{"url_encode", "(string) -> string", "percent-encode for URLs (RFC 3986; keeps A-Za-z0-9-._~, space -> %20)", "string"},
			{"url_decode", "(string) -> string", "percent-decode a URL component (lenient: + -> space, bad %XX passes through)", "string"},
			{"sha256", "(string) -> string", "SHA-256 of text, lowercase hex", "crypto"},
			{"hmac_sha256", "(string, string) -> string", "HMAC-SHA256(key, message), lowercase hex (webhook signatures)", "crypto"},
			// bytes (a NUL-safe binary buffer — the type strings can't be; for binary protocols/crypto)
			{"bytes", "(string) -> bytes", "make a bytes value from a string's raw bytes", "bytes"},
			{"bytes_str", "(bytes) -> string", "bytes -> string (NUL-terminated; truncates at an embedded 0)", "bytes"},
			{"to_hex", "(bytes) -> string", "lowercase hex of a bytes value", "bytes"},
			{"from_hex", "(string) -> bytes", "parse hex -> bytes (skips non-hex chars)", "bytes"},
			{"byte_at", "(bytes, int) -> int", "byte value 0-255 at an index (-1 if out of range)", "bytes"},
			{"bytes_sub", "(bytes, int, int) -> bytes", "sub-range [start, end) of a bytes value", "bytes"},
			{"bytes_index", "(bytes, bytes, int) -> int", "find a needle in bytes at/after an offset, NUL-safe (-1 if absent); for binary protocols / multipart boundaries", "bytes"},
			{"bytes_concat", "(bytes, bytes) -> bytes", "concatenate two bytes values", "bytes"},
			{"bytes_xor", "(bytes, bytes) -> bytes", "XOR data with a key repeated end to end (empty key: a copy), one pass — WebSocket (un)masking, simple stream masks", "bytes"},
			{"zlib_compress", "(bytes, int) -> bytes", "zlib-compress raw bytes at the given level (0-9, -1 for default 6); links libz only when used", "bytes"},
			{"zlib_decompress", "(bytes) -> bytes", "zlib-decompress a raw zlib stream back to raw bytes; empty bytes on error", "bytes"},
			{"deflate_compress", "(bytes, int) -> bytes", "raw-deflate compress (zip method 8 — no zlib header/Adler trailer) at level 0-9 (-1 default); the payload a zip entry stores", "bytes"},
			{"deflate_decompress", "(bytes[, int]) -> bytes", "raw-deflate decompress (zip/xlsx/ods/docx entries); the optional 2nd arg bounds the output in bytes — pass the uncompressed size from the zip directory for untrusted archives, omit it only for trusted input; empty bytes on error or if a given bound is exceeded", "bytes"},
			{"crc32", "(bytes) -> int", "CRC-32 (IEEE — the zip/gzip entry checksum) of bytes as an int 0..4294967295 — verify an archive entry or fill its zip directory field", "bytes"},
			// images (stb decode/encode/resize/diff — self-contained, no system image lib)
			{"image_decode", "(bytes) -> int", "decode an encoded image (PNG/JPEG/TGA/BMP/GIF/…) to an image handle, 0 on failure; pixels keep the file's channel count — image_channels says which", "image"},
			{"image_free", "(int) ->", "release an image handle's pixels", "image"},
			{"image_width", "(int) -> int", "image width in pixels (0 on a bad handle)", "image"},
			{"image_height", "(int) -> int", "image height in pixels (0 on a bad handle)", "image"},
			{"image_channels", "(int) -> int", "sample layout image_pixels returns: 1 gray, 2 gray+alpha, 3 RGB, 4 RGBA", "image"},
			{"image_pixels", "(int) -> bytes", "raw interleaved samples — w*h*channels bytes, row-major", "image"},
			{"image_resize", "(int, int, int) -> int", "scale an image to w×h → new handle (0 on failure); the source stays valid — screen-frame downscale", "image"},
			{"image_encode", "(int, string, int) -> bytes", "encode an image as \"png\", \"jpg\"/\"jpeg\", \"bmp\" or \"tga\" bytes; the int is JPEG quality 1-100 (ignored by lossless formats)", "image"},
			{"image_diff", "(int, int) -> int", "mean absolute per-sample difference of two same-size images, 0-255 (-1 on bad handle or size mismatch) — the change-gate metric for screen-frame loops", "image"},
			// crypto over bytes (OpenSSL libcrypto, linked only when used)
			{"rand_bytes", "(int) -> bytes", "n cryptographically-random bytes (CSPRNG)", "crypto"},
			{"sha256_bytes", "(bytes) -> bytes", "SHA-256 of binary -> 32-byte digest (binary-safe, unlike sha256)", "crypto"},
			{"sha1_bytes", "(bytes) -> bytes", "SHA-1 of binary -> 20-byte digest (for legacy auth, e.g. MySQL native password)", "crypto"},
			{"md5_bytes", "(bytes) -> bytes", "MD5 of binary -> 16-byte digest. LEGACY: only for checking digests others publish (metalinks, mirrors), never for security", "crypto"},
			{"sha256_file", "(string) -> string", "SHA-256 of a FILE, streamed in 64 KiB chunks -> lowercase hex (\"\" if unreadable). Constant memory, so use it instead of sha256_bytes(read_file_bytes(p)) for big files", "crypto"},
			{"sha1_file", "(string) -> string", "SHA-1 of a file, streamed -> lowercase hex (\"\" if unreadable) -- e.g. verifying a published sha1sum", "crypto"},
			{"md5_file", "(string) -> string", "MD5 of a file, streamed -> lowercase hex (\"\" if unreadable). LEGACY digest checking only", "crypto"},
			{"hmac_sha256_bytes", "(bytes, bytes) -> bytes", "HMAC-SHA256(key, msg) -> 32 bytes (binary-safe)", "crypto"},
			{"hkdf_sha256", "(bytes, bytes, bytes, int) -> bytes", "HKDF-SHA256(ikm, salt, info, length) -> length bytes", "crypto"},
			{"pbkdf2_sha256", "(bytes, bytes, int, int) -> bytes", "PBKDF2-HMAC-SHA256(password, salt, iterations, dklen) -> derived key; for password hashing", "crypto"},
			{"argon2d", "(bytes, bytes, int, int, int, int) -> bytes", "Argon2d(password, salt, iterations, memoryKiB, parallelism, outLen) -> outLen-byte derived key (RFC 9106, data-dependent addressing); memoryKiB capped at 4 GiB, empty bytes on bad params/alloc — the KDBX4/KeePassXC password-KDF primitive", "crypto"},
			{"argon2i", "(bytes, bytes, int, int, int, int) -> bytes", "Argon2i(password, salt, iterations, memoryKiB, parallelism, outLen) -> outLen-byte derived key (RFC 9106, data-independent addressing)", "crypto"},
			{"argon2id", "(bytes, bytes, int, int, int, int) -> bytes", "Argon2id(password, salt, iterations, memoryKiB, parallelism, outLen) -> outLen-byte derived key (RFC 9106, hybrid — the KeePassXC/Vaultwarden/KDBX4 default)", "crypto"},
			{"x25519_pub", "(bytes) -> bytes", "X25519 public key from a 32-byte private key", "crypto"},
			{"x25519_shared", "(bytes, bytes) -> bytes", "X25519 ECDH shared secret (my private, their public) -> 32 bytes", "crypto"},
			{"ed25519_pub", "(bytes) -> bytes", "Ed25519 public key from a 32-byte seed", "crypto"},
			{"ed25519_sign", "(bytes, bytes) -> bytes", "Ed25519 sign (seed, msg) -> 64-byte signature", "crypto"},
			{"ed25519_verify", "(bytes, bytes, bytes) -> bool", "Ed25519 verify (pub, msg, sig)", "crypto"},
			{"aes_gcm_encrypt", "(bytes, bytes, bytes, bytes) -> bytes", "AES-GCM (key, iv, plaintext, aad) -> ciphertext||16-byte tag (key 16 or 32)", "crypto"},
			{"aes_gcm_decrypt", "(bytes, bytes, bytes, bytes) -> bytes", "AES-GCM decrypt (key, iv, ct||tag, aad) -> plaintext (empty bytes on auth failure)", "crypto"},
			{"aes_cbc_encrypt", "(bytes, bytes, bytes) -> bytes", "AES-CBC encrypt (key, iv, plaintext), PKCS#7 padded", "crypto"},
			{"aes_cbc_decrypt", "(bytes, bytes, bytes) -> bytes", "AES-CBC decrypt (key, iv, ciphertext) -> plaintext (empty on bad padding)", "crypto"},
			{"xeddsa_sign", "(bytes, bytes, bytes) -> bytes", "XEdDSA sign over Curve25519 (priv32, msg, random64) -> 64-byte sig (Signal/WhatsApp identity sigs); needs libsodium", "crypto"},
			{"xeddsa_verify", "(bytes, bytes, bytes) -> bool", "XEdDSA verify (curve25519 pub32, msg, sig64); needs libsodium", "crypto"},
			{"keccak256", "(bytes) -> bytes", "Keccak-256 (Ethereum's hash — NOT NIST SHA3-256, different padding) -> 32-byte digest; for EIP-712/tx hashing", "crypto"},
			{"secp256k1_pubkey", "(bytes) -> bytes", "secp256k1 public key from a 32-byte private key -> 65-byte uncompressed point (0x04||X||Y); an Ethereum address is the last 20 bytes of keccak256(pub[1:])", "crypto"},
			{"secp256k1_sign_recoverable", "(bytes, bytes) -> bytes", "secp256k1 ECDSA sign (priv32, hash32) -> 65-byte r||s||v (EIP-2 canonical low-S; v is 27/28) — the primitive behind eth_sign/EIP-712/raw tx signing", "crypto"},
			{"secp256k1_recover", "(bytes, bytes) -> bytes", "secp256k1 ECDSA recover (hash32, sig65 r||s||v) -> the 65-byte uncompressed public key (empty bytes if invalid) — same math Solidity's ecrecover uses, for self-checking a signature before broadcasting it", "crypto"},
			{"rsa_generate", "(int) -> (bytes, bytes)", "generate an RSA keypair of `bits` (>=512, default 2048) -> (private PEM, public PEM). MULTI-ASSIGN ONLY: priv, pub := rsa_generate(2048). For SAML SP keys / minting an RS256 signing key. Keygen uses the CSPRNG and is NOT captured by record/replay (generate at setup, not on a replayed path)", "crypto"},
			{"rsa_sign_pkcs1_sha256", "(bytes, bytes) -> bytes", "RSA PKCS#1 v1.5 sign (private PEM, msg) -> signature over SHA-256 (RS256; empty bytes on failure)", "crypto"},
			{"rsa_verify_pkcs1_sha256", "(bytes, bytes, bytes) -> bool", "RSA PKCS#1 v1.5 verify (public PEM SubjectPublicKeyInfo, msg, sig) over SHA-256 (RS256)", "crypto"},
			{"rsa_verify_jwk_sha256", "(bytes, bytes, bytes, bytes) -> bool", "RS256 JWT verify straight from a JWKS: (n, e, msg, sig) where n and e are the base64url-decoded modulus & exponent bytes from the IdP's JWKS. Builds the RSA public key from n/e (no PEM/X.509 needed) and verifies PKCS#1 v1.5 over SHA-256 — the OIDC id_token verification path (issue #484)", "crypto"},
			{"x509_pubkey", "(bytes) -> (bytes, bytes)", "extract the RSA public key from a DER-encoded X.509 certificate -> (n, e) as raw big-endian modulus & exponent bytes. MULTI-ASSIGN ONLY: n, e := x509_pubkey(cert_der). The cert_der is the base64-DECODED bytes of a SAML metadata <ds:X509Certificate>. Output plugs straight into rsa_verify_jwk_sha256(n, e, msg, sig) — so a SAML/XML-DSig RSA-SHA256 signature can be verified against the IdP's embedded cert with no JWKS. Non-RSA (EC/Ed25519) certs return two EMPTY buffers (check len). The X.509 arm of pure-MFL SAML SSO (issue #484); XML c14n + <ds:Signature> parsing are the remaining pieces", "crypto"},
			// sqlite (libsqlite3, linked only when used)
			{"sqlite_open", "(string) -> int", "open/create a SQLite db file -> handle (0 on fail); \":memory:\" for in-memory", "db"},
			{"sqlite_exec", "(int, string[, []string]) -> int", "run SQL with no result; optional []string binds the ? params (injection-safe); returns the sqlite3 result code — 0 ok, NONZERO on failure (5=BUSY, 19=CONSTRAINT, ...) so a lost write is detectable; db opens with a 5s busy_timeout so lock races wait instead of vanishing", "db"},
			{"sqlite_query", "(int, string[, []string]) -> string", "run a SELECT -> a JSON-array-of-rows STRING; optional []string binds the ? params. Returns \"\" on failure — \"[]\" is a valid empty result, so an empty string means broken SQL; sqlite_errmsg(db) says why. Decode rows with parse(rows, []T{})", "db"},
			{"sqlite_errmsg", "(int) -> string", "the db handle's most recent error message (\"\" for a bad handle); pair with sqlite_query \"\" results and nonzero sqlite_exec codes", "db"},
			{"sqlite_close", "(int) -> int", "close the database", "db"},
			// regex (POSIX extended)
			{"regex_match", "(string, string) -> bool", "does the ERE pattern match anywhere in s", "regex"},
			{"regex_find", "(string, string) -> string", "first ERE match in s (\"\" if none)", "regex"},
			{"regex_groups", "(string, string) -> []string", "first match's groups: [0]=whole, [1..]=captures ([] if none)", "regex"},
			{"regex_replace", "(string, string, string) -> string", "replace all ERE matches in s with repl", "regex"},
			// json
			{"json", "(any) -> string", "serialize a value to JSON", "json"},
			{"parse", "(string, T{}) -> T", "parse JSON into T (T{} is a type witness); accepts a SLICE witness: parse(jsonArray, []T{}) -> []T (decode whole rows/arrays)", "json"},
			{"json_valid", "(string) -> bool", "strict RFC 8259 check of the WHOLE string (one value, no trailing data, valid UTF-8, nesting <= 512). Check a request body with this before parse(). Checks syntax only, not field names or types", "json"},
			{"json_get", "(string, string) -> (string, string)", "jq-style path -> (value, err); err \"\"/notfound/path/parse. Returns the RAW JSON token: a string value comes back QUOTED (\"Ada\") — strip the quotes, or prefer parse() for whole objects. MULTI-ASSIGN ONLY", "json"},
			{"http_body", "(string) -> string", "body of a raw HTTP message", "json"},
			// net
			{"dial", "(string, int) -> int", "TCP connect host:port -> fd (-1 on fail)", "net"},
			{"listen", "(int) -> int", "open a listening TCP socket on a port -> fd (-1 on error, with a perror line on stderr; use fd, err := listen_on_err(\"\", port) for the reason with nothing printed)", "net"},
			{"listen_on", "(string, int) -> int", "bind a listening TCP socket to a SPECIFIC address -> fd (-1 on error). listen(port) hardcodes INADDR_ANY, so a server told to serve 127.0.0.1 is still reachable from the whole network and cannot opt out; use this whenever the bind address is a security boundary. Host \"\" or \"0.0.0.0\" means every interface; anything else is resolved like dial, so \"localhost\" and \"::1\" work. On failure it also prints a perror line to stderr; listen_on_err is the silent variant that returns the reason", "net"},
			{"accept", "(int) -> int", "accept a connection -> fd", "net"},
			{"peer_addr", "(int) -> string", "remote IP of a connected socket (getpeername), \"\" on error — the real client IP when not behind a proxy", "net"},
			{"sock_reset", "(int) -> int", "abort a connected TCP socket NOW so the peer sees a reset, never a clean end -> 0 ok / -1 not done. Use it to pass a failure on (a relay whose other side was reset must not close() cleanly: the peer would take a cut-off transfer as complete). close() cannot do this. Also wakes a sock_read blocked in another goroutine (it gets an error, not \"eof\"). Linux only: elsewhere it returns -1 and does nothing. Refuses UDP, listening and unconnected sockets. It does not free the fd: still close() it", "net"},
			{"socket_timeout", "(int, int) -> int", "cap blocking recv/send on a socket to N ms (0 = none) — anti slow-loris; 0 ok / -1 error", "net"},
			{"sock_read", "(int) -> (bytes, string)", "read one chunk (up to 64 KiB) and say why when there is none: (data, \"\"), or empty data with \"eof\" (orderly close, or reading was shut down), \"timeout\" (socket_timeout expired; on Windows winsock uses the same code for a connection that dropped, so do not retry for ever there), \"reset\" (connection reset by peer) or \"error\". read_bytes returns empty for all of them, so a relay must use this to avoid passing a cut-off transfer on as complete. MULTI-ASSIGN ONLY: data, err := sock_read(fd)", "net"},
			{"sock_shutdown", "(int, string) -> int", "shut down one direction of a connected socket, how = \"read\", \"write\" or \"both\" -> 0 ok / -1 error (including any other how). \"write\" gives the peer end of stream while you keep reading; on Linux \"read\"/\"both\" also wake a sock_read/read_bytes blocked in another goroutine (close() does not). On Windows shutdown(\"read\") did NOT wake one: there, set socket_timeout so a read can end. It does not free the fd: still close() it", "net"},
			{"listen_on_err", "(string, int) -> (int, string)", "listen_on that prints nothing to stderr: fd, err := listen_on_err(host, port) -> (fd, \"\") or (-1, reason) where reason is the OS text (\"Address already in use\", \"Cannot assign requested address\", ...). MULTI-ASSIGN ONLY", "net"},
			{"dial_timeout", "(string, int, int) -> (int, string)", "TCP connect host:port within ms milliseconds -> (fd, \"\") or (-1, \"refused\"|\"timeout\"|\"unreachable\"|\"dns\"|\"error\"). One budget for all resolved addresses; it bounds the connect, NOT name resolution; ms <= 0 adds no limit. The fd is an ordinary blocking socket. MULTI-ASSIGN ONLY: fd, err := dial_timeout(host, port, ms)", "net"},
			{"udp_socket", "(int) -> int", "open a UDP socket bound to a port (0 = an ephemeral port the OS picks, what a client wants) -> fd (-1 on fail). Shares close() and socket_timeout() with a TCP fd", "net"},
			{"udp_sendto", "(int, string, int, bytes) -> int", "send ONE datagram to host:port -> bytes sent (-1 on error). All-or-nothing: no partial-send loop, the kernel takes the whole packet or none", "net"},
			{"udp_recvfrom", "(int) -> (bytes, string, int)", "receive one datagram -> (payload, sender ip, sender port). Empty payload with port 0 means timeout/error, so port != 0 distinguishes a genuinely empty datagram. MULTI-ASSIGN ONLY: data, addr, port := udp_recvfrom(fd)", "net"},
			{"read", "(int) -> string", "read a chunk from an fd (blocks); a C string, so it truncates at a NUL — use read_bytes for binary", "net"},
			{"read_bytes", "(int) -> bytes", "read a chunk from an fd as raw bytes, NUL-safe (empty at EOF) — for binary wire protocols (Postgres/MySQL/Redis)", "net"},
			{"read_bytes_exact", "(int, int) -> bytes", "read exactly n bytes from an fd; EMPTY bytes if it closes, errors or times out first. Memory grows with what arrives, not with n — but still bound an n that came from a peer", "net"},
			{"write", "(int, string) -> int", "write to an fd", "net"},
			{"write_bytes", "(int, bytes) -> int", "write raw bytes to an fd, NUL-safe — for binary HTTP responses", "net"},
			{"close", "(int|chan) ->", "close an fd, or a channel (by argument type)", "net"},
			{"https_get", "(string) -> string", "GET over TLS (or plain http:// URLs); body (\"\" on error)", "net"},
			{"https_post", "(string, string) -> string", "POST (JSON body) over TLS (or plain http://); body", "net"},
			{"http_get", "(string) -> (int, string, string)", "GET (http:// or https://) -> (status, body, err); err \"\" = complete response, else status 0 + a reason (guide: gotchas/http-client-errors). MULTI-ASSIGN ONLY", "net"},
			{"http_request", "(string, string, []string, string) -> (int, string, string)", "auth'd HTTP(S): (method, url [http/https], header lines like \"Authorization: Bearer x\", body) -> (status, body, err). err is \"\" on a complete response, else status 0 + dns/connect/tls/timeout/url/scheme/method/header/empty/truncated/response/read/nul (\"header\": a header line contained CR/LF and was REFUSED, nothing sent). MULTI-ASSIGN ONLY", "net"},
			// websocket
			{"wss_open", "(string[, []string]) -> int", "open a wss:// WebSocket -> handle (0 on fail). Optional header lines like \"Authorization: Bearer x\" are sent on the upgrade request; a line containing CR/LF is refused (0)", "ws"},
			{"wss_send", "(int, string) -> int", "send a text message", "ws"},
			{"wss_recv", "(int) -> string", "next message (blocks; \"\" on close; auto ping/pong). A handle is safe to share across goroutines — one may block here while another wss_sends (one reader per handle)", "ws"},
			{"wss_send_bin", "(int, bytes) -> int", "send a binary message (opcode 0x2) — NUL-safe, for binary protocols", "ws"},
			{"wss_recv_bin", "(int) -> bytes", "next message as bytes (blocks; empty bytes on close; NUL-safe)", "ws"},
			{"wss_close", "(int) -> int", "send close and tear down", "ws"},
			{"ws_open", "(string[, []string]) -> int", "open a ws:// WebSocket (cleartext — the wss_* sibling) -> handle (0 on fail). Optional header lines like \"Authorization: Bearer x\" are sent on the upgrade request; a line containing CR/LF is refused (0)", "ws"},
			{"ws_send", "(int, string) -> int", "send a text message on a ws:// connection", "ws"},
			{"ws_recv", "(int) -> string", "next message on a ws:// connection (blocks; \"\" on close; auto ping/pong)", "ws"},
			{"ws_send_bin", "(int, bytes) -> int", "send a binary message (opcode 0x2) on a ws:// connection — NUL-safe", "ws"},
			{"ws_recv_bin", "(int) -> bytes", "next message as bytes on a ws:// connection (blocks; empty bytes on close; NUL-safe)", "ws"},
			{"ws_close", "(int) -> int", "send close and tear down a ws:// connection", "ws"},
			{"tls_server_ctx", "(string, string) -> int", "load a cert+key (PEM files) -> a server TLS context handle (0 on fail) — for terminating HTTPS/TLS yourself (no reverse proxy). See serve_tls in framework/machweb.src", "tls"},
			{"tls_accept", "(int, int) -> int", "(ctx, fd) — complete a server-side TLS handshake on an accept()'d fd -> a tls handle (0 on fail)", "tls"},
			{"tls_client_fd_ca", "(int, string, string) -> int", "(fd, hostname, ca_pem) — like tls_client_fd but verifies ONLY against the given PEM CA(s) and checks the name against CN/SAN: for LAN devices with a private CA (printers, NAS, MQTT brokers). Never skips verification; 0 on fail, fd not closed", "tls"},
			{"tls_client_fd_pin", "(int, string) -> int", "(fd, sha256_hex) — accept exactly the leaf certificate whose SHA-256 (of the DER) matches (hex, case-insensitive, ':' allowed): pinning for devices whose CA isn't published. Chain/name not checked, a mismatch always fails; 0 on fail, fd not closed", "tls"},
			{"tls_session_get", "(int) -> string", "the client TLS session of a handle as a hex string (\"\" if none) — for resuming it on another fd (FTPS data connections). With TLS 1.3 the ticket arrives after the handshake: call it after the first tls_read", "tls"},
			{"tls_client_fd_resume", "(int, string, string, string) -> int", "(fd, hostname, ca_pem, session_hex) — tls_client_fd that offers a saved session for resumption; ca_pem \"\" = public CA bundle, else only those PEM CA(s). Always verifies; a refused resumption still does a full handshake, check tls_session_reused. 0 on fail, fd not closed", "tls"},
			{"tls_session_reused", "(int) -> int", "1 if the handle's handshake resumed a previous session, else 0", "tls"},
			{"tls_client_fd", "(int, string) -> int", "(fd, hostname) — the STARTTLS primitive: upgrade an already-connected, plaintext-negotiated fd to a verified TLS handle in place (0 on fail) — e.g. SMTP: dial, EHLO/STARTTLS in plaintext, then upgrade", "tls"},
			{"tls_read", "(int) -> string", "read one chunk from a tls handle (blocks; \"\" at EOF/error) — mirrors read(fd)", "tls"},
			{"tls_read_bytes", "(int) -> bytes", "read one chunk from a tls handle as raw bytes, NUL-safe — mirrors read_bytes(fd)", "tls"},
			{"tls_write", "(int, string) -> int", "write to a tls handle — mirrors write(fd, s)", "tls"},
			{"tls_write_bytes", "(int, bytes) -> int", "write raw bytes to a tls handle, NUL-safe — mirrors write_bytes(fd, b)", "tls"},
			{"tls_close", "(int) -> int", "shut down a tls handle (from tls_accept or tls_client_fd) AND close its underlying fd — the connection is fully torn down, don't also call close(fd) on it", "tls"},
		},
		Idioms: []guideIdiom{
			{"hello", `func main() { println("hello") }`},
			{"bytes", `func main() { b := from_hex("deadbeef")  b = bytes_concat(b, bytes("!"))  println(to_hex(b) + " len=" + str(len(b)) + " b0=" + str(byte_at(b, 0))) }`},
			{"bitwise", `func main() { x := 0xa5  println(str(x >> 4 & 0x0f) + " " + str(x | 0x100) + " " + str(^x & 0xff)) }`},
			{"terminal-input", `func main() { raw_mode(1)  esc := bytes_str(from_hex("1b"))  k := read_key()  if k == "q" { print(esc + "[2J") }  raw_mode(0) }`},
			{"fbm-noise", `func fbm(x, y) (s) { s = 0.0  amp := 1.0  fr := 1.0  o := 0  while o < 5 { s = s + amp * noise2(x * fr, y * fr)  amp = amp * 0.5  fr = fr * 2.0  o = o + 1 } }
func main() { println(str(fbm(1.5, 2.5))) }`},
			{"types", `type P struct { name string  age int }
func main() { p := P{name: "ada", age: 36}  xs := []int{1, 2, 3}  m := make(map[string]int)  m["k"] = 1  println(p.name + " " + str(len(xs)) + " " + str(m["k"])) }`},
			{"goroutine-channel", `func work(ch) { ch <- 42 }
func main() { ch := make(chan int)  go work(ch)  println(str(<-ch)) }`},
			{"select-timeout", `func after(ms, ch) { sleep(ms)  ch <- true }
func main() { done := make(chan int)  t := make(chan bool)  go after(100, t)
	select { case v := <-done: println(str(v))  case <-t: println("timeout") } }`},
			{"worker-pool-close", `func worker(jobs, out) { for u := range jobs { out <- u + "!" }  out <- "done" }
func main() { jobs := make(chan string)  out := make(chan string)  go worker(jobs, out)
	jobs <- "a"  jobs <- "b"  close(jobs)
	for { r := <- out  if r == "done" { break }  println(r) } }`},
			{"comma-ok", `func prod(ch) { ch <- 1  ch <- 2  close(ch) }
func main() { ch := make(chan int)  go prod(ch)
	for { v, ok := <- ch  if ok == false { break }  println(str(v)) } }`},
			{"error-handling", `func main() { status, body, err := http_get("https://example.com/")
	if len(err) > 0 { println("unreachable: " + err)  exit(1) }
	println(str(status) + " " + str(len(body))) }`},
			{"json-path", `func main() { body := https_get("https://api.github.com/repos/javimosch/machin")
	full, err := json_get(body, ".full_name")  if len(err) == 0 { println(full) } }`},
			{"variadic", `func sum(nums...) (t) { t = 0  for _, n := range nums { t = t + n } }
func main() { println(str(sum(1, 2, 3))) }`},
			{"named-returns", `func divmod(a, b) (q, r) { q = a / b  r = a % b  return }
func main() { q, r := divmod(17, 5)  println(str(q) + " " + str(r)) }`},
			{"closure", `func adder() (f) { n := 0  f = func(x) { n = n + x  return n } }
func main() { a := adder()  println(str(a(2)))  println(str(a(5))) }`},
			{"generic", `func id(x) (v) { v = x }
func main() { println(str(id(42)) + " " + id("hi")) }`},
			{"scoped-arena", `func main() { total := 0  n := 0
	while n < 3 { arena { s := "row-" + str(n)  total = total + len(s) }  n = n + 1 }
	println(str(total)) }`},
			{"ffi-extern", `extern "m" { cflags "-lm" header "math.h" fn sqrt(float) float }
func main() { println(str(sqrt(2.0))) }`},
			{"ffi-callback", `extern "shim" { fn on_each(cb(int), int) }
var q = make(chan int)
func main() { on_each(func(n){ q <- n * 2 }, 3)  println(<-q) }`},
			{"eip712-sign", `func eip712_digest(domainSeparator, structHash) (h) { prefix := from_hex("1901")  h = keccak256(bytes_concat(bytes_concat(prefix, domainSeparator), structHash)) }
func main() { priv := rand_bytes(32)  pub := secp256k1_pubkey(priv)
	domainSeparator := keccak256(bytes("name:MyApp,chainId:1"))  structHash := keccak256(bytes("Mail(string contents)hello"))
	digest := eip712_digest(domainSeparator, structHash)
	sig := secp256k1_sign_recoverable(priv, digest)
	println(to_hex(secp256k1_recover(digest, sig)) == to_hex(pub)) }`},
			{"tls-server", `func main() { ctx := tls_server_ctx("server.crt", "server.key")
	if ctx == 0 { println("bad cert/key")  exit(1) }
	srv := listen(8443)
	if srv < 0 { exit(1) } // listen returns -1 when the port can't be bound
	for { fd := accept(srv)  go handle_one(ctx, fd) } }
func handle_one(ctx, fd) { tls := tls_accept(ctx, fd)
	if tls == 0 { close(fd)  return }
	req := tls_read(tls)
	tls_write(tls, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhi")
	tls_close(tls) }`},
		},
		Gotchas: []guideNote{
			{"socket-reader-memory", "In a long-lived goroutine that reads a socket, wrap each read in arena { }: every read_bytes/read/sock_read keeps its 64 KiB buffer until the goroutine ends. Bytes sent over a channel from inside the block are copied, so they stay valid."},
			{"udp-vs-tcp-fd", "A udp_socket() fd is NOT interchangeable with a dial()/accept() one. close() and socket_timeout() work on both, but read/read_bytes/write/write_bytes do NOT work on a UDP fd — a datagram socket has no fixed peer, so the address has to travel with each packet: udp_sendto(fd, host, port, data) and data, addr, port := udp_recvfrom(fd). That is the point — ONE socket serves hundreds of hosts (a BitTorrent tracker, a DHT, a metrics sink). Distinguish nothing-arrived from an empty datagram by the PORT, not the payload length: a timeout/error reports port 0, a real sender never does. Pair it with socket_timeout(fd, ms) or a recvfrom with no packet coming blocks forever."},
			{"positional-file-write", "To fill a file OUT OF ORDER use write_file_at(path, offset, bytes) — it creates the file if absent and extends it (with a hole) when the offset is past the end, so nothing has to be preallocated. mmap_file is READ-ONLY and is not the write path; before write_file_at the only options were buffering the whole file in RAM or writing a chunk per file and concatenating. Offsets are 64-bit, so files past 2 GB are fine; a negative offset returns -1 and writes nothing."},
			{"struct-value-semantics", "Structs are VALUE types: passing or assigning one copies it, so a function cannot mutate a caller's struct (and a builder must return the updated struct). For shared mutable state use a map — a reference type, so m[k]=v survives the holder being passed by value (see framework/flags.src)."},
			{"assign-func-scoped", "`:=` is FUNCTION-scoped, not block-scoped (unlike Go): a name declared with `:=` inside an `if`/`else`/`for` block does NOT shadow — every `:=` for that name in the same function binds ONE variable. So the same name given different types in disjoint branches (`steps := \"a,b,c\"` in one branch, `steps := split(s, \",\")` in the sibling) is a hard `type mismatch ...; := does not shadow — variables are function-scoped` error, even though Go would compile it as two independent block-locals. Fix: use distinct names (`stepsCsv` / `stepsList`), or declare once before the branches and only assign inside. See also package-globals (`:=` shadows a package global but not another local)."},
			{"map-comma-ok", "There is no map comma-ok: `v, ok := m[k]` does NOT compile. A read of an absent key returns the value type's zero value; use has(m, k) to test presence. (comma-ok is for channel receives: `v, ok := <-ch`.)"},
			{"parse-never-fails", "parse() never reports an error and json_get() only scans as far as its path: malformed, truncated or mistyped input silently yields zero values or a partial result. For untrusted input check json_valid(body) first (and answer 400); it checks syntax only, so validate required fields yourself."},
			{"parse-witness", "parse(s, T{}) needs a value of T as a type witness, e.g. `u := parse(body, User{})`. A SLICE witness decodes an array: `parse(jsonArray, []T{}) -> []T`. For schemaless extraction use json_get(s, path); json(x) serializes any value."},
			{"sqlite-rows-decode", "sqlite_query returns a JSON-array-of-rows STRING — decode the whole result with parse(rows, []T{}) to get a typed []T you can range over (this is the row-iteration idiom; columns map to struct fields by name). It returns \"\" on SQL failure — DISTINCT from \"[]\" (valid, zero rows) — so check rows == \"\" and call sqlite_errmsg(db) before decoding, or a broken query silently decodes as empty. Reach for json_get only to pull ONE field, and remember json_get returns the raw JSON token: a string field comes back QUOTED. Always use parameterized sqlite_exec/query (?, []string{...}) — never string-concat user input into SQL."},
			{"mongo-client", "framework/mongo.src + framework/bson.src are a pure-MFL MongoDB client (the OP_MSG wire protocol + a BSON codec) — no driver/cgo. bson.src: build a document with bson_new() then bson_str/bson_i32/bson_i64/bson_bool/bson_null/bson_subdoc/bson_subarr, finalize with bson_finish; decode with bson_to_json(bytes) -> JSON string. mongo.src: mongo_connect(host, port); mongo_insert_one(db, coll, bson_finish(doc)); mongo_find_all(db, coll) -> a JSON-array STRING (so parse(docs, []T{}) decodes; _id ObjectId comes back as a hex string); mongo_count; mongo_drop; mongo_close. POOL (concurrent server): mongo_pool_init(n, host, port, user, pass) (user \"\" = no auth), then per request c := mongo_acquire(); mins/mfind/mfindall/mfindid/mdel/mdelid/mcount/mdrop/mcmd(c, ...) / mauth(c, ...); mongo_release(c). The global mongo_* calls are one shared connection. FILTERS + _id: mongo_find(db, coll, filter) (filter is a finished BSON doc), mongo_find_by_id(db, coll, idhex)/mongo_delete_by_id(db, coll, idhex)/mongo_delete(db, coll, filter); build an ObjectId from its hex with bson_oid(acc, key, idhex) (the decoder renders _id as that hex). AUTH: mongo_auth(authdb, user, password) does SCRAM-SHA-256 right after connect (authdb usually \"admin\"). Types: string/int32/int64/double (via f64_bits)/bool/null/ObjectId/binary; mongo_find_all follows the cursor (getMore) so it returns ALL docs, not just the first batch. STORE HELPERS: mupdate(c,db,coll,filter,update,upsert) -> n (ONE update; n = matched+upserted, -1 on server error; mupdate_err -> (n, err)); mindex(c,db,coll,name,keys,unique) (createIndexes, idempotent); mfindx(c,db,coll,filter,sort,limit) (sort doc + limit, 0 = all, getMore past 101 docs); mserver(c) -> (maxWire, version) (wire 8 = 4.2; fail-soft); minserr/mindex_err/mfindx_err/mauth_err return the server error text \"<code>: <errmsg>\" (\"\" = ok) and mongo_errcode(text) reads the code (11000 = duplicate key); default-connection twins mongo_update/mongo_index/mongo_find_sorted/mongo_server. IDIOM idempotent upsert: mupdate(c,db,coll,{_id:X},{$setOnInsert:{...}},1) twice leaves ONE doc; compare-and-swap: mupdate(c,db,coll,{_id:X,rev:N},{$set:{...},$inc:{rev:1}},0): n==1 you won, n==0 lost the race. GOTCHAS: plain TCP only (no TLS, SRV, replica sets, transactions); SCRAM-SHA-256 needs a user created with mechanisms:[\"SCRAM-SHA-256\"] (a SCRAM-SHA-1-only user fails with 18); a standalone server has no transactions, so design for single-document atomic writes; a failed dial leaves fd -1 (mongo_connect returns nothing). See docs/NORTH-STAR-BACKEND.md."},
			{"mysql-client", "framework/mysql.src is a pure-MFL MySQL/MariaDB client (wire protocol, no libmysql). mysql_connect(host, port, user, password, db) -> ok (mysql_native_password / SHA-1 auth; for MySQL 8 create the user IDENTIFIED WITH mysql_native_password); mysql_query(sql) -> a JSON-array-of-rows STRING (numeric columns unquoted, so parse(rows, []T{}) decodes); mysql_exec(sql) -> affected rows; mysql_escape(s) for single-quoted values; mysql_close(). POOL: mysql_pool_init(n, host, port, user, pass, db), then mysql_acquire() + myq(c,sql)/myx(c,sql) + mysql_release(c). Text protocol; caching_sha2 + prepared statements are follow-ups. Drove sha1_bytes into machin."},
			{"mqtt-client", "framework/mqtt.src is a minimal pure-MFL MQTT 3.1.1 client (QoS 0/1) over a dial() fd. c, rc := mqtt_connect(fd, client_id, user, pass, keepalive) (rc 0 = accepted, >0 CONNACK refusal, -1 none); mqtt_subscribe(c, filter, qos) -> granted QoS or -1; mqtt_unsubscribe; mqtt_publish(c, topic, bytes) QoS 0; mqtt_publish1(c, topic, bytes, id) QoS 1 waits for PUBACK; topic, payload, err := mqtt_next(c) (err \"\" = message, \"timeout\"/\"eof\" otherwise; set socket_timeout(fd, ms) first; incoming QoS 1 is auto-PUBACKed); mqtt_ping, mqtt_disconnect. Payloads are bytes (NUL-safe). Over TLS (port 8883, private-CA broker): h := tls_client_fd_ca(fd, host, ca_pem); c, rc := mqtt_connect_tls(fd, h, ...) — mqtt_disconnect then tls_closes it; a TLS read cannot tell timeout from eof."},
			{"ftps-client", "framework/ftps.src is a minimal explicit-TLS FTPS client (AUTH TLS, PBSZ 0, PROT P) whose passive data connections RESUME the control TLS session (servers with require_ssl_reuse=YES, e.g. Bambu printers, reject anything else). f, err := ftps_connect(host, port, ca_pem, user, pass) (ca_pem \"\" = public CA bundle, else only those PEM CA(s); err \"\" = ok); data, err := ftps_retr(f, path); err := ftps_stor(f, path, bytes); ftps_close(f). Passive only (EPSV then PASV, data host = control host); binary TYPE I."},
			{"redis-client", "framework/redis.src is a pure-MFL Redis client (RESP protocol over dial(), no client lib). redis_connect(host, port) [+ redis_auth(password)]; typed helpers redis_set/redis_setex(key,secs,val)/redis_get(key)->(val,ok=0 if missing)/redis_del/redis_exists/redis_incr/redis_expire/redis_rpush/redis_lpush/redis_lrange/redis_keys; redis_close(). General escape hatch redis_cmd(args []string) -> (val, ok) (ok=0 on a -error or nil reply); array replies (LRANGE/KEYS) come back as a JSON-array STRING -> parse(val, []string{}). For cache, sessions, counters, rate-limits, queues. v1 = string values (an embedded NUL would truncate). CONCURRENT SERVER -> POOL: redis_pool_init(n, host, port) once, then per request c := redis_acquire(); rset/rsetex/rget/rdel/rincr/rcmd(c, ...); redis_release(c) (the connection-taking r* helpers; the global redis_* are one shared connection)."},
			{"sso-oauth", "framework/sso.src is OAuth2/OIDC single sign-on (\"log in with Google/Microsoft/…\") in pure MFL on top of machweb sessions. Fill an OAuthProvider{auth_url, token_url, userinfo_url, client_id, client_secret, redirect_uri, scope}; route GET /login -> sso_begin(p, secret) (302 to the provider + a signed oauth_state CSRF cookie) and GET /callback -> sso_complete(p, secret, req) -> (profile_json, ok) (verifies state, exchanges the code via http_request, fetches userinfo). On ok, json_get(profile, \".sub\"/\".email\") and set_session your own login. Identity is from the userinfo endpoint, so no JWT/RSA needed. Keep client_secret + session secret server-side (env)."},
			{"json-strings", "framework/json.src is correct JSON string encoding and decoding in pure MFL. json_get returns the RAW token, so a string value comes back quoted AND escaped -- and the obvious way to strip the quotes, substr(raw, 1, len(raw)-1), is wrong for every string that contains one: a newline arrives as the two characters \\ and n, a tab as \\ and t, and a character outside the BMP as a surrogate PAIR that must be recombined. json_unquote(token) gives the real string (it accepts the token with or without its quotes, so it takes json_get output directly); json_quote(s) gives a JSON string literal, quotes included, ready to concatenate into a document; json_str(doc, path) does both in one call. They round-trip for any input, including quotes, backslashes, control bytes and emoji. Reach for these whenever you build JSON by concatenation or read a string field out of json_get -- the naive strip produces documents no parser will read, and the failure is silent until something downstream chokes."},
			{"json-partial", "framework/json.src also extracts from a document that is STILL ARRIVING — LLM tool-call arguments stream token by token, so the buffer you hold is a prefix, not a document, and json_get reports \"parse\" the moment the text runs out. json_partial_get(doc, path) is the tolerant variant: same jq-style path (.key, [index], chained), returns (raw token, err) where err is \"\" (value complete), \"partial\" (input ended before the answer was knowable — raw holds what was scanned so far), \"notfound\" (the enclosing structure CLOSED without the path, so the answer cannot change), \"path\" or \"parse\". json_partial_str(doc, path) unquotes for you and still returns the partial text on \"partial\" — feed it the accumulated buffer on every chunk; it is stateless. A scalar at end-of-input is always partial (\"12\" can become \"123\"), so for a document you KNOW is complete use json_get."},
			{"saml-verify", "framework/xml.src is pure-MFL SAML / XML-DSig signature verification — no native XML library. It ships a minimal XML parser + Exclusive Canonicalization (xml-exc-c14n#, non-comment), and verifies an enveloped RSA-SHA256 signature on top of the x509_pubkey / rsa_verify_jwk_sha256 builtins. `saml_verify(xml_str, trusted_cert_b64) -> ok` returns 1 only if BOTH the reference digest and the signature verify, using the TRUSTED cert you supply out of band (the IdP's known signing cert / metadata) — the cert embedded in the document is deliberately not trusted; it fails closed on anything it doesn't understand. `saml_signing_cert(xml_str)` extracts the embedded <ds:X509Certificate> base64 (for pinning/comparison, not to feed back into verify). Also usable directly: `xml_parse(s)` -> root node index into g_xn, and `c14n_subtree(idx)` for exclusive c14n of any element. Supported profile: one enveloped Reference, exclusive c14n, rsa-sha256, sha256 digest, the five named entities; numeric char refs / CDATA in signed content are out of scope (fail closed). Completes the SAML arm of issue #484 (RSA + x509_pubkey were the earlier pieces)."},
			{"machweb-keep-alive", "serve/serve_on/serve_tls keep HTTP/1.1 connections open (5 s idle timeout, 1000 requests): set_keep_alive(ms) (0 = off), set_keep_alive_max(n). Each request runs in its own arena. machweb_handle serves exactly one request, for serial accept loops. A client that reads to EOF must send Connection: close"},
			{"machweb-sessions", "framework/machweb.src does cookies + signed sessions, plus redirect(url) (302 + Location) and query(req, name) (a ?query-string param, url-decoded). Request: cookie(req, name) -> value. Response (a value type — chain the helpers, they return a new Response): set_cookie(res, name, value) / clear_cookie(res, name) add a Set-Cookie with safe defaults (Path=/; HttpOnly; SameSite=Lax). Login sessions: set_session(res, secret, name, value) stores value + an HMAC-SHA256 tag the client can't forge; get_session(req, secret, name) -> (value, ok) returns ok==1 only if it verifies. Keep secret server-side (env). The value is signed, not encrypted — store an id, not secrets. RESPONSE HEAD CHECKS: machweb never rewrites a head value, it refuses. CR/LF in status, ctype, location, a cookie or an extra header line (or an empty extra line), set directly or through a helper, replaces the whole response with a 500 \"internal server error\" and logs \"machweb: response refused: <field>\" to stderr. set_cookie also refuses \";\" in name or value and \"=\" in the name (url_encode such values); clear_cookie the same for the name; with_header refuses \":\" in the name. sse_data/sse_comment send each CRLF/CR/LF line as its own field/comment; sse_event with CR/LF in the event name writes nothing and returns -1."},
			{"machweb-etag-cache", "framework/machweb.src has opt-in ETag/304 and a small in-memory response cache — both OFF unless a handler uses them. ETag: tag := etag(text) or etag_bytes(bin) (SHA-256 hex, bare — no quotes); return with_etag(res, tag) and machweb itself answers 304 Not Modified on a matching If-None-Match for GET/HEAD (412 Precondition Failed on other methods) — or skip rendering: `if if_none_match(req, tag) == 1 && (req.method == \"GET\" || req.method == \"HEAD\") { return not_modified(tag) }` (other methods get 412 from the automatic path only). if_none_match understands comma lists, W/ weak prefixes and \"*\". Response cache (explicit invalidation, entries never expire): cache_init(max) ONCE in main() before serve() (max<=0 = unlimited), then per request `res, ok := cache_lookup(cache_key(req)); if ok == 1 { return res }`; cache_store(key, res) returns 1, or 0 for stream/hijack/refused responses and for NEW keys at cap (existing keys still update); cache_invalidate(key)/cache_clear()/cache_len(). cache_key(req) = \"METHOD /path?query\" — pass your own key for finer control. The map lives behind an actor goroutine (machweb_cache_req), so it is safe under machweb's one-goroutine-per-connection; stored responses survive the request goroutine's arena. Forgetting cache_init() deadlocks the helpers — the deadlock detector reports it."},
			{"postgres-client", "framework/postgres.src is a pure-MFL PostgreSQL client (wire protocol v3 over dial(), SCRAM-SHA-256 auth) — no libpq/cgo. Single connection: pg_connect(host, port, user, db, password); pg_query(sql) (simple/trusted) or pg_exec(sql, []string params) ($1,$2 bound server-side via the extended protocol — injection-safe; SELECT and INSERT/UPDATE/DELETE); pg_disconnect(). Both return a JSON-array-of-rows STRING like sqlite_query, so parse(rows, []T{}) decodes (numeric/bool unquoted via result OIDs). CONCURRENT SERVER -> use the POOL (machweb runs each request in its own goroutine; a shared connection would interleave): pg_pool_init(n, host, port, user, db, password) once, then per request c := pg_acquire(); pgq(c, sql) / pgx(c, sql, params); pg_release(c). The pool is an async channel of authenticated fds; each acquired PgConn has its own buffer. See docs/NORTH-STAR-BACKEND.md."},
			{"ws-client", "For a cleartext ws:// CLIENT use the ws_open/ws_send/ws_recv/ws_close builtins (+ _bin variants) — they mirror wss_* exactly, minus TLS (ws_open(url[, headers]) takes a \"ws://host:port/path\" URL; a header line containing CR/LF is refused, handle 0). framework/wsclient.src is the pure-MFL alternative (wsc_open(host, port, path) -> (c, ok), and it DOES verify the Sec-WebSocket-Accept proof the builtins skip) when you need the ok-flag API or stay in MFL; framework/ws.src is the machweb SERVER side. The builtins refuse a URL with spaces or control characters (handle 0) and a message over MFL_WS_MAX_MESSAGE bytes (default 64 MiB). Do not touch the handle after ws_close/wsc_close."},
			{"ws-server-limits", "framework/ws.src (machweb server): wrap each loop iteration in arena { } or a long-lived socket keeps every message. ws_next_text(c) -> (text, ok) REFUSES a message holding a zero byte (close 1003) because a string cannot hold it; binary protocols use ws_next_message(c) -> (opcode, data bytes, ok). Fragments arrive reassembled. Max message 16 MiB: ws_set_max_message(n), 0 = none. Unmasked or malformed client frames close the connection. Several goroutines may send on one connection: the runtime lets one write()/write_bytes() at a time onto an fd, so frames and pongs never interleave, and a slow peer stalls only writers to itself. A send that returns short broke the stream: stop using it."},
			{"http-client-errors", "http_get/http_request: any non-empty err means status 0 and body \"\" — dns, connect, tls, timeout, url, scheme, method, header, empty, truncated, response, read, nul (zero byte in body: not representable as a string, use framework/httpstream.src hs_read_bin for binary). Idle timeout per socket step: MFL_HTTP_TIMEOUT_MS (default 300000, 0 = none). MFL_HTTP_MAX_REDIRECTS (default 5, 0 = return the 3xx). A redirect to another scheme/host/port forwards only content-negotiation, Content-*, If-*, Range, Cache-Control and User-Agent headers: Authorization, Cookie and custom headers are dropped."},
			{"caldav-client", "framework/caldav.src (+ framework/xml.src ahead of it — shared namespace, no copy) is a pure-MFL CalDAV client over http_request: p, home, ok := caldav_discover(url, user, pass) (one Depth:0 PROPFIND -> principal + calendar-home-set, hrefs resolved absolute); cals, ok := caldav_list(home, user, pass) -> JSON [{href,displayname,calendar,addressbook,collection,etag,description}]; evs, ok := caldav_query(home, user, pass, \"20260101T000000Z\", \"20260201T000000Z\") -> JSON, one object PER VEVENT [{href,etag,uid,summary,dtstart,dtend,ics}] (time-range is iCal UTC basic format only; TZID params stay in ics — caldav_get(href) fetches the full object incl. VTIMEZONE); caldav_get/caldav_put/caldav_delete for objects (PUT is unconditional overwrite; hrefs may be absolute URLs or server-absolute paths). Auth is HTTP Basic — empty user sends no Authorization header; ok=0 on transport errors and non-2xx (207 counts). Compose: machin encode framework/xml.src framework/caldav.src app.src > app.mfl."},
			{"mcp-server", "framework/mcp.src (+ framework/json.src ahead of it) is a pure-MFL Model Context Protocol server over stdio — newline-delimited JSON-RPC 2.0, the transport MCP hosts already speak. Declare tools with mcp_tool(name, description, inputSchemaJSON) (schema \"\" = a plain object; an invalid one warns on stderr and falls back), write ONE dispatch func(name, args) -> string where args is the raw JSON text of the call's arguments object, then mcp_serve(serverName, version, handler) reads one message per stdin line and writes one response per stdout line, flushed. It answers initialize (echoes the client's protocolVersion, else 2025-11-25; capabilities advertise tools only), ping, tools/list, tools/call; every notification (no id) is never answered; unknown methods get -32601, bad JSON -32700. A handler's return becomes a text content item; set the global mcp_failed = 1 before returning to mark the result isError. stdout is the protocol — diagnostics go to stderr (eprintln). mcp_handle(line, name, version, handler) is the same dispatch without the stdin loop, returning the response line (\"\" for a notification). Compose: machin encode framework/json.src framework/mcp.src app.src > app.mfl."},
			{"multi-assign-only", "http_get and json_get return multiple values; use `a, b, c := http_get(u)`. Calling them as a single value is a compile error."},
			{"int-float-no-implicit", "There is NO implicit int->float. Only a flexible numeric LITERAL (e.g. 5) promotes against a float; a CONCRETE int — a fn return, byte_at, len, a typed param, or an int-slice element — is a hard `int vs float` mismatch with a float. Wrap it: float(byte_at(b,0)) / 2.0. (int() goes the other way.) This also applies to f32/f64 struct fields in FFI cstructs."},
			{"ffi-opaque-handle", "For a by-value C struct that contains pointers (raylib Sound/Music/Font/Texture with internals, FILE wrappers, ...), declare an OPAQUE cstruct with an empty body: `cstruct Sound {}`. machin holds the real C struct by value and passes it back to fns without naming its fields — receive it from a fn, store it (incl. []Sound), pass it on; no construct or .field. (A single pointer is simpler: the `ptr` FFI type, held as an int.)"},
			{"ffi-nested-cstruct", "A cstruct field may be ANOTHER cstruct (by-value struct of structs) — declare the inner one first. e.g. `cstruct Vector3 { x f32 y f32 z f32 }` then `cstruct Camera3D { position Vector3 target Vector3 up Vector3 fovy f32 projection i32 }`; construct with nested literals `Camera3D{Vector3{0,10,10}, Vector3{0,0,0}, Vector3{0,1,0}, 45.0, 0}`. Required for 3D (BeginMode3D) and 2D cameras. (Camera/orbit trig: machin has native sin/cos/sqrt/pi etc. — see the `math` builtins.)"},
			{"ffi-types-only-extern", "An extern block may declare ONLY cstructs (no fn) — a types-only extern for sharing C layouts across modules or for types whose functions are bound through a C shim header: `extern \"types\" { header \"shim.h\" cstruct Point { x i32 y i32 } }`. The block must still declare at least one fn or cstruct — header/link/cflags alone are modifiers, not declarations (`extern \"m\" {}` is an error)."},
			{"ffi-raw-buffers", "Hand a C API raw buffers + structs via raw memory (pointers are ints): `p := alloc(nbytes)` (zeroed), `poke_f32/poke_i32/poke_u8/poke_ptr(p, byteOffset, v)`, `peek_f32/peek_i32`, `free(p)`. Struct pointer params: a cstruct FIELD may be `ptr` (a pointer, held as int) so you declare a struct like raylib Mesh `{vertexCount i32 vertices ptr colors ptr vaoId u32 vboId ptr}` and the C compiler lays it out (no offsets). Pass a cstruct by pointer with writeback via an INOUT param `Name*` (`fn UploadMesh(Mesh*, bool)` — arg must be a variable). Pass a raw pointer by value with `ptr` (becomes void*->any T*); deref a raw pointer to a by-value struct with `*Name`. GPU mesh: build vertex/color arrays with alloc/poke, `mesh := Mesh{vcount, vcount/3, vbuf, cbuf, 0, 0}`, `UploadMesh(mesh, false)`, `LoadModelFromMesh(mesh)`. (see machin-game-demo-planet)"},
			{"ffi-string-result-copied", "An extern `fn ... string` result is COPIED into managed memory at the call — the C side may return a borrowed pointer (string literal, static or reused buffer) and strings you already hold stay stable; NULL reads as \"\". The flip side: a C fn that mallocs its result has no way to hand ownership over, so the original leaks — free on the C side, or return `ptr` and manage it by hand."},
			{"ffi-callback-threads", "An extern `cb(t1,...)ret` param is a RAW C fn pointer: the argument must be a captureless literal or a top-level function name (capturing a local is a compile error — shared state goes in package globals). The C side may invoke it on ANY thread, including ones machin never created — macOS framework delegates/dispatch queues do exactly that, and it works (pinned by ffi_foreign_thread_test.go): allocations inside the callback land in the shared MAIN arena (the per-thread arena pointer is unset on foreign threads), channel send/recv are pthread-mutexed so `q <- v` from the callback is the safe way to marshal events back (payloads are malloc'd and deep-copied across arenas) — PROVIDED sender and receiver are different threads: a receiver refuses its own nodes (#673), so a callback the C side invokes SYNCHRONOUSLY on the calling thread deadlocks a later `<-q` on that same thread — use the return value or a global for synchronous delegates; `ptr`/`int` carries opaque ObjC objects end to end. Caveats: a `string` param is a `const char*` valid only for the call's duration (copy it — e.g. send it over the channel); keep the body small and TOTAL — a panic on a foreign thread has no MFL trap and exit(1)s the process; and don't allocate heavily inside it, since foreign-thread and main-thread allocation share one arena free-list. For wrapping Objective-C/Swift frameworks (ScreenCaptureKit, Accessibility, AVFoundation) behind a C-ABI shim compiled with `-framework`, see docs/FFI-SHIM.md."},
			{"eval-order", "Operands and arguments evaluate left-to-right (as in Go), including side effects: `f() + g()` runs f() before g(). Holds for binary ops, call args, slice/struct literals, and multi-return lists."},
			{"composite-literal", "T{...} literals need T to be a known struct type at parse time. `machin encode` registers all `type` decls first, so this just works in normal builds."},
			{"stdout-buffering", "libc fully buffers stdout when it's a pipe; a streaming program must call flush() after a write to appear promptly downstream. A TTY is line-buffered."},
			{"share-readonly-across-goroutines", "go-statement arguments and channel sends DEEP-COPY, so passing a large value (a scene, a model, a lookup table) to N workers copies it N times. To share one read-only value without copying, freeze it: `shared := freeze(scene)` copies the payload ONCE into the immortal main arena and every `go worker(shared)` shares that copy — writes through a frozen value are compile errors. The older workaround still works: put it in a package global (`var scene = ...`), fill it BEFORE the first `go` statement, and only read it from the workers — race-free under --race-safe. A worker that WRITES a shared global is reported as a data race (RACE001/RACE002)."},
			{"channels-cross-goroutine", "Values sent over a channel are deep-copied across the goroutine/arena boundary (strings fast; slices/maps/structs via JSON), so they survive the sender goroutine — but a CHANNEL ITSELF is not copied: `chan T` elements, `chan chan T`, and structs/slices/maps containing a chan all pass the same mfl_chan* through. Consequences: a channel made inside an `arena { }` block and sent onward is an ARENA001 escape (it would dangle at block exit — keep it inside, or make it outside); and `chan_free` inside an arena block is redundant for channels the block itself made (they are reclaimed at exit) but still required for ones made outside it."},
			{"data-race-safety", "`machin check` INFERS data-race freedom with no annotations (the guarantee Rust needs Send/Sync for) and reports races as errors (phase `race`: RACE001 write/write, RACE002 read/write, RACE004 use-after-move); `build|run --race-safe` refuses to compile one. What races: a slice/map (or struct-with-slice field) shared across goroutines and written by one; a package global touched concurrently (even a scalar — globals are one shared cell); a captured slice in a closure passed to a `go`-spawned function. The safe pattern is SHARE BY COMMUNICATING: give each goroutine its own data and pass results over a channel — after `ch <- v`, don't touch `v` (ownership moved). Reads-only sharing is fine; a value written before a `go` (or read after joining the goroutine via a channel receive) is ordered, not a race."},
			{"select-closed", "A closed channel makes its select receive case ready, firing repeatedly (with ok==false if you wrote `case v, ok := <-ch:`). Detect close and stop selecting on it."},
			{"listen-returns-minus-one", "`listen(port)` returns -1 when the port cannot be bound (taken, or privileged and you are not root), printing the reason to stderr — like dial, it does NOT exit, so guard it: `srv := listen(p)  if srv < 0 { ... return }`. Before v0.93.0 it called exit(1) on bind failure, so that guard was dead code in every server ever written against it (#643). Skipping the guard is not silent: `accept` on a negative fd reports and exits rather than spin in your accept loop."},
			{"no-tls-without-https", "Plain dial/listen/accept are TCP only — no TLS. For a TLS client REST/WS call, use https_get/https_post or wss_*. For anything else over TLS (a raw dial()'d or accept()'d fd), see tls_client_fd/tls_server_ctx/tls_accept (server-tls-v1 gotcha) — added in v0.92.0, so this is no longer 'there is no raw TLS socket'."},
			{"server-tls-v1", "tls_server_ctx/tls_accept let machweb terminate HTTPS itself (serve_tls in framework/machweb.src) — no reverse proxy needed for a simple/internal service. v1 scope: one cert per tls_server_ctx (no SNI multi-cert virtual hosting), no client-cert verification (not mutual TLS), no ACME/auto-renewal (bring your own cert+key, renew it yourself). res.is_stream (SSE) and res.is_hijack (protocol upgrades, e.g. WebSocket via ws.src) work over serve_tls exactly as over serve: the conn a stream/hijack callback gets is a TLS handle, and read/write/read_bytes/write_bytes/read_bytes_exact/close/socket_timeout/peer_addr on it run over TLS — the callback needs no TLS-aware variant. tls_client_fd is the STARTTLS primitive (upgrade an already-connected, plaintext-negotiated fd to TLS in place, e.g. after SMTP EHLO/STARTTLS) — it verifies the remote cert exactly like https_get does, so an untrusted/self-signed cert is rejected, not silently accepted."},
			{"falsification", "`machin check` (and `machin falsify`) run a bounded falsifier that hands you the EXACT input breaking a function — FALS001 index-out-of-range, FALS002 divide/modulo-by-zero, FALS010 postcondition-violated — as an advisory `warnings` entry (phase `falsify`, never fails the build). Contracts: put `requires <bool-expr>` / `ensures <bool-expr>` clauses on a signature (after the returns, before the body) to state pre/postconditions the falsifier checks — `requires` filters inputs (suppresses false bugs from invalid inputs), `ensures` (over named returns) is checked after the body and a violation is FALS010. Unlike the race pass it is unsound-complete: it finds bugs but NEVER proves absence, so a clean result means 'no bug within the bounds' (int/float/string domains, slice length ≤ 3), not 'correct' — don't read silence as a proof. Every reported finding IS a real bug (false-positive-free: only fully-modeled concrete paths are reported; anything touching an unknown call/FFI/unsupported construct is silently skipped as inconclusive, so complex functions may report nothing). `machin falsify --repro <dir>` writes a runnable repro per finding that panics under `--safe` — commit it as a regression test."},
			{"eip712-uint256", "keccak256/secp256k1_pubkey/secp256k1_sign_recoverable/secp256k1_recover give the primitives for Ethereum-style signing (EIP-712 typed data, eth_sign, raw tx signing), but a full EIP-712 ABI encoder is NOT a builtin — you assemble domainSeparator/structHash by hand from keccak256 + bytes_concat (see the eip712-sign idiom). The real gap: Solidity `uint256` struct fields (token IDs, amounts, salts) routinely exceed MFL's 64-bit `int`, so encode them as 32-byte big-endian `bytes` (from a hex string the caller already has, e.g. from an API) rather than as `int` — MFL has no builtin decimal-string-to-bytes32 bignum conversion. An Ethereum address is the last 20 bytes of keccak256(pub[1:]) (pub is the 65-byte uncompressed key, so skip its 0x04 prefix first — bytes_sub(pub, 1, 65))."},
			{"floats-in-json", "json() writes a float with the fewest digits that read back as the same value, also for slice/map channel elements; str() keeps 6 significant digits."},
			{"cstruct-narrow-field-truncation", "A cstruct field declared u8/u16/i8/i16/i32/u32 is held on the MFL side as a full int64 — assigning it an out-of-range value (e.g. int(float(base.r)*1.5) overflowing a u8) does NOT truncate the MFL value, so reading the field back in MFL shows the untruncated number. The truncation happens ONLY in the generated mfl_to_<Struct> C conversion at the FFI call boundary (e.g. (uint8_t)360 == 104), so a plain build silently passes a DIFFERENT value to the C side than str()/println() shows on the MFL side — this is deliberate (checking every FFI struct conversion would cost every call, not just the misbehaving one). Build with --safe to make this observable: mfl_to_<Struct> then range-checks each narrow field and panics with `integer overflow (<ctype> field '<name>')` instead of wrapping silently."},
			{"memory", "Per-goroutine arena, reclaimed in bulk when the goroutine returns — and NOT before: every string/bytes/slice temporary (substr, concatenation, bytes_sub, a per-item []T + appends) stays resident until then, so a long loop of small allocations in main or in one worker goroutine grows without bound (a tokenizer doing ~250 KB of temporaries per story hit 19 GB and was OOM-killed; the same loop with each story inside an arena block peaked at 43 MB). Wrap the hot allocating loop BODY in `arena { ... }` to keep peak memory flat, carry one result out with escape(v) or write into a pre-existing raw alloc() buffer (not arena memory, so it survives the block). Tripwire: a root arena that passes MFL_ARENA_WARN_MB (default 1024) with no arena block active prints one stderr warning naming this fix (#660); 0 disables it. A map made while a scoped or goroutine arena is current is allocated from THAT arena and reclaimed with it, so a transient per-request/per-page map is not a permanent leak; long-lived maps (made on the main arena) keep malloc + per-entry free on delete. THE ONE GAP: a map made on the MAIN goroutine's arena takes that malloc path whether or not it is long-lived, and arena_reset() does not touch it — so a single-actor server whose request loop runs on main (its engine is not goroutine-safe, so it cannot use a goroutine per connection, and it cannot wrap the body in arena { } because the engine writes to globals and ARENA001 refuses the escape) leaks one map per request. 200k such maps cost 104 MB. Call map_free(m) when you are done with it (#667). Build with --safe for bounds/overflow/div-zero checks."},
			{"wasm-target", "`machin build app.mfl --target wasm` compiles to a WebAssembly reactor module (needs `zig` as the C->wasm compiler; override with ZIG=). Mark host-callable functions `export func name(...)` — they become wasm exports under their clean name (and are reachability roots, so a wasm module needs no main). An export is one host-callable symbol: it reuses the signature of a sole internal call site, and an export used at more than one set of types is rejected; `machin check` warns (EXP001) when an export parameter defaults to int while only ever passed to float(). A headerless `extern \"env\" { fn dom_set(string) }` becomes a wasm IMPORT the JS host supplies (the `extern \"<lib>\"` name is the import module). Marshaling host-side: machin ints are i64 -> pass/return BigInt; strings are a pointer into the exported `memory` (decode NUL-terminated UTF-8). App state can live in machin via package globals (`var count = 0`), which persist across export calls. See docs/NORTH-STAR-WEB.md."},
			{"wasm-freestanding-target", "EXPERIMENTAL. `machin build core.mfl --target wasm-freestanding [-o core.o] [--cflags \"-I<dir>\"]` emits a relocatable wasm OBJECT with no libc, no WASI and no MFL runtime, to link into a C program that has no OS under it (e.g. an emulator core inside a kernel). `export func f` is a C symbol `f` (int = int64_t, float = double, bool = int) and a wasm export. Available: int/float/bool locals, params and globals, if/for/break/continue, calls, multi-result internal functions, int()/float()/f64_bits, ushr, every peek_*/poke_* (an int pointer is truncated to wasm32's 32 bits). A headerless extern is a wasm import; one with `header` is a C function resolved at link. REJECTED by name: strings, slices, maps, structs, channels, goroutines, closures, range, arena, print, alloc, math builtins, main, --safe. A global's initial value must be a literal: there is no startup code (wasm-ld may re-run constructors on every exported call). Globals are one static per module instance's memory, so with several CPUs keep per-CPU state in memory passed as a pointer. --emit-c prints the C, to compile with the embedder's own clang. The C compiler may call its own support library from the object (seen: __multi3 for 64x64 multiply idioms, even ones written with 32-bit halves): the embedder links it (with zig cc, -lcompiler_rt). Needs zig. Worked example: testdata/freestanding."},
			{"windows-target", "`machin build app.mfl --target windows` cross-compiles to a Windows x86-64 `.exe` via `zig cc -target x86_64-windows-gnu` (needs `zig`; override with ZIG=). Supported (#517 Phases 0/N/TLS): the POSIX-independent core — stdio, strings/maps/slices, structs, json(), arena blocks + `arena_reset()`, goroutines + channels (mingw-w64's winpthreads), math, file/dir I/O — PLUS TCP sockets (dial/listen/accept/read/write/close/peer_addr/socket_timeout) via winsock2, PLUS HTTPS/TLS (https_*/wss_*) and the OpenSSL crypto builtins (rsa_*/x509_pubkey/rand_bytes/hmac/... — so the whole pure-MFL SAML/OIDC path cross-compiles). TLS/crypto link a mingw OpenSSL the caller supplies via env `MACHIN_WIN_OPENSSL=/path` (a dir with include/ and lib/, e.g. msys2's ucrt64 `mingw-w64-ucrt-x86_64-openssl` — zig's windows-gnu target is UCRT, so msvcrt mingw64 builds fail at link); the CA root bundle is compiled in so certificates verify with no external files. Without it, a clear error names the requirement (not a cryptic link fail). Terminal raw mode (raw_mode/read_key) works too: termios has no Windows equivalent, so raw_mode clears ENABLE_LINE_INPUT|ENABLE_ECHO_INPUT via SetConsoleMode and read_key uses _kbhit/_getch, falling back to PeekNamedPipe/ReadFile when stdin is redirected so it never blocks. OFF a tty both targets agree exactly — raw_mode returns -1 and read_key returns immediately — which is what CI pins by running the .exe. XEdDSA (`xeddsa_sign`/`xeddsa_verify`) works too: the runtime declares the libsodium symbols itself (TweetNaCl does the field math), so it needs only a mingw libsodium's `libsodium.a` via env `MACHIN_WIN_SODIUM=/path` (e.g. msys2's ucrt64 `mingw-w64-ucrt-x86_64-libsodium`) plus the same OpenSSL as TLS/crypto (XEdDSA hashes with OpenSSL SHA-512). Missing either library produces a clear error naming the requirement (not a cryptic link fail). regex_* works too: mingw-w64 ships no <regex.h>, so regex_* compiles the vendored TRE (vendor/tre, BSD-2) — byte-oriented POSIX ERE matching the C-locale semantics the native build's regexec gives, verified against native output. NOTE: a windows .exe writes CRLF line endings (msvcrt text-mode stdio translates each \n), so println output is NOT byte-identical to the native build — strip \r before comparing output across targets. Portability is by `#ifdef _WIN32` in the emitted runtime, so the same C still builds native/wasm unchanged. Extern blocks behave like the native build: an extern's own `cflags`/`link` and `--cflags`/`--ldflags` reach `zig cc` (#810) — `--static-link` is native-only."},
			{"macos-target", "`machin build app.mfl --target macos-arm64` (or `macos-x86_64`) cross-compiles to a macOS Mach-O via `zig cc -target aarch64-macos`/`x86_64-macos` (needs `zig`; override with ZIG=; #858). No Apple SDK or Xcode is needed: zig ships a macOS SDK sysroot (libSystem.tbd + Libc headers). The emitted C is byte-identical to the native build — the prelude's `__APPLE__` branches do the platform work — so the whole POSIX surface works: stdio, strings/maps/slices/structs, json(), arena + arena_reset(), goroutines + channels + select (libSystem pthreads), math, file/dir I/O, TCP sockets, terminal raw mode, and --safe. SQLite and zlib are compiled in from vendored source (the sysroot has no libsqlite3/libz tbd); regex uses the sysroot's own <regex.h> (BSD regex, same POSIX ERE). TLS/crypto/XEdDSA need OpenSSL/libsodium BUILT FOR MACOS supplied via env `MACHIN_MACOS_OPENSSL=/path` and `MACHIN_MACOS_SODIUM=/path` (dirs with include/ and lib/ — e.g. Homebrew's keg-only /opt/homebrew/opt/openssl@3 on arm64 or /usr/local/opt/openssl@3 on Intel; an -Wl,-rpath is added so the dylib resolves on the target Mac); the CA bundle is compiled in. Missing libraries produce a clear error naming the env var. `--static` is rejected (ld64 has no static libSystem) and `--static-link` stays native-only; --cflags/--ldflags/extern cflags+link reach zig cc like the other binary targets. Output has no extension (Mach-O needs none) — a cross build overwrites a same-named native binary, so -o a distinct path when both are wanted."},
			{"package-globals", "A top-level `var name = expr` is a package GLOBAL: mutable, shared by every function, type inferred from the initializer + uses. It PERSISTS across calls (unlike a local), so a wasm export can hold state between host calls (`var count = 0` + `export func bump(d){count=count+d}`). `=` assigns the global; `:=` makes a local (and may shadow it). Globals work everywhere incl. closures (a captured global is referenced directly), and for any type incl. make-maps and slices. Init runs before main / at wasm `_initialize`."},
			{"regex-silent-fail", "regex_match/regex_find/regex_groups/regex_replace take a POSIX ERE pattern; an invalid pattern (regcomp failure, e.g. an unmatched paren) is NOT an error — there's no error channel, so each builtin silently returns its benign default instead (regex_match->false, regex_find->\"\", regex_groups->[], regex_replace->s unchanged). A typo in a pattern therefore looks like \"no match\" rather than failing loudly. Also, regex_replace's repl is inserted LITERALLY — there is no \\1/$1 backreference or group substitution (unlike sed or Go's ReplaceAll)."},
			{"function-values", "A top-level function name is a value: `serve(8080, handle)`, `sort_by(xs, less)`, `apply(double, 4)` and FFI callbacks all work; it means a func literal forwarding to it. A local/param/global of the same name wins (locals are function-scoped, so a later `double := 3` hides function double in the WHOLE function). NOT values — write `func(x) { return f(x) }`: builtins (`len`), extern fns, variadic or multi-return functions, and names in a global initializer."},
			{"lambda-and-builtin-names", "Two rules when defining functions/closures: (1) a lambda (`func(){...}`) has NO named returns — `func() (s) { s = x }` does NOT parse; use `func() { return x }`. (2) A user function may NOT be named like a builtin (`flush`, `len`, `str`, `keys`, `contains`, ...) — it is a compile error (the builtin would win at call sites, silently ignoring your function). Pick another name. (An `extern` MAY shadow a builtin — that's intentional for FFI.)"},
			{"reactive-runtime", "`framework/reactive.src` is a fine-grained reactive runtime (signals + a patch list) for wasm UIs. `signal(v)`/`get`/`set`; `computed(func(){ return ... })` is a memoized derived signal; `bind(slot, func(){ return str(...) })` patches a DOM text slot on change; `each(container, func(){ get(ver)  return csv(ids) }, func(k){ return html })` does keyed list reconciliation (keys as a CSV string; emits insert/remove/order). Only reactions that read a changed signal recompute, and only changed text/keys patch. TEMPLATING (v0.55.0): declare markup+bindings together — `slot(name, compute)` and `list(name, keys, item)` return markup AND queue a reaction; `mount(root, html)` sets the root HTML once then flushes them (so `mount(\"app\", \"<h1>x</h1>\" + slot(\"n\", fn) + list(\"items\", keys, item))` is the whole component). ISOMORPHIC (v0.56.0): `slot` embeds its initial value, and `hydrate(html)` attaches bindings to an SSR server's existing DOM (by data-s names) instead of re-rendering — so one component SSRs on the server and hydrates in the browser (see boilerplate-cli-ui-machin-isomorphic). Host supplies dom_mount/dom_patch/list_insert/list_remove/list_order. Drove `[]func` (v0.53.0)."},
			{"android-lib", "--target android-lib builds `export func`s as libmfl.so + Mfl.java for an Android app (NDK; always --safe). Only int/float/bool/string/bytes cross. A panic, on the caller or on a goroutine it started, throws MflPanic instead of ending the app; a call waiting on ANOTHER call's goroutine can still hang, and there is no deadlock detector. No TLS or SQLite. Details: docs/ANDROID.md."},
			{"stack-overflow", "A runaway recursion in a default build either segfaults (losing buffered stdout) or, when cc -O2 turns it into a loop, never ends. Rebuild with --safe: it stops with `panic: stack overflow` and keeps earlier output. The limit is the thread's stack, plus a depth of 1000000 (MFL_MAX_DEPTH overrides; a legitimate tail recursion deeper than that needs it)."},
			{"int-overflow-wraps", "Signed integer overflow WRAPS two's-complement (matching Go's spec), on every build target and optimization level: `machin build`/`run`/`--target wasm|windows` all compile the emitted C with `-fwrapv`, so a * b or a + b that overflows 64-bit int gives the same wrapped result at -O0 and -O2 rather than being undefined behaviour the C optimizer could fold away (a real bug this fixed: an FNV-1a-style hash's multiply chain collapsed to a constant under -O2 without it, see issue #547). --safe adds runtime checks that PANIC on overflow instead of wrapping — use it when overflow should be a caught bug rather than defined arithmetic."},
		},
	}
}

// cmdGuide prints the feature catalog: JSON by default (machine-readable, the
// intended agent entry point), or a dense prose form with --text.
func cmdGuide(args []string) error {
	text := false
	framework := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "--text", "-t":
			text = true
		case "--json":
			text = false
		case "--framework":
			if i+1 >= len(args) {
				return fmt.Errorf("guide: --framework needs a name — available: %s", strings.Join(guideFrameworks(), ", "))
			}
			i++
			framework = args[i]
		case "--skill":
			name := ""
			if i+1 < len(args) {
				name = args[i+1]
			}
			switch name {
			case "start", "machin":
				fmt.Print(skillStart)
			case "web":
				fmt.Print(skillWeb)
			case "gamedev", "game":
				fmt.Print(skillGamedev)
			case "backend":
				fmt.Print(skillBackend)
			case "deploy":
				fmt.Print(skillDeploy)
			default:
				return fmt.Errorf("unknown skill %q — available: start, web, gamedev, backend, deploy (see `machin guide` domains)", name)
			}
			return nil
		}
	}
	if framework != "" {
		cat, err := describeFramework(framework)
		if err != nil {
			return err
		}
		if text {
			fmt.Print(renderFrameworkText(cat))
			return nil
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(cat)
	}
	g := machinGuide()
	if text {
		fmt.Print(renderGuideText(g))
		return nil
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(g)
}

func renderGuideText(g guideCatalog) string {
	var b strings.Builder
	fmt.Fprintf(&b, "machin %s — %s\n\n", g.Version, g.Tagline)
	fmt.Fprintf(&b, "KEYWORDS: %s\n\n", strings.Join(g.Keywords, " "))

	b.WriteString("COMMANDS (the CLI surface)\n")
	for _, c := range g.Commands {
		fmt.Fprintf(&b, "  %s\n      %s\n", c.Usage, c.Summary)
	}
	b.WriteString("\n")

	b.WriteString("DOMAINS — building something specific? read the how-to FIRST (don't reverse-engineer demos):\n")
	for _, d := range g.Domains {
		fmt.Fprintf(&b, "  %-8s %s\n           %s\n", d.Name, d.Howto, d.Summary)
	}

	fmt.Fprintf(&b, "\nFRAMEWORKS (embedded modules; `machin guide --framework <name>` lists each one's functions and types):\n  %s\n", strings.Join(g.Frameworks, " "))

	b.WriteString("\nPROOF — measured, not claimed; reproduce any of it yourself:\n")
	fmt.Fprintf(&b, "  self-hosting: %s\n", g.Proof.SelfHosting)
	for _, bm := range g.Proof.Benchmarks {
		fmt.Fprintf(&b, "  [%s] %s\n      reproduce: %s\n", bm.Axis, bm.Result, bm.Reproduce)
	}

	b.WriteString("\nTYPES\n")
	for _, t := range g.Types {
		fmt.Fprintf(&b, "  %-10s %s\n", t.Topic, t.Note)
	}

	b.WriteString("\nBUILTINS (by category)\n")
	cat := ""
	for _, bi := range g.Builtins {
		if bi.Category != cat {
			cat = bi.Category
			fmt.Fprintf(&b, "  [%s]\n", cat)
		}
		fmt.Fprintf(&b, "    %s %s — %s\n", bi.Name, bi.Sig, bi.Summary)
	}

	b.WriteString("\nIDIOMS\n")
	for _, id := range g.Idioms {
		fmt.Fprintf(&b, "  # %s\n", id.Name)
		for _, line := range strings.Split(id.Code, "\n") {
			fmt.Fprintf(&b, "  %s\n", line)
		}
		b.WriteString("\n")
	}

	b.WriteString("GOTCHAS\n")
	for _, n := range g.Gotchas {
		fmt.Fprintf(&b, "  %s: %s\n", n.Topic, n.Note)
	}
	return b.String()
}
