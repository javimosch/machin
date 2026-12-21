package main

import (
	"fmt"
	"strconv"
	"strings"
)

// CompileToC type-checks the program and emits standalone C99. The C is fed to
// `cc -O2`, so MFL's runtime cost is whatever the C compiler's optimizer
// produces — native, on par with C/Rust/Zig for scalar code.
func CompileToC(p *Program, safe bool) (string, error) {
	src, _, err := CompileToCTarget(p, safe, targetNative)
	return src, err
}

// CompileToCTarget compiles to C for a given target ("native" or "wasm"). For
// the wasm target it also returns the C names of the program's `export func`s
// (the symbols the wasm linker exports). The emitted C differs by target: a wasm
// build tags FFI imports with wasm import attributes, omits the POSIX socket/tty
// runtime unless used, and omits the native `int main` entry point.
func CompileToCTarget(p *Program, safe bool, target string) (string, []string, error) {
	if target == "" {
		target = targetNative
	}
	liftClosures(p) // idempotent: a no-op once literals are already lifted
	c, err := Check(p)
	if err != nil {
		return "", nil, err
	}
	if target == targetWasm {
		// An `export func` is one host-callable symbol, but monomorphization can
		// give it several concrete signatures (internal calls at different
		// types). Only the export root's instance carries the export name
		// (#841), so extra instances no longer collide — but the host still
		// gets whichever signature the root defaulted to, silently. Reject the
		// ambiguity the same way wasm-freestanding and android-lib do.
		seen := map[string]int{}
		for _, inst := range c.Reps() {
			if src := c.SrcFunc(inst); c.exportSrc[src.Name] {
				seen[src.Name]++
				if seen[src.Name] > 1 {
					return "", nil, fmt.Errorf("wasm target: export %q is used with more than one set of types; an export needs exactly one — pin the parameter types at the internal call sites or split the function", src.Name)
				}
			}
		}
	}
	if target == targetWasmFreestanding {
		if safe {
			return "", nil, fmt.Errorf("wasm-freestanding: --safe %s (it reports through libc)", freestandingWhy)
		}
		if err := checkFreestanding(p, c); err != nil {
			return "", nil, err
		}
	}
	g := &cgen{c: c, safe: safe, target: target, probeVars: debugProbeVars, cover: coverFuncs, covIdx: map[string]int{}, covStmt: map[Stmt]int{}, jsonMemo: map[string]string{}, parseMemo: map[string]string{}, sortMemo: map[string]string{}, copyMemo: map[string]string{}, pcopyMemo: map[string]string{}, chanJSONMemo: map[string][2]string{}}
	src, err := g.program(p)
	if err != nil {
		return "", nil, err
	}
	return src, c.ExportNames(), nil
}

// cTypeName renders a declared type string (int, float, bool, string, []elem,
// or a struct name) as C — used for struct field declarations.
func cTypeName(t string) string {
	if strings.HasPrefix(t, "[]") {
		return "mfl_slice"
	}
	if strings.HasPrefix(t, "map[") {
		return "mfl_map*"
	}
	if strings.HasPrefix(t, "chan ") {
		return "mfl_chan*"
	}
	switch t {
	case "int":
		return "int64_t"
	case "float":
		return "double"
	case "bool":
		return "int"
	case "string":
		return "char*"
	case "func":
		return "mfl_closure"
	}
	return "mfl_" + t
}

// orderStructTypes returns types sorted so every struct-typed field's target
// typedef is emitted before its user. p.Types lists user `type` decls before
// the cstruct TypeDecls the parser synthesizes, so plain declaration order
// emits e.g. a user struct holding a cstruct before that cstruct's mfl_
// typedef exists — a hard cc error that `machin check` cannot see (#650).
// Repeated-scan topological order (deps first, declaration order otherwise);
// a by-value cycle is not expressible in C anyway, so leftovers emit as-is.
// The selfhost compiler mirrors this exact scan in struct_type_order().
func orderStructTypes(types []*TypeDecl) []*TypeDecl {
	index := make(map[string]int, len(types))
	for i, td := range types {
		index[td.Name] = i
	}
	done := make([]bool, len(types))
	out := make([]*TypeDecl, 0, len(types))
	for remaining := len(types); remaining > 0; {
		progressed := false
		for i, td := range types {
			if done[i] {
				continue
			}
			ready := true
			for _, f := range td.Fields {
				if dep, ok := index[f.Type]; ok && dep != i && !done[dep] {
					ready = false
					break
				}
			}
			if ready {
				done[i] = true
				out = append(out, td)
				remaining--
				progressed = true
			}
		}
		if !progressed { // dependency cycle: emit the rest in declaration order
			for i, td := range types {
				if !done[i] {
					done[i] = true
					out = append(out, td)
				}
			}
		}
	}
	return out
}

// orderCStructs applies the same dependency ordering to cstructs for their
// mfl_from_/mfl_to_ converters: a nested cstruct field calls the inner
// struct's converters, which must already be defined (they are static).
func orderCStructs(css []ExternStruct, names map[string]bool) []ExternStruct {
	index := make(map[string]int, len(css))
	for i := range css {
		index[css[i].Name] = i
	}
	done := make([]bool, len(css))
	out := make([]ExternStruct, 0, len(css))
	for remaining := len(css); remaining > 0; {
		progressed := false
		for i := range css {
			if done[i] {
				continue
			}
			ready := true
			for _, f := range css[i].Fields {
				if names[f.CType] {
					if dep, ok := index[f.CType]; ok && dep != i && !done[dep] {
						ready = false
						break
					}
				}
			}
			if ready {
				done[i] = true
				out = append(out, css[i])
				remaining--
				progressed = true
			}
		}
		if !progressed {
			for i := range css {
				if !done[i] {
					done[i] = true
					out = append(out, css[i])
				}
			}
		}
	}
	return out
}

type cgen struct {
	c            *Checker
	buf          strings.Builder // function bodies
	tramp        strings.Builder // goroutine trampolines
	goID         int
	jsonFns      strings.Builder   // generated per-type JSON serializers + parsers
	jsonProtos   strings.Builder   // JSON ser/deser prototypes (emitted before bodies)
	unaliased    map[string]bool   // "inst\x00var" -> append may grow in place (#578)
	cover        bool              // emit function-entry coverage counters (#589)
	covIdx       map[string]int    // source function name -> counter slot
	covNames     []string          // counter slot -> source function name
	covStmt      map[Stmt]int      // statement -> counter slot (#589 stage B2)
	covStmtOwner []string          // statement slot -> owning source function name
	sortFns      strings.Builder   // generated per-element-type sort_by comparators (#580)
	sortMemo     map[string]string // element C type -> comparator function name
	sortID       int
	copyFns      strings.Builder   // generated per-type deep copiers (#639)
	copyProtos   strings.Builder   // ...and their prototypes, for recursive types
	copyMemo     map[string]string // type string -> deep-copy function name
	copyID       int
	pcopyMemo    map[string]string // type string -> arena-promoting copier name (#783)
	pcopyID      int
	jsonMemo     map[string]string    // type string -> serializer function name
	parseMemo    map[string]string    // type string -> parser function name
	chanJSONMemo map[string][2]string // type string -> {serWrapper, desWrapper}
	jsonID       int
	rangeID      int             // unique temp names for for-range loops
	tmpID        int             // unique temp names for multi-assignment
	arenaID      int             // unique temp names for scoped-arena blocks
	arenaStack   []int           // ids of the arena { } blocks currently open (escape() copies into the innermost parent)
	curFn        string          // name of the function currently being emitted
	safe         bool            // emit runtime bounds / div-by-zero / overflow checks
	usesTLS      bool            // program calls https_get/https_post -> emit + link OpenSSL
	usesWSS      bool            // program calls wss_* -> emit WebSocket runtime + link OpenSSL
	usesWS       bool            // program calls ws_* -> emit cleartext WebSocket runtime
	usesRegex    bool            // program calls regex_* -> emit POSIX regex runtime
	usesSQLite   bool            // program calls sqlite_* -> emit SQLite runtime + link -lsqlite3
	usesCrypto   bool            // program calls crypto builtins -> emit crypto runtime + link -lcrypto
	usesSelect   bool            // program uses `select` (now record/replay-gated; kept for diagnostics)
	usesXEdDSA   bool            // program calls xeddsa_* -> emit XEdDSA runtime + link -lsodium -lcrypto
	usesMath     bool            // program calls math builtins (sin/cos/sqrt/...) -> emit math runtime + link -lm
	usesNoise    bool            // program calls noise2/noise3 -> emit Perlin noise runtime + link -lm
	usesNet      bool            // program calls dial/listen/accept/read/write/close(fd) -> emit POSIX socket runtime
	usesTTY      bool            // program calls raw_mode/read_key -> emit termios/select runtime
	usesZlib     bool            // program calls zlib_* -> emit zlib runtime + link -lz
	usesImage    bool            // program calls image_* -> emit stb image runtime (self-contained, no -l)
	target       string          // "" or "native" (default) -> cc; "wasm" -> zig cc, lean runtime, FFI as imports, exports
	globals      map[string]bool // package-global names (emitted as C statics, mfl_g_<name>)
	bodyOnly     bool            // oracle mode: emit only the program-specific C (skip the static runtime blocks)
	probeVars    []string        // `machin replay --print <var>`: emit a probe after each assignment to these vars
}

// debugProbeVars is set by `machin replay --print` just before it (re)builds the recorded
// program, so codegen instruments the named variables. It is empty for every normal build,
// so `machin run`/`build` and the cgentest oracle-diff emit no probes and pay nothing.
var debugProbeVars []string

// coverFuncs is set by `machin test --cover` just before it builds, and turns on
// function-entry coverage instrumentation (#589 / #236 stage B1). Package-level
// for the same reason debugProbeVars is: threading a flag through CompileToC ->
// CompileToCTarget -> BuildBinaryStatic touches every caller for a mode only one
// command uses.
//
// The DENOMINATOR is deliberately taken from the parsed AST, not from the
// functions codegen actually emits. machin only instantiates functions something
// calls, so counting emitted functions would report 100% while silently excluding
// every function no test reaches — exactly the code the number exists to find.
var coverFuncs bool

// wantsProbe reports whether `name` is being watched by `machin replay --print`.
func (g *cgen) wantsProbe(name string) bool {
	for _, v := range g.probeVars {
		if v == name {
			return true
		}
	}
	return false
}

// build targets.
const (
	targetNative  = "native"
	targetWasm    = "wasm"
	targetWindows = "windows"
	// targetAndroidLib is a shared library inside a host app (androidlib.go).
	targetAndroidLib = "android-lib"
	// targetWasmFreestanding is a runtime-less wasm object (freestanding.go).
	targetWasmFreestanding = "wasm-freestanding"
	// targetMacOSArm64 / targetMacOSX86_64 cross-compile to macOS via
	// `zig cc -target <arch>-macos` (#858). They emit the SAME C as the native
	// target — the prelude's __APPLE__ branches do the platform work under the
	// C compiler — so no cgen predicate keys on them; only the link step in
	// build.go differs.
	targetMacOSArm64  = "macos-arm64"
	targetMacOSX86_64 = "macos-x86_64"
)

// library: the program is a guest in a host process (see MFL_LIBRARY).
func (g *cgen) library() bool { return g.target == targetAndroidLib }

// wasm covers both wasm targets: headerless externs are imports in either.
func (g *cgen) wasm() bool         { return g.target == targetWasm || g.freestanding() }
func (g *cgen) freestanding() bool { return g.target == targetWasmFreestanding }
func (g *cgen) windows() bool      { return g.target == targetWindows }

const cRuntime = `#define _GNU_SOURCE
#ifdef _WIN32
/* winsock2 must precede any windows.h (which winpthreads' pthread.h pulls in),
   so include it first; harmless for non-networking programs — it only adds the
   ws2_32 link dependency when socket functions are actually used (#517 Phase N). */
#define WIN32_LEAN_AND_MEAN
#include <winsock2.h>
#include <ws2tcpip.h>
#endif
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <stdint.h>
#include <stdarg.h>
#include <stddef.h>
#include <ctype.h>
#include <unistd.h>
#include <time.h>
#include <sys/time.h>
#include <math.h>      /* sqrt, expf for group_norm_f32, silu_f32 native builtins */
#include <pthread.h>   /* mingw-w64 provides winpthreads, so the goroutine/channel runtime compiles for the windows target too (#517) */
#include <dirent.h>
#include <sys/stat.h>
#include <fcntl.h>
#include <errno.h>
/* BSD sockets + termios + select are absent on Windows (winsock2 is Phase N of
   #517); guard them by _WIN32 so a stdio/compute program cross-compiles via
   zig cc -target x86_64-windows-gnu. The socket/tty runtime that USES these is
   itself only emitted when the program calls net/tty builtins (never on the
   windows target — see the CompileToCTarget preflight). wasm still includes
   them (wasi isn't _WIN32), preserving that target's behavior. */
#ifndef _WIN32
#include <sys/socket.h>
#include <netinet/in.h>
#include <netdb.h>
#include <termios.h>
#include <sys/select.h>
#endif
#if !defined(__wasm__) && !defined(_WIN32)
#include <sys/mman.h>   /* mmap_file / madvise_free — POSIX-only; wasi-libc has no mmap (#463), Windows has no mmap (#517) */
#include <sys/wait.h>   /* WEXITSTATUS — Windows system() returns the exit code directly */
/* posix_spawn is declared by Bionic only from API 28; the Android library target is API 27,
   so there the old fork/system path stays (#954 review). */
#if defined(__ANDROID__) && defined(__ANDROID_API__) && __ANDROID_API__ < 28
#define MFL_NO_POSIX_SPAWN 1
#else
#include <spawn.h>      /* posix_spawn — process spawning that skips pthread_atfork handlers (#954) */
#endif
#if defined(__APPLE__)
#include <crt_externs.h> /* _NSGetEnviron — the macOS SDK never declares environ */
#endif
#endif
#ifndef __wasm__
#include <signal.h>     /* mingw-w64 ships signal.h; SIGPIPE just doesn't exist there (guarded at use) */
#endif
#ifdef __GLIBC__
#include <malloc.h>     /* malloc_trim — arena_reset() returns freed heap pages to the OS (#529) */
#endif

#ifdef _WIN32
/* Windows portability shims (#517). mingw-w64's headers don't declare the POSIX
   reentrant localtime_r/gmtime_r without _POSIX_THREAD_SAFE_FUNCTIONS, so map
   them onto localtime/gmtime (whose buffer is thread-local on modern MSVCRT/ucrt)
   copied into the caller's struct — same (time_t*, struct tm*) shape the runtime
   uses. Defined before first use. */
static struct tm* mfl_win_localtime_r(const time_t* t, struct tm* out) { struct tm* p = localtime(t); if (p) { *out = *p; return out; } return NULL; }
static struct tm* mfl_win_gmtime_r(const time_t* t, struct tm* out) { struct tm* p = gmtime(t); if (p) { *out = *p; return out; } return NULL; }
#define localtime_r mfl_win_localtime_r
#define gmtime_r mfl_win_gmtime_r
/* fsync(2) is POSIX-only; mingw doesn't declare it and zig cc's C11 treats an
   implicit declaration as a hard error (#549). _commit is the documented
   MSVCRT/ucrt equivalent — flush a file descriptor's buffers to disk — and is
   what mingw programs use in its place. */
#include <io.h>
static int mfl_win_fsync(int fd) { return _commit(fd); }
#define fsync mfl_win_fsync
#endif

/* #823: every fd the runtime opens is close-on-exec, like Go's os defaults —
   a child spawned by system()/exec() must not inherit an open file either.
   Windows handles are non-inheritable already; wasi has no exec. */
#if defined(FD_CLOEXEC) && !defined(_WIN32)
#define MFL_O_CLOEXEC O_CLOEXEC
#else
#define MFL_O_CLOEXEC 0
#endif
static FILE* mfl_fopen(const char* path, const char* mode) {
    FILE* f = fopen(path, mode);
#if defined(FD_CLOEXEC) && !defined(_WIN32)
    if (f) fcntl(fileno(f), F_SETFD, FD_CLOEXEC);
#endif
    return f;
}

/* slices: a Go-style header over an unboxed backing array */
typedef struct { void* data; int64_t len; int64_t cap; } mfl_slice;

/* closures: a function pointer plus a heap environment of captured values */
typedef struct { void* fn; void* env; } mfl_closure;

/* ---- arena memory management ----
   Value buffers (strings, slice backings, closure environments) are allocated
   from a per-goroutine arena and reclaimed in bulk when the goroutine finishes.
   The main goroutine's arena lives for the whole program. This bounds the
   memory of a long-running concurrent server: each request handler runs in its
   own goroutine and frees everything it allocated on return. Subsystems that
   free explicitly (channels, maps, goroutine args) use raw malloc/free. */
typedef struct mfl_blk { struct mfl_blk* next; size_t size; } mfl_blk;
struct mfl_chan;  /* fwd: channels made inside a scoped arena are reclaimed with it (#740) */
/* scoped: 1 for an arena-block's arena (freed at block exit), 0 for a goroutine's or
   main's root arena (freed only when the goroutine returns / at exit). warned: the growth
   tripwire below fired already for this arena. chans: channels made while this arena was
   current (scoped arenas only), reclaimed — drain + unregister + quarantine — before the
   blocks are freed (#740). */
typedef struct { mfl_blk* head; size_t bytes; int scoped; int warned; struct mfl_chan** chans; int nchans, capchans; } mfl_arena;
static mfl_arena mfl_main_arena = { NULL };
static _Thread_local mfl_arena* mfl_arena_cur = NULL;
/* The main arena is the ONE arena shared across threads: every goroutine gets
   a private root arena (mfl_go_run_*), but promote (#648), freeze (#873) and
   escape switch mfl_arena_cur to &mfl_main_arena so payloads outlive their
   allocator. Two workers promoting at once — or one racing the main thread's
   own allocations — would corrupt the block list, so pushes/reallocs onto the
   main arena take mfl_main_arena_mu. Per-goroutine arenas stay lock-free:
   they are only ever touched by their owning thread. */
static pthread_mutex_t mfl_main_arena_mu = PTHREAD_MUTEX_INITIALIZER;
/* Arena growth tripwire (#660). A root arena is reclaimed only when its goroutine exits, so
   a long loop of ordinary temporaries (substr, concatenation, a per-item slice) grows it
   without bound — a correct program that dies to the OOM killer with no trace of why. When a
   ROOT arena (never a scoped arena-block one) passes MFL_ARENA_WARN_MB (default 1024; 0
   disables), say so once on stderr and point at the fix. Costs two compares on an allocation
   that already does a malloc. */
static size_t mfl_arena_warn_bytes = (size_t)1024 * 1024 * 1024;
__attribute__((constructor)) static void mfl_arena_warn_init(void) {
    const char* e = getenv("MFL_ARENA_WARN_MB");
    if (e && *e) { long long mb = atoll(e); mfl_arena_warn_bytes = mb <= 0 ? (size_t)-1 : (size_t)mb * 1024 * 1024; }
}
static void mfl_arena_warn(mfl_arena* a) {
    a->warned = 1;
    fprintf(stderr, "machin: goroutine arena passed %zu MB with no arena { } block active — allocations in a loop are only reclaimed when the goroutine exits; wrap the loop body in arena { } (guide: gotchas/memory). MFL_ARENA_WARN_MB=0 silences this.\n", mfl_arena_warn_bytes / (1024 * 1024));
    fflush(stderr);
}
static void* mfl_alloc(size_t sz) {
    if (!mfl_arena_cur) mfl_arena_cur = &mfl_main_arena;
    if (sz == 0) sz = 1;
    mfl_blk* b = malloc(sizeof(mfl_blk) + sz);
    b->size = sz;
    if (mfl_arena_cur == &mfl_main_arena) {
        pthread_mutex_lock(&mfl_main_arena_mu);
        b->next = mfl_main_arena.head; mfl_main_arena.head = b;
        mfl_main_arena.bytes += sz;
        if (!mfl_main_arena.warned && mfl_main_arena.bytes > mfl_arena_warn_bytes) mfl_arena_warn(&mfl_main_arena);
        pthread_mutex_unlock(&mfl_main_arena_mu);
    } else {
        b->next = mfl_arena_cur->head; mfl_arena_cur->head = b;
        mfl_arena_cur->bytes += sz;
        if (!mfl_arena_cur->scoped && !mfl_arena_cur->warned && mfl_arena_cur->bytes > mfl_arena_warn_bytes) mfl_arena_warn(mfl_arena_cur);
    }
    return (void*)(b + 1);
}
/* mfl_calloc is only ever used to box a local captured by a nested closure
   (see function() in codegen.go); that box must outlive the arena of whoever
   declares it, so it's plain calloc, not mfl_alloc (#314). */
static void* mfl_calloc(size_t n, size_t sz) { return calloc(n, sz); }
static void* mfl_realloc(void* old, size_t sz) {
    void* p = mfl_alloc(sz);
    if (old) { size_t o = ((mfl_blk*)old - 1)->size; memcpy(p, old, o < sz ? o : sz); }
    return p; /* old reclaimed with its arena */
}
/* substr strlen-cache: mfl_substr only needs strlen(s) to clamp the end offset.
   In hot loops (the lexer, parsers, scanners) the same source pointer is sliced
   thousands of times, so caching its length by pointer identity turns a per-call
   O(strlen) scan into O(1) while preserving exact clamping semantics. Two distinct
   *live* strings never share an address (the arena frees nothing mid-life), so
   pointer identity ⇒ same length — but a freed block's address can be reused by a
   later malloc, so mfl_arena_free invalidates the cache. */
static _Thread_local const char* mfl_strlen_cache_s = NULL;
static _Thread_local int64_t mfl_strlen_cache_n = 0;
static inline int64_t mfl_strlen_cached(const char* s) {
    if (s == NULL) return 0; /* NULL string (e.g. parse() missing field) is length 0, not a crash */
    if (s == mfl_strlen_cache_s) return mfl_strlen_cache_n;
    int64_t n = (int64_t)strlen(s);
    mfl_strlen_cache_s = s; mfl_strlen_cache_n = n;
    return n;
}
/* escape(): copy a value OUT of the current scoped arena into the enclosing
   one, so exactly one result can survive an arena block while everything
   else is still reclaimed in bulk. Without it a scoped arena is all-or-nothing
   — usable for pure side-effect work, useless for "do heavy work, return one
   answer", which is exactly the shape of a request handler in a long-running
   single-actor server (see issue #523 and the grange dogfood). The copy is made
   in the PARENT arena before the child chain is freed, so the surviving value
   has the same lifetime as anything the caller allocated itself; ARENA001 then
   treats the result of escape() as untainted, because it provably is. */
static char* mfl_escape_str(mfl_arena* parent, const char* s) {
    if (!s) return NULL;
    mfl_arena* cur = mfl_arena_cur;
    mfl_arena_cur = parent;
    size_t n = strlen(s);
    char* out = (char*)mfl_alloc(n + 1);
    memcpy(out, s, n + 1);
    mfl_arena_cur = cur;
    return out;
}

static void mfl_chan_arena_reclaim(mfl_arena* a); /* defined with the channel runtime below */
static void mfl_arena_free(mfl_arena* a) {
    if (a->chans) mfl_chan_arena_reclaim(a); /* #740: drain + unregister arena channels first */
    mfl_blk* b = a->head;
    while (b) { mfl_blk* n = b->next; free(b); b = n; }
    a->head = NULL;
    a->bytes = 0;
    a->warned = 0;
    mfl_strlen_cache_s = NULL; /* freed addresses may be reused — drop stale length */
}

/* Exit path for an arena { } block. free() alone hands the pages to the C heap's
   free-list, not to the OS, and glibc's mmap threshold adapts upward once large
   blocks have been freed — so a server doing heavy scoped work per request sees
   RSS climb monotonically even though every block is correctly reclaimed
   (measured: ~23 MB per request retained across a bulk-ingest loop, with the
   arena working exactly as designed). When a block freed a lot, ask the
   allocator to return the pages; the syscall is worth it at this size and is
   skipped entirely for the small blocks that dominate hot loops. Same trim
   arena_reset() has always done, now available to the checked, scoped form. */
#ifndef MFL_ARENA_TRIM_BYTES
#define MFL_ARENA_TRIM_BYTES (8u * 1024u * 1024u)
#endif
static void mfl_arena_free_scoped(mfl_arena* a) {
    size_t had = a->bytes;
    mfl_arena_free(a);
#ifdef __GLIBC__
    if (had >= MFL_ARENA_TRIM_BYTES) malloc_trim(0);
#endif
}
/* arena_reset(): free the CURRENT goroutine's arena chain in place, WITHOUT
   ending the goroutine (same reclamation as mfl_arena_free, but on the live
   arena). For a long-running single-actor server that cannot put each request
   in its own goroutine (a non-thread-safe store like grange), the main
   goroutine's arena otherwise grows forever; call this at a quiescent point to
   hand all value buffers (strings, slice backings, closure envs) back to the OS
   and keep RSS flat. UNCHECKED escape hatch: unlike an arena { } block (whose
   escape analysis PROVES nothing allocated inside outlives it), this trusts the
   caller to ensure NO arena-allocated value is still reachable — any survivor
   dangles. Live cross-reset state must sit in malloc-backed maps/channels or on
   disk. Safe on both the main and spawned arenas; a later goroutine exit re-runs
   mfl_arena_free on the now-empty head (a no-op). See issue #523.

   After freeing, it also asks the allocator to return the now-free pages to the
   OS (malloc_trim on glibc): plain free() keeps the pages in the C heap's
   free-list, so RSS would otherwise stay pinned at the peak (#529). This runs
   only here, at the caller's quiescent reset point — NOT in mfl_arena_free, which
   also fires on every goroutine exit and must stay a cheap free()-only path.
   malloc_trim is glibc-specific and a no-op elsewhere (musl/macOS allocators
   already release freed spans); it can only reclaim the free top of the heap, so
   a live malloc-backed structure near the top may cap how much is returned. */
static int64_t mfl_arena_reset(void) {
    if (!mfl_arena_cur) mfl_arena_cur = &mfl_main_arena;
    mfl_arena_free(mfl_arena_cur);
#ifdef __GLIBC__
    malloc_trim(0);
#endif
    return 0;
}

/* --safe runtime checks (used only when the program is built with --safe) */
static void mfl_panic(const char* msg);   /* defined after the record/replay runtime (it enriches a crash with the schedule that led there) */
static int64_t mfl_bounds(int64_t i, int64_t n) {
    if (i < 0 || i >= n) { char b[80]; snprintf(b, 80, "index out of range [%lld] with length %lld", (long long)i, (long long)n); mfl_panic(b); }
    return i;
}
/* s[lo:hi]: always a fresh copy (never a view sharing s's backing storage) —
   matches substr's copy semantics on strings and sidesteps cap/aliasing
   surprises when the result escapes the current block. Bounds are checked
   unconditionally (like s[i] is under --safe), since an out-of-range slice
   would otherwise read/copy past the backing array. */
static mfl_slice mfl_subslice(mfl_slice s, int64_t lo, int64_t hi, int64_t es) {
    if (lo < 0 || hi < lo || hi > s.len) {
        char b[96];
        snprintf(b, 96, "slice bounds out of range [%lld:%lld] with length %lld", (long long)lo, (long long)hi, (long long)s.len);
        mfl_panic(b);
    }
    int64_t n = hi - lo;
    mfl_slice r = { n ? mfl_alloc(n * es) : NULL, n, n };
    if (n) memcpy(r.data, (char*)s.data + lo * es, n * es);
    return r;
}
static int64_t mfl_idiv(int64_t a, int64_t b) { if (b == 0) mfl_panic("integer divide by zero"); return a / b; }
static int64_t mfl_imod(int64_t a, int64_t b) { if (b == 0) mfl_panic("integer modulo by zero"); return a % b; }
static int64_t mfl_udiv_chk(int64_t a, int64_t b) { if (b == 0) mfl_panic("integer divide by zero"); return (int64_t)((uint64_t)a / (uint64_t)b); }
static int64_t mfl_urem_chk(int64_t a, int64_t b) { if (b == 0) mfl_panic("integer modulo by zero"); return (int64_t)((uint64_t)a % (uint64_t)b); }
static int64_t mfl_iadd(int64_t a, int64_t b) { int64_t r; if (__builtin_add_overflow(a, b, &r)) mfl_panic("integer overflow (+)"); return r; }
static int64_t mfl_isub(int64_t a, int64_t b) { int64_t r; if (__builtin_sub_overflow(a, b, &r)) mfl_panic("integer overflow (-)"); return r; }
static int64_t mfl_imul(int64_t a, int64_t b) { int64_t r; if (__builtin_mul_overflow(a, b, &r)) mfl_panic("integer overflow (*)"); return r; }
static int64_t mfl_narrow(int64_t v, int64_t lo, int64_t hi, const char* label) {
    if (v < lo || v > hi) { char b[96]; snprintf(b, 96, "integer overflow (%s)", label); mfl_panic(b); }
    return v;
}

/* mfl_realloc_owned / mfl_append_owned — the in-place growth path (#578).
   Emitted ONLY at append sites where 'machin alias' proved the slice has no other
   live reference across the append (see alias.go). With that proof, moving the
   array cannot invalidate anything, so the block can be handed to realloc()
   instead of being copied into a fresh one and abandoned.

   TWO GUARDS, because the static proof alone is not enough:

   1. HEAD ONLY. The arena is a singly-linked list, so growing a mid-list block
      would need its predecessor. Only the most recent allocation is grown in
      place; anything else falls back to the copy path. That is not much of a
      restriction in practice — a tight append loop allocates nothing in between,
      which is exactly when this matters.

   2. STRLEN CACHE INVALIDATION. mfl_strlen_cached keys on pointer identity, sound
      only while the arena frees nothing mid-life. realloc hands an address back to
      the allocator, where a later malloc may reuse it — so the cache must be
      dropped on this path or a future substr() could read a stale length. */
static void* mfl_realloc_owned(void* old, size_t sz) {
    if (sz == 0) sz = 1;
    if (old) {
        if (!mfl_arena_cur) mfl_arena_cur = &mfl_main_arena;
        if (mfl_arena_cur == &mfl_main_arena) {
            /* shared arena: the head check, the realloc and the list update
               must be atomic w.r.t. other threads' mfl_alloc pushes */
            pthread_mutex_lock(&mfl_main_arena_mu);
            mfl_blk* b = (mfl_blk*)old - 1;
            if (mfl_main_arena.head == b) {
                size_t oldsz = b->size;
                mfl_blk* nb = (mfl_blk*)realloc(b, sizeof(mfl_blk) + sz);
                if (nb) {
                    nb->size = sz;
                    mfl_main_arena.head = nb;
                    mfl_main_arena.bytes = mfl_main_arena.bytes - oldsz + sz;
                    mfl_strlen_cache_s = NULL; /* see guard 2 above */
                    pthread_mutex_unlock(&mfl_main_arena_mu);
                    return (void*)(nb + 1);
                }
                /* realloc failed: b is still valid, fall through to the copy path */
            }
            pthread_mutex_unlock(&mfl_main_arena_mu);
        } else {
            mfl_blk* b = (mfl_blk*)old - 1;
            if (mfl_arena_cur->head == b) {
                size_t oldsz = b->size;
                mfl_blk* nb = (mfl_blk*)realloc(b, sizeof(mfl_blk) + sz);
                if (nb) {
                    nb->size = sz;
                    mfl_arena_cur->head = nb;
                    mfl_arena_cur->bytes = mfl_arena_cur->bytes - oldsz + sz;
                    mfl_strlen_cache_s = NULL; /* see guard 2 above */
                    return (void*)(nb + 1);
                }
                /* realloc failed: b is still valid, fall through to the copy path */
            }
        }
    }
    void* p = mfl_alloc(sz);
    if (old) { size_t o = ((mfl_blk*)old - 1)->size; memcpy(p, old, o < sz ? o : sz); }
    return p;
}
static mfl_slice mfl_append_owned(mfl_slice s, const void* elem, int64_t es) {
    if (s.len >= s.cap) {
        int64_t nc = s.cap ? s.cap * 2 : 4;
        s.data = mfl_realloc_owned(s.data, nc * es); s.cap = nc;
    }
    memcpy((char*)s.data + s.len * es, elem, es);
    s.len++;
    return s;
}
/* make([]T, n) / make([]T, len, cap) — preallocate instead of growing.
   Elements are ZEROED, so make([]int, n) is n zeros rather than n slots of
   garbage; callers index straight into it.

   A capacity below the length is raised to the length rather than trusted: the
   alternative is a slice whose len exceeds its allocation, which turns the very
   next index into a heap overrun. Negative values clamp to 0 for the same
   reason. */
static mfl_slice mfl_make_slice(int64_t len, int64_t cap, int64_t es) {
    if (len < 0) len = 0;
    if (cap < len) cap = len;
    mfl_slice s;
    s.len = len;
    s.cap = cap;
    s.data = cap ? mfl_alloc((size_t)(cap * es)) : NULL;
    if (s.data && len) memset(s.data, 0, (size_t)(len * es));
    return s;
}
static mfl_slice mfl_append(mfl_slice s, const void* elem, int64_t es) {
    if (s.len >= s.cap) {
        int64_t nc = s.cap ? s.cap * 2 : 4;
        s.data = mfl_realloc(s.data, nc * es); s.cap = nc;
    }
    memcpy((char*)s.data + s.len * es, elem, es);
    s.len++;
    return s;
}
/* sort / sort_by (#580).
   A STABLE bottom-up merge sort over the raw element array. lt(a, b, ctx)
   returns nonzero when b must precede a; ties keep the original order, so equal
   elements come out in input order and a two-pass sort composes predictably.
   Merge sort rather than qsort() because qsort is not stable and its comparator
   cannot carry an MFL closure environment portably. */
static void mfl_sort_run(void* base, int64_t n, int64_t es,
                         int (*lt)(const void*, const void*, void*), void* ctx) {
    if (n < 2) return;
    char* src = (char*)base;
    char* tmp = (char*)mfl_alloc((size_t)(n * es));
    for (int64_t w = 1; w < n; w *= 2) {
        for (int64_t i = 0; i < n; i += 2 * w) {
            int64_t mid = (i + w < n) ? i + w : n;
            int64_t end = (i + 2 * w < n) ? i + 2 * w : n;
            int64_t a = i, b = mid, o = i;
            while (a < mid && b < end) {
                if (lt(src + a * es, src + b * es, ctx)) { memcpy(tmp + o * es, src + b * es, (size_t)es); o++; b++; }
                else { memcpy(tmp + o * es, src + a * es, (size_t)es); o++; a++; }
            }
            while (a < mid) { memcpy(tmp + o * es, src + a * es, (size_t)es); o++; a++; }
            while (b < end) { memcpy(tmp + o * es, src + b * es, (size_t)es); o++; b++; }
        }
        memcpy(src, tmp, (size_t)(n * es));
    }
}
/* sort() returns a NEW slice rather than sorting in place. MFL slices share
   backing storage (b := a aliases, and so does passing one to a function), so
   an in-place sort would silently reorder every alias — the same hazard that made
   in-place realloc unsound in #578. Copy-then-sort matches slice-range, which
   also always returns a fresh copy. */
static mfl_slice mfl_sort_copy(mfl_slice s, int64_t es,
                               int (*lt)(const void*, const void*, void*), void* ctx) {
    mfl_slice r = s;
    if (s.len > 0) {
        r.data = mfl_alloc((size_t)(s.len * es));
        memcpy(r.data, s.data, (size_t)(s.len * es));
        r.cap = s.len;
        mfl_sort_run(r.data, r.len, es, lt, ctx);
    }
    return r;
}
static int mfl_lt_i64(const void* a, const void* b, void* c) { (void)c; return *(const int64_t*)b < *(const int64_t*)a; }
static int mfl_lt_f64(const void* a, const void* b, void* c) { (void)c; return *(const double*)b < *(const double*)a; }
static int mfl_lt_str(const void* a, const void* b, void* c) {
    (void)c;
    const char* x = *(const char* const*)a; const char* y = *(const char* const*)b;
    if (!x) x = ""; if (!y) y = "";
    return strcmp(y, x) < 0;
}
static mfl_slice mfl_lit_i64(int64_t n, ...) {
    mfl_slice s = { n ? mfl_alloc(n * 8) : NULL, n, n };
    va_list ap; va_start(ap, n);
    for (int64_t i = 0; i < n; i++) ((int64_t*)s.data)[i] = va_arg(ap, int64_t);
    va_end(ap); return s;
}
static mfl_slice mfl_lit_f64(int64_t n, ...) {
    mfl_slice s = { n ? mfl_alloc(n * 8) : NULL, n, n };
    va_list ap; va_start(ap, n);
    for (int64_t i = 0; i < n; i++) ((double*)s.data)[i] = va_arg(ap, double);
    va_end(ap); return s;
}
static mfl_slice mfl_lit_str(int64_t n, ...) {
    mfl_slice s = { n ? mfl_alloc(n * sizeof(char*)) : NULL, n, n };
    va_list ap; va_start(ap, n);
    for (int64_t i = 0; i < n; i++) ((char**)s.data)[i] = va_arg(ap, char*);
    va_end(ap); return s;
}
static int64_t mfl_exit(int64_t code) { exit((int)code); return 0; }
static int64_t mfl_flush(void) { fflush(stdout); return 0; }
static void mfl_sleep(int64_t ms) {
    struct timespec ts = { ms / 1000, (ms % 1000) * 1000000L };
    nanosleep(&ts, NULL);
}

/* channels: a mutex + condvar FIFO. An element's heap data lives in the sending
   goroutine's arena, which is reclaimed when that goroutine finishes — so the
   channel must copy it somewhere stable on send and into the receiver's arena on
   receive. Two marshaling modes (chosen by codegen from the element type):
     - string mode (stroff[]): byte offsets of every string (char*) reachable by
       value in the element; send deep-copies them, receive adopts them.
     - json mode (ser/des): for elements containing a slice or map, the whole
       value is serialized to JSON on send and parsed back on receive — a general
       deep copy that handles arbitrary nesting (slices, maps, structs).
   Scalar elements need neither and are a plain memcpy. */
static char* mfl_dup_arena(const char* s, size_t n); /* defined later in the runtime */
typedef struct { uint8_t* data; int64_t len; } mfl_bytes;
typedef struct mfl_cnode { struct mfl_cnode* next; void* data; uint64_t sender; } mfl_cnode;
typedef struct mfl_chan {
    pthread_mutex_t mu; pthread_cond_t cnd;
    mfl_cnode *head, *tail; int64_t es; int closed;
    int dead;                            /* freed by chan_free; every op panics while the header lives */
    int nstr; int* stroff;
    char* (*ser)(const void*);          /* json mode: element -> arena JSON */
    void (*des)(const char*, void*);    /* json mode: JSON -> *out (arena) */
    int64_t id;                         /* sequential channel id, for the deadlock wait-cycle report */
    int waiters;                        /* goroutines parked in recv2 on this channel (#740) */
    int pollers;                        /* goroutines spinning in a select that names this channel (#740) */
} mfl_chan;
static int64_t mfl_chan_id_ctr = 0;
/* Live-channel registry (#740): chan_free verifies its argument is a channel
   this program actually made and has not already freed — BEFORE it touches the
   pointer, since a double free or a stale alias points at memory that may
   already be gone. Keyed by pointer VALUE (an open-addressing set), so the
   lookup never dereferences c. make_chan inserts, chan_free removes; only
   those two (rare) operations pay a lock — send/recv/close are untouched. */
static mfl_chan** mfl_chreg = NULL;
static int64_t mfl_chreg_cap = 0;    /* power of two */
static int64_t mfl_chreg_n = 0;      /* live entries */
static int64_t mfl_chreg_used = 0;   /* live + tombstones (drives rehash) */
static pthread_mutex_t mfl_chreg_mu = PTHREAD_MUTEX_INITIALIZER;
#define MFL_CHREG_TOMB ((mfl_chan*)(uintptr_t)1)
static uint64_t mfl_chreg_hash(mfl_chan* c) {
    uint64_t x = (uint64_t)(uintptr_t)c;
    x ^= x >> 33; x *= 0xff51afd7ed558ccdULL; x ^= x >> 33;
    return x;
}
static void mfl_chreg_rehash(int64_t ncap) {   /* caller holds mfl_chreg_mu */
    mfl_chan** nt = (mfl_chan**)calloc((size_t)ncap, sizeof(mfl_chan*));
    for (int64_t i = 0; i < mfl_chreg_cap; i++) {
        mfl_chan* c = mfl_chreg[i];
        if (!c || c == MFL_CHREG_TOMB) continue;
        uint64_t h = mfl_chreg_hash(c) & (uint64_t)(ncap - 1);
        while (nt[h]) h = (h + 1) & (uint64_t)(ncap - 1);
        nt[h] = c;
    }
    free(mfl_chreg); mfl_chreg = nt; mfl_chreg_cap = ncap; mfl_chreg_used = mfl_chreg_n;
}
static void mfl_chreg_add(mfl_chan* c) {        /* caller holds mfl_chreg_mu */
    if (mfl_chreg_cap == 0 || (mfl_chreg_used + 1) * 4 > mfl_chreg_cap * 3)
        mfl_chreg_rehash(mfl_chreg_cap ? mfl_chreg_cap * 2 : 1024);
    uint64_t h = mfl_chreg_hash(c) & (uint64_t)(mfl_chreg_cap - 1);
    while (mfl_chreg[h] && mfl_chreg[h] != MFL_CHREG_TOMB) h = (h + 1) & (uint64_t)(mfl_chreg_cap - 1);
    if (!mfl_chreg[h]) mfl_chreg_used++;
    mfl_chreg[h] = c; mfl_chreg_n++;
}
/* remove c; returns 1 iff c was a live channel. Caller holds mfl_chreg_mu. */
static int mfl_chreg_del(mfl_chan* c) {
    if (!mfl_chreg_cap) return 0;
    uint64_t h = mfl_chreg_hash(c) & (uint64_t)(mfl_chreg_cap - 1);
    while (mfl_chreg[h]) {
        if (mfl_chreg[h] == c) { mfl_chreg[h] = MFL_CHREG_TOMB; mfl_chreg_n--; return 1; }
        h = (h + 1) & (uint64_t)(mfl_chreg_cap - 1);
    }
    return 0;
}
static mfl_chan* mfl_make_chan(int64_t es, char* (*ser)(const void*), void (*des)(const char*, void*), int nstr, ...) {
    /* #740: inside an arena { } block the channel is registered on that arena, so
       its memory is reclaimed in bulk when the block ends — automatic channel
       freeing for a provably non-escaping local channel (ARENA001 rejects the
       escape routes: outer/global assignment, go/send/select hand-off, return).
       The header itself stays malloc'd and goes through the same quarantine a
       chan_free'd channel does, so a stale reference gets identical protection.
       Outside a scoped arena the channel lives until chan_free or process exit;
       a goroutine's root arena deliberately does NOT qualify — a channel pointer
       crosses go-arguments by reference, so it could outlive its creator. */
    int ar = mfl_arena_cur && mfl_arena_cur != &mfl_main_arena && mfl_arena_cur->scoped;
    mfl_chan* c = (mfl_chan*)malloc(sizeof(mfl_chan));
    pthread_mutex_init(&c->mu, NULL); pthread_cond_init(&c->cnd, NULL);
    c->head = c->tail = NULL; c->es = es; c->closed = 0; c->dead = 0; c->waiters = 0; c->pollers = 0;
    c->ser = ser; c->des = des;
    c->id = __atomic_fetch_add(&mfl_chan_id_ctr, 1, __ATOMIC_RELAXED);
    c->nstr = nstr; c->stroff = NULL;
    if (nstr > 0) {
        c->stroff = (int*)malloc((size_t)nstr * sizeof(int));
        va_list ap; va_start(ap, nstr);
        for (int i = 0; i < nstr; i++) c->stroff[i] = va_arg(ap, int);
        va_end(ap);
    }
    pthread_mutex_lock(&mfl_chreg_mu);
    mfl_chreg_add(c);
    pthread_mutex_unlock(&mfl_chreg_mu);
    if (ar) {   /* register on the owning arena so its free can reclaim the channel */
        mfl_arena* a = mfl_arena_cur;
        if (a->nchans == a->capchans) {
            a->capchans = a->capchans ? a->capchans * 2 : 8;
            a->chans = (struct mfl_chan**)realloc(a->chans, (size_t)a->capchans * sizeof(struct mfl_chan*));
        }
        a->chans[a->nchans++] = c;
    }
    return c;
}
/* freeze: replace each string field (found at the given byte offsets within
   elem) with a stable malloc'd copy -- the value is being handed off away
   from the current arena (to a channel, or across a go-statement's arena
   boundary; #310). Shared by mfl_chan_freeze and mfl_go's argument passing. */
static void mfl_freeze_strs(int nstr, int* stroff, void* elem) {
    for (int i = 0; i < nstr; i++) {
        if (stroff[i] < 0) { /* a bytes field (#658): -(1+offset); copy len bytes, not strlen */
            mfl_bytes* b = (mfl_bytes*)((char*)elem + (-stroff[i] - 1));
            if (b->data && b->len > 0) { uint8_t* d = (uint8_t*)malloc((size_t)b->len); memcpy(d, b->data, (size_t)b->len); b->data = d; }
            else { b->data = NULL; b->len = 0; }
            continue;
        }
        char** p = (char**)((char*)elem + stroff[i]);
        if (*p) { size_t n = strlen(*p); char* d = (char*)malloc(n + 1); memcpy(d, *p, n + 1); *p = d; }
    }
}
/* thaw: move each frozen (malloc'd) string into the CURRENT arena, freeing the
   malloc'd copy. After this the value's strings live exactly as long as
   whichever goroutine's arena is current when this runs. */
static void mfl_thaw_strs(int nstr, int* stroff, void* elem) {
    for (int i = 0; i < nstr; i++) {
        if (stroff[i] < 0) { /* bytes field (#658): move the malloc'd copy into the current arena */
            mfl_bytes* b = (mfl_bytes*)((char*)elem + (-stroff[i] - 1));
            if (b->data && b->len > 0) { uint8_t* a = (uint8_t*)mfl_dup_arena((const char*)b->data, (size_t)b->len); free(b->data); b->data = a; }
            continue;
        }
        char** p = (char**)((char*)elem + stroff[i]);
        if (*p) { char* a = mfl_dup_arena(*p, strlen(*p)); free(*p); *p = a; }
    }
}
static void mfl_chan_freeze(mfl_chan* c, void* elem) { mfl_freeze_strs(c->nstr, c->stroff, elem); }
static void mfl_chan_thaw(mfl_chan* c, void* elem) { mfl_thaw_strs(c->nstr, c->stroff, elem); }
/* promote_strs: copy each string/bytes field (at the given offsets) into the
   MAIN arena, leaving the source value's pointers replaced with the copies.
   Used when a value is stored into package-global storage from a scoped or
   goroutine arena, whose reclamation would otherwise leave the global
   dangling (#648). A no-op on the main arena itself, so ordinary stores pay
   one comparison. */
static void mfl_promote_strs(int nstr, int* stroff, void* elem) {
    if (!mfl_arena_cur || mfl_arena_cur == &mfl_main_arena) return;
    mfl_arena* cur = mfl_arena_cur;
    mfl_arena_cur = &mfl_main_arena;
    for (int i = 0; i < nstr; i++) {
        if (stroff[i] < 0) { /* bytes field: -(1+offset); copy len bytes, not strlen */
            mfl_bytes* b = (mfl_bytes*)((char*)elem + (-stroff[i] - 1));
            if (b->data && b->len > 0) { uint8_t* a = (uint8_t*)mfl_alloc((size_t)b->len); memcpy(a, b->data, (size_t)b->len); b->data = a; }
            continue;
        }
        char** p = (char**)((char*)elem + stroff[i]);
        if (*p) { size_t n = strlen(*p) + 1; char* a = (char*)mfl_alloc(n); memcpy(a, *p, n); *p = a; }
    }
    mfl_arena_cur = cur;
}
/* record/replay hooks (defined below, before mfl_chan_send). */
static void mfl_rr_enter(void); static void mfl_rr_mark(void); static void mfl_rr_exit(void);
/* close a channel: receivers drain the buffer then get "not ok". Wakes every
   blocked receiver so range/recv stop instead of hanging forever. close is an
   observable, ordered channel op -- it takes a turn so replay reproduces its
   position relative to receivers (a recv after close gets "not ok"). */
static void mfl_dl_note(void); /* deadlock detector: a channel send/close is progress (defined below) */
/* under --safe a freed channel's header stays allocated and marked dead, so a
   later op panics here. Called with c->mu held; unlocks before panicking. */
static void mfl_chan_check_live(mfl_chan* c, const char* msg) {
    if (c->dead) { pthread_mutex_unlock(&c->mu); mfl_panic(msg); }
}
static void mfl_chan_close(mfl_chan* c) {
    mfl_rr_enter();
    pthread_mutex_lock(&c->mu);
    mfl_chan_check_live(c, "close on a channel freed by chan_free");
    c->closed = 1;
    pthread_cond_broadcast(&c->cnd);
    mfl_rr_mark();
    pthread_mutex_unlock(&c->mu);
    mfl_dl_note(); /* a close lets parked receivers drain — channel progress */
    mfl_rr_exit();
}
/* a select names each of its channels for its whole poll loop — while it spins,
   every case is tryrecv'd/send'd in turn, so freeing any of them under it is the
   same hang/crash as freeing under a parked receiver. The emitter brackets the
   loop with mfl_chan_polln(+1)/(-1); chan_free refuses while pollers > 0. The
   count is taken per channel, one mutex at a time, so opposing select orders
   cannot deadlock. */
static void mfl_chan_polln(mfl_chan** cs, int n, int on) {
    for (int i = 0; i < n; i++) {
        mfl_chan* c = cs[i];
        if (!c) continue;
        pthread_mutex_lock(&c->mu);
        c->pollers += on;
        pthread_mutex_unlock(&c->mu);
    }
}
/* bounded quarantine for freed channel headers (#740): a stale chan_free or a
   stale op can only be told apart from a live channel by ADDRESS, and malloc is
   free to hand a just-freed header to the next make(chan) — after which the old
   reference silently aliases the new channel (the #740 stale-free gap). Keeping
   the last MFL_CHQUAR freed headers allocated (marked dead) means an address
   cannot be recycled while a stale reference could still plausibly name it: the
   stale chan_free then misses the live-channel registry and panics, and a stale
   send/recv/close/select panics on dead. Only the ~176-byte header lingers —
   queued payloads are freed immediately — so a churn loop still reclaims
   (~200 kB at the cap). Past the cap the oldest header is really freed and its
   address can be recycled again; a stale reference that survived more than
   MFL_CHQUAR intervening chan_free calls is beyond what a pointer-keyed check
   can see (closing that needs a generation in the channel value itself). */
#define MFL_CHQUAR 1024
static mfl_chan* mfl_chquar[MFL_CHQUAR];
static int64_t mfl_chquar_n = 0;      /* live entries */
static int64_t mfl_chquar_head = 0;   /* oldest entry */
/* really free a quarantined header: sync objects, string offsets, struct. The
   queue was drained at chan_free time. Caller holds mfl_chreg_mu. */
static void mfl_chan_destroy(mfl_chan* c) {
    pthread_mutex_destroy(&c->mu);
    pthread_cond_destroy(&c->cnd);
    free(c->stroff);
    free(c);
}
/* drain a channel's queued payloads: each node's data is malloc'd (stable across
   arena boundaries) and must be freed individually — the arena bulk free cannot
   reclaim it. Shared by chan_free and the scoped-arena reclaim (#740). */
static void mfl_chan_drain(mfl_chan* c) {
    mfl_cnode* n = c->head;
    while (n) {
        mfl_cnode* nx = n->next;
        if (c->nstr > 0) { /* string mode: n->data holds frozen malloc'd strings */
            for (int i = 0; i < c->nstr; i++) {
                if (c->stroff[i] < 0) { /* bytes field: -(1+offset) */
                    mfl_bytes* b = (mfl_bytes*)((char*)n->data + (-c->stroff[i] - 1));
                    free(b->data);
                } else {
                    char** p = (char**)((char*)n->data + c->stroff[i]);
                    free(*p);
                }
            }
        }
        free(n->data); free(n); n = nx;
    }
    c->head = c->tail = NULL;
}
/* park a drained, dead-marked channel header in the bounded quarantine ring;
   the oldest entry is really freed once the ring is full. Shared by chan_free
   and the scoped-arena reclaim (#740) so an arena-reclaimed channel gets the
   same stale-reference protection a chan_free'd one does. */
static void mfl_chan_quar_push(mfl_chan* c) {
    pthread_mutex_lock(&mfl_chreg_mu);
    if (mfl_chquar_n == MFL_CHQUAR) {
        mfl_chan* old = mfl_chquar[mfl_chquar_head];
        mfl_chquar_head = (mfl_chquar_head + 1) % MFL_CHQUAR;
        mfl_chquar_n--;
        mfl_chan_destroy(old);
    }
    mfl_chquar[(mfl_chquar_head + mfl_chquar_n) % MFL_CHQUAR] = c;
    mfl_chquar_n++;
    pthread_mutex_unlock(&mfl_chreg_mu);
}
/* chan_free: hand a channel's memory back (#724). Channels are malloc'd and
   were never freed anywhere — not even close() — so a program that keeps
   making channels grew without bound (~156 bytes each). Queued messages are
   discarded with it: each node's payload is freed, including the frozen
   (malloc'd) string/bytes copies a string-mode element carries at its stroff
   offsets; a JSON-mode element's payload is one malloc'd string.

   THE CHANNEL MUST NOT BE USED AFTERWARDS — this is free(), not a hint. In
   particular no other goroutine may hold it: a receiver blocked in
   mfl_chan_recv2, a select spinning over it, or any later send/recv/close,
   dereferences freed memory.
   chan_free is for a channel whose references are all local and done — the
   per-iteration make(chan) of a long-running loop.

   #740 checks the misuse modes that CAN be caught without ownership
   tracking, turning them into a clean panic instead of a crash or hang:
   - double free / freeing a pointer that was never a live channel: the
     live-channel registry is consulted BEFORE c is dereferenced, so the
     stale pointer is never touched. The bounded quarantine above keeps the
     freed address from being recycled for ~MFL_CHQUAR later frees, so a
     stale reference cannot alias a new channel within that window.
   - freeing while a goroutine is parked receiving on it (c->waiters > 0) or
     spinning in a select that names it (c->pollers > 0): it could never be
     served again, so this is a hang — reported instead.
   - a send/recv/close/select on the channel AFTER the free, while its header
     is still quarantined: c->dead panics cleanly (the --safe build keeps the
     header forever, so there it is caught unconditionally).
   Still unchecked: use after the header leaves the quarantine (>MFL_CHQUAR
   later frees, or any non-chan_free path that frees it), and freeing while
   another goroutine merely HOLDS the channel without touching it at that
   instant. */
static void mfl_chan_release(mfl_chan* c, int quarantine) {
    if (!c) return;
    pthread_mutex_lock(&mfl_chreg_mu);
    if (!mfl_chreg_del(c)) {
        pthread_mutex_unlock(&mfl_chreg_mu);
        mfl_panic("chan_free: not a live channel (double free, or already freed)");
    }
    pthread_mutex_unlock(&mfl_chreg_mu);
    pthread_mutex_lock(&c->mu);
    if (c->waiters > 0) {
        pthread_mutex_unlock(&c->mu);
        mfl_panic("chan_free: goroutine(s) still blocked receiving on the channel");
    }
    if (c->pollers > 0) {
        pthread_mutex_unlock(&c->mu);
        mfl_panic("chan_free: goroutine(s) still selecting on the channel");
    }
    mfl_chan_drain(c);
    /* mark dead in every build: while the header lives (quarantine, or forever
       under --safe) a stale op panics instead of touching freed memory */
    c->dead = 1;
    pthread_mutex_unlock(&c->mu);
    if (quarantine) return;   /* --safe: the header is never destroyed or reused */
    /* normal build: park the header in the bounded quarantine ring; the oldest
       entry is really freed once the ring is full */
    mfl_chan_quar_push(c);
}
static void mfl_chan_free(mfl_chan* c) { mfl_chan_release(c, 0); }
static void mfl_chan_free_chk(mfl_chan* c) { mfl_chan_release(c, 1); }
/* scoped-arena teardown for channels allocated inside an arena { } block (#740):
   ARENA001 proves none of them can be referenced after the block (no outer/global
   store, no go/send/select hand-off, no return), so each is unregistered, drained,
   dead-marked, and parked in the quarantine ring exactly like a chan_free — a
   stale reference then panics cleanly instead of touching reused memory. Only the
   arena's own thread can hold these channels, so no concurrent sender can be
   mid-enqueue; the mutex is still taken for the drain to stay atomic. A channel
   the program already chan_free'd inside the block is skipped (it is no longer
   in the live registry). */
static void mfl_chan_arena_reclaim(mfl_arena* a) {
    for (int i = 0; i < a->nchans; i++) {
        mfl_chan* c = a->chans[i];
        if (!c) continue;
        pthread_mutex_lock(&mfl_chreg_mu);
        int live = mfl_chreg_del(c);
        pthread_mutex_unlock(&mfl_chreg_mu);
        if (!live) continue;   /* already chan_free'd inside the block */
        pthread_mutex_lock(&c->mu);
        if (c->waiters > 0 || c->pollers > 0) {
            pthread_mutex_unlock(&c->mu);
            mfl_panic("arena exit: channel still has a blocked receiver or select");
        }
        mfl_chan_drain(c);
        c->dead = 1;
        pthread_mutex_unlock(&c->mu);
        mfl_chan_quar_push(c);
    }
    free(a->chans);
    a->chans = NULL; a->nchans = 0; a->capchans = 0;
}
/* ---- record/replay (Phase 0 spike) ------------------------------------------
   SOUND because the program is proved data-race-free: the only inter-goroutine
   nondeterminism is the ORDER channel operations complete. We record that order
   as a sequence of goroutine ids (--record) and, on --replay, gate each
   channel op so it fires in exactly the recorded order -- reproducing the run
   without recording a single memory access (which is what makes rr unsound
   under races and x86-only). Scope: channel-only concurrency, no I/O yet. */
/* Stable goroutine id = a parent-relative PATH ("0", "0.1", "0.1.2"). Assigned in
   the spawning goroutine's program order (not in the racing new thread), so a
   goroutine's id is identical across record and replay even when goroutines spawn
   goroutines concurrently — the global-counter scheme of the spike would race. */
static _Thread_local char* mfl_gid_path = NULL;  /* this goroutine's path */
static _Thread_local int mfl_spawn_ctr = 0;      /* this goroutine's spawn count */
static char* mfl_path_child(const char* parent, int idx) {
    char* r = malloc(strlen(parent) + 16);
    sprintf(r, "%s.%d", parent, idx);
    return r;
}
static int mfl_rr_mode = 0;              /* 0 off, 1 record, 2 replay */
static FILE* mfl_rr_out = NULL;
static char** mfl_rr_trace = NULL; static int mfl_rr_n = 0; static int mfl_rr_pos = 0;  /* schedule (S lines) */
static pthread_mutex_t mfl_rr_mu = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t  mfl_rr_cnd = PTHREAD_COND_INITIALIZER;

/* trace format v1: a header line "MFLRR 1", then tagged lines --
   "S <path>"        one channel-op completion, in order (the schedule); and
   "I <path> <hex>"  one I/O result (time/stdin), hex-encoded. Each goroutine
   replays its OWN I/O queue in order, so the I/O log needs no global ordering --
   the schedule already orders everything observable across goroutines. */
static char* mfl_hexenc(const char* s, size_t n) {
    char* r = malloc(n * 2 + 1);
    for (size_t i = 0; i < n; i++) sprintf(r + i * 2, "%02x", (unsigned char)s[i]);
    r[n * 2] = 0; return r;
}
static char* mfl_hexdec(const char* h, size_t* outlen) {
    size_t n = strlen(h) / 2; char* r = malloc(n + 1);
    for (size_t i = 0; i < n; i++) { unsigned v; sscanf(h + i * 2, "%2x", &v); r[i] = (char)v; }
    r[n] = 0; *outlen = n; return r;
}
/* per-goroutine I/O queue (replay): path -> the values that gid observed, in order */
typedef struct { char* path; char** vals; int n, cap, cur; } mfl_io_q;
static mfl_io_q* mfl_io_qs = NULL; static int mfl_io_nq = 0, mfl_io_capq = 0;
static mfl_io_q* mfl_io_find(const char* path) {
    for (int i = 0; i < mfl_io_nq; i++) if (strcmp(mfl_io_qs[i].path, path) == 0) return &mfl_io_qs[i];
    if (mfl_io_nq == mfl_io_capq) { mfl_io_capq = mfl_io_capq ? mfl_io_capq * 2 : 8; mfl_io_qs = realloc(mfl_io_qs, mfl_io_capq * sizeof(mfl_io_q)); }
    mfl_io_q* q = &mfl_io_qs[mfl_io_nq++]; q->path = strdup(path); q->vals = NULL; q->n = q->cap = q->cur = 0; return q;
}
static void mfl_io_push(const char* path, const char* hex) {
    mfl_io_q* q = mfl_io_find(path);
    if (q->n == q->cap) { q->cap = q->cap ? q->cap * 2 : 4; q->vals = realloc(q->vals, q->cap * sizeof(char*)); }
    q->vals[q->n++] = strdup(hex);
}
static int mfl_rr_io_underrun = 0;   /* replay needed more I/O than was recorded -> divergence */
static const char* mfl_io_pop(void) {
    mfl_io_q* q = mfl_io_find(mfl_gid_path);
    if (q->cur < q->n) return q->vals[q->cur++];
    mfl_rr_io_underrun = 1;
    return "";
}
/* record an I/O result (called by the interposed builtins). */
static void mfl_rr_io_log_hex(const char* h) {
    pthread_mutex_lock(&mfl_rr_mu);
    if (mfl_rr_out) fprintf(mfl_rr_out, "I %s %s\n", mfl_gid_path, h);
    pthread_mutex_unlock(&mfl_rr_mu);
}
static void mfl_rr_io_log_i64(int64_t v) { char b[32]; snprintf(b, sizeof b, "%lld", (long long)v); char* h = mfl_hexenc(b, strlen(b)); mfl_rr_io_log_hex(h); free(h); }
static void mfl_rr_io_log_bytes(const char* s, size_t n) { char* h = mfl_hexenc(s, n); mfl_rr_io_log_hex(h); free(h); }
static int64_t mfl_rr_io_pop_i64(void) { size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L); int64_t v = L ? strtoll(s, NULL, 10) : 0; free(s); return v; }
/* pop the next recorded I/O value into a caller buffer (up to n bytes); the recorded
   length matches the record-time buffer, so a short read means underrun (already flagged). */
static void mfl_rr_io_pop_into(uint8_t* dst, size_t n) {
    size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L);
    size_t m = L < n ? L : n;
    if (m) memcpy(dst, s, m);
    free(s);
}

/* the determinism boundary of the recorded program (program-dependent, emitted by
   codegen after this fixed runtime): 1 if the program uses FFI or select. */
static int mfl_rr_prog_boundary(void);
static int mfl_rr_besteffort = 0;   /* trace was recorded from a boundary-unsafe program */
static int mfl_rr_verify = 0;       /* MFL_RR_VERIFY: report a faithfulness self-check */
static int mfl_rr_json = 0;         /* MFL_RR_JSON: emit a crash as a JSON causal report */
static int mfl_rr_probe_on = 0;     /* MFL_RR_PROBE: machin replay --print value-history mode */

/* value-query debugger: codegen emits mfl_rr_probe("<var>", <value>) after each assignment
   to a --print-watched variable. Because replay is deterministic, the printed sequence is the
   exact history that variable took in the recorded run; the last line before a panic is its
   value at the crash. Tagged with the goroutine path + schedule position for ordering. */
static void mfl_rr_probe(const char* name, const char* val) {
    if (!mfl_rr_probe_on) return;
    pthread_mutex_lock(&mfl_rr_mu);
    fprintf(stderr, "probe %s %s = %s @op%d\n", mfl_gid_path ? mfl_gid_path : "0", name, val, mfl_rr_pos);
    pthread_mutex_unlock(&mfl_rr_mu);
}

static void mfl_rr_init(void) {
    mfl_gid_path = strdup("0");           /* main goroutine */
    if (getenv("MFL_RR_VERIFY")) mfl_rr_verify = 1;
    if (getenv("MFL_RR_JSON")) mfl_rr_json = 1;
    if (getenv("MFL_RR_PROBE")) mfl_rr_probe_on = 1;
    const char* rec = getenv("MFL_RR_RECORD");
    const char* rep = getenv("MFL_RR_REPLAY");
    if (rec) {
        mfl_rr_mode = 1; mfl_rr_out = mfl_fopen(rec, "w");
        /* honest header: a boundary-unsafe program can't be faithfully replayed.
           The program path lets machin replay <trace> re-run without re-naming it. */
        if (mfl_rr_out) {
            fprintf(mfl_rr_out, "MFLRR 1\nboundary %s\n", mfl_rr_prog_boundary() ? "best-effort" : "faithful");
            const char* src = getenv("MFL_RR_SRC");
            if (src) fprintf(mfl_rr_out, "program %s\n", src);
            const char* sf = getenv("MFL_RR_SAFE");
            fprintf(mfl_rr_out, "safe %s\n", (sf && sf[0] == '1') ? "1" : "0");
        }
    } else if (rep) {
        mfl_rr_mode = 2;
        FILE* f = mfl_fopen(rep, "r");
        if (f) {
            int cap = 64; mfl_rr_trace = malloc(cap * sizeof(char*));
            char line[16384];
            while (fgets(line, sizeof line, f)) {
                if (strncmp(line, "boundary ", 9) == 0) { if (strstr(line, "best-effort")) mfl_rr_besteffort = 1; }
                else if (line[0] == 'S') {
                    char p[256]; if (sscanf(line, "S %255s", p) == 1) {
                        if (mfl_rr_n == cap) { cap *= 2; mfl_rr_trace = realloc(mfl_rr_trace, cap * sizeof(char*)); }
                        mfl_rr_trace[mfl_rr_n++] = strdup(p);
                    }
                } else if (line[0] == 'I') {
                    /* an I-value can be empty hex ("I 0 " for an empty read / http err ""),
                       which sscanf reports as 1 field -- still a real recorded value, so
                       push it (h left ""), or record and replay disagree on the queue depth. */
                    char p[256], h[16000]; h[0] = 0;
                    if (sscanf(line, "I %255s %15999s", p, h) >= 1) mfl_io_push(p, h);
                }
            }
            fclose(f);
        }
        if (mfl_rr_besteffort)
            fprintf(stderr, "warning: best-effort trace (the program uses FFI) -- replay may diverge from the recorded run\n");
    }
}
/* replay: block until it is this goroutine's turn to complete a channel op.
   Only the current-turn goroutine runs its op between enter and exit, so the
   op's effect order equals the recorded order. */
static void mfl_rr_enter(void) {
    if (mfl_rr_mode != 2) return;
    pthread_mutex_lock(&mfl_rr_mu);
    while (mfl_rr_pos < mfl_rr_n && strcmp(mfl_rr_trace[mfl_rr_pos], mfl_gid_path) != 0)
        pthread_cond_wait(&mfl_rr_cnd, &mfl_rr_mu);
    pthread_mutex_unlock(&mfl_rr_mu);
}
/* record: append this goroutine's path in true channel-effect order (called while
   holding the channel mutex). */
static void mfl_rr_mark(void) {
    if (mfl_rr_mode != 1) return;
    pthread_mutex_lock(&mfl_rr_mu);
    if (mfl_rr_out) fprintf(mfl_rr_out, "S %s\n", mfl_gid_path);
    pthread_mutex_unlock(&mfl_rr_mu);
}
/* replay: advance the turn and wake the next goroutine. */
static void mfl_rr_exit(void) {
    if (mfl_rr_mode != 2) return;
    pthread_mutex_lock(&mfl_rr_mu);
    mfl_rr_pos++;
    pthread_cond_broadcast(&mfl_rr_cnd);
    pthread_mutex_unlock(&mfl_rr_mu);
}
/* Concurrent stdout writes are observable and un-synchronized, so their
   interleaving is nondeterminism too -- gate each print statement like a channel
   op. record: a print-lock keeps a line atomic + records its order; replay: the
   turn system serializes prints into the recorded order. No-op when not
   recording (a normal run pays nothing). */
static pthread_mutex_t mfl_print_mu = PTHREAD_MUTEX_INITIALIZER;
static void mfl_rr_print_begin(void) {
    if (mfl_rr_mode == 2) mfl_rr_enter();
    else if (mfl_rr_mode == 1) pthread_mutex_lock(&mfl_print_mu);
}
static void mfl_rr_print_end(void) {
    if (mfl_rr_mode == 2) mfl_rr_exit();
    else if (mfl_rr_mode == 1) { mfl_rr_mark(); pthread_mutex_unlock(&mfl_print_mu); }
}
static void mfl_rr_finish(void) {
    if (mfl_rr_out) { fclose(mfl_rr_out); mfl_rr_out = NULL; }
    /* --verify: an honest self-check that replay stayed on-script. A faithful
       replay consumes exactly the recorded schedule and never underruns the I/O
       log; anything else means the replay diverged from the recorded run. */
    if (mfl_rr_mode == 2 && mfl_rr_verify) {
        int ok = (mfl_rr_pos == mfl_rr_n) && !mfl_rr_io_underrun && !mfl_rr_besteffort;
        fprintf(stderr, "replay-verify: schedule %d/%d ops, io-underrun=%s, boundary=%s -> %s\n",
                mfl_rr_pos, mfl_rr_n, mfl_rr_io_underrun ? "yes" : "no",
                mfl_rr_besteffort ? "best-effort" : "faithful", ok ? "FAITHFUL" : "DIVERGED");
    }
}

/* A crash IS the artifact. When record/replay is active, enrich a panic with the
   goroutine that hit it and how far into the schedule it got; under MFL_RR_JSON,
   emit a structured causal report an agent reads instead of reproduces -- the
   panicking goroutine, the message, the schedule position, and the causal chain
   (the sequence of channel-op goroutines that led to the crash). */
#ifdef MFL_LIBRARY
/* ---- library mode (--target android-lib) ----------------------------------
   The program is a guest in someone else's process, so a panic must not exit it.
   Every thread running MFL (a host call, or a goroutine) has a trap to return
   to. A "scope" is one host call plus every goroutine it transitively starts. */
#include <setjmp.h>
#include <locale.h>
#ifdef __APPLE__
#include <xlocale.h>
#endif
/* The host picks the process locale (a JVM adopts the user's), and libc follows
   it: [a-z] matches é, a double prints as 2,5, "1.5" parses as 1. MFL runs in
   "C", as a standalone program does: uselocale changes only the calling thread,
   so each call and goroutine switches itself and the host never notices. */
static locale_t mfl_c_locale;
static pthread_once_t mfl_c_locale_once = PTHREAD_ONCE_INIT;
static void mfl_c_locale_init(void) { mfl_c_locale = newlocale(LC_ALL_MASK, "C", (locale_t)0); }
static locale_t mfl_enter_c_locale(void) { /* returns what to restore */
    pthread_once(&mfl_c_locale_once, mfl_c_locale_init);
    return mfl_c_locale ? uselocale(mfl_c_locale) : (locale_t)0;
}
static void mfl_leave_c_locale(locale_t prev) { if (prev) uselocale(prev); }
static _Thread_local jmp_buf* mfl_trap = NULL; /* set on host calls and goroutines */
static _Thread_local char mfl_trap_msg[320];

typedef struct mfl_waiting { struct mfl_waiting *next, *prev; mfl_chan* c; } mfl_waiting;
typedef struct {
    pthread_mutex_t mu;
    int refs;           /* the host call + each live goroutine */
    int active;         /* the host call has not returned yet */
    int failed;         /* a goroutine panicked while it was active */
    char msg[256];      /* the first such panic */
    mfl_waiting* waiting; /* scope members parked (or about to park) on a channel */
} mfl_scope;
static _Thread_local mfl_scope* mfl_scope_cur = NULL;

/* panics nobody is waiting for: the call that started the goroutine is gone */
static pthread_mutex_t mfl_bg_mu = PTHREAD_MUTEX_INITIALIZER;
static char mfl_bg_msg[256];
static int64_t mfl_bg_count = 0;

static mfl_scope* mfl_scope_new(void) {
    mfl_scope* s = (mfl_scope*)calloc(1, sizeof(mfl_scope));
    if (s) { pthread_mutex_init(&s->mu, NULL); s->refs = 1; s->active = 1; }
    return s;
}
static mfl_scope* mfl_scope_retain(mfl_scope* s) { if (s) __atomic_add_fetch(&s->refs, 1, __ATOMIC_RELAXED); return s; }
static void mfl_scope_release(mfl_scope* s) {
    if (s && __atomic_sub_fetch(&s->refs, 1, __ATOMIC_ACQ_REL) == 0) { pthread_mutex_destroy(&s->mu); free(s); }
}
static int mfl_scope_broken(void) { return mfl_scope_cur && __atomic_load_n(&mfl_scope_cur->failed, __ATOMIC_ACQUIRE); }

/* Register BEFORE taking c->mu and unregister AFTER releasing it: the failing
   goroutine takes s->mu then c->mu, so no member may hold them the other way. */
static void mfl_scope_wait_begin(mfl_waiting* w, mfl_chan* c) {
    mfl_scope* s = mfl_scope_cur;
    if (!s) return;
    w->c = c; w->prev = NULL;
    pthread_mutex_lock(&s->mu);
    w->next = s->waiting; if (w->next) w->next->prev = w; s->waiting = w;
    pthread_mutex_unlock(&s->mu);
}
static void mfl_scope_wait_end(mfl_waiting* w) {
    mfl_scope* s = mfl_scope_cur;
    if (!s) return;
    pthread_mutex_lock(&s->mu);
    if (w->prev) w->prev->next = w->next; else s->waiting = w->next;
    if (w->next) w->next->prev = w->prev;
    pthread_mutex_unlock(&s->mu);
}
static void mfl_goroutine_panicked(const char* msg) {
    mfl_scope* s = mfl_scope_cur;
    if (s) {
        pthread_mutex_lock(&s->mu);
        if (s->failed) { pthread_mutex_unlock(&s->mu); return; } /* a knock-on of the first */
        if (s->active) {
            snprintf(s->msg, sizeof s->msg, "%s", msg);
            __atomic_store_n(&s->failed, 1, __ATOMIC_RELEASE);
            for (mfl_waiting* w = s->waiting; w; w = w->next) { /* wake: what they wait for may never come */
                pthread_mutex_lock(&w->c->mu); pthread_cond_broadcast(&w->c->cnd); pthread_mutex_unlock(&w->c->mu);
            }
            pthread_mutex_unlock(&s->mu);
            return;
        }
        pthread_mutex_unlock(&s->mu);
    }
    pthread_mutex_lock(&mfl_bg_mu);
    snprintf(mfl_bg_msg, sizeof mfl_bg_msg, "%s", msg);
    mfl_bg_count++;
    pthread_mutex_unlock(&mfl_bg_mu);
}
#endif /* MFL_LIBRARY */
static void mfl_panic(const char* msg) {
#ifdef MFL_LIBRARY
    if (mfl_trap) { snprintf(mfl_trap_msg, sizeof mfl_trap_msg, "%s", msg); _longjmp(*mfl_trap, 1); } /* no signal-mask save */
#endif
    if (mfl_rr_mode != 0 && mfl_rr_json) {
        fputs("{\"panic\":\"", stderr);
        for (const char* p = msg; *p; p++) { if (*p == '"' || *p == '\\') fputc('\\', stderr); fputc(*p, stderr); }
        fprintf(stderr, "\",\"goroutine\":\"%s\",\"scheduleOp\":%d,\"scheduleTotal\":%d,\"causalChain\":[",
                mfl_gid_path ? mfl_gid_path : "0", mfl_rr_pos, mfl_rr_n);
        int lim = mfl_rr_pos < mfl_rr_n ? mfl_rr_pos : mfl_rr_n;
        for (int i = 0; i < lim; i++) fprintf(stderr, "%s\"%s\"", i ? "," : "", mfl_rr_trace[i]);
        fputs("]}\n", stderr);
    } else {
        fputs("panic: ", stderr); fputs(msg, stderr); fputc('\n', stderr);
        if (mfl_rr_mode != 0)
            fprintf(stderr, "  (%s: goroutine %s, schedule op %d/%d)\n",
                    mfl_rr_mode == 1 ? "record" : "replay",
                    mfl_gid_path ? mfl_gid_path : "0", mfl_rr_pos, mfl_rr_n);
    }
    exit(1);
}

/* ---- --safe call-depth guard (#719) ----
   A runaway recursion otherwise dies as a bare SIGSEGV, which also drops
   buffered stdout; or, when cc -O2 turns it into a loop, never ends. Two
   limits: stack headroom (frame sizes and thread stack sizes vary too much for
   a count alone) and a depth count (a loop consumes no stack). MFL_MAX_DEPTH
   overrides the count. Only --safe functions call mfl_enter. */
static _Thread_local int64_t mfl_depth = 0;
static _Thread_local uintptr_t mfl_stack_floor = 0; /* 0 = not measured, 1 = unknown */
static int64_t mfl_max_depth = 1000000;
static pthread_once_t mfl_max_depth_once = PTHREAD_ONCE_INIT;
static void mfl_max_depth_init(void) {
    const char* e = getenv("MFL_MAX_DEPTH");
    if (e && atoll(e) > 0) mfl_max_depth = atoll(e);
}
static uintptr_t mfl_stack_floor_measure(void) {
    char* low = NULL;
    size_t size = 0;
#if defined(__linux__)
    pthread_attr_t a;
    if (pthread_getattr_np(pthread_self(), &a) == 0) {
        void* addr = NULL;
        if (pthread_attr_getstack(&a, &addr, &size) == 0) low = (char*)addr;
        pthread_attr_destroy(&a);
    }
#elif defined(__APPLE__)
    size = pthread_get_stacksize_np(pthread_self());
    low = (char*)pthread_get_stackaddr_np(pthread_self()) - size;
#elif defined(_WIN32)
    MEMORY_BASIC_INFORMATION mbi; /* the stack is one reservation; its base is the low end */
    if (VirtualQuery(&mbi, &mbi, sizeof mbi)) {
        low = (char*)mbi.AllocationBase;
        size = (size_t)((char*)&mbi - low);
    }
#endif
    if (!low) return 1;
    size_t margin = size / 4 < 65536 ? size / 4 : 65536; /* room for runtime calls and the panic */
    return (uintptr_t)low + margin;
}
static void mfl_stack_panic(const char* why) {
    char b[160];
    snprintf(b, sizeof b, "stack overflow (%s at call depth %lld)", why, (long long)mfl_depth);
    mfl_panic(b);
}
static inline char mfl_enter(void) {
    if (mfl_stack_floor == 0) {
        pthread_once(&mfl_max_depth_once, mfl_max_depth_init);
        mfl_stack_floor = mfl_stack_floor_measure();
    }
    if (++mfl_depth > mfl_max_depth) mfl_stack_panic("depth limit, see MFL_MAX_DEPTH,");
    if ((uintptr_t)__builtin_frame_address(0) < mfl_stack_floor) mfl_stack_panic("out of stack space");
    return 0;
}
static inline void mfl_leave(char* unused) { (void)unused; mfl_depth--; }
#ifdef MFL_LIBRARY
static void mfl_scope_abort(void) { /* a waiter in a failed scope gives up */
    char b[300];
    snprintf(b, sizeof b, "goroutine panicked: %s", mfl_scope_cur->msg);
    mfl_panic(b);
}
/* The frame that calls _setjmp must not own what changes before the longjmp
   (C leaves such locals indeterminate), so call state lives on the heap and a
   goroutine body runs below this noinline guard. */
static __attribute__((noinline)) void mfl_go_guard(void (*body)(void*), void* arg) {
    mfl_arena* const arena = mfl_arena_cur;
    jmp_buf jb;
    if (_setjmp(jb)) { mfl_trap = NULL; mfl_depth = 0; mfl_arena_cur = arena; mfl_goroutine_panicked(mfl_trap_msg); return; }
    mfl_trap = &jb;
    body(arg);
    mfl_trap = NULL;
}
typedef struct { mfl_arena arena; mfl_arena* prev_arena; jmp_buf* prev_trap; int64_t depth; mfl_scope *scope, *prev_scope; locale_t prev_locale; } mfl_call;
static mfl_call* mfl_call_begin(jmp_buf* jb) {
    mfl_call* c = (mfl_call*)calloc(1, sizeof(mfl_call));
    mfl_scope* s = c ? mfl_scope_new() : NULL;
    if (!s) { free(c); return NULL; }
    c->prev_arena = mfl_arena_cur; c->prev_trap = mfl_trap; c->depth = mfl_depth;
    c->scope = s; c->prev_scope = mfl_scope_cur;
    c->prev_locale = mfl_enter_c_locale();
    mfl_arena_cur = &c->arena; mfl_scope_cur = s; mfl_trap = jb;
    return c;
}
/* Ends a call, however it ended. Returns the goroutine panic that happened
   during it, or NULL. */
static const char* mfl_call_end(mfl_call* c) {
    static _Thread_local char failed[300];
    const char* r = NULL;
    pthread_mutex_lock(&c->scope->mu);
    c->scope->active = 0;
    if (c->scope->failed) { snprintf(failed, sizeof failed, "goroutine panicked: %s", c->scope->msg); r = failed; }
    pthread_mutex_unlock(&c->scope->mu);
    mfl_trap = c->prev_trap; mfl_depth = c->depth; mfl_scope_cur = c->prev_scope;
    mfl_arena_cur = &c->arena; mfl_arena_free(&c->arena); mfl_arena_cur = c->prev_arena;
    mfl_scope_release(c->scope);
    mfl_leave_c_locale(c->prev_locale);
    free(c);
    return r;
}
#endif /* MFL_LIBRARY */

/* runtime deadlock detector. machin channels are unbounded queues — a send
   never blocks — but a goroutine can never receive its OWN queued sends (#673),
   so the only blocking op is a receive with no receivable node: an empty open
   channel, or one whose head is the receiver's own send. A deadlock is every
   live goroutine parked in such a receive, with no one left to send. Track
   live vs. blocked goroutines and,
   the moment they meet, report + exit(2) instead of hanging forever. main is one live
   goroutine; a spawned goroutine is counted from its spawn site until its body returns. */
static pthread_mutex_t mfl_dl_mu = PTHREAD_MUTEX_INITIALIZER;
static int mfl_dl_live = 1;         /* main */
static int mfl_dl_blocked = 0;      /* goroutines parked in a channel receive / select */
static int mfl_dl_io = 0;           /* goroutines parked in a blocking read (strict mode only) */
static int mfl_dl_strict = 0;       /* MFL_DL_STRICT: also treat a blocking read as parked */
static unsigned long mfl_dl_gen = 0;/* bumped on every channel send/close (progress) */
static int mfl_dl_wd = 0;           /* watchdog started? */
static void mfl_dl_deadlock(void);
static void* mfl_dl_watchdog(void* _p);
__attribute__((constructor)) static void mfl_dl_init(void) { if (getenv("MFL_DL_STRICT")) mfl_dl_strict = 1; }
static void mfl_dl_note(void)    { pthread_mutex_lock(&mfl_dl_mu); mfl_dl_gen++;  pthread_mutex_unlock(&mfl_dl_mu); }
static void mfl_dl_spawn(void)   { pthread_mutex_lock(&mfl_dl_mu); mfl_dl_live++; pthread_mutex_unlock(&mfl_dl_mu); }
static void mfl_dl_finish(void) { /* the last thing a goroutine trampoline does */
    pthread_mutex_lock(&mfl_dl_mu); mfl_dl_live--; pthread_mutex_unlock(&mfl_dl_mu);
    free(mfl_gid_path); mfl_gid_path = NULL; /* every other holder keeps its own copy (#724) */
}

/* wait table: which goroutine (its stable gid path) is parked receiving on which channel
   id. Populated as goroutines block, so a declared deadlock can print the exact wait-cycle
   an agent reads — the same causal-artifact idea as the replay crash report. */
typedef struct { char* gid; int64_t chan; } mfl_dl_waiter;
static mfl_dl_waiter* mfl_dl_w = NULL;
static int mfl_dl_nw = 0, mfl_dl_capw = 0;
static void mfl_dl_wait_add(const char* gid, int64_t chan) { /* caller holds mfl_dl_mu */
    if (mfl_dl_nw == mfl_dl_capw) { mfl_dl_capw = mfl_dl_capw ? mfl_dl_capw * 2 : 8; mfl_dl_w = realloc(mfl_dl_w, (size_t)mfl_dl_capw * sizeof(mfl_dl_waiter)); }
    mfl_dl_w[mfl_dl_nw].gid = strdup(gid ? gid : "0");
    mfl_dl_w[mfl_dl_nw].chan = chan;
    mfl_dl_nw++;
}
static void mfl_dl_wait_del(const char* gid) { /* caller holds mfl_dl_mu */
    const char* g = gid ? gid : "0";
    for (int i = 0; i < mfl_dl_nw; i++) {
        if (strcmp(mfl_dl_w[i].gid, g) == 0) { free(mfl_dl_w[i].gid); mfl_dl_w[i] = mfl_dl_w[--mfl_dl_nw]; return; }
    }
}
static void mfl_dl_unblock(void) {
    pthread_mutex_lock(&mfl_dl_mu);
    mfl_dl_blocked--;
    mfl_dl_wait_del(mfl_gid_path);
    pthread_mutex_unlock(&mfl_dl_mu);
}
/* strict mode (MFL_DL_STRICT): a blocking read (socket/stdin) that may never arrive is a
   park too. Off by default — flagging I/O waits would falsely fire on every idle server, so
   this is opt-in for batch jobs/tests/tools that must not hang on I/O. A no-op otherwise, so
   the default path (and replay, which serves reads from the log) pays nothing. */
static void mfl_dl_io_park(int enter) {
    if (!mfl_dl_strict || mfl_rr_mode == 2) return;
    pthread_mutex_lock(&mfl_dl_mu);
    if (enter) {
        mfl_dl_io++;
        mfl_dl_wait_add(mfl_gid_path, -2); /* -2 = blocking external I/O */
        int start = !mfl_dl_wd; mfl_dl_wd = 1;
        pthread_mutex_unlock(&mfl_dl_mu);
        if (start) { pthread_t t; pthread_create(&t, NULL, mfl_dl_watchdog, NULL); pthread_detach(t); }
        return;
    }
    mfl_dl_io--;
    mfl_dl_wait_del(mfl_gid_path);
    pthread_mutex_unlock(&mfl_dl_mu);
}
/* quiescence-based detection: a deadlock is only declared when every live goroutine is
   parked in a receive AND no channel send/close has happened across a short window. A
   plain "blocked == live" snapshot is racy — a receiver just signaled by a send/close is
   momentarily still counted blocked — so we require the (blocked>=live, gen) state to hold
   stable for two polls before calling it. Any real send/close bumps gen and resets it. */
static void* mfl_dl_watchdog(void* _p) {
    (void)_p;
    unsigned long last = 0; int stable = 0;
    for (;;) {
        usleep(20000); /* 20ms poll */
        int dead = 0;
        pthread_mutex_lock(&mfl_dl_mu);
        /* io is 0 unless strict mode (mfl_dl_io_park is a no-op otherwise), so by default
           this is purely the channel-parked condition — blocking I/O is not counted. */
        if (mfl_dl_live > 0 && mfl_dl_blocked + mfl_dl_io >= mfl_dl_live) {
            if (mfl_dl_gen == last) { if (++stable >= 2) dead = 1; }
            else { stable = 0; last = mfl_dl_gen; }
        } else { stable = 0; last = mfl_dl_gen; }
        pthread_mutex_unlock(&mfl_dl_mu);
        if (dead) mfl_dl_deadlock();
    }
    return NULL;
}
static void mfl_dl_block(int64_t chan) {
    /* lazily start the watchdog on the first receive that parks — a program that never
       blocks on a channel pays nothing. */
    pthread_mutex_lock(&mfl_dl_mu);
    mfl_dl_blocked++;
    mfl_dl_wait_add(mfl_gid_path, chan);
#ifdef MFL_LIBRARY
    /* no watchdog: it assumes every thread that can send is main or a goroutine,
       but host threads send too and are not counted */
    int start = 0; (void)mfl_dl_watchdog;
#else
    int start = !mfl_dl_wd; mfl_dl_wd = 1;
#endif
    pthread_mutex_unlock(&mfl_dl_mu);
    if (start) { pthread_t t; pthread_create(&t, NULL, mfl_dl_watchdog, NULL); pthread_detach(t); }
}
/* report the wait-cycle: every parked goroutine and the channel it can never receive from.
   Under MFL_RR_JSON, a structured artifact an agent reads instead of a hang. */
static void mfl_dl_deadlock(void) {
    pthread_mutex_lock(&mfl_dl_mu);
    if (mfl_rr_json) {
        fprintf(stderr, "{\"deadlock\":true,\"goroutines\":%d,\"blocked\":[", mfl_dl_live);
        for (int i = 0; i < mfl_dl_nw; i++) {
            if (mfl_dl_w[i].chan == -1) fprintf(stderr, "%s{\"goroutine\":\"%s\",\"blockedInSelect\":true}", i ? "," : "", mfl_dl_w[i].gid);
            else if (mfl_dl_w[i].chan == -2) fprintf(stderr, "%s{\"goroutine\":\"%s\",\"blockedOnIO\":true}", i ? "," : "", mfl_dl_w[i].gid);
            else fprintf(stderr, "%s{\"goroutine\":\"%s\",\"recvOnChannel\":%lld}", i ? "," : "", mfl_dl_w[i].gid, (long long)mfl_dl_w[i].chan);
        }
        fputs("]}\n", stderr);
    } else {
        fprintf(stderr, "fatal: deadlock — all %d goroutine(s) blocked, none can make progress:\n", mfl_dl_live);
        for (int i = 0; i < mfl_dl_nw; i++) {
            if (mfl_dl_w[i].chan == -1) fprintf(stderr, "  goroutine %-5s waiting in a select (no case can ever fire)\n", mfl_dl_w[i].gid);
            else if (mfl_dl_w[i].chan == -2) fprintf(stderr, "  goroutine %-5s waiting on a blocking read that may never arrive (--deadlock-strict)\n", mfl_dl_w[i].gid);
            else fprintf(stderr, "  goroutine %-5s waiting to receive on channel #%lld\n", mfl_dl_w[i].gid, (long long)mfl_dl_w[i].chan);
        }
    }
    fflush(stderr);
    /* _exit skips the stdio flush, which loses piped output and the --record
       trace. Flush just those two and keep _exit: other threads are still alive
       here, so running exit handlers under them is best avoided. */
    fflush(stdout);
    if (mfl_rr_out) fflush(mfl_rr_out);
    _exit(2);
}

/* Which goroutine this is, for as long as a queued message may need to know. A
   number, not the gid path: a message can outlive its sender, so holding the
   path pointer meant no finished goroutine's path could ever be freed (#724). */
static uint64_t mfl_serial_ctr = 0;
static _Thread_local uint64_t mfl_serial = 0; /* 0 = not assigned yet */
static uint64_t mfl_thread_serial(void) {
    if (!mfl_serial) mfl_serial = __atomic_add_fetch(&mfl_serial_ctr, 1, __ATOMIC_RELAXED);
    return mfl_serial;
}

static void mfl_chan_send(mfl_chan* c, const void* v) {
    mfl_rr_enter();
    mfl_cnode* n = malloc(sizeof(mfl_cnode));
    n->sender = mfl_thread_serial(); /* receivers never take their own nodes (#673) */
    if (c->ser) {
        char* j = c->ser(v);                 /* arena JSON of the whole value */
        size_t L = strlen(j);
        n->data = malloc(L + 1); memcpy(n->data, j, L + 1);
    } else {
        n->data = malloc(c->es); memcpy(n->data, v, c->es);
        mfl_chan_freeze(c, n->data);
    }
    n->next = NULL;
    pthread_mutex_lock(&c->mu);
    mfl_chan_check_live(c, "send on a channel freed by chan_free");
    if (c->tail) c->tail->next = n; else c->head = n;
    c->tail = n;
    pthread_cond_signal(&c->cnd);
    mfl_rr_mark();
    pthread_mutex_unlock(&c->mu);
    mfl_dl_note(); /* a send is channel progress — resets the deadlock watchdog */
    mfl_rr_exit();
}
/* a queued node is receivable by this goroutine iff it was sent by a DIFFERENT
   goroutine (or the channel is closed and draining — post-close order is
   preserved and self-delivery no longer matters). #673: without this, a send
   followed by a receive in one goroutine satisfied itself and spun at 100% CPU —
   the keeper-lock idiom turned into a busy loop. */
static int mfl_chan_head_mine(mfl_chan* c) {
    return c->head && c->head->sender == mfl_thread_serial();
}
/* deliver node n's payload into out (receiver arena), then free the node. */
static void mfl_chan_deliver(mfl_chan* c, mfl_cnode* n, void* out) {
    if (c->des) {
        c->des((const char*)n->data, out);
    } else {
        memcpy(out, n->data, c->es);
        mfl_chan_thaw(c, out);
    }
    free(n->data); free(n);
}
/* blocking receive with ok: 1 and fills out if a value arrived; 0 if the channel
   is closed and drained (out left untouched). The primitive behind range-over-
   channel and the comma-ok receive. */
static int mfl_chan_recv2(mfl_chan* c, void* out) {
    mfl_rr_enter();
#ifdef MFL_LIBRARY
    mfl_waiting _w; mfl_scope_wait_begin(&_w, c);
#define MFL_WAIT_END() mfl_scope_wait_end(&_w)
#define MFL_BROKEN() mfl_scope_broken()
#else
#define MFL_WAIT_END() ((void)0)
#define MFL_BROKEN() 0
#endif
    pthread_mutex_lock(&c->mu);
    mfl_chan_check_live(c, "receive on a channel freed by chan_free");
    if (!c->closed && (!c->head || mfl_chan_head_mine(c))) {
        /* empty, or the head node is this goroutine's own send — either way
           there is nothing THIS goroutine may receive; park. A dequeue by
           another receiver broadcasts below so we re-check the new head. */
        mfl_dl_block(c->id); /* about to park on an empty open channel */
        c->waiters++;        /* #740: chan_free refuses while a receiver is parked */
        while (!c->closed && (!c->head || mfl_chan_head_mine(c)) && !MFL_BROKEN())
            pthread_cond_wait(&c->cnd, &c->mu);
        c->waiters--;
        mfl_dl_unblock();
#ifdef MFL_LIBRARY
        if (!c->closed && (!c->head || mfl_chan_head_mine(c))) { /* only a failed scope gets here */
            pthread_mutex_unlock(&c->mu); MFL_WAIT_END(); mfl_scope_abort();
        }
#endif
    }
    mfl_cnode* n = c->head;
    /* draining a closed+empty channel (returns "not ok") is still an observable,
       ordered op — it must record/gate a turn like a real receive, or record and
       replay disagree on the op count and replay hangs. */
    if (!n) { mfl_rr_mark(); pthread_mutex_unlock(&c->mu); MFL_WAIT_END(); mfl_rr_exit(); return 0; }
    c->head = n->next;
    if (!c->head) c->tail = NULL;
    pthread_cond_broadcast(&c->cnd);   /* head changed — wake receivers skipping own nodes */
    mfl_rr_mark();
    pthread_mutex_unlock(&c->mu);
    MFL_WAIT_END();
    mfl_chan_deliver(c, n, out);
    mfl_rr_exit();
    return 1;
}
static void mfl_chan_recv(mfl_chan* c, void* out) {
    if (!mfl_chan_recv2(c, out)) memset(out, 0, c->es);
}
/* non-blocking receive for select: returns 1 if the case is ready — either a
   value arrived (*ok = 1, out filled) or the channel is closed and drained
   (*ok = 0, out zeroed). Returns 0 if not ready (open and empty). */
static int mfl_chan_tryrecv2(mfl_chan* c, void* out, int* ok) {
    pthread_mutex_lock(&c->mu);
    mfl_chan_check_live(c, "receive on a channel freed by chan_free");
    mfl_cnode* n = c->head;
    /* a select recv is not ready while the head node is this goroutine's own
       send (#673) — same rule as the blocking recv, or select would deliver
       self-sent values the blocking path refuses. */
    if (n && !c->closed && mfl_chan_head_mine(c)) n = NULL;
    if (n) { c->head = n->next; if (!c->head) c->tail = NULL; pthread_cond_broadcast(&c->cnd); }
    int closed = c->closed;
    /* a select recv that fires IS an ordered channel effect — mark it in schedule
       order (under c->mu, like mfl_chan_recv2) so a select-using program records a
       faithful, not best-effort, trace. Only fires in record mode; replay never
       polls (it forces the recorded case with a blocking recv). */
    if ((n || closed) && mfl_rr_mode == 1) mfl_rr_mark();
    pthread_mutex_unlock(&c->mu);
    if (n) { mfl_chan_deliver(c, n, out); *ok = 1; return 1; }
    if (closed) { memset(out, 0, c->es); *ok = 0; return 1; }
    return 0;
}
/* maps: a chained hash table keyed by int64 or string, fixed-size values */
typedef struct mfl_ment { struct mfl_ment* next; int64_t ik; char* sk; void* val; } mfl_ment;
typedef struct { mfl_ment** buckets; int64_t nb, count, vs; int sk; int ar; } mfl_map;
static uint64_t mfl_hash_i(int64_t k) { uint64_t x=(uint64_t)k; x^=x>>33; x*=0xff51afd7ed558ccdULL; x^=x>>33; return x; }
static uint64_t mfl_hash_s(const char* s) { uint64_t h=1469598103934665603ULL; while(*s){ h^=(unsigned char)*s++; h*=1099511628211ULL; } return h; }
/* A map made while a SCOPED arena (an arena { } block) or a goroutine arena is
   current is allocated from that arena, so it is reclaimed in bulk with it —
   exactly like the strings and slices around it. Maps used to be malloc-only
   with no free anywhere, which made every transient map (a per-page group, a
   per-request lookup table) a permanent leak in a long-running server; scoping
   them fixes that without touching long-lived maps, which are made on the main
   arena and keep the old malloc + per-entry free semantics (so delete-heavy
   caches still hand memory back). ARENA001 already refuses to let an
   arena-allocated map escape its block, which is what makes this sound. */
static mfl_map* mfl_make_map(int keyIsStr, int64_t vs) {
    if (!mfl_arena_cur) mfl_arena_cur = &mfl_main_arena;
    int ar = (mfl_arena_cur != &mfl_main_arena);
    mfl_map* m = ar ? (mfl_map*)mfl_alloc(sizeof(mfl_map)) : (mfl_map*)malloc(sizeof(mfl_map));
    m->nb = 16; m->count = 0; m->sk = keyIsStr; m->vs = vs; m->ar = ar;
    if (ar) {
        m->buckets = (mfl_ment**)mfl_alloc(m->nb * sizeof(mfl_ment*));
        memset(m->buckets, 0, m->nb * sizeof(mfl_ment*));
    } else {
        m->buckets = calloc(m->nb, sizeof(mfl_ment*));
    }
    return m;
}
static mfl_ment** mfl_map_at(mfl_map* m, int64_t ik, const char* sk) {
    uint64_t h = m->sk ? mfl_hash_s(sk) : mfl_hash_i(ik);
    mfl_ment** pp = &m->buckets[h & (m->nb - 1)];
    while (*pp) { mfl_ment* e=*pp; if (m->sk ? strcmp(e->sk,sk)==0 : e->ik==ik) return pp; pp=&e->next; }
    return pp;
}
/* Double the bucket array and rehash when the load factor hits 1. Without this
   the table stays at 16 buckets forever, so N inserts are O(N^2) (every insert
   walks a chain of length N/16) — 25s for a 128k-entry map. Amortized O(1). */
static void mfl_map_grow(mfl_map* m) {
    int64_t nn = m->nb * 2;
    mfl_ment** nb2;
    if (m->ar) { nb2 = (mfl_ment**)mfl_alloc(nn * sizeof(mfl_ment*)); memset(nb2, 0, nn * sizeof(mfl_ment*)); }
    else { nb2 = calloc(nn, sizeof(mfl_ment*)); }
    for (int64_t b = 0; b < m->nb; b++) {
        mfl_ment* e = m->buckets[b];
        while (e) {
            mfl_ment* nx = e->next;
            uint64_t h = m->sk ? mfl_hash_s(e->sk) : mfl_hash_i(e->ik);
            int64_t idx = (int64_t)(h & (uint64_t)(nn - 1));
            e->next = nb2[idx]; nb2[idx] = e;
            e = nx;
        }
    }
    if (!m->ar) free(m->buckets);   /* arena buckets go back with the arena */
    m->buckets = nb2; m->nb = nn;
}
static void mfl_map_set(mfl_map* m, int64_t ik, const char* sk, const void* val) {
    mfl_ment** pp = mfl_map_at(m, ik, sk);
    if (*pp) { memcpy((*pp)->val, val, m->vs); return; }
    mfl_ment* e = m->ar ? (mfl_ment*)mfl_alloc(sizeof(mfl_ment)) : (mfl_ment*)malloc(sizeof(mfl_ment));
    e->next=NULL; e->ik=ik; e->sk=NULL;
    if (m->sk) { size_t kn = strlen(sk)+1; e->sk = m->ar ? (char*)mfl_alloc(kn) : (char*)malloc(kn); memcpy(e->sk, sk, kn); }
    e->val = m->ar ? mfl_alloc(m->vs) : malloc(m->vs); memcpy(e->val, val, m->vs);
    *pp = e; m->count++;
    if (m->count > m->nb) mfl_map_grow(m);
}
static void mfl_map_get(mfl_map* m, int64_t ik, const char* sk, void* out) {
    mfl_ment** pp = mfl_map_at(m, ik, sk);
    if (*pp) memcpy(out, (*pp)->val, m->vs); else memset(out, 0, m->vs);
}
static int mfl_map_has(mfl_map* m, int64_t ik, const char* sk) { return *mfl_map_at(m, ik, sk) != NULL; }
static void mfl_map_del(mfl_map* m, int64_t ik, const char* sk) {
    mfl_ment** pp = mfl_map_at(m, ik, sk);
    if (*pp) { mfl_ment* e=*pp; *pp=e->next;
        if (!m->ar) { free(e->sk); free(e->val); free(e); }  /* arena entries are freed with the arena */
        m->count--; }
}
/* map_free: hand a MAIN-ARENA map's memory back. A transient map made on the
   main goroutine (a per-request lookup table in a single-actor server that
   cannot put its loop body in a goroutine or an arena { } block) otherwise
   lives forever: it takes the malloc path precisely because a long-lived map
   must survive arena_reset, and nothing distinguishes the two at the point of
   allocation. #667.

   A map allocated FROM an arena is owned by that arena, so freeing it here
   would double-free at arena teardown. Those are a no-op rather than an
   error: the caller usually cannot tell which path make() took, and a
   silently-correct no-op is better than a footgun that only fires in the
   configuration nobody tested. */
static void mfl_map_free(mfl_map* m) {
    if (!m || m->ar) return;
    for (int64_t b = 0; b < m->nb; b++) {
        mfl_ment* e = m->buckets[b];
        while (e) { mfl_ment* nx = e->next; free(e->sk); free(e->val); free(e); e = nx; }
    }
    free(m->buckets);
    free(m);
}
static int64_t mfl_map_len(mfl_map* m) { return m->count; }
static mfl_slice mfl_map_keys(mfl_map* m) {
    int64_t es = m->sk ? (int64_t)sizeof(char*) : (int64_t)sizeof(int64_t);
    mfl_slice s = { m->count ? mfl_alloc(m->count*es) : NULL, m->count, m->count };
    int64_t idx = 0;
    for (int64_t b = 0; b < m->nb; b++)
        for (mfl_ment* e = m->buckets[b]; e; e = e->next) {
            /* COPY string keys into arena storage: handing out e->sk aliases
               the entry's malloc'd key, which mfl_map_del frees — a retained
               keys() result then reads freed memory. */
            if (m->sk) { char* cp = mfl_alloc(strlen(e->sk)+1); strcpy(cp, e->sk); ((char**)s.data)[idx] = cp; } else ((int64_t*)s.data)[idx] = e->ik;
            idx++;
        }
    return s;
}

// A string's zero value is "" — but an auto-zeroed string slot (an omitted struct
// literal field, a grown slice element, a default map value) is a NULL char*. So
// the string ops treat NULL as "" rather than dereferencing it.
static const char* mfl_s(const char* s) { return s ? s : ""; }
static int mfl_strcmp(const char* a, const char* b) { return strcmp(mfl_s(a), mfl_s(b)); }
static char* mfl_cat(const char* a, const char* b) {
    a = mfl_s(a); b = mfl_s(b);
    size_t la = strlen(a), lb = strlen(b);
    char* r = mfl_alloc(la + lb + 1);
    memcpy(r, a, la); memcpy(r + la, b, lb); r[la + lb] = 0;
    return r;
}
/* growable string builder: append in amortized O(1) so building N pieces is
   O(total bytes), not the O(N^2) that chained mfl_cat produced (each mfl_cat
   recopied the entire accumulated prefix, and every intermediate prefix stayed
   in the arena as permanent garbage — a 2 MB json() output cost ~8 GB RSS). The
   scratch buffer is plain malloc (doubling); mfl_sb_done copies the final bytes
   once into the arena and frees the scratch, so no intermediate is arena garbage.
   Used by the json() serializers. (#520) */
typedef struct { char* buf; size_t len; size_t cap; } mfl_sb;
static void mfl_sb_init(mfl_sb* sb) { sb->cap = 64; sb->len = 0; sb->buf = malloc(sb->cap); sb->buf[0] = 0; }
static void mfl_sb_puts(mfl_sb* sb, const char* s) {
    s = mfl_s(s); size_t n = strlen(s);
    if (sb->len + n + 1 > sb->cap) { while (sb->len + n + 1 > sb->cap) sb->cap *= 2; sb->buf = realloc(sb->buf, sb->cap); }
    memcpy(sb->buf + sb->len, s, n); sb->len += n; sb->buf[sb->len] = 0;
}
static char* mfl_sb_done(mfl_sb* sb) { char* r = mfl_alloc(sb->len + 1); memcpy(r, sb->buf, sb->len + 1); free(sb->buf); return r; }
static char* mfl_str_i(int64_t v) { char* b = mfl_alloc(24); snprintf(b, 24, "%lld", (long long)v); return b; }
static char* mfl_str_d(double v)  { char* b = mfl_alloc(32); snprintf(b, 32, "%g", v); return b; }
/* The usual float in data is a short decimal. If v is exactly r / 10^k with
   k <= 9 and |r| < 1e15, that decimal has at most 15 significant digits, so "%.15g" prints
   it (a decimal of <= DBL_DIG digits survives the trip through a double): write
   it directly. 1e-4 <= |v| < 1e15 is where %g uses no exponent. Anything else
   (including 0, -0, inf and nan) returns 0 and takes the general path. */
static int mfl_json_short(char* b, double v) {
    if (!(v >= 1e-4 || v <= -1e-4)) return 0;
    double p = 1.0;
    uint64_t ip = 1;
    for (int k = 0; k <= 9; k++, p *= 10.0, ip *= 10) { /* past 9 places is rare: not worth more tries */
        double s = v * p;
        if (!(s > -1e15 && s < 1e15)) return 0;
        int64_t r = (int64_t)(s < 0 ? s - 0.5 : s + 0.5);
        if (r <= -1000000000000000LL || r >= 1000000000000000LL || (double)r / p != v) continue;
        uint64_t a = r < 0 ? (uint64_t)-r : (uint64_t)r, whole = a / ip, frac = a % ip;
        char rev[24]; int n = 0, j = 0, digits = k;
        if (r < 0) b[j++] = '-';
        do { rev[n++] = (char)('0' + whole % 10); whole /= 10; } while (whole);
        while (n) b[j++] = rev[--n];
        while (digits > 0 && frac % 10 == 0) { frac /= 10; digits--; }
        if (digits) {
            b[j++] = '.';
            for (int i = digits - 1; i >= 0; i--) { b[j + i] = (char)('0' + frac % 10); frac /= 10; }
            j += digits;
        }
        b[j] = 0;
        return 1;
    }
    return 0;
}
/* a float in JSON is data and must read back exactly (#774): the fewest
   significant digits, up to 17, that parse to the same double. str() keeps %g. */
static char* mfl_json_d(double v) {
    char* b = mfl_alloc(32);
    if (mfl_json_short(b, v)) return b;
    for (int p = 15; p <= 17; p++) { snprintf(b, 32, "%.*g", p, v); if (strtod(b, NULL) == v) break; }
    return b;
}
/* reinterpret a double's IEEE-754 bits as an int64 and back — the byte-level access
   needed to (de)serialize 64-bit floats (e.g. BSON doubles). */
static int64_t mfl_f64_bits(double d) { int64_t i; memcpy(&i, &d, 8); return i; }
static double mfl_f64_from_bits(int64_t i) { double d; memcpy(&d, &i, 8); return d; }
/* logical right shift. Defined for every count: outside 0..63 (negative included,
   by the unsigned compare) all bits are shifted out. */
static inline int64_t mfl_ushr(int64_t x, int64_t n) { return (uint64_t)n < 64 ? (int64_t)((uint64_t)x >> n) : 0; }
/* the << and >> operators, defined for every count like ushr (#754): the bare C
   operators are undefined for counts outside 0..63. << yields 0, >> sign-fills. */
static inline int64_t mfl_shl(int64_t x, int64_t n) { return (uint64_t)n < 64 ? (int64_t)((uint64_t)x << n) : 0; }
static inline int64_t mfl_shr(int64_t x, int64_t n) { return x >> ((uint64_t)n < 64 ? n : 63); }
/* unsigned views of int (#758). udiv/urem by zero behave as / and % do; --safe
   uses the checked forms. umulh is built from 32-bit halves: no __int128, which
   32-bit targets lack. */
static inline int64_t mfl_ult(int64_t a, int64_t b) { return (uint64_t)a < (uint64_t)b; }
static inline int64_t mfl_udiv(int64_t a, int64_t b) { return (int64_t)((uint64_t)a / (uint64_t)b); }
static inline int64_t mfl_urem(int64_t a, int64_t b) { return (int64_t)((uint64_t)a % (uint64_t)b); }
static inline int64_t mfl_umulh(int64_t a, int64_t b) { uint64_t al = (uint32_t)a, ah = (uint64_t)a >> 32, bl = (uint32_t)b, bh = (uint64_t)b >> 32, mid = ah * bl + ((al * bl) >> 32), low = al * bh + (uint32_t)mid; return (int64_t)(ah * bh + (mid >> 32) + (low >> 32)); }
static char* mfl_str_b(int64_t v) { return v ? "true" : "false"; }
static char* mfl_dup(const char* s) { size_t n = strlen(s); char* r = mfl_alloc(n+1); memcpy(r, s, n+1); return r; }
/* raw heap memory: a pointer is an int (intptr_t round-trip), as with the ptr
   FFI type. alloc() is zeroed (calloc) so building C structs is safe. For
   filling C buffers (vertex arrays) and structs to hand to a C API. */
static int64_t mfl_raw_alloc(int64_t n) { return (int64_t)(intptr_t)calloc(1, (size_t)(n > 0 ? n : 0)); }
static void mfl_raw_free(int64_t p) { free((void*)(intptr_t)p); }
/* mmap_file / madvise_free are POSIX file-mapping helpers — native-only. wasi-libc
   has no mmap/madvise, so guard them out of the wasm build (a frontend that calls
   neither then emits no sys/mman.h reference). Matches the mfl_system guard. #463 */
#if !defined(__wasm__) && !defined(_WIN32)
/* madvise_free: hint the kernel to drop the resident pages of an mmap'd region
   (MADV_DONTNEED) — RSS falls, pages re-fault lazily on next access. For idle
   release of large mmap_file mappings without unmapping. */
static void mfl_madvise_free(int64_t ptr, int64_t len) {
    if (ptr && len > 0) madvise((void*)(intptr_t)ptr, (size_t)len, MADV_DONTNEED);
}
/* mmap a file read-only into memory -> (pointer-as-int, size-in-bytes), or (0,0)
   on error. Zero-copy access to a large on-disk buffer (a model checkpoint, a
   memory-mapped asset) via peek_*; pages fault in lazily. The mapping lives
   until the process exits. Multi-assign only: p, n := mmap_file(path). */
typedef struct { int64_t ptr; int64_t len; } mfl_mmap_result;
static mfl_mmap_result mfl_mmap_file(const char* path) {
    mfl_mmap_result R; R.ptr = 0; R.len = 0;
    int fd = open(path, O_RDONLY | MFL_O_CLOEXEC);
    if (fd < 0) return R;
    struct stat st;
    if (fstat(fd, &st) != 0 || st.st_size <= 0) { close(fd); return R; }
    void* p = mmap(NULL, (size_t)st.st_size, PROT_READ, MAP_PRIVATE, fd, 0);
    close(fd);
    if (p == MAP_FAILED) return R;
    R.ptr = (int64_t)(intptr_t)p; R.len = (int64_t)st.st_size;
    return R;
}
#elif defined(_WIN32)
/* Windows file mapping via CreateFileMappingA + MapViewOfFile.
   This replaces the previous stub that forced full-file reads (~110s for 3.5GB UNet). */
#include <windows.h>
static void mfl_madvise_free(int64_t ptr, int64_t len) { (void)ptr; (void)len; }
typedef struct { int64_t ptr; int64_t len; } mfl_mmap_result;
static mfl_mmap_result mfl_mmap_file(const char* path) {
    mfl_mmap_result R; R.ptr = 0; R.len = 0;
    /* GENERIC_READ, FILE_SHARE_READ, no security, OPEN_EXISTING, FILE_ATTRIBUTE_NORMAL */
    HANDLE hFile = CreateFileA(path, 0x80000000, 0x1, NULL, 3, 0x80, NULL);
    if (hFile == INVALID_HANDLE_VALUE) return R;
    LARGE_INTEGER fs;
    if (!GetFileSizeEx(hFile, &fs) || fs.QuadPart <= 0) { CloseHandle(hFile); return R; }
    HANDLE hMap = CreateFileMappingA(hFile, NULL, 0x02/*PAGE_READONLY*/, 0, 0, NULL);
    CloseHandle(hFile);
    if (hMap == NULL) return R;
    void* p = MapViewOfFile(hMap, 0x04/*FILE_MAP_READ*/, 0, 0, 0);
    CloseHandle(hMap);
    if (p == NULL) return R;
    R.ptr = (int64_t)(intptr_t)p; R.len = (int64_t)fs.QuadPart;
    return R;
}
#endif   /* mmap_file / madvise_free */
/* read a NUL-terminated string from a raw pointer into an MFL (arena) string — the
   host->wasm direction: the JS host writes UTF-8 + a NUL into wasm memory at a
   pointer the program alloc'd, then passes it here. */
static char* mfl_ptr_str(int64_t p) { return p ? mfl_dup((const char*)(intptr_t)p) : mfl_dup(""); }
static void mfl_poke_f32(int64_t p, int64_t o, double v) { *(float*)((char*)(intptr_t)p + o) = (float)v; }
static void mfl_poke_f64(int64_t p, int64_t o, double v) { *(double*)((char*)(intptr_t)p + o) = v; }
static void mfl_poke_i8(int64_t p, int64_t o, int64_t v) { *(int8_t*)((char*)(intptr_t)p + o) = (int8_t)v; }
static void mfl_poke_i16(int64_t p, int64_t o, int64_t v) { *(int16_t*)((char*)(intptr_t)p + o) = (int16_t)v; }
static void mfl_poke_i32(int64_t p, int64_t o, int64_t v) { *(int32_t*)((char*)(intptr_t)p + o) = (int32_t)v; }
static void mfl_poke_u32(int64_t p, int64_t o, int64_t v) { *(uint32_t*)((char*)(intptr_t)p + o) = (uint32_t)v; }
static void mfl_poke_i64(int64_t p, int64_t o, int64_t v) { *(int64_t*)((char*)(intptr_t)p + o) = v; }
static void mfl_poke_u8(int64_t p, int64_t o, int64_t v) { *(uint8_t*)((char*)(intptr_t)p + o) = (uint8_t)v; }
static void mfl_poke_u16(int64_t p, int64_t o, int64_t v) { *(uint16_t*)((char*)(intptr_t)p + o) = (uint16_t)v; }
static void mfl_poke_u64(int64_t p, int64_t o, int64_t v) { *(uint64_t*)((char*)(intptr_t)p + o) = (uint64_t)v; }
static void mfl_poke_ptr(int64_t p, int64_t o, int64_t v) { *(void**)((char*)(intptr_t)p + o) = (void*)(intptr_t)v; }
static double mfl_peek_f32(int64_t p, int64_t o) { return (double)*(float*)((char*)(intptr_t)p + o); }
static double mfl_peek_f64(int64_t p, int64_t o) { return *(double*)((char*)(intptr_t)p + o); }
static int64_t mfl_peek_i8(int64_t p, int64_t o) { return (int64_t)*(int8_t*)((char*)(intptr_t)p + o); }
static int64_t mfl_peek_i16(int64_t p, int64_t o) { return (int64_t)*(int16_t*)((char*)(intptr_t)p + o); }
static int64_t mfl_peek_i32(int64_t p, int64_t o) { return (int64_t)*(int32_t*)((char*)(intptr_t)p + o); }
static int64_t mfl_peek_u32(int64_t p, int64_t o) { return (int64_t)*(uint32_t*)((char*)(intptr_t)p + o); }
static int64_t mfl_peek_i64(int64_t p, int64_t o) { return *(int64_t*)((char*)(intptr_t)p + o); }
static int64_t mfl_peek_u8(int64_t p, int64_t o) { return (int64_t)*(uint8_t*)((char*)(intptr_t)p + o); }
static int64_t mfl_peek_u16(int64_t p, int64_t o) { return (int64_t)*(uint16_t*)((char*)(intptr_t)p + o); }
static int64_t mfl_peek_u64(int64_t p, int64_t o) { return (int64_t)*(uint64_t*)((char*)(intptr_t)p + o); }
static int64_t mfl_peek_ptr(int64_t p, int64_t o) { return (int64_t)(intptr_t)*(void**)((char*)(intptr_t)p + o); }
/* signed-byte dot product with a 32-bit accumulator (the vector-friendly width:
 * cc autovectorizes this where an int64 reduction stays half-speed). Exact while
 * |sum| < 2^31 - always true for i8*i8 up to n ~ 133k - the quantized-matmul
 * group kernel of the AI domain, as sha256 is to the crypto domain. */
static int64_t mfl_dot_i8(int64_t a, int64_t b, int64_t n) {
    const int8_t* x = (const int8_t*)(intptr_t)a;
    const int8_t* w = (const int8_t*)(intptr_t)b;
    int32_t acc = 0;
    for (int64_t k = 0; k < n; k++) acc += (int32_t)x[k] * (int32_t)w[k];
    return (int64_t)acc;
}
/* grouped, dual-scaled int8 dot: sum over length-gs groups of
 * (int32 group dot) * xscale[g] * wscale[g]. The whole quantized-matmul inner
 * product in ONE call -- one int32 reduction per group (autovectorizes to
 * vpmaddwd/vpdpbusd) with the two per-group fp32 scales applied group-at-a-time.
 * Replaces an MFL loop that called dot_i8 + two peek_f32 per group, whose
 * per-group call overhead capped throughput. xq/wq are int8 buffers (n bytes);
 * xs/ws are fp32 group-scale buffers (n/gs floats). n must be a multiple of gs. */
/* float32 dot product of two raw f32 buffers (a[k]*b[k], k<n) with an fp32
 * accumulator -- the vectorizable inner product for attention scores (q.k) and
 * any dense float kernel, where an MFL loop of peek_f32*peek_f32 is scalar and
 * call-bound. */
static double mfl_dot_f32(int64_t a, int64_t b, int64_t n) {
    const float* x = (const float*)(intptr_t)a;
    const float* y = (const float*)(intptr_t)b;
    float acc = 0.0f;
    for (int64_t k = 0; k < n; k++) acc += x[k] * y[k];
    return (double)acc;
}
/* AXPY: y[k] += s * x[k] for k<n, over raw f32 buffers. The attention value
 * accumulation (weighted sum of V rows) and any scaled-add; vectorizes where an
 * MFL peek/poke loop cannot. */
static void mfl_axpy_f32(int64_t y, double s, int64_t x, int64_t n) {
    float* yy = (float*)(intptr_t)y;
    const float* xx = (const float*)(intptr_t)x;
    float sf = (float)s;
    for (int64_t k = 0; k < n; k++) yy[k] += sf * xx[k];
}
/* SiLU (Sigmoid Linear Unit) in-place: x[k] = x[k] / (1 + exp(-x[k])) for k<n.
 * Auto-vectorized C — replaces scalar MFL silu_buf. */
static void mfl_silu_f32(int64_t buf, int64_t n) {
    float* x = (float*)(intptr_t)buf;
    for (int64_t k = 0; k < n; k++) {
        float v = x[k];
        x[k] = v / (1.0f + expf(-v));
    }
}
/* ===== OpenCL GPU backend (Windows + Linux, dynamically loads OpenCL ICD) =====
 * Provides GPU-accelerated conv2d, matmul, group_norm for SD-Turbo inference.
 * Falls back to CPU if OpenCL is unavailable. */
#if defined(_WIN32) || defined(__linux__)
#if defined(_WIN32)
#include <windows.h>
#define MFL_OCL_LOAD(lib)      LoadLibraryA(lib)
#define MFL_OCL_SYM(h, n)      GetProcAddress(h, n)
#define MFL_OCL_HANDLE         HMODULE
#define MFL_OCL_LIBNAME        "OpenCL.dll"
#elif defined(__linux__)
#include <dlfcn.h>
#define MFL_OCL_LOAD(lib)      dlopen(lib, RTLD_NOW | RTLD_GLOBAL)
#define MFL_OCL_SYM(h, n)      dlsym(h, n)
#define MFL_OCL_HANDLE         void*
#define MFL_OCL_LIBNAME        "libOpenCL.so.1"
#endif

/* Minimal OpenCL type definitions — no OpenCL headers needed for dynamic loading */
typedef unsigned int cl_uint;
typedef int cl_int;
typedef unsigned long long cl_ulong;
typedef void* cl_platform_id;
typedef void* cl_device_id;
typedef void* cl_context;
typedef void* cl_command_queue;
typedef void* cl_program;
typedef void* cl_kernel;
typedef void* cl_mem;
typedef void* cl_event;
typedef cl_uint cl_device_type;
typedef cl_ulong cl_mem_flags;
typedef cl_ulong cl_command_queue_properties;
typedef cl_ulong cl_profiling_info;
#define CL_MEM_READ_ONLY  (1UL << 2)
#define CL_MEM_WRITE_ONLY (1UL << 1)
#define CL_MEM_READ_WRITE (1UL << 0)
#define CL_MEM_COPY_HOST_PTR (1UL << 5)
#define CL_MEM_USE_HOST_PTR  (1UL << 3)
#define CL_DEVICE_TYPE_GPU 4U
#define CL_SUCCESS 0
#define CL_TRUE 1
#define CL_FALSE 0
#define CL_QUEUE_PROFILING_ENABLE (1UL << 1)
#define CL_PROFILING_COMMAND_START 0x10
#define CL_PROFILING_COMMAND_END 0x11

/* Function pointer types */
typedef cl_int (*PFN_clGetPlatformIDs)(cl_uint, cl_platform_id*, cl_uint*);
typedef cl_int (*PFN_clGetDeviceIDs)(cl_platform_id, cl_device_type, cl_uint, cl_device_id*, cl_uint*);
typedef cl_context (*PFN_clCreateContext)(const void*, cl_uint, const cl_device_id*, void*, void*, cl_int*);
typedef cl_command_queue (*PFN_clCreateCommandQueue)(cl_context, cl_device_id, cl_int, cl_int*);
typedef cl_program (*PFN_clCreateProgramWithSource)(cl_context, cl_uint, const char**, const size_t*, cl_int*);
typedef cl_int (*PFN_clBuildProgram)(cl_program, cl_uint, const cl_device_id*, const char*, void*, void*);
typedef cl_kernel (*PFN_clCreateKernel)(cl_program, const char*, cl_int*);
typedef cl_mem (*PFN_clCreateBuffer)(cl_context, cl_mem_flags, size_t, void*, cl_int*);
typedef cl_int (*PFN_clEnqueueWriteBuffer)(cl_command_queue, cl_mem, cl_int, size_t, size_t, const void*, cl_uint, const void*, void*);
typedef cl_int (*PFN_clEnqueueReadBuffer)(cl_command_queue, cl_mem, cl_int, size_t, size_t, void*, cl_uint, const void*, void*);
typedef cl_int (*PFN_clSetKernelArg)(cl_kernel, cl_uint, size_t, const void*);
typedef cl_int (*PFN_clEnqueueNDRangeKernel)(cl_command_queue, cl_kernel, cl_uint, const size_t*, const size_t*, const size_t*, cl_uint, const void*, void*);
typedef cl_int (*PFN_clFinish)(cl_command_queue);
typedef cl_int (*PFN_clReleaseMemObject)(cl_mem);
typedef cl_int (*PFN_clReleaseEvent)(cl_event);
typedef cl_int (*PFN_clGetEventProfilingInfo)(cl_event, cl_profiling_info, size_t, void*, size_t*);
typedef cl_int (*PFN_clReleaseKernel)(cl_kernel);
typedef cl_int (*PFN_clReleaseProgram)(cl_program);
typedef cl_int (*PFN_clReleaseCommandQueue)(cl_command_queue);
typedef cl_int (*PFN_clReleaseContext)(cl_context);

/* Global OpenCL state */
static MFL_OCL_HANDLE mfl_ocl_dll = NULL;
static cl_context mfl_ocl_ctx = NULL;
static cl_command_queue mfl_ocl_queue = NULL;
static cl_program mfl_ocl_program = NULL;
static cl_kernel mfl_ocl_k_conv2d = NULL;
static cl_kernel mfl_ocl_k_conv3x3_t4x4 = NULL;
static cl_kernel mfl_ocl_k_add_vec_spatial = NULL;
static cl_kernel mfl_ocl_k_transpose_chw = NULL;
static cl_kernel mfl_ocl_k_transpose_add_chw = NULL;
static cl_kernel mfl_ocl_k_matmul = NULL;
static cl_kernel mfl_ocl_k_matmul_tiled = NULL;
static cl_kernel mfl_ocl_k_group_norm = NULL;
static cl_kernel mfl_ocl_k_group_norm_silu = NULL;
static cl_kernel mfl_ocl_k_attention = NULL;
static cl_kernel mfl_ocl_k_attention_causal = NULL;
static cl_kernel mfl_ocl_k_layer_norm = NULL;
static cl_kernel mfl_ocl_k_geglu = NULL;
static cl_kernel mfl_ocl_k_axpy = NULL;

/* Forward-declare profiling function pointers (defined in init) */
static PFN_clReleaseEvent p_clReleaseEvent;
static PFN_clGetEventProfilingInfo p_clGetEventProfilingInfo;

/* Profiling: per-kernel GPU time accumulation (nanoseconds) */
#define MFL_PROF_MAX 16
#define MFL_PROF_NAME 32
typedef struct {
    char name[MFL_PROF_NAME];
    cl_ulong total_ns;
    cl_ulong count;
} mfl_prof_entry;
static mfl_prof_entry mfl_prof[MFL_PROF_MAX];
static int mfl_prof_count = 0;
static int mfl_prof_enabled = 0;  /* set via env MFL_PROF=1 */

static int mfl_prof_idx(const char* name) {
    for (int i = 0; i < mfl_prof_count; i++) {
        if (strncmp(mfl_prof[i].name, name, MFL_PROF_NAME) == 0) return i;
    }
    if (mfl_prof_count >= MFL_PROF_MAX) return -1;
    strncpy(mfl_prof[mfl_prof_count].name, name, MFL_PROF_NAME - 1);
    mfl_prof[mfl_prof_count].name[MFL_PROF_NAME - 1] = 0;
    mfl_prof[mfl_prof_count].total_ns = 0;
    mfl_prof[mfl_prof_count].count = 0;
    return mfl_prof_count++;
}

/* Record GPU time from an OpenCL event. Call after clFinish. Always releases the event if non-NULL. */
static void mfl_prof_record(const char* name, cl_event ev) {
    if (!ev) return;  /* no event was created (profiling disabled) */
    if (!mfl_prof_enabled || !p_clGetEventProfilingInfo || !p_clReleaseEvent) {
        p_clReleaseEvent(ev);
        return;
    }
    cl_ulong start = 0, end = 0;
    cl_int e1 = p_clGetEventProfilingInfo(ev, CL_PROFILING_COMMAND_START, sizeof(cl_ulong), &start, NULL);
    cl_int e2 = p_clGetEventProfilingInfo(ev, CL_PROFILING_COMMAND_END, sizeof(cl_ulong), &end, NULL);
    if (e1 == CL_SUCCESS && e2 == CL_SUCCESS && end >= start) {
        int idx = mfl_prof_idx(name);
        if (idx >= 0) {
            mfl_prof[idx].total_ns += (end - start);
            mfl_prof[idx].count++;
        }
    }
    p_clReleaseEvent(ev);
}

/* Print profiling summary to stderr, sorted by total time desc. */
static void mfl_prof_print(void) {
    if (!mfl_prof_enabled || mfl_prof_count == 0) return;
    fprintf(stderr, "\n=== OpenCL kernel profiling ===\n");
    /* simple selection sort by total_ns desc */
    int order[MFL_PROF_MAX];
    for (int i = 0; i < mfl_prof_count; i++) order[i] = i;
    for (int i = 0; i < mfl_prof_count; i++) {
        int best = i;
        for (int j = i + 1; j < mfl_prof_count; j++) {
            if (mfl_prof[order[j]].total_ns > mfl_prof[order[best]].total_ns) best = j;
        }
        int tmp = order[i]; order[i] = order[best]; order[best] = tmp;
    }
    cl_ulong grand_total = 0;
    for (int i = 0; i < mfl_prof_count; i++) grand_total += mfl_prof[i].total_ns;
    for (int i = 0; i < mfl_prof_count; i++) {
        mfl_prof_entry* e = &mfl_prof[order[i]];
        double ms = e->total_ns / 1e6;
        double pct = grand_total > 0 ? (100.0 * e->total_ns / grand_total) : 0;
        double avg = e->count > 0 ? ms / e->count : 0;
        fprintf(stderr, "  %-24s %8.1f ms  (%5.1f%%)  %5d calls  avg %.2f ms\n",
                e->name, ms, pct, (int)e->count, avg);
    }
    fprintf(stderr, "  %-24s %8.1f ms  (100.0%%)\n", "TOTAL", grand_total / 1e6);
    fprintf(stderr, "=== end profiling ===\n");
}

/* Device-resident buffer tracking for chaining consecutive GPU ops */
static cl_mem mfl_dev_active = NULL;
static int64_t mfl_dev_host = 0;
static size_t mfl_dev_sz = 0;
static int mfl_ocl_ready = 0;

/* Function pointers */
static PFN_clGetPlatformIDs p_clGetPlatformIDs;
static PFN_clGetDeviceIDs p_clGetDeviceIDs;
static PFN_clCreateContext p_clCreateContext;
static PFN_clCreateCommandQueue p_clCreateCommandQueue;
static PFN_clCreateProgramWithSource p_clCreateProgramWithSource;
static PFN_clBuildProgram p_clBuildProgram;
static PFN_clCreateKernel p_clCreateKernel;
static PFN_clCreateBuffer p_clCreateBuffer;
static PFN_clEnqueueWriteBuffer p_clEnqueueWriteBuffer;
static PFN_clEnqueueReadBuffer p_clEnqueueReadBuffer;
static PFN_clSetKernelArg p_clSetKernelArg;
static PFN_clEnqueueNDRangeKernel p_clEnqueueNDRangeKernel;
static PFN_clFinish p_clFinish;
static PFN_clReleaseMemObject p_clReleaseMemObject;
static PFN_clReleaseKernel p_clReleaseKernel;
static PFN_clReleaseProgram p_clReleaseProgram;
static PFN_clReleaseCommandQueue p_clReleaseCommandQueue;
static PFN_clReleaseContext p_clReleaseContext;

/* OpenCL kernel source — conv2d, matmul, group_norm */
static const char* mfl_ocl_source =
"__kernel void conv2d(__global const float* input, __global const float* weights,"
"  __global const float* bias, __global float* output,"
"  int c_in, int c_out, int h, int w, int kh, int kw, int pad, int stride) {"
"  int co = get_global_id(0);"
"  int pos = get_global_id(1);"
"  int h_out = (h + 2*pad - kh) / stride + 1;"
"  int w_out = (w + 2*pad - kw) / stride + 1;"
"  if (co >= c_out || pos >= h_out * w_out) return;"
"  int y = pos / w_out;"
"  int x = pos % w_out;"
"  float acc = bias[co];"
"  int ksz = kh * kw;"
"  for (int ci = 0; ci < c_in; ci++) {"
"    for (int ky = 0; ky < kh; ky++) {"
"      int iy = y * stride + ky - pad;"
"      if (iy < 0 || iy >= h) continue;"
"      for (int kx = 0; kx < kw; kx++) {"
"        int ix = x * stride + kx - pad;"
"        if (ix < 0 || ix >= w) continue;"
"        acc += input[ci * h * w + iy * w + ix] * weights[co * c_in * ksz + ci * ksz + ky * kw + kx];"
"      }"
"    }"
"  }"
"  output[co * h_out * w_out + pos] = acc;"
"}"
"__kernel void conv3x3_t4x4(__global const float* input, __global const float* weights,"
"  __global const float* bias, __global float* output,"
"  int c_in, int c_out, int h, int w) {"
"  int co0 = get_group_id(1) * 4;"
"  int t = get_global_id(0);"
"  int tiles_x = w / 4;"
"  int y = t / tiles_x;"
"  int x0 = (t % tiles_x) * 4;"
"  if (y >= h || co0 >= c_out) return;"
"  float acc[4][4];"
"  for (int j = 0; j < 4; j++) for (int p = 0; p < 4; p++) acc[j][p] = bias[co0 + j];"
"  for (int ci = 0; ci < c_in; ci++) {"
"    __global const float* ip = input + ci * h * w;"
"    for (int ky = 0; ky < 3; ky++) {"
"      int iy = y + ky - 1;"
"      if (iy < 0 || iy >= h) continue;"
"      float v[6];"
"      for (int i = 0; i < 6; i++) { int ix = x0 - 1 + i; v[i] = (ix >= 0 && ix < w) ? ip[iy * w + ix] : 0.0f; }"
"      for (int kx = 0; kx < 3; kx++) {"
"        float w0 = weights[((co0+0) * c_in + ci) * 9 + ky * 3 + kx];"
"        float w1 = weights[((co0+1) * c_in + ci) * 9 + ky * 3 + kx];"
"        float w2 = weights[((co0+2) * c_in + ci) * 9 + ky * 3 + kx];"
"        float w3 = weights[((co0+3) * c_in + ci) * 9 + ky * 3 + kx];"
"        for (int p = 0; p < 4; p++) {"
"          float xv = v[p + kx];"
"          acc[0][p] = mad(xv, w0, acc[0][p]); acc[1][p] = mad(xv, w1, acc[1][p]);"
"          acc[2][p] = mad(xv, w2, acc[2][p]); acc[3][p] = mad(xv, w3, acc[3][p]);"
"        }"
"      }"
"    }"
"  }"
"  for (int j = 0; j < 4; j++) for (int p = 0; p < 4; p++)"
"    output[(co0 + j) * h * w + y * w + x0 + p] = acc[j][p];"
"}"
"__kernel void add_vec_spatial(__global float* out, __global const float* vec, int channels, int hw) {"
"  int c = get_global_id(0);"
"  int pos = get_global_id(1);"
"  if (c >= channels || pos >= hw) return;"
"  out[c * hw + pos] += vec[c];"
"}"
"__kernel void transpose_chw(__global const float* input, __global float* output, int channels, int h, int w) {"
"  int c = get_global_id(0);"
"  int pos = get_global_id(1);"
"  if (c >= channels || pos >= h * w) return;"
"  output[pos * channels + c] = input[c * h * w + pos];"
"}"
"__kernel void transpose_add_chw(__global const float* residual, __global const float* input, __global float* output, int channels, int h, int w) {"
"  int c = get_global_id(0);"
"  int pos = get_global_id(1);"
"  if (c >= channels || pos >= h * w) return;"
"  int chw_idx = c * h * w + pos;"
"  output[chw_idx] = residual[chw_idx] + input[pos * channels + c];"
"}"
"__kernel void layer_norm_batch(__global const float* input, __global float* output,"
"  __global const float* weight, __global const float* bias, int channels) {"
"  int pos = get_global_id(0);"
"  if (pos >= get_global_size(0)) return;"
"  __global const float* ip = input + pos * channels;"
"  __global float* op = output + pos * channels;"
"  float mean = 0.0f;"
"  for (int i = 0; i < channels; i++) mean += ip[i];"
"  mean /= (float)channels;"
"  float var = 0.0f;"
"  for (int i = 0; i < channels; i++) { float d = ip[i] - mean; var += d * d; }"
"  var /= (float)channels;"
"  float inv = 1.0f / sqrt(var + 1e-5f);"
"  for (int i = 0; i < channels; i++) op[i] = (ip[i] - mean) * inv * weight[i] + bias[i];"
"}"
"__kernel void geglu_kernel(__global const float* input, __global float* output, int inner) {"
"  int idx = get_global_id(0);"
"  int inner2 = inner * 2;"
"  int i = idx / inner;"
"  int j = idx % inner;"
"  if (i >= get_global_size(0) / inner) return;"
"  float xv = input[i * inner2 + j];"
"  float gv = input[i * inner2 + inner + j];"
"  float iv = 0.7978845608f * (gv + 0.044715f * gv * gv * gv);"
"  float th = tanh(iv);"
"  output[idx] = xv * 0.5f * gv * (1.0f + th);"
"}"
"__kernel void axpy_kernel(__global float* y, __global const float* x, float s, int n) {"
"  int i = get_global_id(0);"
"  if (i < n) y[i] += s * x[i];"
"}"
"__kernel void matmul(__global const float* x, __global const float* w,"
"  __global const float* bias, __global float* out,"
"  int n_in, int n_out, int batch) {"
"  int o = get_global_id(0);"
"  int b = get_global_id(1);"
"  if (o >= n_out || b >= batch) return;"
"  float acc = bias[o];"
"  for (int k = 0; k < n_in; k++) {"
"    acc += x[b * n_in + k] * w[o * n_in + k];"
"  }"
"  out[b * n_out + o] = acc;"
"}"
"__kernel void matmul_tiled(__global const float* x, __global const float* w,"
"  __global const float* bias, __global float* out,"
"  int n_in, int n_out, int batch) {"
"  int tg_o = get_group_id(0) * 16;"
"  int tg_b = get_group_id(1) * 16;"
"  int lo = get_local_id(0);"
"  int lb = get_local_id(1);"
"  __local float lx[16][17];"
"  __local float lw[16][17];"
"  float acc = bias[tg_o + lo];"
"  for (int k0 = 0; k0 < n_in; k0 += 16) {"
"    lx[lb][lo] = (tg_b + lb < batch) ? x[(tg_b + lb) * n_in + k0 + lo] : 0.0f;"
"    lw[lo][lb] = (tg_o + lo < n_out) ? w[(tg_o + lo) * n_in + k0 + lb] : 0.0f;"
"    barrier(CLK_LOCAL_MEM_FENCE);"
"    for (int k = 0; k < 16; k++) acc += lx[lb][k] * lw[lo][k];"
"    barrier(CLK_LOCAL_MEM_FENCE);"
"  }"
"  if (tg_o + lo < n_out && tg_b + lb < batch) out[(tg_b + lb) * n_out + tg_o + lo] = acc;"
"}"
"__kernel void group_norm(__global const float* input, __global const float* weight,"
"  __global const float* bias, __global float* output,"
"  int channels, int h, int w, int groups, float eps) {"
"  int g = get_group_id(0);"
"  int lid = get_local_id(0);"
"  int lsize = get_local_size(0);"
"  int cg = channels / groups;"
"  int hw = h * w;"
"  int count = cg * hw;"
"  int base = g * count;"
"  __local float lsum[256], lsqsum[256];"
"  float psum = 0.0f, psqsum = 0.0f;"
"  for (int i = lid; i < count; i += lsize) {"
"    float v = input[base + i];"
"    psum += v;"
"    psqsum += v * v;"
"  }"
"  lsum[lid] = psum;"
"  lsqsum[lid] = psqsum;"
"  barrier(CLK_LOCAL_MEM_FENCE);"
"  for (int s = lsize / 2; s > 0; s >>= 1) {"
"    if (lid < s) { lsum[lid] += lsum[lid + s]; lsqsum[lid] += lsqsum[lid + s]; }"
"    barrier(CLK_LOCAL_MEM_FENCE);"
"  }"
"  float mean = lsum[0] / count;"
"  float var = lsqsum[0] / count - mean * mean;"
"  float inv_std = 1.0f / sqrt(var + eps);"
"  for (int i = lid; i < count; i += lsize) {"
"    int c = i / hw;"
"    int oc = g * cg + c;"
"    int off = oc * hw + (i % hw);"
"    output[off] = (input[off] - mean) * inv_std * weight[oc] + bias[oc];"
"  }"
"}"
"__kernel void group_norm_silu(__global const float* input, __global const float* weight,"
"  __global const float* bias, __global float* output,"
"  int channels, int h, int w, int groups, float eps) {"
"  int g = get_group_id(0);"
"  int lid = get_local_id(0);"
"  int lsize = get_local_size(0);"
"  int cg = channels / groups;"
"  int hw = h * w;"
"  int count = cg * hw;"
"  int base = g * count;"
"  __local float lsum[256], lsqsum[256];"
"  float psum = 0.0f, psqsum = 0.0f;"
"  for (int i = lid; i < count; i += lsize) {"
"    float v = input[base + i];"
"    psum += v;"
"    psqsum += v * v;"
"  }"
"  lsum[lid] = psum;"
"  lsqsum[lid] = psqsum;"
"  barrier(CLK_LOCAL_MEM_FENCE);"
"  for (int s = lsize / 2; s > 0; s >>= 1) {"
"    if (lid < s) { lsum[lid] += lsum[lid + s]; lsqsum[lid] += lsqsum[lid + s]; }"
"    barrier(CLK_LOCAL_MEM_FENCE);"
"  }"
"  float mean = lsum[0] / count;"
"  float var = lsqsum[0] / count - mean * mean;"
"  float inv_std = 1.0f / sqrt(var + eps);"
"  for (int i = lid; i < count; i += lsize) {"
"    int c = i / hw;"
"    int oc = g * cg + c;"
"    int off = oc * hw + (i % hw);"
"    float o = (input[off] - mean) * inv_std * weight[oc] + bias[oc];"
"    output[off] = o / (1.0f + exp(-o));"
"  }"
"}"
"__kernel void attention_f32(__global const float* q, __global const float* k,"
"  __global const float* v, __global float* out,"
"  int ctx_seq, int channels, int heads, float scale) {"
"  int i = get_global_id(0);"
"  int h = get_global_id(1);"
"  int seq = get_global_size(0);"
"  if (h >= heads) return;"
"  int hd = channels / heads;"
"  int off = h * hd;"
"  float max_score = -1e30f;"
"  float sum_exp = 0.0f;"
"  float out_acc[128];"
"  for (int d = 0; d < hd && d < 128; d++) out_acc[d] = 0.0f;"
"  for (int j = 0; j < ctx_seq; j++) {"
"    float dot = 0.0f;"
"    for (int d = 0; d < hd; d++) {"
"      dot += q[i * channels + off + d] * k[j * channels + off + d];"
"    }"
"    dot *= scale;"
"    float m_new = fmax(max_score, dot);"
"    float rescale = exp(max_score - m_new);"
"    float e = exp(dot - m_new);"
"    sum_exp = sum_exp * rescale + e;"
"    for (int d = 0; d < hd && d < 128; d++) {"
"      out_acc[d] = out_acc[d] * rescale + e * v[j * channels + off + d];"
"    }"
"    max_score = m_new;"
"  }"
"  float inv_sum = 1.0f / sum_exp;"
"  for (int d = 0; d < hd && d < 128; d++) {"
"    out[i * channels + off + d] = out_acc[d] * inv_sum;"
"  }"
"}"
"__kernel void attention_causal_f32(__global const float* q, __global const float* k,"
"  __global const float* v, __global float* out,"
"  int ctx_seq, int channels, int heads, float scale) {"
"  int i = get_global_id(0);"
"  int h = get_global_id(1);"
"  int seq = get_global_size(0);"
"  if (h >= heads) return;"
"  int hd = channels / heads;"
"  int off = h * hd;"
"  float max_score = -1e30f;"
"  float sum_exp = 0.0f;"
"  float out_acc[128];"
"  for (int d = 0; d < hd && d < 128; d++) out_acc[d] = 0.0f;"
"  for (int j = 0; j < ctx_seq; j++) {"
"    if (j > i) break;"
"    float dot = 0.0f;"
"    for (int d = 0; d < hd; d++) {"
"      dot += q[i * channels + off + d] * k[j * channels + off + d];"
"    }"
"    dot *= scale;"
"    float m_new = fmax(max_score, dot);"
"    float rescale = exp(max_score - m_new);"
"    float e = exp(dot - m_new);"
"    sum_exp = sum_exp * rescale + e;"
"    for (int d = 0; d < hd && d < 128; d++) {"
"      out_acc[d] = out_acc[d] * rescale + e * v[j * channels + off + d];"
"    }"
"    max_score = m_new;"
"  }"
"  float inv_sum = 1.0f / sum_exp;"
"  for (int d = 0; d < hd && d < 128; d++) {"
"    out[i * channels + off + d] = out_acc[d] * inv_sum;"
"  }"
"}";

/* Initialize OpenCL — returns 1 on success, 0 on failure */
static int mfl_ocl_init(void) {
    if (mfl_ocl_ready) return 1;
    mfl_ocl_dll = MFL_OCL_LOAD(MFL_OCL_LIBNAME);
    if (!mfl_ocl_dll) { fprintf(stderr, "ocl: load %s failed\n", MFL_OCL_LIBNAME); return 0; }
    fprintf(stderr, "ocl: %s loaded\n", MFL_OCL_LIBNAME);
    p_clGetPlatformIDs = (PFN_clGetPlatformIDs)MFL_OCL_SYM(mfl_ocl_dll, "clGetPlatformIDs");
    p_clGetDeviceIDs = (PFN_clGetDeviceIDs)MFL_OCL_SYM(mfl_ocl_dll, "clGetDeviceIDs");
    p_clCreateContext = (PFN_clCreateContext)MFL_OCL_SYM(mfl_ocl_dll, "clCreateContext");
    p_clCreateCommandQueue = (PFN_clCreateCommandQueue)MFL_OCL_SYM(mfl_ocl_dll, "clCreateCommandQueue");
    p_clCreateProgramWithSource = (PFN_clCreateProgramWithSource)MFL_OCL_SYM(mfl_ocl_dll, "clCreateProgramWithSource");
    p_clBuildProgram = (PFN_clBuildProgram)MFL_OCL_SYM(mfl_ocl_dll, "clBuildProgram");
    p_clCreateKernel = (PFN_clCreateKernel)MFL_OCL_SYM(mfl_ocl_dll, "clCreateKernel");
    p_clCreateBuffer = (PFN_clCreateBuffer)MFL_OCL_SYM(mfl_ocl_dll, "clCreateBuffer");
    p_clEnqueueWriteBuffer = (PFN_clEnqueueWriteBuffer)MFL_OCL_SYM(mfl_ocl_dll, "clEnqueueWriteBuffer");
    p_clEnqueueReadBuffer = (PFN_clEnqueueReadBuffer)MFL_OCL_SYM(mfl_ocl_dll, "clEnqueueReadBuffer");
    p_clSetKernelArg = (PFN_clSetKernelArg)MFL_OCL_SYM(mfl_ocl_dll, "clSetKernelArg");
    p_clEnqueueNDRangeKernel = (PFN_clEnqueueNDRangeKernel)MFL_OCL_SYM(mfl_ocl_dll, "clEnqueueNDRangeKernel");
    p_clFinish = (PFN_clFinish)MFL_OCL_SYM(mfl_ocl_dll, "clFinish");
    p_clReleaseMemObject = (PFN_clReleaseMemObject)MFL_OCL_SYM(mfl_ocl_dll, "clReleaseMemObject");
    p_clReleaseEvent = (PFN_clReleaseEvent)MFL_OCL_SYM(mfl_ocl_dll, "clReleaseEvent");
    p_clGetEventProfilingInfo = (PFN_clGetEventProfilingInfo)MFL_OCL_SYM(mfl_ocl_dll, "clGetEventProfilingInfo");
    p_clReleaseKernel = (PFN_clReleaseKernel)MFL_OCL_SYM(mfl_ocl_dll, "clReleaseKernel");
    p_clReleaseProgram = (PFN_clReleaseProgram)MFL_OCL_SYM(mfl_ocl_dll, "clReleaseProgram");
    p_clReleaseCommandQueue = (PFN_clReleaseCommandQueue)MFL_OCL_SYM(mfl_ocl_dll, "clReleaseCommandQueue");
    p_clReleaseContext = (PFN_clReleaseContext)MFL_OCL_SYM(mfl_ocl_dll, "clReleaseContext");
    if (!p_clGetPlatformIDs || !p_clCreateContext || !p_clCreateCommandQueue) { fprintf(stderr, "ocl: missing procs\n"); return 0; }
    fprintf(stderr, "ocl: all procs loaded\n");
    cl_platform_id plat;
    cl_int err = p_clGetPlatformIDs(1, &plat, NULL);
    if (err != CL_SUCCESS) { fprintf(stderr, "ocl: GetPlatformIDs err=%d\n", err); return 0; }
    fprintf(stderr, "ocl: platform found\n");
    cl_device_id dev;
    err = p_clGetDeviceIDs(plat, CL_DEVICE_TYPE_GPU, 1, &dev, NULL);
    if (err != CL_SUCCESS) { fprintf(stderr, "ocl: GetDeviceIDs err=%d\n", err); return 0; }
    fprintf(stderr, "ocl: GPU device found\n");
    mfl_ocl_ctx = p_clCreateContext(NULL, 1, &dev, NULL, NULL, &err);
    if (!mfl_ocl_ctx) { fprintf(stderr, "ocl: CreateContext err=%d\n", err); return 0; }
    /* Enable profiling on the queue if MFL_PROF=1 is set in the environment */
    if (getenv("MFL_PROF") != NULL) {
        mfl_prof_enabled = 1;
        fprintf(stderr, "ocl: profiling enabled (MFL_PROF set)\n");
    }
    cl_command_queue_properties qprops = mfl_prof_enabled ? CL_QUEUE_PROFILING_ENABLE : 0;
    mfl_ocl_queue = p_clCreateCommandQueue(mfl_ocl_ctx, dev, qprops, &err);
    if (!mfl_ocl_queue) { fprintf(stderr, "ocl: CreateCommandQueue err=%d\n", err); p_clReleaseContext(mfl_ocl_ctx); return 0; }
    const char* src = mfl_ocl_source;
    size_t slen = strlen(src);
    mfl_ocl_program = p_clCreateProgramWithSource(mfl_ocl_ctx, 1, &src, &slen, &err);
    if (!mfl_ocl_program) { fprintf(stderr, "ocl: CreateProgram err=%d\n", err); p_clReleaseCommandQueue(mfl_ocl_queue); p_clReleaseContext(mfl_ocl_ctx); return 0; }
    err = p_clBuildProgram(mfl_ocl_program, 1, &dev, NULL, NULL, NULL);
    if (err != CL_SUCCESS) { fprintf(stderr, "ocl: BuildProgram err=%d\n", err); p_clReleaseProgram(mfl_ocl_program); p_clReleaseCommandQueue(mfl_ocl_queue); p_clReleaseContext(mfl_ocl_ctx); return 0; }
    fprintf(stderr, "ocl: program built\n");
    mfl_ocl_k_conv2d = p_clCreateKernel(mfl_ocl_program, "conv2d", &err);
    mfl_ocl_k_conv3x3_t4x4 = p_clCreateKernel(mfl_ocl_program, "conv3x3_t4x4", &err);
    mfl_ocl_k_add_vec_spatial = p_clCreateKernel(mfl_ocl_program, "add_vec_spatial", &err);
    mfl_ocl_k_transpose_chw = p_clCreateKernel(mfl_ocl_program, "transpose_chw", &err);
    mfl_ocl_k_transpose_add_chw = p_clCreateKernel(mfl_ocl_program, "transpose_add_chw", &err);
    mfl_ocl_k_matmul = p_clCreateKernel(mfl_ocl_program, "matmul", &err);
    mfl_ocl_k_matmul_tiled = p_clCreateKernel(mfl_ocl_program, "matmul_tiled", &err);
    mfl_ocl_k_group_norm = p_clCreateKernel(mfl_ocl_program, "group_norm", &err);
    mfl_ocl_k_group_norm_silu = p_clCreateKernel(mfl_ocl_program, "group_norm_silu", &err);
    mfl_ocl_k_attention = p_clCreateKernel(mfl_ocl_program, "attention_f32", &err);
    mfl_ocl_k_attention_causal = p_clCreateKernel(mfl_ocl_program, "attention_causal_f32", &err);
    mfl_ocl_k_layer_norm = p_clCreateKernel(mfl_ocl_program, "layer_norm_batch", &err);
    mfl_ocl_k_geglu = p_clCreateKernel(mfl_ocl_program, "geglu_kernel", &err);
    mfl_ocl_k_axpy = p_clCreateKernel(mfl_ocl_program, "axpy_kernel", &err);
    if (!mfl_ocl_k_conv2d || !mfl_ocl_k_conv3x3_t4x4 || !mfl_ocl_k_add_vec_spatial || !mfl_ocl_k_transpose_chw || !mfl_ocl_k_transpose_add_chw || !mfl_ocl_k_matmul || !mfl_ocl_k_matmul_tiled || !mfl_ocl_k_group_norm || !mfl_ocl_k_group_norm_silu || !mfl_ocl_k_attention || !mfl_ocl_k_attention_causal || !mfl_ocl_k_layer_norm || !mfl_ocl_k_geglu || !mfl_ocl_k_axpy) { fprintf(stderr, "ocl: CreateKernel failed\n"); return 0; }
    fprintf(stderr, "ocl: all kernels created\n");
    mfl_ocl_ready = 1;
    return 1;
}

/* GPU conv2d — dispatches to OpenCL kernel */
/* Device-resident chaining helpers */
static cl_mem mfl_dev_take(int64_t host, size_t sz) {
    if (mfl_dev_active && mfl_dev_host == host && mfl_dev_sz == sz) {
        cl_mem b = mfl_dev_active; mfl_dev_active = NULL; return b;
    }
    /* Chain break: download current device buffer before releasing */
    if (mfl_dev_active) {
        p_clEnqueueReadBuffer(mfl_ocl_queue, mfl_dev_active, CL_TRUE, 0, mfl_dev_sz, (void*)(intptr_t)mfl_dev_host, 0, NULL, NULL);
        p_clReleaseMemObject(mfl_dev_active); mfl_dev_active = NULL;
    }
    return NULL;
}
static void mfl_dev_set(cl_mem buf, int64_t host, size_t sz) {
    if (mfl_dev_active) p_clReleaseMemObject(mfl_dev_active);
    mfl_dev_active = buf; mfl_dev_host = host; mfl_dev_sz = sz;
}
static void mfl_dev_sync() {
    if (mfl_dev_active) {
        p_clEnqueueReadBuffer(mfl_ocl_queue, mfl_dev_active, CL_TRUE, 0, mfl_dev_sz, (void*)(intptr_t)mfl_dev_host, 0, NULL, NULL);
        p_clReleaseMemObject(mfl_dev_active); mfl_dev_active = NULL;
    }
}
static void mfl_dev_release() {
    if (mfl_dev_active) { p_clReleaseMemObject(mfl_dev_active); mfl_dev_active = NULL; }
}

static void mfl_conv2d_gpu(int64_t outb, int64_t inb, int64_t w, int64_t b,
                           int64_t c_in, int64_t c_out, int64_t h, int64_t w_dim,
                           int64_t kh, int64_t kw, int64_t pad, int64_t stride) {
    int64_t h_out = (h + 2*pad - kh) / stride + 1;
    int64_t w_out = (w_dim + 2*pad - kw) / stride + 1;
    size_t in_sz = c_in * h * w_dim * 4;
    size_t wt_sz = c_out * c_in * kh * kw * 4;
    size_t out_sz = c_out * h_out * w_out * 4;
    /* Try device-resident input */
    cl_mem d_in = mfl_dev_take(inb, in_sz);
    if (!d_in) {
        d_in = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, in_sz, NULL, NULL);
        p_clEnqueueWriteBuffer(mfl_ocl_queue, d_in, CL_FALSE, 0, in_sz, (void*)(intptr_t)inb, 0, NULL, NULL);
    }
    cl_mem d_w = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, wt_sz, NULL, NULL);
    cl_mem d_b = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, c_out * 4, NULL, NULL);
    cl_mem d_out = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_WRITE, out_sz, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_w, CL_FALSE, 0, wt_sz, (void*)(intptr_t)w, 0, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_b, CL_FALSE, 0, c_out * 4, (void*)(intptr_t)b, 0, NULL, NULL);
    /* Use register-tiled 3x3 kernel for 3x3 stride=1 pad=1 convs where dims align */
    if (kh == 3 && kw == 3 && pad == 1 && stride == 1 && (c_out % 4) == 0 && (w_dim % 4) == 0 && c_out >= 4) {
        int32_t ci = (int32_t)c_in, co = (int32_t)c_out, hh = (int32_t)h, ww = (int32_t)w_dim;
        p_clSetKernelArg(mfl_ocl_k_conv3x3_t4x4, 0, sizeof(cl_mem), &d_in);
        p_clSetKernelArg(mfl_ocl_k_conv3x3_t4x4, 1, sizeof(cl_mem), &d_w);
        p_clSetKernelArg(mfl_ocl_k_conv3x3_t4x4, 2, sizeof(cl_mem), &d_b);
        p_clSetKernelArg(mfl_ocl_k_conv3x3_t4x4, 3, sizeof(cl_mem), &d_out);
        p_clSetKernelArg(mfl_ocl_k_conv3x3_t4x4, 4, sizeof(int), &ci);
        p_clSetKernelArg(mfl_ocl_k_conv3x3_t4x4, 5, sizeof(int), &co);
        p_clSetKernelArg(mfl_ocl_k_conv3x3_t4x4, 6, sizeof(int), &hh);
        p_clSetKernelArg(mfl_ocl_k_conv3x3_t4x4, 7, sizeof(int), &ww);
        int64_t tiles_x = w_dim / 4;
        size_t global0 = (size_t)(h * tiles_x);
        size_t global1 = (size_t)(c_out / 4);
        size_t g[2] = {global0, global1};
        size_t l[2] = {64, 1};
        if (global0 < 64) l[0] = global0;
        cl_event ev = NULL;
        p_clEnqueueNDRangeKernel(mfl_ocl_queue, mfl_ocl_k_conv3x3_t4x4, 2, NULL, g, l, 0, NULL, (mfl_prof_enabled ? &ev : NULL));
    p_clFinish(mfl_ocl_queue);
    mfl_prof_record("conv3x3_t4x4", ev);
    } else {
        int32_t args[] = {(int32_t)c_in, (int32_t)c_out, (int32_t)h, (int32_t)w_dim, (int32_t)kh, (int32_t)kw, (int32_t)pad, (int32_t)stride};
        p_clSetKernelArg(mfl_ocl_k_conv2d, 0, sizeof(cl_mem), &d_in);
        p_clSetKernelArg(mfl_ocl_k_conv2d, 1, sizeof(cl_mem), &d_w);
        p_clSetKernelArg(mfl_ocl_k_conv2d, 2, sizeof(cl_mem), &d_b);
        p_clSetKernelArg(mfl_ocl_k_conv2d, 3, sizeof(cl_mem), &d_out);
        p_clSetKernelArg(mfl_ocl_k_conv2d, 4, sizeof(int), &args[0]);
        p_clSetKernelArg(mfl_ocl_k_conv2d, 5, sizeof(int), &args[1]);
        p_clSetKernelArg(mfl_ocl_k_conv2d, 6, sizeof(int), &args[2]);
        p_clSetKernelArg(mfl_ocl_k_conv2d, 7, sizeof(int), &args[3]);
        p_clSetKernelArg(mfl_ocl_k_conv2d, 8, sizeof(int), &args[4]);
        p_clSetKernelArg(mfl_ocl_k_conv2d, 9, sizeof(int), &args[5]);
        p_clSetKernelArg(mfl_ocl_k_conv2d, 10, sizeof(int), &args[6]);
        p_clSetKernelArg(mfl_ocl_k_conv2d, 11, sizeof(int), &args[7]);
        size_t global[2] = {(size_t)c_out, (size_t)(h_out * w_out)};
        size_t local[2] = {1, 256};
        if (global[1] < 256) local[1] = global[1];
        cl_event ev = NULL;
        p_clEnqueueNDRangeKernel(mfl_ocl_queue, mfl_ocl_k_conv2d, 2, NULL, global, local, 0, NULL, (mfl_prof_enabled ? &ev : NULL));
    p_clFinish(mfl_ocl_queue);
    mfl_prof_record("conv2d", ev);
    }
    p_clReleaseMemObject(d_in); p_clReleaseMemObject(d_w); p_clReleaseMemObject(d_b);
    mfl_dev_set(d_out, outb, out_sz);
}

/* GPU add_vec_spatial — broadcast add: out[c, pos] += vec[c] */
static void mfl_add_vec_spatial_gpu(int64_t ob, int64_t vb,
                              int64_t channels, int64_t hw) {
    size_t out_sz = channels * hw * 4;
    /* Try device-resident buffer (in-place modification) */
    cl_mem d_out = mfl_dev_take(ob, out_sz);
    if (!d_out) {
        d_out = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_WRITE, out_sz, NULL, NULL);
        p_clEnqueueWriteBuffer(mfl_ocl_queue, d_out, CL_TRUE, 0, out_sz, (void*)(intptr_t)ob, 0, NULL, NULL);
    }
    cl_mem d_v = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, channels * 4, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_v, CL_TRUE, 0, channels * 4, (void*)(intptr_t)vb, 0, NULL, NULL);
    int32_t ch = (int32_t)channels, hwi = (int32_t)hw;
    p_clSetKernelArg(mfl_ocl_k_add_vec_spatial, 0, sizeof(cl_mem), &d_out);
    p_clSetKernelArg(mfl_ocl_k_add_vec_spatial, 1, sizeof(cl_mem), &d_v);
    p_clSetKernelArg(mfl_ocl_k_add_vec_spatial, 2, sizeof(int), &ch);
    p_clSetKernelArg(mfl_ocl_k_add_vec_spatial, 3, sizeof(int), &hwi);
    size_t global[2] = {(size_t)channels, (size_t)hw};
    cl_event ev = NULL;
    p_clEnqueueNDRangeKernel(mfl_ocl_queue, mfl_ocl_k_add_vec_spatial, 2, NULL, global, NULL, 0, NULL, (mfl_prof_enabled ? &ev : NULL));
    p_clFinish(mfl_ocl_queue);
    mfl_prof_record("add_vec_spatial", ev);
    p_clReleaseMemObject(d_v);
    mfl_dev_set(d_out, ob, out_sz);
}

/* GPU transpose_chw — [C,H,W] → [H*W,C] */
static void mfl_transpose_chw_gpu(int64_t ob, int64_t ib,
                           int64_t channels, int64_t h, int64_t w) {
    int64_t hw = h * w;
    size_t sz = channels * hw * 4;
    cl_mem d_in = mfl_dev_take(ib, sz);
    if (!d_in) {
        d_in = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, sz, NULL, NULL);
        p_clEnqueueWriteBuffer(mfl_ocl_queue, d_in, CL_TRUE, 0, sz, (void*)(intptr_t)ib, 0, NULL, NULL);
    }
    cl_mem d_out = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_WRITE, sz, NULL, NULL);
    int32_t ch = (int32_t)channels, hh = (int32_t)h, ww = (int32_t)w;
    p_clSetKernelArg(mfl_ocl_k_transpose_chw, 0, sizeof(cl_mem), &d_in);
    p_clSetKernelArg(mfl_ocl_k_transpose_chw, 1, sizeof(cl_mem), &d_out);
    p_clSetKernelArg(mfl_ocl_k_transpose_chw, 2, sizeof(int), &ch);
    p_clSetKernelArg(mfl_ocl_k_transpose_chw, 3, sizeof(int), &hh);
    p_clSetKernelArg(mfl_ocl_k_transpose_chw, 4, sizeof(int), &ww);
    size_t global[2] = {(size_t)channels, (size_t)hw};
    cl_event ev = NULL;
    p_clEnqueueNDRangeKernel(mfl_ocl_queue, mfl_ocl_k_transpose_chw, 2, NULL, global, NULL, 0, NULL, (mfl_prof_enabled ? &ev : NULL));
    p_clFinish(mfl_ocl_queue);
    mfl_prof_record("transpose_chw", ev);
    p_clReleaseMemObject(d_in);
    mfl_dev_set(d_out, ob, sz);
}

/* GPU transpose_add_chw — [H*W,C] → [C,H,W] + residual */
static void mfl_transpose_add_chw_gpu(int64_t ob, int64_t rb, int64_t ib,
                               int64_t channels, int64_t h, int64_t w) {
    int64_t hw = h * w;
    size_t sz = channels * hw * 4;
    /* input (proj_out) might be device-resident */
    cl_mem d_in = mfl_dev_take(ib, sz);
    if (!d_in) {
        d_in = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, sz, NULL, NULL);
        p_clEnqueueWriteBuffer(mfl_ocl_queue, d_in, CL_TRUE, 0, sz, (void*)(intptr_t)ib, 0, NULL, NULL);
    }
    cl_mem d_res = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, sz, NULL, NULL);
    cl_mem d_out = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_WRITE, sz, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_res, CL_TRUE, 0, sz, (void*)(intptr_t)rb, 0, NULL, NULL);
    int32_t ch = (int32_t)channels, hh = (int32_t)h, ww = (int32_t)w;
    p_clSetKernelArg(mfl_ocl_k_transpose_add_chw, 0, sizeof(cl_mem), &d_res);
    p_clSetKernelArg(mfl_ocl_k_transpose_add_chw, 1, sizeof(cl_mem), &d_in);
    p_clSetKernelArg(mfl_ocl_k_transpose_add_chw, 2, sizeof(cl_mem), &d_out);
    p_clSetKernelArg(mfl_ocl_k_transpose_add_chw, 3, sizeof(int), &ch);
    p_clSetKernelArg(mfl_ocl_k_transpose_add_chw, 4, sizeof(int), &hh);
    p_clSetKernelArg(mfl_ocl_k_transpose_add_chw, 5, sizeof(int), &ww);
    size_t global[2] = {(size_t)channels, (size_t)hw};
    cl_event ev = NULL;
    p_clEnqueueNDRangeKernel(mfl_ocl_queue, mfl_ocl_k_transpose_add_chw, 2, NULL, global, NULL, 0, NULL, (mfl_prof_enabled ? &ev : NULL));
    p_clFinish(mfl_ocl_queue);
    mfl_prof_record("transpose_add_chw", ev);
    p_clReleaseMemObject(d_res); p_clReleaseMemObject(d_in);
    mfl_dev_set(d_out, ob, sz);
}

/* GPU matmul */
static void mfl_matmul_gpu(int64_t ob, int64_t xb, int64_t w, int64_t b,
                           int64_t n_in, int64_t n_out, int64_t batch) {
    size_t x_sz = batch * n_in * 4;
    size_t w_sz = n_out * n_in * 4;
    size_t out_sz = batch * n_out * 4;
    cl_mem d_x = mfl_dev_take(xb, x_sz);
    if (!d_x) {
        d_x = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, x_sz, NULL, NULL);
        p_clEnqueueWriteBuffer(mfl_ocl_queue, d_x, CL_TRUE, 0, x_sz, (void*)(intptr_t)xb, 0, NULL, NULL);
    }
    cl_mem d_w = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, w_sz, NULL, NULL);
    cl_mem d_b = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, n_out * 4, NULL, NULL);
    if (b) {
        p_clEnqueueWriteBuffer(mfl_ocl_queue, d_b, CL_TRUE, 0, n_out * 4, (void*)(intptr_t)b, 0, NULL, NULL);
    } else {
        float* zeros = (float*)calloc(n_out, sizeof(float));
        p_clEnqueueWriteBuffer(mfl_ocl_queue, d_b, CL_TRUE, 0, n_out * 4, zeros, 0, NULL, NULL);
        free(zeros);
    }
    cl_mem d_out = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_WRITE, out_sz, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_w, CL_TRUE, 0, w_sz, (void*)(intptr_t)w, 0, NULL, NULL);
    int32_t ni = (int32_t)n_in, no = (int32_t)n_out, bt = (int32_t)batch;
    if (n_out >= 16 && batch >= 16 && n_in >= 16) {
        p_clSetKernelArg(mfl_ocl_k_matmul_tiled, 0, sizeof(cl_mem), &d_x);
        p_clSetKernelArg(mfl_ocl_k_matmul_tiled, 1, sizeof(cl_mem), &d_w);
        p_clSetKernelArg(mfl_ocl_k_matmul_tiled, 2, sizeof(cl_mem), &d_b);
        p_clSetKernelArg(mfl_ocl_k_matmul_tiled, 3, sizeof(cl_mem), &d_out);
        p_clSetKernelArg(mfl_ocl_k_matmul_tiled, 4, sizeof(int), &ni);
        p_clSetKernelArg(mfl_ocl_k_matmul_tiled, 5, sizeof(int), &no);
        p_clSetKernelArg(mfl_ocl_k_matmul_tiled, 6, sizeof(int), &bt);
        size_t local2[2] = {16, 16};
        size_t global2[2] = {(((size_t)n_out + 15) / 16) * 16, (((size_t)batch + 15) / 16) * 16};
        cl_event ev = NULL;
        p_clEnqueueNDRangeKernel(mfl_ocl_queue, mfl_ocl_k_matmul_tiled, 2, NULL, global2, local2, 0, NULL, (mfl_prof_enabled ? &ev : NULL));
    p_clFinish(mfl_ocl_queue);
    mfl_prof_record("matmul_tiled", ev);
    } else {
        p_clSetKernelArg(mfl_ocl_k_matmul, 0, sizeof(cl_mem), &d_x);
        p_clSetKernelArg(mfl_ocl_k_matmul, 1, sizeof(cl_mem), &d_w);
        p_clSetKernelArg(mfl_ocl_k_matmul, 2, sizeof(cl_mem), &d_b);
        p_clSetKernelArg(mfl_ocl_k_matmul, 3, sizeof(cl_mem), &d_out);
        p_clSetKernelArg(mfl_ocl_k_matmul, 4, sizeof(int), &ni);
        p_clSetKernelArg(mfl_ocl_k_matmul, 5, sizeof(int), &no);
        p_clSetKernelArg(mfl_ocl_k_matmul, 6, sizeof(int), &bt);
        size_t global[2] = {(size_t)n_out, (size_t)batch};
        cl_event ev = NULL;
        p_clEnqueueNDRangeKernel(mfl_ocl_queue, mfl_ocl_k_matmul, 2, NULL, global, NULL, 0, NULL, (mfl_prof_enabled ? &ev : NULL));
    p_clFinish(mfl_ocl_queue);
    mfl_prof_record("matmul", ev);
    }
    p_clReleaseMemObject(d_x); p_clReleaseMemObject(d_w); p_clReleaseMemObject(d_b);
    mfl_dev_set(d_out, ob, out_sz);
}

/* GPU group_norm */
static void mfl_group_norm_gpu(int64_t outb, int64_t inb, int64_t w, int64_t b,
                               int64_t channels, int64_t h, int64_t w_dim,
                               int64_t groups, double eps) {
    size_t in_sz = channels * h * w_dim * 4;
    cl_mem d_in = mfl_dev_take(inb, in_sz);
    if (!d_in) {
        d_in = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, in_sz, NULL, NULL);
        p_clEnqueueWriteBuffer(mfl_ocl_queue, d_in, CL_TRUE, 0, in_sz, (void*)(intptr_t)inb, 0, NULL, NULL);
    }
    cl_mem d_w = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, channels * 4, NULL, NULL);
    cl_mem d_b = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, channels * 4, NULL, NULL);
    cl_mem d_out = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_WRITE, in_sz, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_w, CL_TRUE, 0, channels * 4, (void*)(intptr_t)w, 0, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_b, CL_TRUE, 0, channels * 4, (void*)(intptr_t)b, 0, NULL, NULL);
    int32_t ch = (int32_t)channels, hh = (int32_t)h, ww = (int32_t)w_dim, gg = (int32_t)groups;
    float eps_f = (float)eps;
    p_clSetKernelArg(mfl_ocl_k_group_norm, 0, sizeof(cl_mem), &d_in);
    p_clSetKernelArg(mfl_ocl_k_group_norm, 1, sizeof(cl_mem), &d_w);
    p_clSetKernelArg(mfl_ocl_k_group_norm, 2, sizeof(cl_mem), &d_b);
    p_clSetKernelArg(mfl_ocl_k_group_norm, 3, sizeof(cl_mem), &d_out);
    p_clSetKernelArg(mfl_ocl_k_group_norm, 4, sizeof(int), &ch);
    p_clSetKernelArg(mfl_ocl_k_group_norm, 5, sizeof(int), &hh);
    p_clSetKernelArg(mfl_ocl_k_group_norm, 6, sizeof(int), &ww);
    p_clSetKernelArg(mfl_ocl_k_group_norm, 7, sizeof(int), &gg);
    p_clSetKernelArg(mfl_ocl_k_group_norm, 8, sizeof(float), &eps_f);
    size_t gn_local = 256;
    size_t gn_global = (size_t)groups * gn_local;
    cl_event ev = NULL;
    p_clEnqueueNDRangeKernel(mfl_ocl_queue, mfl_ocl_k_group_norm, 1, NULL, &gn_global, &gn_local, 0, NULL, (mfl_prof_enabled ? &ev : NULL));
    p_clFinish(mfl_ocl_queue);
    mfl_prof_record("group_norm", ev);
    p_clReleaseMemObject(d_in); p_clReleaseMemObject(d_w); p_clReleaseMemObject(d_b);
    mfl_dev_set(d_out, outb, in_sz);
}

/* GPU group_norm + SiLU fused */
static void mfl_group_norm_silu_gpu(int64_t outb, int64_t inb, int64_t w, int64_t b,
                               int64_t channels, int64_t h, int64_t w_dim,
                               int64_t groups, double eps) {
    size_t in_sz = channels * h * w_dim * 4;
    cl_mem d_in = mfl_dev_take(inb, in_sz);
    if (!d_in) {
        d_in = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, in_sz, NULL, NULL);
        p_clEnqueueWriteBuffer(mfl_ocl_queue, d_in, CL_TRUE, 0, in_sz, (void*)(intptr_t)inb, 0, NULL, NULL);
    }
    cl_mem d_w = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, channels * 4, NULL, NULL);
    cl_mem d_b = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, channels * 4, NULL, NULL);
    cl_mem d_out = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_WRITE, in_sz, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_w, CL_TRUE, 0, channels * 4, (void*)(intptr_t)w, 0, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_b, CL_TRUE, 0, channels * 4, (void*)(intptr_t)b, 0, NULL, NULL);
    int32_t ch = (int32_t)channels, hh = (int32_t)h, ww = (int32_t)w_dim, gg = (int32_t)groups;
    float eps_f = (float)eps;
    p_clSetKernelArg(mfl_ocl_k_group_norm_silu, 0, sizeof(cl_mem), &d_in);
    p_clSetKernelArg(mfl_ocl_k_group_norm_silu, 1, sizeof(cl_mem), &d_w);
    p_clSetKernelArg(mfl_ocl_k_group_norm_silu, 2, sizeof(cl_mem), &d_b);
    p_clSetKernelArg(mfl_ocl_k_group_norm_silu, 3, sizeof(cl_mem), &d_out);
    p_clSetKernelArg(mfl_ocl_k_group_norm_silu, 4, sizeof(int), &ch);
    p_clSetKernelArg(mfl_ocl_k_group_norm_silu, 5, sizeof(int), &hh);
    p_clSetKernelArg(mfl_ocl_k_group_norm_silu, 6, sizeof(int), &ww);
    p_clSetKernelArg(mfl_ocl_k_group_norm_silu, 7, sizeof(int), &gg);
    p_clSetKernelArg(mfl_ocl_k_group_norm_silu, 8, sizeof(float), &eps_f);
    size_t gn_local = 256;
    size_t gn_global = (size_t)groups * gn_local;
    cl_event ev = NULL;
    p_clEnqueueNDRangeKernel(mfl_ocl_queue, mfl_ocl_k_group_norm_silu, 1, NULL, &gn_global, &gn_local, 0, NULL, (mfl_prof_enabled ? &ev : NULL));
    p_clFinish(mfl_ocl_queue);
    mfl_prof_record("group_norm_silu", ev);
    p_clReleaseMemObject(d_in); p_clReleaseMemObject(d_w); p_clReleaseMemObject(d_b);
    mfl_dev_set(d_out, outb, in_sz);
}

/* GPU layer_norm batched */
static void mfl_layer_norm_batch_gpu(int64_t ob, int64_t ib, int64_t w, int64_t b,
                                     int64_t seq, int64_t channels) {
    size_t sz = seq * channels * 4;
    cl_mem d_in = mfl_dev_take(ib, sz);
    if (!d_in) {
        d_in = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, sz, NULL, NULL);
        p_clEnqueueWriteBuffer(mfl_ocl_queue, d_in, CL_TRUE, 0, sz, (void*)(intptr_t)ib, 0, NULL, NULL);
    }
    cl_mem d_w = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, channels * 4, NULL, NULL);
    cl_mem d_b = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, channels * 4, NULL, NULL);
    cl_mem d_out = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_WRITE, sz, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_w, CL_TRUE, 0, channels * 4, (void*)(intptr_t)w, 0, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_b, CL_TRUE, 0, channels * 4, (void*)(intptr_t)b, 0, NULL, NULL);
    int32_t ch = (int32_t)channels;
    p_clSetKernelArg(mfl_ocl_k_layer_norm, 0, sizeof(cl_mem), &d_in);
    p_clSetKernelArg(mfl_ocl_k_layer_norm, 1, sizeof(cl_mem), &d_out);
    p_clSetKernelArg(mfl_ocl_k_layer_norm, 2, sizeof(cl_mem), &d_w);
    p_clSetKernelArg(mfl_ocl_k_layer_norm, 3, sizeof(cl_mem), &d_b);
    p_clSetKernelArg(mfl_ocl_k_layer_norm, 4, sizeof(int), &ch);
    size_t global = (size_t)seq;
    cl_event ev = NULL;
    p_clEnqueueNDRangeKernel(mfl_ocl_queue, mfl_ocl_k_layer_norm, 1, NULL, &global, NULL, 0, NULL, (mfl_prof_enabled ? &ev : NULL));
    p_clFinish(mfl_ocl_queue);
    mfl_prof_record("layer_norm", ev);
    p_clReleaseMemObject(d_in); p_clReleaseMemObject(d_w); p_clReleaseMemObject(d_b);
    mfl_dev_set(d_out, ob, sz);
}

/* GPU geglu */
static void mfl_geglu_gpu(int64_t ob, int64_t ib, int64_t inner, int64_t seq) {
    size_t in_sz = seq * inner * 2 * 4;
    size_t out_sz = seq * inner * 4;
    cl_mem d_in = mfl_dev_take(ib, in_sz);
    if (!d_in) {
        d_in = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, in_sz, NULL, NULL);
        p_clEnqueueWriteBuffer(mfl_ocl_queue, d_in, CL_TRUE, 0, in_sz, (void*)(intptr_t)ib, 0, NULL, NULL);
    }
    cl_mem d_out = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_WRITE, out_sz, NULL, NULL);
    int32_t inn = (int32_t)inner;
    p_clSetKernelArg(mfl_ocl_k_geglu, 0, sizeof(cl_mem), &d_in);
    p_clSetKernelArg(mfl_ocl_k_geglu, 1, sizeof(cl_mem), &d_out);
    p_clSetKernelArg(mfl_ocl_k_geglu, 2, sizeof(int), &inn);
    size_t global = (size_t)(seq * inner);
    cl_event ev = NULL;
    p_clEnqueueNDRangeKernel(mfl_ocl_queue, mfl_ocl_k_geglu, 1, NULL, &global, NULL, 0, NULL, (mfl_prof_enabled ? &ev : NULL));
    p_clFinish(mfl_ocl_queue);
    mfl_prof_record("geglu", ev);
    p_clReleaseMemObject(d_in);
    mfl_dev_set(d_out, ob, out_sz);
}

/* GPU axpy: y[i] += s * x[i] */
static void mfl_axpy_gpu(int64_t yb, float s, int64_t xb, int64_t n) {
    size_t sz = n * 4;
    cl_mem d_y = mfl_dev_take(yb, sz);
    if (!d_y) {
        d_y = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_WRITE, sz, NULL, NULL);
        p_clEnqueueWriteBuffer(mfl_ocl_queue, d_y, CL_TRUE, 0, sz, (void*)(intptr_t)yb, 0, NULL, NULL);
    }
    cl_mem d_x = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, sz, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_x, CL_TRUE, 0, sz, (void*)(intptr_t)xb, 0, NULL, NULL);
    int32_t nn = (int32_t)n;
    p_clSetKernelArg(mfl_ocl_k_axpy, 0, sizeof(cl_mem), &d_y);
    p_clSetKernelArg(mfl_ocl_k_axpy, 1, sizeof(cl_mem), &d_x);
    p_clSetKernelArg(mfl_ocl_k_axpy, 2, sizeof(float), &s);
    p_clSetKernelArg(mfl_ocl_k_axpy, 3, sizeof(int), &nn);
    size_t global = (size_t)n;
    cl_event ev = NULL;
    p_clEnqueueNDRangeKernel(mfl_ocl_queue, mfl_ocl_k_axpy, 1, NULL, &global, NULL, 0, NULL, (mfl_prof_enabled ? &ev : NULL));
    p_clFinish(mfl_ocl_queue);
    mfl_prof_record("axpy", ev);
    p_clReleaseMemObject(d_x);
    mfl_dev_set(d_y, yb, sz);
}

/* GPU attention — fused flash-attention-lite kernel */
static void mfl_attention_gpu(int64_t qb, int64_t kb, int64_t vb, int64_t ob,
                              int64_t seq, int64_t ctx_seq, int64_t channels, int64_t heads, double scale) {
    size_t q_sz = seq * channels * 4;
    size_t k_sz = ctx_seq * channels * 4;
    size_t v_sz = ctx_seq * channels * 4;
    size_t out_sz = seq * channels * 4;
    /* q might be device-resident (from previous matmul) */
    cl_mem d_q = mfl_dev_take(qb, q_sz);
    if (!d_q) {
        d_q = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, q_sz, NULL, NULL);
        p_clEnqueueWriteBuffer(mfl_ocl_queue, d_q, CL_TRUE, 0, q_sz, (void*)(intptr_t)qb, 0, NULL, NULL);
    }
    cl_mem d_k = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, k_sz, NULL, NULL);
    cl_mem d_v = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, v_sz, NULL, NULL);
    cl_mem d_out = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_WRITE, out_sz, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_k, CL_TRUE, 0, k_sz, (void*)(intptr_t)kb, 0, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_v, CL_TRUE, 0, v_sz, (void*)(intptr_t)vb, 0, NULL, NULL);
    int32_t cs = (int32_t)ctx_seq, ch = (int32_t)channels, hd = (int32_t)heads;
    float scale_f = (float)scale;
    p_clSetKernelArg(mfl_ocl_k_attention, 0, sizeof(cl_mem), &d_q);
    p_clSetKernelArg(mfl_ocl_k_attention, 1, sizeof(cl_mem), &d_k);
    p_clSetKernelArg(mfl_ocl_k_attention, 2, sizeof(cl_mem), &d_v);
    p_clSetKernelArg(mfl_ocl_k_attention, 3, sizeof(cl_mem), &d_out);
    p_clSetKernelArg(mfl_ocl_k_attention, 4, sizeof(int), &cs);
    p_clSetKernelArg(mfl_ocl_k_attention, 5, sizeof(int), &ch);
    p_clSetKernelArg(mfl_ocl_k_attention, 6, sizeof(int), &hd);
    p_clSetKernelArg(mfl_ocl_k_attention, 7, sizeof(float), &scale_f);
    size_t global[2] = {(size_t)seq, (size_t)heads};
    cl_event ev = NULL;
    p_clEnqueueNDRangeKernel(mfl_ocl_queue, mfl_ocl_k_attention, 2, NULL, global, NULL, 0, NULL, (mfl_prof_enabled ? &ev : NULL));
    p_clFinish(mfl_ocl_queue);
    mfl_prof_record("attention", ev);
    p_clReleaseMemObject(d_q); p_clReleaseMemObject(d_k); p_clReleaseMemObject(d_v);
    mfl_dev_set(d_out, ob, out_sz);
}

/* GPU causal attention — same as attention_gpu but uses the causal kernel */
static void mfl_attention_causal_gpu(int64_t qb, int64_t kb, int64_t vb, int64_t ob,
                                     int64_t seq, int64_t ctx_seq, int64_t channels, int64_t heads, double scale) {
    size_t q_sz = seq * channels * 4;
    size_t k_sz = ctx_seq * channels * 4;
    size_t v_sz = ctx_seq * channels * 4;
    size_t out_sz = seq * channels * 4;
    cl_mem d_q = mfl_dev_take(qb, q_sz);
    if (!d_q) {
        d_q = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, q_sz, NULL, NULL);
        p_clEnqueueWriteBuffer(mfl_ocl_queue, d_q, CL_TRUE, 0, q_sz, (void*)(intptr_t)qb, 0, NULL, NULL);
    }
    cl_mem d_k = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, k_sz, NULL, NULL);
    cl_mem d_v = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_ONLY, v_sz, NULL, NULL);
    cl_mem d_out = p_clCreateBuffer(mfl_ocl_ctx, CL_MEM_READ_WRITE, out_sz, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_k, CL_TRUE, 0, k_sz, (void*)(intptr_t)kb, 0, NULL, NULL);
    p_clEnqueueWriteBuffer(mfl_ocl_queue, d_v, CL_TRUE, 0, v_sz, (void*)(intptr_t)vb, 0, NULL, NULL);
    int32_t cs = (int32_t)ctx_seq, ch = (int32_t)channels, hd = (int32_t)heads;
    float scale_f = (float)scale;
    p_clSetKernelArg(mfl_ocl_k_attention_causal, 0, sizeof(cl_mem), &d_q);
    p_clSetKernelArg(mfl_ocl_k_attention_causal, 1, sizeof(cl_mem), &d_k);
    p_clSetKernelArg(mfl_ocl_k_attention_causal, 2, sizeof(cl_mem), &d_v);
    p_clSetKernelArg(mfl_ocl_k_attention_causal, 3, sizeof(cl_mem), &d_out);
    p_clSetKernelArg(mfl_ocl_k_attention_causal, 4, sizeof(int), &cs);
    p_clSetKernelArg(mfl_ocl_k_attention_causal, 5, sizeof(int), &ch);
    p_clSetKernelArg(mfl_ocl_k_attention_causal, 6, sizeof(int), &hd);
    p_clSetKernelArg(mfl_ocl_k_attention_causal, 7, sizeof(float), &scale_f);
    size_t global[2] = {(size_t)seq, (size_t)heads};
    cl_event ev = NULL;
    p_clEnqueueNDRangeKernel(mfl_ocl_queue, mfl_ocl_k_attention_causal, 2, NULL, global, NULL, 0, NULL, (mfl_prof_enabled ? &ev : NULL));
    p_clFinish(mfl_ocl_queue);
    mfl_prof_record("attention_causal", ev);
    p_clReleaseMemObject(d_q); p_clReleaseMemObject(d_k); p_clReleaseMemObject(d_v);
    mfl_dev_set(d_out, ob, out_sz);
}
#endif /* _WIN32 || __linux__ */

/* Dispatch wrappers — GPU if available, CPU fallback otherwise */
static int mfl_ocl_init_wrapper(void) {
#if defined(_WIN32) || defined(__linux__)
    if (getenv("MFL_NO_GPU")) { fprintf(stderr, "ocl: GPU disabled (MFL_NO_GPU set)\n"); return 0; }
    return mfl_ocl_init();
#else
    return 0;
#endif
}
static void mfl_conv2d_f32(int64_t outb, int64_t inb, int64_t w, int64_t b,
                           int64_t c_in, int64_t c_out, int64_t h, int64_t w_dim,
                           int64_t kh, int64_t kw, int64_t pad, int64_t stride) {
#if defined(_WIN32) || defined(__linux__)
    if (mfl_ocl_ready && !getenv("MFL_NO_CONV2D_GPU")) { mfl_conv2d_gpu(outb, inb, w, b, c_in, c_out, h, w_dim, kh, kw, pad, stride); return; }
#endif
    float* out = (float*)(intptr_t)outb;
    const float* in_buf = (const float*)(intptr_t)inb;
    const float* wt = (const float*)(intptr_t)w;
    const float* bias = b ? (const float*)(intptr_t)b : NULL;
    int64_t h_out = (h + 2*pad - kh) / stride + 1;
    int64_t w_out = (w_dim + 2*pad - kw) / stride + 1;
    int64_t ksz = kh * kw;
    for (int64_t co = 0; co < c_out; co++) {
        const float* wco = wt + co * c_in * ksz;
        float bv = bias ? bias[co] : 0.0f;
        for (int64_t y = 0; y < h_out; y++) {
            for (int64_t x = 0; x < w_out; x++) {
                float acc = bv;
                for (int64_t ci = 0; ci < c_in; ci++) {
                    const float* wci = wco + ci * ksz;
                    for (int64_t ky = 0; ky < kh; ky++) {
                        int64_t iy = y * stride + ky - pad;
                        if (iy < 0 || iy >= h) continue;
                        for (int64_t kx = 0; kx < kw; kx++) {
                            int64_t ix = x * stride + kx - pad;
                            if (ix < 0 || ix >= w_dim) continue;
                            acc += in_buf[ci * h * w_dim + iy * w_dim + ix] * wci[ky * kw + kx];
                        }
                    }
                }
                out[co * h_out * w_out + y * w_out + x] = acc;
            }
        }
    }
}
static void mfl_add_vec_spatial_f32(int64_t ob, int64_t vb, int64_t channels, int64_t hw) {
#if defined(_WIN32) || defined(__linux__)
    if (mfl_ocl_ready) { mfl_add_vec_spatial_gpu(ob, vb, channels, hw); return; }
#endif
    float* out = (float*)(intptr_t)ob;
    const float* vec = (const float*)(intptr_t)vb;
    for (int64_t c = 0; c < channels; c++) {
        float v = vec[c];
        float* optr = out + c * hw;
        for (int64_t i = 0; i < hw; i++) optr[i] += v;
    }
}
static void mfl_transpose_chw_f32(int64_t ob, int64_t ib, int64_t channels, int64_t h, int64_t w) {
#if defined(_WIN32) || defined(__linux__)
    if (mfl_ocl_ready) { mfl_transpose_chw_gpu(ob, ib, channels, h, w); return; }
#endif
    const float* in = (const float*)(intptr_t)ib;
    float* out = (float*)(intptr_t)ob;
    int64_t hw = h * w;
    for (int64_t c = 0; c < channels; c++)
        for (int64_t p = 0; p < hw; p++)
            out[p * channels + c] = in[c * hw + p];
}
static void mfl_transpose_add_chw_f32(int64_t ob, int64_t rb, int64_t ib, int64_t channels, int64_t h, int64_t w) {
#if defined(_WIN32) || defined(__linux__)
    if (mfl_ocl_ready) { mfl_transpose_add_chw_gpu(ob, rb, ib, channels, h, w); return; }
#endif
    const float* res = (const float*)(intptr_t)rb;
    const float* in = (const float*)(intptr_t)ib;
    float* out = (float*)(intptr_t)ob;
    int64_t hw = h * w;
    for (int64_t c = 0; c < channels; c++)
        for (int64_t p = 0; p < hw; p++) {
            int64_t ci = c * hw + p;
            out[ci] = res[ci] + in[p * channels + c];
        }
}
static void mfl_geglu_f32(int64_t ob, int64_t ib, int64_t inner, int64_t seq) {
    float* out = (float*)(intptr_t)ob;
    const float* in = (const float*)(intptr_t)ib;
    int64_t inner2 = inner * 2;
    const float gelu_coeff = 0.7978845608f;
    for (int64_t i = 0; i < seq; i++) {
        for (int64_t j = 0; j < inner; j++) {
            float xv = in[i * inner2 + j];
            float gv = in[i * inner2 + inner + j];
            float iv = gelu_coeff * (gv + 0.044715f * gv * gv * gv);
            float th = (iv < -20.0f) ? -1.0f : (iv > 20.0f) ? 1.0f : tanhf(iv);
            out[i * inner + j] = xv * 0.5f * gv * (1.0f + th);
        }
    }
}
static void mfl_concat_chw_f32(int64_t ob, int64_t ab, int64_t bb, int64_t a_ch, int64_t b_ch, int64_t hw) {
    float* out = (float*)(intptr_t)ob;
    const float* a = (const float*)(intptr_t)ab;
    const float* b = (const float*)(intptr_t)bb;
    for (int64_t c = 0; c < a_ch; c++)
        for (int64_t p = 0; p < hw; p++)
            out[c * hw + p] = a[c * hw + p];
    for (int64_t c = 0; c < b_ch; c++)
        for (int64_t p = 0; p < hw; p++)
            out[(a_ch + c) * hw + p] = b[c * hw + p];
}
static void mfl_matmul_f32(int64_t ob, int64_t xb, int64_t w, int64_t b, int64_t n_in, int64_t n_out, int64_t batch) {
#if defined(_WIN32) || defined(__linux__)
    if (mfl_ocl_ready) { mfl_matmul_gpu(ob, xb, w, b, n_in, n_out, batch); return; }
#endif
    float* out = (float*)(intptr_t)ob;
    const float* x = (const float*)(intptr_t)xb;
    const float* wt = (const float*)(intptr_t)w;
    const float* bias = b ? (const float*)(intptr_t)b : NULL;
    for (int64_t o = 0; o < n_out; o++) {
        const float* wrow = wt + o * n_in;
        float bv = bias ? bias[o] : 0.0f;
        for (int64_t bi = 0; bi < batch; bi++) {
            const float* xrow = x + bi * n_in;
            float acc = bv;
            for (int64_t k = 0; k < n_in; k++) acc += xrow[k] * wrow[k];
            out[bi * n_out + o] = acc;
        }
    }
}

/* ---- gemm_f32: multithreaded, cache-blocked fp32 GEMM (MTLM trainer) ----
   C[m×n] (+)= op(A)[m×k] @ op(B)[k×n], row-major. ta=1 -> A stored [k×m] (used
   transposed); tb=1 -> B stored [n×k]. accumulate=1 adds into C, else overwrites.
   No aliasing between C and A/B (undefined otherwise). Pure C, no external BLAS:
   Goto/BLIS-style MC/KC/NC blocking + a 4×8 register-tiled micro-kernel, with an
   AVX2/FMA path (target-attributed, runtime __builtin_cpu_supports dispatch) and
   a portable scalar fallback the compiler auto-vectorizes. Panels of A and B
   are packed so the inner loop is contiguous regardless of ta/tb. Multithreaded
   via a persistent pthread pool splitting the M dimension across MFL_GEMM_THREADS
   (env, default = online CPUs, cap 64); small problems (m*n*k < 64k) run
   single-threaded. fp32 accumulation — results match a naive reference within
   1e-4 relative (accumulation order differs). Note:
   matmul_f32(out,x,w,0,n_in,n_out,batch) == gemm_f32(out,x,w,batch,n_out,n_in,0,1,0).
   TODO(gemm-gpu): when mfl_ocl_ready, a fused upload+kernel could win for large
   training batches, but matmul_f32's per-call upload is slower for repeated
   training steps — keep the CPU path for now. */
#if !defined(__wasm__)
#define GEMM_MR 4
#define GEMM_NR 8
#define GEMM_MC 128
#define GEMM_KC 256
#define GEMM_NC 1024
#if defined(__x86_64__) || defined(__i386__)
#include <immintrin.h>
#endif
/* op(A)[i][p]: ta=0 A is [m,k] row-major; ta=1 A is [k,m] row-major (transposed). */
static inline float mfl_gemm_a(const float* A, int i, int p, int k, int m, int ta) {
    (void)m;
    return ta ? A[(long)p * m + i] : A[(long)i * k + p];
}
/* op(B)[p][j]: tb=0 B is [k,n] row-major; tb=1 B is [n,k] row-major (transposed). */
static inline float mfl_gemm_b(const float* B, int p, int j, int n, int k, int tb) {
    (void)k;
    return tb ? B[(long)j * k + p] : B[(long)p * n + j];
}
/* Pack a [kc x nc] panel of op(B) (rows p0.., cols j0..) into Bpack, row-major
   with stride GEMM_NC. Columns [nc,GEMM_NC) are zeroed so the micro-kernel's
   8-wide loads stay in bounds for the last NR sub-block. p0+q<k and j0+c<n hold
   by construction (kc/nc are clamped), so no per-element bounds check. */
static void mfl_gemm_packB(float* Bpack, const float* B, int p0, int j0,
                           int kc, int nc, int n, int k, int tb) {
    memset(Bpack, 0, (size_t)kc * GEMM_NC * sizeof(float));
    for (int q = 0; q < kc; q++) {
        float* row = Bpack + (size_t)q * GEMM_NC;
        for (int c = 0; c < nc; c++)
            row[c] = mfl_gemm_b(B, p0 + q, j0 + c, n, k, tb);
    }
}
/* 4×8 register-tiled micro-kernel: C[i:i+4, j:j+8] (+)= A[4×kc] @ B[kc×8].
   A has stride GEMM_KC (panel rows); B has stride ldb (panel = GEMM_NC). Rows
   beyond m_rem are zero-padded by the caller, so they contribute nothing; only
   m_rem × n_rem are written back. */
#if defined(__x86_64__) || defined(__i386__)
__attribute__((target("avx2,fma")))
static void mfl_gemm_micro_avx(const float* A, const float* B, int ldb, int klen,
                               float* C, int ldc, int m_rem, int n_rem, int do_add) {
    __m256 a0 = _mm256_setzero_ps(), a1 = a0, a2 = a0, a3 = a0;
    for (int p = 0; p < klen; p++) {
        __m256 b = _mm256_loadu_ps(B + (size_t)p * ldb);
        a0 = _mm256_fmadd_ps(_mm256_set1_ps(A[(size_t)0 * GEMM_KC + p]), b, a0);
        a1 = _mm256_fmadd_ps(_mm256_set1_ps(A[(size_t)1 * GEMM_KC + p]), b, a1);
        a2 = _mm256_fmadd_ps(_mm256_set1_ps(A[(size_t)2 * GEMM_KC + p]), b, a2);
        a3 = _mm256_fmadd_ps(_mm256_set1_ps(A[(size_t)3 * GEMM_KC + p]), b, a3);
    }
    float tmp[32] __attribute__((aligned(64)));
    _mm256_store_ps(tmp, a0);
    _mm256_store_ps(tmp + 8, a1);
    _mm256_store_ps(tmp + 16, a2);
    _mm256_store_ps(tmp + 24, a3);
    for (int r = 0; r < m_rem; r++) {
        float* Cr = C + (size_t)r * ldc;
        const float* tr = tmp + r * 8;
        for (int c = 0; c < n_rem; c++)
            Cr[c] = do_add ? (Cr[c] + tr[c]) : tr[c];
    }
}
#endif
/* Portable scalar micro-kernel — the compiler auto-vectorizes (SSE2/NEON) at -O2. */
static void mfl_gemm_micro_scalar(const float* A, const float* B, int ldb, int klen,
                                  float* C, int ldc, int m_rem, int n_rem, int do_add) {
    float acc[4][8];
    for (int r = 0; r < 4; r++)
        for (int c = 0; c < 8; c++) acc[r][c] = 0.0f;
    for (int p = 0; p < klen; p++) {
        const float* Br = B + (size_t)p * ldb;
        for (int r = 0; r < 4; r++) {
            float a = A[(size_t)r * GEMM_KC + p];
            for (int c = 0; c < 8; c++) acc[r][c] += a * Br[c];
        }
    }
    for (int r = 0; r < m_rem; r++) {
        float* Cr = C + (size_t)r * ldc;
        for (int c = 0; c < n_rem; c++)
            Cr[c] = do_add ? (Cr[c] + acc[r][c]) : acc[r][c];
    }
}
static void mfl_gemm_micro(const float* A, const float* B, int ldb, int klen,
                           float* C, int ldc, int m_rem, int n_rem, int do_add) {
#if defined(__x86_64__) || defined(__i386__)
    if (__builtin_cpu_supports("avx2") && __builtin_cpu_supports("fma")) {
        mfl_gemm_micro_avx(A, B, ldb, klen, C, ldc, m_rem, n_rem, do_add);
        return;
    }
#endif
    mfl_gemm_micro_scalar(A, B, ldb, klen, C, ldc, m_rem, n_rem, do_add);
}
/* Process the M-row slab [i_lo,i_hi): pack A panels (MC×KC) and run micro-kernels
   against the shared packed B panel. Apack is a caller-owned MC×KC scratch. */
static void mfl_gemm_slab(const float* A, const float* B, float* C, int m, int n, int k,
                          int ta, int tb, const float* Bpack, int kc, int nc, int p0,
                          int j0, int do_add, int i_lo, int i_hi, float* Apack) {
    for (int i0 = i_lo; i0 < i_hi; i0 += GEMM_MC) {
        int mc = i_hi - i0;
        if (mc > GEMM_MC) mc = GEMM_MC;
        for (int r = 0; r < GEMM_MC; r++) {
            float* row = Apack + (size_t)r * GEMM_KC;
            if (r < mc)
                for (int q = 0; q < kc; q++) row[q] = mfl_gemm_a(A, i0 + r, p0 + q, k, m, ta);
            else
                for (int q = 0; q < kc; q++) row[q] = 0.0f;
        }
        for (int ir = 0; ir < mc; ir += GEMM_MR) {
            int m_rem = mc - ir;
            if (m_rem > GEMM_MR) m_rem = GEMM_MR;
            const float* Ap = Apack + (size_t)ir * GEMM_KC;
            for (int jb = 0; jb < nc; jb += GEMM_NR) {
                int n_rem = nc - jb;
                if (n_rem > GEMM_NR) n_rem = GEMM_NR;
                mfl_gemm_micro(Ap, Bpack + jb, GEMM_NC, kc,
                               C + (size_t)(i0 + ir) * n + (j0 + jb), n,
                               m_rem, n_rem, do_add);
            }
        }
    }
}
/* Persistent pthread pool: workers wait on a generation bump, grab M-slabs via an
   atomic cursor, and signal completion. Created once (pthread_once), reused across
   calls so a training loop doesn't pay per-call thread-creation cost. */
typedef struct {
    pthread_mutex_t mu;
    pthread_cond_t cv, done_cv;
    int T, gen, done_count;
    pthread_t* threads;
    float** Apacks;     /* per-worker MC×KC scratch */
    float* Bpack;       /* shared KC×NC packed-B scratch (written by main only) */
    /* current block params (set by main under mu before bumping gen) */
    const float *A, *B;
    float* C;
    int m, n, k, ta, tb, kc, nc, p0, j0, do_add;
    long next_i;        /* atomic M cursor */
} mfl_gemm_pool_t;
static mfl_gemm_pool_t mfl_gemm_pool;
static pthread_once_t mfl_gemm_once = PTHREAD_ONCE_INIT;
static int mfl_gemm_want_T = 0;
static int mfl_gemm_num_threads(void) {
    const char* e = getenv("MFL_GEMM_THREADS");
    if (e && *e) { int v = atoi(e); if (v > 0) return v > 64 ? 64 : v; }
#ifdef _WIN32
    SYSTEM_INFO si; GetSystemInfo(&si); long nc = si.dwNumberOfProcessors;
#else
    long nc = sysconf(_SC_NPROCESSORS_ONLN);
#endif
    if (nc < 1) nc = 1;
    if (nc > 64) nc = 64;
    return (int)nc;
}
static void* mfl_gemm_worker(void* arg) {
    int tid = (int)(intptr_t)arg;
    int gen = 0;
    for (;;) {
        pthread_mutex_lock(&mfl_gemm_pool.mu);
        while (mfl_gemm_pool.gen == gen)
            pthread_cond_wait(&mfl_gemm_pool.cv, &mfl_gemm_pool.mu);
        gen = mfl_gemm_pool.gen;
        pthread_mutex_unlock(&mfl_gemm_pool.mu);
        if (gen < 0) break;   /* shutdown */
        for (;;) {
            long i = __atomic_fetch_add(&mfl_gemm_pool.next_i, GEMM_MC, __ATOMIC_RELAXED);
            if (i >= mfl_gemm_pool.m) break;
            long hi = i + GEMM_MC;
            if (hi > mfl_gemm_pool.m) hi = mfl_gemm_pool.m;
            mfl_gemm_slab(mfl_gemm_pool.A, mfl_gemm_pool.B, mfl_gemm_pool.C,
                          mfl_gemm_pool.m, mfl_gemm_pool.n, mfl_gemm_pool.k,
                          mfl_gemm_pool.ta, mfl_gemm_pool.tb, mfl_gemm_pool.Bpack,
                          mfl_gemm_pool.kc, mfl_gemm_pool.nc, mfl_gemm_pool.p0,
                          mfl_gemm_pool.j0, mfl_gemm_pool.do_add, (int)i, (int)hi,
                          mfl_gemm_pool.Apacks[tid]);
        }
        pthread_mutex_lock(&mfl_gemm_pool.mu);
        if (++mfl_gemm_pool.done_count == mfl_gemm_pool.T)
            pthread_cond_signal(&mfl_gemm_pool.done_cv);
        pthread_mutex_unlock(&mfl_gemm_pool.mu);
    }
    return NULL;
}
static void mfl_gemm_once_init(void) {
    int T = mfl_gemm_want_T;
    if (T < 1) T = 1;
    if (T > 64) T = 64;
    pthread_mutex_init(&mfl_gemm_pool.mu, NULL);
    pthread_cond_init(&mfl_gemm_pool.cv, NULL);
    pthread_cond_init(&mfl_gemm_pool.done_cv, NULL);
    mfl_gemm_pool.T = T;
    mfl_gemm_pool.gen = 0;
    mfl_gemm_pool.done_count = 0;
    mfl_gemm_pool.threads = (pthread_t*)malloc(sizeof(pthread_t) * T);
    mfl_gemm_pool.Apacks = (float**)malloc(sizeof(float*) * T);
    mfl_gemm_pool.Bpack = (float*)malloc(sizeof(float) * GEMM_KC * GEMM_NC);
    for (int t = 0; t < T; t++) {
        mfl_gemm_pool.Apacks[t] = (float*)malloc(sizeof(float) * GEMM_MC * GEMM_KC);
        pthread_create(&mfl_gemm_pool.threads[t], NULL, mfl_gemm_worker, (void*)(intptr_t)t);
    }
}
/* Dispatch one (j0,p0) block to the pool: main packs B, workers split the M slabs. */
static void mfl_gemm_dispatch(const float* A, const float* B, float* C, int m, int n, int k,
                              int ta, int tb, int kc, int nc, int p0, int j0, int do_add) {
    pthread_mutex_lock(&mfl_gemm_pool.mu);
    mfl_gemm_pool.A = A; mfl_gemm_pool.B = B; mfl_gemm_pool.C = C;
    mfl_gemm_pool.m = m; mfl_gemm_pool.n = n; mfl_gemm_pool.k = k;
    mfl_gemm_pool.ta = ta; mfl_gemm_pool.tb = tb;
    mfl_gemm_pool.kc = kc; mfl_gemm_pool.nc = nc; mfl_gemm_pool.p0 = p0;
    mfl_gemm_pool.j0 = j0; mfl_gemm_pool.do_add = do_add;
    __atomic_store_n(&mfl_gemm_pool.next_i, 0, __ATOMIC_RELAXED);
    mfl_gemm_pool.done_count = 0;
    mfl_gemm_pool.gen++;
    pthread_cond_broadcast(&mfl_gemm_pool.cv);
    while (mfl_gemm_pool.done_count < mfl_gemm_pool.T)
        pthread_cond_wait(&mfl_gemm_pool.done_cv, &mfl_gemm_pool.mu);
    pthread_mutex_unlock(&mfl_gemm_pool.mu);
}
static void mfl_gemm_f32(int64_t cb, int64_t ab, int64_t bb, int64_t m64, int64_t n64,
                         int64_t k64, int64_t ta64, int64_t tb64, int64_t acc64) {
    int m = (int)m64, n = (int)n64, k = (int)k64;
    int ta = (int)ta64, tb = (int)tb64, accumulate = (int)acc64;
    float* C = (float*)(intptr_t)cb;
    const float* A = (const float*)(intptr_t)ab;
    const float* B = (const float*)(intptr_t)bb;
    if (m <= 0 || n <= 0 || k <= 0) return;   /* empty dims are no-ops */
    int use_threads = ((int64_t)m * n * k >= 65536);
    if (use_threads) {
        mfl_gemm_want_T = mfl_gemm_num_threads();
        if (mfl_gemm_want_T > 1) {
            pthread_once(&mfl_gemm_once, mfl_gemm_once_init);
            for (int j0 = 0; j0 < n; j0 += GEMM_NC) {
                int nc = n - j0; if (nc > GEMM_NC) nc = GEMM_NC;
                for (int p0 = 0; p0 < k; p0 += GEMM_KC) {
                    int kc = k - p0; if (kc > GEMM_KC) kc = GEMM_KC;
                    int do_add = (p0 > 0) || accumulate;
                    mfl_gemm_packB(mfl_gemm_pool.Bpack, B, p0, j0, kc, nc, n, k, tb);
                    mfl_gemm_dispatch(A, B, C, m, n, k, ta, tb, kc, nc, p0, j0, do_add);
                }
            }
            return;
        }
    }
    /* single-threaded path (small problem or 1 CPU): local scratch buffers */
    float* Bpack = (float*)malloc(sizeof(float) * GEMM_KC * GEMM_NC);
    float* Apack = (float*)malloc(sizeof(float) * GEMM_MC * GEMM_KC);
    for (int j0 = 0; j0 < n; j0 += GEMM_NC) {
        int nc = n - j0; if (nc > GEMM_NC) nc = GEMM_NC;
        for (int p0 = 0; p0 < k; p0 += GEMM_KC) {
            int kc = k - p0; if (kc > GEMM_KC) kc = GEMM_KC;
            int do_add = (p0 > 0) || accumulate;
            mfl_gemm_packB(Bpack, B, p0, j0, kc, nc, n, k, tb);
            mfl_gemm_slab(A, B, C, m, n, k, ta, tb, Bpack, kc, nc, p0, j0, do_add,
                          0, m, Apack);
        }
    }
    free(Bpack);
    free(Apack);
}
#endif

/* ---- MTLM attention + elementwise kernels: multithreaded C builtins ----
   Companion to gemm_f32 for the MTLM trainer: causal multi-head attention
   (forward/backward, GQA-aware), RMSNorm (fwd/bwd), fused SiLU*MUL (fwd/bwd),
   and softmax+cross-entropy. All take raw f32 buffer pointers + ints, row-major,
   bt = B*T rows. Multithreaded via a persistent pthread pool (the same pattern as
   the gemm pool, a separate generic instance) across rows / (b,head) /
   (b,kv_head) groups, reusing MFL_GEMM_THREADS. Small problems run
   single-threaded. fp32 accumulation (the softmax+xent reduction uses double
   intermediates to match the MFL reference's loss to 1e-6). Mirrors the scalar
   loops in mtlm src/model.src (m_attn_fwd_chunk / m_attn_back_chunk / m_rmsnorm /
   m_rmsnorm_back2 / m_forward) in operation order. */
#if !defined(__wasm__)
/* Generic persistent task pool: dispatches a [0,ntasks) range to N threads, each
   stealing gran-sized slabs and calling fn(ctx, tid, lo, hi). Created once
   (pthread_once), reused across calls. Separate from the gemm pool (which is
   specialized for GEMM's packed-panel dispatch) but the same pattern. */
typedef void (*mfl_task_fn)(void* ctx, int tid, int lo, int hi);
typedef struct {
    pthread_mutex_t mu;
    pthread_cond_t cv, done_cv;
    int nthreads, gen, done_count;
    pthread_t* threads;
    mfl_task_fn fn;
    void* ctx;
    int ntasks, gran;
    long next;
} mfl_pool_t;
static mfl_pool_t mfl_pool;
static pthread_once_t mfl_pool_once = PTHREAD_ONCE_INIT;
static int mfl_pool_want_T = 0;
static void* mfl_pool_worker(void* arg) {
    int tid = (int)(intptr_t)arg;
    int gen = 0;
    for (;;) {
        pthread_mutex_lock(&mfl_pool.mu);
        while (mfl_pool.gen == gen)
            pthread_cond_wait(&mfl_pool.cv, &mfl_pool.mu);
        gen = mfl_pool.gen;
        pthread_mutex_unlock(&mfl_pool.mu);
        if (gen < 0) break;   /* shutdown */
        for (;;) {
            long i = __atomic_fetch_add(&mfl_pool.next, mfl_pool.gran, __ATOMIC_RELAXED);
            if (i >= mfl_pool.ntasks) break;
            long hi = i + mfl_pool.gran;
            if (hi > mfl_pool.ntasks) hi = mfl_pool.ntasks;
            mfl_pool.fn(mfl_pool.ctx, tid, (int)i, (int)hi);
        }
        pthread_mutex_lock(&mfl_pool.mu);
        if (++mfl_pool.done_count == mfl_pool.nthreads)
            pthread_cond_signal(&mfl_pool.done_cv);
        pthread_mutex_unlock(&mfl_pool.mu);
    }
    return NULL;
}
static void mfl_pool_once_init(void) {
    int T = mfl_pool_want_T;
    if (T < 1) T = 1;
    if (T > 64) T = 64;
    pthread_mutex_init(&mfl_pool.mu, NULL);
    pthread_cond_init(&mfl_pool.cv, NULL);
    pthread_cond_init(&mfl_pool.done_cv, NULL);
    mfl_pool.nthreads = T;
    mfl_pool.gen = 0;
    mfl_pool.done_count = 0;
    mfl_pool.threads = (pthread_t*)malloc(sizeof(pthread_t) * T);
    for (int t = 0; t < T; t++)
        pthread_create(&mfl_pool.threads[t], NULL, mfl_pool_worker, (void*)(intptr_t)t);
}
/* Dispatch fn over [0,ntasks) in gran-sized slabs. Single-threaded when tiny
   (ntasks < 2*nthreads) or only 1 CPU. nthreads is captured at first use from
   MFL_GEMM_THREADS (via mfl_gemm_num_threads) and fixed for the pool's life. */
static void mfl_pool_run(mfl_task_fn fn, void* ctx, int ntasks, int gran) {
    if (ntasks <= 0) return;
    if (gran < 1) gran = 1;
    int T = mfl_gemm_num_threads();
    if (T <= 1 || ntasks < 2 * T) { fn(ctx, 0, 0, ntasks); return; }
    mfl_pool_want_T = T;
    pthread_once(&mfl_pool_once, mfl_pool_once_init);
    pthread_mutex_lock(&mfl_pool.mu);
    mfl_pool.fn = fn; mfl_pool.ctx = ctx;
    mfl_pool.ntasks = ntasks; mfl_pool.gran = gran;
    __atomic_store_n(&mfl_pool.next, 0, __ATOMIC_RELAXED);
    mfl_pool.done_count = 0;
    mfl_pool.gen++;
    pthread_cond_broadcast(&mfl_pool.cv);
    while (mfl_pool.done_count < mfl_pool.nthreads)
        pthread_cond_wait(&mfl_pool.done_cv, &mfl_pool.mu);
    pthread_mutex_unlock(&mfl_pool.mu);
}

/* ---- attn_causal_fwd_f32: q,k,v already RoPE'd. probs saved for backward.
   probs layout: probs[((b*heads+h)*T + t)*T + s], only s<=t written. scale =
   1/sqrt(head_size), head_size = dim/heads. GQA: head h uses kv head h/(heads/
   kv_heads). Parallel over (b,head) — writes to out (disjoint per head) and
   probs (disjoint per (b,head,t)); k/v are read-only, so no GQA race. */
typedef struct {
    const float *q, *k, *v;
    float *probs, *out;
    int T, dim, kv_dim, heads, hs, kvm;
    float inv;
} mfl_attn_fwd_ctx;
static void mfl_attn_fwd_task(void* p, int tid, int lo, int hi) {
    (void)tid;
    mfl_attn_fwd_ctx* c = (mfl_attn_fwd_ctx*)p;
    int T = c->T, hs = c->hs, kvm = c->kvm, dim = c->dim, kv_dim = c->kv_dim, heads = c->heads;
    float inv = c->inv;
    for (int idx = lo; idx < hi; idx++) {
        int b = idx / heads, h = idx - b * heads;
        int kr = (h / kvm) * hs;
        for (int t = 0; t < T; t++) {
            int sr = (b * heads + h) * T + t;
            int qr = (b * T + t) * dim + h * hs;
            float mx = -1e30f;
            for (int s = 0; s <= t; s++) {
                int kr2 = (b * T + s) * kv_dim + kr;
                float dot = 0.0f;
                for (int j = 0; j < hs; j++) dot += c->q[qr + j] * c->k[kr2 + j];
                dot *= inv;
                c->probs[(long)sr * T + s] = dot;
                if (dot > mx) mx = dot;
            }
            float sum = 0.0f;
            for (int s = 0; s <= t; s++) {
                float e = expf(c->probs[(long)sr * T + s] - mx);
                c->probs[(long)sr * T + s] = e;
                sum += e;
            }
            for (int s = 0; s <= t; s++) c->probs[(long)sr * T + s] /= sum;
            int orw = (b * T + t) * dim + h * hs;
            for (int j = 0; j < hs; j++) c->out[orw + j] = 0.0f;
            for (int s = 0; s <= t; s++) {
                int vr = (b * T + s) * kv_dim + kr;
                float a = c->probs[(long)sr * T + s];
                for (int j = 0; j < hs; j++) c->out[orw + j] += a * c->v[vr + j];
            }
        }
    }
}
static void mfl_attn_causal_fwd_f32(int64_t qb, int64_t kb, int64_t vb, int64_t pb,
        int64_t ob, int64_t B64, int64_t T64, int64_t dim64, int64_t kvdim64,
        int64_t heads64, int64_t kvh64) {
    mfl_attn_fwd_ctx c;
    c.q = (const float*)(intptr_t)qb; c.k = (const float*)(intptr_t)kb;
    c.v = (const float*)(intptr_t)vb; c.probs = (float*)(intptr_t)pb;
    c.out = (float*)(intptr_t)ob;
    c.T = (int)T64; c.dim = (int)dim64; c.kv_dim = (int)kvdim64;
    c.heads = (int)heads64; c.hs = c.dim / (int)heads64;
    c.kvm = c.heads / (int)kvh64; c.inv = 1.0f / sqrtf((float)c.hs);
    mfl_pool_run(mfl_attn_fwd_task, &c, (int)B64 * c.heads, 1);
}

/* ---- attn_causal_bwd_f32: ACCUMULATES into dq/dk/dv (caller zeroes). Same math
   as m_attn_back_chunk: d_raw[s] = d_out_t . v_s; d_score = p*(d_raw - sum(p*
   d_raw)); dq_t += scale*d_score*k_s; dk_s += scale*d_score*q_t; dv_s += p*d_out_t.
   Parallel over (b, kv_head) GROUPS so the kvm query heads sharing a kv row are
   handled by one thread — dk/dv writes are disjoint across groups (no GQA race).
   Each task mallocs T floats of scratch (d_raw/d_score, reused per t). */
typedef struct {
    const float *q, *k, *v, *probs, *d_out;
    float *dq, *dk, *dv;
    int T, dim, kv_dim, heads, kv_heads, hs, kvm;
    float inv;
} mfl_attn_bwd_ctx;
static void mfl_attn_bwd_task(void* p, int tid, int lo, int hi) {
    (void)tid;
    mfl_attn_bwd_ctx* c = (mfl_attn_bwd_ctx*)p;
    int T = c->T, hs = c->hs, kvm = c->kvm, dim = c->dim, kv_dim = c->kv_dim, kv_heads = c->kv_heads;
    float inv = c->inv;
    float* dsc = (float*)malloc(sizeof(float) * (size_t)T);
    for (int g = lo; g < hi; g++) {
        int b = g / kv_heads, kvh = g - b * kv_heads;
        int kr = kvh * hs;                 /* kv row offset for this kv head */
        for (int h = kvh * kvm; h < (kvh + 1) * kvm; h++) {
            for (int t = 0; t < T; t++) {
                int sr = (b * c->heads + h) * T + t;
                int orw = (b * T + t) * dim + h * hs;
                for (int s = 0; s <= t; s++) {
                    int vr = (b * T + s) * kv_dim + kr;
                    float a = c->probs[(long)sr * T + s];
                    float sm = 0.0f;
                    for (int j = 0; j < hs; j++) {
                        float dao_v = c->d_out[orw + j];
                        c->dv[vr + j] += a * dao_v;
                        sm += dao_v * c->v[vr + j];
                    }
                    dsc[s] = sm;
                }
                float psum = 0.0f;
                for (int s = 0; s <= t; s++) psum += c->probs[(long)sr * T + s] * dsc[s];
                for (int s = 0; s <= t; s++)
                    dsc[s] = c->probs[(long)sr * T + s] * (dsc[s] - psum);
                for (int s = 0; s <= t; s++) {
                    int kr2 = (b * T + s) * kv_dim + kr;
                    float ds = dsc[s] * inv;
                    for (int j = 0; j < hs; j++) {
                        c->dq[orw + j] += ds * c->k[kr2 + j];
                        c->dk[kr2 + j] += ds * c->q[orw + j];
                    }
                }
            }
        }
    }
    free(dsc);
}
static void mfl_attn_causal_bwd_f32(int64_t qb, int64_t kb, int64_t vb, int64_t pb,
        int64_t dob, int64_t dqb, int64_t dkb, int64_t dvb, int64_t B64, int64_t T64,
        int64_t dim64, int64_t kvdim64, int64_t heads64, int64_t kvh64) {
    mfl_attn_bwd_ctx c;
    c.q = (const float*)(intptr_t)qb; c.k = (const float*)(intptr_t)kb;
    c.v = (const float*)(intptr_t)vb; c.probs = (const float*)(intptr_t)pb;
    c.d_out = (const float*)(intptr_t)dob;
    c.dq = (float*)(intptr_t)dqb; c.dk = (float*)(intptr_t)dkb; c.dv = (float*)(intptr_t)dvb;
    c.T = (int)T64; c.dim = (int)dim64; c.kv_dim = (int)kvdim64;
    c.heads = (int)heads64; c.kv_heads = (int)kvh64;
    c.hs = c.dim / c.heads; c.kvm = c.heads / c.kv_heads; c.inv = 1.0f / sqrtf((float)c.hs);
    mfl_pool_run(mfl_attn_bwd_task, &c, (int)B64 * c.kv_heads, 1);
}

/* ---- rmsnorm_fwd_f32: out = w * x * rsqrt(mean(x^2)+eps); normed = x*rsqrt.
   eps = 1e-5 (matches mtlm m_rmsnorm). Parallel over rows. */
typedef struct {
    float *out, *normed;
    const float *x, *w;
    int n;
    float eps;
} mfl_rmsn_ctx;
static void mfl_rmsn_fwd_task(void* p, int tid, int lo, int hi) {
    (void)tid;
    mfl_rmsn_ctx* c = (mfl_rmsn_ctx*)p;
    int n = c->n; float eps = c->eps;
    for (int r = lo; r < hi; r++) {
        const float* xr = c->x + (long)r * n;
        float* outr = c->out + (long)r * n;
        float* nr = c->normed + (long)r * n;
        float ss = 0.0f;
        for (int i = 0; i < n; i++) { float v = xr[i]; ss += v * v; }
        float rms = 1.0f / sqrtf(ss / (float)n + eps);
        for (int i = 0; i < n; i++) {
            float nv = xr[i] * rms;
            nr[i] = nv;
            outr[i] = c->w[i] * nv;
        }
    }
}
static void mfl_rmsnorm_fwd_f32(int64_t ob, int64_t xb, int64_t wb, int64_t nb,
        int64_t n64, int64_t rows64, double eps) {
    mfl_rmsn_ctx c;
    c.out = (float*)(intptr_t)ob; c.normed = (float*)(intptr_t)nb;
    c.x = (const float*)(intptr_t)xb; c.w = (const float*)(intptr_t)wb;
    c.n = (int)n64; c.eps = (float)eps;
    mfl_pool_run(mfl_rmsn_fwd_task, &c, (int)rows64, 16);
}
/* rmsnorm_bwd_f32: dx ACCUMULATES (caller may pre-fill with the residual grad),
   dw accumulates. dx += rms*(dout*w - normed*mean(dout*w*normed)); dw += dout*
   normed. Recomputes rms from x for stability. Parallel over rows. dx rows are
   disjoint per task (race-free). dw is a single [n] gradient shared across rows,
   so multi-threaded tasks accumulate into per-thread private [n] slabs (malloc'd
   here, zeroed), reduced into dw after; single-threaded writes dw directly. */
typedef struct {
    float *dx, *dw;
    const float *dout, *w, *x, *normed;
    int n, nthreads;
    float eps;
    float* dwslabs;   /* T*n private slabs (multi-threaded) or NULL (single) */
} mfl_rmsn_bwd_ctx;
static void mfl_rmsn_bwd_task(void* p, int tid, int lo, int hi) {
    mfl_rmsn_bwd_ctx* c = (mfl_rmsn_bwd_ctx*)p;
    int n = c->n; float eps = c->eps;
    float* dwloc = c->nthreads > 1 ? c->dwslabs + (long)tid * n : c->dw;
    for (int r = lo; r < hi; r++) {
        const float* xr = c->x + (long)r * n;
        const float* nr = c->normed + (long)r * n;
        const float* dr = c->dout + (long)r * n;
        float* dxr = c->dx + (long)r * n;
        for (int i = 0; i < n; i++) dwloc[i] += dr[i] * nr[i];
        float ss = 0.0f;
        for (int i = 0; i < n; i++) { float v = xr[i]; ss += v * v; }
        float rms = 1.0f / sqrtf(ss / (float)n + eps);
        float gm = 0.0f;
        for (int i = 0; i < n; i++) gm += dr[i] * c->w[i] * nr[i];
        gm /= (float)n;
        for (int i = 0; i < n; i++)
            dxr[i] += rms * (dr[i] * c->w[i] - gm * nr[i]);
    }
}
static void mfl_rmsnorm_bwd_f32(int64_t dxb, int64_t doutb, int64_t wb, int64_t xb,
        int64_t nb, int64_t dwb, int64_t n64, int64_t rows64, double eps) {
    mfl_rmsn_bwd_ctx c;
    c.dx = (float*)(intptr_t)dxb; c.dout = (const float*)(intptr_t)doutb;
    c.w = (const float*)(intptr_t)wb; c.x = (const float*)(intptr_t)xb;
    c.normed = (const float*)(intptr_t)nb; c.dw = (float*)(intptr_t)dwb;
    c.n = (int)n64; c.eps = (float)eps;
    int T = mfl_gemm_num_threads();
    int rows = (int)rows64, n = c.n;
    if (T <= 1 || rows < 2 * T) {
        c.nthreads = 1; c.dwslabs = NULL;
        mfl_rmsn_bwd_task(&c, 0, 0, rows);
        return;
    }
    c.nthreads = T;
    c.dwslabs = (float*)calloc((size_t)T * n, sizeof(float));
    mfl_pool_run(mfl_rmsn_bwd_task, &c, rows, 16);
    for (int t = 0; t < T; t++) {
        float* s = c.dwslabs + (long)t * n;
        for (int i = 0; i < n; i++) c.dw[i] += s[i];
    }
    free(c.dwslabs);
}

/* ---- silu_mul_f32: out = silu(h1)*h3. silu(x) = x/(1+exp(-x)). Parallel over
   1024-element chunks. */
typedef struct { float *out; const float *h1, *h3; int n; } mfl_silu_fwd_ctx;
static void mfl_silu_mul_fwd_task(void* p, int tid, int lo, int hi) {
    (void)tid;
    mfl_silu_fwd_ctx* c = (mfl_silu_fwd_ctx*)p;
    int n = c->n;
    for (int blk = lo; blk < hi; blk++) {
        int base = blk * 1024, end = base + 1024;
        if (end > n) end = n;
        for (int i = base; i < end; i++) {
            float x = c->h1[i];
            float s = x / (1.0f + expf(-x));
            c->out[i] = s * c->h3[i];
        }
    }
}
static void mfl_silu_mul_f32(int64_t ob, int64_t h1b, int64_t h3b, int64_t n64) {
    mfl_silu_fwd_ctx c;
    c.out = (float*)(intptr_t)ob; c.h1 = (const float*)(intptr_t)h1b; c.h3 = (const float*)(intptr_t)h3b;
    c.n = (int)n64;
    mfl_pool_run(mfl_silu_mul_fwd_task, &c, (c.n + 1023) / 1024, 1);
}
/* silu_mul_bwd_f32: writes (overwrites) dh1, dh3. dh1 = dout*h3*silu_grad(h1),
   dh3 = dout*silu(h1). silu_grad(x) = s + x*s*(1-s), s = silu(x). */
typedef struct { float *dh1, *dh3; const float *dout, *h1, *h3; int n; } mfl_silu_bwd_ctx;
static void mfl_silu_mul_bwd_task(void* p, int tid, int lo, int hi) {
    (void)tid;
    mfl_silu_bwd_ctx* c = (mfl_silu_bwd_ctx*)p;
    int n = c->n;
    for (int blk = lo; blk < hi; blk++) {
        int base = blk * 1024, end = base + 1024;
        if (end > n) end = n;
        for (int i = base; i < end; i++) {
            float x = c->h1[i];
            float sig = 1.0f / (1.0f + expf(-x));   /* sigmoid, NOT silu: silu'(x) = sig + x*sig*(1-sig) */
            float s = x * sig;
            float sg = sig + x * sig * (1.0f - sig);
            c->dh1[i] = c->dout[i] * c->h3[i] * sg;
            c->dh3[i] = c->dout[i] * s;
        }
    }
}
static void mfl_silu_mul_bwd_f32(int64_t dh1b, int64_t dh3b, int64_t dob,
        int64_t h1b, int64_t h3b, int64_t n64) {
    mfl_silu_bwd_ctx c;
    c.dh1 = (float*)(intptr_t)dh1b; c.dh3 = (float*)(intptr_t)dh3b;
    c.dout = (const float*)(intptr_t)dob; c.h1 = (const float*)(intptr_t)h1b; c.h3 = (const float*)(intptr_t)h3b;
    c.n = (int)n64;
    mfl_pool_run(mfl_silu_mul_bwd_task, &c, (c.n + 1023) / 1024, 1);
}

/* ---- softmax_xent_f32: returns mean cross-entropy over rows; writes probs and
   dlogits = (probs - onehot)/rows. Numerically stable (max-subtract). Double
   intermediates for the softmax sum and loss to match the MFL reference's loss
   to 1e-6 (the reference accumulates in MFL float = C double); probs/dlogits are
   stored as float32. Parallel over rows with per-thread double loss partials. */
typedef struct {
    float *logits, *probs, *dlogits;
    const int* targets;
    int vocab;
    double* partial;   /* per-thread partial loss sum */
} mfl_sxent_ctx;
static void mfl_sxent_task(void* p, int tid, int lo, int hi) {
    mfl_sxent_ctx* c = (mfl_sxent_ctx*)p;
    int vocab = c->vocab;
    double loss = 0.0;
    for (int r = lo; r < hi; r++) {
        const float* lr = c->logits + (long)r * vocab;
        float* pr = c->probs + (long)r * vocab;
        float* dr = c->dlogits + (long)r * vocab;
        double mx = lr[0];
        for (int i = 1; i < vocab; i++) if (lr[i] > mx) mx = lr[i];
        double sum = 0.0;
        for (int i = 0; i < vocab; i++) { double e = exp((double)lr[i] - mx); pr[i] = (float)e; sum += e; }
        double inv = 1.0 / sum;
        for (int i = 0; i < vocab; i++) pr[i] = (float)(pr[i] * inv);
        double p = pr[c->targets[r]];
        if (p < 1e-10) p = 1e-10;
        loss -= log(p);
        (void)dr;
    }
    c->partial[tid] += loss;
}
static float mfl_softmax_xent_f32(int64_t lb, int64_t tb, int64_t pb, int64_t db,
        int64_t rows64, int64_t vocab64) {
    mfl_sxent_ctx c;
    c.logits = (float*)(intptr_t)lb; c.targets = (const int*)(intptr_t)tb;
    c.probs = (float*)(intptr_t)pb; c.dlogits = (float*)(intptr_t)db;
    c.vocab = (int)vocab64;
    int rows = (int)rows64, vocab = c.vocab;
    int T = mfl_gemm_num_threads();
    double* partial = (double*)calloc((size_t)(T > 0 ? T : 1), sizeof(double));
    c.partial = partial;
    /* dlogits divisor is the TOTAL row count (bt), not the per-task slab; pass it
       via a second pass after the parallel loss/probs compute. */
    mfl_pool_run(mfl_sxent_task, &c, rows, 1);
    double loss = 0.0;
    for (int t = 0; t < T; t++) loss += partial[t];
    /* divide dlogits by rows (the full batch) — done on the main thread after the
       parallel pass wrote (probs - onehot); scale in place. */
    double invrows = 1.0 / (double)rows;
    for (int r = 0; r < rows; r++) {
        float* pr = c.probs + (long)r * vocab;
        float* dr = c.dlogits + (long)r * vocab;
        for (int i = 0; i < vocab; i++) dr[i] = (float)((pr[i] - (i == c.targets[r] ? 1.0f : 0.0f)) * invrows);
    }
    free(partial);
    return (float)(loss * invrows);
}
#endif
static void mfl_group_norm_f32(int64_t outb, int64_t inb, int64_t w, int64_t b,
                               int64_t channels, int64_t h, int64_t w_dim,
                               int64_t groups, double eps) {
#if defined(_WIN32) || defined(__linux__)
    if (mfl_ocl_ready) { mfl_group_norm_gpu(outb, inb, w, b, channels, h, w_dim, groups, eps); return; }
#endif
    float* out = (float*)(intptr_t)outb;
    const float* in_buf = (const float*)(intptr_t)inb;
    const float* wt = (const float*)(intptr_t)w;
    const float* bias = (const float*)(intptr_t)b;
    int64_t hw = h * w_dim;
    int64_t cg = channels / groups;
    for (int64_t g = 0; g < groups; g++) {
        double sum = 0.0, sqsum = 0.0;
        int64_t count = cg * hw;
        for (int64_t c = 0; c < cg; c++) {
            const float* iptr = in_buf + (g * cg + c) * hw;
            for (int64_t i = 0; i < hw; i++) { float v = iptr[i]; sum += v; sqsum += (double)v * v; }
        }
        double mean = sum / count;
        double var = sqsum / count - mean * mean;
        double inv_std = 1.0 / sqrt(var + eps);
        for (int64_t c = 0; c < cg; c++) {
            int64_t oc = g * cg + c;
            float scale = wt[oc], bv = bias[oc];
            const float* iptr = in_buf + oc * hw;
            float* optr = out + oc * hw;
            for (int64_t i = 0; i < hw; i++) optr[i] = ((float)((iptr[i] - mean) * inv_std)) * scale + bv;
        }
    }
}
static void mfl_group_norm_silu_f32(int64_t outb, int64_t inb, int64_t w, int64_t b,
                               int64_t channels, int64_t h, int64_t w_dim,
                               int64_t groups, double eps) {
#if defined(_WIN32) || defined(__linux__)
    if (mfl_ocl_ready) { mfl_group_norm_silu_gpu(outb, inb, w, b, channels, h, w_dim, groups, eps); return; }
#endif
    float* out = (float*)(intptr_t)outb;
    const float* in_buf = (const float*)(intptr_t)inb;
    const float* wt = (const float*)(intptr_t)w;
    const float* bias = (const float*)(intptr_t)b;
    int64_t hw = h * w_dim;
    int64_t cg = channels / groups;
    for (int64_t g = 0; g < groups; g++) {
        double sum = 0.0, sqsum = 0.0;
        int64_t count = cg * hw;
        for (int64_t c = 0; c < cg; c++) {
            const float* iptr = in_buf + (g * cg + c) * hw;
            for (int64_t i = 0; i < hw; i++) { float v = iptr[i]; sum += v; sqsum += (double)v * v; }
        }
        double mean = sum / count;
        double var = sqsum / count - mean * mean;
        double inv_std = 1.0 / sqrt(var + eps);
        for (int64_t c = 0; c < cg; c++) {
            int64_t oc = g * cg + c;
            float scale = wt[oc], bv = bias[oc];
            const float* iptr = in_buf + oc * hw;
            float* optr = out + oc * hw;
            for (int64_t i = 0; i < hw; i++) {
                float o = ((float)((iptr[i] - mean) * inv_std)) * scale + bv;
                optr[i] = o / (1.0f + expf(-o));
            }
        }
    }
}
static void mfl_attention_f32(int64_t qb, int64_t kb, int64_t vb, int64_t ob,
                              int64_t seq, int64_t ctx_seq, int64_t channels, int64_t heads, double scale) {
#if defined(_WIN32) || defined(__linux__)
    if (mfl_ocl_ready) { mfl_attention_gpu(qb, kb, vb, ob, seq, ctx_seq, channels, heads, scale); return; }
#endif
    float* out = (float*)(intptr_t)ob;
    const float* q = (const float*)(intptr_t)qb;
    const float* k = (const float*)(intptr_t)kb;
    const float* v = (const float*)(intptr_t)vb;
    int64_t hd = channels / heads;
    for (int64_t h = 0; h < heads; h++) {
        int64_t off = h * hd;
        for (int64_t i = 0; i < seq; i++) {
            double max_score = -1e30, sum_exp = 0.0;
            double out_acc[256];
            for (int64_t d = 0; d < hd && d < 256; d++) out_acc[d] = 0.0;
            for (int64_t j = 0; j < ctx_seq; j++) {
                double dot = 0.0;
                for (int64_t d = 0; d < hd; d++) dot += (double)q[i*channels+off+d] * k[j*channels+off+d];
                dot *= scale;
                double m_new = max_score > dot ? max_score : dot;
                double rescale = exp(max_score - m_new);
                double e = exp(dot - m_new);
                sum_exp = sum_exp * rescale + e;
                for (int64_t d = 0; d < hd && d < 256; d++) out_acc[d] = out_acc[d] * rescale + e * v[j*channels+off+d];
                max_score = m_new;
            }
            double inv_sum = 1.0 / sum_exp;
            for (int64_t d = 0; d < hd && d < 256; d++) out[i*channels+off+d] = (float)(out_acc[d] * inv_sum);
        }
    }
}
/* Causal attention — same as mfl_attention_f32 but position i only attends to j <= i */
static void mfl_attention_causal_f32(int64_t qb, int64_t kb, int64_t vb, int64_t ob,
                                     int64_t seq, int64_t ctx_seq, int64_t channels, int64_t heads, double scale) {
#if defined(_WIN32) || defined(__linux__)
    if (mfl_ocl_ready) { mfl_attention_causal_gpu(qb, kb, vb, ob, seq, ctx_seq, channels, heads, scale); return; }
#endif
    float* out = (float*)(intptr_t)ob;
    const float* q = (const float*)(intptr_t)qb;
    const float* k = (const float*)(intptr_t)kb;
    const float* v = (const float*)(intptr_t)vb;
    int64_t hd = channels / heads;
    for (int64_t h = 0; h < heads; h++) {
        int64_t off = h * hd;
        for (int64_t i = 0; i < seq; i++) {
            double max_score = -1e30, sum_exp = 0.0;
            double out_acc[256];
            for (int64_t d = 0; d < hd && d < 256; d++) out_acc[d] = 0.0;
            for (int64_t j = 0; j < ctx_seq && j <= i; j++) {
                double dot = 0.0;
                for (int64_t d = 0; d < hd; d++) dot += (double)q[i*channels+off+d] * k[j*channels+off+d];
                dot *= scale;
                double m_new = max_score > dot ? max_score : dot;
                double rescale = exp(max_score - m_new);
                double e = exp(dot - m_new);
                sum_exp = sum_exp * rescale + e;
                for (int64_t d = 0; d < hd && d < 256; d++) out_acc[d] = out_acc[d] * rescale + e * v[j*channels+off+d];
                max_score = m_new;
            }
            double inv_sum = 1.0 / sum_exp;
            for (int64_t d = 0; d < hd && d < 256; d++) out[i*channels+off+d] = (float)(out_acc[d] * inv_sum);
        }
    }
}
/* ocl_sync: download device-resident buffer to host */
static void mfl_ocl_sync_f32(void) {
#if defined(_WIN32) || defined(__linux__)
    if (mfl_ocl_ready) { mfl_dev_sync(); return; }
#endif
}
/* ocl_release: discard device-resident buffer without downloading */
static void mfl_ocl_release_f32(void) {
#if defined(_WIN32) || defined(__linux__)
    if (mfl_ocl_ready) { mfl_dev_release(); return; }
#endif
}
/* layer_norm_batch: normalize over channels for each of seq positions */
static void mfl_layer_norm_batch_f32(int64_t ob, int64_t ib, int64_t w, int64_t b,
                                     int64_t seq, int64_t channels) {
#if defined(_WIN32) || defined(__linux__)
    if (mfl_ocl_ready) { mfl_layer_norm_batch_gpu(ob, ib, w, b, seq, channels); return; }
#endif
    float* out = (float*)(intptr_t)ob;
    const float* in = (const float*)(intptr_t)ib;
    const float* wt = (const float*)(intptr_t)w;
    const float* bias = (const float*)(intptr_t)b;
    for (int64_t p = 0; p < seq; p++) {
        const float* ip = in + p * channels;
        float* op = out + p * channels;
        double mean = 0.0;
        for (int64_t i = 0; i < channels; i++) mean += ip[i];
        mean /= channels;
        double var = 0.0;
        for (int64_t i = 0; i < channels; i++) { double d = ip[i] - mean; var += d * d; }
        var /= channels;
        double inv = 1.0 / sqrt(var + 1e-5);
        for (int64_t i = 0; i < channels; i++) op[i] = (float)((ip[i] - mean) * inv * wt[i] + bias[i]);
    }
}
/* GPU dispatch for geglu */
static void mfl_geglu_dispatch_f32(int64_t ob, int64_t ib, int64_t inner, int64_t seq) {
#if defined(_WIN32) || defined(__linux__)
    if (mfl_ocl_ready) { mfl_geglu_gpu(ob, ib, inner, seq); return; }
#endif
    mfl_geglu_f32(ob, ib, inner, seq);
}
/* GPU dispatch for axpy — only use GPU for large vectors (avoid dispatch overhead) */
static void mfl_axpy_dispatch_f32(int64_t yb, double s, int64_t xb, int64_t n) {
#if defined(_WIN32) || defined(__linux__)
    if (mfl_ocl_ready && n >= 4096) { mfl_axpy_gpu(yb, (float)s, xb, n); return; }
#endif
    float* y = (float*)(intptr_t)yb;
    const float* x = (const float*)(intptr_t)xb;
    float sf = (float)s;
    for (int64_t i = 0; i < n; i++) y[i] += sf * x[i];
}
static double mfl_dot_q8(int64_t xq, int64_t xs, int64_t wq, int64_t ws, int64_t n, int64_t gs) {
    const int8_t* x = (const int8_t*)(intptr_t)xq;
    const float* xsc = (const float*)(intptr_t)xs;
    const int8_t* w = (const int8_t*)(intptr_t)wq;
    const float* wsc = (const float*)(intptr_t)ws;
    double val = 0.0;
    int64_t ng = gs > 0 ? n / gs : 0;
    for (int64_t g = 0; g < ng; g++) {
        const int8_t* xg = x + g * gs;
        const int8_t* wg = w + g * gs;
        int32_t acc = 0;
        for (int64_t k = 0; k < gs; k++) acc += (int32_t)xg[k] * (int32_t)wg[k];
        val += (double)acc * (double)xsc[g] * (double)wsc[g];
    }
    return val;
}
/* batched q8 matmul: for output rows i in [lo,hi) and positions b in [0,B):
   out[b*ostride + i] = dot_q8(xq + b*n, xs + b*n/gs, w + i*n, ws + i*n/gs). The
   weight row is loaded once and reused across all B positions (the prefill GEMM)
   -- one call replaces B*(hi-lo) MFL-level dot_q8 calls, so the compiler keeps
   the row hot and vectorizes the inner product. */
static void mfl_matmul_q8_batch(int64_t ob, int64_t ostride, int64_t xqb, int64_t xsb, int64_t wq, int64_t ws, int64_t n, int64_t gs, int64_t B, int64_t lo, int64_t hi) {
    float* out = (float*)(intptr_t)ob;
    const int8_t* xbase = (const int8_t*)(intptr_t)xqb;
    const float* xsbase = (const float*)(intptr_t)xsb;
    const int8_t* wbase = (const int8_t*)(intptr_t)wq;
    const float* wsbase = (const float*)(intptr_t)ws;
    int64_t ng = gs > 0 ? n / gs : 0;
    for (int64_t i = lo; i < hi; i++) {
        const int8_t* wrow = wbase + i * n;
        const float* wsc = wsbase + i * ng;
        for (int64_t b = 0; b < B; b++) {
            const int8_t* x = xbase + b * n;
            const float* xsc = xsbase + b * ng;
            double val = 0.0;
            for (int64_t g = 0; g < ng; g++) {
                const int8_t* xg = x + g * gs;
                const int8_t* wg = wrow + g * gs;
                int32_t acc = 0;
                for (int64_t k = 0; k < gs; k++) acc += (int32_t)xg[k] * (int32_t)wg[k];
                val += (double)acc * (double)xsc[g] * (double)wsc[g];
            }
            out[b * ostride + i] = (float)val;
        }
    }
}
/* grouped, dual-scaled int4 dot: like dot_q8 but the weights are split-nibble
 * int4 (a group of gs weights packed into gs/2 bytes; byte k holds w[k] in the
 * low nibble and w[k+gs/2] in the high nibble, each stored as value+8 in 0..15).
 * Activations stay int8. Halves the weight bytes moved -- the memory-bound-decode
 * win. n multiple of gs; wq has n/2 packed bytes. */
static double mfl_dot_q4(int64_t xq, int64_t xs, int64_t wq, int64_t ws, int64_t n, int64_t gs) {
    const int8_t* x = (const int8_t*)(intptr_t)xq;
    const float* xsc = (const float*)(intptr_t)xs;
    const uint8_t* w = (const uint8_t*)(intptr_t)wq;
    const float* wsc = (const float*)(intptr_t)ws;
    double val = 0.0;
    int64_t ng = gs > 0 ? n / gs : 0;
    int64_t half = gs / 2;
    for (int64_t g = 0; g < ng; g++) {
        const int8_t* xg = x + g * gs;
        const uint8_t* wg = w + g * half;
        int32_t acc = 0;
        for (int64_t k = 0; k < half; k++) {
            uint8_t b = wg[k];
            acc += (int32_t)xg[k]        * ((int32_t)(b & 15) - 8);
            acc += (int32_t)xg[k + half] * ((int32_t)(b >> 4) - 8);
        }
        val += (double)acc * (double)xsc[g] * (double)wsc[g];
    }
    return val;
}
/* grouped, dual-scaled ternary/Q2_0 dot: weights packed 4×2-bit codes per byte
 * (low bits first), dequant w = (q-1)*scale with q in {0,1,2} (ternary {-1,0,+1};
 * q=3 unused). Activations stay int8. n multiple of gs; wq has n/4 packed bytes. */
static double mfl_dot_q2(int64_t xq, int64_t xs, int64_t wq, int64_t ws, int64_t n, int64_t gs) {
    const int8_t* x = (const int8_t*)(intptr_t)xq;
    const float* xsc = (const float*)(intptr_t)xs;
    const uint8_t* w = (const uint8_t*)(intptr_t)wq;
    const float* wsc = (const float*)(intptr_t)ws;
    double val = 0.0;
    int64_t ng = gs > 0 ? n / gs : 0;
    int64_t nb = gs / 4;
    for (int64_t g = 0; g < ng; g++) {
        const int8_t* xg = x + g * gs;
        const uint8_t* wg = w + g * nb;
        int32_t acc = 0;
        for (int64_t i = 0; i < nb; i++) {
            uint8_t b = wg[i];
            int64_t base = i * 4;
            acc += (int32_t)xg[base]     * ((int32_t)(b & 3) - 1);
            acc += (int32_t)xg[base + 1] * ((int32_t)((b >> 2) & 3) - 1);
            acc += (int32_t)xg[base + 2] * ((int32_t)((b >> 4) & 3) - 1);
            acc += (int32_t)xg[base + 3] * ((int32_t)((b >> 6) & 3) - 1);
        }
        val += (double)acc * (double)xsc[g] * (double)wsc[g];
    }
    return val;
}
/* batched q4 matmul (same contract as matmul_q8_batch; weight row is n/2 bytes). */
static void mfl_matmul_q4_batch(int64_t ob, int64_t ostride, int64_t xqb, int64_t xsb, int64_t wq, int64_t ws, int64_t n, int64_t gs, int64_t B, int64_t lo, int64_t hi) {
    float* out = (float*)(intptr_t)ob;
    const int8_t* xbase = (const int8_t*)(intptr_t)xqb;
    const float* xsbase = (const float*)(intptr_t)xsb;
    const uint8_t* wbase = (const uint8_t*)(intptr_t)wq;
    const float* wsbase = (const float*)(intptr_t)ws;
    int64_t ng = gs > 0 ? n / gs : 0;
    int64_t half = gs / 2;
    for (int64_t i = lo; i < hi; i++) {
        const uint8_t* wrow = wbase + i * (n / 2);
        const float* wsc = wsbase + i * ng;
        for (int64_t b = 0; b < B; b++) {
            const int8_t* x = xbase + b * n;
            const float* xsc = xsbase + b * ng;
            double val = 0.0;
            for (int64_t g = 0; g < ng; g++) {
                const int8_t* xg = x + g * gs;
                const uint8_t* wg = wrow + g * half;
                int32_t acc = 0;
                for (int64_t k = 0; k < half; k++) {
                    uint8_t bb = wg[k];
                    acc += (int32_t)xg[k]        * ((int32_t)(bb & 15) - 8);
                    acc += (int32_t)xg[k + half] * ((int32_t)(bb >> 4) - 8);
                }
                val += (double)acc * (double)xsc[g] * (double)wsc[g];
            }
            out[b * ostride + i] = (float)val;
        }
    }
}
/* batched q2/ternary matmul (weight row is n/4 bytes). */
static void mfl_matmul_q2_batch(int64_t ob, int64_t ostride, int64_t xqb, int64_t xsb, int64_t wq, int64_t ws, int64_t n, int64_t gs, int64_t B, int64_t lo, int64_t hi) {
    float* out = (float*)(intptr_t)ob;
    const int8_t* xbase = (const int8_t*)(intptr_t)xqb;
    const float* xsbase = (const float*)(intptr_t)xsb;
    const uint8_t* wbase = (const uint8_t*)(intptr_t)wq;
    const float* wsbase = (const float*)(intptr_t)ws;
    int64_t ng = gs > 0 ? n / gs : 0;
    int64_t nb = gs / 4;
    for (int64_t i = lo; i < hi; i++) {
        const uint8_t* wrow = wbase + i * (n / 4);
        const float* wsc = wsbase + i * ng;
        for (int64_t b = 0; b < B; b++) {
            const int8_t* x = xbase + b * n;
            const float* xsc = xsbase + b * ng;
            double val = 0.0;
            for (int64_t g = 0; g < ng; g++) {
                const int8_t* xg = x + g * gs;
                const uint8_t* wg = wrow + g * nb;
                int32_t acc = 0;
                for (int64_t k = 0; k < nb; k++) {
                    uint8_t bb = wg[k];
                    int64_t base = k * 4;
                    acc += (int32_t)xg[base]     * ((int32_t)(bb & 3) - 1);
                    acc += (int32_t)xg[base + 1] * ((int32_t)((bb >> 2) & 3) - 1);
                    acc += (int32_t)xg[base + 2] * ((int32_t)((bb >> 4) & 3) - 1);
                    acc += (int32_t)xg[base + 3] * ((int32_t)((bb >> 6) & 3) - 1);
                }
                val += (double)acc * (double)xsc[g] * (double)wsc[g];
            }
            out[b * ostride + i] = (float)val;
        }
    }
}
/* base64 (standard alphabet, padded) over text. */
static char* mfl_base64_encode(const char* s) {
    static const char t[] = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    size_t n = strlen(s), j = 0, i = 0;
    char* out = (char*)mfl_alloc(4 * ((n + 2) / 3) + 1);
    for (; i + 3 <= n; i += 3) {
        uint32_t v = ((uint32_t)(unsigned char)s[i] << 16) | ((uint32_t)(unsigned char)s[i+1] << 8) | (unsigned char)s[i+2];
        out[j++] = t[(v >> 18) & 63]; out[j++] = t[(v >> 12) & 63];
        out[j++] = t[(v >> 6) & 63];  out[j++] = t[v & 63];
    }
    if (n - i == 1) {
        uint32_t v = (uint32_t)(unsigned char)s[i] << 16;
        out[j++] = t[(v >> 18) & 63]; out[j++] = t[(v >> 12) & 63];
        out[j++] = '='; out[j++] = '=';
    } else if (n - i == 2) {
        uint32_t v = ((uint32_t)(unsigned char)s[i] << 16) | ((uint32_t)(unsigned char)s[i+1] << 8);
        out[j++] = t[(v >> 18) & 63]; out[j++] = t[(v >> 12) & 63];
        out[j++] = t[(v >> 6) & 63];  out[j++] = '=';
    }
    out[j] = 0;
    return out;
}
/* lenient base64 decode: accepts standard and url-safe ('-' '_'), ignores
   padding/whitespace, so it also decodes JWT segments. "" for empty input. */
static int mfl_b64val(int c) {
    if (c >= 'A' && c <= 'Z') return c - 'A';
    if (c >= 'a' && c <= 'z') return c - 'a' + 26;
    if (c >= '0' && c <= '9') return c - '0' + 52;
    if (c == '+' || c == '-') return 62;
    if (c == '/' || c == '_') return 63;
    return -1;
}
static char* mfl_base64_decode(const char* s) {
    size_t n = strlen(s), j = 0;
    char* out = (char*)mfl_alloc(n + 1);
    int buf = 0, bits = 0;
    for (size_t i = 0; i < n; i++) {
        int v = mfl_b64val((unsigned char)s[i]);
        if (v < 0) continue;
        buf = (buf << 6) | v; bits += 6;
        if (bits >= 8) { bits -= 8; out[j++] = (char)((buf >> bits) & 0xFF); }
    }
    out[j] = 0;
    return out;
}
/* URL percent-encoding (RFC 3986). url_encode keeps the unreserved set
   A-Za-z0-9-._~ and %XX-encodes everything else (space -> %20). url_decode
   reverses it and is lenient: it also maps '+' to space (form style) and passes
   a malformed % through unchanged. */
static int mfl_hexval(int c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}
static char* mfl_url_encode(const char* s) {
    static const char hex[] = "0123456789ABCDEF";
    size_t n = strlen(s), j = 0;
    char* out = (char*)mfl_alloc(n * 3 + 1);
    for (size_t i = 0; i < n; i++) {
        unsigned char c = (unsigned char)s[i];
        if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
            c == '-' || c == '_' || c == '.' || c == '~') {
            out[j++] = (char)c;
        } else {
            out[j++] = '%';
            out[j++] = hex[c >> 4];
            out[j++] = hex[c & 15];
        }
    }
    out[j] = 0;
    return out;
}
static char* mfl_url_decode(const char* s) {
    size_t n = strlen(s), j = 0;
    char* out = (char*)mfl_alloc(n + 1);
    for (size_t i = 0; i < n; i++) {
        char c = s[i];
        if (c == '+') {
            out[j++] = ' ';
        } else if (c == '%' && i + 2 < n) {
            int hi = mfl_hexval((unsigned char)s[i+1]);
            int lo = mfl_hexval((unsigned char)s[i+2]);
            if (hi >= 0 && lo >= 0) { out[j++] = (char)((hi << 4) | lo); i += 2; }
            else { out[j++] = c; }
        } else {
            out[j++] = c;
        }
    }
    out[j] = 0;
    return out;
}
/* bytes: a NUL-safe binary buffer (pointer + length), the type strings can't be.
   Values are immutable (builtins return fresh arena buffers), so passing one by
   value just shares the backing — same discipline as strings. */
/* mfl_bytes typedef moved up next to the channel runtime (#658: freeze/thaw need it) */
static mfl_bytes mfl_escape_bytes(mfl_arena* parent, mfl_bytes b) {
    mfl_arena* cur = mfl_arena_cur;
    mfl_arena_cur = parent;
    mfl_bytes out;
    out.len = b.len;
    out.data = (uint8_t*)mfl_alloc(b.len ? (size_t)b.len : 1);
    if (b.len) memcpy(out.data, b.data, (size_t)b.len);
    mfl_arena_cur = cur;
    return out;
}

static mfl_bytes mfl_bytes_from_str(const char* s) {
    int64_t n = (int64_t)strlen(s);
    mfl_bytes b; b.len = n; b.data = (uint8_t*)mfl_alloc(n ? n : 1);
    memcpy(b.data, s, (size_t)n);
    return b;
}
static char* mfl_bytes_str(mfl_bytes b) {   /* NUL-terminated; truncates at an embedded 0 */
    char* out = (char*)mfl_alloc(b.len + 1);
    memcpy(out, b.data, (size_t)b.len);
    out[b.len] = 0;
    return out;
}
static char* mfl_bytes_hex(mfl_bytes b) {
    static const char hx[] = "0123456789abcdef";
    char* out = (char*)mfl_alloc(b.len * 2 + 1);
    for (int64_t i = 0; i < b.len; i++) { out[i*2] = hx[b.data[i] >> 4]; out[i*2+1] = hx[b.data[i] & 15]; }
    out[b.len*2] = 0;
    return out;
}
static mfl_bytes mfl_bytes_unhex(const char* s) {   /* skips non-hex chars (spaces, colons) */
    int64_t n = (int64_t)strlen(s);
    mfl_bytes b; b.len = 0; b.data = (uint8_t*)mfl_alloc(n / 2 + 1);
    int hi = -1;
    for (int64_t i = 0; i < n; i++) {
        int v = mfl_hexval((unsigned char)s[i]);
        if (v < 0) continue;
        if (hi < 0) hi = v;
        else { b.data[b.len++] = (uint8_t)((hi << 4) | v); hi = -1; }
    }
    return b;
}
static int64_t mfl_byte_at(mfl_bytes b, int64_t i) { return (i < 0 || i >= b.len) ? -1 : (int64_t)b.data[i]; }
/* copy a bytes value into raw memory at p + off (#850). A null pointer copies nothing. */
static void mfl_bytes_poke(int64_t p, int64_t off, mfl_bytes b) {
    if (!p || b.len <= 0) return;
    memcpy((char*)(intptr_t)p + off, b.data, (size_t)b.len);
}
/* copy n bytes of raw memory, NULs included (#759). A null pointer or n <= 0 is empty. */
static mfl_bytes mfl_ptr_bytes(int64_t p, int64_t n) {
    if (!p || n < 0) n = 0;
    mfl_bytes r; r.len = n; r.data = (uint8_t*)mfl_alloc(n ? n : 1);
    if (n) memcpy(r.data, (const void*)(intptr_t)p, (size_t)n);
    return r;
}
static mfl_bytes mfl_bytes_sub(mfl_bytes b, int64_t start, int64_t end) {
    if (start < 0) start = 0;
    if (end > b.len) end = b.len;
    if (end < start) end = start;
    int64_t n = end - start;
    mfl_bytes r; r.len = n; r.data = (uint8_t*)mfl_alloc(n ? n : 1);
    memcpy(r.data, b.data + start, (size_t)n);
    return r;
}
/* find needle in haystack at or after start, NUL-safe; -1 if absent. For binary
   protocols (e.g. a multipart/form-data boundary inside an upload body). */
static int64_t mfl_bytes_index(mfl_bytes h, mfl_bytes nd, int64_t from) {
    if (from < 0) from = 0;
    if (nd.len == 0) return from <= h.len ? from : -1;
    for (int64_t i = from; i + nd.len <= h.len; i++) {
        if (memcmp(h.data + i, nd.data, (size_t)nd.len) == 0) return i;
    }
    return -1;
}
static mfl_bytes mfl_bytes_concat(mfl_bytes a, mfl_bytes b) {
    mfl_bytes r; r.len = a.len + b.len; r.data = (uint8_t*)mfl_alloc(r.len ? r.len : 1);
    memcpy(r.data, a.data, (size_t)a.len);
    memcpy(r.data + a.len, b.data, (size_t)b.len);
    return r;
}
/* XOR data with key repeated end to end (an empty key copies data): one pass,
   one allocation. WebSocket (un)masking is this with the 4-byte frame key. */
static mfl_bytes mfl_bytes_xor(mfl_bytes b, mfl_bytes k) {
    mfl_bytes r; r.len = b.len; r.data = (uint8_t*)mfl_alloc(r.len ? r.len : 1);
    if (k.len <= 0) { if (b.len) memcpy(r.data, b.data, (size_t)b.len); return r; }
    int64_t j = 0;
    for (int64_t i = 0; i < b.len; i++) { r.data[i] = b.data[i] ^ k.data[j]; if (++j == k.len) j = 0; }
    return r;
}
/* binary-safe base64: encode raw bytes (incl. NUL), decode to raw bytes. The
   string forms (mfl_base64_encode/decode) stop at a NUL; these carry an explicit
   length, for binary protocols / crypto (e.g. SCRAM salts and proofs). */
static char* mfl_base64_encode_bytes(mfl_bytes b) {
    static const char t[] = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    size_t n = (size_t)b.len, j = 0, i = 0; const unsigned char* s = b.data;
    char* out = (char*)mfl_alloc(4 * ((n + 2) / 3) + 1);
    for (; i + 3 <= n; i += 3) {
        uint32_t v = ((uint32_t)s[i] << 16) | ((uint32_t)s[i+1] << 8) | s[i+2];
        out[j++] = t[(v >> 18) & 63]; out[j++] = t[(v >> 12) & 63];
        out[j++] = t[(v >> 6) & 63];  out[j++] = t[v & 63];
    }
    if (n - i == 1) {
        uint32_t v = (uint32_t)s[i] << 16;
        out[j++] = t[(v >> 18) & 63]; out[j++] = t[(v >> 12) & 63];
        out[j++] = '='; out[j++] = '=';
    } else if (n - i == 2) {
        uint32_t v = ((uint32_t)s[i] << 16) | ((uint32_t)s[i+1] << 8);
        out[j++] = t[(v >> 18) & 63]; out[j++] = t[(v >> 12) & 63];
        out[j++] = t[(v >> 6) & 63];  out[j++] = '=';
    }
    out[j] = 0;
    return out;
}
static mfl_bytes mfl_base64_decode_bytes(const char* s) {
    size_t n = strlen(s), j = 0;
    mfl_bytes b; b.data = (uint8_t*)mfl_alloc(n ? n : 1);
    int buf = 0, bits = 0;
    for (size_t i = 0; i < n; i++) {
        int v = mfl_b64val((unsigned char)s[i]);
        if (v < 0) continue;
        buf = (buf << 6) | v; bits += 6;
        if (bits >= 8) { bits -= 8; b.data[j++] = (uint8_t)((buf >> bits) & 0xFF); }
    }
    b.len = (int64_t)j;
    return b;
}
/* SHA-256 + HMAC-SHA256 (pure C, no dependency). Operate on NUL-terminated text
   and return a lowercase hex digest. */
static uint32_t mfl_ror32(uint32_t x, int n) { return (x >> n) | (x << (32 - n)); }
static void mfl_sha256_raw(const unsigned char* msg, size_t len, unsigned char out[32]) {
    static const uint32_t k[64] = {
        0x428a2f98,0x71374491,0xb5c0fbcf,0xe9b5dba5,0x3956c25b,0x59f111f1,0x923f82a4,0xab1c5ed5,
        0xd807aa98,0x12835b01,0x243185be,0x550c7dc3,0x72be5d74,0x80deb1fe,0x9bdc06a7,0xc19bf174,
        0xe49b69c1,0xefbe4786,0x0fc19dc6,0x240ca1cc,0x2de92c6f,0x4a7484aa,0x5cb0a9dc,0x76f988da,
        0x983e5152,0xa831c66d,0xb00327c8,0xbf597fc7,0xc6e00bf3,0xd5a79147,0x06ca6351,0x14292967,
        0x27b70a85,0x2e1b2138,0x4d2c6dfc,0x53380d13,0x650a7354,0x766a0abb,0x81c2c92e,0x92722c85,
        0xa2bfe8a1,0xa81a664b,0xc24b8b70,0xc76c51a3,0xd192e819,0xd6990624,0xf40e3585,0x106aa070,
        0x19a4c116,0x1e376c08,0x2748774c,0x34b0bcb5,0x391c0cb3,0x4ed8aa4a,0x5b9cca4f,0x682e6ff3,
        0x748f82ee,0x78a5636f,0x84c87814,0x8cc70208,0x90befffa,0xa4506ceb,0xbef9a3f7,0xc67178f2 };
    uint32_t h[8] = {0x6a09e667,0xbb67ae85,0x3c6ef372,0xa54ff53a,0x510e527f,0x9b05688c,0x1f83d9ab,0x5be0cd19};
    size_t newlen = ((len + 8) / 64 + 1) * 64;
    unsigned char* m = (unsigned char*)calloc(newlen, 1);
    memcpy(m, msg, len);
    m[len] = 0x80;
    uint64_t bits = (uint64_t)len * 8;
    for (int i = 0; i < 8; i++) m[newlen - 1 - i] = (unsigned char)(bits >> (8 * i));
    for (size_t off = 0; off < newlen; off += 64) {
        uint32_t w[64];
        for (int i = 0; i < 16; i++)
            w[i] = ((uint32_t)m[off+i*4] << 24) | ((uint32_t)m[off+i*4+1] << 16) | ((uint32_t)m[off+i*4+2] << 8) | m[off+i*4+3];
        for (int i = 16; i < 64; i++) {
            uint32_t s0 = mfl_ror32(w[i-15],7) ^ mfl_ror32(w[i-15],18) ^ (w[i-15] >> 3);
            uint32_t s1 = mfl_ror32(w[i-2],17) ^ mfl_ror32(w[i-2],19) ^ (w[i-2] >> 10);
            w[i] = w[i-16] + s0 + w[i-7] + s1;
        }
        uint32_t a=h[0],b=h[1],c=h[2],d=h[3],e=h[4],f=h[5],g=h[6],hh=h[7];
        for (int i = 0; i < 64; i++) {
            uint32_t S1 = mfl_ror32(e,6) ^ mfl_ror32(e,11) ^ mfl_ror32(e,25);
            uint32_t ch = (e & f) ^ ((~e) & g);
            uint32_t t1 = hh + S1 + ch + k[i] + w[i];
            uint32_t S0 = mfl_ror32(a,2) ^ mfl_ror32(a,13) ^ mfl_ror32(a,22);
            uint32_t maj = (a & b) ^ (a & c) ^ (b & c);
            uint32_t t2 = S0 + maj;
            hh=g; g=f; f=e; e=d+t1; d=c; c=b; b=a; a=t1+t2;
        }
        h[0]+=a; h[1]+=b; h[2]+=c; h[3]+=d; h[4]+=e; h[5]+=f; h[6]+=g; h[7]+=hh;
    }
    free(m);
    for (int i = 0; i < 8; i++) { out[i*4]=(unsigned char)(h[i]>>24); out[i*4+1]=(unsigned char)(h[i]>>16); out[i*4+2]=(unsigned char)(h[i]>>8); out[i*4+3]=(unsigned char)h[i]; }
}
static char* mfl_hex32(const unsigned char d[32]) {
    static const char* h = "0123456789abcdef";
    char* s = (char*)mfl_alloc(65);
    for (int i = 0; i < 32; i++) { s[i*2] = h[d[i] >> 4]; s[i*2+1] = h[d[i] & 15]; }
    s[64] = 0;
    return s;
}
static char* mfl_sha256(const char* s) {
    unsigned char d[32];
    mfl_sha256_raw((const unsigned char*)s, strlen(s), d);
    return mfl_hex32(d);
}
static char* mfl_hmac_sha256(const char* key, const char* msg) {
    unsigned char k[64];
    size_t klen = strlen(key);
    if (klen > 64) {
        unsigned char kh[32];
        mfl_sha256_raw((const unsigned char*)key, klen, kh);
        memcpy(k, kh, 32); memset(k + 32, 0, 32);
    } else {
        memcpy(k, key, klen); memset(k + klen, 0, 64 - klen);
    }
    unsigned char ipad[64], opad[64];
    for (int i = 0; i < 64; i++) { ipad[i] = k[i] ^ 0x36; opad[i] = k[i] ^ 0x5c; }
    size_t mlen = strlen(msg);
    unsigned char* ibuf = (unsigned char*)malloc(64 + mlen);
    memcpy(ibuf, ipad, 64); memcpy(ibuf + 64, msg, mlen);
    unsigned char inner[32];
    mfl_sha256_raw(ibuf, 64 + mlen, inner);
    free(ibuf);
    unsigned char obuf[96];
    memcpy(obuf, opad, 64); memcpy(obuf + 64, inner, 32);
    unsigned char d[32];
    mfl_sha256_raw(obuf, 96, d);
    return mfl_hex32(d);
}
static char* mfl_json_str(const char* s) { /* quote + escape a string */
    if (!s) s = "";
    size_t n = strlen(s), j = 0;
    size_t cap = n + 3; /* exact: a control byte grows to 2 or 6 bytes */
    for (size_t i = 0; i < n; i++) {
        unsigned char u = (unsigned char)s[i];
        if (u=='"' || u=='\\' || u=='\n' || u=='\t' || u=='\r' || u=='\b' || u=='\f') cap += 1;
        else if (u < 0x20) cap += 5;
    }
    char* b = mfl_alloc(cap);
    b[j++] = '"';
    for (size_t i = 0; i < n; i++) {
        char c = s[i];
        if (c=='"' || c=='\\') { b[j++]='\\'; b[j++]=c; }
        else if (c=='\n') { b[j++]='\\'; b[j++]='n'; }
        else if (c=='\t') { b[j++]='\\'; b[j++]='t'; }
        else if (c=='\r') { b[j++]='\\'; b[j++]='r'; }
        else if (c=='\b') { b[j++]='\\'; b[j++]='b'; }
        else if (c=='\f') { b[j++]='\\'; b[j++]='f'; }
        else if ((unsigned char)c < 0x20) { /* RFC 8259 section 7: no raw control bytes */
            b[j++]='\\'; b[j++]='u'; b[j++]='0'; b[j++]='0';
            b[j++]="0123456789abcdef"[(c >> 4) & 15]; b[j++]="0123456789abcdef"[c & 15];
        }
        else b[j++]=c;
    }
    b[j++]='"'; b[j]=0;
    return b;
}
static char* mfl_http_body(const char* s) { /* bytes after the blank line of an HTTP message */
    const char* b = strstr(s, "\r\n\r\n");
    return mfl_dup(b ? b + 4 : "");
}

/* JSON parsing: a cursor (const char**) walked by recursive-descent helpers */
static void mfl_js_ws(const char** p) { while (**p==' '||**p=='\t'||**p=='\n'||**p=='\r') (*p)++; }
/* mfl_js_null: consume a JSON null literal if the cursor is on one (-> 1), else
   leave the cursor untouched (-> 0). EVERY value parser must call this first: a
   parser that returns its zero value WITHOUT consuming the null leaves the cursor
   parked on the literal, so the enclosing object's field loop then fails to find
   its comma and silently drops every REMAINING field ({"a":null,"b":1} lost b). */
static int mfl_js_null(const char** p) {
    mfl_js_ws(p);
    if ((*p)[0]=='n' && (*p)[1]=='u' && (*p)[2]=='l' && (*p)[3]=='l') { *p += 4; return 1; }
    return 0;
}
static int64_t mfl_js_int(const char** p) { if (mfl_js_null(p)) return 0; char* e; long long v = strtoll(*p, &e, 10); *p = e; return v; }
static double mfl_js_float(const char** p) { if (mfl_js_null(p)) return 0; char* e; double v = strtod(*p, &e); *p = e; return v; }
/* a cut-off literal must not carry the cursor past the terminator (#790) */
static void mfl_js_advance(const char** p, int n) { while (n-- > 0 && **p) (*p)++; }
static int mfl_js_bool(const char** p) { if (mfl_js_null(p)) return 0; if (**p=='t') { mfl_js_advance(p, 4); return 1; } if (**p=='f') { mfl_js_advance(p, 5); return 0; } return 0; }
/* mfl_hex4: the 4 hex digits at p as an int, or -1 if any of them aren't hex
   (a malformed \u escape -- the caller falls back to treating it literally). */
static int mfl_hex4(const char* p) {
    int v = 0;
    for (int i = 0; i < 4; i++) {
        char c = p[i]; int d;
        if (c >= '0' && c <= '9') d = c - '0';
        else if (c >= 'a' && c <= 'f') d = c - 'a' + 10;
        else if (c >= 'A' && c <= 'F') d = c - 'A' + 10;
        else return -1;
        v = v * 16 + d;
    }
    return v;
}
/* mfl_utf8_encode: UTF-8 encode one Unicode code point into out, returning the
   byte count written (1-4). */
static size_t mfl_utf8_encode(char* out, int cp) {
    if (cp < 0x80) { out[0] = (char)cp; return 1; }
    if (cp < 0x800) { out[0] = (char)(0xC0 | (cp >> 6)); out[1] = (char)(0x80 | (cp & 0x3F)); return 2; }
    if (cp < 0x10000) { out[0] = (char)(0xE0 | (cp >> 12)); out[1] = (char)(0x80 | ((cp >> 6) & 0x3F)); out[2] = (char)(0x80 | (cp & 0x3F)); return 3; }
    out[0] = (char)(0xF0 | (cp >> 18)); out[1] = (char)(0x80 | ((cp >> 12) & 0x3F)); out[2] = (char)(0x80 | ((cp >> 6) & 0x3F)); out[3] = (char)(0x80 | (cp & 0x3F)); return 4;
}
static char* mfl_js_str(const char** p) {
    if (mfl_js_null(p)) return mfl_dup("");
    if (**p != '"') return mfl_dup("");
    (*p)++;
    /* Bound the allocation by the raw token span, not strlen(*p): the old code
       sized the buffer to the ENTIRE remaining document, so every string in an
       N-byte document cost ~N bytes — O(doc^2) arena growth and a quadratic
       strlen scan on big inputs (882 KB lockfile: >1 GB arena). A decoded
       string is never longer than its raw token (every escape shrinks), so the
       span to the unescaped closing quote is a tight upper bound. */
    size_t max = 0;
    while ((*p)[max] && (*p)[max] != '"') { if ((*p)[max] == '\\' && (*p)[max+1]) max++; max++; }
    char* out = mfl_alloc(max + 1); size_t j = 0;
    while (**p && **p != '"') {
        char c = **p;
        if (c == '\\') {
            (*p)++; char e = **p;
            if (!e) break; /* input cut off after the backslash (#790) */
            if (e == 'u') {
                int cp = mfl_hex4(*p + 1);
                if (cp < 0) { out[j++] = 'u'; (*p)++; }
                else {
                    *p += 5; /* past "u" + 4 hex digits */
                    if (cp >= 0xD800 && cp <= 0xDBFF && (*p)[0] == '\\' && (*p)[1] == 'u') {
                        int lo = mfl_hex4(*p + 2);
                        if (lo >= 0xDC00 && lo <= 0xDFFF) {
                            cp = 0x10000 + ((cp - 0xD800) << 10) + (lo - 0xDC00);
                            *p += 6;
                        }
                    }
                    j += mfl_utf8_encode(out + j, cp);
                }
            }
            else if (e=='n') { out[j++]='\n'; (*p)++; }
            else if (e=='t') { out[j++]='\t'; (*p)++; }
            else if (e=='r') { out[j++]='\r'; (*p)++; }
            else if (e=='b') { out[j++]='\b'; (*p)++; }
            else if (e=='f') { out[j++]='\f'; (*p)++; }
            else { out[j++] = e; (*p)++; }
        } else { out[j++] = c; (*p)++; }
    }
    if (**p == '"') (*p)++;
    out[j] = 0; return out;
}
/* move past a string exactly as mfl_js_str would, without building it */
static void mfl_js_skipstr(const char** p) {
    if (mfl_js_null(p)) return;
    if (**p != '"') return;
    const char* s = *p + 1;
    while (*s && *s != '"') s += (*s == '\\' && s[1]) ? 2 : 1;
    if (*s == '"') s++;
    *p = s;
}
/* a struct field's key, only ever compared: a short one with no escape lands in
   the caller's buffer, anything else goes through the decoder (#793) */
static const char* mfl_js_key(const char** p, char* buf, size_t cap) {
    if (mfl_js_null(p)) return "";
    if (**p != '"') return "";
    const char* s = *p + 1; size_t n = 0;
    while (n < cap - 1 && s[n] && s[n] != '"' && s[n] != '\\') n++;
    if (s[n] && s[n] != '"') return mfl_js_str(p);
    memcpy(buf, s, n); buf[n] = 0;
    *p = s + n + (s[n] == '"');
    return buf;
}
static void mfl_js_skip(const char** p) { /* skip one JSON value, including extra object fields */
    mfl_js_ws(p);
    char c = **p;
    if (c == '"') { mfl_js_skipstr(p); return; }
    if (c == '{') { (*p)++; mfl_js_ws(p); if (**p=='}') { (*p)++; return; }
        while (1) { mfl_js_skipstr(p); mfl_js_ws(p); if (**p==':') (*p)++; mfl_js_skip(p); mfl_js_ws(p); if (**p==',') { (*p)++; continue; } break; }
        if (**p=='}') (*p)++; return; }
    if (c == '[') { (*p)++; mfl_js_ws(p); if (**p==']') { (*p)++; return; }
        while (1) { mfl_js_skip(p); mfl_js_ws(p); if (**p==',') { (*p)++; continue; } break; }
        if (**p==']') (*p)++; return; }
    while (**p && **p!=',' && **p!='}' && **p!=']') (*p)++;
}
static int mfl_js_more(const char** p) { mfl_js_ws(p); if (**p==',') { (*p)++; return 1; } return 0; }

/* string operations */
static char* mfl_substr(const char* s, int64_t i, int64_t j) {
    int64_t n = mfl_strlen_cached(s);
    if (i < 0) i = 0; if (j > n) j = n; if (i > j) i = j;
    int64_t len = j - i;
    char* r = mfl_alloc(len + 1); memcpy(r, s + i, len); r[len] = 0;
    return r;
}
static int64_t mfl_index(const char* s, const char* sub) { const char* f = strstr(s, sub); return f ? (int64_t)(f - s) : -1; }
static int mfl_contains(const char* s, const char* sub) { return strstr(s, sub) != NULL; }
static int mfl_has_prefix(const char* s, const char* p) { return strncmp(s, p, strlen(p)) == 0; }
static int mfl_has_suffix(const char* s, const char* p) { size_t ls = strlen(s), lp = strlen(p); return lp <= ls && strcmp(s + ls - lp, p) == 0; }
static char* mfl_charat(const char* s, int64_t i) { int64_t n = mfl_strlen_cached(s); if (i < 0 || i >= n) return mfl_dup(""); char* r = mfl_alloc(2); r[0] = s[i]; r[1] = 0; return r; }
static char* mfl_to_upper(const char* s) { size_t n = strlen(s); char* r = mfl_alloc(n + 1); for (size_t i = 0; i < n; i++) r[i] = toupper((unsigned char)s[i]); r[n] = 0; return r; }
static char* mfl_to_lower(const char* s) { size_t n = strlen(s); char* r = mfl_alloc(n + 1); for (size_t i = 0; i < n; i++) r[i] = tolower((unsigned char)s[i]); r[n] = 0; return r; }
static char* mfl_trim(const char* s) {
    while (*s && isspace((unsigned char)*s)) s++;
    int64_t n = strlen(s);
    while (n > 0 && isspace((unsigned char)s[n-1])) n--;
    char* r = mfl_alloc(n + 1); memcpy(r, s, n); r[n] = 0; return r;
}
static char* mfl_replace(const char* s, const char* old, const char* neww) {
    size_t lo = strlen(old);
    if (lo == 0) return mfl_dup(s);
    size_t ln = strlen(neww), cnt = 0;
    const char* t = s; while ((t = strstr(t, old))) { cnt++; t += lo; }
    char* r = mfl_alloc(strlen(s) + cnt * (ln > lo ? ln - lo : 0) + 1);
    char* w = r; const char* p = s;
    while (1) { const char* f = strstr(p, old); if (!f) { strcpy(w, p); break; }
        memcpy(w, p, f - p); w += f - p; memcpy(w, neww, ln); w += ln; p = f + lo; }
    return r;
}
static mfl_slice mfl_split(const char* s, const char* sep) {
    mfl_slice out = {0};
    size_t ls = strlen(sep);
    if (ls == 0) { int64_t n = strlen(s);
        for (int64_t i = 0; i < n; i++) { char* c = mfl_alloc(2); c[0] = s[i]; c[1] = 0; out = mfl_append(out, &c, sizeof(char*)); }
        return out; }
    const char* p = s;
    while (1) { const char* f = strstr(p, sep);
        if (!f) { char* piece = mfl_dup(p); out = mfl_append(out, &piece, sizeof(char*)); break; }
        size_t len = f - p; char* piece = mfl_alloc(len + 1); memcpy(piece, p, len); piece[len] = 0;
        out = mfl_append(out, &piece, sizeof(char*)); p = f + ls; }
    return out;
}
static char* mfl_join(mfl_slice xs, const char* sep) {
    if (xs.len == 0) return mfl_dup("");
    char** parts = (char**)xs.data;
    size_t ls = strlen(sep), total = 0;
    for (int64_t i = 0; i < xs.len; i++) total += strlen(mfl_s(parts[i]));
    total += ls * (size_t)(xs.len - 1);
    char* r = mfl_alloc(total + 1);
    char* w = r;
    for (int64_t i = 0; i < xs.len; i++) {
        if (i > 0) { memcpy(w, sep, ls); w += ls; }
        const char* p = mfl_s(parts[i]);
        size_t lp = strlen(p);
        memcpy(w, p, lp); w += lp;
    }
    *w = 0;
    return r;
}

/* read one line from stdin (without the trailing newline); "" at EOF */
static char* mfl_input(void) {
    size_t cap = 128, len = 0;
    char* buf = mfl_alloc(cap);
    int c;
    while ((c = getchar()) != EOF && c != '\n') {
        if (len + 1 >= cap) { cap *= 2; buf = mfl_realloc(buf, cap); }
        buf[len++] = (char)c;
    }
    buf[len] = 0;
    return buf;
}
/* read all of stdin verbatim until EOF (no line splitting). Exact for text;
   an embedded NUL would truncate the string view (machin strings are C strings). */
static char* mfl_read_stdin(void) {
    if (mfl_rr_mode == 2) { size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L); char* a = mfl_dup_arena(s, L); free(s); return a; }
    size_t cap = 65536, len = 0;
    char* buf = (char*)malloc(cap);
    for (;;) {
        size_t want = cap - len - 1;
        if (want > 65536) want = 65536; /* bounded per-read so an active reader signals progress often */
        mfl_dl_io_park(1);
        size_t n = fread(buf + len, 1, want, stdin);
        mfl_dl_io_park(0);
        if (n == 0) break;
        mfl_dl_note(); /* got data = progress; only a stalled read parks with no progress */
        len += n;
        if (len + 1 >= cap) { cap *= 2; buf = (char*)realloc(buf, cap); }
    }
    char* r = mfl_dup_arena(buf, len);
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes(buf, len);   /* record the exact input */
    free(buf);
    return r;
}

/* command-line arguments, environment, and wall-clock time */
static int mfl_argc = 0;
static char** mfl_argv = NULL;
static mfl_slice mfl_args(void) {
    mfl_slice s = { mfl_argc ? mfl_alloc(mfl_argc * sizeof(char*)) : NULL, mfl_argc, mfl_argc };
    for (int i = 0; i < mfl_argc; i++) ((char**)s.data)[i] = mfl_argv[i];
    return s;
}
static char* mfl_env(const char* k) { char* v = getenv(k); return v ? v : ""; }
static int64_t mfl_now(void) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    int64_t v = (int64_t)time(NULL);
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(v);
    return v;
}
static int64_t mfl_now_ms(void) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    struct timeval tv; gettimeofday(&tv, NULL);
    int64_t v = (int64_t)tv.tv_sec * 1000 + tv.tv_usec / 1000;
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(v);
    return v;
}
/* monotonic, for measuring durations; the zero point is unspecified. Recorded
   like now_ms so a replay sees the same durations. */
static int64_t mfl_mono_ns(void) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    struct timespec ts; clock_gettime(CLOCK_MONOTONIC, &ts);
    int64_t v = (int64_t)ts.tv_sec * 1000000000 + ts.tv_nsec;
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(v);
    return v;
}
/* decompose a Unix timestamp (local time) into
   [year, month(1-12), day(1-31), hour, minute, second, weekday(0=Sun), yearday(1-366)] */
static mfl_slice mfl_time_fields(int64_t unix) {
    time_t t = (time_t)unix;
    struct tm tmv;
    localtime_r(&t, &tmv);
    int64_t v[8] = { tmv.tm_year + 1900, tmv.tm_mon + 1, tmv.tm_mday,
        tmv.tm_hour, tmv.tm_min, tmv.tm_sec, tmv.tm_wday, tmv.tm_yday + 1 };
    mfl_slice s = { mfl_alloc(8 * sizeof(int64_t)), 8, 8 };
    memcpy(s.data, v, sizeof(v));
    return s;
}
/* format a Unix timestamp (local time) with a strftime(3) pattern:
   %Y %m %d %H %M %S %A %a %B %b %p %j %z %Z %F %T ... ("" if it overflows) */
static char* mfl_time_format(int64_t unix, const char* fmt) {
    time_t t = (time_t)unix;
    struct tm tmv;
    localtime_r(&t, &tmv);
    char buf[512];
    size_t n = strftime(buf, sizeof(buf), fmt, &tmv);
    char* out = mfl_alloc(n + 1);
    memcpy(out, buf, n);
    out[n] = 0;
    return out;
}
/* construct a Unix timestamp from calendar fields (local time, the inverse of
   time_fields): mktime normalizes out-of-range fields (e.g. day 32 rolls over)
   and resolves DST via tm_isdst=-1. */
static int64_t mfl_time_make(int64_t y, int64_t mo, int64_t d, int64_t h, int64_t mi, int64_t s) {
    struct tm tmv;
    memset(&tmv, 0, sizeof(tmv));
    tmv.tm_year = (int)(y - 1900);
    tmv.tm_mon = (int)(mo - 1);
    tmv.tm_mday = (int)d;
    tmv.tm_hour = (int)h;
    tmv.tm_min = (int)mi;
    tmv.tm_sec = (int)s;
    tmv.tm_isdst = -1;
    return (int64_t)mktime(&tmv);
}
/* like time_format but in UTC (gmtime): the form .ics / RFC-3339 timestamps want. */
static char* mfl_time_format_utc(int64_t unix, const char* fmt) {
    time_t t = (time_t)unix;
    struct tm tmv;
    gmtime_r(&t, &tmv);
    char buf[512];
    size_t n = strftime(buf, sizeof(buf), fmt, &tmv);
    char* out = mfl_alloc(n + 1);
    memcpy(out, buf, n);
    out[n] = 0;
    return out;
}
static int64_t mfl_parse_int(const char* s) { return (int64_t)strtoll(s, NULL, 10); }
static double mfl_parse_float(const char* s) { return strtod(s, NULL); }

/* file system: read/write whole files, list a directory, make a directory */

/* fopen(dir, "rb") SUCCEEDS on Linux (opening a directory read-only is legal
   at the syscall level), but ftell() on it returns LONG_MAX (not -1) rather
   than failing — so the usual "if (n < 0) n = 0" guard never catches it, and
   the caller ends up trying to alloc ~9.2 exabytes. list_dir()'s entries can
   be subdirectories, so read_file/read_file_bytes on one of those is a real,
   easy-to-hit path, not a contrived one — check with stat() first. */
static int mfl_is_dir(const char* path) {
    struct stat st;
    return stat(path, &st) == 0 && S_ISDIR(st.st_mode);
}
static char* mfl_read_file(const char* path) {
    /* a file read is external input: recording its contents makes replay self-contained —
       it reproduces even after the original files are gone (the "mailable crash"). */
    if (mfl_rr_mode == 2) { size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L); char* a = mfl_dup_arena(s, L); free(s); return a; }
    if (mfl_is_dir(path)) { if (mfl_rr_mode == 1) mfl_rr_io_log_bytes("", 0); return mfl_dup(""); }
    FILE* f = mfl_fopen(path, "rb");
    if (!f) { if (mfl_rr_mode == 1) mfl_rr_io_log_bytes("", 0); return mfl_dup(""); }
    /* #668: procfs/sysfs report st_size 0 but yield bytes on read, so ftell is
       only a capacity hint — read to EOF in a growable buffer (also safe when a
       file grows between stat and read). */
    fseek(f, 0, SEEK_END); long n = ftell(f); fseek(f, 0, SEEK_SET);
    if (n < 0) n = 0;
    size_t cap = (size_t)n + 4096, len = 0;
    char* tmp = (char*)malloc(cap);
    for (;;) {
        if (len == cap) { cap *= 2; tmp = (char*)realloc(tmp, cap); }
        size_t r = fread(tmp + len, 1, cap - len, f);
        len += r;
        if (r == 0) break;
    }
    fclose(f);
    char* buf = mfl_alloc(len + 1);
    memcpy(buf, tmp, len); buf[len] = 0; free(tmp);
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes(buf, len);
    return buf;
}
static int64_t mfl_write_file(const char* path, const char* content) {
    FILE* f = mfl_fopen(path, "wb");
    if (!f) return -1;
    size_t len = strlen(content);
    size_t w = fwrite(content, 1, len, f);
    fclose(f); return (int64_t)w;
}
/* write raw bytes to a file, NUL-safe (length-driven) — for binary uploads/assets. */
static int64_t mfl_write_file_bytes(const char* path, mfl_bytes b) {
    FILE* f = mfl_fopen(path, "wb");
    if (!f) return -1;
    size_t w = b.len ? fwrite(b.data, 1, (size_t)b.len, f) : 0;
    fclose(f); return (int64_t)w;
}
/* raw region file I/O: dump/restore a memory region (ptr,nbytes) to/from a file
   with a single fwrite/fread. For large buffers that a bytes value cannot hold
   cheaply (e.g. a serialized KV cache). Returns bytes transferred, -1 on open. */
static int64_t mfl_write_file_raw(const char* path, int64_t ptr, int64_t nbytes) {
    FILE* f = mfl_fopen(path, "wb");
    if (!f) return -1;
    size_t w = nbytes > 0 ? fwrite((const void*)(intptr_t)ptr, 1, (size_t)nbytes, f) : 0;
    fclose(f);
    return (int64_t)w;
}
/* 64-bit file offsets: fseeko/off_t on POSIX, _fseeki64 on Windows. Plain fseek
   takes a long, which is 32-bit on Windows and would cap a file at 2 GB. */
#ifdef _WIN32
#define MFL_FSEEK(f,o,w) _fseeki64((f),(o),(w))
#define MFL_OFF_T __int64
#else
#define MFL_FSEEK(f,o,w) fseeko((f),(o),(w))
#define MFL_OFF_T off_t
#endif
/* write_file_at: write bytes at a byte OFFSET inside a file, creating it if absent
   and extending it (with a hole) when the offset is past the end. This is the
   positional write that lets a program fill a file out of order -- a torrent
   piece, a block in a paged store -- without buffering the whole file in memory.
   Opens "r+b" and falls back to "w+b" so a first write creates the file; returns
   the byte count written, -1 if the file cannot be opened or the seek fails. */
#ifdef _WIN32
static int64_t mfl_write_file_at(const char* path, int64_t off, mfl_bytes b) {
    if (off < 0) return -1;
    FILE* f = mfl_fopen(path, "r+b");
    if (!f) f = mfl_fopen(path, "w+b"); /* not atomic: two first writers can race here (#816) */
    if (!f) return -1;
    if (MFL_FSEEK(f, (MFL_OFF_T)off, SEEK_SET) != 0) { fclose(f); return -1; }
    size_t w = b.len ? fwrite(b.data, 1, (size_t)b.len, f) : 0;
    fclose(f);
    return (int64_t)w;
}
#else
/* POSIX: open(O_CREAT) WITHOUT O_TRUNC plus pwrite, so several goroutines making the
   first write to a not-yet-existing file never truncate each other's data (#816: the
   old "r+b" then "w+b" fallback truncated whatever another writer had already put
   there). pwrite also carries its own offset, so distinct-offset writers need no lock. */
static int64_t mfl_write_file_at(const char* path, int64_t off, mfl_bytes b) {
    if (off < 0) return -1;
    int fd = open(path, O_RDWR | O_CREAT | MFL_O_CLOEXEC, 0666);
    if (fd < 0) return -1;
    int64_t done = 0;
    while (done < (int64_t)b.len) {
        ssize_t n = pwrite(fd, b.data + done, (size_t)(b.len - done), (off_t)(off + done));
        if (n < 0) { if (errno == EINTR) continue; close(fd); return -1; }
        if (n == 0) break;
        done += n;
    }
    close(fd);
    return done;
}
#endif
static int64_t mfl_read_file_raw(const char* path, int64_t ptr, int64_t nbytes) {
    FILE* f = mfl_fopen(path, "rb");
    if (!f) return -1;
    size_t r = nbytes > 0 ? fread((void*)(intptr_t)ptr, 1, (size_t)nbytes, f) : 0;
    fclose(f);
    return (int64_t)r;
}
/* delete a file (0 on success, -1 on error) — e.g. removing a stored upload. */
static int64_t mfl_remove_file(const char* path) { return remove(path) == 0 ? 0 : -1; }
/* rename a file (0 ok, -1 error) -- atomic on one filesystem, and it replaces an existing
   target. The stage-then-swap primitive: write <dest>.tmp, then rename it over <dest>, so a
   reader sees the old file or the new one, never half of either. On POSIX the target may be
   a running binary (the directory entry moves; the process keeps its inode), which a
   truncating write cannot do (ETXTBSY). Windows' rename refuses an existing target, so
   there it is MoveFileExA with MOVEFILE_REPLACE_EXISTING. (#818) */
static int64_t mfl_rename_file(const char* from, const char* to) {
#ifdef _WIN32
    return MoveFileExA(from, to, MOVEFILE_REPLACE_EXISTING) ? 0 : -1;
#else
    return rename(from, to) == 0 ? 0 : -1;
#endif
}
/* fsync a path — the missing half of durability. write_file returns when the
   data is in the page cache, so a power loss can still lose it; fsync returns
   only once the storage device has it.

   Works on a DIRECTORY too, which is not a detail: creating or renaming a file
   is a directory modification, so a fully-synced file can still vanish after a
   crash if its directory entry never reached the disk. The durable-write recipe
   is therefore write -> fsync(file) -> fsync(dirname). A directory must be
   opened read-only (O_RDONLY); opening it for write fails with EISDIR.

   Returns 0 on success, -1 on error. EINVAL is reported as success: some
   filesystems reject fsync on a directory fd, and there the directory entry is
   not the thing at risk. */
static int64_t mfl_fsync(const char* path) {
    int fd = open(path, O_RDONLY | MFL_O_CLOEXEC);
    if (fd < 0) return -1;
    int r = fsync(fd);
    int e = errno;
    close(fd);
    if (r == 0) return 0;
    if (e == EINVAL) return 0;
    return -1;
}
/* Streaming subprocess pipes: proc_spawn runs a shell command with its stdin and
   stdout connected to pipes (stderr is inherited), unlike exec which buffers the
   whole run. Handles are small positive ints (-1 = failure). proc_read_line keeps
   the trailing newline, so "" means EOF. POSIX only; Windows and wasm builds
   return -1 (wasi-libc has no fork/pipe/waitpid — same guard class as #463). */
#if !defined(__wasm__) && !defined(_WIN32)
#include <signal.h>
#include <sys/wait.h>
#define MFL_MAXPROC 64
static struct { pid_t pid; int wfd, rfd; char buf[4096]; int pos, n; } mfl_procs[MFL_MAXPROC + 1];
/* environ for posix_spawn's envp: the BSD/macOS SDKs do not declare it (the
   symbol lives in the main executable there), so resolve it via _NSGetEnviron;
   elsewhere the unistd.h declaration (or this extern) provides it. */
static char** mfl_environ(void) {
#if defined(__APPLE__)
    return *_NSGetEnviron();
#else
    extern char **environ;
    return environ;
#endif
}
/* Process spawning goes through posix_spawn + waitpid, never system()/fork():
   POSIX requires posix_spawn NOT to run pthread_atfork child handlers while
   fork() does, and in a threaded host process (an SDL window, a JVM-embedded
   library) a child handler that touches a lock a sibling thread held at fork
   time wedges the child before exec — the spawner then waits on it forever.
   That is #954: exec()/system() inside a goroutine never returned on the SDL
   host while the same call on the main thread did. The child is /bin/sh -c,
   exactly what system() runs; the return is the raw wait status system()
   returns, or -1 when the spawn or the wait itself fails. */
#ifndef MFL_NO_POSIX_SPAWN
/* system() ignores SIGINT/SIGQUIT in the parent while it waits (so Ctrl-C kills the child,
   not the host); keep that. Dispositions are process-wide and calls overlap across
   goroutines, so save/ignore on the first waiter and restore on the last. */
static pthread_mutex_t mfl_sig_mu = PTHREAD_MUTEX_INITIALIZER;
static int mfl_sig_refs = 0;
static struct sigaction mfl_sig_old_int, mfl_sig_old_quit;
static void mfl_sig_enter(void) {
    pthread_mutex_lock(&mfl_sig_mu);
    if (mfl_sig_refs++ == 0) {
        struct sigaction ign;
        memset(&ign, 0, sizeof ign);
        ign.sa_handler = SIG_IGN;
        sigemptyset(&ign.sa_mask);
        sigaction(SIGINT, &ign, &mfl_sig_old_int);
        sigaction(SIGQUIT, &ign, &mfl_sig_old_quit);
    }
    pthread_mutex_unlock(&mfl_sig_mu);
}
static void mfl_sig_leave(void) {
    pthread_mutex_lock(&mfl_sig_mu);
    if (--mfl_sig_refs == 0) {
        sigaction(SIGINT, &mfl_sig_old_int, NULL);
        sigaction(SIGQUIT, &mfl_sig_old_quit, NULL);
    }
    pthread_mutex_unlock(&mfl_sig_mu);
}
static int mfl_spawn_wait(char* const argv[]) {
    mfl_sig_enter();
    posix_spawnattr_t attr;
    posix_spawnattr_t* ap = NULL;
    if (posix_spawnattr_init(&attr) == 0) {
        sigset_t defs;
        sigemptyset(&defs);
        sigaddset(&defs, SIGCHLD); /* the child's own children must not be auto-reaped */
        /* the child runs with default INT/QUIT unless they were ignored before the call */
        if (mfl_sig_old_int.sa_handler != SIG_IGN) sigaddset(&defs, SIGINT);
        if (mfl_sig_old_quit.sa_handler != SIG_IGN) sigaddset(&defs, SIGQUIT);
        posix_spawnattr_setsigdefault(&attr, &defs);
        posix_spawnattr_setflags(&attr, POSIX_SPAWN_SETSIGDEF);
        ap = &attr;
    }
    pid_t pid = 0;
    int rc = posix_spawn(&pid, "/bin/sh", NULL, ap, argv, mfl_environ());
    if (ap) posix_spawnattr_destroy(&attr);
    int st = 0;
    if (rc != 0) st = -1;
    else {
        pid_t w;
        do { w = waitpid(pid, &st, 0); } while (w < 0 && errno == EINTR);
        if (w < 0) st = -1;
    }
    mfl_sig_leave();
    return st;
}
#else
static int mfl_spawn_wait(char* const argv[]) { return system(argv[2]); }
#endif
static int64_t mfl_proc_spawn(const char* cmd) {
    int h = 1;
    while (h <= MFL_MAXPROC && mfl_procs[h].pid) h++;
    if (h > MFL_MAXPROC) return -1;
    int in[2], out[2];
    if (pipe(in) < 0) return -1;
    if (pipe(out) < 0) { close(in[0]); close(in[1]); return -1; }
    signal(SIGPIPE, SIG_IGN);
    fflush(NULL);
#ifdef MFL_NO_POSIX_SPAWN
    pid_t pid = fork();
    if (pid < 0) { close(in[0]); close(in[1]); close(out[0]); close(out[1]); return -1; }
    if (pid == 0) {
        dup2(in[0], 0); dup2(out[1], 1);
        close(in[0]); close(in[1]); close(out[0]); close(out[1]);
        for (int i = 1; i <= MFL_MAXPROC; i++) if (mfl_procs[i].pid) { close(mfl_procs[i].wfd); close(mfl_procs[i].rfd); }
        execl("/bin/sh", "sh", "-c", cmd, (char*)NULL);
        _exit(127);
    }
#else
    /* File actions give the child the fd layout the fork+dup2 child had:
       stdin=in[0], stdout=out[1], every other pipe end and every live proc's
       fds closed. */
    posix_spawn_file_actions_t fa;
    if (posix_spawn_file_actions_init(&fa) != 0) {
        close(in[0]); close(in[1]); close(out[0]); close(out[1]); return -1;
    }
    int far = 0;
    far |= posix_spawn_file_actions_adddup2(&fa, in[0], 0);
    far |= posix_spawn_file_actions_adddup2(&fa, out[1], 1);
    far |= posix_spawn_file_actions_addclose(&fa, in[0]);
    far |= posix_spawn_file_actions_addclose(&fa, in[1]);
    far |= posix_spawn_file_actions_addclose(&fa, out[0]);
    far |= posix_spawn_file_actions_addclose(&fa, out[1]);
    for (int i = 1; i <= MFL_MAXPROC; i++) {
        if (mfl_procs[i].pid) {
            far |= posix_spawn_file_actions_addclose(&fa, mfl_procs[i].wfd);
            far |= posix_spawn_file_actions_addclose(&fa, mfl_procs[i].rfd);
        }
    }
    if (far != 0) {
        posix_spawn_file_actions_destroy(&fa);
        close(in[0]); close(in[1]); close(out[0]); close(out[1]); return -1;
    }
    char* av[] = { "sh", "-c", (char*)cmd, NULL };
    pid_t pid = 0;
    int rc = posix_spawn(&pid, "/bin/sh", &fa, NULL, av, mfl_environ());
    posix_spawn_file_actions_destroy(&fa);
    if (rc != 0) { close(in[0]); close(in[1]); close(out[0]); close(out[1]); return -1; }
#endif
    close(in[0]); close(out[1]);
    mfl_procs[h].pid = pid; mfl_procs[h].wfd = in[1]; mfl_procs[h].rfd = out[0];
    mfl_procs[h].pos = mfl_procs[h].n = 0;
    return h;
}
static int mfl_proc_ok(int64_t h) { return h >= 1 && h <= MFL_MAXPROC && mfl_procs[h].pid; }
static int64_t mfl_proc_write(int64_t h, mfl_bytes b) {
    if (!mfl_proc_ok(h) || mfl_procs[h].wfd < 0) return -1;
    int64_t off = 0;
    while (off < b.len) {
        ssize_t w = write(mfl_procs[h].wfd, b.data + off, (size_t)(b.len - off));
        if (w < 0) { if (errno == EINTR) continue; return -1; }
        off += w;
    }
    return 0;
}
static int64_t mfl_proc_close_stdin(int64_t h) {
    if (!mfl_proc_ok(h) || mfl_procs[h].wfd < 0) return -1;
    close(mfl_procs[h].wfd); mfl_procs[h].wfd = -1;
    return 0;
}
static const char* mfl_proc_read_line(int64_t h) {
    size_t cap = 128, len = 0;
    char* out = (char*)mfl_alloc(cap);
    out[0] = 0;
    if (!mfl_proc_ok(h)) return out;
    for (;;) {
        if (mfl_procs[h].pos >= mfl_procs[h].n) {
            ssize_t r = read(mfl_procs[h].rfd, mfl_procs[h].buf, sizeof mfl_procs[h].buf);
            if (r < 0 && errno == EINTR) continue;
            if (r <= 0) break;
            mfl_procs[h].pos = 0; mfl_procs[h].n = (int)r;
        }
        char c = mfl_procs[h].buf[mfl_procs[h].pos++];
        if (len + 2 > cap) { char* o2 = (char*)mfl_alloc(cap * 2); memcpy(o2, out, len); out = o2; cap *= 2; }
        out[len++] = c; out[len] = 0;
        if (c == '\n') break;
    }
    return out;
}
static int64_t mfl_proc_kill(int64_t h) {
    if (!mfl_proc_ok(h)) return -1;
    return kill(mfl_procs[h].pid, SIGTERM) == 0 ? 0 : -1;
}
static int64_t mfl_proc_wait(int64_t h) {
    if (!mfl_proc_ok(h)) return -1;
    if (mfl_procs[h].wfd >= 0) close(mfl_procs[h].wfd);
    int st = 0;
    while (waitpid(mfl_procs[h].pid, &st, 0) < 0 && errno == EINTR) {}
    close(mfl_procs[h].rfd);
    mfl_procs[h].pid = 0;
    if (WIFEXITED(st)) return WEXITSTATUS(st);
    if (WIFSIGNALED(st)) return 128 + WTERMSIG(st);
    return -1;
}
#else
static int64_t mfl_proc_spawn(const char* cmd) { (void)cmd; return -1; }
static int64_t mfl_proc_write(int64_t h, mfl_bytes b) { (void)h; (void)b; return -1; }
static int64_t mfl_proc_close_stdin(int64_t h) { (void)h; return -1; }
static const char* mfl_proc_read_line(int64_t h) { (void)h; return ""; }
static int64_t mfl_proc_kill(int64_t h) { (void)h; return -1; }
static int64_t mfl_proc_wait(int64_t h) { (void)h; return -1; }
#endif
/* read a file's raw bytes (NUL-safe, unlike read_file which returns a C string).
   Empty bytes if the file can't be opened. */
static mfl_bytes mfl_read_file_bytes(const char* path) {
    mfl_bytes b; b.len = 0; b.data = (uint8_t*)mfl_alloc(1);
    /* same rationale as mfl_read_file: record the raw bytes for a self-contained replay. */
    if (mfl_rr_mode == 2) {
        size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L);
        b.data = (uint8_t*)mfl_alloc(L ? L : 1); b.len = (int64_t)L;
        if (L) memcpy(b.data, s, L); free(s); return b;
    }
    if (mfl_is_dir(path)) { if (mfl_rr_mode == 1) mfl_rr_io_log_bytes("", 0); return b; }
    FILE* f = mfl_fopen(path, "rb");
    if (!f) { if (mfl_rr_mode == 1) mfl_rr_io_log_bytes("", 0); return b; }
    /* #668: same read-to-EOF loop as mfl_read_file — procfs/sysfs files report
       size 0 but yield bytes on read. */
    fseek(f, 0, SEEK_END); long n = ftell(f); fseek(f, 0, SEEK_SET);
    if (n < 0) n = 0;
    size_t cap = (size_t)n + 4096, len = 0;
    uint8_t* tmp = (uint8_t*)malloc(cap);
    for (;;) {
        if (len == cap) { cap *= 2; tmp = (uint8_t*)realloc(tmp, cap); }
        size_t r = fread(tmp + len, 1, cap - len, f);
        len += r;
        if (r == 0) break;
    }
    fclose(f);
    b.data = (uint8_t*)mfl_alloc(len ? len : 1);
    if (len) memcpy(b.data, tmp, len);
    b.len = (int64_t)len;
    free(tmp);
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes((char*)b.data, (size_t)b.len);
    return b;
}
/* read_file_at: read nbytes starting at a byte OFFSET -- the positional read, and
   the missing mirror of write_file_at. Pulling one range out of a large file with
   read_file_bytes costs a copy of the WHOLE file, so a scan over N ranges of one
   file is quadratic in its size (verifying a 264 MB torrent piece by piece read
   279 GB and was OOM-killed). This reads only the range asked for.
   Short reads are normal at EOF; empty bytes on any error. */
static mfl_bytes mfl_read_file_at(const char* path, int64_t off, int64_t nbytes) {
    mfl_bytes b; b.len = 0; b.data = (uint8_t*)mfl_alloc(1);
    /* same rationale as mfl_read_file_bytes: record the bytes for a replay. */
    if (mfl_rr_mode == 2) {
        size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L);
        b.data = (uint8_t*)mfl_alloc(L ? L : 1); b.len = (int64_t)L;
        if (L) memcpy(b.data, s, L); free(s); return b;
    }
    if (off < 0 || nbytes <= 0 || mfl_is_dir(path)) { if (mfl_rr_mode == 1) mfl_rr_io_log_bytes("", 0); return b; }
    FILE* f = mfl_fopen(path, "rb");
    if (!f) { if (mfl_rr_mode == 1) mfl_rr_io_log_bytes("", 0); return b; }
    if (MFL_FSEEK(f, (MFL_OFF_T)off, SEEK_SET) != 0) { fclose(f); if (mfl_rr_mode == 1) mfl_rr_io_log_bytes("", 0); return b; }
    b.data = (uint8_t*)mfl_alloc((size_t)nbytes);
    b.len = (int64_t)fread(b.data, 1, (size_t)nbytes, f);
    fclose(f);
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes((char*)b.data, (size_t)b.len);
    return b;
}
static mfl_slice mfl_list_dir(const char* path) {
    mfl_slice out = {0};
    DIR* d = opendir(path);
    if (!d) return out;
#if defined(FD_CLOEXEC) && !defined(_WIN32) && !defined(__wasm__)
    fcntl(dirfd(d), F_SETFD, FD_CLOEXEC);
#endif
    struct dirent* e;
    while ((e = readdir(d))) {
        if (strcmp(e->d_name, ".") == 0 || strcmp(e->d_name, "..") == 0) continue;
        char* name = mfl_dup(e->d_name);
        out = mfl_append(out, &name, sizeof(char*));
    }
    closedir(d); return out;
}
static int64_t mfl_mkdir(const char* path) {
#ifdef _WIN32
    int r = mkdir(path);          /* Windows mkdir() takes no mode argument */
#else
    int r = mkdir(path, 0755);
#endif
    if (r < 0 && errno == EEXIST) return 0;
    return r;
}
/* stat / is_dir / file_size / is_symlink — the metadata half of file I/O.

   MFL could list a directory (list_dir) and read a file, but could not ask what
   an entry IS. That made a recursive walk impossible to write safely: every
   list_dir() entry may be a subdirectory, and read_file_bytes on a directory is
   not a meaningful read. Any tool that walks a tree — a scanner, a bundler, a
   size auditor — needs this before it needs anything else.

   stat() answers all three questions in ONE syscall and follows symlinks, like
   Go's os.Stat. kind: 0 missing, 1 regular file, 2 directory, 3 other (device,
   socket, fifo). size is -1 when the path cannot be stat'd, so a caller that
   ignores kind still sees failure. mtime is Unix seconds.

   is_symlink() is the exception: it uses lstat, because a walker that follows
   links needs to detect them to avoid an infinite cycle (a/link -> a). Without
   it the other three are not enough to write a terminating walk. */
typedef struct { int64_t kind; int64_t size; int64_t mtime; } mfl_stat_result;
static mfl_stat_result mfl_stat(const char* path) {
    mfl_stat_result R; R.kind = 0; R.size = -1; R.mtime = 0;
    struct stat st;
    if (stat(path, &st) != 0) return R;
    if (S_ISDIR(st.st_mode)) R.kind = 2;
    else if (S_ISREG(st.st_mode)) R.kind = 1;
    else R.kind = 3;
    R.size = (int64_t)st.st_size;
    R.mtime = (int64_t)st.st_mtime;
    return R;
}
/* is_dir reuses the existing mfl_is_dir helper defined above (the guard that
   keeps read_file from fopen'ing a directory) — same semantics, one definition. */
static int64_t mfl_file_size(const char* path) {
    struct stat st;
    if (stat(path, &st) != 0) return -1;
    return (int64_t)st.st_size;
}
static int mfl_is_symlink(const char* path) {
#if defined(_WIN32) || !defined(S_ISLNK)
    /* Windows has no lstat/S_ISLNK; report "not a symlink" rather than fail so a
       walk still terminates (it just cannot detect a junction). */
    (void)path; return 0;
#else
    struct stat st;
    return (lstat(path, &st) == 0 && S_ISLNK(st.st_mode)) ? 1 : 0;
#endif
}
#ifndef __wasm__
/* run a shell command, return its exit code (-1 if it could not be launched). For
   process orchestration — e.g. spawning a detached daemon with a trailing "&".
   POSIX goes through mfl_spawn_wait (posix_spawn), not system(): see its comment
   for why fork-based spawning can wedge inside a threaded host (#954). */
static int64_t mfl_system(const char* cmd) {
#ifdef _WIN32
    int r = system(cmd);
    if (r == -1) return -1;
    return (int64_t)r;                 /* Windows system() returns the exit code directly (no wait-status encoding) */
#else
    char* av[] = { "sh", "-c", (char*)cmd, NULL };
    int st = mfl_spawn_wait(av);
    if (st < 0) return -1;
    return (int64_t)WEXITSTATUS(st);
#endif
}
/* run a shell command and capture its output: returns (exit_code, stdout, stderr).
   The command runs via /bin/sh in a subshell with stdout/stderr redirected to temp
   files (so there is no pipe-buffer deadlock), then both are read back. Captured
   text is NUL-terminated — a command producing binary output should redirect it to
   a file itself (e.g. mongodump --archive piped to gzip > out.gz). */
typedef struct { int64_t code; char* out; char* err; } mfl_exec_result;
/* a mkstemp template under $TMPDIR, else /tmp (#725): Android has no /tmp.
   Windows keeps /tmp, as before. malloc'd; NULL if out of memory. */
static char* mfl_exec_template(void) {
    const char* dir = NULL;
#ifndef _WIN32
    dir = getenv("TMPDIR");
#endif
    if (!dir || !*dir) dir = "/tmp";
    size_t n = strlen(dir) + sizeof "/mfl-exec-XXXXXX";
    char* t = (char*)malloc(n);
    if (t) snprintf(t, n, "%s/mfl-exec-XXXXXX", dir);
    return t;
}
/* a path as one shell word: $TMPDIR is data, never shell code. malloc'd. */
static char* mfl_exec_word(const char* s) {
#ifdef _WIN32
    return strdup(s); /* cmd.exe does not treat ' as a quote; the path is fixed there */
#else
    char* r = (char*)malloc(strlen(s) * 4 + 3);
    if (!r) return NULL;
    size_t j = 0;
    r[j++] = '\'';
    for (; *s; s++) {
        if (*s == '\'') { memcpy(r + j, "'\\''", 4); j += 4; } /* close, literal quote, reopen */
        else r[j++] = *s;
    }
    r[j++] = '\''; r[j] = 0;
    return r;
#endif
}
static mfl_exec_result mfl_exec(const char* cmd) {
    mfl_exec_result R; R.code = -1; R.out = mfl_dup(""); R.err = mfl_dup("");
    char* op = mfl_exec_template();
    char* ep = mfl_exec_template();
    if (!op || !ep) { free(op); free(ep); return R; }
    int fo = mkstemp(op); if (fo < 0) { free(op); free(ep); return R; } close(fo);
    int fe = mkstemp(ep); if (fe < 0) { unlink(op); free(op); free(ep); return R; } close(fe);
    char* qo = mfl_exec_word(op);
    char* qe = mfl_exec_word(ep);
    size_t n = strlen(cmd) + (qo ? strlen(qo) : 0) + (qe ? strlen(qe) : 0) + 16;
    char* full = qo && qe ? (char*)malloc(n) : NULL;
    if (full) {
        snprintf(full, n, "( %s ) >%s 2>%s", cmd, qo, qe);
#ifdef _WIN32
        int r = system(full);
        R.code = (r == -1) ? -1 : (int64_t)r;
#else
        char* av[] = { "sh", "-c", full, NULL };
        int st = mfl_spawn_wait(av);
        R.code = (st < 0) ? -1 : (int64_t)WEXITSTATUS(st);
#endif
        R.out = mfl_read_file(op);
        R.err = mfl_read_file(ep);
        free(full);
    }
    unlink(op); unlink(ep);
    free(qo); free(qe); free(op); free(ep);
    return R;
}
#endif

/* copy n bytes into a fresh NUL-terminated arena string */
static char* mfl_dup_arena(const char* s, size_t n) {
    char* r = (char*)mfl_alloc(n + 1);
    if (n) memcpy(r, s, n);
    r[n] = 0;
    return r;
}

/* ---- JSON path query (json_get) ----
   A non-allocating scanner: it walks the document following a jq-style path
   (.key, [index], chained) and returns the located value's raw JSON text. No
   tree is built — values not on the path are skipped, respecting nesting and
   string escapes (unlike naive substring search). */
typedef struct { char* value; char* err; } mfl_json_result;

static const char* mfl_jq_ws(const char* p) {
    while (*p == ' ' || *p == '\t' || *p == '\n' || *p == '\r') p++;
    return p;
}
static const char* mfl_jq_str(const char* p) { /* p at opening quote -> past closing */
    if (*p != '"') return NULL;
    p++;
    while (*p) {
        if (*p == '\\') { p++; if (!*p) return NULL; p++; continue; }
        if (*p == '"') return p + 1;
        p++;
    }
    return NULL;
}
static const char* mfl_jq_val(const char* p) { /* skip one value -> just past it */
    p = mfl_jq_ws(p);
    if (*p == '"') return mfl_jq_str(p);
    if (*p == '{' || *p == '[') {
        char open = *p, close = open == '{' ? '}' : ']';
        p = mfl_jq_ws(p + 1);
        if (*p == close) return p + 1;
        for (;;) {
            if (open == '{') {
                p = mfl_jq_ws(p);
                p = mfl_jq_str(p); if (!p) return NULL;
                p = mfl_jq_ws(p);
                if (*p != ':') return NULL;
                p++;
            }
            p = mfl_jq_val(p); if (!p) return NULL;
            p = mfl_jq_ws(p);
            if (*p == ',') { p++; continue; }
            if (*p == close) return p + 1;
            return NULL;
        }
    }
    if (*p == ',' || *p == '}' || *p == ']' || *p == 0) return NULL;
    while (*p && *p != ',' && *p != '}' && *p != ']' && *p != ' ' && *p != '\t' && *p != '\n' && *p != '\r') p++;
    return p;
}
static const char* mfl_jq_member(const char* p, const char* key, size_t keylen) {
    p = mfl_jq_ws(p);
    if (*p != '{') return NULL;
    p = mfl_jq_ws(p + 1);
    if (*p == '}') return NULL;
    for (;;) {
        p = mfl_jq_ws(p);
        if (*p != '"') return NULL;
        const char* ks = p + 1;
        const char* ke = mfl_jq_str(p); if (!ke) return NULL;
        size_t klen = (size_t)((ke - 1) - ks);
        p = mfl_jq_ws(ke);
        if (*p != ':') return NULL;
        const char* vs = mfl_jq_ws(p + 1);
        if (klen == keylen && memcmp(ks, key, keylen) == 0) return vs;
        const char* ve = mfl_jq_val(vs); if (!ve) return NULL;
        p = mfl_jq_ws(ve);
        if (*p == ',') { p++; continue; }
        return NULL;
    }
}
static const char* mfl_jq_elem(const char* p, long n) {
    p = mfl_jq_ws(p);
    if (*p != '[') return NULL;
    p = mfl_jq_ws(p + 1);
    if (*p == ']') return NULL;
    long i = 0;
    for (;;) {
        const char* vs = mfl_jq_ws(p);
        if (i == n) return vs;
        const char* ve = mfl_jq_val(vs); if (!ve) return NULL;
        p = mfl_jq_ws(ve);
        if (*p == ',') { p++; i++; continue; }
        return NULL;
    }
}
static mfl_json_result mfl_json_get(const char* json, const char* path) {
    mfl_json_result R;
    R.value = mfl_dup_arena("", 0);
    R.err = mfl_dup_arena("", 0);
    const char* cur = mfl_jq_ws(json);
    const char* p = path;
    while (*p) {
        if (*p == '.') {
            p++;
            const char* ks = p;
            while (*p && *p != '.' && *p != '[') p++;
            size_t klen = (size_t)(p - ks);
            if (klen == 0) continue;
            cur = mfl_jq_member(cur, ks, klen);
            if (!cur) { R.err = mfl_dup_arena("notfound", 8); return R; }
        } else if (*p == '[') {
            p++;
            char* endp;
            long idx = strtol(p, &endp, 10);
            if (endp == p || *endp != ']') { R.err = mfl_dup_arena("path", 4); return R; }
            p = endp + 1;
            cur = mfl_jq_elem(cur, idx);
            if (!cur) { R.err = mfl_dup_arena("notfound", 8); return R; }
        } else {
            R.err = mfl_dup_arena("path", 4);
            return R;
        }
    }
    const char* end = mfl_jq_val(cur);
    if (!end) { R.err = mfl_dup_arena("parse", 5); return R; }
    R.value = mfl_dup_arena(cur, (size_t)(end - cur));
    return R;
}
/* ---- json_valid: strict RFC 8259 check of the WHOLE input ----
   json_get only scans as far as its path, and parse never fails, so neither can
   tell a server that a body is malformed. Nesting is capped because the check
   (like parse) recurses on input that may be hostile. */
#define MFL_JSON_MAX_DEPTH 512
static int mfl_jv_utf8(const unsigned char* s) { /* length of one valid sequence, else 0 */
    unsigned char c = s[0], lo = 0x80, hi = 0xBF;
    int n, i;
    if (c >= 0xC2 && c <= 0xDF) n = 2;
    else if (c >= 0xE0 && c <= 0xEF) { n = 3; if (c == 0xE0) lo = 0xA0; if (c == 0xED) hi = 0x9F; }
    else if (c >= 0xF0 && c <= 0xF4) { n = 4; if (c == 0xF0) lo = 0x90; if (c == 0xF4) hi = 0x8F; }
    else return 0;
    if (s[1] < lo || s[1] > hi) return 0;
    for (i = 2; i < n; i++) if (s[i] < 0x80 || s[i] > 0xBF) return 0;
    return n;
}
static int mfl_jv_hex(char c) { return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'); }
static const char* mfl_jv_str(const char* p) {
    if (*p != '"') return NULL;
    p++;
    while (*p != '"') {
        unsigned char c = (unsigned char)*p;
        if (c < 0x20) return NULL; /* includes the terminating NUL */
        if (c == '\\') {
            char e = p[1];
            if (e == 'u') {
                int i;
                for (i = 2; i < 6; i++) if (!mfl_jv_hex(p[i])) return NULL;
                p += 6;
            } else if (e == '"' || e == '\\' || e == '/' || e == 'b' || e == 'f' || e == 'n' || e == 'r' || e == 't') p += 2;
            else return NULL;
        } else if (c < 0x80) p++;
        else {
            int n = mfl_jv_utf8((const unsigned char*)p);
            if (!n) return NULL;
            p += n;
        }
    }
    return p + 1;
}
static const char* mfl_jv_digits(const char* p) {
    if (*p < '0' || *p > '9') return NULL;
    while (*p >= '0' && *p <= '9') p++;
    return p;
}
static const char* mfl_jv_num(const char* p) {
    if (*p == '-') p++;
    if (*p == '0') p++;
    else if (!(p = mfl_jv_digits(p))) return NULL;
    if (*p == '.' && !(p = mfl_jv_digits(p + 1))) return NULL;
    if (*p == 'e' || *p == 'E') {
        p++;
        if (*p == '+' || *p == '-') p++;
        p = mfl_jv_digits(p);
    }
    return p;
}
static const char* mfl_jv_val(const char* p, int depth) {
    p = mfl_jq_ws(p);
    if (*p == '"') return mfl_jv_str(p);
    if (*p == '{' || *p == '[') {
        int obj = *p == '{';
        char close = obj ? '}' : ']';
        if (depth >= MFL_JSON_MAX_DEPTH) return NULL;
        p = mfl_jq_ws(p + 1);
        if (*p == close) return p + 1;
        for (;;) {
            if (obj) {
                p = mfl_jv_str(mfl_jq_ws(p)); if (!p) return NULL;
                p = mfl_jq_ws(p);
                if (*p != ':') return NULL;
                p++;
            }
            p = mfl_jv_val(p, depth + 1); if (!p) return NULL;
            p = mfl_jq_ws(p);
            if (*p == ',') { p++; continue; }
            return *p == close ? p + 1 : NULL;
        }
    }
    if (strncmp(p, "true", 4) == 0 || strncmp(p, "null", 4) == 0) return p + 4;
    if (strncmp(p, "false", 5) == 0) return p + 5;
    return mfl_jv_num(p);
}
static int mfl_json_valid(const char* s) {
    if (!s) return 0;
    const char* end = mfl_jv_val(s, 0);
    return end && *mfl_jq_ws(end) == 0;
}
`

// netRuntime is the POSIX socket layer (Go's net package, low-level): listen/
// accept/dial/read/write/close over TCP fds. Part of the always-on runtime for
// the native target; under the wasm target it is emitted only when the program
// actually calls one of these builtins (a frontend app that touches no sockets
// then references no POSIX networking symbols at all).
// sockCompatRuntime holds the POSIX/Windows socket portability shims shared by
// every runtime that touches a socket (net, TLS, WSS). On Windows a socket is a
// winsock2 SOCKET, not an fd: recv/send (not read/write), closesocket (not
// close), and WSAStartup must run once before the first socket call (#517).
const sockCompatRuntime = `/* socket portability shims (POSIX fd vs winsock2 SOCKET) — #517 */
#ifdef _WIN32
static void mfl_net_init(void) { static int mfl_ws = 0; if (!mfl_ws) { WSADATA w; WSAStartup(MAKEWORD(2, 2), &w); mfl_ws = 1; } }
#define MFL_CLOSESOCK(fd)      closesocket((SOCKET)(fd))
#define MFL_SOCK_READ(fd,b,n)  recv((SOCKET)(fd), (char*)(b), (int)(n), 0)
#define MFL_SOCK_WRITE(fd,b,n) send((SOCKET)(fd), (const char*)(b), (int)(n), 0)
#define MFL_SOCK_CLOEXEC       0
#define MFL_ACCEPT(fd)         accept((SOCKET)(fd), NULL, NULL)
#define MFL_SOCKET(d,t,p)      socket((d), (t), (p))
#ifndef SHUT_RDWR
#define SHUT_RDWR SD_BOTH      /* winsock names it differently (#847) */
#endif
#else
static void mfl_net_init(void) {}
#define MFL_CLOSESOCK(fd)      close((int)(fd))
#define MFL_SOCK_READ(fd,b,n)  read((int)(fd), (b), (n))
#define MFL_SOCK_WRITE(fd,b,n) write((int)(fd), (b), (n))
/* #823: every fd the runtime hands out is close-on-exec, like Go's net/os
   defaults — a system()/exec() child must not inherit a listening socket (a
   jailed child kept the port bound after its parent died). Winsock handles
   are non-inheritable already, so the flag is POSIX-only. */
#if defined(SOCK_CLOEXEC)
#define MFL_SOCK_CLOEXEC       SOCK_CLOEXEC
#define MFL_SOCKET(d,t,p)      socket((d), (t), (p))
#else
#define MFL_SOCK_CLOEXEC       0
/* no SOCK_CLOEXEC (macOS, the BSDs): socket() itself hands out an inheritable
   fd, so set FD_CLOEXEC on it directly — the same few-instructions window
   mfl_accept_cloexec accepts for accept() (#823, #852) */
static int mfl_socket_cloexec(int d, int t, int p) {
    int fd = socket(d, t, p);
#ifdef FD_CLOEXEC
    if (fd >= 0) fcntl(fd, F_SETFD, FD_CLOEXEC);
#endif
    return fd;
}
#define MFL_SOCKET(d,t,p)      mfl_socket_cloexec((d), (t), (p))
#endif
#if defined(__linux__) || defined(__ANDROID__)
#define MFL_ACCEPT(fd)         accept4((int)(fd), NULL, NULL, SOCK_CLOEXEC)
#else
/* no accept4 (macOS, the BSDs): the accepted fd is inheritable only for the
   few instructions before fcntl lands */
static int mfl_accept_cloexec(int fd) {
    int r = accept(fd, NULL, NULL);
#ifdef FD_CLOEXEC
    if (r >= 0) fcntl(r, F_SETFD, FD_CLOEXEC);
#endif
    return r;
}
#define MFL_ACCEPT(fd)         mfl_accept_cloexec(fd)
#endif
#endif
`

// resolverRuntime provides mfl_getaddrinfo/mfl_freeaddrinfo, the drop-in
// wrappers every socket runtime calls instead of getaddrinfo/freeaddrinfo.
// Normally they forward to libc. For a static glibc build — `machin build
// --static` adds -DMFL_STATIC — the libc resolver is unusable: getaddrinfo()
// dlopen()s NSS modules (libnss_files/libnss_dns) that link against the HOST's
// libc.so.6, and a host glibc older than the build's dies in the second
// libc's startup (SIGFPE in __libc_early_init) before the program can report
// anything (#764). On glibc only (__GLIBC__), the wrappers below therefore
// resolve names without NSS: numeric literals, /etc/hosts, then A/AAAA
// queries over UDP to the nameservers in /etc/resolv.conf — no dlopen, no
// second libc. musl needs none of this: its own resolver does no NSS, and
// __GLIBC__ is never defined for it, so it keeps the libc path.
const resolverRuntime = `/* name resolution wrappers (#764): mfl_getaddrinfo/mfl_freeaddrinfo
   stand in for getaddrinfo/freeaddrinfo at every runtime call site. See the
   Go-side comment for why the static-glibc path resolves names itself. */
#if defined(MFL_STATIC) && defined(__GLIBC__)
#define MFL_OWN_RESOLVER 1
#include <arpa/inet.h>
#include <poll.h>
#include <strings.h>
#include <sys/auxv.h>
#include <sys/random.h>
#endif

#ifdef MFL_OWN_RESOLVER

#define MFL_DNS_MAXNS      3
#define MFL_DNS_MAXADDR    8
#define MFL_DNS_MAXCAND    8
#define MFL_DNS_RCV_BUFSZ  4096
#define MFL_DNS_QUERY_MS   2000
#define MFL_DNS_TOTAL_MS   8000

typedef struct { int family; struct in_addr a4; struct in6_addr a6; } mfl_raddr;
typedef struct { int family; struct in_addr a4; struct in6_addr a6; } mfl_rns;

static int mfl_resolve(const char* node, const char* service,
                       const struct addrinfo* hints, struct addrinfo** res);
static void mfl_freeaddrinfo(struct addrinfo* res);

static int mfl_name_eq(const char* a, const char* b) {
    return strcasecmp(a, b) == 0;
}

/* MFL_HOSTS_FILE / MFL_RESOLV_CONF relocate the two config files — for images
   that keep them somewhere else, and for tests. Ignored in a setuid/setgid
   process, where the caller must not be able to redirect name resolution. */
static const char* mfl_resolver_env(const char* name) {
    return getauxval(AT_SECURE) ? NULL : getenv(name);
}
static const char* mfl_hosts_path(void) {
    const char* p = mfl_resolver_env("MFL_HOSTS_FILE");
    return (p && *p) ? p : "/etc/hosts";
}
static const char* mfl_resolv_path(void) {
    const char* p = mfl_resolver_env("MFL_RESOLV_CONF");
    return (p && *p) ? p : "/etc/resolv.conf";
}

/* /etc/hosts: files before dns, like nsswitch's default order. Only wanted
   families are collected so a later DNS pass never fights a hosts hit. */
static int mfl_hosts_lookup(const char* node, int want4, int want6,
                            mfl_raddr* out, int max) {
    FILE* f = mfl_fopen(mfl_hosts_path(), "r");
    if (!f) return 0;
    char line[512];
    int n = 0;
    while (n < max && fgets(line, sizeof(line), f)) {
        char* p = line;
        while (*p == ' ' || *p == '\t') p++;
        if (*p == '#' || *p == '\n' || !*p) continue;
        char* sp = p;
        while (*sp && *sp != ' ' && *sp != '\t' && *sp != '\n' && *sp != '#') sp++;
        char sc = *sp; *sp = 0;
        struct in_addr a4; struct in6_addr a6;
        int fam = 0;
        if (want4 && inet_pton(AF_INET, p, &a4) == 1) fam = AF_INET;
        else if (want6 && inet_pton(AF_INET6, p, &a6) == 1) fam = AF_INET6;
        *sp = sc;
        if (!fam) continue;
        for (char* t = sp; n < max; ) {
            while (*t == ' ' || *t == '\t') t++;
            if (!*t || *t == '#' || *t == '\n') break;
            char* e = t;
            while (*e && *e != ' ' && *e != '\t' && *e != '\n' && *e != '#') e++;
            char ec = *e; *e = 0;
            if (mfl_name_eq(t, node)) {
                out[n].family = fam;
                if (fam == AF_INET) out[n].a4 = a4; else out[n].a6 = a6;
                n++;
            }
            *e = ec;
            t = e;
        }
    }
    fclose(f);
    return n;
}

/* /etc/resolv.conf: up to maxns nameserver addresses plus the search/domain
   expansion list (glibc's defaults are 3 servers, 6 search domains). */
static void mfl_resolv_load(mfl_rns* nss, int maxns,
                            char search[][256], int maxcand,
                            int* nns, int* nsearch, int* ndots) {
    *nns = 0; *nsearch = 0; *ndots = 1;
    FILE* f = mfl_fopen(mfl_resolv_path(), "r");
    if (!f) return;
    char line[512];
    while (fgets(line, sizeof(line), f)) {
        char* p = line;
        while (*p == ' ' || *p == '\t') p++;
        if (*p == '#' || *p == '\n' || !*p) continue;
        char* e = p;
        while (*e && *e != ' ' && *e != '\t' && *e != '\n' && *e != '#') e++;
        size_t kw = (size_t)(e - p);
        char kc = *e; *e = 0;
        char* val = kc ? e + 1 : e; /* never step past the terminator */
        while (*val == ' ' || *val == '\t') val++;
        if (kw == 10 && strncmp(p, "nameserver", 10) == 0) {
            char vb[256]; size_t vl = 0;
            while (val[vl] && val[vl] != ' ' && val[vl] != '\t' &&
                   val[vl] != '\n' && val[vl] != '#' && vl < 255) {
                vb[vl] = val[vl]; vl++;
            }
            vb[vl] = 0;
            if (*nns < maxns) {
                struct in_addr a4; struct in6_addr a6;
                if (inet_pton(AF_INET, vb, &a4) == 1) {
                    nss[*nns].family = AF_INET; nss[*nns].a4 = a4; (*nns)++;
                } else if (inet_pton(AF_INET6, vb, &a6) == 1) {
                    nss[*nns].family = AF_INET6; nss[*nns].a6 = a6; (*nns)++;
                }
            }
        } else if (kw == 6 && strncmp(p, "search", 6) == 0) {
            while (*val && *val != '\n' && *val != '#' && *nsearch < maxcand) {
                while (*val == ' ' || *val == '\t') val++;
                if (!*val || *val == '\n' || *val == '#') break;
                char* ve = val;
                while (*ve && *ve != ' ' && *ve != '\t' && *ve != '\n' && *ve != '#') ve++;
                char vc = *ve; *ve = 0;
                strncpy(search[*nsearch], val, 255);
                search[*nsearch][255] = 0;
                (*nsearch)++;
                *ve = vc;
                val = ve;
            }
        } else if (kw == 7 && strncmp(p, "options", 7) == 0) {
            const char* nd = strstr(val, "ndots:");
            if (nd) {
                long v = strtol(nd + 6, NULL, 10);
                *ndots = v < 0 ? 0 : v > 15 ? 15 : (int)v;
            }
        } else if (kw == 6 && strncmp(p, "domain", 6) == 0 && *nsearch == 0) {
            char vb[256]; size_t vl = 0;
            while (val[vl] && val[vl] != ' ' && val[vl] != '\t' &&
                   val[vl] != '\n' && val[vl] != '#' && vl < 255) {
                vb[vl] = val[vl]; vl++;
            }
            vb[vl] = 0;
            if (*vb) {
                strncpy(search[0], vb, 255); search[0][255] = 0;
                *nsearch = 1;
            }
        }
        *e = kc;
    }
    fclose(f);
}

static uint16_t mfl_ru16(const uint8_t* p) {
    return (uint16_t)(((uint16_t)p[0] << 8) | (uint16_t)p[1]);
}
static void mfl_wu16(uint8_t* p, uint16_t v) {
    p[0] = (uint8_t)(v >> 8); p[1] = (uint8_t)v;
}
static int64_t mfl_dns_now_ms(void) {
    /* monotonic, and NOT mfl_now_ms: that one logs to the record/replay I/O
       queue, which an internal timer must never touch. */
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts) != 0) return 0;
    return (int64_t)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
}

/* DNS-label-encode a hostname (trailing dots stripped); 0 on a bad name. */
static size_t mfl_dns_name_enc(uint8_t* out, const char* name) {
    size_t nl = strlen(name);
    while (nl && name[nl - 1] == '.') nl--;
    if (!nl || nl > 253) return 0;
    size_t o = 0, start = 0;
    for (size_t i = 0; i <= nl; i++) {
        if (i == nl || name[i] == '.') {
            size_t l = i - start;
            if (!l || l > 63 || o + l + 2 > 255) return 0;
            out[o++] = (uint8_t)l;
            memcpy(out + o, name + start, l);
            o += l;
            start = i + 1;
        }
    }
    out[o++] = 0;
    return o;
}

static size_t mfl_dns_query_build(uint8_t* q, const char* name,
                                  uint16_t qtype, uint16_t id) {
    memset(q, 0, 12);
    mfl_wu16(q, id);
    mfl_wu16(q + 2, 0x0100);  /* standard query, recursion desired */
    mfl_wu16(q + 4, 1);       /* QDCOUNT */
    size_t n = mfl_dns_name_enc(q + 12, name);
    if (!n) return 0;
    size_t o = 12 + n;
    mfl_wu16(q + o, qtype);
    mfl_wu16(q + o + 2, 1);   /* QCLASS IN */
    return o + 4;
}

/* skip a (possibly compressed) name in a DNS message; returns the offset just
   past it in the original stream, or -1 on a malformed name. */
static int mfl_dns_skip_name(const uint8_t* m, size_t len, size_t off) {
    size_t ret = 0;
    int jumps = 0;
    for (;;) {
        if (off >= len) return -1;
        uint8_t c = m[off];
        if (c == 0) return ret ? (int)ret : (int)(off + 1);
        if ((c & 0xc0) == 0xc0) {
            if (off + 1 >= len || ++jumps > 32) return -1;
            if (!ret) ret = off + 2;
            off = ((size_t)(c & 0x3f) << 8) | (size_t)m[off + 1];
            continue;
        }
        if ((c & 0xc0) != 0) return -1;
        off += 1 + (size_t)c;
        if (off > len) return -1;
    }
}

/* collect A/AAAA answers; 0 ok, -2 NXDOMAIN, -1 malformed. */
static int mfl_dns_parse(const uint8_t* m, size_t len, uint16_t id,
                         mfl_raddr* addrs, int max, int* naddr) {
    if (len < 12 || mfl_ru16(m) != id) return -1;
    uint16_t flags = mfl_ru16(m + 2);
    if (!(flags & 0x8000)) return -1;
    uint16_t rcode = flags & 0x000f;
    if (rcode == 3) return -2;
    if (rcode != 0) return -1;
    uint16_t qd = mfl_ru16(m + 4), an = mfl_ru16(m + 6);
    size_t off = 12;
    for (uint16_t i = 0; i < qd; i++) {
        int e = mfl_dns_skip_name(m, len, off);
        if (e < 0 || (size_t)e + 4 > len) return -1;
        off = (size_t)e + 4;
    }
    for (uint16_t i = 0; i < an; i++) {
        int e = mfl_dns_skip_name(m, len, off);
        if (e < 0 || (size_t)e + 10 > len) return -1;
        off = (size_t)e;
        uint16_t type = mfl_ru16(m + off);
        uint16_t rdlen = mfl_ru16(m + off + 8);
        off += 10;
        if (off + rdlen > len) return -1;
        if (*naddr < max) {
            if (type == 1 && rdlen == 4) {
                struct in_addr a;
                memcpy(&a, m + off, 4);
                int dup = 0;
                for (int j = 0; j < *naddr; j++)
                    if (addrs[j].family == AF_INET &&
                        memcmp(&addrs[j].a4, &a, 4) == 0) dup = 1;
                if (!dup) {
                    addrs[*naddr].family = AF_INET;
                    addrs[*naddr].a4 = a;
                    (*naddr)++;
                }
            } else if (type == 28 && rdlen == 16) {
                struct in6_addr a;
                memcpy(&a, m + off, 16);
                int dup = 0;
                for (int j = 0; j < *naddr; j++)
                    if (addrs[j].family == AF_INET6 &&
                        memcmp(&addrs[j].a6, &a, 16) == 0) dup = 1;
                if (!dup) {
                    addrs[*naddr].family = AF_INET6;
                    addrs[*naddr].a6 = a;
                    (*naddr)++;
                }
            }
        }
        off += rdlen;
    }
    return 0;
}

/* does the reply repeat our question? Names compare case-insensitively (label
   length bytes are below 'A', so folding leaves them alone). */
static int mfl_dns_same_question(const uint8_t* r, size_t rlen,
                                 const uint8_t* q, size_t qlen) {
    if (rlen < qlen || mfl_ru16(r + 4) != 1) return 0;
    for (size_t i = 12; i < qlen; i++) {
        uint8_t a = r[i], b = q[i];
        if (i < qlen - 4) {
            if (a >= 'A' && a <= 'Z') a += 32;
            if (b >= 'A' && b <= 'Z') b += 32;
        }
        if (a != b) return 0;
    }
    return 1;
}

/* one UDP query/response exchange on a socket connected to the nameserver, so
   the kernel drops datagrams from any other address; returns the parse result: 0 ok (answers may
   be empty), -1 timeout/server error, -2 NXDOMAIN. */
static int mfl_dns_ask(int fd, const char* name, uint16_t qtype,
                       mfl_raddr* addrs, int max, int* naddr, int64_t deadline) {
    uint8_t q[512];
    /* an unpredictable query id: with the random source port, what an off-path
       attacker has to guess to forge an answer */
    uint16_t id;
    if (getrandom(&id, sizeof(id), 0) != (ssize_t)sizeof(id)) return -1;
    size_t qlen = mfl_dns_query_build(q, name, qtype, id);
    if (!qlen) return -1;
    if (send(fd, (const char*)q, qlen, 0) != (ssize_t)qlen) return -1;
    uint8_t r[MFL_DNS_RCV_BUFSZ];
    int tries = 0;
    for (;;) {
        int64_t left = deadline - mfl_dns_now_ms();
        if (left <= 0 || ++tries > 8) return -1;
        struct pollfd pfd;
        /* POLLHUP|POLLERR ride along everywhere below: POSIX reports them
           regardless of the events mask, but macOS delivers them only when
           named (rdar://37537852) — unnamed, a dead socket sleeps out the
           whole query timeout instead of failing fast. */
        pfd.fd = fd; pfd.events = POLLIN | POLLHUP | POLLERR; pfd.revents = 0;
        int pr = poll(&pfd, 1, left > MFL_DNS_QUERY_MS ? MFL_DNS_QUERY_MS : (int)left);
        if (pr <= 0) return -1;
        if (!(pfd.revents & POLLIN)) return -1;
        ssize_t n = recv(fd, (char*)r, sizeof(r), 0);
        if (n < 0) { if (errno == EINTR) { tries--; continue; } return -1; }
        if (n < 12) continue;
        /* ignore stray datagrams (late answers to an earlier query) */
        if (mfl_ru16(r) != id || !(mfl_ru16(r + 2) & 0x8000)) continue;
        if (!mfl_dns_same_question(r, (size_t)n, q, qlen)) continue;
        return mfl_dns_parse(r, (size_t)n, id, addrs, max, naddr);
    }
}

/* a UDP socket connected to port 53 of one nameserver, or -1. */
static int mfl_dns_open(const mfl_rns* ns) {
    struct sockaddr_storage sa;
    memset(&sa, 0, sizeof(sa));
    socklen_t sl;
    if (ns->family == AF_INET) {
        struct sockaddr_in* s = (struct sockaddr_in*)&sa;
        s->sin_family = AF_INET;
        s->sin_port = htons(53);
        memcpy(&s->sin_addr, &ns->a4, 4);
        sl = sizeof(*s);
    } else {
        struct sockaddr_in6* s = (struct sockaddr_in6*)&sa;
        s->sin6_family = AF_INET6;
        s->sin6_port = htons(53);
        memcpy(&s->sin6_addr, &ns->a6, 16);
        sl = sizeof(*s);
    }
    int fd = MFL_SOCKET(ns->family, SOCK_DGRAM | MFL_SOCK_CLOEXEC, 0);
    if (fd < 0) return -1;
    if (connect(fd, (struct sockaddr*)&sa, sl) != 0) { close(fd); return -1; }
    return fd;
}

/* resolve one candidate name on one nameserver: A then AAAA. Returns 0 (the
   name was processed; addrs may have grown), -1 the server did not answer
   usefully, -2 the name does not exist. */
static int mfl_dns_name(int fd, const char* name,
                        int want4, int want6,
                        mfl_raddr* addrs, int max, int* naddr,
                        int64_t deadline) {
    int before = *naddr;
    if (want4) {
        int r = mfl_dns_ask(fd, name, 1,
                            addrs, max, naddr, deadline);
        if (r == -2) return -2;
        if (r == -1) return -1;
    }
    if (want6) {
        int r = mfl_dns_ask(fd, name, 28,
                            addrs, max, naddr, deadline);
        /* NXDOMAIN or silence on AAAA keeps whatever A already gave */
        if (r == -1) return *naddr > before ? 0 : -1;
    }
    return 0;
}

static int mfl_ai_push(struct addrinfo** head, struct addrinfo** tail,
                       int family, int socktype,
                       struct sockaddr* sa, socklen_t salen) {
    struct addrinfo* ai = (struct addrinfo*)calloc(1, sizeof(struct addrinfo));
    if (!ai) return -1;
    ai->ai_family = family;
    ai->ai_socktype = socktype;
    ai->ai_protocol = socktype == SOCK_STREAM ? IPPROTO_TCP :
                      socktype == SOCK_DGRAM ? IPPROTO_UDP : 0;
    ai->ai_addrlen = salen;
    ai->ai_addr = (struct sockaddr*)malloc(salen);
    if (!ai->ai_addr) { free(ai); return -1; }
    memcpy(ai->ai_addr, sa, salen);
    if (*tail) (*tail)->ai_next = ai; else *head = ai;
    *tail = ai;
    return 0;
}

/* the getaddrinfo-shaped resolver: literals, /etc/hosts, DNS. Returns an
   EAI_* code; *res is an addrinfo list the caller frees with
   mfl_freeaddrinfo. */
static int mfl_resolve(const char* node, const char* service,
                       const struct addrinfo* hints, struct addrinfo** res) {
    *res = NULL;
    int want4 = 1, want6 = 1, socktype = SOCK_STREAM, passive = 0;
    if (hints) {
        if (hints->ai_family == AF_INET) want6 = 0;
        else if (hints->ai_family == AF_INET6) want4 = 0;
        if (hints->ai_socktype) socktype = (int)hints->ai_socktype;
        if (hints->ai_flags & AI_PASSIVE) passive = 1;
    }
    long port = 0;
    if (service && *service) {
        char* e = NULL;
        port = strtol(service, &e, 10);
        if (!e || *e || port < 0 || port > 65535) return EAI_SERVICE;
    }
    mfl_raddr addrs[MFL_DNS_MAXADDR];
    int naddr = 0, i, dns_timeout = 0;

    if (!node || !*node) {
        if (!passive) return EAI_NONAME;
        /* bind-any: the wildcard address(es) */
        if (want4 && naddr < MFL_DNS_MAXADDR) {
            addrs[naddr].family = AF_INET;
            memset(&addrs[naddr].a4, 0, sizeof(addrs[naddr].a4));
            naddr++;
        }
        if (want6 && naddr < MFL_DNS_MAXADDR) {
            addrs[naddr].family = AF_INET6;
            memset(&addrs[naddr].a6, 0, sizeof(addrs[naddr].a6));
            naddr++;
        }
    } else {
        struct in_addr a4; struct in6_addr a6;
        int fam = 0;
        if (inet_pton(AF_INET, node, &a4) == 1) fam = AF_INET;
        else if (inet_pton(AF_INET6, node, &a6) == 1) fam = AF_INET6;
        if (fam) {
            if ((fam == AF_INET && want4) || (fam == AF_INET6 && want6)) {
                addrs[0].family = fam;
                if (fam == AF_INET) addrs[0].a4 = a4; else addrs[0].a6 = a6;
                naddr = 1;
            }
        } else {
            naddr = mfl_hosts_lookup(node, want4, want6, addrs, MFL_DNS_MAXADDR);
            /* localhost fallback for images with no /etc/hosts entry */
            if (mfl_name_eq(node, "localhost") && naddr < MFL_DNS_MAXADDR) {
                int have4 = 0, have6 = 0;
                for (i = 0; i < naddr; i++) {
                    if (addrs[i].family == AF_INET) have4 = 1; else have6 = 1;
                }
                if (want4 && !have4) {
                    addrs[naddr].family = AF_INET;
                    addrs[naddr].a4.s_addr = htonl(INADDR_LOOPBACK);
                    naddr++;
                }
                if (want6 && !have6 && naddr < MFL_DNS_MAXADDR) {
                    addrs[naddr].family = AF_INET6;
                    memset(&addrs[naddr].a6, 0, sizeof(addrs[naddr].a6));
                    addrs[naddr].a6.s6_addr[15] = 1;
                    naddr++;
                }
            }
            if (naddr == 0) {
                /* DNS: nameservers + search domains from /etc/resolv.conf */
                mfl_rns nss[MFL_DNS_MAXNS];
                char search[MFL_DNS_MAXCAND][256];
                int nn = 0, nsrch = 0, ndots = 1;
                mfl_resolv_load(nss, MFL_DNS_MAXNS, search,
                                MFL_DNS_MAXCAND, &nn, &nsrch, &ndots);
                if (nn == 0) { /* as glibc does: ask the local host */
                    nss[0].family = AF_INET;
                    nss[0].a4.s_addr = htonl(INADDR_LOOPBACK);
                    nn = 1;
                }
                if (nn > 0) {
                    /* resolv.conf's order: a name with at least ndots dots is
                       tried as written first, otherwise after the search
                       domains; a trailing dot means as written only */
                    char cands[MFL_DNS_MAXCAND + 1][256];
                    int nc = 0, dots = 0;
                    for (const char* d = node; *d; d++) if (*d == '.') dots++;
                    int rooted = node[strlen(node) - 1] == '.';
                    int bare_first = rooted || dots >= ndots;
                    if (bare_first) snprintf(cands[nc++], 256, "%s", node);
                    for (int k = 0; !rooted && k < nsrch && nc < MFL_DNS_MAXCAND; k++)
                        snprintf(cands[nc++], 256, "%s.%s", node, search[k]);
                    if (!bare_first) snprintf(cands[nc++], 256, "%s", node);
                    int64_t deadline = mfl_dns_now_ms() + MFL_DNS_TOTAL_MS;
                    int resolved = 0;
                    for (int si = 0; si < nn && !resolved; si++) {
                        int fd = mfl_dns_open(&nss[si]);
                        if (fd < 0) continue;
                        int answered = 1;
                        for (int ci = 0; ci < nc && !resolved; ci++) {
                            int before = naddr;
                            int r = mfl_dns_name(fd, cands[ci],
                                                 want4, want6, addrs,
                                                 MFL_DNS_MAXADDR, &naddr,
                                                 deadline);
                            if (r == -1) { dns_timeout = 1; answered = 0; break; }
                            if (r == -2) continue;
                            if (naddr > before) resolved = 1;
                        }
                        /* a server that answered for every candidate is
                           final: another one is only for a failed one */
                        if (answered) resolved = 1;
                        close(fd);
                    }
                }
            }
        }
    }

    /* emit the addrinfo list (every collected address is already a wanted
       family; the check stays as a guard) */
    struct addrinfo* head = NULL;
    struct addrinfo* tail = NULL;
    for (i = 0; i < naddr; i++) {
        if (addrs[i].family == AF_INET && want4) {
            struct sockaddr_in sa;
            memset(&sa, 0, sizeof(sa));
            sa.sin_family = AF_INET;
            sa.sin_port = htons((uint16_t)port);
            sa.sin_addr = addrs[i].a4;
            if (mfl_ai_push(&head, &tail, AF_INET, socktype,
                            (struct sockaddr*)&sa, sizeof(sa)) != 0) goto nomem;
        } else if (addrs[i].family == AF_INET6 && want6) {
            struct sockaddr_in6 sa;
            memset(&sa, 0, sizeof(sa));
            sa.sin6_family = AF_INET6;
            sa.sin6_port = htons((uint16_t)port);
            sa.sin6_addr = addrs[i].a6;
            if (mfl_ai_push(&head, &tail, AF_INET6, socktype,
                            (struct sockaddr*)&sa, sizeof(sa)) != 0) goto nomem;
        }
    }
    if (!head) return dns_timeout ? EAI_AGAIN : EAI_NONAME;
    *res = head;
    return 0;
nomem:
    while (head) {
        struct addrinfo* nx = head->ai_next;
        free(head->ai_addr);
        free(head);
        head = nx;
    }
    return EAI_MEMORY;
}

#endif /* MFL_OWN_RESOLVER */

static int mfl_getaddrinfo(const char* node, const char* service,
                           const struct addrinfo* hints, struct addrinfo** res) {
#ifdef MFL_OWN_RESOLVER
    return mfl_resolve(node, service, hints, res);
#else
    return getaddrinfo(node, service, hints, res);
#endif
}

static void mfl_freeaddrinfo(struct addrinfo* res) {
#ifdef MFL_OWN_RESOLVER
    while (res) {
        struct addrinfo* nx = res->ai_next;
        free(res->ai_addr);
        free(res);
        res = nx;
    }
#else
    freeaddrinfo(res);
#endif
}
`

const netRuntime = `/* networking: the low-level shape of Go's net package */
/* listen() backlog: the platform maximum where the libc exposes one (glibc
   4096, musl/wasi-libc 128, winsock2's hint); a fixed queue where it does not —
   wasip1's wasi-libc headers omit SOMAXCONN. (#831) */
#ifndef SOMAXCONN
#define MFL_LISTEN_BACKLOG 128
#else
#define MFL_LISTEN_BACKLOG SOMAXCONN
#endif
#ifndef _WIN32
#include <poll.h>
#endif
/* TCP_NODELAY is 1 on every TCP/IP stack; <netinet/tcp.h> is absent on
   wasi-libc, so define it rather than depend on the header (#832). winsock2
   already defines it for _WIN32. */
#ifndef TCP_NODELAY
#define TCP_NODELAY 1
#endif
/* TLS-aware connections (#824): tls_accept/tls_client_fd hand out an SSL* with
   the sign bit set, so a TLS handle can never be mistaken for a small positive
   fd (and fds/pointers never have it set). The fd builtins below dispatch on
   h < 0 to the TLS implementations, which tlsCoreRuntime registers into
   mfl_conn_tls when it is linked in — until then the pointers stay NULL and a
   negative handle cannot occur. This lets a machweb stream/hijack callback use
   read/write/read_bytes/write_bytes/read_bytes_exact/close/socket_timeout/
   peer_addr unchanged whether the connection is plain or TLS. */
typedef struct {
    char* (*read_str)(int64_t);
    mfl_bytes (*read_bytes)(int64_t);
    mfl_bytes (*read_exact)(int64_t, int64_t);
    int64_t (*write_str)(int64_t, const char*);
    int64_t (*write_bytes)(int64_t, mfl_bytes);
    int64_t (*timeout)(int64_t, int64_t);
    const char* (*peer)(int64_t);
    void (*hangup)(int64_t);
} mfl_conn_tls_io;
static mfl_conn_tls_io mfl_conn_tls;
static int mfl_conn_is_tls(int64_t h) { return h < 0 && mfl_conn_tls.read_str != NULL; }
/* the real close for either kind of conn: TLS handles hang up the SSL session,
   fds get closesock. Used by the wlock so close() and tls_close() share one
   deduplicated close authority. */
static void mfl_conn_close_now(int64_t fd) {
    if (fd < 0 && mfl_conn_tls.hangup) { mfl_conn_tls.hangup(fd); return; }
    MFL_CLOSESOCK(fd);
}
/* listen_on: bind a listening socket to a SPECIFIC address, which listen(port)
   cannot do -- it hardcodes INADDR_ANY. A server told to serve 127.0.0.1 was
   therefore reachable from the whole network, and had no way not to be: essaim's
   torrent daemon accepted --host 127.0.0.1, logged it, and bound 0.0.0.0.

   host "" or "0.0.0.0" means every interface, the old behaviour. Anything else
   is resolved with getaddrinfo, like dial, so "localhost" and "::1" work and an
   IPv6 address gets an IPv6 socket. AI_PASSIVE is what makes a NULL host mean
   "bind everything" rather than "resolve the local hostname".
   Returns the fd, or -1 if the address cannot be resolved or bound. */
static int64_t mfl_listen_on_raw(const char* host, int64_t port, char* why, size_t whylen) {
    mfl_net_init();
    struct addrinfo hints, *res, *rp;
    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_UNSPEC; hints.ai_socktype = SOCK_STREAM;
    hints.ai_flags = AI_PASSIVE;
    const char* h = (host && *host && strcmp(host, "0.0.0.0") != 0) ? host : NULL;
    char ps[16]; snprintf(ps, sizeof(ps), "%lld", (long long)port);
    why[0] = 0;
    if (port < 0 || port > 65535) { snprintf(why, whylen, "port out of range"); return -1; }
    if (mfl_getaddrinfo(h, ps, &hints, &res) != 0) {
        snprintf(why, whylen, "cannot resolve address");
        return -1;
    }
    int fd = -1;
    for (rp = res; rp; rp = rp->ai_next) {
        fd = MFL_SOCKET(rp->ai_family, rp->ai_socktype | MFL_SOCK_CLOEXEC, rp->ai_protocol);
        if (fd < 0) { snprintf(why, whylen, "%s", strerror(errno)); continue; }
        int opt = 1; setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, (const char*)&opt, sizeof(opt));
        if (bind(fd, rp->ai_addr, (int)rp->ai_addrlen) == 0 && listen(fd, MFL_LISTEN_BACKLOG) == 0) break;
        snprintf(why, whylen, "%s", strerror(errno));
        MFL_CLOSESOCK(fd); fd = -1;
    }
    mfl_freeaddrinfo(res);
    if (fd >= 0) why[0] = 0;
    return fd;
}
static int64_t mfl_listen_on(const char* host, int64_t port) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    char why[128];
    int64_t fd = mfl_listen_on_raw(host, port, why, sizeof(why));
    if (fd < 0 && *why) fprintf(stderr, "listen_on: %s\n", why);
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(fd);
    return fd;
}
/* listen_on_err: listen_on that prints nothing and hands back the reason. */
typedef struct { int64_t fd; char* err; } mfl_listen_on_err_result;
static mfl_listen_on_err_result mfl_listen_on_err(const char* host, int64_t port) {
    mfl_listen_on_err_result R;
    if (mfl_rr_mode == 2) {
        R.fd = mfl_rr_io_pop_i64();
        { size_t EL; char* e = mfl_hexdec(mfl_io_pop(), &EL); R.err = mfl_dup_arena(e, EL); free(e); }
        return R;
    }
    char why[128];
    R.fd = mfl_listen_on_raw(host, port, why, sizeof(why));
    R.err = mfl_dup_arena(why, strlen(why));
    if (mfl_rr_mode == 1) {
        mfl_rr_io_log_i64(R.fd);
        mfl_rr_io_log_bytes(why, strlen(why));
    }
    return R;
}
static int64_t mfl_listen(int64_t port) {
    mfl_net_init();
    /* replay: return the recorded fd without binding a real port (it may be taken, and
       no bytes flow through it on replay anyway — reads are served from the I/O log). */
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    if (port < 0 || port > 65535) { fprintf(stderr, "listen: port out of range\n"); if (mfl_rr_mode == 1) mfl_rr_io_log_i64(-1); return -1; }
    int fd = MFL_SOCKET(AF_INET, SOCK_STREAM | MFL_SOCK_CLOEXEC, 0);
    if (fd < 0) { perror("listen: socket"); if (mfl_rr_mode == 1) mfl_rr_io_log_i64(-1); return -1; }
    int opt = 1; setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, (const char*)&opt, sizeof(opt));
    struct sockaddr_in a; memset(&a, 0, sizeof(a));
    a.sin_family = AF_INET; a.sin_addr.s_addr = INADDR_ANY; a.sin_port = htons((uint16_t)port);
    /* -1 on failure, like dial: "the port is taken" is the caller's to report or recover
       from. The perror line stays so an unguarded caller still learns why. */
    if (bind(fd, (struct sockaddr*)&a, sizeof(a)) < 0) {
        perror("listen: bind"); MFL_CLOSESOCK(fd);
        if (mfl_rr_mode == 1) mfl_rr_io_log_i64(-1);
        return -1;
    }
    if (listen(fd, MFL_LISTEN_BACKLOG) < 0) {
        perror("listen"); MFL_CLOSESOCK(fd);
        if (mfl_rr_mode == 1) mfl_rr_io_log_i64(-1);
        return -1;
    }
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(fd);
    return fd;
}
static int64_t mfl_accept(int64_t fd) {
    /* replay: recorded fd, and crucially DON'T block on a real accept (no client exists). */
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    /* A negative fd is not a transient accept failure and retrying can only spin, so say
       what went wrong rather than burn a core in the caller's accept loop. */
    if (fd < 0) {
        fprintf(stderr, "accept: not a listening socket (fd %lld) -- listen() returns -1 when the port cannot be bound; check it\n", (long long)fd);
        exit(1);
    }
    int64_t r = MFL_ACCEPT(fd);
    /* TCP_NODELAY on every accepted socket (#832): a response's small tail can
       otherwise stall up to a delayed-ACK timeout behind Nagle once a conn is
       kept alive. Unconditional like SO_REUSEADDR on listen — a server socket
       wants low latency. */
    if (r >= 0) {
        int opt = 1;
#ifdef _WIN32
        setsockopt((SOCKET)r, IPPROTO_TCP, TCP_NODELAY, (const char*)&opt, sizeof(opt));
#else
        setsockopt((int)r, IPPROTO_TCP, TCP_NODELAY, &opt, sizeof(opt));
#endif
    }
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}
/* peer_addr: the remote IP of a connected socket (getpeername), "" on error — the real
   client IP when not behind a proxy (behind one, prefer X-Forwarded-For). */
static const char* mfl_peer_addr(int64_t fd) {
    if (mfl_rr_mode == 2) { size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L); char* a = mfl_dup_arena(s, L); free(s); return a; }
    if (fd < 0 && mfl_conn_tls.peer) return mfl_conn_tls.peer(fd);
    const char* out = "";
    struct sockaddr_storage ss; socklen_t sl = sizeof(ss);
    char host[64] = {0};
    if (getpeername((int)fd, (struct sockaddr*)&ss, &sl) == 0 &&
        getnameinfo((struct sockaddr*)&ss, sl, host, sizeof(host), NULL, 0, NI_NUMERICHOST) == 0) {
        char* r = (char*)mfl_alloc(strlen(host) + 1); strcpy(r, host); out = r;
    }
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes(out, strlen(out));
    return out;
}
/* socket_timeout: cap blocking recv/send on a socket to ms milliseconds (0 = none), so a
   slow client can't park a connection forever. Returns 0 on success, -1 on error. */
static int64_t mfl_socket_timeout(int64_t fd, int64_t ms) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    if (fd < 0 && mfl_conn_tls.timeout) return mfl_conn_tls.timeout(fd, ms);
#ifdef _WIN32
    /* winsock SO_RCVTIMEO/SO_SNDTIMEO take a DWORD of milliseconds, not a timeval */
    DWORD tv = (DWORD)ms;
    int a = setsockopt((SOCKET)fd, SOL_SOCKET, SO_RCVTIMEO, (const char*)&tv, sizeof(tv));
    int b = setsockopt((SOCKET)fd, SOL_SOCKET, SO_SNDTIMEO, (const char*)&tv, sizeof(tv));
#else
    struct timeval tv; tv.tv_sec = ms / 1000; tv.tv_usec = (ms % 1000) * 1000;
    int a = setsockopt((int)fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
    int b = setsockopt((int)fd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv));
#endif
    int64_t r = (a == 0 && b == 0) ? 0 : -1;
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}
/* dial: connect a TCP socket to host:port, returning an fd (-1 on failure).
   The fd is used with the same read/write/close as an accepted connection. */
static int64_t mfl_dial(const char* host, int64_t port) {
    /* replay: recorded fd, no real connect (the peer's bytes come from the I/O log). */
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    mfl_net_init();
    struct addrinfo hints, *res, *rp;
    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_UNSPEC; hints.ai_socktype = SOCK_STREAM;
    char ps[16]; snprintf(ps, sizeof(ps), "%lld", (long long)port);
    if (mfl_getaddrinfo(host, ps, &hints, &res) != 0) { if (mfl_rr_mode == 1) mfl_rr_io_log_i64(-1); return -1; }
    int fd = -1;
    for (rp = res; rp; rp = rp->ai_next) {
        fd = MFL_SOCKET(rp->ai_family, rp->ai_socktype | MFL_SOCK_CLOEXEC, rp->ai_protocol);
        if (fd < 0) continue;
        if (connect(fd, rp->ai_addr, (int)rp->ai_addrlen) == 0) break;
        MFL_CLOSESOCK(fd); fd = -1;
    }
    mfl_freeaddrinfo(res);
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(fd);
    return fd;
}
/* sock_read / sock_shutdown / dial_timeout: what a relay needs and read_bytes /
   dial cannot say -- why a read came back empty, how to end one direction, and a
   bounded connect that reports why it failed. */
typedef struct { mfl_bytes data; char* err; } mfl_sock_read_result;
static const char* mfl_sock_read_class(void) { /* call right after a failed recv */
#ifdef _WIN32
    int e = WSAGetLastError();
    if (e == WSAETIMEDOUT || e == WSAEWOULDBLOCK) return "timeout";
    if (e == WSAECONNRESET) return "reset";
#else
    if (errno == EAGAIN || errno == EWOULDBLOCK) return "timeout";
    if (errno == ECONNRESET) return "reset";
#endif
    /* ETIMEDOUT lands here on purpose: it means the connection itself died, while
       "timeout" is a socket_timeout expiry a caller may retry. */
    return "error";
}
static mfl_sock_read_result mfl_sock_read(int64_t fd) {
    mfl_sock_read_result R;
    if (mfl_rr_mode == 2) {
        size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L);
        R.data.data = (uint8_t*)mfl_alloc(L ? L : 1); R.data.len = (int64_t)L;
        if (L) memcpy(R.data.data, s, L);
        free(s);
        { size_t EL; char* e = mfl_hexdec(mfl_io_pop(), &EL); R.err = mfl_dup_arena(e, EL); free(e); }
        return R;
    }
    R.data.data = (uint8_t*)mfl_alloc(65536);
    const char* err = "";
    ssize_t n;
    mfl_dl_io_park(1);
    for (;;) {
        n = MFL_SOCK_READ(fd, R.data.data, 65536);
#ifndef _WIN32
        if (n < 0 && errno == EINTR) continue; /* a signal is not a socket failure */
#endif
        break;
    }
    if (n == 0) err = "eof";
    else if (n < 0) err = mfl_sock_read_class();
    mfl_dl_io_park(0);
    if (n > 0) mfl_dl_note(); /* got data = progress */
    R.data.len = n > 0 ? (int64_t)n : 0;
    R.err = (char*)err;
    if (mfl_rr_mode == 1) {
        mfl_rr_io_log_bytes((char*)R.data.data, (size_t)R.data.len);
        mfl_rr_io_log_bytes(err, strlen(err));
    }
    return R;
}
static int64_t mfl_sock_shutdown(int64_t fd, const char* how) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    int h = -1;
    how = mfl_s(how); /* a zero-value string can be NULL */
#ifdef _WIN32
    if (strcmp(how, "read") == 0) h = SD_RECEIVE;
    else if (strcmp(how, "write") == 0) h = SD_SEND;
    else if (strcmp(how, "both") == 0) h = SD_BOTH;
    int64_t r = (h >= 0 && shutdown((SOCKET)fd, h) == 0) ? 0 : -1;
#else
    if (strcmp(how, "read") == 0) h = SHUT_RD;
    else if (strcmp(how, "write") == 0) h = SHUT_WR;
    else if (strcmp(how, "both") == 0) h = SHUT_RDWR;
    int64_t r = (h >= 0 && shutdown((int)fd, h) == 0) ? 0 : -1;
#endif
    if (r == 0) mfl_dl_note(); /* it releases a blocked reader: progress */
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}
/* sock_reset: abort a connected TCP socket, so the peer sees a reset rather than
   a clean end. SO_LINGER zero + close() is not enough: while another thread is
   blocked reading the socket, close() sends nothing. On Linux, connect() to
   AF_UNSPEC aborts the connection at once and wakes blocked readers and writers.
   It takes no write lock: a writer blocked in send is one it has to release. */
static int64_t mfl_sock_reset(int64_t fd) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    int64_t r = -1;
    if (fd < 0 || fd > 0x7fffffff) { /* (int)fd would name another descriptor */
        if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
        return r;
    }
#ifdef __linux__
    int kind = 0; socklen_t kl = sizeof(kind);
    struct sockaddr_storage peer; socklen_t pl = sizeof(peer);
    /* AF_UNSPEC also undoes a UDP association or stops a listener: refuse both */
    if (getsockopt((int)fd, SOL_SOCKET, SO_TYPE, &kind, &kl) == 0 && kind == SOCK_STREAM &&
        getpeername((int)fd, (struct sockaddr*)&peer, &pl) == 0 &&
        (peer.ss_family == AF_INET || peer.ss_family == AF_INET6)) {
        struct sockaddr none; memset(&none, 0, sizeof(none)); none.sa_family = AF_UNSPEC;
        if (connect((int)fd, &none, sizeof(none)) == 0) r = 0;
    }
#else
    (void)fd;
#endif
    if (r == 0) mfl_dl_note(); /* it releases blocked threads: progress */
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}
typedef struct { int64_t fd; char* err; } mfl_dial_timeout_result;
static int64_t mfl_mono_ms(void) {
#ifdef _WIN32
    return (int64_t)GetTickCount64();
#else
    struct timespec ts; clock_gettime(CLOCK_MONOTONIC, &ts);
    return (int64_t)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
#endif
}
static const char* mfl_connect_class(int e) {
#ifdef _WIN32
    if (e == WSAECONNREFUSED) return "refused";
    if (e == WSAETIMEDOUT) return "timeout";
    if (e == WSAENETUNREACH || e == WSAEHOSTUNREACH || e == WSAENETDOWN || e == WSAEHOSTDOWN) return "unreachable";
#else
    if (e == ECONNREFUSED) return "refused";
    if (e == ETIMEDOUT) return "timeout";
    if (e == ENETUNREACH || e == EHOSTUNREACH || e == ENETDOWN) return "unreachable";
#ifdef EHOSTDOWN
    if (e == EHOSTDOWN) return "unreachable";
#endif
#endif
    return "error";
}
static int mfl_sock_blocking(int fd, int blocking) {
#ifdef _WIN32
    u_long nb = blocking ? 0 : 1;
    return ioctlsocket((SOCKET)fd, FIONBIO, &nb) == 0 ? 0 : -1;
#else
    int fl = fcntl(fd, F_GETFL, 0);
    if (fl < 0) return -1;
    return fcntl(fd, F_SETFL, blocking ? (fl & ~O_NONBLOCK) : (fl | O_NONBLOCK)) < 0 ? -1 : 0;
#endif
}
/* wait until a non-blocking connect on fd finishes or deadline (<0 = none) passes;
   returns "" once connected, else why not. */
static const char* mfl_connect_wait(int fd, int64_t deadline) {
    for (;;) {
        int64_t left = -1;
        if (deadline >= 0) {
            left = deadline - mfl_mono_ms();
            if (left < 0) left = 0;
            if (left > 1000000000) left = 1000000000;
        }
#ifdef _WIN32
        /* select, not WSAPoll: older Windows never reports a failed connect there */
        fd_set wr, ex; FD_ZERO(&wr); FD_ZERO(&ex); FD_SET((SOCKET)fd, &wr); FD_SET((SOCKET)fd, &ex);
        struct timeval tv; tv.tv_sec = (long)(left / 1000); tv.tv_usec = (long)((left % 1000) * 1000);
        int n = select(0, NULL, &wr, &ex, left < 0 ? NULL : &tv);
        if (n < 0) return "error";
#else
        /* same macOS caveats as the wss poll wait: a refused/reset connect
           reports POLLERR/POLLHUP, which poll only delivers when requested —
           with a -1 deadline (plain dial) an unnamed mask would wait forever —
           and XNU can lose the wakeup outright, so the wait is bounded at 1s
           like that one; the loop re-derives left each pass, so a spurious
           timeout just re-polls and deadline semantics are unchanged. */
        struct pollfd p; p.fd = fd; p.events = POLLOUT | POLLHUP | POLLERR; p.revents = 0;
        int tmo = left < 0 || left > 1000 ? 1000 : (int)left;
        int n = poll(&p, 1, tmo);
        if (n < 0 && errno == EINTR) continue; /* the deadline still stands */
        if (n < 0) return "error";
#endif
        if (n == 0) {
            if (deadline >= 0 && mfl_mono_ms() >= deadline) return "timeout";
            continue;
        }
        int soerr = 0; socklen_t sl = sizeof(soerr);
        if (getsockopt(fd, SOL_SOCKET, SO_ERROR, (void*)&soerr, &sl) != 0) return "error";
        return soerr == 0 ? "" : mfl_connect_class(soerr);
    }
}
/* dial_timeout: dial with one ms budget over all resolved addresses (ms <= 0 = no
   limit of our own). Name resolution is not covered. The fd comes back blocking. */
static mfl_dial_timeout_result mfl_dial_timeout(const char* host, int64_t port, int64_t ms) {
    mfl_dial_timeout_result R;
    if (mfl_rr_mode == 2) {
        R.fd = mfl_rr_io_pop_i64();
        { size_t EL; char* e = mfl_hexdec(mfl_io_pop(), &EL); R.err = mfl_dup_arena(e, EL); free(e); }
        return R;
    }
    mfl_net_init();
    host = mfl_s(host); /* NULL would resolve to loopback; "" is a dns error */
    int fd = -1;
    const char* err = "error";
    struct addrinfo hints, *res, *rp;
    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_UNSPEC; hints.ai_socktype = SOCK_STREAM;
    char ps[24]; snprintf(ps, sizeof(ps), "%lld", (long long)port);
    if (port < 0 || port > 65535) {
        /* err stays "error": the resolver would silently truncate the number */
    } else if (mfl_getaddrinfo(host, ps, &hints, &res) != 0) {
        err = "dns";
    } else {
        int64_t deadline = -1;
        if (ms > 0) deadline = mfl_mono_ms() + (ms > 1000000000000LL ? 1000000000000LL : ms);
        for (rp = res; rp; rp = rp->ai_next) {
            if (deadline >= 0 && mfl_mono_ms() >= deadline) { err = "timeout"; break; }
            fd = (int)MFL_SOCKET(rp->ai_family, rp->ai_socktype | MFL_SOCK_CLOEXEC, rp->ai_protocol);
            if (fd < 0) { fd = -1; continue; }
            if (mfl_sock_blocking(fd, 0) != 0) {
                err = "error";
            } else if (connect(fd, rp->ai_addr, (int)rp->ai_addrlen) == 0) {
                err = "";
            } else {
#ifdef _WIN32
                int e = WSAGetLastError();
                err = e == WSAEWOULDBLOCK ? mfl_connect_wait(fd, deadline) : mfl_connect_class(e);
#else
                /* after EINTR the connect carries on in the background, like EINPROGRESS */
                err = (errno == EINPROGRESS || errno == EINTR) ? mfl_connect_wait(fd, deadline) : mfl_connect_class(errno);
#endif
            }
            if (!*err && mfl_sock_blocking(fd, 1) != 0) err = "error";
            if (!*err) break;
            MFL_CLOSESOCK(fd); fd = -1;
        }
        mfl_freeaddrinfo(res);
    }
    R.fd = fd;
    R.err = (char*)err;
    if (mfl_rr_mode == 1) {
        mfl_rr_io_log_i64(R.fd);
        mfl_rr_io_log_bytes(err, strlen(err));
    }
    return R;
}
static char* mfl_read(int64_t fd) {
    /* a socket read is external input, like read_file/read_stdin — record the bytes so
       replay reproduces the exchange with no network (the trace is self-contained). */
    if (mfl_rr_mode == 2) { size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L); char* a = mfl_dup_arena(s, L); free(s); return a; }
    if (fd < 0 && mfl_conn_tls.read_str) return mfl_conn_tls.read_str(fd);
    char* buf = mfl_alloc(65536);
    mfl_dl_io_park(1);
    ssize_t n = MFL_SOCK_READ(fd, buf, 65535);
    mfl_dl_io_park(0);
    if (n > 0) mfl_dl_note(); /* got data = progress, so an active reader isn't "parked" */
    if (n < 0) n = 0;
    buf[n] = 0;
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes(buf, (size_t)n);
    return buf;
}
// mfl_read_bytes is the NUL-safe socket read: returns the raw bytes of one chunk
// (empty at EOF / on error). For binary wire protocols where read() (a C string)
// would truncate at the first 0 byte.
static mfl_bytes mfl_read_bytes(int64_t fd) {
    if (mfl_rr_mode == 2) {
        size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L);
        mfl_bytes b; b.data = (uint8_t*)mfl_alloc(L ? L : 1); b.len = (int64_t)L;
        if (L) memcpy(b.data, s, L); free(s); return b;
    }
    if (fd < 0 && mfl_conn_tls.read_bytes) return mfl_conn_tls.read_bytes(fd);
    mfl_bytes b; b.data = (uint8_t*)mfl_alloc(65536);
    mfl_dl_io_park(1);
    ssize_t n = MFL_SOCK_READ(fd, b.data, 65536);
    mfl_dl_io_park(0);
    if (n > 0) mfl_dl_note(); /* got data = progress */
    if (n < 0) n = 0;
    b.len = (int64_t)n;
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes((char*)b.data, (size_t)n);
    return b;
}
/* read_bytes_exact: exactly n bytes, or empty bytes if the stream ends, errors or
   times out first. The buffer grows with what actually arrives, so a large n that
   a peer merely declared costs nothing. */
static mfl_bytes mfl_read_bytes_exact(int64_t fd, int64_t n) {
    if (mfl_rr_mode == 2) {
        size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L);
        mfl_bytes b; b.data = (uint8_t*)mfl_alloc(L ? L : 1); b.len = (int64_t)L;
        if (L) memcpy(b.data, s, L); free(s); return b;
    }
    if (fd < 0 && mfl_conn_tls.read_exact) return mfl_conn_tls.read_exact(fd, n);
    size_t want = n > 0 ? (size_t)n : 0, got = 0, cap = want < 65536 ? want : 65536;
    uint8_t* tmp = (uint8_t*)malloc(cap ? cap : 1);
    mfl_dl_io_park(1);
    while (tmp && got < want) {
        if (got == cap) {
            cap = cap > want / 2 ? want : cap * 2;
            uint8_t* nt = (uint8_t*)realloc(tmp, cap);
            if (!nt) { free(tmp); tmp = NULL; break; }
            tmp = nt;
        }
        ssize_t r = MFL_SOCK_READ(fd, tmp + got, cap - got);
        if (r <= 0) break;
        got += (size_t)r;
        mfl_dl_note(); /* got data = progress */
    }
    mfl_dl_io_park(0);
    mfl_bytes b; b.len = (tmp && got == want) ? (int64_t)got : 0;
    b.data = (uint8_t*)mfl_alloc(b.len ? (size_t)b.len : 1);
    if (b.len) memcpy(b.data, tmp, (size_t)b.len);
    free(tmp);
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes((char*)b.data, (size_t)b.len);
    return b;
}
/* one writer at a time per fd (#747). A send that only partly completes is
   resumed, so without this another goroutine's bytes could land inside it (a
   WebSocket pong inside a message). A lock exists only while its fd is being
   written, and each fd has its own: a slow peer stalls writers to itself only.
   close() never waits for a writer. While any is inside, it only marks the lock
   closed, and the last writer to leave closes the fd: the number cannot be
   reused under a send that was already admitted. Writers that have not sent yet
   see the mark and stop. */
typedef struct mfl_wlock {
    struct mfl_wlock* next;
    int64_t fd;
    pthread_mutex_t mu;
    int refs;    /* guarded by mfl_wlocks_mu */
    int closed;  /* atomic; set once close() was called */
} mfl_wlock;
#define MFL_WLOCK_BUCKETS 256
static pthread_mutex_t mfl_wlocks_mu = PTHREAD_MUTEX_INITIALIZER;
static mfl_wlock* mfl_wlocks[MFL_WLOCK_BUCKETS];
static mfl_wlock** mfl_wlock_slot(int64_t fd) {   /* caller holds mfl_wlocks_mu */
    mfl_wlock** p = &mfl_wlocks[(uint64_t)fd % MFL_WLOCK_BUCKETS];
    while (*p && (*p)->fd != fd) p = &(*p)->next;
    return p;
}
static mfl_wlock* mfl_wlock_acquire(int64_t fd) {
    pthread_mutex_lock(&mfl_wlocks_mu);
    mfl_wlock** p = mfl_wlock_slot(fd);
    mfl_wlock* l = *p;
    if (!l) {
        l = (mfl_wlock*)calloc(1, sizeof(mfl_wlock));
        if (!l) mfl_panic("write: out of memory");
        l->fd = fd;
        pthread_mutex_init(&l->mu, NULL);
        *p = l;
    }
    l->refs++;
    pthread_mutex_unlock(&mfl_wlocks_mu);
    pthread_mutex_lock(&l->mu);
    return l;
}
static int mfl_wlock_closed(mfl_wlock* l) { return __atomic_load_n(&l->closed, __ATOMIC_SEQ_CST); }
static void mfl_wlock_release(mfl_wlock* l) {
    pthread_mutex_unlock(&l->mu);
    pthread_mutex_lock(&mfl_wlocks_mu);
    if (--l->refs == 0) {
        *mfl_wlock_slot(l->fd) = l->next;
        if (mfl_wlock_closed(l)) mfl_conn_close_now(l->fd);   /* the deferred close() */
        pthread_mutex_destroy(&l->mu);
        free(l);
    }
    pthread_mutex_unlock(&mfl_wlocks_mu);
}
/* close the fd now, or leave it to the last writer inside. Held under the table
   lock so no writer can be admitted between the lookup and the close. */
static void mfl_wlock_close(int64_t fd) {
    pthread_mutex_lock(&mfl_wlocks_mu);
    mfl_wlock* l = *mfl_wlock_slot(fd);
    if (l) __atomic_store_n(&l->closed, 1, __ATOMIC_SEQ_CST);
    else mfl_conn_close_now(fd);
    pthread_mutex_unlock(&mfl_wlocks_mu);
}
/* a write is an output side-effect: replay records/returns the byte count but performs
   no real send (the fd is a recorded sentinel, so writing would EPIPE). */
static int64_t mfl_write(int64_t fd, const char* s) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    int tls_io = fd < 0 && mfl_conn_tls.write_str != NULL;
    mfl_wlock* l = mfl_wlock_acquire(fd);
    int delegated = 0;
    int64_t r;
    if (mfl_wlock_closed(l)) r = -1;
    else if (tls_io) { r = mfl_conn_tls.write_str(fd, s); delegated = 1; }  /* the TLS impl logs its own result */
    else r = (int64_t)MFL_SOCK_WRITE(fd, s, strlen(s));
    mfl_wlock_release(l);
    if (mfl_rr_mode == 1 && !delegated) mfl_rr_io_log_i64(r);
    return r;
}
/* write the exact bytes of a buffer to an fd (NUL-safe, for binary responses). */
static int64_t mfl_write_bytes(int64_t fd, mfl_bytes b) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    int tls_io = fd < 0 && mfl_conn_tls.write_bytes != NULL;
    mfl_wlock* l = mfl_wlock_acquire(fd);
    int delegated = 0;
    int64_t r = 0;
    if (tls_io && !mfl_wlock_closed(l)) {
        r = mfl_conn_tls.write_bytes(fd, b); delegated = 1;   /* the TLS impl loops + logs */
    } else {
        size_t off = 0;
        while (off < (size_t)b.len && !mfl_wlock_closed(l)) {
            ssize_t w = MFL_SOCK_WRITE(fd, b.data + off, (size_t)b.len - off);
            if (w <= 0) break;
            off += (size_t)w;
        }
        r = (int64_t)off;
    }
    mfl_wlock_release(l);
    if (mfl_rr_mode == 1 && !delegated) mfl_rr_io_log_i64(r);
    return r;
}
static void mfl_close(int64_t fd) { mfl_wlock_close(fd); }
/* UDP. Connectionless datagrams: the peer's address travels with every packet
   instead of being fixed by a connect(), which is what trackers (BEP 15) and the
   DHT (BEP 5) need -- one socket talking to hundreds of hosts. A UDP fd shares
   close() and socket_timeout() with a TCP one; it does NOT work with
   read/write/read_bytes, which have no address to answer. */

/* udp_socket: open a UDP socket bound to a port (0 = an ephemeral port the OS
   picks, which is what a client wants). -1 on failure. */
static int64_t mfl_udp_socket(int64_t port) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    mfl_net_init();
    int fd = (int)MFL_SOCKET(AF_INET, SOCK_DGRAM | MFL_SOCK_CLOEXEC, 0);
    if (fd < 0) { if (mfl_rr_mode == 1) mfl_rr_io_log_i64(-1); return -1; }
    struct sockaddr_in a; memset(&a, 0, sizeof(a));
    a.sin_family = AF_INET; a.sin_addr.s_addr = htonl(INADDR_ANY);
    a.sin_port = htons((unsigned short)port);
    if (bind(fd, (struct sockaddr*)&a, sizeof(a)) != 0) {
        MFL_CLOSESOCK(fd);
        if (mfl_rr_mode == 1) mfl_rr_io_log_i64(-1);
        return -1;
    }
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64((int64_t)fd);
    return (int64_t)fd;
}

/* udp_sendto: send one datagram to host:port. Returns bytes sent, -1 on error.
   A datagram is all-or-nothing -- there is no partial-send loop as in
   write_bytes, because the kernel either takes the whole packet or none of it. */
static int64_t mfl_udp_sendto(int64_t fd, const char* host, int64_t port, mfl_bytes b) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    struct addrinfo hints, *res;
    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_INET; hints.ai_socktype = SOCK_DGRAM;
    char ps[16]; snprintf(ps, sizeof(ps), "%lld", (long long)port);
    if (mfl_getaddrinfo(host, ps, &hints, &res) != 0) { if (mfl_rr_mode == 1) mfl_rr_io_log_i64(-1); return -1; }
    ssize_t n = sendto((int)fd, (const char*)b.data, (size_t)b.len, 0, res->ai_addr, (int)res->ai_addrlen);
    mfl_freeaddrinfo(res);
    int64_t r = (int64_t)n;
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}

/* udp_recvfrom: receive one datagram -> (payload, sender ip, sender port).
   Empty payload with port 0 on timeout/error, so a caller distinguishes a real
   empty datagram (port != 0) from nothing arriving. Recorded like every other
   external read, so a replay reproduces the exchange with no network. */
typedef struct { mfl_bytes data; char* addr; int64_t port; } mfl_udp_result;
static mfl_udp_result mfl_udp_recvfrom(int64_t fd) {
    mfl_udp_result R;
    if (mfl_rr_mode == 2) {
        size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L);
        R.data.data = (uint8_t*)mfl_alloc(L ? L : 1); R.data.len = (int64_t)L;
        if (L) memcpy(R.data.data, s, L);
        free(s);
        { size_t AL; char* a = mfl_hexdec(mfl_io_pop(), &AL); R.addr = mfl_dup_arena(a, AL); free(a); }
        R.port = mfl_rr_io_pop_i64();
        return R;
    }
    struct sockaddr_in from; socklen_t fl = sizeof(from);
    memset(&from, 0, sizeof(from));
    uint8_t* buf = (uint8_t*)mfl_alloc(65536);
    mfl_dl_io_park(1);
    ssize_t n = recvfrom((int)fd, (char*)buf, 65536, 0, (struct sockaddr*)&from, &fl);
    mfl_dl_io_park(0);
    if (n > 0) mfl_dl_note(); /* got a datagram = progress, not a parked reader */
    R.data.data = buf;
    R.data.len = n > 0 ? (int64_t)n : 0;
    if (n < 0) {
        R.addr = mfl_alloc(1); R.addr[0] = 0; R.port = 0;
    } else {
        /* format the dotted quad by hand rather than via inet_ntop: that lives in
           <arpa/inet.h> on POSIX and <ws2tcpip.h> on Windows, and an implicit
           declaration would truncate its char* return to an int. */
        uint32_t ha = (uint32_t)ntohl(from.sin_addr.s_addr);
        char ip[16];
        int il = snprintf(ip, sizeof(ip), "%u.%u.%u.%u",
                          (unsigned)((ha >> 24) & 0xff), (unsigned)((ha >> 16) & 0xff),
                          (unsigned)((ha >> 8) & 0xff), (unsigned)(ha & 0xff));
        if (il < 0) il = 0;
        R.addr = mfl_alloc((size_t)il + 1);
        memcpy(R.addr, ip, (size_t)il);
        R.addr[il] = 0;
        R.port = (int64_t)ntohs(from.sin_port);
    }
    if (mfl_rr_mode == 1) {
        mfl_rr_io_log_bytes((char*)R.data.data, (size_t)R.data.len);
        mfl_rr_io_log_bytes(R.addr, strlen(R.addr));
        mfl_rr_io_log_i64(R.port);
    }
    return R;
}
`

// ttyRuntime is terminal raw mode + non-blocking single-key reads (termios +
// select), for TUIs and terminal games. Always-on for native; under wasm emitted
// only when raw_mode/read_key is used (a browser app references neither).
const ttyRuntime = `/* terminal raw mode + non-blocking single-key read (for TUIs and games).
   raw_mode(1) puts the tty in cbreak + no-echo with VMIN=0/VTIME=0 so reads
   never block; raw_mode(2) also turns signal keys off, so Ctrl-C arrives as a
   byte; raw_mode(0) restores the saved settings, and so does the program
   exiting or dying on SIGINT/SIGTERM/SIGHUP/SIGQUIT (#756).

   Windows has no termios (#517). The console equivalent clears the two flags
   that make it cook input, and a non-console handle — a pipe, a file, NUL —
   fails the same way tcgetattr does on a non-tty, so BOTH targets return -1
   there and read_key() still never blocks. That shared off-a-tty behaviour is
   what the cross-target test pins. */
#ifdef _WIN32
#include <conio.h>
static DWORD mfl_tty_saved_mode = 0;
static int mfl_tty_raw = 0;
static void mfl_tty_restore(void) {
    if (mfl_tty_raw) SetConsoleMode(GetStdHandle(STD_INPUT_HANDLE), mfl_tty_saved_mode);
}
static int64_t mfl_raw_mode(int64_t on) {
    HANDLE h = GetStdHandle(STD_INPUT_HANDLE);
    if (h == INVALID_HANDLE_VALUE || h == NULL) return -1;
    if (on) {
        DWORD m = mfl_tty_saved_mode;
        if (!mfl_tty_raw && !GetConsoleMode(h, &m)) return -1;   /* not a console: same as tcgetattr on a pipe */
        mfl_tty_saved_mode = m;
        m &= ~(ENABLE_LINE_INPUT | ENABLE_ECHO_INPUT);
        if (on == 2) m &= ~ENABLE_PROCESSED_INPUT;
        if (!SetConsoleMode(h, m)) return -1;
        static int hooked = 0;
        if (!hooked) { hooked = 1; atexit(mfl_tty_restore); }
        mfl_tty_raw = 1;
    } else {
        if (!mfl_tty_raw) return 0;
        SetConsoleMode(h, mfl_tty_saved_mode);
        mfl_tty_raw = 0;
    }
    return 0;
}
/* A console goes through _kbhit/_getch. A redirected stdin is a pipe or a file,
   where _kbhit means nothing — peek first so a read can never block, which is
   what the select() guard does on the POSIX side. */
static char* mfl_read_key(void) {
    char* buf = mfl_alloc(2);
    buf[0] = 0; buf[1] = 0;
    HANDLE h = GetStdHandle(STD_INPUT_HANDLE);
    if (h == INVALID_HANDLE_VALUE || h == NULL) return buf;
    DWORD m;
    if (GetConsoleMode(h, &m)) {
        if (_kbhit()) { int c = _getch(); if (c > 0) buf[0] = (char)c; }
        return buf;
    }
    if (GetFileType(h) == FILE_TYPE_PIPE) {
        DWORD avail = 0;
        if (!PeekNamedPipe(h, NULL, 0, NULL, &avail, NULL) || avail == 0) return buf;
    }
    DWORD got = 0;
    char c = 0;
    if (ReadFile(h, &c, 1, &got, NULL) && got == 1) buf[0] = c;
    return buf;
}
#else
static struct termios mfl_tty_saved;
static int mfl_tty_raw = 0;
static void mfl_tty_restore(void) {
    if (mfl_tty_raw) tcsetattr(STDIN_FILENO, TCSANOW, &mfl_tty_saved);
}
#ifndef __wasm__
/* only async-signal-safe calls here. SA_RESETHAND has already restored the
   default action, so the re-raise ends the process with the same signal. */
static void mfl_tty_on_signal(int sig) { mfl_tty_restore(); raise(sig); }
#endif
static void mfl_tty_hook(void) {
    static int hooked = 0;
    if (hooked) return;
    hooked = 1;
    atexit(mfl_tty_restore);
#ifndef __wasm__
    int sigs[] = { SIGINT, SIGTERM, SIGHUP, SIGQUIT };
    for (int i = 0; i < 4; i++) {
        struct sigaction old, sa;
        /* leave an ignored (nohup) or already handled signal alone */
        if (sigaction(sigs[i], NULL, &old) != 0 || old.sa_handler != SIG_DFL) continue;
        memset(&sa, 0, sizeof sa);
        sa.sa_handler = mfl_tty_on_signal;
        sa.sa_flags = SA_RESETHAND;
        sigaction(sigs[i], &sa, NULL);
    }
#endif
}
static int64_t mfl_raw_mode(int64_t on) {
    if (on) {
        struct termios t = mfl_tty_saved;
        if (!mfl_tty_raw && tcgetattr(STDIN_FILENO, &t) != 0) return -1;
        mfl_tty_saved = t;
        t.c_lflag &= ~(ICANON | ECHO);
        if (on == 2) t.c_lflag &= ~ISIG;
        t.c_cc[VMIN] = 0;
        t.c_cc[VTIME] = 0;
        if (tcsetattr(STDIN_FILENO, TCSANOW, &t) != 0) return -1;
        mfl_tty_raw = 1;
        mfl_tty_hook();
    } else {
        if (!mfl_tty_raw) return 0;
        tcsetattr(STDIN_FILENO, TCSANOW, &mfl_tty_saved);
        mfl_tty_raw = 0;
    }
    return 0;
}
/* non-blocking read of one key; a 1-char string, or "" if nothing is waiting.
   In raw mode VMIN=0 already makes read() return immediately; otherwise poll
   with select() so we never block. */
static char* mfl_read_key(void) {
    char* buf = mfl_alloc(2);
    buf[0] = 0; buf[1] = 0;
    unsigned char c = 0;
    if (mfl_tty_raw) {
        if (read(STDIN_FILENO, &c, 1) == 1) buf[0] = (char)c;
    } else {
        fd_set fds; FD_ZERO(&fds); FD_SET(STDIN_FILENO, &fds);
        struct timeval tv; tv.tv_sec = 0; tv.tv_usec = 0;
        if (select(STDIN_FILENO + 1, &fds, NULL, NULL, &tv) > 0) {
            if (read(STDIN_FILENO, &c, 1) == 1) buf[0] = (char)c;
        }
    }
    return buf;
}
#endif
`

// zlibRuntime provides zlib compression/decompression over the bytes type,
// plus the raw deflate (zip method 8) and crc32 builtins zip-based formats
// (.xlsx/.ods/.docx) need. Emitted (and linked, -lz) only when a program calls
// one of the zlib_*/deflate_*/crc32 builtins.
const zlibRuntime = `#include <zlib.h>

/* Shared deflate pump behind zlib_compress (wbits 15) and deflate_compress
   (wbits -15 — the raw zip method-8 payload). avail_in/avail_out are uInt, so
   input is offered and output accepted in <=4 GiB windows. Input is fed with
   Z_NO_FLUSH — under Z_FINISH deflate ends the stream the moment avail_in
   hits 0, which would truncate at each window boundary — and Z_FINISH is used
   only once every input byte has been consumed. The whole stream must fit the
   bound-sized buffer; empty bytes on any failure. */
static mfl_bytes mfl_zlib_deflate_w(mfl_bytes in, int wbits, int64_t level) {
    mfl_bytes out; out.len = 0; out.data = (uint8_t*)mfl_alloc(1);
    if (level < -1) level = -1;
    if (level > 9) level = 9;
    uLong bound = compressBound((uLong)in.len);
    if (bound > (uLong)INT64_MAX) return out;
    uint8_t* buf = (uint8_t*)mfl_alloc(bound ? bound : 1);
    z_stream z;
    memset(&z, 0, sizeof(z));
    z.next_in = in.data;
    z.next_out = buf;
    if (deflateInit2(&z, (int)level, Z_DEFLATED, wbits, 8, Z_DEFAULT_STRATEGY) != Z_OK) return out;
    size_t in_pos = 0, out_pos = 0;
    int rc = Z_OK;
    while (rc == Z_OK) {
        int more_in = in_pos < (size_t)in.len;
        if (z.avail_in == 0 && more_in) {
            size_t left = (size_t)in.len - in_pos;
            z.next_in = in.data + in_pos;
            z.avail_in = left > 0xFFFFFFFFu ? 0xFFFFFFFFu : (uInt)left;
        }
        size_t room = (size_t)bound - out_pos;
        if (room == 0) { rc = Z_BUF_ERROR; break; }
        z.next_out = buf + out_pos;
        z.avail_out = room > 0xFFFFFFFFu ? 0xFFFFFFFFu : (uInt)room;
        uInt bin = z.avail_in, bout = z.avail_out;
        rc = deflate(&z, more_in ? Z_NO_FLUSH : Z_FINISH);
        in_pos += bin - z.avail_in;
        out_pos += bout - z.avail_out;
        if (bin == z.avail_in && bout == z.avail_out) { rc = Z_BUF_ERROR; break; }
    }
    if (rc == Z_STREAM_END) {
        out.len = (int64_t)out_pos;
        out.data = (uint8_t*)mfl_alloc(out.len ? out.len : 1);
        if (out.len) memcpy(out.data, buf, (size_t)out.len);
    }
    deflateEnd(&z);
    return out;
}

/* zlib-compress data at the given level (0-9, -1 for default). Returns the
   raw zlib stream bytes, or empty bytes if deflate fails. */
static mfl_bytes mfl_zlib_compress(mfl_bytes in, int64_t level) {
    return mfl_zlib_deflate_w(in, 15, level);
}

/* Shared inflate core for zlib_decompress (wbits 15) and deflate_decompress
   (wbits -15: raw deflate, the zip method-8 payload). The output buffer grows
   on demand; max_out < 0 means unbounded, otherwise output longer than max_out
   fails. The internal ceiling is max_out+1 so a stream ending exactly at the
   bound still reports Z_STREAM_END rather than looking truncated. One byte of
   headroom also keeps "exactly max_out" distinguishable from "over max_out".
   avail_in/avail_out are uInt: input past 4 GiB is fed in windows and the
   initial output guess is capped at 1 GiB (the grow loop takes over from
   there). Empty bytes on any error (invalid data, wrong format, allocation
   failure). */
static mfl_bytes mfl_zlib_inflate(mfl_bytes in, int wbits, int64_t max_out) {
    mfl_bytes out; out.len = 0; out.data = (uint8_t*)mfl_alloc(1);
    if (in.len == 0 || max_out == 0) return out;
    if (max_out < 0) max_out = INT64_MAX;
    size_t lim = (size_t)max_out + 1;
    size_t cap = (size_t)in.len * 4;
    if (cap < 256) cap = 256;
    if (cap > 0x40000000u) cap = 0x40000000u;
    if (cap > lim) cap = lim;
    uint8_t* buf = (uint8_t*)malloc(cap);
    if (!buf) return out;
    z_stream z;
    memset(&z, 0, sizeof(z));
    z.next_in = in.data;
    z.avail_in = in.len > 0xFFFFFFFFLL ? 0xFFFFFFFFu : (uInt)in.len;
    if (inflateInit2(&z, wbits) != Z_OK) { free(buf); return out; }
    size_t have = 0, in_pos = 0;
    for (;;) {
        if (have == cap) {
            if (cap >= lim) { free(buf); inflateEnd(&z); return out; }
            size_t need = cap * 2;
            if (need < cap || need > lim) need = lim;
            uint8_t* nb = (uint8_t*)realloc(buf, need);
            if (!nb) { free(buf); inflateEnd(&z); return out; }
            buf = nb; cap = need;
        }
        z.next_out = buf + have;
        size_t room = cap - have;
        z.avail_out = room > 0xFFFFFFFFu ? 0xFFFFFFFFu : (uInt)room;
        uInt before = z.avail_out, bin = z.avail_in;
        int rc = inflate(&z, Z_NO_FLUSH);
        have += before - z.avail_out;
        in_pos += bin - z.avail_in;
        if (rc == Z_STREAM_END) break;
        if (rc != Z_OK) { free(buf); inflateEnd(&z); return out; }
        if (z.avail_in == 0 && in_pos < (size_t)in.len) {
            size_t left = (size_t)in.len - in_pos;
            z.next_in = in.data + in_pos;
            z.avail_in = left > 0xFFFFFFFFu ? 0xFFFFFFFFu : (uInt)left;
        }
    }
    if (have > (size_t)max_out) { free(buf); inflateEnd(&z); return out; }
    out.len = (int64_t)have;
    out.data = (uint8_t*)mfl_alloc(out.len ? out.len : 1);
    if (out.len) memcpy(out.data, buf, (size_t)out.len);
    free(buf);
    inflateEnd(&z);
    return out;
}

/* zlib-decompress a raw zlib stream. Returns the uncompressed bytes, or empty
   bytes on any error (invalid data, wrong format, allocation failure). */
static mfl_bytes mfl_zlib_decompress(mfl_bytes in) {
    return mfl_zlib_inflate(in, 15, -1);
}

/* deflate-decompress a RAW deflate stream (no zlib header/Adler trailer — the
   zip method-8 payload inside .xlsx/.ods/.docx entries), unbounded. For
   trusted input only — bound the output with the 2-arg form
   (mfl_zlib_deflate_decompress_max) for untrusted archives. */
static mfl_bytes mfl_zlib_deflate_decompress(mfl_bytes in) {
    return mfl_zlib_inflate(in, -15, -1);
}

/* bounded deflate-decompress: empty bytes on error, on a non-positive bound,
   or if the stream expands past max_out bytes — pass the uncompressed size
   from the zip directory as max_out (the zip-bomb guard for untrusted
   archive input). */
static mfl_bytes mfl_zlib_deflate_decompress_max(mfl_bytes in, int64_t max_out) {
    mfl_bytes out; out.len = 0; out.data = (uint8_t*)mfl_alloc(1);
    if (max_out <= 0) return out;
    return mfl_zlib_inflate(in, -15, max_out);
}

/* deflate-compress data as a RAW deflate stream (windowBits -15, no zlib
   wrapper) at the given level — the bytes a zip method-8 entry stores. */
static mfl_bytes mfl_zlib_deflate_compress(mfl_bytes in, int64_t level) {
    return mfl_zlib_deflate_w(in, -15, level);
}

/* CRC-32 (the IEEE polynomial zip/gzip use for entry checksums) of a bytes
   value, returned as an int in 0..4294967295. */
static int64_t mfl_zlib_crc32(mfl_bytes in) {
    uLong crc = crc32(0L, Z_NULL, 0);
    size_t off = 0, n = (size_t)in.len;
    while (off < n) {
        size_t left = n - off;
        uInt chunk = left > 0xFFFFFFFFu ? 0xFFFFFFFFu : (uInt)left;
        crc = crc32(crc, in.data + off, chunk);
        off += chunk;
    }
    return (int64_t)(uint32_t)crc;
}
`

// imageStbC returns the three vendored stb headers (vendor/stb, public domain)
// as one C fragment: each is emitted under its *_IMPLEMENTATION define so the
// generated program compiles the implementations inline — self-contained, no
// system image library and no -l flags on any target. The headers are gzipped
// in the binary and decompressed here; only image_* programs pay for it.
func imageStbC() (string, error) {
	var out strings.Builder
	parts := []struct {
		def string
		gz  []byte
	}{
		{"STB_IMAGE_IMPLEMENTATION", stbImageGH},
		{"STB_IMAGE_WRITE_IMPLEMENTATION", stbImageWriteGH},
		{"STB_IMAGE_RESIZE_IMPLEMENTATION", stbImageResizeGH},
	}
	for _, p := range parts {
		raw, err := gunzip(p.gz)
		if err != nil {
			return "", fmt.Errorf("stb header: %w", err)
		}
		fmt.Fprintf(&out, "#define %s\n", p.def)
		out.Write(raw)
		out.WriteByte('\n')
	}
	return out.String(), nil
}

// imageRuntime wraps the vendored stb headers (emitted just above it by
// imageStbC) behind int image handles for the image_* builtins: decode any
// stb-supported format (PNG/JPEG/TGA/BMP/GIF/...), query geometry, copy the
// raw samples out as bytes, resize, re-encode to PNG/JPEG/BMP/TGA bytes, and
// diff two same-size images. A handle is a pointer to an mfl_image — malloc'd,
// like a sqlite handle, so image_free releases it independently of the arena.
// Pixels keep the file's native channel count (1 gray, 2 gray+alpha, 3 RGB,
// 4 RGBA); image_channels reports the layout image_pixels returns.
const imageRuntime = `typedef struct { int w, h, c; unsigned char* px; } mfl_image;

static mfl_image* mfl_image_ptr(int64_t h) { return (mfl_image*)(intptr_t)h; }

/* decode an encoded image (PNG/JPEG/TGA/BMP/GIF/PSD/HDR/PIC/PNM — whatever
   stb_image reads) to raw interleaved samples. Returns an image handle, or 0
   on undecodable input. */
static int64_t mfl_image_decode(mfl_bytes in) {
    if (in.data == NULL || in.len <= 0) return 0;
    int w = 0, h = 0, c = 0;
    /* stbi_load_from_memory takes an int length; past 2 GiB the input cannot
       be a real encoded image anyway. */
    int ilen = in.len > 2147483647LL ? 2147483647 : (int)in.len;
    unsigned char* px = stbi_load_from_memory(in.data, ilen, &w, &h, &c, 0);
    if (px == NULL) return 0;
    mfl_image* im = (mfl_image*)calloc(1, sizeof(mfl_image));
    if (im == NULL) { stbi_image_free(px); return 0; }
    im->w = w; im->h = h; im->c = c; im->px = px;
    return (int64_t)(intptr_t)im;
}
static int64_t mfl_image_width(int64_t h)    { mfl_image* im = mfl_image_ptr(h); return im ? im->w : 0; }
static int64_t mfl_image_height(int64_t h)   { mfl_image* im = mfl_image_ptr(h); return im ? im->h : 0; }
static int64_t mfl_image_channels(int64_t h) { mfl_image* im = mfl_image_ptr(h); return im ? im->c : 0; }
static void mfl_image_free(int64_t h) {
    mfl_image* im = mfl_image_ptr(h);
    if (im) { stbi_image_free(im->px); free(im); }
}
/* raw interleaved samples, w*h*channels bytes in row-major order. */
static mfl_bytes mfl_image_pixels(int64_t h) {
    mfl_bytes b; b.len = 0; b.data = (uint8_t*)mfl_alloc(1);
    mfl_image* im = mfl_image_ptr(h);
    if (im == NULL) return b;
    size_t n = (size_t)im->w * (size_t)im->h * (size_t)im->c;
    b.data = (uint8_t*)mfl_alloc(n ? n : 1);
    if (n) memcpy(b.data, im->px, n);
    b.len = (int64_t)n;
    return b;
}
/* scale to nw x nh (sRGB-aware Mitchell/cubic filter) as a NEW image handle;
   0 on bad args or alloc failure. The source handle stays valid. */
static int64_t mfl_image_resize(int64_t h, int64_t nw, int64_t nh) {
    mfl_image* im = mfl_image_ptr(h);
    if (im == NULL || nw <= 0 || nh <= 0 || nw > 16777216 || nh > 16777216) return 0;
    size_t n = (size_t)nw * (size_t)nh * (size_t)im->c;
    unsigned char* out = (unsigned char*)malloc(n ? n : 1);
    if (out == NULL) return 0;
    int alpha = im->c == 2 ? 1 : im->c == 4 ? 3 : STBIR_ALPHA_CHANNEL_NONE;
    int ok = stbir_resize_uint8_srgb(im->px, im->w, im->h, 0, out, (int)nw, (int)nh, 0,
                                     im->c, alpha, 0);
    if (!ok) { free(out); return 0; }
    mfl_image* r = (mfl_image*)calloc(1, sizeof(mfl_image));
    if (r == NULL) { free(out); return 0; }
    r->w = (int)nw; r->h = (int)nh; r->c = im->c; r->px = out;
    return (int64_t)(intptr_t)r;
}
/* stb_image_write callback target: a growable byte buffer. */
typedef struct { unsigned char* data; size_t len, cap; int oom; } mfl_img_wbuf;
static void mfl_img_write_cb(void* ctx, void* data, int size) {
    mfl_img_wbuf* b = (mfl_img_wbuf*)ctx;
    if (size <= 0) return;
    if (b->len + (size_t)size > b->cap) {
        size_t nc = b->cap ? b->cap : 8192;
        while (nc < b->len + (size_t)size) nc *= 2;
        unsigned char* nd = (unsigned char*)realloc(b->data, nc);
        if (nd == NULL) { b->oom = 1; return; }
        b->data = nd; b->cap = nc;
    }
    memcpy(b->data + b->len, data, (size_t)size);
    b->len += (size_t)size;
}
/* encode an image to "png", "jpg"/"jpeg", "bmp" or "tga" bytes. quality is the
   JPEG quality (1-100, <=0 for stb's default 90) and ignored by the lossless
   formats. Empty bytes on a bad handle, unknown format, or encode failure. */
static mfl_bytes mfl_image_encode(int64_t h, const char* fmt, int64_t quality) {
    mfl_bytes b; b.len = 0; b.data = (uint8_t*)mfl_alloc(1);
    mfl_image* im = mfl_image_ptr(h);
    if (im == NULL || fmt == NULL) return b;
    mfl_img_wbuf wb; wb.data = NULL; wb.len = 0; wb.cap = 0; wb.oom = 0;
    int ok = 0;
    if (strcmp(fmt, "png") == 0)
        ok = stbi_write_png_to_func(mfl_img_write_cb, &wb, im->w, im->h, im->c, im->px, 0);
    else if (strcmp(fmt, "bmp") == 0)
        ok = stbi_write_bmp_to_func(mfl_img_write_cb, &wb, im->w, im->h, im->c, im->px);
    else if (strcmp(fmt, "tga") == 0)
        ok = stbi_write_tga_to_func(mfl_img_write_cb, &wb, im->w, im->h, im->c, im->px);
    else if (strcmp(fmt, "jpg") == 0 || strcmp(fmt, "jpeg") == 0)
        ok = stbi_write_jpg_to_func(mfl_img_write_cb, &wb, im->w, im->h, im->c, im->px, (int)quality);
    if (!ok || wb.oom) { free(wb.data); return b; }
    b.data = (uint8_t*)mfl_alloc(wb.len ? wb.len : 1);
    if (wb.len) memcpy(b.data, wb.data, wb.len);
    b.len = (int64_t)wb.len;
    free(wb.data);
    return b;
}
/* mean absolute per-sample difference between two images, 0-255 — the
   change-gate metric for screen-frame loops. Images must share width and
   height; when their channel counts differ the shared prefix channels are
   compared. -1 on a bad handle or mismatched dimensions. */
static int64_t mfl_image_diff(int64_t ha, int64_t hb) {
    mfl_image* a = mfl_image_ptr(ha);
    mfl_image* b = mfl_image_ptr(hb);
    if (a == NULL || b == NULL) return -1;
    if (a->w != b->w || a->h != b->h) return -1;
    int c = a->c < b->c ? a->c : b->c;
    if (c <= 0) return -1;
    int64_t npx = (int64_t)a->w * (int64_t)a->h;
    uint64_t sum = 0;
    for (int64_t p = 0; p < npx; p++) {
        const unsigned char* pa = a->px + (size_t)p * (size_t)a->c;
        const unsigned char* pb = b->px + (size_t)p * (size_t)b->c;
        for (int k = 0; k < c; k++) {
            int d = (int)pa[k] - (int)pb[k];
            sum += (uint64_t)(d < 0 ? -d : d);
        }
    }
    return (int64_t)(sum / ((uint64_t)npx * (uint64_t)c));
}
`

// tlsCoreRuntime holds the shared OpenSSL plumbing (a verified TLS dial) used by
// both the HTTPS client and the WebSocket client. Emitted whenever a program
// uses native TLS (https_* or wss_*); linked against -lssl -lcrypto. A single
// process-global SSL_CTX is shared across all connections (OpenSSL makes SSL_new
// on a shared CTX thread-safe), so per-connection setup is just SSL_new+connect.
const tlsCoreRuntime = `#include <openssl/ssl.h>
#include <openssl/err.h>
#include <openssl/rand.h>
#include <openssl/pem.h>
#include <openssl/sha.h>
#include <openssl/x509.h>
#ifdef _WIN32
/* mingw-w64 lacks the GNU strcasestr the HTTP header parsing below uses; provide
   a small portable one and route the calls through it (#517 Phase TLS). */
static char* mfl_strcasestr(const char* h, const char* n) {
    if (!*n) return (char*)h;
    for (; *h; h++) {
        const char* a = h; const char* b = n;
        while (*a && *b && tolower((unsigned char)*a) == tolower((unsigned char)*b)) { a++; b++; }
        if (!*b) return (char*)h;
    }
    return NULL;
}
#define strcasestr mfl_strcasestr
#endif

#ifdef MFL_HAS_CABUNDLE
/* Compiled in by build.go (machin build --static) as a separate translation
   unit from the embedded, gzipped vendor/certs/cacert.pem.gz. Not present in a
   normal (non-static) build. */
extern const unsigned char mfl_ca_bundle_pem[];
extern const unsigned long mfl_ca_bundle_pem_len;
#endif

/* TLS conn handles (#824): tls_accept/tls_client_fd return a handle encoding a
   slot in mfl_tls_slots — always negative, so it can never be mistaken for a
   small positive fd — and the fd builtins in netRuntime dispatch h < 0 to the
   impls mfl_conn_tls_register installs below. The handle therefore doubles as
   a conn for read/write/read_bytes/write_bytes/read_bytes_exact/close/
   socket_timeout/peer_addr, unchanged whether the connection is plain or TLS.
   The SLOT, not the SSL* itself, carries the live/closed state: SSL_new
   recycles freed SSL* addresses constantly, so keying dedup on the pointer
   would alias a new conn onto a closed one's tombstone. */
#define MFL_TLS_MAX_CONNS 8192
typedef struct { SSL* ssl; int state; } mfl_tls_slot;   /* state: 0 free, 1 live, 2 closing */
static mfl_tls_slot mfl_tls_slots[MFL_TLS_MAX_CONNS];
static pthread_mutex_t mfl_tls_slots_mu = PTHREAD_MUTEX_INITIALIZER;
#define MFL_TLS_HANDLE(i) ((int64_t)(-((int64_t)(i) + 1)))
#define MFL_TLS_INDEX(h) ((int)(-(h) - 1))
/* the live SSL* for a conn handle, NULL when the slot is free/closing/invalid.
   hangup NULLs ssl under the table lock before SSL_free, so a stale read fails
   safe; the residual check-then-use window is the same class of race the fd
   path already accepts (a write admitted before close() lands). */
static SSL* mfl_tls_slot_ssl(int64_t h) {
    int idx = MFL_TLS_INDEX(h);
    if (idx < 0 || idx >= MFL_TLS_MAX_CONNS) return NULL;
    mfl_tls_slot* s = &mfl_tls_slots[idx];
    if (__atomic_load_n(&s->state, __ATOMIC_SEQ_CST) != 1) return NULL;
    SSL* ssl = __atomic_load_n(&s->ssl, __ATOMIC_SEQ_CST);
    if (!ssl) return NULL;
    if (__atomic_load_n(&s->state, __ATOMIC_SEQ_CST) != 1 ||
        __atomic_load_n(&s->ssl, __ATOMIC_SEQ_CST) != ssl) return NULL;
    return ssl;
}
static int64_t mfl_tls_slot_alloc(SSL* ssl) {
    pthread_mutex_lock(&mfl_tls_slots_mu);
    for (int i = 0; i < MFL_TLS_MAX_CONNS; i++) {
        if (mfl_tls_slots[i].state == 0) {
            __atomic_store_n(&mfl_tls_slots[i].ssl, ssl, __ATOMIC_SEQ_CST);
            __atomic_store_n(&mfl_tls_slots[i].state, 1, __ATOMIC_SEQ_CST);
            pthread_mutex_unlock(&mfl_tls_slots_mu);
            return MFL_TLS_HANDLE(i);
        }
    }
    pthread_mutex_unlock(&mfl_tls_slots_mu);
    return 0;
}

static void mfl_conn_tls_register(void);

/* TLS handshake failure taxonomy for tls_error (#889): the client builtins
   record WHY they refused — "" on success, else one of "ca" (the supplied CA
   PEM held no usable certificate), "name" (hostname/CN-SAN mismatch),
   "chain" (no path to a trusted root), "expired", "pin" (leaf SHA-256 did not
   match the pin) or "tls" (anything else: protocol, EOF, memory). */
static pthread_mutex_t mfl_tls_err_mu = PTHREAD_MUTEX_INITIALIZER;
static char mfl_tls_lasterr[40] = "";
static void mfl_tls_set_err(const char* e) {
    pthread_mutex_lock(&mfl_tls_err_mu);
    snprintf(mfl_tls_lasterr, sizeof(mfl_tls_lasterr), "%s", mfl_s(e));
    pthread_mutex_unlock(&mfl_tls_err_mu);
}
/* X509_verify_cert's result -> the tls_error word. Anything unlisted is a
   trust-chain problem, which is what "chain" means to the caller. */
static const char* mfl_tls_verify_errstr(long v) {
    switch (v) {
    case X509_V_ERR_CERT_HAS_EXPIRED:
    case X509_V_ERR_CERT_NOT_YET_VALID:
    case X509_V_ERR_ERROR_IN_CERT_NOT_BEFORE_FIELD:
    case X509_V_ERR_ERROR_IN_CERT_NOT_AFTER_FIELD:
        return "expired";
    case X509_V_ERR_HOSTNAME_MISMATCH:
        return "name";
    default:
        return "chain";
    }
}
/* leaf-certificate accessor: SSL_get_peer_certificate is a deprecated alias
   for SSL_get1_peer_certificate on OpenSSL 3 — both return a new reference
   the caller must X509_free. */
#if OPENSSL_VERSION_NUMBER >= 0x30000000L
#define MFL_SSL_PEER_CERT(ssl) SSL_get1_peer_certificate(ssl)
#else
#define MFL_SSL_PEER_CERT(ssl) SSL_get_peer_certificate(ssl)
#endif

static SSL_CTX* mfl_ssl_ctx(void) {
    static SSL_CTX* ctx = NULL;
    static pthread_mutex_t mu = PTHREAD_MUTEX_INITIALIZER;
    pthread_mutex_lock(&mu);
    if (!ctx) {
        ctx = SSL_CTX_new(TLS_client_method());
        if (ctx) {
            SSL_CTX_set_default_verify_paths(ctx);
#ifdef MFL_HAS_CABUNDLE
            /* Fallback trust roots for a static binary running with no system CA
               store (e.g. FROM scratch) — added alongside, not instead of, whatever
               the system store above already loaded. */
            BIO* cabio = BIO_new_mem_buf(mfl_ca_bundle_pem, (int)mfl_ca_bundle_pem_len);
            if (cabio) {
                X509_STORE* store = SSL_CTX_get_cert_store(ctx);
                X509* cert;
                while ((cert = PEM_read_bio_X509(cabio, NULL, NULL, NULL)) != NULL) {
                    X509_STORE_add_cert(store, cert); /* dup return (already present) is harmless */
                    X509_free(cert);
                }
                BIO_free(cabio);
            }
#endif
        }
    }
    pthread_mutex_unlock(&mu);
    return ctx;
}

/* the handshake half of a client dial on a caller-supplied SSL_CTX: SNI +
   optional hostname check, then SSL_connect. verifyPeer selects chain+name
   verification (SSL_VERIFY_PEER) vs. none — the pin builtin (#889) checks the
   leaf itself after the handshake, so it must not fail on an unpublished CA.
   host NULL/"" skips SNI and the hostname check (pin mode has no name arg).
   On failure the tls_error word is set and NULL returned; fd is left open —
   used both by dial (which owns the fd it just opened) and by the
   tls_client_fd family/STARTTLS (caller-owned fd). */
static SSL* mfl_tls_handshake_ctx(int fd, const char* host, SSL_CTX* ctx, int verifyPeer) {
    SSL* ssl = SSL_new(ctx);
    if (!ssl) { mfl_tls_set_err("tls"); return NULL; }
    SSL_set_fd(ssl, fd);
    if (host && *host) {
        SSL_set_tlsext_host_name(ssl, host);
        SSL_set1_host(ssl, host);
    }
    SSL_set_verify(ssl, verifyPeer ? SSL_VERIFY_PEER : SSL_VERIFY_NONE, NULL);
    if (SSL_connect(ssl) != 1) {
        if (verifyPeer) {
            long v = SSL_get_verify_result(ssl);
            mfl_tls_set_err(v == X509_V_OK ? "tls" : mfl_tls_verify_errstr(v));
        } else {
            mfl_tls_set_err("tls");
        }
        SSL_free(ssl);
        return NULL;
    }
    return ssl;
}

/* the handshake half of a client dial: SNI + verified hostname on an already-
   connected fd, against the shared system-CA context. Does NOT close fd on
   failure — used both by dial (which owns the fd it just opened) and by
   tls_client_fd/STARTTLS (which upgrades a caller-owned fd already in use for
   a plaintext exchange; the caller decides whether to close it). On failure,
   *stage (if non-NULL) is set to "tls". */
static SSL* mfl_tls_handshake_client(int fd, const char* host, const char** stage) {
    SSL_CTX* ctx = mfl_ssl_ctx();
    if (!ctx) { mfl_tls_set_err("tls"); if (stage) *stage = "tls"; return NULL; }
    SSL* ssl = mfl_tls_handshake_ctx(fd, host, ctx, 1);
    if (!ssl && stage) *stage = "tls";
    return ssl;
}

/* dial host:port and complete a verified TLS handshake (SNI + hostname).
   Returns a connected SSL* (fd retrievable via SSL_get_fd) or NULL. On failure,
   *stage (if non-NULL) is set to why: "dns", "connect", or "tls". */
static SSL* mfl_tls_dial_e(const char* host, int port, const char** stage) {
    mfl_net_init();   /* winsock startup on Windows; no-op on POSIX (#517 Phase TLS) */
    struct addrinfo hints, *res = NULL;
    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_UNSPEC;
    hints.ai_socktype = SOCK_STREAM;
    char ports[16];
    snprintf(ports, sizeof(ports), "%d", port);
    if (mfl_getaddrinfo(host, ports, &hints, &res) != 0) { if (stage) *stage = "dns"; return NULL; }
    int fd = -1;
    for (struct addrinfo* a = res; a; a = a->ai_next) {
        fd = MFL_SOCKET(a->ai_family, a->ai_socktype | MFL_SOCK_CLOEXEC, a->ai_protocol);
        if (fd < 0) continue;
        if (connect(fd, a->ai_addr, (int)a->ai_addrlen) == 0) break;
        MFL_CLOSESOCK(fd);
        fd = -1;
    }
    mfl_freeaddrinfo(res);
    if (fd < 0) { if (stage) *stage = "connect"; return NULL; }
    SSL* ssl = mfl_tls_handshake_client(fd, host, stage);
    if (!ssl) { MFL_CLOSESOCK(fd); return NULL; } /* dial owns fd: close it on handshake failure */
    return ssl;
}

static SSL* mfl_tls_dial(const char* host, int port) { return mfl_tls_dial_e(host, port, NULL); }

static void mfl_tls_hangup(SSL* ssl) {
    if (!ssl) return;
    int fd = SSL_get_fd(ssl);
    SSL_shutdown(ssl);
    if (fd >= 0) MFL_CLOSESOCK(fd);
    SSL_free(ssl);
}

/* tls_client_fd: the STARTTLS primitive — upgrade an already-connected,
   plaintext-negotiated fd (from a plain dial()) to TLS in place. Does not close
   fd on failure (caller owns it, e.g. to log/close/retry plaintext). */
static int64_t mfl_tls_client_fd(int64_t fd, const char* host) {
    SSL* ssl = mfl_tls_handshake_client((int)fd, host, NULL);
    if (!ssl) return 0;
    mfl_conn_tls_register();
    int64_t h = mfl_tls_slot_alloc(ssl);
    if (h == 0) { mfl_tls_hangup(ssl); mfl_tls_set_err("tls"); return 0; }   /* conn table full */
    mfl_tls_set_err("");
    return h;
}

/* tls_client_fd_ca (#889): like tls_client_fd, but verify the chain against ONLY
   the caller-supplied PEM CA(s) (private-CA LAN devices) — the public bundle is
   not consulted, and verification is never skipped. Name is checked against
   CN/SAN. Does not close fd on failure. */
static int64_t mfl_tls_client_fd_ca(int64_t fd, const char* host, const char* ca_pem) {
    if (!ca_pem) { mfl_tls_set_err("ca"); return 0; }
    SSL_CTX* ctx = SSL_CTX_new(TLS_client_method());
    if (!ctx) { mfl_tls_set_err("tls"); return 0; }
    BIO* bio = BIO_new_mem_buf(ca_pem, -1);
    X509_STORE* st = SSL_CTX_get_cert_store(ctx);
    int n = 0;
    if (bio && st) {
        X509* x;
        while ((x = PEM_read_bio_X509(bio, NULL, NULL, NULL)) != NULL) {
            if (X509_STORE_add_cert(st, x) == 1) n++;
            X509_free(x);
        }
    }
    if (bio) BIO_free(bio);
    if (n == 0) { SSL_CTX_free(ctx); mfl_tls_set_err("ca"); return 0; }
    SSL* ssl = SSL_new(ctx);
    SSL_CTX_free(ctx);   /* ssl holds its own reference */
    if (!ssl) { mfl_tls_set_err("tls"); return 0; }
    SSL_set_fd(ssl, (int)fd);
    SSL_set_tlsext_host_name(ssl, host);
    SSL_set1_host(ssl, host);
    SSL_set_verify(ssl, SSL_VERIFY_PEER, NULL);
    if (SSL_connect(ssl) != 1) {
        long v = SSL_get_verify_result(ssl);
        mfl_tls_set_err(v == X509_V_OK ? "tls" : mfl_tls_verify_errstr(v));
        SSL_free(ssl);
        return 0;
    }
    mfl_conn_tls_register();
    int64_t h = mfl_tls_slot_alloc(ssl);
    if (h == 0) { mfl_tls_hangup(ssl); mfl_tls_set_err("tls"); return 0; }
    mfl_tls_set_err("");
    return h;
}

/* tls_client_fd_pin (#889): accept exactly the leaf certificate whose SHA-256
   (of the DER) equals sha256_hex (case-insensitive, ':' separators allowed).
   The chain/name are not checked — the pin IS the trust anchor — but a
   mismatching or absent certificate always fails. Does not close fd on failure. */
static int64_t mfl_tls_client_fd_pin(int64_t fd, const char* pin) {
    if (!pin) { mfl_tls_set_err("pin"); return 0; }
    char want[65]; int n = 0;
    for (const char* p = pin; *p; p++) {
        if (*p == ':' || *p == ' ') continue;
        if (n >= 64) { mfl_tls_set_err("pin"); return 0; }
        want[n++] = (char)((*p >= 'A' && *p <= 'F') ? *p + 32 : *p);
    }
    if (n != 64) { mfl_tls_set_err("pin"); return 0; }
    want[n] = 0;
    SSL_CTX* ctx = SSL_CTX_new(TLS_client_method());
    if (!ctx) { mfl_tls_set_err("tls"); return 0; }
    SSL* ssl = SSL_new(ctx);
    SSL_CTX_free(ctx);
    if (!ssl) { mfl_tls_set_err("tls"); return 0; }
    SSL_set_fd(ssl, (int)fd);
    SSL_set_verify(ssl, SSL_VERIFY_NONE, NULL);
    if (SSL_connect(ssl) != 1) { mfl_tls_set_err("tls"); SSL_free(ssl); return 0; }
    X509* cert = SSL_get1_peer_certificate(ssl);
    if (!cert) { mfl_tls_set_err("pin"); SSL_free(ssl); return 0; }
    unsigned char md[32]; unsigned int mdl = 0;
    int ok = X509_digest(cert, EVP_sha256(), md, &mdl) == 1 && mdl == 32;
    X509_free(cert);
    if (ok) {
        char got[65];
        for (int i = 0; i < 32; i++) snprintf(got + 2*i, 3, "%02x", md[i]);
        ok = strcmp(got, want) == 0;
    }
    if (!ok) { mfl_tls_set_err("pin"); SSL_free(ssl); return 0; }
    mfl_conn_tls_register();
    int64_t h = mfl_tls_slot_alloc(ssl);
    if (h == 0) { mfl_tls_hangup(ssl); mfl_tls_set_err("tls"); return 0; }
    mfl_tls_set_err("");
    return h;
}

/* tls_session_get / tls_client_fd_resume / tls_session_reused (#891): export a
   client session as hex (i2d_SSL_SESSION) and resume it on another fd — FTPS
   data connections must reuse the control connection's session. The ticket
   arrives after the handshake (TLS 1.3), so call tls_session_get after the
   first read. resume verifies like tls_client_fd (public bundle) or, with a
   non-empty ca_pem, like tls_client_fd_ca. A refused resumption still
   completes a full, verified handshake: check tls_session_reused. */
static char* mfl_tls_session_get(int64_t h) {
    SSL* ssl = mfl_tls_slot_ssl(h);
    char* out;
    SSL_SESSION* sess = ssl ? SSL_get1_session(ssl) : NULL;
    int n = sess ? i2d_SSL_SESSION(sess, NULL) : 0;
    if (n <= 0) { if (sess) SSL_SESSION_free(sess); out = mfl_alloc(1); out[0] = 0; return out; }
    unsigned char* der = malloc((size_t)n);
    unsigned char* p = der;
    i2d_SSL_SESSION(sess, &p);
    SSL_SESSION_free(sess);
    out = mfl_alloc((size_t)n * 2 + 1);
    for (int i = 0; i < n; i++) snprintf(out + 2*i, 3, "%02x", der[i]);
    free(der);
    return out;
}
static int64_t mfl_tls_session_reused(int64_t h) {
    SSL* ssl = mfl_tls_slot_ssl(h);
    return ssl ? (int64_t)SSL_session_reused(ssl) : 0;
}
static int64_t mfl_tls_client_fd_resume(int64_t fd, const char* host, const char* ca_pem, const char* sess_hex) {
    if (!host || !ca_pem || !sess_hex) { mfl_tls_set_err("tls"); return 0; }
    size_t hl = strlen(sess_hex);
    if (hl == 0 || hl % 2) { mfl_tls_set_err("tls"); return 0; }
    unsigned char* der = malloc(hl / 2);
    for (size_t i = 0; i < hl / 2; i++) {
        unsigned int b;
        if (sscanf(sess_hex + 2*i, "%2x", &b) != 1) { free(der); mfl_tls_set_err("tls"); return 0; }
        der[i] = (unsigned char)b;
    }
    const unsigned char* dp = der;
    SSL_SESSION* sess = d2i_SSL_SESSION(NULL, &dp, (long)(hl / 2));
    free(der);
    if (!sess) { mfl_tls_set_err("tls"); return 0; }
    SSL_CTX* ctx;
    if (*ca_pem) {
        ctx = SSL_CTX_new(TLS_client_method());
        if (!ctx) { SSL_SESSION_free(sess); mfl_tls_set_err("tls"); return 0; }
        BIO* bio = BIO_new_mem_buf(ca_pem, -1);
        X509_STORE* st = SSL_CTX_get_cert_store(ctx);
        int n = 0;
        if (bio && st) {
            X509* x;
            while ((x = PEM_read_bio_X509(bio, NULL, NULL, NULL)) != NULL) {
                if (X509_STORE_add_cert(st, x) == 1) n++;
                X509_free(x);
            }
        }
        if (bio) BIO_free(bio);
        if (n == 0) { SSL_CTX_free(ctx); SSL_SESSION_free(sess); mfl_tls_set_err("ca"); return 0; }
    } else {
        ctx = mfl_ssl_ctx();
        if (!ctx) { SSL_SESSION_free(sess); mfl_tls_set_err("tls"); return 0; }
        SSL_CTX_up_ref(ctx);
    }
    SSL* ssl = SSL_new(ctx);
    SSL_CTX_free(ctx);
    if (!ssl) { SSL_SESSION_free(sess); mfl_tls_set_err("tls"); return 0; }
    SSL_set_fd(ssl, (int)fd);
    SSL_set_tlsext_host_name(ssl, host);
    SSL_set1_host(ssl, host);
    SSL_set_verify(ssl, SSL_VERIFY_PEER, NULL);
    SSL_set_session(ssl, sess);
    SSL_SESSION_free(sess);
    if (SSL_connect(ssl) != 1) {
        long v = SSL_get_verify_result(ssl);
        mfl_tls_set_err(v == X509_V_OK ? "tls" : mfl_tls_verify_errstr(v));
        SSL_free(ssl);
        return 0;
    }
    mfl_conn_tls_register();
    int64_t hd = mfl_tls_slot_alloc(ssl);
    if (hd == 0) { mfl_tls_hangup(ssl); mfl_tls_set_err("tls"); return 0; }
    mfl_tls_set_err("");
    return hd;
}

/* tls_peer_cert_der (#889): the leaf certificate of an open tls handle, DER
   encoded — lets the app print the fingerprint (to_hex + sha256_bytes), read
   the CN, or store a pin for tls_client_fd_pin. Empty bytes when the handle
   is not a live tls conn or the peer sent no certificate. */
static mfl_bytes mfl_tls_peer_cert_der(int64_t h) {
    mfl_bytes b; b.data = (uint8_t*)mfl_alloc(1); b.len = 0;
    SSL* ssl = mfl_tls_slot_ssl(h);
    if (!ssl) return b;
    X509* leaf = MFL_SSL_PEER_CERT(ssl);
    if (!leaf) return b;
    int n = i2d_X509(leaf, NULL);
    if (n > 0) {
        /* mfl_alloc is arena memory — reclaimed in bulk, never free()d */
        uint8_t* der = (uint8_t*)mfl_alloc((size_t)n);
        unsigned char* p = (unsigned char*)der;
        if (i2d_X509(leaf, &p) == n) { b.data = der; b.len = (int64_t)n; }
    }
    X509_free(leaf);
    return b;
}

/* tls_error (#889): why the last tls client handshake refused — "" after a
   success or for a live handle, else "ca"/"name"/"chain"/"expired"/"pin"/"tls".
   Pass 0 (or the fd) after a failed tls_client_fd family call or dial;
   agent-first callers use it to say WHY a LAN device refused instead of a
   bare connect failure. */
static char* mfl_tls_error(int64_t h) {
    if (mfl_tls_slot_ssl(h)) return mfl_dup_arena("", 0);
    char tmp[sizeof(mfl_tls_lasterr)];
    pthread_mutex_lock(&mfl_tls_err_mu);
    memcpy(tmp, mfl_tls_lasterr, sizeof(tmp));
    pthread_mutex_unlock(&mfl_tls_err_mu);
    tmp[sizeof(tmp) - 1] = 0;
    return mfl_dup_arena(tmp, strlen(tmp));
}

/* tls_server_ctx/tls_accept: server-side TLS termination — serve_tls in
   framework/machweb.src is the MFL-side consumer. No client-cert verification
   (not mutual TLS) and one cert per ctx (no SNI multi-cert) — v1 scope. */
static int64_t mfl_tls_server_ctx(const char* certfile, const char* keyfile) {
    SSL_CTX* ctx = SSL_CTX_new(TLS_server_method());
    if (!ctx) return 0;
    if (SSL_CTX_use_certificate_file(ctx, certfile, SSL_FILETYPE_PEM) != 1 ||
        SSL_CTX_use_PrivateKey_file(ctx, keyfile, SSL_FILETYPE_PEM) != 1) {
        SSL_CTX_free(ctx);
        return 0;
    }
    return (int64_t)(intptr_t)ctx;
}
static int64_t mfl_tls_accept(int64_t ctxHandle, int64_t fd) {
    mfl_conn_tls_register();   /* before the replay early-return, so replayed conns dispatch too */
    /* replay: recorded handle sentinel, no real TLS handshake (reads come from the log). */
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    SSL_CTX* ctx = (SSL_CTX*)(intptr_t)ctxHandle;
    if (!ctx) { if (mfl_rr_mode == 1) mfl_rr_io_log_i64(0); return 0; }
    SSL* ssl = SSL_new(ctx);
    SSL_set_fd(ssl, (int)fd);
    if (SSL_accept(ssl) != 1) { SSL_free(ssl); if (mfl_rr_mode == 1) mfl_rr_io_log_i64(0); return 0; }
    int64_t r = mfl_tls_slot_alloc(ssl);
    if (r == 0) { mfl_tls_hangup(ssl); if (mfl_rr_mode == 1) mfl_rr_io_log_i64(0); return 0; }
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}

/* generic read/write/close over a tls handle (an SSL*, from tls_accept or
   tls_client_fd) — mirror mfl_read/mfl_read_bytes/mfl_write/mfl_write_bytes's
   chunk semantics (one SSL_read's worth, up to 64K; a full-write loop) exactly,
   just over SSL_read/SSL_write instead of read(2)/write(2). */
static char* mfl_tls_read_str(int64_t h) {
    /* a TLS read is external input: record the plaintext chunk so replay reproduces it
       with no handshake, like mfl_read for raw sockets. */
    if (mfl_rr_mode == 2) { size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L); char* a = mfl_dup_arena(s, L); free(s); return a; }
    SSL* ssl = mfl_tls_slot_ssl(h);
    char* buf = mfl_alloc(65536);
    int n = ssl ? SSL_read(ssl, buf, 65535) : 0;
    if (n < 0) n = 0;
    buf[n] = 0;
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes(buf, (size_t)n);
    return buf;
}
static mfl_bytes mfl_tls_read_bytes_h(int64_t h) {
    if (mfl_rr_mode == 2) {
        size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L);
        mfl_bytes b; b.data = (uint8_t*)mfl_alloc(L ? L : 1); b.len = (int64_t)L;
        if (L) memcpy(b.data, s, L); free(s); return b;
    }
    SSL* ssl = mfl_tls_slot_ssl(h);
    mfl_bytes b; b.data = (uint8_t*)mfl_alloc(65536);
    int n = ssl ? SSL_read(ssl, b.data, 65536) : 0;
    if (n < 0) n = 0;
    b.len = (int64_t)n;
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes((char*)b.data, (size_t)n);
    return b;
}
static int64_t mfl_tls_write_str(int64_t h, const char* s) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    SSL* ssl = mfl_tls_slot_ssl(h);
    int64_t r = ssl ? (int64_t)SSL_write(ssl, s, (int)strlen(s)) : -1;
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}
static int64_t mfl_tls_write_bytes_h(int64_t h, mfl_bytes b) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    SSL* ssl = mfl_tls_slot_ssl(h);
    if (!ssl) { if (mfl_rr_mode == 1) mfl_rr_io_log_i64(-1); return -1; }
    size_t off = 0;
    while (off < (size_t)b.len) {
        int w = SSL_write(ssl, b.data + off, (int)((size_t)b.len - off));
        if (w <= 0) break;
        off += (size_t)w;
    }
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64((int64_t)off);
    return (int64_t)off;
}
/* close is a side-effect with a constant return; on replay just skip the real hangup (the
   handle is a recorded sentinel). No I/O-queue entry either way, so the queue stays balanced.
   It shares close()'s wlock authority, so a tls_close racing an in-flight write waits for
   the writer and a second close on the same conn is deduplicated, not a double SSL_free. */
static int64_t mfl_tls_close_h(int64_t h) {
    if (mfl_rr_mode == 2) return 0;
    if (h != 0) mfl_wlock_close(h);
    return 0;
}

/* ---- conn-side TLS implementations (#824): the mfl_conn_tls vtable netRuntime's
   fd builtins dispatch to for a tagged handle. read_exact mirrors
   mfl_read_bytes_exact's grow-as-it-arrives buffer; timeout and peer reduce to the
   fd versions on SSL_get_fd, keeping the record/replay logging shape identical. */
static mfl_bytes mfl_tls_read_exact_h(int64_t h, int64_t n) {
    if (mfl_rr_mode == 2) {
        size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L);
        mfl_bytes b; b.data = (uint8_t*)mfl_alloc(L ? L : 1); b.len = (int64_t)L;
        if (L) memcpy(b.data, s, L); free(s); return b;
    }
    SSL* ssl = mfl_tls_slot_ssl(h);
    size_t want = n > 0 ? (size_t)n : 0, got = 0, cap = want < 65536 ? want : 65536;
    uint8_t* tmp = (uint8_t*)malloc(cap ? cap : 1);
    while (tmp && got < want && ssl) {
        if (got == cap) {
            cap = cap > want / 2 ? want : cap * 2;
            uint8_t* nt = (uint8_t*)realloc(tmp, cap);
            if (!nt) { free(tmp); tmp = NULL; break; }
            tmp = nt;
        }
        int r = SSL_read(ssl, tmp + got, (int)(cap - got));
        if (r <= 0) break;
        got += (size_t)r;
    }
    mfl_bytes b; b.len = (tmp && got == want) ? (int64_t)got : 0;
    b.data = (uint8_t*)mfl_alloc(b.len ? (size_t)b.len : 1);
    if (b.len) memcpy(b.data, tmp, (size_t)b.len);
    free(tmp);
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes((char*)b.data, (size_t)b.len);
    return b;
}
static int64_t mfl_tls_conn_timeout(int64_t h, int64_t ms) {
    SSL* ssl = mfl_tls_slot_ssl(h);
    int fd = ssl ? SSL_get_fd(ssl) : -1;
    if (fd < 0) { if (mfl_rr_mode == 1) mfl_rr_io_log_i64(-1); return -1; }
    return mfl_socket_timeout(fd, ms);
}
static const char* mfl_tls_conn_peer(int64_t h) {
    SSL* ssl = mfl_tls_slot_ssl(h);
    int fd = ssl ? SSL_get_fd(ssl) : -1;
    if (fd < 0) {
        if (mfl_rr_mode == 1) mfl_rr_io_log_bytes("", 0);
        return "";
    }
    return mfl_peer_addr(fd);
}
/* the conn-side close: mark the slot closing and detach the SSL* under the
   table lock (IO on the handle fails from that moment), hang up outside the
   lock, then free the slot for reuse. A second close finds state != 1 and is
   a no-op — close() and tls_close() share this one deduplicated authority. */
static void mfl_tls_conn_hangup(int64_t h) {
    if (mfl_rr_mode == 2) return;
    int idx = MFL_TLS_INDEX(h);
    if (idx < 0 || idx >= MFL_TLS_MAX_CONNS) return;
    mfl_tls_slot* s = &mfl_tls_slots[idx];
    SSL* ssl = NULL;
    pthread_mutex_lock(&mfl_tls_slots_mu);
    if (s->state == 1) {
        __atomic_store_n(&s->state, 2, __ATOMIC_SEQ_CST);
        ssl = __atomic_load_n(&s->ssl, __ATOMIC_SEQ_CST);
        __atomic_store_n(&s->ssl, NULL, __ATOMIC_SEQ_CST);
    }
    pthread_mutex_unlock(&mfl_tls_slots_mu);
    if (!ssl) return;
    mfl_tls_hangup(ssl);
    pthread_mutex_lock(&mfl_tls_slots_mu);
    __atomic_store_n(&s->state, 0, __ATOMIC_SEQ_CST);
    pthread_mutex_unlock(&mfl_tls_slots_mu);
}
static void mfl_conn_tls_register(void) {
    mfl_conn_tls.read_str = mfl_tls_read_str;
    mfl_conn_tls.read_bytes = mfl_tls_read_bytes_h;
    mfl_conn_tls.read_exact = mfl_tls_read_exact_h;
    mfl_conn_tls.write_str = mfl_tls_write_str;
    mfl_conn_tls.write_bytes = mfl_tls_write_bytes_h;
    mfl_conn_tls.timeout = mfl_tls_conn_timeout;
    mfl_conn_tls.peer = mfl_tls_conn_peer;
    mfl_conn_tls.hangup = mfl_tls_conn_hangup;
}
`

// tlsRuntime is a minimal HTTPS/1.1 client built on tlsCoreRuntime. Emitted only
// when a program calls https_get/https_post. Handles cert verification,
// Content-Length, chunked transfer-encoding, and redirects; returns the body.
const tlsRuntime = `
/* (status, body, err) — err is "" on an HTTP response (status is the code), or a
   transport-failure reason ("dns"/"connect"/"tls"/"scheme") with status 0. */
typedef struct { int64_t status; char* body; char* err; } mfl_http_result;

/* record/replay for the HTTP result: an HTTP round-trip is external input, so the whole
   result (status + body + err) is logged and popped — a program that crashes processing an
   API response replays with the exact response baked in, no network. Instrumented at the
   public wrappers (not mfl_http_do) so redirects log exactly once per logical call. */
static void mfl_rr_log_http(mfl_http_result R) {
    mfl_rr_io_log_i64(R.status);
    mfl_rr_io_log_bytes(R.body ? R.body : "", R.body ? strlen(R.body) : 0);
    mfl_rr_io_log_bytes(R.err ? R.err : "", R.err ? strlen(R.err) : 0);
}
static mfl_http_result mfl_rr_pop_http(void) {
    mfl_http_result R;
    R.status = mfl_rr_io_pop_i64();
    { size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L); R.body = mfl_dup_arena(s, L); free(s); }
    { size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L); R.err = mfl_dup_arena(s, L); free(s); }
    return R;
}

/* HTTP client limits, read per call. MFL_HTTP_TIMEOUT_MS caps each blocking socket
   step (connect, TLS handshake, each send/recv) -- an idle timeout, not a total
   deadline: default 300000, 0 disables. MFL_HTTP_MAX_REDIRECTS: default 5, 0
   disables redirect following. An unset or malformed value keeps the default. */
static long long mfl_http_env(const char* name, long long def) {
    const char* e = getenv(name);
    if (!e || !*e) return def;
    char* end;
    long long v = strtoll(e, &end, 10);
    return (*end || v < 0 || v > 2000000000LL) ? def : v;
}
#ifdef _WIN32
#define MFL_HTTP_TIMED_OUT() (WSAGetLastError() == WSAETIMEDOUT || WSAGetLastError() == WSAEWOULDBLOCK)
#define MFL_HTTP_INTR() (0)
#else
#define MFL_HTTP_TIMED_OUT() (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINPROGRESS || errno == ETIMEDOUT)
#define MFL_HTTP_INTR() (errno == EINTR)
#endif
static void mfl_http_set_timeout(int fd, long long ms) {
    if (ms <= 0) return;
#ifdef _WIN32
    DWORD tv = (DWORD)ms;
    setsockopt((SOCKET)fd, SOL_SOCKET, SO_RCVTIMEO, (const char*)&tv, sizeof(tv));
    setsockopt((SOCKET)fd, SOL_SOCKET, SO_SNDTIMEO, (const char*)&tv, sizeof(tv));
#else
    struct timeval tv; tv.tv_sec = ms / 1000; tv.tv_usec = (ms % 1000) * 1000;
    setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
    setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv));
#endif
}

/* TCP transport, mirroring the TLS path's staged error vocabulary
   ("dns"/"connect"/"timeout"). The timeout is set before connect(), which Linux
   honours through SO_SNDTIMEO; name resolution is not covered. */
static int mfl_tcp_dial_e(const char* host, int port, const char** stage, long long ms) {
    mfl_net_init();   /* winsock startup on Windows; no-op on POSIX (#517 Phase TLS) */
    struct addrinfo hints, *res, *rp;
    memset(&hints, 0, sizeof(hints));
    hints.ai_family = AF_UNSPEC; hints.ai_socktype = SOCK_STREAM;
    char ps[16]; snprintf(ps, sizeof(ps), "%d", port);
    if (mfl_getaddrinfo(host, ps, &hints, &res) != 0) { if (stage) *stage = "dns"; return -1; }
    int fd = -1, timedout = 0;
    for (rp = res; rp; rp = rp->ai_next) {
        fd = MFL_SOCKET(rp->ai_family, rp->ai_socktype | MFL_SOCK_CLOEXEC, rp->ai_protocol);
        if (fd < 0) continue;
        mfl_http_set_timeout(fd, ms);
        if (connect(fd, rp->ai_addr, (int)rp->ai_addrlen) == 0) break;
        timedout = ms > 0 && MFL_HTTP_TIMED_OUT();
        MFL_CLOSESOCK(fd); fd = -1;
    }
    mfl_freeaddrinfo(res);
    if (fd < 0 && stage) *stage = timedout ? "timeout" : "connect";
    return fd;
}
static void mfl_sock_writeall(int fd, const char* buf, size_t n) {
    size_t off = 0;
    while (off < n) {
        ssize_t w = send(fd, buf + off, n - off, 0);
        if (w < 0 && MFL_HTTP_INTR()) continue;
        if (w <= 0) break;
        off += (size_t)w;
    }
}
/* how a response stream ended */
#define MFL_HTTP_EOF 0
#define MFL_HTTP_IDLE 1
#define MFL_HTTP_BROKEN 2
/* read a whole stream (TLS when ssl != NULL) into a malloc'd, NUL-terminated
   buffer (caller frees); *end says whether it closed, timed out or broke. */
static char* mfl_http_readall(SSL* ssl, int fd, size_t* outlen, int* end) {
    size_t cap = 16384, len = 0;
    char* buf = (char*)malloc(cap);
    *end = MFL_HTTP_EOF;
    for (;;) {
        if (len + 8193 > cap) { cap *= 2; buf = (char*)realloc(buf, cap); }
        int n;
        errno = 0;
        if (ssl) { ERR_clear_error(); n = SSL_read(ssl, buf + len, 8192); }
        else n = (int)recv(fd, buf + len, 8192, 0);
        if (n > 0) { len += (size_t)n; continue; }
        if (ssl) {
            int e = SSL_get_error(ssl, n);
            if (e == SSL_ERROR_ZERO_RETURN) break;
            if (e == SSL_ERROR_WANT_READ || e == SSL_ERROR_WANT_WRITE) { *end = MFL_HTTP_IDLE; break; }
            if (e == SSL_ERROR_SYSCALL) {
                if (n == 0 || errno == 0) break; /* closed without close_notify */
                *end = MFL_HTTP_TIMED_OUT() ? MFL_HTTP_IDLE : MFL_HTTP_BROKEN;
                break;
            }
#ifdef SSL_R_UNEXPECTED_EOF_WHILE_READING
            if (ERR_GET_REASON(ERR_peek_error()) == SSL_R_UNEXPECTED_EOF_WHILE_READING) break;
#endif
            *end = MFL_HTTP_BROKEN;
            break;
        }
        if (n == 0) break;
        if (MFL_HTTP_INTR()) continue;
        *end = MFL_HTTP_TIMED_OUT() ? MFL_HTTP_IDLE : MFL_HTTP_BROKEN;
        break;
    }
    buf[len] = 0;
    *outlen = len;
    return buf;
}

/* a parsed request URL. target is malloc'd (path + query, always starting '/'). */
typedef struct { int tls; int port; int v6; char host[256]; char* target; } mfl_http_url;

/* Returns NULL on success, else the err string. Control characters are refused
   anywhere in the URL: it is written into the request line and the Host header,
   so a CR or LF would forge headers. A space in the path or query is sent as %20.
   Nothing is silently truncated. */
static const char* mfl_http_parse_url(const char* url, mfl_http_url* u) {
    memset(u, 0, sizeof(*u));
    for (const unsigned char* c = (const unsigned char*)url; *c; c++) if (*c < 0x20 || *c == 0x7f) return "url";
    const char* p = url;
    u->tls = 1;
    if (strncasecmp(p, "https://", 8) == 0) p += 8;
    else if (strncasecmp(p, "http://", 7) == 0) { p += 7; u->tls = 0; }
    else {
        const char* s = strstr(p, "://");
        if (s && (size_t)(s - p) < strcspn(p, "/?#")) return "scheme";
        /* else: no scheme -- assume https */
    }
    size_t alen = strcspn(p, "/?#");
    const char* aend = p + alen;
    if (memchr(p, '@', alen) || memchr(p, ' ', alen)) return "url";
    const char* hs = p; const char* he; const char* ps = NULL;
    if (alen && *p == '[') {   /* bracketed IPv6 literal */
        const char* rb = (const char*)memchr(p, ']', alen);
        if (!rb) return "url";
        hs = p + 1; he = rb; u->v6 = 1;
        if (rb + 1 < aend) { if (rb[1] != ':') return "url"; ps = rb + 2; }
    } else {
        const char* colon = (const char*)memchr(p, ':', alen);
        he = colon ? colon : aend;
        if (colon) ps = colon + 1;
    }
    if (he == hs || (size_t)(he - hs) >= sizeof(u->host)) return "url";
    memcpy(u->host, hs, (size_t)(he - hs));
    u->port = u->tls ? 443 : 80;
    if (ps && ps < aend) {
        long v = 0;
        for (const char* d = ps; d < aend; d++) {
            if (*d < '0' || *d > '9') return "url";
            v = v * 10 + (*d - '0');
            if (v > 65535) return "url";
        }
        if (v == 0) return "url";
        u->port = (int)v;
    }
    size_t tlen = strcspn(aend, "#");
    u->target = (char*)malloc(tlen * 3 + 2);
    size_t o = 0;
    if (tlen == 0 || *aend != '/') u->target[o++] = '/';
    for (size_t i = 0; i < tlen; i++) {
        if (aend[i] == ' ') { memcpy(u->target + o, "%20", 3); o += 3; }
        else u->target[o++] = aend[i];
    }
    u->target[o] = 0;
    return NULL;
}

/* the method is the first word of the request line: an RFC 9110 token only */
static int mfl_http_method_ok(const char* m) {
    if (!m || !*m) return 0;
    for (; *m; m++) {
        if (!(isalnum((unsigned char)*m) || strchr("!#$%&'*+-.^_\x60|~", *m))) return 0;
    }
    return 1;
}

/* value of the first header line named name (hdrs is the NUL-terminated header
   block, status line included); NULL if absent. Matches whole names only. */
static const char* mfl_http_header(const char* hdrs, const char* name) {
    size_t n = strlen(name);
    const char* l = strchr(hdrs, '\n');
    while (l) {
        l++;
        if (strncasecmp(l, name, n) == 0 && l[n] == ':') {
            l += n + 1;
            while (*l == ' ' || *l == '\t') l++;
            return l;
        }
        l = strchr(l, '\n');
    }
    return NULL;
}

/* On a redirect to another origin only these caller headers are forwarded. It is
   an allowlist because a credential can travel under any header name. */
static char* mfl_http_safe_headers(const char* extra) {
    static const char* keep[] = { "accept", "accept-charset", "accept-encoding", "accept-language",
        "cache-control", "content-encoding", "content-language", "content-type", "if-match",
        "if-modified-since", "if-none-match", "if-range", "if-unmodified-since", "pragma",
        "range", "user-agent", NULL };
    char* out = (char*)malloc(strlen(extra) + 1);
    size_t o = 0;
    const char* l = extra;
    while (*l) {
        const char* nl = strchr(l, '\n');
        size_t ll = nl ? (size_t)(nl - l) + 1 : strlen(l);
        size_t nn = strcspn(l, ":\r\n");
        if (l[nn] == ':') {
            for (int i = 0; keep[i]; i++) {
                if (strlen(keep[i]) == nn && strncasecmp(l, keep[i], nn) == 0) { memcpy(out + o, l, ll); o += ll; break; }
            }
        }
        l += ll;
    }
    out[o] = 0;
    return out;
}

/* resolve a Location header against the URL that produced it (malloc'd); NULL
   when it names a scheme other than http/https, which is not followed. */
static char* mfl_http_resolve(const mfl_http_url* base, const char* loc, size_t ll) {
    size_t cap = ll + strlen(base->target) + sizeof(base->host) + 64;
    char* out = (char*)malloc(cap);
    const char* scheme = base->tls ? "https" : "http";
    size_t seg = 0;
    while (seg < ll && loc[seg] != '/' && loc[seg] != '?' && loc[seg] != '#' && loc[seg] != ':') seg++;
    if (seg < ll && loc[seg] == ':') {   /* absolute */
        if (!((seg == 4 && strncasecmp(loc, "http", 4) == 0) || (seg == 5 && strncasecmp(loc, "https", 5) == 0)) ||
            ll < seg + 3 || strncmp(loc + seg, "://", 3) != 0) { free(out); return NULL; }
        memcpy(out, loc, ll); out[ll] = 0;
        return out;
    }
    if (ll >= 2 && loc[0] == '/' && loc[1] == '/') {   /* network-path reference */
        snprintf(out, cap, "%s:%.*s", scheme, (int)ll, loc);
        return out;
    }
    int o = snprintf(out, cap, "%s://%s%s%s:%d", scheme, base->v6 ? "[" : "", base->host, base->v6 ? "]" : "", base->port);
    size_t blen = strcspn(base->target, "?");   /* base path without its query */
    if (ll > 0 && loc[0] == '/') {
        snprintf(out + o, cap - o, "%.*s", (int)ll, loc);
    } else if (ll == 0 || loc[0] == '#') {
        snprintf(out + o, cap - o, "%s", base->target);
    } else if (loc[0] == '?') {
        snprintf(out + o, cap - o, "%.*s%.*s", (int)blen, base->target, (int)ll, loc);
    } else {
        while (blen > 0 && base->target[blen - 1] != '/') blen--;
        /* leading ./ and ../ walk the base directory */
        for (;;) {
            if (ll >= 2 && strncmp(loc, "./", 2) == 0) { loc += 2; ll -= 2; }
            else if (ll >= 3 && strncmp(loc, "../", 3) == 0) {
                loc += 3; ll -= 3;
                if (blen > 1) { blen--; while (blen > 0 && base->target[blen - 1] != '/') blen--; }
            } else break;
        }
        snprintf(out + o, cap - o, "%.*s%.*s", (int)blen, base->target, (int)ll, loc);
    }
    return out;
}

/* decode a chunked body in place of a copy (caller frees). *complete is set only
   when every chunk arrived whole and the zero-size last chunk was seen. */
static char* mfl_http_dechunk(const char* body, size_t blen, size_t* outlen, int* complete) {
    char* out = (char*)malloc(blen + 1);
    size_t o = 0;
    const char* p = body;
    const char* end = body + blen;
    *complete = 0;
    while (p < end && isxdigit((unsigned char)*p)) {
        unsigned long long sz = 0;
        while (p < end && isxdigit((unsigned char)*p) && sz <= blen) {
            int c = tolower((unsigned char)*p++);
            sz = sz * 16 + (unsigned)(c <= '9' ? c - '0' : c - 'a' + 10);
        }
        const char* nl = (const char*)memchr(p, '\n', (size_t)(end - p));
        if (!nl) break;
        p = nl + 1;
        if (sz == 0) { *complete = 1; break; }
        if (sz > (unsigned long long)(end - p)) break;
        memcpy(out + o, p, (size_t)sz);
        o += (size_t)sz;
        p += sz;
        if (p < end && *p == '\r') p++;
        if (p >= end || *p != '\n') break;
        p++;
    }
    out[o] = 0;
    *outlen = o;
    return out;
}

/* a failed call: status 0, empty body, err naming why */
static mfl_http_result mfl_http_fail(const char* why) {
    mfl_http_result R;
    R.status = 0;
    R.body = mfl_dup_arena("", 0);
    R.err = mfl_dup_arena(why, strlen(why));
    return R;
}

static mfl_http_result mfl_http_do(const char* method, const char* url, const char* reqbody, const char* ctype, const char* extra, int redirects) {
    if (!mfl_http_method_ok(method)) return mfl_http_fail("method");
    mfl_http_url u;
    const char* uerr = mfl_http_parse_url(url, &u);
    if (uerr) return mfl_http_fail(uerr);
    long long tmo = mfl_http_env("MFL_HTTP_TIMEOUT_MS", 300000);

    char hosthdr[300];
    if (u.port == (u.tls ? 443 : 80)) snprintf(hosthdr, sizeof(hosthdr), "%s%s%s", u.v6 ? "[" : "", u.host, u.v6 ? "]" : "");
    else snprintf(hosthdr, sizeof(hosthdr), "%s%s%s:%d", u.v6 ? "[" : "", u.host, u.v6 ? "]" : "", u.port);

    size_t blen = reqbody ? strlen(reqbody) : 0;
    const char* ex = extra ? extra : "";   /* caller-supplied header lines (each ending \r\n) */
    size_t reqcap = blen + strlen(method) + strlen(u.target) + strlen(hosthdr) + 256 + (ctype ? strlen(ctype) : 0) + strlen(ex);
    char* req = (char*)malloc(reqcap);
    int rl;
    if (blen > 0) {
        if (ctype) {
            rl = snprintf(req, reqcap,
                "%s %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: machin/0.8\r\nAccept: */*\r\n%sContent-Type: %s\r\nContent-Length: %zu\r\nConnection: close\r\n\r\n",
                method, u.target, hosthdr, ex, ctype, blen);
        } else {
            /* http_request: caller owns Content-Type (via extra) */
            rl = snprintf(req, reqcap,
                "%s %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: machin/0.8\r\nAccept: */*\r\n%sContent-Length: %zu\r\nConnection: close\r\n\r\n",
                method, u.target, hosthdr, ex, blen);
        }
        memcpy(req + rl, reqbody, blen);
        rl += (int)blen;
    } else {
        rl = snprintf(req, reqcap,
            "%s %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: machin/0.8\r\nAccept: */*\r\n%sConnection: close\r\n\r\n",
            method, u.target, hosthdr, ex);
    }
    size_t rlen;
    char* raw;
    int ended;
    const char* stage = "connect";
    int fd = mfl_tcp_dial_e(u.host, u.port, &stage, tmo);
    if (fd < 0) { free(req); free(u.target); return mfl_http_fail(stage); }
    SSL* ssl = NULL;
    if (u.tls) {
        errno = 0;
        ssl = mfl_tls_handshake_client(fd, u.host, &stage);
        if (!ssl) {
            if (tmo > 0 && MFL_HTTP_TIMED_OUT()) stage = "timeout";
            MFL_CLOSESOCK(fd); free(req); free(u.target); return mfl_http_fail(stage);
        }
        SSL_write(ssl, req, rl);
        raw = mfl_http_readall(ssl, fd, &rlen, &ended);
        mfl_tls_hangup(ssl);
    } else {
        mfl_sock_writeall(fd, req, rl);
        raw = mfl_http_readall(NULL, fd, &rlen, &ended);
        MFL_CLOSESOCK(fd);
    }
    free(req);

    const char* cut = ended == MFL_HTTP_IDLE ? "timeout" : "truncated";
    const char* why = NULL;
    char* msg = raw;
    size_t mlen = rlen;
    char* hdrs = NULL;
    char* body = NULL;
    size_t bodylen = 0;
    int status = 0;
    for (;;) {
        if (mlen == 0) { why = ended == MFL_HTTP_IDLE ? "timeout" : "empty"; break; }
        if (strncmp(msg, "HTTP/", mlen < 5 ? mlen : 5) != 0) { why = "response"; break; }
        char* hb = strstr(msg, "\r\n\r\n");
        if (!hb) { why = cut; break; }
        const char* sp = strchr(msg, ' ');
        status = (sp && sp < hb) ? atoi(sp + 1) : 0;
        if (status < 100 || status > 999) { why = "response"; break; }
        body = hb + 4;
        bodylen = mlen - (size_t)(body - msg);
        if (status < 200 && status != 101) { msg = body; mlen = bodylen; continue; } /* interim reply */
        hdrs = mfl_dup_arena(msg, (size_t)(hb - msg));
        break;
    }
    if (why) { free(raw); free(u.target); return mfl_http_fail(why); }

    if (redirects > 0 && (status == 301 || status == 302 || status == 303 || status == 307 || status == 308)) {
        const char* loc = mfl_http_header(hdrs, "location");
        if (loc) {
            size_t ll = strcspn(loc, "\r\n");
            while (ll > 0 && (loc[ll - 1] == ' ' || loc[ll - 1] == '\t')) ll--;
            char* next = ll > 0 ? mfl_http_resolve(&u, loc, ll) : NULL;
            if (next) {
                mfl_http_url n;
                const char* nerr = mfl_http_parse_url(next, &n);
                if (nerr) { free(next); free(raw); free(u.target); return mfl_http_fail(nerr); }
                int preserve = (status == 307 || status == 308);
                const char* m = (preserve || strcmp(method, "HEAD") == 0) ? method : "GET";
                const char* rb = preserve ? reqbody : NULL;
                int same = n.tls == u.tls && n.port == u.port && strcasecmp(n.host, u.host) == 0;
                /* a request body is never re-sent from https to cleartext: the 3xx is returned */
                if (!(u.tls && !n.tls && rb && *rb)) {
                    char* safe = same ? NULL : mfl_http_safe_headers(ex);
                    free(n.target); free(raw); free(u.target);
                    mfl_http_result R = mfl_http_do(m, next, rb, ctype, safe ? safe : ex, redirects - 1);
                    free(safe); free(next);
                    return R;
                }
                free(n.target); free(next);
            }
        }
    }
    free(u.target);

    const char* te = mfl_http_header(hdrs, "transfer-encoding");
    char* dec = NULL;
    if (strcmp(method, "HEAD") == 0 || status == 101 || status == 204 || status == 304) {
        bodylen = 0;
    } else if (te && strcspn(te, "\r\n") >= 7 && strncasecmp(te + strcspn(te, "\r\n") - 7, "chunked", 7) == 0) {
        size_t dl; int complete;
        dec = mfl_http_dechunk(body, bodylen, &dl, &complete);
        if (!complete) why = cut;
        body = dec; bodylen = dl;
    } else {
        const char* cl = mfl_http_header(hdrs, "content-length");
        if (cl) {
            char* e;
            unsigned long long want = strtoull(cl, &e, 10);
            if (!isdigit((unsigned char)*cl) || (*e && !strchr(" \t\r\n", *e))) why = "response";
            else if (want > (unsigned long long)bodylen) why = cut;
            else bodylen = (size_t)want;
        } else if (ended != MFL_HTTP_EOF) {
            why = ended == MFL_HTTP_IDLE ? "timeout" : "read";
        }
    }
    /* MFL strings end at a NUL, so such a body cannot be returned whole */
    if (!why && memchr(body, 0, bodylen)) why = "nul";
    mfl_http_result R;
    if (why) R = mfl_http_fail(why);
    else {
        R.status = status;
        R.body = mfl_dup_arena(body, bodylen);
        R.err = mfl_dup_arena("", 0);
    }
    free(dec);
    free(raw);
    return R;
}

static char* mfl_https_get(const char* url) {
    if (mfl_rr_mode == 2) { size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L); char* a = mfl_dup_arena(s, L); free(s); return a; }
    char* b = mfl_http_do("GET", url, NULL, NULL, "", (int)mfl_http_env("MFL_HTTP_MAX_REDIRECTS", 5)).body;
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes(b ? b : "", b ? strlen(b) : 0);
    return b;
}
static char* mfl_https_post(const char* url, const char* body) {
    if (mfl_rr_mode == 2) { size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L); char* a = mfl_dup_arena(s, L); free(s); return a; }
    char* b = mfl_http_do("POST", url, body, "application/json", "", (int)mfl_http_env("MFL_HTTP_MAX_REDIRECTS", 5)).body;
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes(b ? b : "", b ? strlen(b) : 0);
    return b;
}
static mfl_http_result mfl_http_get(const char* url) {
    if (mfl_rr_mode == 2) return mfl_rr_pop_http();
    mfl_http_result R = mfl_http_do("GET", url, NULL, NULL, "", (int)mfl_http_env("MFL_HTTP_MAX_REDIRECTS", 5));
    if (mfl_rr_mode == 1) mfl_rr_log_http(R);
    return R;
}
/* general authenticated request: caller supplies the method, any extra header
   lines (e.g. "Authorization: Bearer x", "Content-Type: application/json") as a
   []string, and a body. Returns (status, body, err) like http_get. */
/* A header line holding CR or LF is REFUSED, not sanitized: embedding CRLF in a
   value the caller interpolated ("Authorization: Bearer " + token) would forge
   additional headers or smuggle a second request. The refusal is VISIBLE —
   (0, "", "header"), alongside the existing "dns"/"connect"/"tls" — rather than
   a silently dropped header. An empty line is skipped: it would otherwise emit a
   bare CRLF and end the header block early. */
static mfl_http_result mfl_http_request(const char* method, const char* url, mfl_slice headers, const char* body) {
    if (mfl_rr_mode == 2) return mfl_rr_pop_http();
    size_t tot = 1;
    for (int64_t i = 0; i < headers.len; i++) { char* h = ((char**)headers.data)[i]; if (h) tot += strlen(h) + 2; }
    char* hb = (char*)malloc(tot);
    size_t o = 0;
    int bad = 0;
    for (int64_t i = 0; i < headers.len; i++) {
        char* h = ((char**)headers.data)[i];
        if (!h || !*h) continue;
        if (strpbrk(h, "\r\n")) { bad = 1; break; }
        size_t l = strlen(h);
        memcpy(hb + o, h, l); o += l; hb[o++] = '\r'; hb[o++] = '\n';
    }
    hb[o] = 0;
    if (bad) {
        free(hb);
        mfl_http_result E;
        E.status = 0;
        E.body = mfl_dup_arena("", 0);
        E.err = mfl_dup_arena("header", 6);
        if (mfl_rr_mode == 1) mfl_rr_log_http(E);
        return E;
    }
    mfl_http_result R = mfl_http_do(method, url, body, NULL, hb, (int)mfl_http_env("MFL_HTTP_MAX_REDIRECTS", 5));
    if (mfl_rr_mode == 1) mfl_rr_log_http(R);
    free(hb);
    return R;
}
`

// wssRuntime is a WebSocket (RFC 6455) client over TLS, built on tlsCoreRuntime.
// Emitted only when a program calls wss_*. wss_open performs the HTTP/1.1 Upgrade
// handshake; send/recv implement client frame masking, fragmentation reassembly,
// and automatic ping->pong / close handling. The connection is held as an int64
// handle (a slot index), matching how machin carries opaque FFI handles.
//
// Thread safety (#844): one handle is ONE SSL*, and OpenSSL does not allow a
// single SSL* to be inside two threads at once — not even SSL_read on one
// thread while another is in SSL_write. So every SSL_* call runs under w->mu,
// and the socket is switched to non-blocking right after the handshake: an SSL
// call then returns WANT_READ/WANT_WRITE instead of parking inside OpenSSL,
// and the wait happens in poll() OUTSIDE the lock. That is what lets one
// goroutine sit blocked in wss_recv while another wss_send's on the same
// handle — the full-duplex case realtime clients need. w->wmu additionally
// serializes whole frame writes so two senders cannot interleave bytes.
// Handles are slot indices into mfl_wss_slots (not raw pointers) so a handle
// stays dereferenceable while any goroutine holds it: wss_close detaches the
// SSL* and frees the mfl_ws only after the last in-flight op releases its ref.
const wssRuntime = `
#ifndef _WIN32
#include <poll.h>
#endif

typedef struct {
    SSL* ssl;
    int fd;               /* cached at open: the poll waits need it after ssl detaches */
    int slot;             /* index into mfl_wss_slots */
    int closed;           /* under mu */
    int dead;             /* under mfl_wss_slots_mu: close ran — free at refs == 0 */
    int refs;             /* under mfl_wss_slots_mu: ops in flight */
    pthread_mutex_t mu;   /* EVERY SSL_* call on ssl runs under this */
    pthread_mutex_t wmu;  /* held across a whole frame write */
} mfl_ws;
#define MFL_WSS_MAX 4096
typedef struct { mfl_ws* ws; int state; } mfl_wss_slot;   /* state: 0 free, 1 live, 2 closing */
static mfl_wss_slot mfl_wss_slots[MFL_WSS_MAX];
static pthread_mutex_t mfl_wss_slots_mu = PTHREAD_MUTEX_INITIALIZER;
#define MFL_WSS_HANDLE(i) ((int64_t)(i) + 1)

/* caller holds mfl_wss_slots_mu */
static void mfl_wss_maybe_free(mfl_ws* w) {
    if (w->dead && w->refs == 0) {
        mfl_wss_slots[w->slot].ws = NULL;
        mfl_wss_slots[w->slot].state = 0;
        pthread_mutex_destroy(&w->mu);
        pthread_mutex_destroy(&w->wmu);
        free(w);
    }
}
/* one in-flight op on the handle; NULL when the handle is unknown or closing */
static mfl_ws* mfl_wss_retain(int64_t h) {
    int idx = (int)h - 1;
    if (idx < 0 || idx >= MFL_WSS_MAX) return NULL;
    pthread_mutex_lock(&mfl_wss_slots_mu);
    mfl_wss_slot* s = &mfl_wss_slots[idx];
    if (s->state != 1 || !s->ws) { pthread_mutex_unlock(&mfl_wss_slots_mu); return NULL; }
    s->ws->refs++;
    pthread_mutex_unlock(&mfl_wss_slots_mu);
    return s->ws;
}
static void mfl_wss_release(mfl_ws* w) {
    pthread_mutex_lock(&mfl_wss_slots_mu);
    w->refs--;
    mfl_wss_maybe_free(w);
    pthread_mutex_unlock(&mfl_wss_slots_mu);
}

/* park until the socket is readable and/or writable — or it dies: poll reports
   POLLERR/POLLHUP/POLLNVAL once the closer's shutdown()/close() lands, which
   wakes this so the caller re-checks w->closed under mu. Runs outside every
   lock; this is where a blocked wss_recv spends its time. */
static void mfl_ws_wait(int fd, int rd, int wr) {
    for (;;) {
#ifdef _WIN32
        fd_set r, w, e;
        FD_ZERO(&r); FD_ZERO(&w); FD_ZERO(&e);
        if (rd) FD_SET((SOCKET)fd, &r);
        if (wr) FD_SET((SOCKET)fd, &w);
        FD_SET((SOCKET)fd, &e);
        struct timeval tv; tv.tv_sec = 30; tv.tv_usec = 0;
        select(0, rd ? &r : NULL, wr ? &w : NULL, &e, &tv);
        return;
#else
        /* bounded wait, never -1: XNU can lose the wakeup when another thread
           shutdown()s the fd — poll() is not guaranteed to report it there
           (the same non-portable assumption MariaDB MDEV-33075 fixed with a
           self-pipe) — so a parked wss_recv must re-check w->closed under mu
           periodically rather than trusting the hangup to arrive. 1s bounds
           the close latency on such a platform; everywhere else shutdown()
           still wakes poll instantly. */
        struct pollfd p; p.fd = fd; p.events = POLLERR | POLLHUP; p.revents = 0;
        if (rd) p.events |= POLLIN;
        if (wr) p.events |= POLLOUT;
        int n = poll(&p, 1, 1000);
        if (n < 0 && errno == EINTR) continue;
        return;
#endif
    }
}

/* read exactly n bytes from the TLS stream; 0 ok, -1 on EOF/error/close.
   Every SSL_read runs under w->mu and, the fd being non-blocking, returns
   WANT_* instead of parking — the poll wait happens after mu is released, so
   the lock is never held across a wait and a concurrent wss_send proceeds. */
static int mfl_ssl_read_n(mfl_ws* w, unsigned char* buf, size_t n) {
    size_t got = 0;
    while (got < n) {
        int r, err;
        pthread_mutex_lock(&w->mu);
        if (w->closed || !w->ssl) { pthread_mutex_unlock(&w->mu); return -1; }
        r = SSL_read(w->ssl, buf + got, (int)(n - got));
        err = r <= 0 ? SSL_get_error(w->ssl, r) : 0;
        pthread_mutex_unlock(&w->mu);
        if (r > 0) { got += (size_t)r; continue; }
        if (err == SSL_ERROR_WANT_READ) { mfl_dl_io_park(1); mfl_ws_wait(w->fd, 1, 0); mfl_dl_io_park(0); continue; }
        if (err == SSL_ERROR_WANT_WRITE) { mfl_dl_io_park(1); mfl_ws_wait(w->fd, 0, 1); mfl_dl_io_park(0); continue; }
        return -1;
    }
    return 0;
}

static void mfl_b64(const unsigned char* in, int len, char* out) {
    static const char* t = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    int o = 0;
    for (int i = 0; i < len; i += 3) {
        int n = in[i] << 16;
        if (i + 1 < len) n |= in[i+1] << 8;
        if (i + 2 < len) n |= in[i+2];
        out[o++] = t[(n >> 18) & 63];
        out[o++] = t[(n >> 12) & 63];
        out[o++] = (i + 1 < len) ? t[(n >> 6) & 63] : '=';
        out[o++] = (i + 2 < len) ? t[n & 63] : '=';
    }
    out[o] = 0;
}

/* write one masked client frame (opcode, payload). Client frames must be masked. */
static void mfl_ws_frame(mfl_ws* w, int opcode, const unsigned char* payload, size_t len) {
    unsigned char hdr[14];
    int h = 0;
    hdr[h++] = (unsigned char)(0x80 | (opcode & 0x0f));
    if (len < 126) {
        hdr[h++] = (unsigned char)(0x80 | len);
    } else if (len < 65536) {
        hdr[h++] = 0x80 | 126;
        hdr[h++] = (unsigned char)((len >> 8) & 0xff);
        hdr[h++] = (unsigned char)(len & 0xff);
    } else {
        hdr[h++] = 0x80 | 127;
        for (int s = 56; s >= 0; s -= 8) hdr[h++] = (unsigned char)((len >> s) & 0xff);
    }
    unsigned char mask[4];
    RAND_bytes(mask, 4);
    memcpy(hdr + h, mask, 4);
    h += 4;
    unsigned char* buf = (unsigned char*)malloc(h + len);
    memcpy(buf, hdr, h);
    for (size_t k = 0; k < len; k++) buf[h + k] = payload[k] ^ mask[k & 3];
    /* the frame goes out as one uninterrupted run AND the SSL* is shared:
       wmu serializes whole frames between senders (two wss_send calls cannot
       interleave bytes), mu serializes each SSL_write against a concurrent
       SSL_read. Non-blocking: WANT_WRITE/WANT_READ wait on the socket OUTSIDE
       mu, so a stalled send never parks the reader — and vice versa. */
    size_t total = (size_t)h + len, off = 0;
    pthread_mutex_lock(&w->wmu);
    while (off < total) {
        int wr, err;
        pthread_mutex_lock(&w->mu);
        if (w->closed || !w->ssl) { pthread_mutex_unlock(&w->mu); pthread_mutex_unlock(&w->wmu); free(buf); return; }
        wr = SSL_write(w->ssl, buf + off, (int)(total - off));
        err = wr <= 0 ? SSL_get_error(w->ssl, wr) : 0;
        pthread_mutex_unlock(&w->mu);
        if (wr > 0) { off += (size_t)wr; continue; }
        if (err == SSL_ERROR_WANT_WRITE) { mfl_dl_io_park(1); mfl_ws_wait(w->fd, 0, 1); mfl_dl_io_park(0); continue; }
        if (err == SSL_ERROR_WANT_READ) { mfl_dl_io_park(1); mfl_ws_wait(w->fd, 1, 0); mfl_dl_io_park(0); continue; }
        pthread_mutex_unlock(&w->wmu);
        free(buf);
        return;
    }
    pthread_mutex_unlock(&w->wmu);
    free(buf);
}

/* extra: pre-joined "Name: Value\r\n" lines to append to the handshake, or "".
   The caller has already rejected any line containing CR or LF, so this cannot
   inject headers or smuggle a second request. */
static int64_t mfl_wss_open_real(const char* url, const char* extra) {
    char host[256] = {0}, path[2048] = {0};
    int port = 443;
    const char* p = url;
    /* the URL goes into the request line and Host header: no control characters
       or spaces, and nothing silently truncated */
    for (const unsigned char* c = (const unsigned char*)url; *c; c++) if (*c <= 0x20 || *c == 0x7f) return 0;
    if (strlen(url) >= sizeof(path)) return 0;
    if (strncmp(p, "wss://", 6) == 0) p += 6;
    else if (strncmp(p, "ws://", 5) == 0) return 0; /* TLS only */
    else return 0;
    int i = 0;
    while (*p && *p != '/' && *p != ':' && i < 255) host[i++] = *p++;
    host[i] = 0;
    if (*p == ':') { p++; port = atoi(p); while (*p && *p != '/') p++; }
    if (*p == '/') strncpy(path, p, sizeof(path) - 1);
    else { path[0] = '/'; path[1] = 0; }

    SSL* ssl = mfl_tls_dial(host, port);
    if (!ssl) return 0;

    unsigned char rnd[16];
    RAND_bytes(rnd, 16);
    char key[32];
    mfl_b64(rnd, 16, key);
    /* sized to fit: a fixed 4k request buffer truncated silently once callers
       could append their own header lines, producing a malformed handshake */
    size_t reqcap = 512 + strlen(path) + strlen(host) + strlen(key) + strlen(extra);
    char* req = (char*)malloc(reqcap);
    if (!req) { mfl_tls_hangup(ssl); return 0; }
    int rl = snprintf(req, reqcap,
        "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\nUser-Agent: machin/0.9\r\n%s\r\n",
        path, host, key, extra);
    SSL_write(ssl, req, rl);
    free(req);

    /* read the handshake response one byte at a time so we stop exactly at the
       blank line and never swallow the first data frame */
    char resp[4096];
    int ro = 0;
    while (ro < (int)sizeof(resp) - 1) {
        int r = SSL_read(ssl, resp + ro, 1);
        if (r <= 0) break;
        ro++;
        if (ro >= 4 && resp[ro-4] == '\r' && resp[ro-3] == '\n' && resp[ro-2] == '\r' && resp[ro-1] == '\n') break;
    }
    resp[ro] = 0;
    if (!strstr(resp, " 101")) { mfl_tls_hangup(ssl); return 0; }

    mfl_ws* w = (mfl_ws*)malloc(sizeof(mfl_ws));
    if (!w) { mfl_tls_hangup(ssl); return 0; }
    w->ssl = ssl;
    w->fd = SSL_get_fd(ssl);
    w->slot = -1; w->closed = 0; w->dead = 0; w->refs = 0;
    pthread_mutex_init(&w->mu, NULL);
    pthread_mutex_init(&w->wmu, NULL);
    /* non-blocking BEFORE the handle escapes: SSL_read/SSL_write then return
       WANT_* instead of parking inside OpenSSL, which is what lets the locks
       above stay held only for the duration of a call. Fails closed — a
       blocking fd would silently reintroduce the two-threads-one-SSL* bug. */
    if (mfl_sock_blocking(w->fd, 0) != 0) {
        mfl_tls_hangup(ssl);
        pthread_mutex_destroy(&w->mu);
        pthread_mutex_destroy(&w->wmu);
        free(w);
        return 0;
    }
    pthread_mutex_lock(&mfl_wss_slots_mu);
    for (int i = 0; i < MFL_WSS_MAX; i++) {
        if (mfl_wss_slots[i].state == 0) {
            w->slot = i;
            mfl_wss_slots[i].ws = w;
            mfl_wss_slots[i].state = 1;
            pthread_mutex_unlock(&mfl_wss_slots_mu);
            return MFL_WSS_HANDLE(i);
        }
    }
    pthread_mutex_unlock(&mfl_wss_slots_mu);
    mfl_tls_hangup(ssl);   /* pool exhausted: same teardown as a failed open */
    pthread_mutex_destroy(&w->mu);
    pthread_mutex_destroy(&w->wmu);
    free(w);
    return 0;
}
/* record/replay: the handshake is external I/O — replay returns the recorded handle
   sentinel (no real connect); record logs whatever the real open returned. */
static int64_t mfl_wss_open(const char* url) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    int64_t r = mfl_wss_open_real(url, "");
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}

/* wss_open(url, headers): same handshake, plus caller-supplied header lines --
   e.g. an Authorization: Bearer line a server checks during the upgrade. A line
   holding CR or LF is REFUSED (returns 0) rather than sent: embedding CRLF would
   let a token forge additional headers or a second request. Fails closed. */
static int64_t mfl_wss_open_h(const char* url, mfl_slice headers) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    size_t tot = 1;
    for (int64_t i = 0; i < headers.len; i++) { char* h = ((char**)headers.data)[i]; if (h) tot += strlen(h) + 2; }
    char* hb = (char*)malloc(tot);
    if (!hb) return 0;
    size_t o = 0;
    int bad = 0;
    for (int64_t i = 0; i < headers.len; i++) {
        char* h = ((char**)headers.data)[i];
        if (!h || !*h) continue;
        if (strpbrk(h, "\r\n")) { bad = 1; break; }
        size_t l = strlen(h);
        memcpy(hb + o, h, l); o += l; hb[o++] = '\r'; hb[o++] = '\n';
    }
    hb[o] = 0;
    int64_t r = bad ? 0 : mfl_wss_open_real(url, hb);
    free(hb);
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}

static int64_t mfl_wss_send(int64_t h, const char* msg) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    mfl_ws* w = mfl_wss_retain(h);
    int64_t r = w ? 0 : -1;
    if (w) {
        mfl_ws_frame(w, 0x1, (const unsigned char*)msg, strlen(msg));
        mfl_wss_release(w);
    }
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}

/* the largest message accepted from a peer, in bytes: MFL_WS_MAX_MESSAGE,
   default 64 MiB. */
static uint64_t mfl_ws_max_message(void) {
    const char* e = getenv("MFL_WS_MAX_MESSAGE");
    long long v = (e && *e) ? atoll(e) : 0;
    return v > 0 ? (uint64_t)v : (uint64_t)64 * 1024 * 1024;
}

/* core: block until a full message; returns a malloc'd buffer (caller frees) and
   its length via *outlen, or NULL on close/error. Replies to pings, ignores
   pongs, reassembles fragments. An empty message returns a non-NULL 1-byte buf.
   A frame that would take the message past the limit is refused before anything
   is allocated for it (close 1009). */
static unsigned char* mfl_ws_recv_raw(mfl_ws* w, size_t* outlen) {
    *outlen = 0;
    if (!w) return NULL;
    unsigned char* msg = NULL;
    size_t mlen = 0;
    for (;;) {
        unsigned char hd[2];
        if (mfl_ssl_read_n(w, hd, 2) < 0) { free(msg); return NULL; }
        int fin = hd[0] & 0x80;
        int opcode = hd[0] & 0x0f;
        int masked = hd[1] & 0x80;
        uint64_t len = hd[1] & 0x7f;
        if (len == 126) {
            unsigned char e[2];
            if (mfl_ssl_read_n(w, e, 2) < 0) { free(msg); return NULL; }
            len = ((uint64_t)e[0] << 8) | e[1];
        } else if (len == 127) {
            unsigned char e[8];
            if (mfl_ssl_read_n(w, e, 8) < 0) { free(msg); return NULL; }
            len = 0;
            for (int s = 0; s < 8; s++) len = (len << 8) | e[s];
        }
        unsigned char mk[4] = {0,0,0,0};
        if (masked && mfl_ssl_read_n(w, mk, 4) < 0) { free(msg); return NULL; }
        /* only continuation, text, binary, close, ping and pong exist: anything
           else must not reach the reassembly below */
        if (opcode > 0xA || (opcode > 0x2 && opcode < 0x8)) { free(msg); return NULL; }
        if (opcode >= 0x8 ? len > 125 : len > mfl_ws_max_message() - (uint64_t)mlen) {
            static const unsigned char too_big[2] = {0x03, 0xF1}; /* 1009 */
            mfl_ws_frame(w, 0x8, too_big, 2);
            free(msg); return NULL;
        }
        unsigned char* pl = (unsigned char*)malloc(len ? len : 1);
        if (!pl) { free(msg); return NULL; }
        if (len && mfl_ssl_read_n(w, pl, len) < 0) { free(pl); free(msg); return NULL; }
        if (masked) for (uint64_t k = 0; k < len; k++) pl[k] ^= mk[k & 3];

        if (opcode == 0x9) { mfl_ws_frame(w, 0xA, pl, len); free(pl); continue; } /* ping -> pong */
        if (opcode == 0xA) { free(pl); continue; }                                /* pong */
        if (opcode == 0x8) { mfl_ws_frame(w, 0x8, pl, len); free(pl); free(msg); return NULL; } /* close */

        unsigned char* nm = (unsigned char*)realloc(msg, mlen + len ? mlen + len : 1);
        if (!nm) { free(pl); free(msg); return NULL; }
        msg = nm;
        if (len) memcpy(msg + mlen, pl, len);
        mlen += len;
        free(pl);
        if (fin) { *outlen = mlen; return msg ? msg : (unsigned char*)calloc(1, 1); }
    }
}

/* text recv: "" on close/error (truncates at an embedded NUL — for binary use wss_recv_bin) */
static char* mfl_wss_recv(int64_t h) {
    if (mfl_rr_mode == 2) { size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L); char* a = mfl_dup_arena(s, L); free(s); return a; }
    mfl_ws* w = mfl_wss_retain(h);
    size_t n = 0;
    unsigned char* m = w ? mfl_ws_recv_raw(w, &n) : NULL;
    char* r = m ? mfl_dup_arena((char*)m, n) : mfl_dup_arena("", 0);
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes(m ? (char*)m : "", m ? n : 0);
    free(m);
    if (w) mfl_wss_release(w);
    return r;
}

/* binary recv: a NUL-safe bytes message; empty bytes on close/error */
static mfl_bytes mfl_wss_recv_bin(int64_t h) {
    if (mfl_rr_mode == 2) {
        size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L);
        mfl_bytes b; b.data = (uint8_t*)mfl_alloc(L ? L : 1); b.len = (int64_t)L;
        if (L) memcpy(b.data, s, L); free(s); return b;
    }
    mfl_ws* w = mfl_wss_retain(h);
    size_t n = 0;
    unsigned char* m = w ? mfl_ws_recv_raw(w, &n) : NULL;
    mfl_bytes b; b.len = m ? (int64_t)n : 0; b.data = (uint8_t*)mfl_alloc(b.len ? b.len : 1);
    if (m) { memcpy(b.data, m, n); free(m); }
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes((char*)b.data, (size_t)b.len);
    if (w) mfl_wss_release(w);
    return b;
}

/* binary send: one masked binary frame (opcode 0x2) carrying the bytes payload */
static int64_t mfl_wss_send_bin(int64_t h, mfl_bytes b) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    mfl_ws* w = mfl_wss_retain(h);
    int64_t r = w ? 0 : -1;
    if (w) {
        mfl_ws_frame(w, 0x2, b.data, (size_t)b.len);
        mfl_wss_release(w);
    }
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}

/* close: side-effect with a constant return; on replay skip the real hangup (sentinel
   handle). No I/O-queue entry either way, so the queue stays balanced. */
static int64_t mfl_wss_close(int64_t h) {
    if (mfl_rr_mode == 2) return 0;
    int idx = (int)h - 1;
    if (idx < 0 || idx >= MFL_WSS_MAX) return -1;
    pthread_mutex_lock(&mfl_wss_slots_mu);
    mfl_wss_slot* s = &mfl_wss_slots[idx];
    if (s->state != 1 || !s->ws) {
        int st = s->state;
        pthread_mutex_unlock(&mfl_wss_slots_mu);
        return st == 2 ? 0 : -1;   /* second close on a closing handle is a no-op */
    }
    s->state = 2;                    /* no new retains from here on */
    mfl_ws* w = s->ws;
    w->refs++;                       /* close's own ref keeps w alive through teardown */
    pthread_mutex_unlock(&mfl_wss_slots_mu);
    /* mark closed + detach the SSL under mu: an in-flight SSL call finishes
       first, and every later op sees closed/NULL and fails fast. SSL_shutdown
       still gets the fd (still open) for the close_notify. */
    pthread_mutex_lock(&w->mu);
    w->closed = 1;
    SSL* ssl = w->ssl;
    w->ssl = NULL;
    if (ssl) { SSL_shutdown(ssl); SSL_free(ssl); }
    pthread_mutex_unlock(&w->mu);
    /* SHUT_RDWR before close(): close(2) alone does NOT wake a thread parked in
       poll() on this fd (the socket stays alive on poll's file ref) — shutdown
       sends FIN and reports POLLIN/POLLHUP so the recv loop sees closed. */
    if (w->fd >= 0) { shutdown(w->fd, SHUT_RDWR); MFL_CLOSESOCK(w->fd); }
    pthread_mutex_lock(&mfl_wss_slots_mu);
    w->dead = 1;
    w->refs--;
    mfl_wss_maybe_free(w);
    pthread_mutex_unlock(&mfl_wss_slots_mu);
    return 0;
}
`

// wsRuntime is a WebSocket (RFC 6455) client over CLEARTEXT TCP — the ws://
// sibling of wssRuntime, with the same API shape (ws_open/ws_send/ws_recv/
// ws_send_bin/ws_recv_bin/ws_close) and the same frame codec, but the transport
// is a plain mfl_dial fd instead of TLS: no OpenSSL, so a program that only
// speaks ws:// links no TLS stack. Emitted only when a program calls ws_*.
// Record/replay mirrors wss_*: the handshake is external I/O, logged like the
// raw-socket builtins so a recording replays with no network.
const wsRuntime = `
typedef struct { int64_t fd; } mfl_wst;

/* randomness for masks + the handshake key, without OpenSSL: /dev/urandom on
   POSIX, rand_s on Windows; a seeded rand() as last resort — masks need
   unpredictability, not secrecy. */
static void mfl_wst_rand(unsigned char* buf, int n) {
#ifdef _WIN32
    for (int i = 0; i < n; i++) { unsigned int r = 0; rand_s(&r); buf[i] = (unsigned char)r; }
#else
    FILE* f = mfl_fopen("/dev/urandom", "rb");
    if (f) {
        size_t got = fread(buf, 1, (size_t)n, f);
        fclose(f);
        if (got == (size_t)n) return;
    }
    static int seeded = 0;
    if (!seeded) { seeded = 1; srand((unsigned)(time(NULL) ^ (unsigned)getpid())); }
    for (int i = 0; i < n; i++) buf[i] = (unsigned char)(rand() & 0xff);
#endif
}

/* read exactly n bytes from the socket; 0 ok, -1 on EOF/error */
static int mfl_wst_read_n(int64_t fd, unsigned char* buf, size_t n) {
    size_t got = 0;
    mfl_dl_io_park(1);
    while (got < n) {
        ssize_t r = MFL_SOCK_READ(fd, buf + got, n - got);
        if (r <= 0) { mfl_dl_io_park(0); return -1; }
        got += (size_t)r;
    }
    mfl_dl_io_park(0);
    mfl_dl_note();
    return 0;
}

/* write every byte as one uninterrupted run (so a pong sent by the receiving
   goroutine cannot land inside a message); 0 ok, -1 on error/short write */
static int mfl_wst_write_all(int64_t fd, const unsigned char* buf, size_t n) {
    size_t off = 0;
    mfl_wlock* l = mfl_wlock_acquire(fd);
    while (off < n && !mfl_wlock_closed(l)) {
        ssize_t w = MFL_SOCK_WRITE(fd, buf + off, n - off);
        if (w <= 0) break;
        off += (size_t)w;
    }
    mfl_wlock_release(l);
    return off == n ? 0 : -1;
}

/* write one masked client frame (opcode, payload). Client frames must be masked. */
static void mfl_wst_frame(mfl_wst* w, int opcode, const unsigned char* payload, size_t len) {
    unsigned char hdr[14];
    int h = 0;
    hdr[h++] = (unsigned char)(0x80 | (opcode & 0x0f));
    if (len < 126) {
        hdr[h++] = (unsigned char)(0x80 | len);
    } else if (len < 65536) {
        hdr[h++] = 0x80 | 126;
        hdr[h++] = (unsigned char)((len >> 8) & 0xff);
        hdr[h++] = (unsigned char)(len & 0xff);
    } else {
        hdr[h++] = 0x80 | 127;
        for (int s = 56; s >= 0; s -= 8) hdr[h++] = (unsigned char)((len >> s) & 0xff);
    }
    unsigned char mask[4];
    mfl_wst_rand(mask, 4);
    unsigned char* buf = (unsigned char*)malloc(h + 4 + len);
    memcpy(buf, hdr, h);
    memcpy(buf + h, mask, 4);
    h += 4;
    for (size_t k = 0; k < len; k++) buf[h + k] = payload[k] ^ mask[k & 3];
    mfl_wst_write_all(w->fd, buf, h + len);
    free(buf);
}

/* extra: pre-joined "Name: Value\r\n" lines to append to the handshake, or "".
   The caller has already rejected any line containing CR or LF, so this cannot
   inject headers or smuggle a second request. */
static int64_t mfl_ws_open_real(const char* url, const char* extra) {
    char host[256] = {0}, path[2048] = {0}, hosthdr[300] = {0};
    int port = 80;
    const char* p = url;
    for (const unsigned char* c = (const unsigned char*)url; *c; c++) if (*c <= 0x20 || *c == 0x7f) return 0;
    if (strlen(url) >= sizeof(path)) return 0;
    if (strncmp(p, "ws://", 5) == 0) p += 5;
    else return 0; /* cleartext only — wss:// is the TLS sibling */
    int i = 0;
    while (*p && *p != '/' && *p != ':' && i < 255) host[i++] = *p++;
    host[i] = 0;
    if (*p == ':') { p++; port = atoi(p); while (*p && *p != '/') p++; }
    if (*p == '/') strncpy(path, p, sizeof(path) - 1);
    else { path[0] = '/'; path[1] = 0; }
    if (port == 80) snprintf(hosthdr, sizeof(hosthdr), "%s", host);
    else snprintf(hosthdr, sizeof(hosthdr), "%s:%d", host, port);

    int64_t fd = mfl_dial(host, port);
    if (fd < 0) return 0;

    unsigned char rnd[16];
    mfl_wst_rand(rnd, 16);
    mfl_bytes kb; kb.data = rnd; kb.len = 16;
    const char* key = mfl_base64_encode_bytes(kb);
    /* sized to fit: a fixed request buffer truncated silently once callers
       could append their own header lines, producing a malformed handshake */
    size_t reqcap = 512 + strlen(path) + strlen(hosthdr) + strlen(key) + strlen(extra);
    char* req = (char*)malloc(reqcap);
    if (!req) { MFL_CLOSESOCK(fd); return 0; }
    int rl = snprintf(req, reqcap,
        "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\nUser-Agent: machin/0.9\r\n%s\r\n",
        path, hosthdr, key, extra);
    int wok = mfl_wst_write_all(fd, (const unsigned char*)req, (size_t)rl);
    free(req);
    if (wok != 0) { MFL_CLOSESOCK(fd); return 0; }

    /* read the handshake response one byte at a time so we stop exactly at the
       blank line and never swallow the first data frame */
    char resp[4096];
    int ro = 0;
    while (ro < (int)sizeof(resp) - 1) {
        unsigned char ch;
        if (mfl_wst_read_n(fd, &ch, 1) < 0) break;
        resp[ro++] = (char)ch;
        if (ro >= 4 && resp[ro-4] == '\r' && resp[ro-3] == '\n' && resp[ro-2] == '\r' && resp[ro-1] == '\n') break;
    }
    resp[ro] = 0;
    if (!strstr(resp, " 101")) { MFL_CLOSESOCK(fd); return 0; }

    mfl_wst* w = (mfl_wst*)malloc(sizeof(mfl_wst));
    w->fd = fd;
    return (int64_t)(intptr_t)w;
}
/* record/replay: the handshake is external I/O — replay returns the recorded handle
   sentinel (no real connect); record logs whatever the real open returned. */
static int64_t mfl_ws_open(const char* url) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    int64_t r = mfl_ws_open_real(url, "");
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}

/* ws_open(url, headers): same handshake, plus caller-supplied header lines --
   e.g. an Authorization: Bearer line a server checks during the upgrade. A line
   holding CR or LF is REFUSED (returns 0) rather than sent: embedding CRLF would
   let a token forge additional headers or a second request. Fails closed. */
static int64_t mfl_ws_open_h(const char* url, mfl_slice headers) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    size_t tot = 1;
    for (int64_t i = 0; i < headers.len; i++) { char* h = ((char**)headers.data)[i]; if (h) tot += strlen(h) + 2; }
    char* hb = (char*)malloc(tot);
    if (!hb) return 0;
    size_t o = 0;
    int bad = 0;
    for (int64_t i = 0; i < headers.len; i++) {
        char* h = ((char**)headers.data)[i];
        if (!h || !*h) continue;
        if (strpbrk(h, "\r\n")) { bad = 1; break; }
        size_t l = strlen(h);
        memcpy(hb + o, h, l); o += l; hb[o++] = '\r'; hb[o++] = '\n';
    }
    hb[o] = 0;
    int64_t r = bad ? 0 : mfl_ws_open_real(url, hb);
    free(hb);
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}

static int64_t mfl_ws_send(int64_t h, const char* msg) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    mfl_wst* w = (mfl_wst*)(intptr_t)h;
    int64_t r = w ? 0 : -1;
    if (w) mfl_wst_frame(w, 0x1, (const unsigned char*)msg, strlen(msg));
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}

/* the largest message accepted from a peer, in bytes: MFL_WS_MAX_MESSAGE,
   default 64 MiB. */
static uint64_t mfl_wst_max_message(void) {
    const char* e = getenv("MFL_WS_MAX_MESSAGE");
    long long v = (e && *e) ? atoll(e) : 0;
    return v > 0 ? (uint64_t)v : (uint64_t)64 * 1024 * 1024;
}

/* core: block until a full message; returns a malloc'd buffer (caller frees) and
   its length via *outlen, or NULL on close/error. Replies to pings, ignores
   pongs, reassembles fragments. An empty message returns a non-NULL 1-byte buf.
   A frame that would take the message past the limit is refused before anything
   is allocated for it (close 1009). */
static unsigned char* mfl_wst_recv_raw(mfl_wst* w, size_t* outlen) {
    *outlen = 0;
    if (!w) return NULL;
    unsigned char* msg = NULL;
    size_t mlen = 0;
    for (;;) {
        unsigned char hd[2];
        if (mfl_wst_read_n(w->fd, hd, 2) < 0) { free(msg); return NULL; }
        int fin = hd[0] & 0x80;
        int opcode = hd[0] & 0x0f;
        int masked = hd[1] & 0x80;
        uint64_t len = hd[1] & 0x7f;
        if (len == 126) {
            unsigned char e[2];
            if (mfl_wst_read_n(w->fd, e, 2) < 0) { free(msg); return NULL; }
            len = ((uint64_t)e[0] << 8) | e[1];
        } else if (len == 127) {
            unsigned char e[8];
            if (mfl_wst_read_n(w->fd, e, 8) < 0) { free(msg); return NULL; }
            len = 0;
            for (int s = 0; s < 8; s++) len = (len << 8) | e[s];
        }
        unsigned char mk[4] = {0,0,0,0};
        if (masked && mfl_wst_read_n(w->fd, mk, 4) < 0) { free(msg); return NULL; }
        /* only continuation, text, binary, close, ping and pong exist: anything
           else must not reach the reassembly below */
        if (opcode > 0xA || (opcode > 0x2 && opcode < 0x8)) { free(msg); return NULL; }
        if (opcode >= 0x8 ? len > 125 : len > mfl_wst_max_message() - (uint64_t)mlen) {
            static const unsigned char too_big[2] = {0x03, 0xF1}; /* 1009 */
            mfl_wst_frame(w, 0x8, too_big, 2);
            free(msg); return NULL;
        }
        unsigned char* pl = (unsigned char*)malloc(len ? len : 1);
        if (!pl) { free(msg); return NULL; }
        if (len && mfl_wst_read_n(w->fd, pl, len) < 0) { free(pl); free(msg); return NULL; }
        if (masked) for (uint64_t k = 0; k < len; k++) pl[k] ^= mk[k & 3];

        if (opcode == 0x9) { mfl_wst_frame(w, 0xA, pl, len); free(pl); continue; } /* ping -> pong */
        if (opcode == 0xA) { free(pl); continue; }                                /* pong */
        if (opcode == 0x8) { mfl_wst_frame(w, 0x8, pl, len); free(pl); free(msg); return NULL; } /* close */

        unsigned char* nm = (unsigned char*)realloc(msg, mlen + len ? mlen + len : 1);
        if (!nm) { free(pl); free(msg); return NULL; }
        msg = nm;
        if (len) memcpy(msg + mlen, pl, len);
        mlen += len;
        free(pl);
        if (fin) { *outlen = mlen; return msg ? msg : (unsigned char*)calloc(1, 1); }
    }
}

/* text recv: "" on close/error (truncates at an embedded NUL — for binary use ws_recv_bin) */
static char* mfl_ws_recv(int64_t h) {
    if (mfl_rr_mode == 2) { size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L); char* a = mfl_dup_arena(s, L); free(s); return a; }
    size_t n;
    unsigned char* m = mfl_wst_recv_raw((mfl_wst*)(intptr_t)h, &n);
    char* r = m ? mfl_dup_arena((char*)m, n) : mfl_dup_arena("", 0);
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes(m ? (char*)m : "", m ? n : 0);
    free(m);
    return r;
}

/* binary recv: a NUL-safe bytes message; empty bytes on close/error */
static mfl_bytes mfl_ws_recv_bin(int64_t h) {
    if (mfl_rr_mode == 2) {
        size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L);
        mfl_bytes b; b.data = (uint8_t*)mfl_alloc(L ? L : 1); b.len = (int64_t)L;
        if (L) memcpy(b.data, s, L); free(s); return b;
    }
    size_t n = 0;
    unsigned char* m = mfl_wst_recv_raw((mfl_wst*)(intptr_t)h, &n);
    mfl_bytes b; b.len = m ? (int64_t)n : 0; b.data = (uint8_t*)mfl_alloc(b.len ? b.len : 1);
    if (m) { memcpy(b.data, m, n); free(m); }
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes((char*)b.data, (size_t)b.len);
    return b;
}

/* binary send: one masked binary frame (opcode 0x2) carrying the bytes payload */
static int64_t mfl_ws_send_bin(int64_t h, mfl_bytes b) {
    if (mfl_rr_mode == 2) return mfl_rr_io_pop_i64();
    mfl_wst* w = (mfl_wst*)(intptr_t)h;
    int64_t r = w ? 0 : -1;
    if (w) mfl_wst_frame(w, 0x2, b.data, (size_t)b.len);
    if (mfl_rr_mode == 1) mfl_rr_io_log_i64(r);
    return r;
}

/* close: side-effect with a constant return; on replay skip the real hangup (sentinel
   handle). No I/O-queue entry either way, so the queue stays balanced. */
static int64_t mfl_ws_close(int64_t h) {
    if (mfl_rr_mode == 2) return 0;
    mfl_wst* w = (mfl_wst*)(intptr_t)h;
    if (!w) return -1;
    mfl_wst_frame(w, 0x8, NULL, 0);
    mfl_close(w->fd);
    free(w);
    return 0;
}
`

// noiseRuntime is Ken Perlin's improved gradient noise (3D; noise2 is the z=0
// slice), emitted (and linked -lm for floor) only when a program calls noise*.
// Deterministic — a fixed permutation. Range ~[-1, 1]. Layer it (fbm) in MFL.
const noiseRuntime = `#include <math.h>
static int mfl_nperm[512];
static int mfl_nperm_done = 0;
static void mfl_noise_init(void) {
    static const int p[256] = {151,160,137,91,90,15,131,13,201,95,96,53,194,233,7,225,140,36,103,30,69,142,8,99,37,240,21,10,23,190,6,148,247,120,234,75,0,26,197,62,94,252,219,203,117,35,11,32,57,177,33,88,237,149,56,87,174,20,125,136,171,168,68,175,74,165,71,134,139,48,27,166,77,146,158,231,83,111,229,122,60,211,133,230,220,105,92,41,55,46,245,40,244,102,143,54,65,25,63,161,1,216,80,73,209,76,132,187,208,89,18,169,200,196,135,130,116,188,159,86,164,100,109,198,173,186,3,64,52,217,226,250,124,123,5,202,38,147,118,126,255,82,85,212,207,206,59,227,47,16,58,17,182,189,28,42,223,183,170,213,119,248,152,2,44,154,163,70,221,153,101,155,167,43,172,9,129,22,39,253,19,98,108,110,79,113,224,232,178,185,112,104,218,246,97,228,251,34,242,193,238,210,144,12,191,179,162,241,81,51,145,235,249,14,239,107,49,192,214,31,181,199,106,157,184,84,204,176,115,121,50,45,127,4,150,254,138,236,205,93,222,114,67,29,24,72,243,141,128,195,78,66,215,61,156,180};
    for (int i = 0; i < 256; i++) { mfl_nperm[i] = p[i]; mfl_nperm[256 + i] = p[i]; }
    mfl_nperm_done = 1;
}
static double mfl_nfade(double t) { return t * t * t * (t * (t * 6 - 15) + 10); }
static double mfl_nlerp(double t, double a, double b) { return a + t * (b - a); }
static double mfl_ngrad(int hash, double x, double y, double z) {
    int h = hash & 15;
    double u = h < 8 ? x : y;
    double v = h < 4 ? y : (h == 12 || h == 14 ? x : z);
    return ((h & 1) == 0 ? u : -u) + ((h & 2) == 0 ? v : -v);
}
static double mfl_noise3(double x, double y, double z) {
    if (!mfl_nperm_done) mfl_noise_init();
    int X = (int)floor(x) & 255, Y = (int)floor(y) & 255, Z = (int)floor(z) & 255;
    x -= floor(x); y -= floor(y); z -= floor(z);
    double u = mfl_nfade(x), v = mfl_nfade(y), w = mfl_nfade(z);
    int A = mfl_nperm[X] + Y, AA = mfl_nperm[A] + Z, AB = mfl_nperm[A + 1] + Z;
    int B = mfl_nperm[X + 1] + Y, BA = mfl_nperm[B] + Z, BB = mfl_nperm[B + 1] + Z;
    return mfl_nlerp(w, mfl_nlerp(v, mfl_nlerp(u, mfl_ngrad(mfl_nperm[AA], x, y, z), mfl_ngrad(mfl_nperm[BA], x - 1, y, z)),
                                     mfl_nlerp(u, mfl_ngrad(mfl_nperm[AB], x, y - 1, z), mfl_ngrad(mfl_nperm[BB], x - 1, y - 1, z))),
                        mfl_nlerp(v, mfl_nlerp(u, mfl_ngrad(mfl_nperm[AA + 1], x, y, z - 1), mfl_ngrad(mfl_nperm[BA + 1], x - 1, y, z - 1)),
                                     mfl_nlerp(u, mfl_ngrad(mfl_nperm[AB + 1], x, y - 1, z - 1), mfl_ngrad(mfl_nperm[BB + 1], x - 1, y - 1, z - 1))));
}
static double mfl_noise2(double x, double y) { return mfl_noise3(x, y, 0.0); }
`

// mathRuntime is the native floating-point math suite over libm's <math.h>,
// emitted (and linked -lm) only when a program calls a math builtin. Each is a
// thin wrapper named mfl_math_<libm-name> on a double; machin's float is double,
// so signatures line up exactly. _GNU_SOURCE (set in cRuntime) exposes M_PI.
const mathRuntime = `#include <math.h>
static double mfl_math_sin(double x){return sin(x);}
static double mfl_math_cos(double x){return cos(x);}
static double mfl_math_tan(double x){return tan(x);}
static double mfl_math_asin(double x){return asin(x);}
static double mfl_math_acos(double x){return acos(x);}
static double mfl_math_atan(double x){return atan(x);}
static double mfl_math_exp(double x){return exp(x);}
static double mfl_math_log(double x){return log(x);}
static double mfl_math_log2(double x){return log2(x);}
static double mfl_math_log10(double x){return log10(x);}
static double mfl_math_sqrt(double x){return sqrt(x);}
static double mfl_math_cbrt(double x){return cbrt(x);}
static double mfl_math_floor(double x){return floor(x);}
static double mfl_math_ceil(double x){return ceil(x);}
static double mfl_math_round(double x){return round(x);}
static double mfl_math_trunc(double x){return trunc(x);}
static double mfl_math_fabs(double x){return fabs(x);}
static double mfl_math_pow(double a,double b){return pow(a,b);}
static double mfl_math_atan2(double a,double b){return atan2(a,b);}
static double mfl_math_fmod(double a,double b){return fmod(a,b);}
static double mfl_math_hypot(double a,double b){return hypot(a,b);}
static double mfl_math_pi(void){return M_PI;}
`

// regexRuntime is POSIX extended-regex (ERE) support via libc's <regex.h>,
// emitted only when a program calls regex_*. match/find/groups/replace operate
// on the subject first (like the other string builtins). A bad pattern fails
// safe: match=false, find/replace return the input/empty, groups returns [].
const regexRuntime = `#include <regex.h>

static int mfl_regex_match(const char* s, const char* pat) {
    regex_t re;
    if (regcomp(&re, pat, REG_EXTENDED | REG_NOSUB) != 0) return 0;
    int r = regexec(&re, s, 0, NULL, 0);
    regfree(&re);
    return r == 0 ? 1 : 0;
}
static char* mfl_regex_find(const char* s, const char* pat) {
    regex_t re;
    if (regcomp(&re, pat, REG_EXTENDED) != 0) return mfl_dup_arena("", 0);
    regmatch_t m[1];
    char* out = mfl_dup_arena("", 0);
    if (regexec(&re, s, 1, m, 0) == 0 && m[0].rm_so >= 0) {
        out = mfl_dup_arena(s + m[0].rm_so, (size_t)(m[0].rm_eo - m[0].rm_so));
    }
    regfree(&re);
    return out;
}
/* groups: []string of the first match — index 0 is the whole match, 1..n the
   captured subgroups (an unmatched optional group is ""). Empty if no match. */
static mfl_slice mfl_regex_groups(const char* s, const char* pat) {
    mfl_slice out = {0};
    regex_t re;
    if (regcomp(&re, pat, REG_EXTENDED) != 0) return out;
    size_t ng = re.re_nsub + 1;
    regmatch_t* m = (regmatch_t*)malloc(ng * sizeof(regmatch_t));
    if (regexec(&re, s, ng, m, 0) == 0) {
        for (size_t i = 0; i < ng; i++) {
            char* g;
            if (m[i].rm_so >= 0) g = mfl_dup_arena(s + m[i].rm_so, (size_t)(m[i].rm_eo - m[i].rm_so));
            else g = mfl_dup_arena("", 0);
            out = mfl_append(out, &g, sizeof(char*));
        }
    }
    free(m);
    regfree(&re);
    return out;
}
static char* mfl_regex_replace(const char* s, const char* pat, const char* repl) {
    regex_t re;
    if (regcomp(&re, pat, REG_EXTENDED) != 0) return mfl_dup_arena(s, strlen(s));
    size_t cap = strlen(s) + 64, len = 0, rl = strlen(repl);
    char* out = (char*)malloc(cap);
    const char* p = s;
    regmatch_t m[1];
    int eflags = 0;
    while (regexec(&re, p, 1, m, eflags) == 0) {
        size_t so = (size_t)m[0].rm_so, eo = (size_t)m[0].rm_eo;
        while (len + so + rl + 2 >= cap) { cap *= 2; out = (char*)realloc(out, cap); }
        memcpy(out + len, p, so); len += so;
        memcpy(out + len, repl, rl); len += rl;
        if (eo == so) { /* empty match: emit one char to make progress */
            if (p[eo] == 0) { p += eo; break; }
            out[len++] = p[eo];
            p += eo + 1;
        } else {
            p += eo;
        }
        eflags = REG_NOTBOL;
    }
    size_t rest = strlen(p);
    while (len + rest + 1 >= cap) { cap *= 2; out = (char*)realloc(out, cap); }
    memcpy(out + len, p, rest); len += rest;
    out[len] = 0;
    regfree(&re);
    char* r = mfl_dup_arena(out, len);
    free(out);
    return r;
}
`

// sqliteRuntime is a thin SQLite client over libsqlite3, emitted (and linked
// -lsqlite3) only when a program calls sqlite_*. A connection is an int handle
// (the sqlite3* pointer). sqlite_query returns the result set as a JSON array of
// row objects, so it composes with json_get. INTEGER/REAL are unquoted, TEXT is
// JSON-escaped, NULL is null.
const sqliteRuntime = `#include <sqlite3.h>

static int64_t mfl_sqlite_open(const char* path) {
    sqlite3* db = NULL;
    if (sqlite3_open(path, &db) != SQLITE_OK) { sqlite3_close(db); return 0; }
    /* #646: SQLite's default busy_timeout is 0, so a writer that loses a lock
       race gets SQLITE_BUSY instantly and the write silently does not happen.
       Wait up to 5s instead — the issue's own workaround, made the default. */
    sqlite3_busy_timeout(db, 5000);
    return (int64_t)(intptr_t)db;
}
static int64_t mfl_sqlite_exec(int64_t h, const char* sql) {
    sqlite3* db = (sqlite3*)(intptr_t)h;
    if (!db) return -1;
    char* err = NULL;
    int r = sqlite3_exec(db, sql, NULL, NULL, &err);
    if (err) sqlite3_free(err);
    return r;
}
static int64_t mfl_sqlite_close(int64_t h) {
    return sqlite3_close((sqlite3*)(intptr_t)h);
}
/* bind a []string of params positionally to ?1, ?2, ... (all as text). */
static void mfl_sqlite_bind(sqlite3_stmt* st, mfl_slice params) {
    for (int64_t i = 0; i < params.len; i++) {
        const char* p = ((char**)params.data)[i];
        sqlite3_bind_text(st, (int)(i + 1), p ? p : "", -1, SQLITE_TRANSIENT);
    }
}
/* step a prepared statement to completion, returning a JSON array of row
   objects; finalizes the statement. Returns NULL on a step error so the
   caller can tell failure from a legitimately empty result (#672). */
static char* mfl_sqlite_rows_json(sqlite3_stmt* st) {
    size_t cap = 256, len = 0;
    char* out = (char*)malloc(cap);
    out[len++] = '[';
    int ncol = sqlite3_column_count(st);
    int row = 0, rc = SQLITE_DONE;
    while ((rc = sqlite3_step(st)) == SQLITE_ROW) {
        if (row++) { if (len + 1 >= cap) { cap *= 2; out = realloc(out, cap); } out[len++] = ','; }
        if (len + 1 >= cap) { cap *= 2; out = realloc(out, cap); }
        out[len++] = '{';
        for (int i = 0; i < ncol; i++) {
            char* cell;
            const char* name = sqlite3_column_name(st, i);
            char* jname = mfl_json_str(name ? name : "");
            int t = sqlite3_column_type(st, i);
            if (t == SQLITE_INTEGER || t == SQLITE_FLOAT) {
                const unsigned char* txt = sqlite3_column_text(st, i);
                cell = mfl_dup((const char*)(txt ? txt : (const unsigned char*)"0"));
            } else if (t == SQLITE_NULL) {
                cell = mfl_dup("null");
            } else {
                const unsigned char* txt = sqlite3_column_text(st, i);
                cell = mfl_json_str((const char*)(txt ? txt : (const unsigned char*)""));
            }
            char* piece = mfl_cat(mfl_cat(jname, ":"), cell);
            if (i) piece = mfl_cat(",", piece);
            size_t pl = strlen(piece);
            while (len + pl + 2 >= cap) { cap *= 2; out = realloc(out, cap); }
            memcpy(out + len, piece, pl); len += pl;
        }
        if (len + 1 >= cap) { cap *= 2; out = realloc(out, cap); }
        out[len++] = '}';
    }
    if (len + 1 >= cap) { cap *= 2; out = realloc(out, cap); }
    out[len++] = ']';
    sqlite3_finalize(st);
    if (rc != SQLITE_DONE) { free(out); return NULL; }
    char* r = mfl_dup_arena(out, len);
    free(out);
    return r;
}
/* #672: sqlite_query returns "" on failure — "[]" is reserved for a valid
   query with zero rows. sqlite_errmsg(db) says why. */
static char* mfl_sqlite_query(int64_t h, const char* sql) {
    sqlite3* db = (sqlite3*)(intptr_t)h;
    sqlite3_stmt* st = NULL;
    if (!db || sqlite3_prepare_v2(db, sql, -1, &st, NULL) != SQLITE_OK) return mfl_dup_arena("", 0);
    char* r = mfl_sqlite_rows_json(st);
    return r ? r : mfl_dup_arena("", 0);
}
/* parameterized variants: bind a []string of params to the ? placeholders. */
static char* mfl_sqlite_query_p(int64_t h, const char* sql, mfl_slice params) {
    sqlite3* db = (sqlite3*)(intptr_t)h;
    sqlite3_stmt* st = NULL;
    if (!db || sqlite3_prepare_v2(db, sql, -1, &st, NULL) != SQLITE_OK) return mfl_dup_arena("", 0);
    mfl_sqlite_bind(st, params);
    char* r = mfl_sqlite_rows_json(st);
    return r ? r : mfl_dup_arena("", 0);
}
/* the db handle's most recent error message — pair with sqlite_query ""
   results and nonzero sqlite_exec codes. "" for a bad handle. */
static char* mfl_sqlite_errmsg(int64_t h) {
    sqlite3* db = (sqlite3*)(intptr_t)h;
    if (!db) return mfl_dup_arena("", 0);
    const char* m = sqlite3_errmsg(db);
    return mfl_dup_arena(m ? m : "", m ? strlen(m) : 0);
}
static int64_t mfl_sqlite_exec_p(int64_t h, const char* sql, mfl_slice params) {
    sqlite3* db = (sqlite3*)(intptr_t)h;
    sqlite3_stmt* st = NULL;
    if (!db || sqlite3_prepare_v2(db, sql, -1, &st, NULL) != SQLITE_OK) return -1;
    mfl_sqlite_bind(st, params);
    int r = sqlite3_step(st);
    sqlite3_finalize(st);
    return (r == SQLITE_DONE || r == SQLITE_ROW) ? 0 : r;
}
`

// cryptoRuntime wraps OpenSSL libcrypto primitives over the bytes type. Emitted
// (and linked, -lcrypto) only when a program calls a crypto builtin. All inputs
// and outputs are mfl_bytes (arena-allocated); ed25519_verify returns a bool.
const cryptoRuntime = `#include <openssl/evp.h>
#include <openssl/rand.h>
#include <openssl/hmac.h>
#include <openssl/sha.h>
#include <openssl/kdf.h>
#include <openssl/ec.h>
#include <openssl/ecdsa.h>
#include <openssl/obj_mac.h>
#include <openssl/rsa.h>
#include <openssl/pem.h>
#include <openssl/bn.h>
#include <openssl/x509.h>
#include <string.h>

static mfl_bytes mfl_crypto_buf(int64_t n) {
    mfl_bytes b; b.len = n < 0 ? 0 : n; b.data = (uint8_t*)mfl_alloc(b.len ? b.len : 1); return b;
}
static mfl_bytes mfl_crypto_rand(int64_t n) {
    mfl_bytes b = mfl_crypto_buf(n);
    /* rand is genuinely nondeterministic every run — recording the drawn bytes makes a
       crypto program FAITHFULLY replayable (not best-effort); replay returns them verbatim. */
    if (mfl_rr_mode == 2) { mfl_rr_io_pop_into(b.data, (size_t)b.len); return b; }
    if (b.len > 0) RAND_bytes(b.data, (int)b.len);
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes((char*)b.data, (size_t)b.len);
    return b;
}
static mfl_bytes mfl_crypto_sha256(mfl_bytes m) {
    mfl_bytes out = mfl_crypto_buf(32);
    SHA256(m.data, (size_t)m.len, out.data);
    return out;
}
static mfl_bytes mfl_crypto_sha1(mfl_bytes m) {
    mfl_bytes out = mfl_crypto_buf(20);
    SHA1(m.data, (size_t)m.len, out.data);
    return out;
}
/* md5_bytes: MD5 of binary -> 16 bytes. Legacy: for checking digests other people
   publish (metalinks, mirrors), never for security. EVP, since MD5() is deprecated in 3.0. */
static mfl_bytes mfl_crypto_md5(mfl_bytes m) {
    mfl_bytes out = mfl_crypto_buf(16);
    unsigned int n = 16;
    EVP_Digest(m.data, (size_t)m.len, out.data, &n, EVP_md5(), NULL);
    return out;
}
/* sha256_file / sha1_file / md5_file: stream a file through EVP in 64 KiB chunks and
   return the lowercase hex digest ("" if the file cannot be read). Memory is constant
   whatever the file size, unlike sha256_bytes(read_file_bytes(p)) (#817). The result is
   recorded under --record like any file read, so replay does not need the file. */
static char* mfl_crypto_file_digest(const char* path, const EVP_MD* md) {
    if (mfl_rr_mode == 2) { size_t L; char* s = mfl_hexdec(mfl_io_pop(), &L); char* a = mfl_dup_arena(s, L); free(s); return a; }
    char hex[2 * EVP_MAX_MD_SIZE + 1];
    hex[0] = 0;
    FILE* f = mfl_fopen(path, "rb");
    if (f) {
        EVP_MD_CTX* c = EVP_MD_CTX_new();
        int ok = c != NULL && EVP_DigestInit_ex(c, md, NULL) == 1;
        unsigned char* buf = (unsigned char*)malloc(65536);
        size_t r;
        while (ok && buf && (r = fread(buf, 1, 65536, f)) > 0) ok = EVP_DigestUpdate(c, buf, r) == 1;
        if (ferror(f) || !buf) ok = 0;
        unsigned char out[EVP_MAX_MD_SIZE];
        unsigned int n = 0;
        if (ok) ok = EVP_DigestFinal_ex(c, out, &n) == 1;
        if (ok) { for (unsigned int i = 0; i < n; i++) snprintf(hex + 2 * i, 3, "%02x", out[i]); }
        free(buf);
        if (c) EVP_MD_CTX_free(c);
        fclose(f);
    }
    if (mfl_rr_mode == 1) mfl_rr_io_log_bytes(hex, strlen(hex));
    return mfl_dup(hex);
}
static char* mfl_crypto_sha256_file(const char* p) { return mfl_crypto_file_digest(p, EVP_sha256()); }
static char* mfl_crypto_sha1_file(const char* p) { return mfl_crypto_file_digest(p, EVP_sha1()); }
static char* mfl_crypto_md5_file(const char* p) { return mfl_crypto_file_digest(p, EVP_md5()); }
static mfl_bytes mfl_crypto_hmac256(mfl_bytes key, mfl_bytes msg) {
    mfl_bytes out = mfl_crypto_buf(32);
    unsigned int n = 32;
    HMAC(EVP_sha256(), key.data, (int)key.len, msg.data, (size_t)msg.len, out.data, &n);
    out.len = n;
    return out;
}
static mfl_bytes mfl_crypto_pbkdf2(mfl_bytes pw, mfl_bytes salt, int64_t iter, int64_t dklen) {
    mfl_bytes out = mfl_crypto_buf(dklen);
    if (PKCS5_PBKDF2_HMAC((const char*)pw.data, (int)pw.len, salt.data, (int)salt.len, (int)iter, EVP_sha256(), (int)out.len, out.data) != 1) out.len = 0;
    return out;
}
static mfl_bytes mfl_crypto_hkdf(mfl_bytes ikm, mfl_bytes salt, mfl_bytes info, int64_t length) {
    mfl_bytes out = mfl_crypto_buf(length);
    EVP_PKEY_CTX* c = EVP_PKEY_CTX_new_id(EVP_PKEY_HKDF, NULL);
    if (c) {
        size_t l = (size_t)out.len;
        if (EVP_PKEY_derive_init(c) > 0 &&
            EVP_PKEY_CTX_set_hkdf_md(c, EVP_sha256()) > 0 &&
            EVP_PKEY_CTX_set1_hkdf_salt(c, salt.data, (int)salt.len) > 0 &&
            EVP_PKEY_CTX_set1_hkdf_key(c, ikm.data, (int)ikm.len) > 0 &&
            EVP_PKEY_CTX_add1_hkdf_info(c, info.data, (int)info.len) > 0 &&
            EVP_PKEY_derive(c, out.data, &l) > 0) out.len = (int64_t)l;
        else out.len = 0;
        EVP_PKEY_CTX_free(c);
    }
    return out;
}
static mfl_bytes mfl_crypto_x25519_pub(mfl_bytes priv) {
    mfl_bytes out = mfl_crypto_buf(32); out.len = 0;
    EVP_PKEY* pk = EVP_PKEY_new_raw_private_key(EVP_PKEY_X25519, NULL, priv.data, (size_t)priv.len);
    if (pk) { size_t l = 32; if (EVP_PKEY_get_raw_public_key(pk, out.data, &l) > 0) out.len = (int64_t)l; EVP_PKEY_free(pk); }
    return out;
}
static mfl_bytes mfl_crypto_x25519_shared(mfl_bytes priv, mfl_bytes peer) {
    mfl_bytes out = mfl_crypto_buf(32); out.len = 0;
    EVP_PKEY* sk = EVP_PKEY_new_raw_private_key(EVP_PKEY_X25519, NULL, priv.data, (size_t)priv.len);
    EVP_PKEY* pubk = EVP_PKEY_new_raw_public_key(EVP_PKEY_X25519, NULL, peer.data, (size_t)peer.len);
    if (sk && pubk) {
        EVP_PKEY_CTX* c = EVP_PKEY_CTX_new(sk, NULL);
        if (c && EVP_PKEY_derive_init(c) > 0 && EVP_PKEY_derive_set_peer(c, pubk) > 0) {
            size_t l = 32; if (EVP_PKEY_derive(c, out.data, &l) > 0) out.len = (int64_t)l;
        }
        if (c) EVP_PKEY_CTX_free(c);
    }
    if (sk) EVP_PKEY_free(sk);
    if (pubk) EVP_PKEY_free(pubk);
    return out;
}
static mfl_bytes mfl_crypto_ed25519_pub(mfl_bytes seed) {
    mfl_bytes out = mfl_crypto_buf(32); out.len = 0;
    EVP_PKEY* pk = EVP_PKEY_new_raw_private_key(EVP_PKEY_ED25519, NULL, seed.data, (size_t)seed.len);
    if (pk) { size_t l = 32; if (EVP_PKEY_get_raw_public_key(pk, out.data, &l) > 0) out.len = (int64_t)l; EVP_PKEY_free(pk); }
    return out;
}
static mfl_bytes mfl_crypto_ed25519_sign(mfl_bytes seed, mfl_bytes msg) {
    mfl_bytes out = mfl_crypto_buf(64); out.len = 0;
    EVP_PKEY* pk = EVP_PKEY_new_raw_private_key(EVP_PKEY_ED25519, NULL, seed.data, (size_t)seed.len);
    if (pk) {
        EVP_MD_CTX* c = EVP_MD_CTX_new();
        if (c && EVP_DigestSignInit(c, NULL, NULL, NULL, pk) > 0) {
            size_t l = 64; if (EVP_DigestSign(c, out.data, &l, msg.data, (size_t)msg.len) > 0) out.len = (int64_t)l;
        }
        if (c) EVP_MD_CTX_free(c);
        EVP_PKEY_free(pk);
    }
    return out;
}
static int mfl_crypto_ed25519_verify(mfl_bytes pub, mfl_bytes msg, mfl_bytes sig) {
    int ok = 0;
    EVP_PKEY* pk = EVP_PKEY_new_raw_public_key(EVP_PKEY_ED25519, NULL, pub.data, (size_t)pub.len);
    if (pk) {
        EVP_MD_CTX* c = EVP_MD_CTX_new();
        if (c && EVP_DigestVerifyInit(c, NULL, NULL, NULL, pk) > 0)
            ok = EVP_DigestVerify(c, sig.data, (size_t)sig.len, msg.data, (size_t)msg.len) == 1;
        if (c) EVP_MD_CTX_free(c);
        EVP_PKEY_free(pk);
    }
    return ok;
}

/* RSA PKCS#1 v1.5 signatures over SHA-256 (RS256). Unblocks local RS256 JWT
   verification (verify an IdP's id_token against its JWKS n/e) and SAML SP keys
   — the gap identified in issue #484. PEM keys are parsed via a memory BIO; the
   JWKS path builds the public key straight from the raw big-endian modulus (n)
   and exponent (e) bytes a JWKS exposes as base64url. */
typedef struct { mfl_bytes priv; mfl_bytes pub; } mfl_crypto_rsa_keypair;
/* x509_pubkey result: the RSA public key's modulus (n) and exponent (e) as raw
   big-endian bytes — the exact shape rsa_verify_jwk_sha256 consumes (BN_bin2bn),
   so a SAML <ds:X509Certificate> plugs straight into the RS256/RSA-SHA256 verify
   path with no JWKS. Both empty on any parse/type failure. #484 */
typedef struct { mfl_bytes n; mfl_bytes e; } mfl_crypto_x509_pubkey;
/* Extract the RSA public key (n, e) from a DER-encoded X.509 certificate — the
   base64-decoded bytes of a SAML metadata <ds:X509Certificate>. Non-RSA keys
   (EC/Ed25519) yield two empty buffers (caller checks len). */
static mfl_crypto_x509_pubkey mfl_crypto_x509_pubkey_ne(mfl_bytes der) {
    mfl_crypto_x509_pubkey r;
    r.n = mfl_crypto_buf(1); r.n.len = 0;
    r.e = mfl_crypto_buf(1); r.e.len = 0;
    const unsigned char* p = der.data;
    X509* cert = d2i_X509(NULL, &p, (long)der.len);
    if (!cert) return r;
    EVP_PKEY* pk = X509_get_pubkey(cert);
    if (pk) {
        RSA* rsa = EVP_PKEY_get1_RSA(pk);
        if (rsa) {
            const BIGNUM* bn = NULL; const BIGNUM* be = NULL;
            RSA_get0_key(rsa, &bn, &be, NULL);
            if (bn && be) {
                int ln = BN_num_bytes(bn), le = BN_num_bytes(be);
                if (ln > 0) { mfl_bytes o = mfl_crypto_buf(ln); o.len = BN_bn2bin(bn, o.data); r.n = o; }
                if (le > 0) { mfl_bytes o = mfl_crypto_buf(le); o.len = BN_bn2bin(be, o.data); r.e = o; }
            }
            RSA_free(rsa);
        }
        EVP_PKEY_free(pk);
    }
    X509_free(cert);
    return r;
}

/* Generate an RSA keypair; returns PEM (PKCS#8 private, SubjectPublicKeyInfo
   public), both empty on failure. Keygen draws from the CSPRNG internally and —
   like the ECDSA nonce in secp256k1_sign_recoverable — is NOT captured by
   record/replay, so a program that mints a key at runtime is best-effort for
   replay (generate once at setup, not on a hot replayed path). */
static mfl_crypto_rsa_keypair mfl_crypto_rsa_generate(int64_t bits) {
    mfl_crypto_rsa_keypair kp;
    kp.priv = mfl_crypto_buf(1); kp.priv.len = 0;
    kp.pub  = mfl_crypto_buf(1); kp.pub.len  = 0;
    int nbits = (int)(bits >= 512 ? bits : 2048);
    EVP_PKEY_CTX* ctx = EVP_PKEY_CTX_new_id(EVP_PKEY_RSA, NULL);
    EVP_PKEY* pk = NULL;
    if (ctx && EVP_PKEY_keygen_init(ctx) > 0 &&
        EVP_PKEY_CTX_set_rsa_keygen_bits(ctx, nbits) > 0 &&
        EVP_PKEY_keygen(ctx, &pk) > 0) {
        BIO* b1 = BIO_new(BIO_s_mem());
        if (b1 && PEM_write_bio_PrivateKey(b1, pk, NULL, NULL, 0, NULL, NULL)) {
            char* p = NULL; long n = BIO_get_mem_data(b1, &p);
            if (n > 0) { mfl_bytes o = mfl_crypto_buf(n); memcpy(o.data, p, (size_t)n); o.len = n; kp.priv = o; }
        }
        if (b1) BIO_free(b1);
        BIO* b2 = BIO_new(BIO_s_mem());
        if (b2 && PEM_write_bio_PUBKEY(b2, pk)) {
            char* p = NULL; long n = BIO_get_mem_data(b2, &p);
            if (n > 0) { mfl_bytes o = mfl_crypto_buf(n); memcpy(o.data, p, (size_t)n); o.len = n; kp.pub = o; }
        }
        if (b2) BIO_free(b2);
    }
    if (pk) EVP_PKEY_free(pk);
    if (ctx) EVP_PKEY_CTX_free(ctx);
    return kp;
}
static int mfl_crypto_rsa_verify_evp(EVP_PKEY* pk, mfl_bytes msg, mfl_bytes sig) {
    int ok = 0;
    EVP_MD_CTX* c = EVP_MD_CTX_new();
    if (c && EVP_DigestVerifyInit(c, NULL, EVP_sha256(), NULL, pk) > 0)
        ok = EVP_DigestVerify(c, sig.data, (size_t)sig.len, msg.data, (size_t)msg.len) == 1;
    if (c) EVP_MD_CTX_free(c);
    return ok;
}
/* Sign msg with a PEM private key -> PKCS#1 v1.5 signature (empty on failure). */
static mfl_bytes mfl_crypto_rsa_sign_pkcs1_sha256(mfl_bytes priv_pem, mfl_bytes msg) {
    mfl_bytes out = mfl_crypto_buf(1); out.len = 0;
    BIO* bio = BIO_new_mem_buf(priv_pem.data, (int)priv_pem.len);
    if (!bio) return out;
    EVP_PKEY* pk = PEM_read_bio_PrivateKey(bio, NULL, NULL, NULL);
    BIO_free(bio);
    if (!pk) return out;
    EVP_MD_CTX* c = EVP_MD_CTX_new();
    if (c && EVP_DigestSignInit(c, NULL, EVP_sha256(), NULL, pk) > 0) {
        size_t l = 0;
        if (EVP_DigestSign(c, NULL, &l, msg.data, (size_t)msg.len) > 0 && l > 0) {
            mfl_bytes sig = mfl_crypto_buf((int64_t)l);
            if (EVP_DigestSign(c, sig.data, &l, msg.data, (size_t)msg.len) > 0) { sig.len = (int64_t)l; out = sig; }
        }
    }
    if (c) EVP_MD_CTX_free(c);
    EVP_PKEY_free(pk);
    return out;
}
/* Verify sig over msg with a PEM public key (SubjectPublicKeyInfo). */
static int mfl_crypto_rsa_verify_pkcs1_sha256(mfl_bytes pub_pem, mfl_bytes msg, mfl_bytes sig) {
    BIO* bio = BIO_new_mem_buf(pub_pem.data, (int)pub_pem.len);
    if (!bio) return 0;
    EVP_PKEY* pk = PEM_read_bio_PUBKEY(bio, NULL, NULL, NULL);
    BIO_free(bio);
    if (!pk) return 0;
    int ok = mfl_crypto_rsa_verify_evp(pk, msg, sig);
    EVP_PKEY_free(pk);
    return ok;
}
/* Build an RSA public key straight from raw modulus/exponent bytes (a JWKS's
   base64url-decoded n and e), then verify. This is the RS256 JWT path: no PEM,
   no X.509 — just the two JWKS numbers. */
static int mfl_crypto_rsa_verify_jwk_sha256(mfl_bytes n, mfl_bytes e, mfl_bytes msg, mfl_bytes sig) {
    BIGNUM* bn = BN_bin2bn(n.data, (int)n.len, NULL);
    BIGNUM* be = BN_bin2bn(e.data, (int)e.len, NULL);
    int ok = 0;
    if (bn && be) {
        RSA* rsa = RSA_new();
        if (rsa && RSA_set0_key(rsa, bn, be, NULL) == 1) {
            bn = NULL; be = NULL; /* ownership moved into rsa */
            EVP_PKEY* pk = EVP_PKEY_new();
            if (pk && EVP_PKEY_assign_RSA(pk, rsa) == 1) {
                ok = mfl_crypto_rsa_verify_evp(pk, msg, sig);
                EVP_PKEY_free(pk); /* frees rsa too */
                rsa = NULL;
            } else {
                if (pk) EVP_PKEY_free(pk);
            }
        }
        if (rsa) RSA_free(rsa);
    }
    if (bn) BN_free(bn);
    if (be) BN_free(be);
    return ok;
}
static mfl_bytes mfl_crypto_aes_gcm_enc(mfl_bytes key, mfl_bytes iv, mfl_bytes pt, mfl_bytes aad) {
    mfl_bytes out = mfl_crypto_buf(pt.len + 16); out.len = 0;
    EVP_CIPHER_CTX* c = EVP_CIPHER_CTX_new();
    const EVP_CIPHER* ciph = (key.len == 16) ? EVP_aes_128_gcm() : EVP_aes_256_gcm();
    if (c && EVP_EncryptInit_ex(c, ciph, NULL, NULL, NULL) > 0 &&
        EVP_CIPHER_CTX_ctrl(c, EVP_CTRL_GCM_SET_IVLEN, (int)iv.len, NULL) > 0 &&
        EVP_EncryptInit_ex(c, NULL, NULL, key.data, iv.data) > 0) {
        int l = 0, t = 0;
        if (aad.len > 0) EVP_EncryptUpdate(c, NULL, &l, aad.data, (int)aad.len);
        EVP_EncryptUpdate(c, out.data, &l, pt.data, (int)pt.len); t = l;
        EVP_EncryptFinal_ex(c, out.data + t, &l); t += l;
        EVP_CIPHER_CTX_ctrl(c, EVP_CTRL_GCM_GET_TAG, 16, out.data + t);
        out.len = t + 16;
    }
    if (c) EVP_CIPHER_CTX_free(c);
    return out;
}
static mfl_bytes mfl_crypto_aes_gcm_dec(mfl_bytes key, mfl_bytes iv, mfl_bytes ct, mfl_bytes aad) {
    mfl_bytes out = mfl_crypto_buf(ct.len > 16 ? ct.len - 16 : 1); out.len = 0;
    if (ct.len < 16) return out;
    int64_t ctlen = ct.len - 16;
    EVP_CIPHER_CTX* c = EVP_CIPHER_CTX_new();
    const EVP_CIPHER* ciph = (key.len == 16) ? EVP_aes_128_gcm() : EVP_aes_256_gcm();
    if (c && EVP_DecryptInit_ex(c, ciph, NULL, NULL, NULL) > 0 &&
        EVP_CIPHER_CTX_ctrl(c, EVP_CTRL_GCM_SET_IVLEN, (int)iv.len, NULL) > 0 &&
        EVP_DecryptInit_ex(c, NULL, NULL, key.data, iv.data) > 0) {
        int l = 0, t = 0;
        if (aad.len > 0) EVP_DecryptUpdate(c, NULL, &l, aad.data, (int)aad.len);
        EVP_DecryptUpdate(c, out.data, &l, ct.data, (int)ctlen); t = l;
        EVP_CIPHER_CTX_ctrl(c, EVP_CTRL_GCM_SET_TAG, 16, ct.data + ctlen);
        if (EVP_DecryptFinal_ex(c, out.data + t, &l) > 0) out.len = t + l;  /* else stays 0: auth fail */
    }
    if (c) EVP_CIPHER_CTX_free(c);
    return out;
}
static mfl_bytes mfl_crypto_aes_cbc_enc(mfl_bytes key, mfl_bytes iv, mfl_bytes pt) {
    mfl_bytes out = mfl_crypto_buf(pt.len + 16); out.len = 0;
    EVP_CIPHER_CTX* c = EVP_CIPHER_CTX_new();
    const EVP_CIPHER* ciph = (key.len == 16) ? EVP_aes_128_cbc() : EVP_aes_256_cbc();
    if (c && EVP_EncryptInit_ex(c, ciph, NULL, key.data, iv.data) > 0) {
        int l = 0, t = 0;
        EVP_EncryptUpdate(c, out.data, &l, pt.data, (int)pt.len); t = l;
        EVP_EncryptFinal_ex(c, out.data + t, &l); out.len = t + l;
    }
    if (c) EVP_CIPHER_CTX_free(c);
    return out;
}
static mfl_bytes mfl_crypto_aes_cbc_dec(mfl_bytes key, mfl_bytes iv, mfl_bytes ct) {
    mfl_bytes out = mfl_crypto_buf(ct.len ? ct.len : 1); out.len = 0;
    EVP_CIPHER_CTX* c = EVP_CIPHER_CTX_new();
    const EVP_CIPHER* ciph = (key.len == 16) ? EVP_aes_128_cbc() : EVP_aes_256_cbc();
    if (c && EVP_DecryptInit_ex(c, ciph, NULL, key.data, iv.data) > 0) {
        int l = 0, t = 0;
        EVP_DecryptUpdate(c, out.data, &l, ct.data, (int)ct.len); t = l;
        if (EVP_DecryptFinal_ex(c, out.data + t, &l) > 0) out.len = t + l;  /* else 0: bad pad */
    }
    if (c) EVP_CIPHER_CTX_free(c);
    return out;
}

/* Keccak-256 (Ethereum's hash; NOT the NIST SHA3-256 final standard — the
   sponge padding domain byte differs: 0x01 here vs SHA3's 0x06). Compact
   Keccak-f[1600] permutation + sponge construction, little-endian hosts only
   (x86_64/arm64 — the only targets machin builds for). */
static const uint64_t mfl_keccakf_rndc[24] = {
    0x0000000000000001ULL, 0x0000000000008082ULL, 0x800000000000808aULL,
    0x8000000080008000ULL, 0x000000000000808bULL, 0x0000000080000001ULL,
    0x8000000080008081ULL, 0x8000000000008009ULL, 0x000000000000008aULL,
    0x0000000000000088ULL, 0x0000000080008009ULL, 0x000000008000000aULL,
    0x000000008000808bULL, 0x800000000000008bULL, 0x8000000000008089ULL,
    0x8000000000008003ULL, 0x8000000000008002ULL, 0x8000000000000080ULL,
    0x000000000000800aULL, 0x800000008000000aULL, 0x8000000080008081ULL,
    0x8000000000008080ULL, 0x0000000080000001ULL, 0x8000000080008008ULL
};
static const int mfl_keccakf_rotc[24] = {
    1, 3, 6, 10, 15, 21, 28, 36, 45, 55, 2, 14,
    27, 41, 56, 8, 25, 43, 62, 18, 39, 61, 20, 44
};
static const int mfl_keccakf_piln[24] = {
    10, 7, 11, 17, 18, 3, 5, 16, 8, 21, 24, 4,
    15, 23, 19, 13, 12, 2, 20, 14, 22, 9, 6, 1
};
static uint64_t mfl_rotl64(uint64_t x, int y) { return (x << y) | (x >> (64 - y)); }
static void mfl_keccakf(uint64_t st[25]) {
    int i, j, r;
    uint64_t t, bc[5];
    for (r = 0; r < 24; r++) {
        for (i = 0; i < 5; i++) bc[i] = st[i] ^ st[i+5] ^ st[i+10] ^ st[i+15] ^ st[i+20];
        for (i = 0; i < 5; i++) {
            t = bc[(i+4)%5] ^ mfl_rotl64(bc[(i+1)%5], 1);
            for (j = 0; j < 25; j += 5) st[j+i] ^= t;
        }
        t = st[1];
        for (i = 0; i < 24; i++) {
            j = mfl_keccakf_piln[i];
            bc[0] = st[j];
            st[j] = mfl_rotl64(t, mfl_keccakf_rotc[i]);
            t = bc[0];
        }
        for (j = 0; j < 25; j += 5) {
            for (i = 0; i < 5; i++) bc[i] = st[j+i];
            for (i = 0; i < 5; i++) st[j+i] ^= (~bc[(i+1)%5]) & bc[(i+2)%5];
        }
        st[0] ^= mfl_keccakf_rndc[r];
    }
}
static void mfl_keccak256_raw(const uint8_t* in, size_t inlen, uint8_t out[32]) {
    uint64_t st[25];
    const size_t rate = 136; /* 1088-bit rate for a 256-bit Keccak (512-bit capacity) */
    uint8_t* stb = (uint8_t*)st;
    size_t i;
    memset(st, 0, sizeof(st));
    while (inlen >= rate) {
        for (i = 0; i < rate; i++) stb[i] ^= in[i];
        mfl_keccakf(st);
        in += rate; inlen -= rate;
    }
    {
        uint8_t tmp[136];
        memset(tmp, 0, rate);
        memcpy(tmp, in, inlen);
        tmp[inlen] |= 0x01;      /* Keccak domain byte (SHA3 final uses 0x06) */
        tmp[rate - 1] |= 0x80;   /* pad10*1 end bit; ORs into the same byte when inlen==rate-1 */
        for (i = 0; i < rate; i++) stb[i] ^= tmp[i];
        mfl_keccakf(st);
    }
    memcpy(out, stb, 32);
}
static mfl_bytes mfl_crypto_keccak256(mfl_bytes m) {
    mfl_bytes out = mfl_crypto_buf(32);
    mfl_keccak256_raw(m.data, (size_t)m.len, out.data);
    return out;
}

/* secp256k1 (Ethereum signing) over OpenSSL's generic EC API (NID_secp256k1).
   OpenSSL has no recoverable-ECDSA entry point, so the recovery id (v) is
   derived by trying both y-parities of R and matching the resulting candidate
   public key against the real one — the standard technique for signers that
   don't link a dedicated secp256k1 library. Signatures are EIP-2 canonical
   (low-S); v is returned as 27/28 (ecrecover convention). */
static EC_POINT* mfl_secp256k1_recover_point(const EC_GROUP* group, BN_CTX* ctx, const BIGNUM* order,
                                              const BIGNUM* r, const BIGNUM* s, const uint8_t* hash32, int recId) {
    if (BN_is_zero(r) || BN_cmp(r, order) >= 0 || BN_is_zero(s) || BN_cmp(s, order) >= 0) return NULL;
    EC_POINT* R = EC_POINT_new(group);
    if (!R) return NULL;
    if (EC_POINT_set_compressed_coordinates(group, R, r, recId & 1, ctx) != 1 ||
        EC_POINT_is_on_curve(group, R, ctx) != 1) {
        EC_POINT_free(R);
        return NULL;
    }
    BIGNUM* z = BN_bin2bn(hash32, 32, NULL);
    BIGNUM* rInv = z ? BN_mod_inverse(NULL, r, order, ctx) : NULL;
    BIGNUM* tmp = BN_new();
    BIGNUM* zero = BN_new();
    BIGNUM* u1 = BN_new();
    BIGNUM* u2 = BN_new();
    EC_POINT* Q = EC_POINT_new(group);
    int ok = 0;
    if (z && rInv && tmp && zero && u1 && u2 && Q) {
        BN_zero(zero);
        ok = BN_mod_mul(tmp, z, rInv, order, ctx) == 1 &&      /* tmp = z*r^-1 mod n      */
             BN_mod_sub(u1, zero, tmp, order, ctx) == 1 &&     /* u1  = -z*r^-1 mod n     */
             BN_mod_mul(u2, s, rInv, order, ctx) == 1 &&       /* u2  = s*r^-1 mod n      */
             EC_POINT_mul(group, Q, u1, R, u2, ctx) == 1;      /* Q   = u1*G + u2*R       */
    }
    EC_POINT_free(R);
    if (z) BN_free(z);
    if (rInv) BN_free(rInv);
    if (tmp) BN_free(tmp);
    if (zero) BN_free(zero);
    if (u1) BN_free(u1);
    if (u2) BN_free(u2);
    if (!ok) { if (Q) EC_POINT_free(Q); return NULL; }
    return Q;
}
static mfl_bytes mfl_crypto_secp256k1_pubkey(mfl_bytes priv) {
    mfl_bytes out = mfl_crypto_buf(65); out.len = 0;
    if (priv.len != 32) return out;
    EC_GROUP* group = EC_GROUP_new_by_curve_name(NID_secp256k1);
    BN_CTX* ctx = BN_CTX_new();
    BIGNUM* d = BN_bin2bn(priv.data, 32, NULL);
    EC_POINT* Q = group ? EC_POINT_new(group) : NULL;
    if (group && ctx && d && Q && EC_POINT_mul(group, Q, d, NULL, NULL, ctx) == 1) {
        size_t n = EC_POINT_point2oct(group, Q, POINT_CONVERSION_UNCOMPRESSED, out.data, 65, ctx);
        if (n == 65) out.len = 65;
    }
    if (Q) EC_POINT_free(Q);
    if (d) BN_free(d);
    if (ctx) BN_CTX_free(ctx);
    if (group) EC_GROUP_free(group);
    return out;
}
static mfl_bytes mfl_crypto_secp256k1_sign_recoverable(mfl_bytes priv, mfl_bytes hash) {
    mfl_bytes out = mfl_crypto_buf(65); out.len = 0;
    if (priv.len != 32 || hash.len != 32) return out;
    EC_GROUP* group = EC_GROUP_new_by_curve_name(NID_secp256k1);
    BN_CTX* ctx = BN_CTX_new();
    EC_KEY* eckey = EC_KEY_new();
    BIGNUM* d = BN_bin2bn(priv.data, 32, NULL);
    BIGNUM* order = BN_new();
    EC_POINT* Qreal = group ? EC_POINT_new(group) : NULL;
    ECDSA_SIG* sig = NULL;

    if (group && ctx && eckey && d && order && Qreal &&
        EC_KEY_set_group(eckey, group) == 1 &&
        EC_KEY_set_private_key(eckey, d) == 1 &&
        EC_GROUP_get_order(group, order, ctx) == 1 &&
        EC_POINT_mul(group, Qreal, d, NULL, NULL, ctx) == 1 &&
        EC_KEY_set_public_key(eckey, Qreal) == 1) {
        sig = ECDSA_do_sign(hash.data, 32, eckey);
    }
    if (sig) {
        const BIGNUM *r0, *s0;
        ECDSA_SIG_get0(sig, &r0, &s0);
        BIGNUM* r = BN_dup(r0);
        BIGNUM* s = BN_dup(s0);
        BIGNUM* half = BN_new();
        if (r && s && half) {
            BN_rshift1(half, order);
            if (BN_cmp(s, half) > 0) BN_sub(s, order, s); /* EIP-2 canonical low-S */
            EC_POINT* Qmatch = NULL;
            int cand;
            for (cand = 0; cand < 2 && !Qmatch; cand++) {
                EC_POINT* Qtry = mfl_secp256k1_recover_point(group, ctx, order, r, s, hash.data, cand);
                if (!Qtry) continue;
                if (EC_POINT_cmp(group, Qtry, Qreal, ctx) == 0) {
                    Qmatch = Qtry;
                    if (BN_bn2binpad(r, out.data, 32) == 32 && BN_bn2binpad(s, out.data + 32, 32) == 32) {
                        out.data[64] = (uint8_t)(27 + cand);
                        out.len = 65;
                    }
                } else {
                    EC_POINT_free(Qtry);
                }
            }
            if (Qmatch) EC_POINT_free(Qmatch);
        }
        if (half) BN_free(half);
        if (r) BN_free(r);
        if (s) BN_free(s);
        ECDSA_SIG_free(sig);
    }
    if (Qreal) EC_POINT_free(Qreal);
    if (order) BN_free(order);
    if (d) BN_free(d);
    if (eckey) EC_KEY_free(eckey);
    if (ctx) BN_CTX_free(ctx);
    if (group) EC_GROUP_free(group);
    return out;
}
static mfl_bytes mfl_crypto_secp256k1_recover(mfl_bytes hash, mfl_bytes sig) {
    mfl_bytes out = mfl_crypto_buf(65); out.len = 0;
    if (hash.len != 32 || sig.len != 65) return out;
    int v = sig.data[64];
    int recId = (v == 27 || v == 28) ? v - 27 : v;
    if (recId != 0 && recId != 1) return out;
    EC_GROUP* group = EC_GROUP_new_by_curve_name(NID_secp256k1);
    BN_CTX* ctx = BN_CTX_new();
    BIGNUM* order = BN_new();
    BIGNUM* r = BN_bin2bn(sig.data, 32, NULL);
    BIGNUM* s = BN_bin2bn(sig.data + 32, 32, NULL);
    if (group && ctx && order && r && s && EC_GROUP_get_order(group, order, ctx) == 1) {
        EC_POINT* Q = mfl_secp256k1_recover_point(group, ctx, order, r, s, hash.data, recId);
        if (Q) {
            size_t n = EC_POINT_point2oct(group, Q, POINT_CONVERSION_UNCOMPRESSED, out.data, 65, ctx);
            if (n == 65) out.len = 65;
            EC_POINT_free(Q);
        }
    }
    if (r) BN_free(r);
    if (s) BN_free(s);
    if (order) BN_free(order);
    if (ctx) BN_CTX_free(ctx);
    if (group) EC_GROUP_free(group);
    return out;
}

/* ---- Argon2 (RFC 9106) — self-contained Blake2b + BlaMka, no OpenSSL ----
   Faithful port of the PHC reference implementation (single-threaded; lane
   order is deterministic so output is identical to the threaded reference).
   Needed for KDBX4 password hashing — issue #694. Working memory is transient
   malloc/free; only the derived key lands in the arena via mfl_crypto_buf. */
typedef struct { uint64_t h[8], t[2], f[2]; uint8_t buf[128]; size_t buflen; uint8_t outlen; } mfl_a2_b2s;
static const uint64_t mfl_a2_iv[8] = {
    0x6a09e667f3bcc908ULL, 0xbb67ae8584caa73bULL,
    0x3c6ef372fe94f82bULL, 0xa54ff53a5f1d36f1ULL,
    0x510e527fade682d1ULL, 0x9b05688c2b3e6c1fULL,
    0x1f83d9abfb41bd6bULL, 0x5be0cd19137e2179ULL };
static const uint8_t mfl_a2_sig[12][16] = {
    {0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15},
    {14,10,4,8,9,15,13,6,1,12,0,2,11,7,5,3},
    {11,8,12,0,5,2,15,13,10,14,3,6,7,1,9,4},
    {7,9,3,1,13,12,11,14,2,6,5,10,4,0,15,8},
    {9,0,5,7,2,4,10,15,14,1,11,12,6,8,3,13},
    {2,12,6,10,0,11,8,3,4,13,7,5,15,14,1,9},
    {12,5,1,15,14,13,4,10,0,7,6,3,9,2,8,11},
    {13,11,7,14,12,1,3,9,5,0,15,4,8,6,2,10},
    {6,15,14,9,11,3,0,8,12,2,13,7,1,4,10,5},
    {10,2,8,4,7,6,1,5,15,11,9,14,3,12,13,0},
    {0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15},
    {14,10,4,8,9,15,13,6,1,12,0,2,11,7,5,3} };
static uint64_t mfl_a2_ld64(const uint8_t *p){ uint64_t w=0; for(int i=0;i<8;i++) w|=(uint64_t)p[i]<<(8*i); return w; }
static void mfl_a2_st64(uint8_t *p, uint64_t w){ for(int i=0;i<8;i++) p[i]=(uint8_t)(w>>(8*i)); }
static void mfl_a2_st32(uint8_t *p, uint32_t w){ for(int i=0;i<4;i++) p[i]=(uint8_t)(w>>(8*i)); }
static uint64_t mfl_a2_rotr(uint64_t w, int c){ return (w>>c)|(w<<(64-c)); }
static void mfl_a2_compress(mfl_a2_b2s *S, const uint8_t *blk){
    uint64_t m[16], v[16];
    for(int i=0;i<16;i++) m[i]=mfl_a2_ld64(blk+i*8);
    for(int i=0;i<8;i++) v[i]=S->h[i];
    v[8]=mfl_a2_iv[0]; v[9]=mfl_a2_iv[1]; v[10]=mfl_a2_iv[2]; v[11]=mfl_a2_iv[3];
    v[12]=mfl_a2_iv[4]^S->t[0]; v[13]=mfl_a2_iv[5]^S->t[1];
    v[14]=mfl_a2_iv[6]^S->f[0]; v[15]=mfl_a2_iv[7]^S->f[1];
    for(int r=0;r<12;r++){
        const uint8_t *s=mfl_a2_sig[r];
#define MFL_A2_B2G(a,b,c,d,x,y) do{ a=a+b+m[x]; d=mfl_a2_rotr(d^a,32); c=c+d; b=mfl_a2_rotr(b^c,24); a=a+b+m[y]; d=mfl_a2_rotr(d^a,16); c=c+d; b=mfl_a2_rotr(b^c,63);}while(0)
        MFL_A2_B2G(v[0],v[4],v[8],v[12], s[0],s[1]);
        MFL_A2_B2G(v[1],v[5],v[9],v[13], s[2],s[3]);
        MFL_A2_B2G(v[2],v[6],v[10],v[14],s[4],s[5]);
        MFL_A2_B2G(v[3],v[7],v[11],v[15],s[6],s[7]);
        MFL_A2_B2G(v[0],v[5],v[10],v[15],s[8],s[9]);
        MFL_A2_B2G(v[1],v[6],v[11],v[12],s[10],s[11]);
        MFL_A2_B2G(v[2],v[7],v[8],v[13], s[12],s[13]);
        MFL_A2_B2G(v[3],v[4],v[9],v[14], s[14],s[15]);
    }
    for(int i=0;i<8;i++) S->h[i]^=v[i]^v[i+8];
}
static void mfl_a2_b2init(mfl_a2_b2s *S, size_t outlen){
    memset(S,0,sizeof(*S));
    for(int i=0;i<8;i++) S->h[i]=mfl_a2_iv[i];
    S->h[0]^=0x01010000ULL | (uint64_t)outlen;
    S->outlen=(uint8_t)outlen;
}
static void mfl_a2_b2update(mfl_a2_b2s *S, const uint8_t *in, size_t inlen){
    while(inlen>0){
        size_t left=128-S->buflen, fill=inlen<left?inlen:left;
        memcpy(S->buf+S->buflen,in,fill);
        S->buflen+=fill; in+=fill; inlen-=fill;
        if(S->buflen==128){
            S->t[0]+=128; if(S->t[0]<128) S->t[1]++;
            mfl_a2_compress(S,S->buf); S->buflen=0;
        }
    }
}
static void mfl_a2_b2final(mfl_a2_b2s *S, uint8_t *out){
    uint8_t ob[64];
    S->t[0]+=(uint64_t)S->buflen; if(S->t[0]<(uint64_t)S->buflen) S->t[1]++;
    S->f[0]=~0ULL;
    memset(S->buf+S->buflen,0,128-S->buflen);
    mfl_a2_compress(S,S->buf);
    for(int i=0;i<8;i++) mfl_a2_st64(ob+i*8,S->h[i]);
    memcpy(out,ob,S->outlen);
}
/* Argon2's variable-length hash: LE32(outlen) || in, then 32-byte counter
   expansion for outlen > 64 (NOT plain Blake2b — verified vs reference). */
static void mfl_a2_b2long(uint8_t *out, size_t outlen, const uint8_t *in, size_t inlen){
    uint8_t ob[4]; mfl_a2_st32(ob,(uint32_t)outlen);
    if(outlen<=64){
        mfl_a2_b2s S; mfl_a2_b2init(&S,outlen); mfl_a2_b2update(&S,ob,4); mfl_a2_b2update(&S,in,inlen); mfl_a2_b2final(&S,out); return;
    }
    uint8_t obuf[64], ibuf[64]; uint32_t top=(uint32_t)outlen-32;
    mfl_a2_b2s S; mfl_a2_b2init(&S,64); mfl_a2_b2update(&S,ob,4); mfl_a2_b2update(&S,in,inlen); mfl_a2_b2final(&S,obuf);
    memcpy(out,obuf,32); out+=32;
    while(top>64){
        memcpy(ibuf,obuf,64);
        mfl_a2_b2s S2; mfl_a2_b2init(&S2,64); mfl_a2_b2update(&S2,ibuf,64); mfl_a2_b2final(&S2,obuf);
        memcpy(out,obuf,32); out+=32; top-=32;
    }
    memcpy(ibuf,obuf,64);
    mfl_a2_b2s S3; mfl_a2_b2init(&S3,top); mfl_a2_b2update(&S3,ibuf,64); mfl_a2_b2final(&S3,obuf);
    memcpy(out,obuf,top);
}

typedef struct { uint64_t v[128]; } mfl_a2_blk;
static uint64_t mfl_a2_mka(uint64_t x, uint64_t y){
    const uint64_t m=0xFFFFFFFFULL;
    return x + y + 2*((x&m)*(y&m));
}
#define MFL_A2_G(a,b,c,d) do{ a=mfl_a2_mka(a,b); d=mfl_a2_rotr(d^a,32); c=mfl_a2_mka(c,d); b=mfl_a2_rotr(b^c,24); a=mfl_a2_mka(a,b); d=mfl_a2_rotr(d^a,16); c=mfl_a2_mka(c,d); b=mfl_a2_rotr(b^c,63);}while(0)
#define MFL_A2_ROUND(v0,v1,v2,v3,v4,v5,v6,v7,v8,v9,v10,v11,v12,v13,v14,v15) do{ \
    MFL_A2_G(v0,v4,v8,v12); MFL_A2_G(v1,v5,v9,v13); MFL_A2_G(v2,v6,v10,v14); MFL_A2_G(v3,v7,v11,v15); \
    MFL_A2_G(v0,v5,v10,v15); MFL_A2_G(v1,v6,v11,v12); MFL_A2_G(v2,v7,v8,v13); MFL_A2_G(v3,v4,v9,v14);}while(0)

static void mfl_a2_fill_block(const mfl_a2_blk *prev, const mfl_a2_blk *ref, mfl_a2_blk *next, int wx){
    mfl_a2_blk R,T; uint64_t *rv=R.v,*tv=T.v,*nv=next->v;
    for(int i=0;i<128;i++) rv[i]=ref->v[i]^prev->v[i];
    memcpy(T.v,R.v,sizeof(T.v));
    if(wx) for(int i=0;i<128;i++) tv[i]^=nv[i];
    for(int i=0;i<8;i++)
        MFL_A2_ROUND(rv[16*i],rv[16*i+1],rv[16*i+2],rv[16*i+3],rv[16*i+4],rv[16*i+5],rv[16*i+6],rv[16*i+7],
             rv[16*i+8],rv[16*i+9],rv[16*i+10],rv[16*i+11],rv[16*i+12],rv[16*i+13],rv[16*i+14],rv[16*i+15]);
    for(int i=0;i<8;i++)
        MFL_A2_ROUND(rv[2*i],rv[2*i+1],rv[2*i+16],rv[2*i+17],rv[2*i+32],rv[2*i+33],rv[2*i+48],rv[2*i+49],
             rv[2*i+64],rv[2*i+65],rv[2*i+80],rv[2*i+81],rv[2*i+96],rv[2*i+97],rv[2*i+112],rv[2*i+113]);
    for(int i=0;i<128;i++) nv[i]=tv[i]^rv[i];
}
static void mfl_a2_next_addresses(mfl_a2_blk *addr, mfl_a2_blk *in, mfl_a2_blk *zero){
    in->v[6]++;
    mfl_a2_fill_block(zero,in,addr,0);
    mfl_a2_fill_block(zero,addr,addr,0);
}
typedef struct { mfl_a2_blk *mem; uint32_t lanes, lane_len, seg_len, mem_blocks, passes; int type; } mfl_a2_inst;
static uint32_t mfl_a2_index_alpha(mfl_a2_inst *in, int pass, int slice, uint32_t index, uint32_t pr, int same){
    uint32_t ras; uint64_t rel; uint32_t start;
    if(pass==0){
        if(slice==0) ras=index-1;
        else if(same) ras=slice*in->seg_len+index-1;
        else ras=slice*in->seg_len+((index==0)?0xFFFFFFFFu:0u);
    } else {
        if(same) ras=in->lane_len-in->seg_len+index-1;
        else ras=in->lane_len-in->seg_len+((index==0)?0xFFFFFFFFu:0u);
    }
    rel=(uint64_t)pr; rel=rel*rel>>32;
    rel=(uint64_t)ras-1-((uint64_t)ras*rel>>32);
    start=0;
    if(pass!=0) start=(slice==3)?0u:(slice+1)*in->seg_len;
    return (uint32_t)((start+rel)%(uint64_t)in->lane_len);
}
static void mfl_a2_fill_segment(mfl_a2_inst *in, int pass, int lane, int slice){
    mfl_a2_blk addr_blk, in_blk, zero_blk;
    uint64_t pr; uint32_t ref_lane, ref_idx, prev_off, curr_off, start_idx, i;
    int di = (in->type==1) || (in->type==2 && pass==0 && slice<2);
    if(di){
        memset(&zero_blk,0,sizeof(zero_blk)); memset(&in_blk,0,sizeof(in_blk));
        in_blk.v[0]=pass; in_blk.v[1]=lane; in_blk.v[2]=slice;
        in_blk.v[3]=in->mem_blocks; in_blk.v[4]=in->passes; in_blk.v[5]=in->type;
    }
    start_idx=0;
    if(pass==0 && slice==0){
        start_idx=2;
        if(di) mfl_a2_next_addresses(&addr_blk,&in_blk,&zero_blk);
    }
    curr_off=(uint32_t)lane*in->lane_len + (uint32_t)slice*in->seg_len + start_idx;
    if(curr_off % in->lane_len==0) prev_off=curr_off+in->lane_len-1; else prev_off=curr_off-1;
    for(i=start_idx;i<in->seg_len;i++,curr_off++,prev_off++){
        if(curr_off % in->lane_len==1) prev_off=curr_off-1;
        if(di){
            if(i%128==0) mfl_a2_next_addresses(&addr_blk,&in_blk,&zero_blk);
            pr=addr_blk.v[i%128];
        } else {
            pr=in->mem[prev_off].v[0];
        }
        ref_lane=(uint32_t)((pr>>32)%(uint64_t)in->lanes);
        if(pass==0 && slice==0) ref_lane=lane;
        ref_idx=mfl_a2_index_alpha(in,pass,slice,i,(uint32_t)(pr&0xFFFFFFFFu), ref_lane==lane);
        mfl_a2_fill_block(in->mem+prev_off, in->mem+(size_t)in->lane_len*ref_lane+ref_idx, in->mem+curr_off, pass!=0);
    }
}
static void mfl_a2_loadblk(mfl_a2_blk *b, const uint8_t *p){ for(int i=0;i<128;i++) b->v[i]=mfl_a2_ld64(p+i*8); }
static void mfl_a2_storeblk(uint8_t *p, const mfl_a2_blk *b){ for(int i=0;i<128;i++) mfl_a2_st64(p+i*8,b->v[i]); }
/* type: 0=argon2d 1=argon2i 2=argon2id. Returns 0 ok. */
static int mfl_a2_hash(uint8_t *out, uint32_t outlen,
                       const uint8_t *pw, uint32_t pwdlen,
                       const uint8_t *salt, uint32_t saltlen,
                       uint32_t t, uint32_t m, uint32_t p, int type){
    uint64_t mb=(uint64_t)m, minmb=(uint64_t)8*p, seg;
    uint32_t lanes, passes, mblocks, seglen, ll;
    mfl_a2_blk *mem;
    uint8_t h0[64], bh[72];
    mfl_a2_b2s S;
    if(mb<minmb) mb=minmb;
    seg=mb/((uint64_t)4*p);
    mb=seg*((uint64_t)4*p);
    if(mb>0xFFFFFFFFULL) return -4;
    lanes=p; passes=t; mblocks=(uint32_t)mb; seglen=(uint32_t)seg; ll=(uint32_t)(seg*4);
    mem=(mfl_a2_blk*)malloc((size_t)mblocks*sizeof(mfl_a2_blk));
    if(!mem) return -5;
    mfl_a2_b2init(&S,64);
#define MFL_A2_UPD32(x) do{uint8_t b[4];mfl_a2_st32(b,(uint32_t)(x));mfl_a2_b2update(&S,b,4);}while(0)
    MFL_A2_UPD32(lanes); MFL_A2_UPD32(outlen); MFL_A2_UPD32(m); MFL_A2_UPD32(t); MFL_A2_UPD32(0x13u); MFL_A2_UPD32(type);
    MFL_A2_UPD32(pwdlen); if(pwdlen) mfl_a2_b2update(&S,pw,pwdlen);
    MFL_A2_UPD32(saltlen); mfl_a2_b2update(&S,salt,saltlen);
    MFL_A2_UPD32(0u); MFL_A2_UPD32(0u);
    mfl_a2_b2final(&S,h0);
    memcpy(bh,h0,64);
    for(uint32_t l=0;l<lanes;l++){
        uint8_t ob[1024];
        mfl_a2_st32(bh+64,0); mfl_a2_st32(bh+68,l);
        mfl_a2_b2long(ob,1024,bh,72); mfl_a2_loadblk(&mem[(size_t)l*ll+0],ob);
        mfl_a2_st32(bh+64,1); mfl_a2_st32(bh+68,l);
        mfl_a2_b2long(ob,1024,bh,72); mfl_a2_loadblk(&mem[(size_t)l*ll+1],ob);
    }
    {
        mfl_a2_inst in; in.mem=mem; in.lanes=lanes; in.lane_len=ll; in.seg_len=seglen;
        in.mem_blocks=mblocks; in.passes=passes; in.type=type;
        for(uint32_t r=0;r<passes;r++) for(int s=0;s<4;s++) for(uint32_t l=0;l<lanes;l++)
            mfl_a2_fill_segment(&in,(int)r,l,s);
    }
    {
        mfl_a2_blk bh2; uint8_t bb[1024];
        memcpy(bh2.v, mem[ll-1].v, sizeof(bh2.v));
        for(uint32_t l=1;l<lanes;l++){
            mfl_a2_blk *last=&mem[(size_t)l*ll+ll-1];
            for(int i=0;i<128;i++) bh2.v[i]^=last->v[i];
        }
        mfl_a2_storeblk(bb,&bh2);
        mfl_a2_b2long(out,outlen,bb,1024);
    }
    free(mem);
    return 0;
}
static mfl_bytes mfl_a2_kdf(mfl_bytes pw, mfl_bytes salt, int64_t t, int64_t m, int64_t p, int64_t ol, int type){
    mfl_bytes out; out.len=0; out.data=NULL;
    if(ol<4 || ol>16777216) return out;
    if(salt.len<8) return out;
    if(t<1 || t>4294967295LL || p<1 || p>16777215 || m<8 || m>4194304) return out;
    out=mfl_crypto_buf(ol);
    if(mfl_a2_hash(out.data,(uint32_t)ol, pw.len>0?pw.data:NULL,(uint32_t)pw.len,
                   salt.data,(uint32_t)salt.len,(uint32_t)t,(uint32_t)m,(uint32_t)p,type)!=0) out.len=0;
    return out;
}
static mfl_bytes mfl_crypto_argon2d(mfl_bytes pw, mfl_bytes salt, int64_t t, int64_t m, int64_t p, int64_t ol){ return mfl_a2_kdf(pw,salt,t,m,p,ol,0); }
static mfl_bytes mfl_crypto_argon2i(mfl_bytes pw, mfl_bytes salt, int64_t t, int64_t m, int64_t p, int64_t ol){ return mfl_a2_kdf(pw,salt,t,m,p,ol,1); }
static mfl_bytes mfl_crypto_argon2id(mfl_bytes pw, mfl_bytes salt, int64_t t, int64_t m, int64_t p, int64_t ol){ return mfl_a2_kdf(pw,salt,t,m,p,ol,2); }
`

// xeddsaRuntime implements XEdDSA (Curve25519 signatures, the scheme Signal /
// WhatsApp use for identity/device signatures) over libsodium's Ed25519 group &
// scalar ops, OpenSSL SHA-512, and TweetNaCl's public-domain field arithmetic
// (for the Montgomery->Edwards conversion in verify). Emitted and linked
// (-lsodium -lcrypto) only when a program calls xeddsa_*. Matches libsignal's
// ecc/SignCurve25519.go exactly: diversifier 0xFE||0xFF*31, sign bit in sig[63].
const xeddsaRuntime = `#include <openssl/evp.h>

/* libsodium (headers may be absent; declare the symbols we link against) */
int crypto_core_ed25519_scalar_reduce(unsigned char*, const unsigned char*);
int crypto_core_ed25519_scalar_mul(unsigned char*, const unsigned char*, const unsigned char*);
int crypto_core_ed25519_scalar_add(unsigned char*, const unsigned char*, const unsigned char*);
int crypto_scalarmult_ed25519_base_noclamp(unsigned char*, const unsigned char*);
int crypto_sign_ed25519_verify_detached(const unsigned char*, const unsigned char*, unsigned long long, const unsigned char*);

/* TweetNaCl field arithmetic (public domain) for the Montgomery->Edwards map */
typedef long long mflx_i64; typedef mflx_i64 mflx_gf[16];
static const mflx_gf mflx_gf1 = {1};
static void mflx_unpack(mflx_gf o, const unsigned char* n) { int i; for (i = 0; i < 16; i++) o[i] = n[2*i] + ((mflx_i64)n[2*i+1] << 8); o[15] &= 0x7fff; }
static void mflx_car(mflx_gf o) { int i; mflx_i64 c; for (i = 0; i < 16; i++) { o[i] += (1LL<<16); c = o[i]>>16; o[(i+1)*(i<15)] += c - 1 + 37*(c-1)*(i==15); o[i] -= c<<16; } }
static void mflx_sel(mflx_gf p, mflx_gf q, int b) { mflx_i64 t, i, c = ~(b-1); for (i = 0; i < 16; i++) { t = c & (p[i]^q[i]); p[i] ^= t; q[i] ^= t; } }
static void mflx_pack(unsigned char* o, const mflx_gf n) { int i, j, b; mflx_gf m, t; for (i = 0; i < 16; i++) t[i] = n[i]; mflx_car(t); mflx_car(t); mflx_car(t); for (j = 0; j < 2; j++) { m[0] = t[0]-0xffed; for (i = 1; i < 15; i++) { m[i] = t[i]-0xffff-((m[i-1]>>16)&1); m[i-1] &= 0xffff; } m[15] = t[15]-0x7fff-((m[14]>>16)&1); b = (m[15]>>16)&1; m[14] &= 0xffff; mflx_sel(t, m, 1-b); } for (i = 0; i < 16; i++) { o[2*i] = t[i]&0xff; o[2*i+1] = t[i]>>8; } }
static void mflx_A(mflx_gf o, const mflx_gf a, const mflx_gf b) { int i; for (i = 0; i < 16; i++) o[i] = a[i]+b[i]; }
static void mflx_Z(mflx_gf o, const mflx_gf a, const mflx_gf b) { int i; for (i = 0; i < 16; i++) o[i] = a[i]-b[i]; }
static void mflx_M(mflx_gf o, const mflx_gf a, const mflx_gf b) { mflx_i64 i, j, t[31]; for (i = 0; i < 31; i++) t[i] = 0; for (i = 0; i < 16; i++) for (j = 0; j < 16; j++) t[i+j] += a[i]*b[j]; for (i = 0; i < 15; i++) t[i] += 38*t[i+16]; for (i = 0; i < 16; i++) o[i] = t[i]; mflx_car(o); mflx_car(o); }
static void mflx_inv(mflx_gf o, const mflx_gf in) { mflx_gf c; int a; for (a = 0; a < 16; a++) c[a] = in[a]; for (a = 253; a >= 0; a--) { mflx_M(c, c, c); if (a != 2 && a != 4) mflx_M(c, c, in); } for (a = 0; a < 16; a++) o[a] = c[a]; }
static void mflx_mont_to_ed(unsigned char* aed, const unsigned char* mpub, unsigned char signbit) {
    unsigned char p[32]; memcpy(p, mpub, 32); p[31] &= 0x7f;
    mflx_gf mx, mxm1, mxp1, iv, edy; mflx_unpack(mx, p);
    mflx_Z(mxm1, mx, mflx_gf1); mflx_A(mxp1, mx, mflx_gf1); mflx_inv(iv, mxp1); mflx_M(edy, mxm1, iv);
    mflx_pack(aed, edy); aed[31] |= (signbit & 0x80);
}

static void mflx_sha512(const unsigned char* a, size_t al, const unsigned char* b, size_t bl, const unsigned char* c, size_t cl, const unsigned char* d, size_t dl, unsigned char* out) {
    size_t n = al + bl + cl + dl;
    unsigned char* buf = (unsigned char*)malloc(n ? n : 1);
    size_t o = 0;
    if (al) { memcpy(buf+o, a, al); o += al; }
    if (bl) { memcpy(buf+o, b, bl); o += bl; }
    if (cl) { memcpy(buf+o, c, cl); o += cl; }
    if (dl) { memcpy(buf+o, d, dl); o += dl; }
    unsigned int ml;
    EVP_Digest(buf, n, out, &ml, EVP_sha512(), NULL);
    free(buf);
}

/* sign: priv 32 bytes, random 64 bytes -> 64-byte signature (R||s, A sign bit in [63]) */
static mfl_bytes mfl_xeddsa_sign(mfl_bytes priv, mfl_bytes msg, mfl_bytes rnd) {
    mfl_bytes sig; sig.len = 64; sig.data = (uint8_t*)mfl_alloc(64);
    memset(sig.data, 0, 64);
    if (priv.len < 32 || rnd.len < 64) return sig;
    unsigned char a[32], a64[64], Aed[32], r[32], rh[64], R[32], h[32], hh[64], s[32], tmp[32], div[32];
    memset(a64, 0, 64); memcpy(a, priv.data, 32); a[0] &= 248; a[31] &= 127; a[31] |= 64; memcpy(a64, a, 32);
    crypto_core_ed25519_scalar_reduce(a, a64);
    crypto_scalarmult_ed25519_base_noclamp(Aed, a);
    div[0] = 0xFE; memset(div+1, 0xFF, 31);
    mflx_sha512(div, 32, priv.data, 32, msg.data, (size_t)msg.len, rnd.data, 64, rh);
    crypto_core_ed25519_scalar_reduce(r, rh);
    crypto_scalarmult_ed25519_base_noclamp(R, r);
    mflx_sha512(R, 32, Aed, 32, msg.data, (size_t)msg.len, NULL, 0, hh);
    crypto_core_ed25519_scalar_reduce(h, hh);
    crypto_core_ed25519_scalar_mul(tmp, h, a);
    crypto_core_ed25519_scalar_add(s, tmp, r);
    memcpy(sig.data, R, 32); memcpy(sig.data+32, s, 32); sig.data[63] |= Aed[31] & 0x80;
    return sig;
}

/* verify: pub 32-byte Curve25519 key, sig 64 bytes -> 1 ok / 0 bad */
static int mfl_xeddsa_verify(mfl_bytes pub, mfl_bytes msg, mfl_bytes sig) {
    if (pub.len < 32 || sig.len < 64) return 0;
    unsigned char Aed[32], s2[64];
    mflx_mont_to_ed(Aed, pub.data, sig.data[63]);
    memcpy(s2, sig.data, 64); s2[63] &= 0x7F;
    return crypto_sign_ed25519_verify_detached(s2, msg.data, (unsigned long long)msg.len, Aed) == 0 ? 1 : 0;
}
`

// isFFIScalar reports whether t is an FFI scalar type name (vs a cstruct name).
func isFFIScalar(t string) bool {
	switch t {
	case "int", "float", "bool", "string", "ptr",
		"i8", "i16", "i32", "i64", "u8", "u16", "u32", "u64", "f32", "f64":
		return true
	}
	return false
}

// isFFINumeric reports whether t is a numeric scalar usable as a cstruct field
// (excludes string and the opaque ptr, which aren't laid out as plain numbers).
func isFFINumeric(t string) bool {
	return isFFIScalar(t) && t != "string" && t != "ptr"
}

// narrowRange returns the [lo, hi] range of an FFI integer type narrower than
// MFL's int64, and ok=true if t is such a type. Used under --safe to catch a
// cstruct field assignment that would silently truncate at the C boundary.
func narrowRange(t string) (lo, hi int64, ok bool) {
	switch t {
	case "i8":
		return -128, 127, true
	case "i16":
		return -32768, 32767, true
	case "i32":
		return -2147483648, 2147483647, true
	case "u8":
		return 0, 255, true
	case "u16":
		return 0, 65535, true
	case "u32":
		return 0, 4294967295, true
	}
	return 0, 0, false
}

// ffiCType maps an FFI scalar type name to its C type (for headerless prototypes
// and struct-field casts). Returns "void" for "" or anything non-scalar.
func ffiCType(t string) string {
	switch t {
	case "ptr":
		return "void*"
	case "int", "i64":
		return "int64_t"
	case "i32":
		return "int32_t"
	case "i16":
		return "int16_t"
	case "i8":
		return "int8_t"
	case "u64":
		return "uint64_t"
	case "u32":
		return "uint32_t"
	case "u16":
		return "uint16_t"
	case "u8":
		return "uint8_t"
	case "float", "f64":
		return "double"
	case "f32":
		return "float"
	case "bool":
		return "int"
	case "string":
		return "const char*"
	}
	return "void"
}

// externCType is the C type used in a foreign prototype: a scalar's C type, a
// callback's function-pointer type, the cstruct's own C name, or void.
func externCType(t string) string {
	if t == "" {
		return "void"
	}
	if isCallbackType(t) {
		return callbackCType(t)
	}
	if isFFIScalar(t) {
		return ffiCType(t)
	}
	return t // a cstruct: its C struct name
}

// isCallbackType reports whether t is a "cb(t1,t2)ret" callback parameter type
// (Phase 4a of #305: a captureless MFL function passed as a raw C fn pointer).
func isCallbackType(t string) bool { return strings.HasPrefix(t, "cb(") }

// parseCallbackType splits a "cb(t1,t2)ret" encoding into its parameter types
// and return type (ret == "" means void).
func parseCallbackType(t string) (params []string, ret string) {
	body := strings.TrimPrefix(t, "cb(")
	close := strings.Index(body, ")")
	inner := body[:close]
	ret = body[close+1:]
	if inner != "" {
		params = strings.Split(inner, ",")
	}
	return params, ret
}

// callbackCType renders a callback type as a C function-pointer type, e.g.
// "cb(int)" -> "void (*)(int64_t)".
func callbackCType(t string) string {
	params, ret := parseCallbackType(t)
	ps := make([]string, len(params))
	for i, p := range params {
		ps[i] = ffiCType(p)
	}
	plist := strings.Join(ps, ", ")
	if plist == "" {
		plist = "void"
	}
	return fmt.Sprintf("%s (*)(%s)", ffiCType(ret), plist)
}

// ffiMFLType maps an FFI scalar type to the MFL type name used for the synthesized
// struct field: every integer width is MFL int; f32/f64/float are float.
func ffiMFLType(t string) string {
	switch t {
	case "ptr":
		return "int" // an opaque handle, held as an int
	case "f32", "f64", "float":
		return "float"
	case "bool":
		return "bool"
	case "string":
		return "string"
	}
	return "int"
}

func cType(k Kind) string {
	switch k {
	case KInt:
		return "int64_t"
	case KFloat:
		return "double"
	case KBool:
		return "int"
	case KString:
		return "char*"
	case KBytes:
		return "mfl_bytes"
	case KVoid:
		return "void"
	case KSlice:
		return "mfl_slice"
	case KChan:
		return "mfl_chan*"
	case KMap:
		return "mfl_map*"
	case KFunc:
		return "mfl_closure"
	}
	return "int64_t"
}

func cZero(k Kind) string {
	switch k {
	case KFloat:
		return "0.0"
	case KString:
		return "\"\"" // the zero value of a string is "", not NULL
	case KSlice, KStruct, KFunc, KBytes:
		return "{0}"
	default:
		return "0"
	}
}

// cStringLit renders an MFL string value as a C string literal. Beyond the
// standard Go quoting, each '?' is escaped as '\?' so that adjacent question
// marks cannot form ANSI C trigraphs (e.g. "??'" -> '^'), which some C
// toolchains still honor and would otherwise silently corrupt the string (#508).
func cStringLit(s string) string {
	q := strconv.Quote(s)
	if !strings.Contains(q, "?") {
		return q
	}
	// strconv.Quote never emits '?' as part of an escape sequence, so every
	// '?' in the output is a literal question mark from the source string.
	return strings.ReplaceAll(q, "?", "\\?")
}

func (g *cgen) program(p *Program) (string, error) {
	// record package-global names so varRef renders them as mfl_g_<name> (this must
	// be set before any function body is emitted, since bodies may reference them).
	g.globals = map[string]bool{}
	for _, name := range g.c.GlobalOrder() {
		g.globals[name] = true
	}
	// Which local slices no other live reference observes. Computed once for the
	// whole program; consulted only at self-append sites (see stmt()). An empty map
	// means every append keeps today's copy-and-abandon behaviour.
	g.unaliased = map[string]bool{}
	for _, a := range analyzeSliceAliasing(p, g.c) {
		if a.Unaliased && a.Appends > 0 {
			g.unaliased[a.Fn+"\x00"+a.Var] = true
		}
	}
	// Coverage slots come from the PARSED program, so a function nothing calls
	// still occupies a slot and reports as a miss. Lambdas are excluded: they are
	// lifted compiler artifacts, not functions anyone declared or can test by name.
	if g.cover {
		for _, fn := range p.Funcs {
			if fn.IsLambda {
				continue
			}
			if _, seen := g.covIdx[fn.Name]; seen {
				continue
			}
			g.covIdx[fn.Name] = len(g.covNames)
			g.covNames = append(g.covNames, fn.Name)
			g.assignStmtSlots(fn.Name, fn.Body)
		}
	}
	// emit one function body per instance (monomorphization); this also fills
	// g.tramp via any go statements.
	for _, inst := range g.c.Reps() {
		if err := g.function(inst); err != nil {
			return "", err
		}
	}
	// Package-global initializers are generated HERE, before the on-demand
	// helper builders (JSON ser/deser, deep copiers, sort comparators) are
	// flushed below: an init like `var x = freeze(f())` or `var x = copy(f())`
	// mints helpers of its own, and generating it after the flush would leave
	// calls to functions that were never emitted. The ctor text is written out
	// in declaration order at its usual spot near the end.
	globalsCtor := ""
	if len(p.Globals) > 0 && !g.freestanding() {
		savedFn := g.curFn
		g.curFn = "$globals"
		for _, gv := range p.Globals {
			saved := g.buf
			g.buf = strings.Builder{}
			e, err := g.expr(gv.Init)
			if err != nil {
				return "", err
			}
			helpers := g.buf.String()
			g.buf = saved
			globalsCtor += helpers
			globalsCtor += fmt.Sprintf("    mfl_g_%s = %s;\n", gv.Name, e)
		}
		g.curFn = savedFn
	}
	var out strings.Builder
	// bodyOnly (the Stage-4 codegen oracle): skip every static runtime block and emit
	// only the program-specific C (externs, structs, functions, main). Both the Go and
	// MFL codegens produce this identically, so diffing it verifies the emission logic
	// without embedding the ~2000-line runtime prelude in MFL.
	if g.freestanding() {
		out.WriteString(freestandingPrelude())
	} else if !g.bodyOnly {
		if g.library() {
			out.WriteString("#define MFL_LIBRARY 1\n")
		}
		out.WriteString(cRuntime)
		out.WriteByte('\n')
		// POSIX socket + tty runtimes: always present for the native target; for the
		// wasm and windows targets emitted only when actually used, so a browser app
		// pulls in no socket/termios symbols (which wasi-libc does not fully provide)
		// and a Windows program that touches neither compiles with no winsock/termios
		// dependency (#517). The windows preflight in CompileToCTarget rejects programs
		// that DO use net/tty, so on that target these stay unemitted.
		portableBase := !g.wasm() && !g.windows()
		// socket portability shims: needed by any socket runtime (net, TLS, WSS, WS)
		if portableBase || g.usesNet || g.usesTLS || g.usesWSS || g.usesWS {
			out.WriteString(sockCompatRuntime)
			out.WriteString(resolverRuntime)
			out.WriteByte('\n')
		}
		// The TLS core and the https/wss runtimes call into it too (mfl_conn_tls,
		// socket timeouts, the write lock), so wss alone must pull it in (#847).
		if portableBase || g.usesNet || g.usesWS || g.usesTLS || g.usesWSS {
			out.WriteString(netRuntime)
			out.WriteByte('\n')
		}
		if portableBase || g.usesTTY {
			out.WriteString(ttyRuntime)
			out.WriteByte('\n')
		}
		if g.usesTLS || g.usesWSS {
			out.WriteString(tlsCoreRuntime)
			out.WriteByte('\n')
		}
		if g.usesTLS {
			out.WriteString(tlsRuntime)
			out.WriteByte('\n')
		}
		if g.usesWSS {
			out.WriteString(wssRuntime)
			out.WriteByte('\n')
		}
		if g.usesWS {
			out.WriteString(wsRuntime)
			out.WriteByte('\n')
		}
		if g.usesMath {
			out.WriteString(mathRuntime)
			out.WriteByte('\n')
		}
		if g.usesNoise {
			out.WriteString(noiseRuntime)
			out.WriteByte('\n')
		}
		if g.usesRegex {
			out.WriteString(regexRuntime)
			out.WriteByte('\n')
		}
		if g.usesSQLite {
			out.WriteString(sqliteRuntime)
			out.WriteByte('\n')
		}
		if g.usesCrypto {
			out.WriteString(cryptoRuntime)
			out.WriteByte('\n')
		}
		if g.usesXEdDSA {
			out.WriteString(xeddsaRuntime)
			out.WriteByte('\n')
		}
		if g.usesZlib {
			out.WriteString(zlibRuntime)
			out.WriteByte('\n')
		}
		if g.usesImage {
			stb, err := imageStbC()
			if err != nil {
				return "", err
			}
			out.WriteString(stb)
			out.WriteString(imageRuntime)
			out.WriteByte('\n')
		}
	}
	// foreign (extern) declarations. With a header, its prototypes + C structs are
	// in scope. Without one, emit C struct typedefs and function prototypes from
	// the declared signatures.
	for _, ed := range p.Externs {
		if ed.Header != "" {
			fmt.Fprintf(&out, "#include <%s>\n", ed.Header)
			continue
		}
		for _, cs := range ed.Structs {
			fmt.Fprintf(&out, "typedef struct {")
			for _, f := range cs.Fields {
				fmt.Fprintf(&out, " %s %s;", ffiCType(f.CType), f.Name)
			}
			fmt.Fprintf(&out, " } %s;\n", cs.Name)
		}
		for _, ef := range ed.Funcs {
			params := make([]string, len(ef.Params))
			for i, pt := range ef.Params {
				params[i] = externCType(pt)
			}
			ps := strings.Join(params, ", ")
			if ps == "" {
				ps = "void"
			}
			// Under the wasm target a headerless extern is a host (JS) function: tag
			// it as a wasm import so the linker leaves it undefined for the host to
			// supply. The `extern "<lib>"` name is the import module (default "env").
			var attr string
			if g.wasm() && ed.Header == "" {
				mod := ed.Lib
				if mod == "" {
					mod = "env"
				}
				attr = fmt.Sprintf("__attribute__((import_module(%q), import_name(%q))) ", mod, ef.Name)
			}
			fmt.Fprintf(&out, "%sextern %s %s(%s);\n", attr, externCType(ef.Ret), ef.Name, ps)
		}
	}
	// struct typedefs in dependency order: a struct field whose type names
	// another declared struct needs that struct's mfl_ typedef first. p.Types
	// lists user `type` decls before the cstruct TypeDecls the parser
	// synthesizes, so declaration order alone emits user→cstruct fields (and
	// forward cstruct→cstruct fields) before their target typedef — #650.
	for _, td := range orderStructTypes(p.Types) {
		if td.COpaque != "" {
			// an opaque FFI handle: wrap the real C type by value in one hidden field
			fmt.Fprintf(&out, "typedef struct { %s _c; } mfl_%s;\n", td.COpaque, td.Name)
			continue
		}
		fmt.Fprintf(&out, "typedef struct {")
		for _, f := range td.Fields {
			fmt.Fprintf(&out, " %s f_%s;", cTypeName(f.Type), f.Name)
		}
		fmt.Fprintf(&out, " } mfl_%s;\n", td.Name)
	}
	// FFI struct marshaling: convert each cstruct between its MFL value (mfl_Name,
	// with int64/double/nested mfl_ fields) and the C layout (Name) at the
	// boundary. A nested cstruct field recurses through its own mfl_from_/mfl_to_.
	cstructNames := map[string]bool{}
	for _, ed := range p.Externs {
		for _, cs := range ed.Structs {
			cstructNames[cs.Name] = true
		}
	}
	var allCStructs []ExternStruct
	for _, ed := range p.Externs {
		allCStructs = append(allCStructs, ed.Structs...)
	}
	for _, cs := range orderCStructs(allCStructs, cstructNames) {
		if cs.Opaque {
			// copy the whole C struct in/out of the one-field MFL wrapper
			fmt.Fprintf(&out, "static mfl_%s mfl_from_%s(%s c) { return (mfl_%s){ ._c = c }; }\n", cs.Name, cs.Name, cs.Name, cs.Name)
			fmt.Fprintf(&out, "static %s mfl_to_%s(mfl_%s m) { return m._c; }\n", cs.Name, cs.Name, cs.Name)
			continue
		}
		fmt.Fprintf(&out, "static mfl_%s mfl_from_%s(%s c) { return (mfl_%s){", cs.Name, cs.Name, cs.Name, cs.Name)
		for _, f := range cs.Fields {
			if cstructNames[f.CType] {
				fmt.Fprintf(&out, " .f_%s = mfl_from_%s(c.%s),", f.Name, f.CType, f.Name)
			} else if f.CType == "ptr" {
				fmt.Fprintf(&out, " .f_%s = (int64_t)(intptr_t)c.%s,", f.Name, f.Name)
			} else {
				fmt.Fprintf(&out, " .f_%s = c.%s,", f.Name, f.Name)
			}
		}
		out.WriteString(" }; }\n")
		fmt.Fprintf(&out, "static %s mfl_to_%s(mfl_%s m) { return (%s){", cs.Name, cs.Name, cs.Name, cs.Name)
		for _, f := range cs.Fields {
			if cstructNames[f.CType] {
				fmt.Fprintf(&out, " .%s = mfl_to_%s(m.f_%s),", f.Name, f.CType, f.Name)
			} else if f.CType == "ptr" {
				// a pointer field: MFL holds it as an int; void* converts to the
				// real C field type (float*, unsigned char*, ...).
				fmt.Fprintf(&out, " .%s = (void*)(intptr_t)m.f_%s,", f.Name, f.Name)
			} else if lo, hi, isNarrow := narrowRange(f.CType); isNarrow && g.safe {
				fmt.Fprintf(&out, " .%s = (%s)mfl_narrow(m.f_%s, %d, %d, \"%s field '%s'\"),", f.Name, ffiCType(f.CType), f.Name, lo, hi, f.CType, f.Name)
			} else {
				fmt.Fprintf(&out, " .%s = (%s)m.f_%s,", f.Name, ffiCType(f.CType), f.Name)
			}
		}
		out.WriteString(" }; }\n")
	}
	// closure environment + multi-return result structs (one per instance)
	for _, inst := range g.c.Reps() {
		src := g.c.SrcFunc(inst)
		if src.IsLambda && src.NumCaptures > 0 {
			// Each environment field is a pointer to the captured variable's heap
			// box, so the closure shares storage with its enclosing scope.
			fmt.Fprintf(&out, "typedef struct {")
			for i := 0; i < src.NumCaptures; i++ {
				fmt.Fprintf(&out, " %s* f%d;", g.c.ParamCType(inst, i), i)
			}
			fmt.Fprintf(&out, " } %s_env;\n", g.c.CName(inst))
		}
		if n := g.c.RetArity(inst); n >= 2 {
			fmt.Fprintf(&out, "typedef struct {")
			for i := 0; i < n; i++ {
				fmt.Fprintf(&out, " %s r%d;", g.c.RetCTypeAt(inst, i), i)
			}
			fmt.Fprintf(&out, " } %s_ret;\n", g.c.CName(inst))
		}
	}
	if len(p.Types) > 0 {
		out.WriteByte('\n')
	}
	// JSON serializers (generated on demand by json()); reference struct typedefs.
	// Prototypes first: recursive types' serializers reference each other.
	if g.jsonFns.Len() > 0 {
		out.WriteString(g.jsonProtos.String())
		out.WriteString(g.jsonFns.String())
		out.WriteByte('\n')
	}
	// coverage counters (#589): a byte per declared function, dumped at exit to
	// the path in MFL_COVER_OUT. A file, not stdout/stderr, because the test
	// program's own output is parsed for TEST_SUMMARY and must stay clean.
	if g.cover {
		fmt.Fprintf(&out, "static unsigned char mfl_cov[%d];\n", len(g.covNames))
		fmt.Fprintf(&out, "static const char* const mfl_cov_names[%d] = {\n", len(g.covNames))
		for _, n := range g.covNames {
			fmt.Fprintf(&out, "    %s,\n", cStringLit(n))
		}
		out.WriteString("};\n")
		fmt.Fprintf(&out, "static unsigned char mfl_covs[%d];\n", max(len(g.covStmtOwner), 1))
		fmt.Fprintf(&out, "static const char* const mfl_covs_owner[%d] = {\n", max(len(g.covStmtOwner), 1))
		for _, n := range g.covStmtOwner {
			fmt.Fprintf(&out, "    %s,\n", cStringLit(n))
		}
		if len(g.covStmtOwner) == 0 {
			out.WriteString("    0,\n")
		}
		out.WriteString("};\n")
		out.WriteString(`static void mfl_cov_dump(void) {
    const char* p = getenv("MFL_COVER_OUT");
    if (!p) return;
    FILE* f = mfl_fopen(p, "w");
    if (!f) return;
    for (int i = 0; i < ` + fmt.Sprint(len(g.covNames)) + `; i++)
        fprintf(f, "%s %s\n", mfl_cov[i] ? "hit" : "miss", mfl_cov_names[i]);
    for (int i = 0; i < ` + fmt.Sprint(len(g.covStmtOwner)) + `; i++)
        fprintf(f, "stmt %d %s\n", mfl_covs[i] ? 1 : 0, mfl_covs_owner[i]);
    fclose(f);
}
`)
		out.WriteByte('\n')
	}
	// sort_by comparators (generated on demand); reference struct typedefs too
	if g.sortFns.Len() > 0 {
		out.WriteString(g.sortFns.String())
		out.WriteByte('\n')
	}
	// deep copiers (#639), likewise generated on demand and per type;
	// prototypes first, since a recursive type's copiers reference each other
	if g.copyFns.Len() > 0 {
		out.WriteString(g.copyProtos.String())
		out.WriteString(g.copyFns.String())
		out.WriteByte('\n')
	}
	// package globals: zero-initialized C statics; their MFL initializers run in a
	// constructor (emitted after the function bodies). Declared here so function
	// bodies that reference mfl_g_<name> compile.
	for _, name := range g.c.GlobalOrder() {
		init := ""
		if g.freestanding() { // a literal, checked by checkFreestanding
			for _, gv := range p.Globals {
				if gv.Name == name {
					e, err := g.expr(gv.Init)
					if err != nil {
						return "", err
					}
					init = " = " + e
				}
			}
		}
		fmt.Fprintf(&out, "static %s mfl_g_%s%s;\n", g.c.GlobalCType(name), name, init)
	}
	if len(g.c.GlobalOrder()) > 0 {
		out.WriteByte('\n')
	}
	for _, inst := range g.c.Reps() {
		// Under wasm, an `export func` is exported to the host under its clean source
		// name (so JS calls instance.exports.render, not the mangled C symbol). The
		// attribute on the prototype also forces the export — no linker flag needed.
		// Only the instance chosen as the export root carries it (#841): other
		// monomorphizations of the same source function must not duplicate the
		// export name.
		if g.wasm() && !g.freestanding() {
			if src := g.c.SrcFunc(inst); g.c.exportSrc[src.Name] && g.c.CName(inst) == g.c.ExportCName(src.Name) {
				fmt.Fprintf(&out, "__attribute__((export_name(%q))) ", src.Name)
			}
		}
		out.WriteString(g.signature(inst) + ";\n")
	}
	out.WriteByte('\n')
	out.WriteString(g.tramp.String())
	out.WriteString(g.buf.String())
	if g.freestanding() { // no constructors, stdio or entry point
		out.WriteString(g.freestandingExports())
		return out.String(), nil
	}
	// package-global initializers run in a C constructor — before main (native) and
	// at _initialize (wasm reactor). The ctor body was generated right after the
	// function bodies (see above) so helpers minted by the init expressions are
	// flushed with the rest.
	if len(p.Globals) > 0 {
		out.WriteString("__attribute__((constructor)) static void mfl_globals_init(void) {\n")
		if g.library() { // runs while the host loads the library, in its locale
			out.WriteString("    locale_t _host = mfl_enter_c_locale();\n")
		}
		out.WriteString(globalsCtor)
		if g.library() {
			out.WriteString("    mfl_leave_c_locale(_host);\n")
		}
		out.WriteString("}\n")
	}
	// wasm reactor has no exit() to flush stdio, so buffered output is lost when an
	// exported function returns. Make stdout/stderr unbuffered at _initialize so every
	// println is written through immediately (e.g. for the browser playground). Native
	// keeps normal buffering — exit() flushes it.
	if g.wasm() {
		out.WriteString("__attribute__((constructor)) static void mfl_wasm_stdio_init(void) { setvbuf(stdout, NULL, _IONBF, 0); setvbuf(stderr, NULL, _IONBF, 0); }\n")
	}
	// record/replay determinism boundary: 1 if the program uses FFI (extern) — the call's
	// result is uncaptured, so it leaves the boundary machin controls. Everything else
	// nondeterministic is now captured: channel schedule + concurrent prints, time, stdin,
	// rand, file reads, raw fd sockets, and (this slice) the high-level HTTP/TLS/WebSocket
	// reads; `select` is gated. Program-dependent, so emitted here (body region, compared
	// by cgentest) rather than the fixed prelude; the rr runtime forward-declares it.
	rrBoundary := 0
	if len(p.Externs) > 0 {
		rrBoundary = 1
	}
	fmt.Fprintf(&out, "static int mfl_rr_prog_boundary(void) { return %d; }\n", rrBoundary)
	// Native entry point. The wasm target is a reactor module (no `int main`): the
	// host drives it through the exported functions, so emit the C main only for
	// native, and only when the program actually defines an MFL main.
	if !g.wasm() && g.c.HasMain() {
		// Ignore SIGPIPE so a write to a peer that closed the connection (e.g. an SSE
		// client that navigated away) returns -1/EPIPE instead of killing the process.
		// SIGPIPE doesn't exist on Windows (#517), so guard the signal() call there.
		out.WriteString("int main(int argc, char** argv) {\n")
		out.WriteString("#ifndef _WIN32\n    signal(SIGPIPE, SIG_IGN);\n#endif\n")
		if g.cover {
			out.WriteString("    atexit(mfl_cov_dump);\n")
		}
		out.WriteString("    mfl_argc = argc; mfl_argv = argv; mfl_rr_init(); mfl_main(); mfl_rr_finish(); return 0; }\n")
	}
	return out.String(), nil
}

// retType is a function's C return type: void, the single value's type, or a
// generated result struct for multiple returns.
func (g *cgen) retType(inst string) string {
	switch g.c.RetArity(inst) {
	case 0:
		return "void"
	case 1:
		return g.c.RetCTypeAt(inst, 0)
	default:
		return g.c.CName(inst) + "_ret"
	}
}

func (g *cgen) signature(inst string) string {
	fn := g.c.SrcFunc(inst)
	var parts []string
	if fn.IsLambda {
		parts = append(parts, "void* _env") // captures arrive via the environment
	}
	for i := fn.NumCaptures; i < len(fn.Params); i++ {
		// A parameter captured by a nested closure is received by value under a
		// temporary name, then boxed on entry (see function()).
		cname := "v_" + fn.Params[i]
		if fn.Boxed[fn.Params[i]] {
			cname = "_arg_" + fn.Params[i]
		}
		parts = append(parts, g.c.ParamCType(inst, i)+" "+cname)
	}
	params := strings.Join(parts, ", ")
	if params == "" {
		params = "void"
	}
	return fmt.Sprintf("%s %s(%s)", g.retType(inst), g.c.CName(inst), params)
}

// assignStmtSlots gives every statement in a body its own counter slot (#589
// stage B2). Keyed by AST pointer identity, so a generic's monomorphized
// instances all mark the one statement the author wrote — the same collapsing
// the function-level counters do.
func (g *cgen) assignStmtSlots(owner string, body []Stmt) {
	for _, st := range body {
		if _, seen := g.covStmt[st]; !seen {
			g.covStmt[st] = len(g.covStmtOwner)
			g.covStmtOwner = append(g.covStmtOwner, owner)
		}
		switch n := st.(type) {
		case *IfStmt:
			g.assignStmtSlots(owner, n.Then)
			g.assignStmtSlots(owner, n.Else)
		case *WhileStmt:
			g.assignStmtSlots(owner, n.Body)
		case *RangeStmt:
			g.assignStmtSlots(owner, n.Body)
		case *ArenaStmt:
			g.assignStmtSlots(owner, n.Body)
		case *SelectStmt:
			for _, c := range n.Cases {
				g.assignStmtSlots(owner, c.Body)
			}
			g.assignStmtSlots(owner, n.Default)
		}
	}
}

func (g *cgen) function(inst string) error {
	fn := g.c.SrcFunc(inst)
	g.curFn = inst
	g.buf.WriteString(g.signature(inst) + " {\n")
	if g.safe { // #719: cleanup runs on every return path
		g.buf.WriteString("    __attribute__((cleanup(mfl_leave))) char _mfl_frame = mfl_enter();\n")
	}
	// Function-entry coverage (#589). Keyed by SOURCE name, so every
	// monomorphized instance of a generic marks the one function the author wrote.
	if g.cover {
		if slot, ok := g.covIdx[fn.Name]; ok {
			fmt.Fprintf(&g.buf, "    mfl_cov[%d] = 1;\n", slot)
		}
	}
	// unpack captured variables from the closure environment. Each is a pointer
	// to the shared heap box; the lambda accesses it by reference (varRef).
	if fn.IsLambda && fn.NumCaptures > 0 {
		env := g.c.CName(inst) + "_env"
		fmt.Fprintf(&g.buf, "    %s* _e = (%s*)_env;\n", env, env)
		for i := 0; i < fn.NumCaptures; i++ {
			fmt.Fprintf(&g.buf, "    %s* v_%s = _e->f%d;\n", g.c.ParamCType(inst, i), fn.Params[i], i)
		}
	}
	// box any parameter captured by a nested closure: copy the by-value argument
	// into a fresh heap cell so the closure can share and mutate it.
	for i := fn.NumCaptures; i < len(fn.Params); i++ {
		name := fn.Params[i]
		if fn.Boxed[name] {
			ct := g.c.ParamCType(inst, i)
			// malloc, not mfl_alloc: this box must outlive the arena of
			// whichever call frame declares it, since a closure sharing it
			// may escape that frame (e.g. via `go`) (#314).
			fmt.Fprintf(&g.buf, "    %s* v_%s = malloc(sizeof(%s)); *v_%s = _arg_%s;\n", ct, name, ct, name, name)
		}
	}
	for _, name := range g.c.Locals(inst) {
		if fn.Boxed[name] {
			ct := g.c.VarCType(inst, name)
			// Zero the heap cell via calloc — the body assigns the real value. (A
			// `*p = {0}` assignment is invalid C for aggregate types like slices.)
			fmt.Fprintf(&g.buf, "    %s* v_%s = mfl_calloc(1, sizeof(%s));\n", ct, name, ct)
			continue
		}
		fmt.Fprintf(&g.buf, "    %s v_%s = %s;\n", g.c.VarCType(inst, name), name, cZero(g.c.VarKind(inst, name)))
	}
	for _, s := range fn.Body {
		if err := g.stmt(s, 1); err != nil {
			return err
		}
	}
	// a named-return function may fall off the end, yielding the named values
	if len(fn.Returns) > 0 {
		g.buf.WriteString("    ")
		g.emitNamedReturn(inst)
	}
	g.buf.WriteString("}\n\n")
	return nil
}

// ownedAppend renders `v = append(v, x)` through the in-place growth path when the
// analysis proved v has no other live reference across this append (#578). Returns
// ok=false for every other shape, so the caller falls back to normal emission.
func (g *cgen) ownedAppend(st *AssignStmt) (string, bool, error) {
	if !g.unaliased[g.curFn+"\x00"+st.Name] {
		return "", false, nil
	}
	call, ok := st.Val.(*Call)
	if !ok || call.Callee != "append" || call.Spread || len(call.Args) != 2 {
		return "", false, nil
	}
	self, ok := call.Args[0].(*Ident)
	if !ok || self.Name != st.Name {
		return "", false, nil
	}
	val, err := g.expr(call.Args[1])
	if err != nil {
		return "", false, err
	}
	ct := g.c.ElemCType(g.curFn, call.Args[0])
	return fmt.Sprintf("mfl_append_owned(%s, &((%s[1]){%s})[0], sizeof(%s))",
		g.varRef(st.Name), ct, val, ct), true, nil
}

// emitNamedReturn writes a return of the function's named return locals.
func (g *cgen) emitNamedReturn(inst string) {
	names := g.c.RetNames(inst)
	switch len(names) {
	case 0:
		g.buf.WriteString("return;\n")
	case 1:
		fmt.Fprintf(&g.buf, "return %s;\n", g.varRef(names[0]))
	default:
		parts := make([]string, len(names))
		for i, n := range names {
			parts[i] = g.varRef(n)
		}
		fmt.Fprintf(&g.buf, "return (%s_ret){ %s };\n", g.c.CName(inst), strings.Join(parts, ", "))
	}
}

func indentC(b *strings.Builder, n int) {
	for i := 0; i < n; i++ {
		b.WriteString("    ")
	}
}

// emitProbe instruments an assignment for `machin replay --print <name>`: after the store,
// print the variable's current value. Because replay is deterministic, this is a faithful
// value history — the last line before a panic is the variable's state at the crash. Emitted
// only when the var is watched, so a normal build (and the cgentest oracle-diff) carry
// nothing. Scalars + strings only; slice/map/struct/chan are skipped (no cheap str form).
func (g *cgen) emitProbe(name string, kind Kind, depth int) {
	if !g.wantsProbe(name) {
		return
	}
	ref := g.varRef(name)
	var val string
	switch kind {
	case KFloat:
		val = fmt.Sprintf("mfl_str_d(%s)", ref)
	case KBool:
		val = fmt.Sprintf("mfl_str_b(%s)", ref)
	case KString:
		val = ref
	case KInt:
		val = fmt.Sprintf("mfl_str_i(%s)", ref)
	default:
		return
	}
	indentC(&g.buf, depth)
	fmt.Fprintf(&g.buf, "mfl_rr_probe(%q, %s);\n", name, val)
}

func (g *cgen) stmt(s Stmt, depth int) error {
	if g.cover {
		// Every call site of stmt() is inside a C block, so an extra statement
		// here is always legal.
		if slot, ok := g.covStmt[s]; ok {
			indentC(&g.buf, depth)
			fmt.Fprintf(&g.buf, "mfl_covs[%d] = 1;\n", slot)
		}
	}
	indentC(&g.buf, depth)
	switch st := s.(type) {
	case *ExprStmt:
		if call, ok := st.X.(*Call); ok && (call.Callee == "print" || call.Callee == "println" || call.Callee == "eprint" || call.Callee == "eprintln") {
			return g.printCall(call, depth)
		}
		e, err := g.expr(st.X)
		if err != nil {
			return err
		}
		g.buf.WriteString(e + ";\n")
	case *AssignStmt:
		// v = append(v, x) where the alias analysis proved v unaliased across this
		// append: grow the block in place instead of copying into a fresh one.
		// Everything else, including every append the analysis did not clear, keeps
		// the copy-and-abandon path.
		if e, ok, err := g.ownedAppend(st); err != nil {
			return err
		} else if ok {
			fmt.Fprintf(&g.buf, "%s = %s;\n", g.varRef(st.Name), e)
			g.emitProbe(st.Name, g.c.NodeKind(g.curFn, st.Val), depth)
			return nil
		}
		e, err := g.expr(st.Val)
		if err != nil {
			return err
		}
		if st.Name == "_" {
			// the blank identifier discards the value; still evaluate it for
			// any side effect (e.g. a function call), but drop the result.
			g.buf.WriteString("(void)(" + e + ");\n")
			return nil
		}
		ref := g.varRef(st.Name)
		if ref == "mfl_g_"+st.Name {
			// storing into package-global storage: keep arena-backed payload
			// alive past the assigning goroutine/arena block (#648)
			var err error
			e, err = g.promoteGlobal(g.c.typeStringSlot(g.c.globalSlot[st.Name]), e)
			if err != nil {
				return err
			}
		}
		fmt.Fprintf(&g.buf, "%s = %s;\n", ref, e)
		g.emitProbe(st.Name, g.c.NodeKind(g.curFn, st.Val), depth)
	case *ReturnStmt:
		if len(st.Vals) == 0 {
			// a bare return yields the named return locals (or nothing for void)
			g.emitNamedReturn(g.curFn)
			return nil
		}
		if len(st.Vals) == 1 {
			e, err := g.expr(st.Vals[0])
			if err != nil {
				return err
			}
			g.buf.WriteString("return (" + e + ");\n")
		} else {
			// multiple return values: sequence them left-to-right (a C aggregate
			// initializer's elements are otherwise unordered).
			ret, err := g.seqExprs(st.Vals, func(names []string) (string, error) {
				return fmt.Sprintf("(%s_ret){ %s }", g.c.CName(g.curFn), strings.Join(names, ", ")), nil
			})
			if err != nil {
				return err
			}
			g.buf.WriteString("return " + ret + ";\n")
		}
	case *BreakStmt:
		g.buf.WriteString("break;\n")
	case *ContinueStmt:
		g.buf.WriteString("continue;\n")
	case *MultiAssign:
		return g.multiAssign(st, depth)
	case *IfStmt:
		cond, err := g.expr(st.Cond)
		if err != nil {
			return err
		}
		g.buf.WriteString("if (" + cond + ") {\n")
		for _, t := range st.Then {
			if err := g.stmt(t, depth+1); err != nil {
				return err
			}
		}
		indentC(&g.buf, depth)
		if st.Else != nil {
			g.buf.WriteString("} else {\n")
			for _, e := range st.Else {
				if err := g.stmt(e, depth+1); err != nil {
					return err
				}
			}
			indentC(&g.buf, depth)
		}
		g.buf.WriteString("}\n")
	case *WhileStmt:
		cond, err := g.expr(st.Cond)
		if err != nil {
			return err
		}
		g.buf.WriteString("while (" + cond + ") {\n")
		for _, t := range st.Body {
			if err := g.stmt(t, depth+1); err != nil {
				return err
			}
		}
		indentC(&g.buf, depth)
		g.buf.WriteString("}\n")
	case *IndexAssign:
		x, err := g.expr(st.Target.X)
		if err != nil {
			return err
		}
		idx, err := g.expr(st.Target.Idx)
		if err != nil {
			return err
		}
		val, err := g.expr(st.Val)
		if err != nil {
			return err
		}
		val, err = g.promoteIntoGlobal(st.Target.X, st.Val, val)
		if err != nil {
			return err
		}
		if g.c.NodeKind(g.curFn, st.Target.X) == KMap {
			ik, sk := g.mapKeyArgs(st.Target.X, idx)
			vt := g.c.MapValCType(g.curFn, st.Target.X)
			fmt.Fprintf(&g.buf, "mfl_map_set(%s, %s, %s, &((%s[1]){%s})[0]);\n", x, ik, sk, vt, val)
		} else {
			fmt.Fprintf(&g.buf, "((%s*)(%s).data)[%s] = %s;\n", g.c.ElemCType(g.curFn, st.Target.X), x, g.boundsIdx(idx, x), val)
		}
	case *FieldAssign:
		x, err := g.expr(st.Target.X)
		if err != nil {
			return err
		}
		val, err := g.expr(st.Val)
		if err != nil {
			return err
		}
		val, err = g.promoteIntoGlobal(st.Target.X, st.Val, val)
		if err != nil {
			return err
		}
		fmt.Fprintf(&g.buf, "(%s).f_%s = %s;\n", x, st.Target.Name, val)
	case *SendStmt:
		ch, err := g.expr(st.Ch)
		if err != nil {
			return err
		}
		val, err := g.expr(st.Val)
		if err != nil {
			return err
		}
		ct := g.c.ElemCType(g.curFn, st.Ch)
		fmt.Fprintf(&g.buf, "mfl_chan_send(%s, &((%s[1]){%s})[0]);\n", ch, ct, val)
	case *SelectStmt:
		return g.selectStmt(st, depth)
	case *RangeStmt:
		return g.rangeStmt(st, depth)
	case *ArenaStmt:
		// install a fresh arena for the block's allocations, then free it in bulk
		// on exit and restore the enclosing arena.
		id := g.arenaID
		g.arenaID++
		fmt.Fprintf(&g.buf, "{ mfl_arena _sa%d = {0, 0, 1, 0}; mfl_arena* _sp%d = mfl_arena_cur; mfl_arena_cur = &_sa%d;\n", id, id, id)
		g.arenaStack = append(g.arenaStack, id)
		for _, b := range st.Body {
			if err := g.stmt(b, depth+1); err != nil {
				g.arenaStack = g.arenaStack[:len(g.arenaStack)-1]
				return err
			}
		}
		g.arenaStack = g.arenaStack[:len(g.arenaStack)-1]
		indentC(&g.buf, depth)
		fmt.Fprintf(&g.buf, "mfl_arena_cur = _sp%d; mfl_arena_free_scoped(&_sa%d); }\n", id, id)
	case *GoStmt:
		return g.goStmt(st)
	default:
		return fmt.Errorf("codegen: unknown statement %T", s)
	}
	return nil
}

// multiAssign emits `a, b := rhs`: destructure a multi-return call via its
// result struct, or evaluate parallel RHS expressions into temps first (so
// `a, b = b, a` works) and then assign.
// multiRetBuiltinC maps a multi-return builtin to its C function, result struct
// type, the struct field names (in return order), and whether it needs OpenSSL.
func multiRetBuiltinC(name string) (cfn, ctype string, fields []string, needsTLS, ok bool) {
	switch name {
	case "http_get":
		return "mfl_http_get", "mfl_http_result", []string{"status", "body", "err"}, true, true
	case "http_request":
		return "mfl_http_request", "mfl_http_result", []string{"status", "body", "err"}, true, true
	case "json_get":
		return "mfl_json_get", "mfl_json_result", []string{"value", "err"}, false, true
	case "exec":
		return "mfl_exec", "mfl_exec_result", []string{"code", "out", "err"}, false, true
	case "mmap_file":
		return "mfl_mmap_file", "mfl_mmap_result", []string{"ptr", "len"}, false, true
	case "stat":
		return "mfl_stat", "mfl_stat_result", []string{"kind", "size", "mtime"}, false, true
	case "sock_read":
		return "mfl_sock_read", "mfl_sock_read_result", []string{"data", "err"}, false, true
	case "dial_timeout":
		return "mfl_dial_timeout", "mfl_dial_timeout_result", []string{"fd", "err"}, false, true
	case "listen_on_err":
		return "mfl_listen_on_err", "mfl_listen_on_err_result", []string{"fd", "err"}, false, true
	case "udp_recvfrom":
		return "mfl_udp_recvfrom", "mfl_udp_result", []string{"data", "addr", "port"}, false, true
	case "rsa_generate":
		return "mfl_crypto_rsa_generate", "mfl_crypto_rsa_keypair", []string{"priv", "pub"}, false, true
	case "x509_pubkey":
		return "mfl_crypto_x509_pubkey_ne", "mfl_crypto_x509_pubkey", []string{"n", "e"}, false, true
	}
	return "", "", nil, false, false
}

// selectStmt compiles a select to a poll over its cases. Channel operands and
// send values are evaluated once up front (Go order); the loop tries each case
// in source order (receives via non-blocking tryrecv, sends are always ready on
// machin's unbounded channels) and takes the first ready one. With no ready case
// and no default, it polls (1ms). The chosen body runs OUTSIDE the poll loop, so
// break/continue/return inside a case affect the enclosing loop/function.
func (g *cgen) selectStmt(st *SelectStmt, depth int) error {
	g.usesSelect = true // record/replay gates the select (chosen case recorded + replayed)
	id := g.tmpID
	g.tmpID++
	g.buf.WriteString("{\n")
	for i := range st.Cases {
		sc := &st.Cases[i]
		indentC(&g.buf, depth+1)
		if sc.RecvCh != nil {
			ch, err := g.expr(sc.RecvCh)
			if err != nil {
				return err
			}
			et := g.c.ElemCType(g.curFn, sc.RecvCh)
			fmt.Fprintf(&g.buf, "mfl_chan* _sc%d_%d = %s; %s _sv%d_%d; int _sok%d_%d = 0;\n", id, i, ch, et, id, i, id, i)
		} else {
			ch, err := g.expr(sc.SendCh)
			if err != nil {
				return err
			}
			val, err := g.expr(sc.SendVal)
			if err != nil {
				return err
			}
			et := g.c.ElemCType(g.curFn, sc.SendCh)
			fmt.Fprintf(&g.buf, "mfl_chan* _sc%d_%d = %s; %s _sv%d_%d = %s;\n", id, i, ch, et, id, i, val)
		}
	}
	indentC(&g.buf, depth+1)
	fmt.Fprintf(&g.buf, "int _sel%d = -1;\n", id)
	// record/replay gating: on replay we do NOT poll — we pop the recorded case index
	// and force exactly that case with a BLOCKING op (recv2/send), which waits its turn
	// in the replayed schedule so the value & ordering match the recording byte-for-byte.
	// A recorded select is therefore faithful, not best-effort.
	indentC(&g.buf, depth+1)
	fmt.Fprintf(&g.buf, "if (mfl_rr_mode == 2) {\n")
	indentC(&g.buf, depth+2)
	fmt.Fprintf(&g.buf, "_sel%d = (int)mfl_rr_io_pop_i64();\n", id)
	for i := range st.Cases {
		sc := &st.Cases[i]
		indentC(&g.buf, depth+2)
		if sc.RecvCh != nil {
			fmt.Fprintf(&g.buf, "if (_sel%d == %d) { if (!(_sok%d_%d = mfl_chan_recv2(_sc%d_%d, &_sv%d_%d))) memset(&_sv%d_%d, 0, sizeof(_sv%d_%d)); }\n", id, i, id, i, id, i, id, i, id, i, id, i)
		} else {
			fmt.Fprintf(&g.buf, "if (_sel%d == %d) { mfl_chan_send(_sc%d_%d, &_sv%d_%d); }\n", id, i, id, i, id, i)
		}
	}
	indentC(&g.buf, depth+1)
	g.buf.WriteString("} else {\n")
	// deadlock detection: a select with no default that finds no ready case busy-polls
	// (tryrecv + sleep). That is a parked goroutine — count it (channel id -1 = "in a
	// select"), once, while it spins, so the quiescence watchdog can see an all-parked
	// program. A select with a default (or a send case) never spins, so it never parks.
	if !st.HasDefault {
		indentC(&g.buf, depth+2)
		fmt.Fprintf(&g.buf, "int _selpk%d = 0;\n", id)
	}
	// #740: while the poll loop runs, every case channel is being repeatedly
	// tryrecv'd/send'd — a chan_free on any of them under it would be a hang or a
	// crash. Bracket the loop with polln(+1)/(-1) so chan_free refuses; the abort
	// path (a failed library scope) must exit the count before it longjmps out.
	pollN := 0
	if len(st.Cases) > 0 {
		var pcs strings.Builder
		for i := range st.Cases {
			if i > 0 {
				pcs.WriteString(", ")
			}
			fmt.Fprintf(&pcs, "_sc%d_%d", id, i)
		}
		pollN = len(st.Cases)
		indentC(&g.buf, depth+2)
		fmt.Fprintf(&g.buf, "mfl_chan* _pcs%d[] = {%s};\n", id, pcs.String())
		indentC(&g.buf, depth+2)
		fmt.Fprintf(&g.buf, "mfl_chan_polln(_pcs%d, %d, 1);\n", id, pollN)
	}
	indentC(&g.buf, depth+2)
	g.buf.WriteString("for (;;) {\n")
	for i := range st.Cases {
		sc := &st.Cases[i]
		indentC(&g.buf, depth+3)
		if sc.RecvCh != nil {
			fmt.Fprintf(&g.buf, "if (mfl_chan_tryrecv2(_sc%d_%d, &_sv%d_%d, &_sok%d_%d)) { _sel%d = %d; break; }\n", id, i, id, i, id, i, id, i)
		} else {
			fmt.Fprintf(&g.buf, "{ mfl_chan_send(_sc%d_%d, &_sv%d_%d); _sel%d = %d; break; }\n", id, i, id, i, id, i)
		}
	}
	indentC(&g.buf, depth+3)
	if st.HasDefault {
		fmt.Fprintf(&g.buf, "{ _sel%d = %d; break; }\n", id, len(st.Cases))
	} else {
		giveUp := ""
		if g.library() { // a select polls, so it looks at its scope on each idle turn
			giveUp = "if (mfl_scope_broken()) { "
			if pollN > 0 {
				giveUp += fmt.Sprintf("mfl_chan_polln(_pcs%d, %d, -1); ", id, pollN)
			}
			giveUp += "mfl_dl_unblock(); mfl_scope_abort(); } "
		}
		fmt.Fprintf(&g.buf, "if (!_selpk%d) { _selpk%d = 1; mfl_dl_block(-1); } %smfl_sleep(1);\n", id, id, giveUp)
	}
	indentC(&g.buf, depth+2)
	g.buf.WriteString("}\n")
	if pollN > 0 {
		indentC(&g.buf, depth+2)
		fmt.Fprintf(&g.buf, "mfl_chan_polln(_pcs%d, %d, -1);\n", id, pollN)
	}
	if !st.HasDefault {
		indentC(&g.buf, depth+2)
		fmt.Fprintf(&g.buf, "if (_selpk%d) mfl_dl_unblock();\n", id)
	}
	// record the chosen case index so replay can force it (I/O queue, per goroutine).
	indentC(&g.buf, depth+2)
	fmt.Fprintf(&g.buf, "if (mfl_rr_mode == 1) mfl_rr_io_log_i64(_sel%d);\n", id)
	indentC(&g.buf, depth+1)
	g.buf.WriteString("}\n")
	for i := range st.Cases {
		sc := &st.Cases[i]
		indentC(&g.buf, depth+1)
		fmt.Fprintf(&g.buf, "if (_sel%d == %d) {\n", id, i)
		if sc.RecvCh != nil && sc.Name != "" && sc.Name != "_" {
			indentC(&g.buf, depth+2)
			fmt.Fprintf(&g.buf, "%s = _sv%d_%d;\n", g.varRef(sc.Name), id, i)
		}
		if sc.RecvCh != nil && sc.OkName != "" && sc.OkName != "_" {
			indentC(&g.buf, depth+2)
			fmt.Fprintf(&g.buf, "%s = _sok%d_%d;\n", g.varRef(sc.OkName), id, i)
		}
		for _, s := range sc.Body {
			if err := g.stmt(s, depth+2); err != nil {
				return err
			}
		}
		indentC(&g.buf, depth+1)
		g.buf.WriteString("}\n")
	}
	if st.HasDefault {
		indentC(&g.buf, depth+1)
		fmt.Fprintf(&g.buf, "if (_sel%d == %d) {\n", id, len(st.Cases))
		for _, s := range st.Default {
			if err := g.stmt(s, depth+2); err != nil {
				return err
			}
		}
		indentC(&g.buf, depth+1)
		g.buf.WriteString("}\n")
	}
	indentC(&g.buf, depth)
	g.buf.WriteString("}\n")
	return nil
}

func (g *cgen) multiAssign(st *MultiAssign, depth int) error {
	assign := func(name, val string) error {
		if name == "_" {
			return nil
		}
		ref := g.varRef(name)
		if ref == "mfl_g_"+name {
			// storing into package-global storage: keep arena-backed payload
			// alive past the assigning goroutine/arena block (#648)
			var err error
			val, err = g.promoteGlobal(g.c.typeStringSlot(g.c.globalSlot[name]), val)
			if err != nil {
				return err
			}
		}
		indentC(&g.buf, depth+1)
		fmt.Fprintf(&g.buf, "%s = %s;\n", ref, val)
		return nil
	}

	if len(st.Rhs) == 1 {
		// comma-ok receive: v, ok := <-ch  (ok is false when closed and drained)
		if recv, isRecv := st.Rhs[0].(*Recv); isRecv {
			ch, err := g.expr(recv.Ch)
			if err != nil {
				return err
			}
			et := g.c.ElemCType(g.curFn, recv.Ch)
			id := g.tmpID
			g.tmpID++
			g.buf.WriteString("{\n")
			indentC(&g.buf, depth+1)
			fmt.Fprintf(&g.buf, "%s _rv%d; int _rok%d = mfl_chan_recv2(%s, &_rv%d);\n", et, id, id, ch, id)
			indentC(&g.buf, depth+1)
			fmt.Fprintf(&g.buf, "if (!_rok%d) memset(&_rv%d, 0, sizeof(_rv%d));\n", id, id, id)
			if err := assign(st.Names[0], fmt.Sprintf("_rv%d", id)); err != nil {
				return err
			}
			if err := assign(st.Names[1], fmt.Sprintf("_rok%d", id)); err != nil {
				return err
			}
			indentC(&g.buf, depth)
			g.buf.WriteString("}\n")
			return nil
		}
		// multi-return builtin (the `v, err :=` idiom): emit the result struct
		// and destructure its fields across the assigned names.
		if call, isCall := st.Rhs[0].(*Call); isCall {
			if cfn, ctype, fields, needsTLS, ok := multiRetBuiltinC(call.Callee); ok {
				if needsTLS {
					g.usesTLS = true
				}
				if strings.HasPrefix(cfn, "mfl_crypto_") {
					g.usesCrypto = true
				}
				// a socket program may use nothing else: wasm/windows emit the
				// net runtime only on demand
				switch call.Callee {
				case "sock_read", "dial_timeout", "listen_on_err", "udp_recvfrom":
					g.usesNet = true
				}
				args := make([]string, len(call.Args))
				for i, a := range call.Args {
					e, err := g.expr(a)
					if err != nil {
						return err
					}
					args[i] = e
				}
				id := g.tmpID
				g.tmpID++
				g.buf.WriteString("{\n")
				indentC(&g.buf, depth+1)
				fmt.Fprintf(&g.buf, "%s _t%d = %s(%s);\n", ctype, id, cfn, strings.Join(args, ", "))
				for i, name := range st.Names {
					if err := assign(name, fmt.Sprintf("_t%d.%s", id, fields[i])); err != nil {
						return err
					}
				}
				indentC(&g.buf, depth)
				g.buf.WriteString("}\n")
				return nil
			}
		}
		call, isCall := st.Rhs[0].(*Call)
		if isCall && g.c.CalleeInst(g.curFn, call) != "" && g.c.RetArity(g.c.CalleeInst(g.curFn, call)) >= 2 {
			args := make([]string, len(call.Args))
			for i, a := range call.Args {
				e, err := g.expr(a)
				if err != nil {
					return err
				}
				args[i] = e
			}
			id := g.tmpID
			g.tmpID++
			cn := g.c.CalleeCName(g.curFn, call)
			g.buf.WriteString("{\n")
			indentC(&g.buf, depth+1)
			fmt.Fprintf(&g.buf, "%s_ret _t%d = %s(%s);\n", cn, id, cn, strings.Join(args, ", "))
			for i, name := range st.Names {
				if err := assign(name, fmt.Sprintf("_t%d.r%d", id, i)); err != nil {
					return err
				}
			}
			indentC(&g.buf, depth)
			g.buf.WriteString("}\n")
			return nil
		}
		// single value to a single name
		e, err := g.expr(st.Rhs[0])
		if err != nil {
			return err
		}
		ref := g.varRef(st.Names[0])
		if ref == "mfl_g_"+st.Names[0] {
			var perr error
			e, perr = g.promoteGlobal(g.c.typeStringSlot(g.c.globalSlot[st.Names[0]]), e)
			if perr != nil {
				return perr
			}
		}
		fmt.Fprintf(&g.buf, "%s = %s;\n", ref, e)
		return nil
	}

	// parallel assignment: evaluate all RHS into temps, then assign
	id := g.tmpID
	g.tmpID++
	g.buf.WriteString("{\n")
	for i, e := range st.Rhs {
		ce, err := g.expr(e)
		if err != nil {
			return err
		}
		indentC(&g.buf, depth+1)
		fmt.Fprintf(&g.buf, "%s _t%d_%d = %s;\n", g.c.NodeCType(g.curFn, e), id, i, ce)
	}
	for i, name := range st.Names {
		if err := assign(name, fmt.Sprintf("_t%d_%d", id, i)); err != nil {
			return err
		}
	}
	indentC(&g.buf, depth)
	g.buf.WriteString("}\n")
	return nil
}

// rangeStmt desugars `for k, v := range x` to a C loop over a slice, map, or
// string. The loop variables are ordinary function locals (declared at the top
// of the function); here they are assigned each iteration.
func (g *cgen) rangeStmt(st *RangeStmt, depth int) error {
	id := g.rangeID
	g.rangeID++
	x, err := g.expr(st.X)
	if err != nil {
		return err
	}
	hasKey := st.Key != "" && st.Key != "_"
	hasVal := st.Val != "" && st.Val != "_"

	emitBody := func() error {
		for _, s := range st.Body {
			if err := g.stmt(s, depth+2); err != nil {
				return err
			}
		}
		return nil
	}

	g.buf.WriteString("{\n")
	switch g.c.NodeKind(g.curFn, st.X) {
	case KSlice:
		ect := g.c.ElemCType(g.curFn, st.X)
		indentC(&g.buf, depth+1)
		fmt.Fprintf(&g.buf, "mfl_slice _r%d = %s;\n", id, x)
		indentC(&g.buf, depth+1)
		fmt.Fprintf(&g.buf, "for (int64_t _i%d = 0; _i%d < _r%d.len; _i%d++) {\n", id, id, id, id)
		if hasKey {
			indentC(&g.buf, depth+2)
			fmt.Fprintf(&g.buf, "%s = _i%d;\n", g.varRef(st.Key), id)
		}
		if hasVal {
			indentC(&g.buf, depth+2)
			fmt.Fprintf(&g.buf, "%s = ((%s*)_r%d.data)[_i%d];\n", g.varRef(st.Val), ect, id, id)
		}
	case KString:
		indentC(&g.buf, depth+1)
		fmt.Fprintf(&g.buf, "const char* _s%d = %s;\n", id, x)
		indentC(&g.buf, depth+1)
		fmt.Fprintf(&g.buf, "for (int64_t _i%d = 0; _s%d[_i%d]; _i%d++) {\n", id, id, id, id)
		if hasKey {
			indentC(&g.buf, depth+2)
			fmt.Fprintf(&g.buf, "%s = _i%d;\n", g.varRef(st.Key), id)
		}
		if hasVal {
			indentC(&g.buf, depth+2)
			fmt.Fprintf(&g.buf, "%s = mfl_charat(_s%d, _i%d);\n", g.varRef(st.Val), id, id)
		}
	case KMap:
		kct, vct := g.c.MapKeyCType(g.curFn, st.X), g.c.MapValCType(g.curFn, st.X)
		ik, sk := "_k"+fmt.Sprint(id), "NULL"
		if g.c.MapKeyKind(g.curFn, st.X) == KString {
			ik, sk = "0", "_k"+fmt.Sprint(id)
		}
		indentC(&g.buf, depth+1)
		fmt.Fprintf(&g.buf, "mfl_map* _m%d = %s;\n", id, x)
		indentC(&g.buf, depth+1)
		fmt.Fprintf(&g.buf, "mfl_slice _ks%d = mfl_map_keys(_m%d);\n", id, id)
		indentC(&g.buf, depth+1)
		fmt.Fprintf(&g.buf, "for (int64_t _i%d = 0; _i%d < _ks%d.len; _i%d++) {\n", id, id, id, id)
		indentC(&g.buf, depth+2)
		fmt.Fprintf(&g.buf, "%s _k%d = ((%s*)_ks%d.data)[_i%d];\n", kct, id, kct, id, id)
		if hasKey {
			indentC(&g.buf, depth+2)
			fmt.Fprintf(&g.buf, "%s = _k%d;\n", g.varRef(st.Key), id)
		}
		if hasVal {
			indentC(&g.buf, depth+2)
			fmt.Fprintf(&g.buf, "%s _v%d; mfl_map_get(_m%d, %s, %s, &_v%d); %s = _v%d;\n", vct, id, id, ik, sk, id, g.varRef(st.Val), id)
		}
	case KChan:
		ect := g.c.ElemCType(g.curFn, st.X)
		indentC(&g.buf, depth+1)
		fmt.Fprintf(&g.buf, "mfl_chan* _ch%d = %s;\n", id, x)
		indentC(&g.buf, depth+1)
		// receive into the loop variable each iteration; stop when the channel is
		// closed and drained (mfl_chan_recv2 returns 0).
		if hasKey {
			fmt.Fprintf(&g.buf, "while (mfl_chan_recv2(_ch%d, &%s)) {\n", id, g.varRef(st.Key))
		} else {
			fmt.Fprintf(&g.buf, "%s _cd%d; while (mfl_chan_recv2(_ch%d, &_cd%d)) {\n", ect, id, id, id)
		}
	default:
		return fmt.Errorf("codegen: cannot range over %s", g.c.NodeKind(g.curFn, st.X))
	}
	if err := emitBody(); err != nil {
		return err
	}
	indentC(&g.buf, depth+1)
	g.buf.WriteString("}\n")
	indentC(&g.buf, depth)
	g.buf.WriteString("}\n")
	return nil
}

// goStmt spawns a pthread. For each go-call site it emits a per-site arg struct
// and trampoline, then a detached pthread_create at the call site.
//
// #310: the spawned goroutine gets its own fresh arena (mfl_arena_cur = &_a
// below), reclaimed independently of the spawning goroutine's. An argument
// holding a pointer into the SPAWNING goroutine's arena -- a string, or a
// struct containing one -- dangles once that arena is freed, which can
// happen before or during the new goroutine's run (e.g. a machweb handler
// that does `go background_work(ag, conv)` then returns: the response is
// sent and the request arena reclaimed while background_work may still be
// starting up). This is exactly what channel sends already protect against
// (mfl_chan_freeze/thaw for strings, a JSON round-trip for slices/maps) --
// reused here for `go` call arguments. Scalars need neither: they are not
// heap-allocated (SPEC.md 12).
func (g *cgen) goStmt(st *GoStmt) error {
	id := g.goID
	g.goID++
	inst := g.c.CalleeInst(g.curFn, st.Call)
	cname := g.c.CName(inst)
	n := len(st.Call.Args)

	// Classify each argument up front: JSON round-trip (contains a slice/map),
	// string-offset freeze/thaw (a string, or a struct of strings only), or
	// neither (a scalar, passed through unchanged). Iterate by index (not a
	// map) so the emitted C is deterministic across compiler runs.
	type jsonArg struct{ ser, des string }
	jsonArgs := make(map[int]jsonArg)
	var strOffs []string
	for i, a := range st.Call.Args {
		// A frozen (freeze()) argument's payload already lives in the main
		// arena — immortal — so the arg struct can carry the value itself and
		// every worker shares one copy (issue #873). No JSON round-trip, no
		// string freeze/thaw: there is nothing arena-bound left to protect.
		if g.c.FrozenGoArg(st, i) {
			continue
		}
		argType := g.c.TypeString(g.curFn, a)
		if g.chanNeedsJSON(argType) {
			ser, err := g.jsonSerializer(argType)
			if err != nil {
				return err
			}
			des, err := g.jsonParser(argType)
			if err != nil {
				return err
			}
			jsonArgs[i] = jsonArg{ser, des}
			continue
		}
		strOffs = append(strOffs, g.chanStrOffsets(argType, fmt.Sprintf("offsetof(struct mfl_go_%d, a%d) + ", id, i))...)
	}

	// #314: an argument that is a closure LITERAL (a *MakeClosure with
	// captures) needs one more level of the same protection. Since #376 the
	// env struct and each captured variable's box are plain malloc (stable
	// across the arena boundary), but the DATA a box holds still lives in the
	// spawning goroutine's arena: a captured string's bytes, a captured
	// struct's string fields, a captured slice/map's backing. Freeze/thaw
	// those through the env->box indirection, per capture. After the go
	// statement the spawner must not keep mutating a captured variable (the
	// same ownership-moves rule as a channel send); a closure passed as a
	// plain VARIABLE has an unknowable env layout at this call site and keeps
	// the documented shared-value caveat (SPEC.md 12).
	type capStrOp struct {
		ci   int
		offs []string
	}
	type capJSONOp struct {
		ci       int
		ser, des string
	}
	type closureOps struct {
		env  string
		strs []capStrOp
		js   []capJSONOp
	}
	closArgs := make(map[int]closureOps)
	for i, a := range st.Call.Args {
		mc, ok := a.(*MakeClosure)
		if !ok || len(mc.Captures) == 0 {
			continue
		}
		ops := closureOps{env: g.c.ClosureCName(g.curFn, mc) + "_env"}
		for ci, cap := range mc.Captures {
			// A frozen capture's data was promoted to the main arena already;
			// skip its freeze/thaw like a frozen plain argument (#873).
			if g.c.FrozenGoCapture(st, i, ci) {
				continue
			}
			capType := g.c.VarTypeString(g.curFn, cap)
			if g.chanNeedsJSON(capType) {
				ser, err := g.jsonSerializer(capType)
				if err != nil {
					return err
				}
				des, err := g.jsonParser(capType)
				if err != nil {
					return err
				}
				ops.js = append(ops.js, capJSONOp{ci, ser, des})
				continue
			}
			if offs := g.chanStrOffsets(capType, ""); len(offs) > 0 {
				ops.strs = append(ops.strs, capStrOp{ci, offs})
			}
		}
		if len(ops.strs) > 0 || len(ops.js) > 0 {
			closArgs[i] = ops
		}
	}

	// arg struct + trampoline (a leading dummy field avoids an empty struct).
	// A JSON-mode argument gets an extra _jN field carrying the malloc'd JSON
	// blob across the arena boundary; its real aN field is populated inside
	// the trampoline, once mfl_arena_cur is the NEW goroutine's arena.
	fmt.Fprintf(&g.tramp, "struct mfl_go_%d { char _; char* _ppath; int _cidx;", id)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&g.tramp, " %s a%d;", g.c.ParamCType(inst, i), i)
		if _, ok := jsonArgs[i]; ok {
			fmt.Fprintf(&g.tramp, " char* _j%d;", i)
		}
		if ops, ok := closArgs[i]; ok {
			for _, j := range ops.js {
				fmt.Fprintf(&g.tramp, " char* _cb%d_%d;", i, j.ci)
			}
		}
	}
	if g.library() {
		g.tramp.WriteString(" mfl_scope* _scope;")
	}
	g.tramp.WriteString(" };\n")
	// In a library the call runs in its own function, below mfl_go_guard: the
	// frame that calls _setjmp must not own the arena the call changes.
	var callArgs []string
	for i := 0; i < n; i++ {
		callArgs = append(callArgs, fmt.Sprintf("s->a%d", i))
	}
	if g.library() {
		fmt.Fprintf(&g.tramp, "static void mfl_go_body_%d(void* p) { struct mfl_go_%d* s = (struct mfl_go_%d*)p; %s(%s); }\n",
			id, id, id, cname, strings.Join(callArgs, ", "))
	}
	fmt.Fprintf(&g.tramp, "static void* mfl_go_run_%d(void* p) { mfl_arena _a = {0}; mfl_arena_cur = &_a; struct mfl_go_%d* s = (struct mfl_go_%d*)p; mfl_gid_path = mfl_path_child(s->_ppath, s->_cidx); mfl_spawn_ctr = 0; free(s->_ppath);\n",
		id, id, id)
	if g.library() { // before the arguments are decoded: that parses numbers
		g.tramp.WriteString("    mfl_enter_c_locale(); /* the thread ends with the goroutine */\n")
	}
	for i := 0; i < n; i++ {
		if j, ok := jsonArgs[i]; ok {
			fmt.Fprintf(&g.tramp, "    { const char* _p = s->_j%d; s->a%d = %s(&_p); } free(s->_j%d);\n", i, i, j.des, i)
		}
	}
	if len(strOffs) > 0 {
		fmt.Fprintf(&g.tramp, "    mfl_thaw_strs(%d, (int[]){%s}, s);\n", len(strOffs), strings.Join(strOffs, ", "))
	}
	for i := 0; i < n; i++ {
		ops, ok := closArgs[i]
		if !ok {
			continue
		}
		fmt.Fprintf(&g.tramp, "    { %s* _ce = (%s*)s->a%d.env;\n", ops.env, ops.env, i)
		for _, so := range ops.strs {
			fmt.Fprintf(&g.tramp, "      mfl_thaw_strs(%d, (int[]){%s}, _ce->f%d);\n", len(so.offs), strings.Join(so.offs, ", "), so.ci)
		}
		for _, j := range ops.js {
			fmt.Fprintf(&g.tramp, "      { const char* _p = s->_cb%d_%d; *_ce->f%d = %s(&_p); } free(s->_cb%d_%d);\n", i, j.ci, j.ci, j.des, i, j.ci)
		}
		g.tramp.WriteString("    }\n")
	}
	if g.library() {
		fmt.Fprintf(&g.tramp, "    mfl_scope_cur = s->_scope; mfl_go_guard(mfl_go_body_%d, s); mfl_scope_release(mfl_scope_cur); mfl_scope_cur = NULL;\n", id)
		g.tramp.WriteString("    free(s); mfl_arena_free(&_a); mfl_dl_finish(); return NULL; }\n")
	} else {
		g.tramp.WriteString("    " + cname + "(" + strings.Join(callArgs, ", ") + "); free(s); mfl_arena_free(&_a); mfl_dl_finish(); return NULL; }\n")
	}

	// call site: populate every field from the SPAWNING goroutine's (current)
	// arena, then freeze it against that arena being freed before the new
	// goroutine gets a chance to thaw it back out.
	g.buf.WriteString("{\n")
	g.buf.WriteString("        mfl_dl_spawn(); /* count the goroutine live from its spawn site (deadlock detector) */\n")
	fmt.Fprintf(&g.buf, "        struct mfl_go_%d* s = malloc(sizeof(*s));\n", id)
	// record/replay: assign a stable parent-relative goroutine path in the
	// SPAWNING goroutine's program order (not in the new thread, whose start
	// races), so a goroutine's id is identical across record and replay even under
	// concurrent nested spawns. The child gets (parent path, its spawn index).
	g.buf.WriteString("        s->_cidx = ++mfl_spawn_ctr; s->_ppath = strdup(mfl_gid_path ? mfl_gid_path : \"0\");\n")
	for i, a := range st.Call.Args {
		e, err := g.expr(a)
		if err != nil {
			return err
		}
		if j, ok := jsonArgs[i]; ok {
			fmt.Fprintf(&g.buf, "        { char* _j = %s(%s); size_t _n = strlen(_j); s->_j%d = malloc(_n + 1); memcpy(s->_j%d, _j, _n + 1); }\n", j.ser, e, i, i)
		} else {
			fmt.Fprintf(&g.buf, "        s->a%d = (%s);\n", i, e)
		}
	}
	if len(strOffs) > 0 {
		fmt.Fprintf(&g.buf, "        mfl_freeze_strs(%d, (int[]){%s}, s);\n", len(strOffs), strings.Join(strOffs, ", "))
	}
	for i := 0; i < n; i++ {
		ops, ok := closArgs[i]
		if !ok {
			continue
		}
		fmt.Fprintf(&g.buf, "        { %s* _ce = (%s*)s->a%d.env;\n", ops.env, ops.env, i)
		// #883: a captured variable's box is shared by every closure made in a
		// loop; freeze/thaw through it would race between spawns. Give THIS
		// spawn a private box before freezing.
		for _, so := range ops.strs {
			fmt.Fprintf(&g.buf, "          { __typeof__(_ce->f%d) _nb = malloc(sizeof(*_nb)); *_nb = *_ce->f%d; _ce->f%d = _nb; }\n", so.ci, so.ci, so.ci)
		}
		for _, j := range ops.js {
			fmt.Fprintf(&g.buf, "          { __typeof__(_ce->f%d) _nb = malloc(sizeof(*_nb)); *_nb = *_ce->f%d; _ce->f%d = _nb; }\n", j.ci, j.ci, j.ci)
		}
		for _, so := range ops.strs {
			fmt.Fprintf(&g.buf, "          mfl_freeze_strs(%d, (int[]){%s}, _ce->f%d);\n", len(so.offs), strings.Join(so.offs, ", "), so.ci)
		}
		for _, j := range ops.js {
			fmt.Fprintf(&g.buf, "          { char* _j = %s(*_ce->f%d); size_t _n = strlen(_j); s->_cb%d_%d = malloc(_n + 1); memcpy(s->_cb%d_%d, _j, _n + 1); }\n", j.ser, j.ci, i, j.ci, i, j.ci)
		}
		g.buf.WriteString("        }\n")
	}
	if g.library() {
		g.buf.WriteString("        s->_scope = mfl_scope_retain(mfl_scope_cur);\n")
	}
	// CHECK THE SPAWN. Ignoring pthread_create's result means that when the
	// system is out of threads (EAGAIN — a real possibility under a loaded CI
	// box or a low RLIMIT_NPROC) the goroutine silently never runs, and the
	// program waits forever for work nobody is doing. Worse, `t` is then
	// uninitialized and detaching it is undefined behaviour. Failing loudly
	// turns an unreproducible hang into one line naming the cause.
	fmt.Fprintf(&g.buf, "        pthread_t t;\n")
	fmt.Fprintf(&g.buf, "        if (pthread_create(&t, NULL, mfl_go_run_%d, s) != 0) {\n", id)
	if g.library() { // the host must survive this too
		g.buf.WriteString("            mfl_scope_release(s->_scope); free(s->_ppath); free(s); mfl_panic(\"go: could not create a thread\");\n")
	} else {
		g.buf.WriteString("            perror(\"go: pthread_create\"); exit(1);\n")
	}
	g.buf.WriteString("        }\n")
	g.buf.WriteString("        pthread_detach(t);\n")
	g.buf.WriteString("    }\n")
	return nil
}

// printCall emits one print per argument, with single-space separators, so no
// runtime variadic machinery is needed.
func (g *cgen) printCall(call *Call, depth int) error {
	// eprint/eprintln (#662) are print/println on stderr: same formatting, written
	// with fputs/fprintf on the process's stderr stream — never a re-open of
	// /dev/stderr, which truncates a redirected log. The agent-first contract
	// (JSON out, progress on the error stream) needs this.
	out := "stdout"
	if call.Callee == "eprint" || call.Callee == "eprintln" {
		out = "stderr"
	}
	// gate the whole print statement so concurrent output interleaving is
	// captured + replayed (a no-op unless recording/replaying).
	g.buf.WriteString("mfl_rr_print_begin();\n")
	indentC(&g.buf, depth)
	for i, a := range call.Args {
		if i > 0 {
			fmt.Fprintf(&g.buf, "fputs(\" \", %s); ", out)
		}
		e, err := g.expr(a)
		if err != nil {
			return err
		}
		switch g.c.NodeKind(g.curFn, a) {
		case KInt:
			fmt.Fprintf(&g.buf, "fprintf(%s, \"%%lld\", (long long)(%s));", out, e)
		case KFloat:
			fmt.Fprintf(&g.buf, "fprintf(%s, \"%%g\", (double)(%s));", out, e)
		case KBool:
			fmt.Fprintf(&g.buf, "fputs((%s) ? \"true\" : \"false\", %s);", e, out)
		case KString:
			fmt.Fprintf(&g.buf, "{ const char* _s = (%s); fputs(_s ? _s : \"\", %s); }", e, out)
		case KBytes:
			fmt.Fprintf(&g.buf, "fputs(mfl_bytes_hex(%s), %s);", e, out) // print bytes as hex
		case KSlice, KStruct, KChan, KMap:
			return fmt.Errorf("cannot print a %s value", g.c.NodeKind(g.curFn, a))
		default:
			fmt.Fprintf(&g.buf, "fprintf(%s, \"%%lld\", (long long)(%s));", out, e)
		}
		g.buf.WriteByte('\n')
		if i < len(call.Args)-1 {
			indentC(&g.buf, depth)
		}
	}
	if len(call.Args) == 0 {
		// keep alignment for a bare println()
	}
	indentC(&g.buf, depth)
	if call.Callee == "println" || call.Callee == "eprintln" {
		fmt.Fprintf(&g.buf, "fputs(\"\\n\", %s);\n", out)
	} else {
		fmt.Fprintf(&g.buf, "fflush(%s);\n", out)
	}
	indentC(&g.buf, depth)
	g.buf.WriteString("mfl_rr_print_end();\n")
	return nil
}

func (g *cgen) expr(e Expr) (string, error) {
	switch ex := e.(type) {
	case *IntLit:
		// Emit with the LL suffix: a bare literal like 86400000 is a C `int`, so
		// `30 * 86400000` overflows in 32-bit before widening to int64_t (a machin
		// int is 64-bit, so the C constant must be too).
		return strconv.FormatInt(ex.Val, 10) + "LL", nil
	case *FloatLit:
		s := strconv.FormatFloat(ex.Val, 'g', -1, 64)
		if !strings.ContainsAny(s, ".eE") {
			s += ".0"
		}
		return s, nil
	case *StringLit:
		return cStringLit(ex.Val), nil
	case *BoolLit:
		if ex.Val {
			return "1", nil
		}
		return "0", nil
	case *NilLit:
		return "0", nil
	case *Ident:
		return g.varRef(ex.Name), nil
	case *Unary:
		x, err := g.expr(ex.X)
		if err != nil {
			return "", err
		}
		op := ex.Op
		if op == "^" { // MFL bitwise complement -> C's ~
			op = "~"
		}
		return "(" + op + x + ")", nil
	case *Binary:
		return g.binary(ex)
	case *Call:
		return g.call(ex)
	case *SliceLit:
		return g.sliceLit(ex)
	case *Index:
		x, err := g.expr(ex.X)
		if err != nil {
			return "", err
		}
		idx, err := g.expr(ex.Idx)
		if err != nil {
			return "", err
		}
		if g.c.NodeKind(g.curFn, ex.X) == KMap {
			ik, sk := g.mapKeyArgs(ex.X, idx)
			// a missing string value zero-fills to NULL; surface it as ""
			tail := "_g;"
			if g.c.NodeKind(g.curFn, ex) == KString {
				tail = "_g ? _g : \"\";"
			}
			return fmt.Sprintf("({ %s _g; mfl_map_get(%s, %s, %s, &_g); %s })", g.c.NodeCType(g.curFn, ex), x, ik, sk, tail), nil
		}
		return fmt.Sprintf("((%s*)(%s).data)[%s]", g.c.ElemCType(g.curFn, ex.X), x, g.boundsIdx(idx, x)), nil
	case *SliceExpr:
		x, err := g.expr(ex.X)
		if err != nil {
			return "", err
		}
		id := g.tmpID
		g.tmpID++
		lo := "0"
		if ex.Lo != nil {
			lo, err = g.expr(ex.Lo)
			if err != nil {
				return "", err
			}
		}
		// the result keeps the base's type (#814): a string slices exactly like
		// substr(s, lo, hi) — fresh NUL-terminated copy, bounds clamped — and
		// bytes like bytes_sub; only a slice goes through mfl_subslice (fresh
		// copy, bounds panic). The typechecker rejects every other base kind.
		switch g.c.NodeKind(g.curFn, ex.X) {
		case KString:
			hi := fmt.Sprintf("mfl_strlen_cached(_ss%d)", id)
			if ex.Hi != nil {
				hi, err = g.expr(ex.Hi)
				if err != nil {
					return "", err
				}
			}
			return fmt.Sprintf("({ const char* _ss%d = %s; mfl_substr(_ss%d, %s, %s); })", id, x, id, lo, hi), nil
		case KBytes:
			hi := fmt.Sprintf("_bb%d.len", id)
			if ex.Hi != nil {
				hi, err = g.expr(ex.Hi)
				if err != nil {
					return "", err
				}
			}
			return fmt.Sprintf("({ mfl_bytes _bb%d = %s; mfl_bytes_sub(_bb%d, %s, %s); })", id, x, id, lo, hi), nil
		}
		hi := fmt.Sprintf("_sl%d.len", id)
		if ex.Hi != nil {
			hi, err = g.expr(ex.Hi)
			if err != nil {
				return "", err
			}
		}
		ct := g.c.ElemCType(g.curFn, ex.X)
		return fmt.Sprintf("({ mfl_slice _sl%d = %s; mfl_subslice(_sl%d, %s, %s, sizeof(%s)); })", id, x, id, lo, hi, ct), nil
	case *StructLit:
		return g.structLit(ex)
	case *FieldAccess:
		x, err := g.expr(ex.X)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("(%s).f_%s", x, ex.Name), nil
	case *MakeClosure:
		name := g.c.ClosureCName(g.curFn, ex)
		if len(ex.Captures) == 0 {
			return fmt.Sprintf("(mfl_closure){ (void*)%s, NULL }", name), nil
		}
		id := g.tmpID
		g.tmpID++
		var b strings.Builder
		// malloc, not mfl_alloc: the env must outlive the arena of whichever
		// goroutine constructs this closure (e.g. a `go f(func(){...})` call
		// captures/allocates in the spawner, which may return and free its
		// arena before the spawned goroutine invokes the closure) (#314).
		fmt.Fprintf(&b, "({ %s_env* _e%d = malloc(sizeof(%s_env));", name, id, name)
		for i, cap := range ex.Captures {
			fmt.Fprintf(&b, " _e%d->f%d = v_%s;", id, i, cap)
		}
		fmt.Fprintf(&b, " (mfl_closure){ (void*)%s, _e%d }; })", name, id)
		return b.String(), nil
	case *CallValue:
		clos, err := g.expr(ex.Fn)
		if err != nil {
			return "", err
		}
		args := make([]string, len(ex.Args))
		for i, a := range ex.Args {
			e, err := g.expr(a)
			if err != nil {
				return "", err
			}
			args[i] = e
		}
		params, ret := g.c.NodeFuncSig(g.curFn, ex.Fn)
		return g.closureCall(clos, params, ret, args), nil
	case *MakeSlice:
		length, err := g.expr(ex.Len)
		if err != nil {
			return "", err
		}
		capacity := length
		if ex.Cap != nil {
			if capacity, err = g.expr(ex.Cap); err != nil {
				return "", err
			}
		}
		ct := g.c.ElemCType(g.curFn, ex)
		return fmt.Sprintf("mfl_make_slice(%s, %s, sizeof(%s))", length, capacity, ct), nil
	case *MakeChan:
		ect := g.c.ElemCType(g.curFn, ex)
		et := g.c.ElemTypeString(g.curFn, ex)
		// elements with a slice or map are deep-copied via JSON round-trip; plain
		// strings via the fast offset path; scalars need nothing.
		if g.chanNeedsJSON(et) {
			ser, des, err := g.chanJSONFns(et)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("mfl_make_chan(sizeof(%s), %s, %s, 0)", ect, ser, des), nil
		}
		offs := g.chanStrOffsets(et, "")
		if len(offs) == 0 {
			return fmt.Sprintf("mfl_make_chan(sizeof(%s), 0, 0, 0)", ect), nil
		}
		casted := make([]string, len(offs))
		for i, o := range offs {
			casted[i] = "(int)(" + o + ")"
		}
		return fmt.Sprintf("mfl_make_chan(sizeof(%s), 0, 0, %d, %s)", ect, len(offs), strings.Join(casted, ", ")), nil
	case *MakeMap:
		keyIsStr := 0
		if g.c.MapKeyKind(g.curFn, ex) == KString {
			keyIsStr = 1
		}
		return fmt.Sprintf("mfl_make_map(%d, sizeof(%s))", keyIsStr, g.c.MapValCType(g.curFn, ex)), nil
	case *Recv:
		ch, err := g.expr(ex.Ch)
		if err != nil {
			return "", err
		}
		// statement-expression yields the received value (gcc/clang)
		return fmt.Sprintf("({ %s _r; mfl_chan_recv(%s, &_r); _r; })", g.c.NodeCType(g.curFn, ex), ch), nil
	}
	return "", fmt.Errorf("codegen: unknown expression %T", e)
}

// exprHasSideEffect reports whether evaluating e could have an observable side
// effect (or observe one) — i.e. it contains a call or a channel receive. Used
// to decide when operand evaluation order is significant.
func exprHasSideEffect(e Expr) bool {
	switch x := e.(type) {
	case *Call, *CallValue, *Recv:
		return true
	case *Unary:
		return exprHasSideEffect(x.X)
	case *Binary:
		return exprHasSideEffect(x.L) || exprHasSideEffect(x.R)
	case *Index:
		return exprHasSideEffect(x.X) || exprHasSideEffect(x.Idx)
	case *SliceExpr:
		return exprHasSideEffect(x.X) || (x.Lo != nil && exprHasSideEffect(x.Lo)) || (x.Hi != nil && exprHasSideEffect(x.Hi))
	case *FieldAccess:
		return exprHasSideEffect(x.X)
	case *SliceLit:
		for _, el := range x.Elems {
			if exprHasSideEffect(el) {
				return true
			}
		}
	case *StructLit:
		for _, v := range x.Vals {
			if exprHasSideEffect(v) {
				return true
			}
		}
	}
	return false
}

// seqExprs evaluates exprs in source order and passes their C strings to build.
// C leaves operand/argument evaluation order unspecified, but Go (and MFL) fixes
// it left-to-right; so when any sub-expression has a side effect and there is
// more than one, the values are hoisted into temporaries inside a GNU statement-
// expression (whose declarations are sequenced) before being combined.
func (g *cgen) seqExprs(exprs []Expr, build func([]string) (string, error)) (string, error) {
	strs := make([]string, len(exprs))
	impure := false
	for i, e := range exprs {
		s, err := g.expr(e)
		if err != nil {
			return "", err
		}
		strs[i] = s
		if exprHasSideEffect(e) {
			impure = true
		}
	}
	if !impure || len(exprs) < 2 {
		return build(strs)
	}
	id := g.tmpID
	g.tmpID++
	var decls strings.Builder
	names := make([]string, len(exprs))
	for i, e := range exprs {
		n := fmt.Sprintf("_sq%d_%d", id, i)
		names[i] = n
		fmt.Fprintf(&decls, "%s %s = %s; ", g.c.NodeCType(g.curFn, e), n, strs[i])
	}
	body, err := build(names)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("({ %s%s; })", decls.String(), body), nil
}

func (g *cgen) binary(ex *Binary) (string, error) {
	// Logical && / || must short-circuit: the right operand is evaluated only
	// when the left does not already decide the result. seqExprs would hoist
	// both operands into temporaries whenever either has a side effect, forcing
	// the right operand to be evaluated unconditionally (#437). C's && / ||
	// already guarantee left-to-right short-circuit evaluation with a sequence
	// point between the operands, so emit them directly instead.
	if ex.Op == "&&" || ex.Op == "||" {
		l, err := g.expr(ex.L)
		if err != nil {
			return "", err
		}
		r, err := g.expr(ex.R)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("(%s %s %s)", l, ex.Op, r), nil
	}
	return g.seqExprs([]Expr{ex.L, ex.R}, func(n []string) (string, error) {
		return g.binaryCombine(ex, n[0], n[1]), nil
	})
}

func (g *cgen) binaryCombine(ex *Binary, l, r string) string {
	if ex.Op == "+" && g.c.NodeKind(g.curFn, ex) == KString {
		return fmt.Sprintf("mfl_cat(%s, %s)", l, r)
	}
	// Compare strings by value, not by pointer. C's relational operators on char*
	// compare addresses, so equal-but-distinct strings would wrongly differ and
	// ordering (< <= > >=) would be meaningless; route all six through strcmp.
	if g.c.NodeKind(g.curFn, ex.L) == KString {
		switch ex.Op {
		case "==", "!=", "<", "<=", ">", ">=":
			return fmt.Sprintf("(mfl_strcmp(%s, %s) %s 0)", l, r, ex.Op)
		}
	}
	switch ex.Op {
	case "<<":
		return fmt.Sprintf("mfl_shl(%s, %s)", l, r)
	case ">>":
		return fmt.Sprintf("mfl_shr(%s, %s)", l, r)
	}
	// --safe: checked integer arithmetic (overflow) and division (by zero)
	if g.safe && g.c.NodeKind(g.curFn, ex) == KInt {
		switch ex.Op {
		case "+":
			return fmt.Sprintf("mfl_iadd(%s, %s)", l, r)
		case "-":
			return fmt.Sprintf("mfl_isub(%s, %s)", l, r)
		case "*":
			return fmt.Sprintf("mfl_imul(%s, %s)", l, r)
		case "/":
			return fmt.Sprintf("mfl_idiv(%s, %s)", l, r)
		case "%":
			return fmt.Sprintf("mfl_imod(%s, %s)", l, r)
		}
	}
	return fmt.Sprintf("(%s %s %s)", l, ex.Op, r)
}

// isBoxed reports whether a variable in the current instance is captured by a
// closure and therefore heap-boxed (captured by reference).
func (g *cgen) isBoxed(name string) bool {
	sf := g.c.SrcFunc(g.curFn)
	// "$globals" (package-var initializers) is a synthetic context with no
	// FuncDecl instance — it has no locals, so nothing can be boxed there.
	if sf == nil {
		return false
	}
	return sf.Boxed[name]
}

// varRef is the C lvalue/rvalue for a variable: a plain local, or a dereference
// of its heap box when the variable is captured by reference. `v_name` always
// names the storage (the box pointer for boxed variables); varRef names the
// value through it, so both the enclosing scope and the closure see mutations.
func (g *cgen) varRef(name string) string {
	if g.isBoxed(name) {
		return "(*v_" + name + ")"
	}
	// a package global, unless shadowed by a local/param of the current function
	if g.globals[name] && !g.c.IsLocal(g.curFn, name) {
		return "mfl_g_" + name
	}
	return "v_" + name
}

// boundsIdx wraps a slice index with a bounds check when --safe is set.
func (g *cgen) boundsIdx(idx, sliceExpr string) string {
	if !g.safe {
		return idx
	}
	return fmt.Sprintf("mfl_bounds(%s, (%s).len)", idx, sliceExpr)
}

func (g *cgen) sliceLit(ex *SliceLit) (string, error) {
	if len(ex.Elems) == 0 {
		return "(mfl_slice){0}", nil
	}
	ek := g.c.ElemKindOf(g.curFn, ex)
	var builder, cast string
	switch ek {
	case KFloat:
		builder, cast = "mfl_lit_f64", "double"
	case KString:
		builder, cast = "mfl_lit_str", "char*"
	case KInt, KBool:
		builder, cast = "mfl_lit_i64", "int64_t"
	default: // struct, slice, map, chan, func, ...: assigned one element at a time
		return g.arraySliceLit(ex)
	}
	return g.seqExprs(ex.Elems, func(names []string) (string, error) {
		parts := []string{strconv.Itoa(len(ex.Elems))}
		for _, n := range names {
			parts = append(parts, fmt.Sprintf("(%s)(%s)", cast, n))
		}
		return builder + "(" + strings.Join(parts, ", ") + ")", nil
	})
}

// arraySliceLit builds a non-empty []T literal whose element T has no variadic
// builder (struct, slice, map, ...): an arena-backed T array sized to the literal, filled one element per
// assignment (the same shape the append-based workaround writes by hand),
// wrapped in an mfl_slice.
func (g *cgen) arraySliceLit(ex *SliceLit) (string, error) {
	ct := g.c.ElemCType(g.curFn, ex)
	n := len(ex.Elems)
	names := make([]string, n)
	for i, el := range ex.Elems {
		s, err := g.expr(el)
		if err != nil {
			return "", err
		}
		names[i] = s
	}
	id := g.tmpID
	g.tmpID++
	arr := fmt.Sprintf("_arrlit%d", id)
	var b strings.Builder
	fmt.Fprintf(&b, "%s* %s = (%s*)mfl_alloc(%d * sizeof(%s)); ", ct, arr, ct, n, ct)
	for i, s := range names {
		fmt.Fprintf(&b, "%s[%d] = %s; ", arr, i, s)
	}
	return fmt.Sprintf("({ %s(mfl_slice){%s, %d, %d}; })", b.String(), arr, n, n), nil
}

// stringZeroInits returns designated initializers that set every string reachable in
// a struct value to "" (recursing nested structs). A string's zero value is "", but
// C zeroes an omitted compound-literal field to a NULL char* — which crashes the
// string ops — so omitted string fields are made "" explicitly. Other field types
// (int/float/slice/map/bytes/func) C-zero correctly and are left out.
func (g *cgen) stringZeroInits(typeStr string) []string {
	td, ok := g.c.StructTypes()[typeStr]
	if !ok {
		return nil
	}
	var inits []string
	for _, f := range td.Fields {
		if f.Type == "string" {
			inits = append(inits, fmt.Sprintf(".f_%s = \"\"", f.Name))
		} else if _, isStruct := g.c.StructTypes()[f.Type]; isStruct {
			if sub := g.stringZeroInits(f.Type); len(sub) > 0 {
				inits = append(inits, fmt.Sprintf(".f_%s = (mfl_%s){%s}", f.Name, f.Type, strings.Join(sub, ", ")))
			}
		}
	}
	return inits
}

// mapZeroFills returns C statements giving every still-NULL map reachable
// through struct fields of lv an empty map. A parsed struct whose input lacks a
// map field would otherwise hold NULL, and len()/json() segfault on it (#791).
// It runs after parsing: seeding before would leak a map on the main arena each
// time the input does supply the field.
func (g *cgen) mapZeroFills(typeStr, lv string) (string, error) {
	td, ok := g.c.StructTypes()[typeStr]
	if !ok {
		return "", nil
	}
	var b strings.Builder
	for _, f := range td.Fields {
		path := lv + ".f_" + f.Name
		if strings.HasPrefix(f.Type, "map[") {
			kt, vt, err := splitMapType(f.Type)
			if err != nil {
				return "", err
			}
			keyIsStr := 0
			if kt == "string" {
				keyIsStr = 1
			}
			fmt.Fprintf(&b, "if (!%s) %s = mfl_make_map(%d, sizeof(%s)); ", path, path, keyIsStr, cTypeName(vt))
		} else {
			sub, err := g.mapZeroFills(f.Type, path)
			if err != nil {
				return "", err
			}
			b.WriteString(sub)
		}
	}
	return b.String(), nil
}

// structLit emits a C compound literal: (mfl_Point){ .f_x = (1), .f_y = (2) }
// for keyed literals, or positional (mfl_Point){ (1), (2) }. Omitted keyed fields
// are zero-filled, with string fields explicitly "" (not NULL) per stringZeroInits.
func (g *cgen) structLit(ex *StructLit) (string, error) {
	return g.seqExprs(ex.Vals, func(names []string) (string, error) {
		// positional literal: every field supplied in order — emit verbatim.
		if len(names) > 0 && len(ex.FieldNames) == 0 {
			parts := make([]string, len(names))
			for i, n := range names {
				parts[i] = "(" + n + ")"
			}
			return fmt.Sprintf("(mfl_%s){%s}", ex.Type, strings.Join(parts, ", ")), nil
		}
		// keyed or empty literal: provided fields, plus "" for any omitted string field.
		provided := make(map[string]bool, len(ex.FieldNames))
		var parts []string
		for i, fn := range ex.FieldNames {
			provided[fn] = true
			parts = append(parts, fmt.Sprintf(".f_%s = (%s)", fn, names[i]))
		}
		if td, ok := g.c.StructTypes()[ex.Type]; ok {
			for _, f := range td.Fields {
				if provided[f.Name] {
					continue
				}
				if f.Type == "string" {
					parts = append(parts, fmt.Sprintf(".f_%s = \"\"", f.Name))
				} else if _, isStruct := g.c.StructTypes()[f.Type]; isStruct {
					if sub := g.stringZeroInits(f.Type); len(sub) > 0 {
						parts = append(parts, fmt.Sprintf(".f_%s = (mfl_%s){%s}", f.Name, f.Type, strings.Join(sub, ", ")))
					}
				}
			}
		}
		if len(parts) == 0 {
			return fmt.Sprintf("(mfl_%s){0}", ex.Type), nil
		}
		return fmt.Sprintf("(mfl_%s){%s}", ex.Type, strings.Join(parts, ", ")), nil
	})
}

// mapKeyArgs returns the (int-key, string-key) C arguments for a map op: a
// string-keyed map passes (0, key); an int-keyed map passes (key, NULL).
func (g *cgen) mapKeyArgs(mapNode Node, keyExpr string) (string, string) {
	if g.c.MapKeyKind(g.curFn, mapNode) == KString {
		return "0", keyExpr
	}
	return keyExpr, "NULL"
}

// chanStrOffsets returns C offset expressions for every string (char*) reachable
// by value inside a channel element of the given MFL type — a bare `string`
// (offset 0) or each string field of a struct (recursing into nested structs).
// Slices/maps inside an element are not deep-copied (their backing stays shared).
//
// A `bytes` value (mfl_bytes = {data, len}) is listed too, encoded as a NEGATIVE
// entry -(1 + offset) so the runtime's freeze/thaw can copy `len` bytes instead of
// strlen — before #658 bytes were treated as scalars and their data pointer dangled
// into the sender goroutine's arena once it exited.
func (g *cgen) chanStrOffsets(typeStr, base string) []string {
	if typeStr == "string" {
		return []string{base + "0"}
	}
	if typeStr == "bytes" {
		return []string{"-(1 + (int)(" + base + "0))"}
	}
	td, ok := g.c.StructTypes()[typeStr]
	if !ok {
		return nil
	}
	cs := "mfl_" + typeStr
	var offs []string
	for _, f := range td.Fields {
		fo := base + fmt.Sprintf("offsetof(%s, f_%s)", cs, f.Name)
		if f.Type == "string" {
			offs = append(offs, fo)
		} else if f.Type == "bytes" {
			offs = append(offs, "-(1 + (int)("+fo+"))")
		} else if _, isStruct := g.c.StructTypes()[f.Type]; isStruct {
			offs = append(offs, g.chanStrOffsets(f.Type, fo+" + ")...)
		}
	}
	return offs
}

// chanNeedsJSON reports whether a channel element of this type contains a slice
// or map (reachable by value), which the flat string-offset path can't deep-copy
// — those elements go through a JSON serialize/parse round-trip instead.
func (g *cgen) chanNeedsJSON(typeStr string) bool {
	if strings.HasPrefix(typeStr, "[]") || strings.HasPrefix(typeStr, "map[") {
		return true
	}
	if td, ok := g.c.StructTypes()[typeStr]; ok {
		for _, f := range td.Fields {
			if g.chanNeedsJSON(f.Type) {
				return true
			}
		}
	}
	return false
}

// promoteGlobal wraps a value stored into package-global storage so any
// arena-backed payload is copied into the MAIN arena first (#648). Globals are
// C statics that outlive every goroutine and arena { } block; without this, a
// goroutine assigning a runtime-built string/slice/map/struct leaves the
// global pointing into the child's arena, which mfl_go_run_* frees at exit —
// a use-after-free. Scalars and channels carry no arena payload by value and
// pass through unchanged, as does anything assigned on the main arena (the
// emitted check is one comparison). String-bearing values use the same
// offset table as channel freeze/thaw; slice/map values go through a typed
// deep copy (promoteCopier, #783) with the arena switched to mfl_main_arena —
// replacing the JSON round-trip, which cost ~9x the data size in transient
// allocations. Maps still land in malloc (m->ar == 0 under the main arena) so
// later goroutine writes stay stable.
func (g *cgen) promoteGlobal(typeStr, e string) (string, error) {
	if typeStr == "" {
		return e, nil
	}
	if g.chanNeedsJSON(typeStr) {
		cp, err := g.promoteCopier(typeStr)
		if err != nil {
			return "", err
		}
		if cp == "" {
			// unreachable: chanNeedsJSON types always get a copier — but a
			// silent pass-through here would leave the global dangling
			return "", fmt.Errorf("copy: cannot promote a value of type %q", typeStr)
		}
		id := g.tmpID
		g.tmpID++
		ids := fmt.Sprint(id)
		return fmt.Sprintf("({ %s _pg%s = %s; if (mfl_arena_cur != NULL && mfl_arena_cur != &mfl_main_arena) { mfl_arena* _pa%s = mfl_arena_cur; mfl_arena_cur = &mfl_main_arena; _pg%s = %s(_pg%s); mfl_arena_cur = _pa%s; } _pg%s; })",
			cTypeName(typeStr), ids, e,
			ids,
			ids, cp, ids,
			ids, ids), nil
	}
	offs := g.chanStrOffsets(typeStr, "")
	if len(offs) == 0 {
		return e, nil
	}
	id := g.tmpID
	g.tmpID++
	ids := fmt.Sprint(id)
	return fmt.Sprintf("({ %s _pg%s = %s; mfl_promote_strs(%d, (int[]){%s}, &_pg%s); _pg%s; })",
		cTypeName(typeStr), ids, e, len(offs), strings.Join(offs, ", "), ids, ids), nil
}

// freezeValue emits freeze(v) (issue #873): a value whose arena-backed payload
// is copied into the MAIN arena so `go` arguments can share it read-only
// instead of deep-copying per worker. Unlike promoteGlobal it copies EVEN WHEN
// the current arena already IS the main arena: "already immortal" is not
// "immutable" — a package global or a main-goroutine channel receive lives in
// the main arena and stays writable through its original name, so reusing its
// payload would let writes corrupt every frozen sharer. The copy is what makes
// the frozen value's payload distinct from every mutable alias.
//
// String/bytes-only values take the offset-table path unchanged: strings and
// bytes are immutable in MFL, so sharing their bytes is unobservable, and
// mfl_promote_strs already copies exactly when the bytes are arena-bound.
// Scalars, channels and func-less passthroughs return e unchanged.
func (g *cgen) freezeValue(typeStr, e string) (string, error) {
	if typeStr == "" {
		return e, nil
	}
	if g.chanNeedsJSON(typeStr) {
		cp, err := g.promoteCopier(typeStr)
		if err != nil {
			return "", err
		}
		if cp == "" {
			return "", fmt.Errorf("freeze: cannot share a value of type %q", typeStr)
		}
		id := g.tmpID
		g.tmpID++
		ids := fmt.Sprint(id)
		return fmt.Sprintf("({ %s _fz%s = %s; mfl_arena* _fa%s = mfl_arena_cur; mfl_arena_cur = &mfl_main_arena; _fz%s = %s(_fz%s); mfl_arena_cur = _fa%s; _fz%s; })",
			cTypeName(typeStr), ids, e,
			ids,
			ids, cp, ids,
			ids, ids), nil
	}
	offs := g.chanStrOffsets(typeStr, "")
	if len(offs) == 0 {
		return e, nil
	}
	// mfl_promote_strs switches to the main arena itself and no-ops there —
	// correct here because string/bytes payloads are immutable, so an
	// already-main-arena source needs no copy at all.
	id := g.tmpID
	g.tmpID++
	ids := fmt.Sprint(id)
	return fmt.Sprintf("({ %s _fz%s = %s; mfl_promote_strs(%d, (int[]){%s}, &_fz%s); _fz%s; })",
		cTypeName(typeStr), ids, e,
		len(offs), strings.Join(offs, ", "), ids, ids), nil
}

// promoteIntoGlobal applies promoteGlobal when the store's container
// expression is rooted at a package global (#648): the value lands in
// global-reachable storage, so its arena-backed payload must outlive the
// current goroutine/arena block. Returns val unchanged for local targets.
func (g *cgen) promoteIntoGlobal(target Expr, valExpr Expr, val string) (string, error) {
	name, ok := globalRootName(target)
	if !ok || g.c.IsLocal(g.curFn, name) {
		return val, nil
	}
	if _, isG := g.c.globalSlot[name]; !isG {
		return val, nil
	}
	return g.promoteGlobal(g.c.TypeString(g.curFn, valExpr), val)
}

// globalRootName peels an assignment target's container expression (index,
// field, slice) down to its base identifier, reporting the name when the
// store lands inside package-global storage (#648).
func globalRootName(e Expr) (string, bool) {
	switch n := e.(type) {
	case *Ident:
		return n.Name, true
	case *Index:
		return globalRootName(n.X)
	case *FieldAccess:
		return globalRootName(n.X)
	case *SliceExpr:
		return globalRootName(n.X)
	}
	return "", false
}

// chanJSONFns emits (once per type) the serialize/parse wrappers a JSON-mode
// channel calls, returning their names. The wrappers adapt the generated
// per-type JSON serializer/parser to the channel's void* calling convention.
func (g *cgen) chanJSONFns(typeStr string) (string, string, error) {
	if n, ok := g.chanJSONMemo[typeStr]; ok {
		return n[0], n[1], nil
	}
	ser, err := g.jsonSerializer(typeStr)
	if err != nil {
		return "", "", err
	}
	des, err := g.jsonParser(typeStr)
	if err != nil {
		return "", "", err
	}
	ct := cTypeName(typeStr)
	id := g.jsonID
	g.jsonID++
	sName := fmt.Sprintf("mfl_chanser_%d", id)
	dName := fmt.Sprintf("mfl_chandes_%d", id)
	fmt.Fprintf(&g.jsonFns, "static char* %s(const void* _e) { return %s(*(const %s*)_e); }\n", sName, ser, ct)
	fmt.Fprintf(&g.jsonFns, "static void %s(const char* _j, void* _o) { const char* _p = _j; *(%s*)_o = %s(&_p); }\n", dName, ct, des)
	g.chanJSONMemo[typeStr] = [2]string{sName, dName}
	return sName, dName, nil
}

// jsonSerializer ensures a C function exists that serializes a value of the
// given MFL type to a JSON string, returning the function name. It recurses
// into element/field/value types, emitting children before parents.
// sortComparator emits (once per element C type) the bridge between mfl_sort_run's
// raw (const void*, const void*, void*) comparator and an MFL `less` closure.
//
// ctx carries the mfl_closure by address; the closure is invoked through the same
// convention as any other function value — fn cast to a signature whose leading
// parameter is the captured environment (see closureCall).
//
// Note the argument order: mfl_sort_run asks "must b precede a?", which is exactly
// less(b, a). Asking it that way needs ONE call per comparison rather than two,
// and makes the sort stable — when neither element is less than the other the
// predicate is false and the left (earlier) element is taken first.
func (g *cgen) sortComparator(elemCType string) string {
	if name, ok := g.sortMemo[elemCType]; ok {
		return name
	}
	name := fmt.Sprintf("mfl_ltby_%d", g.sortID)
	g.sortID++
	g.sortMemo[elemCType] = name
	fmt.Fprintf(&g.sortFns,
		"static int %s(const void* _a, const void* _b, void* _ctx) {\n"+
			"    mfl_closure _c = *(mfl_closure*)_ctx;\n"+
			"    return ((int(*)(void*, %s, %s))_c.fn)(_c.env, *(const %s*)_b, *(const %s*)_a);\n"+
			"}\n",
		name, elemCType, elemCType, elemCType, elemCType)
	return name
}

// deepCopier ensures a C function exists that returns a value of the given MFL
// type sharing no backing storage with its argument, and returns that
// function's name. It recurses into element/field/value types, emitting
// children before parents — the same shape as jsonSerializer, for the same
// reason: the set of types needing a copier is only known from the call sites.
//
// WHAT IS AND IS NOT COPIED. Slices, maps and structs are rebuilt. Scalars are
// returned as they are. Strings are shared, and that is not a shortcut: MFL
// strings are immutable, so a shared char* is indistinguishable from a private
// one, and copying every string in a large structure would make `copy` too
// expensive to reach for. Channels and function values are refused with a
// message that says why rather than silently producing an alias.
//
// The name is memoized BEFORE recursing, so a type that reaches itself — a
// struct with a []Self field, say — terminates instead of expanding forever.
func (g *cgen) deepCopier(typeStr string) (string, error) {
	if name, ok := g.copyMemo[typeStr]; ok {
		return name, nil
	}
	switch typeStr {
	case "int", "float", "bool", "string", "bytes", "":
		// nothing to rebuild: scalars are values and strings are immutable
		return "", nil
	}
	if strings.HasPrefix(typeStr, "chan ") {
		return "", fmt.Errorf("copy: a channel is a rendezvous, not a value — copying one would give you a second handle to the same queue, which is what you already have")
	}
	if strings.HasPrefix(typeStr, "func") {
		return "", fmt.Errorf("copy: a function value captures its environment by reference; copying it would not copy what it captured")
	}
	name := fmt.Sprintf("mfl_copy_v%d", g.copyID)
	g.copyID++
	g.copyMemo[typeStr] = name // reserve before recursion
	ct := cTypeName(typeStr)
	// A PROTOTYPE, BECAUSE TYPES RECURSE. `type Node struct { kids []Node }`
	// makes the copier for []Node reference the copier for Node, which is
	// emitted after it — children before parents is the right order for
	// everything else and cannot be for a cycle. Reserving the name stops the
	// recursion; declaring it stops the C compiler complaining about an
	// implicit declaration.
	fmt.Fprintf(&g.copyProtos, "static %s %s(%s v);\n", ct, name, ct)
	var body string

	switch {
	case strings.HasPrefix(typeStr, "[]"):
		elem := typeStr[2:]
		ep, err := g.deepCopier(elem)
		if err != nil {
			return "", err
		}
		ect := cTypeName(elem)
		inner := ""
		if ep != "" {
			inner = fmt.Sprintf("\n        ((%s*)r.data)[i] = %s(((%s*)r.data)[i]);", ect, ep, ect)
		}
		// A fresh buffer of exactly len elements: capacity beyond the length is
		// storage the copy has no claim on, and carrying it over would hand the
		// copy a slice that append() could grow into shared memory.
		body = fmt.Sprintf(`mfl_slice r = v;
    if (v.len > 0) {
        r.data = mfl_alloc((size_t)(v.len * (int64_t)sizeof(%s)));
        memcpy(r.data, v.data, (size_t)(v.len * (int64_t)sizeof(%s)));
        r.cap = v.len;
    } else {
        r.data = NULL; r.cap = 0;
    }
    for (int64_t i = 0; i < r.len; i++) {(void)i;%s}
    return r;`, ect, ect, inner)
	case strings.HasPrefix(typeStr, "map["):
		kt, vt, err := splitMapType(typeStr)
		if err != nil {
			return "", err
		}
		vp, err := g.deepCopier(vt)
		if err != nil {
			return "", err
		}
		kct, vct := cTypeName(kt), cTypeName(vt)
		keyIsStr, getCall, setCall := 0, "mfl_map_get(v, _k, NULL, &_val);", "mfl_map_set(m, _k, NULL, &_val);"
		if kt == "string" {
			keyIsStr, getCall, setCall = 1, "mfl_map_get(v, 0, _k, &_val);", "mfl_map_set(m, 0, _k, &_val);"
		}
		deep := ""
		if vp != "" {
			deep = fmt.Sprintf("_val = %s(_val);", vp)
		}
		body = fmt.Sprintf(`mfl_map* m = mfl_make_map(%d, sizeof(%s));
    mfl_slice _ks = mfl_map_keys(v);
    for (int64_t i = 0; i < _ks.len; i++) {
        %s _k = ((%s*)_ks.data)[i];
        %s _val; %s
        %s
        %s
    }
    return m;`, keyIsStr, vct, kct, kct, vct, getCall, deep, setCall)
	default:
		td, ok := g.c.StructTypes()[typeStr]
		if !ok {
			return "", fmt.Errorf("copy: cannot copy a value of type %q", typeStr)
		}
		var b strings.Builder
		b.WriteString(fmt.Sprintf("%s r = v;\n", ct))
		for _, f := range td.Fields {
			fp, err := g.deepCopier(f.Type)
			if err != nil {
				return "", err
			}
			if fp == "" {
				continue
			}
			fmt.Fprintf(&b, "    r.f_%s = %s(v.f_%s);\n", f.Name, fp, f.Name)
		}
		b.WriteString("    return r;")
		body = b.String()
	}

	fmt.Fprintf(&g.copyFns, "static %s %s(%s v) {\n    %s\n}\n", ct, name, ct, body)
	return name, nil
}

// promoteCopier ensures a C function exists that returns a value of the given
// MFL type with every arena-backed payload re-allocated in the CURRENT arena,
// and returns that function's name. promoteGlobal switches mfl_arena_cur to
// mfl_main_arena around the call, so "current" is the main arena — the typed
// replacement for the JSON serialize/parse round-trip (#783), which cost ~9x
// the data size in transient allocations (a 50 MB []int added ~444 MB).
//
// Same shape as deepCopier — slices, maps and structs are rebuilt; scalars
// pass through — with one deliberate difference: strings and bytes ARE copied
// (mfl_dup / a memcpy into the arena), because a global must not keep pointers
// into an arena that will be reclaimed. Channels and func values pass through
// too: promoting stores the SAME handle in longer-lived global storage — a
// channel is a malloc'd mfl_chan (mfl_make_chan), a closure's environment is
// heap-allocated — so there is no arena payload to rebuild and no second
// handle for copy()'s refusal to guard against.
func (g *cgen) promoteCopier(typeStr string) (string, error) {
	if name, ok := g.pcopyMemo[typeStr]; ok {
		return name, nil
	}
	switch typeStr {
	case "int", "float", "bool", "func", "":
		// nothing arena-backed to rebuild
		return "", nil
	case "string":
		name := fmt.Sprintf("mfl_pcopy_v%d", g.pcopyID)
		g.pcopyID++
		g.pcopyMemo[typeStr] = name
		fmt.Fprintf(&g.copyProtos, "static char* %s(char* v);\n", name)
		fmt.Fprintf(&g.copyFns, "static char* %s(char* v) {\n    return v ? mfl_dup(v) : NULL;\n}\n", name)
		return name, nil
	case "bytes":
		name := fmt.Sprintf("mfl_pcopy_v%d", g.pcopyID)
		g.pcopyID++
		g.pcopyMemo[typeStr] = name
		fmt.Fprintf(&g.copyProtos, "static mfl_bytes %s(mfl_bytes v);\n", name)
		fmt.Fprintf(&g.copyFns, "static mfl_bytes %s(mfl_bytes v) {\n    mfl_bytes r = v;\n    r.data = (uint8_t*)mfl_alloc(v.len ? (size_t)v.len : 1);\n    if (v.len) memcpy(r.data, v.data, (size_t)v.len);\n    return r;\n}\n", name)
		return name, nil
	}
	if strings.HasPrefix(typeStr, "chan ") {
		return "", nil
	}
	if strings.HasPrefix(typeStr, "func") {
		return "", fmt.Errorf("copy: a function value captures its environment by reference; copying it would not copy what it captured")
	}
	name := fmt.Sprintf("mfl_pcopy_v%d", g.pcopyID)
	g.pcopyID++
	g.pcopyMemo[typeStr] = name // reserve before recursion
	ct := cTypeName(typeStr)
	// A PROTOTYPE, BECAUSE TYPES RECURSE — same hazard copyProtos solves for
	// deepCopier (#639): a struct with a []Self field references the copier
	// reserved-but-not-yet-emitted.
	fmt.Fprintf(&g.copyProtos, "static %s %s(%s v);\n", ct, name, ct)
	var body string

	switch {
	case strings.HasPrefix(typeStr, "[]"):
		elem := typeStr[2:]
		ep, err := g.promoteCopier(elem)
		if err != nil {
			return "", err
		}
		ect := cTypeName(elem)
		inner := ""
		if ep != "" {
			inner = fmt.Sprintf("\n        ((%s*)r.data)[i] = %s(((%s*)r.data)[i]);", ect, ep, ect)
		}
		// A fresh buffer of exactly len elements, allocated in the current
		// (main) arena — same reasoning as deepCopier: carried-over capacity
		// would hand the copy a slice append() could grow into shared memory.
		body = fmt.Sprintf(`mfl_slice r = v;
    if (v.len > 0) {
        r.data = mfl_alloc((size_t)(v.len * (int64_t)sizeof(%s)));
        memcpy(r.data, v.data, (size_t)(v.len * (int64_t)sizeof(%s)));
        r.cap = v.len;
    } else {
        r.data = NULL; r.cap = 0;
    }
    for (int64_t i = 0; i < r.len; i++) {(void)i;%s}
    return r;`, ect, ect, inner)
	case strings.HasPrefix(typeStr, "map["):
		_, vt, err := splitMapType(typeStr)
		if err != nil {
			return "", err
		}
		vp, err := g.promoteCopier(vt)
		if err != nil {
			return "", err
		}
		vct := cTypeName(vt)
		deep := ""
		if vp != "" {
			deep = fmt.Sprintf("            _val = %s(_val);\n", vp)
		}
		// Walk the source buckets directly: mfl_map_keys would allocate its
		// result slice in the (main) arena — never reclaimed — leaving
		// O(entries) permanent garbage, the cost this copier exists to avoid.
		// mfl_map_set memcpy's key and value, so pointers into the source
		// arena are only read while it is still alive.
		body = fmt.Sprintf(`mfl_map* m = mfl_make_map(v->sk, sizeof(%s));
    for (int64_t _b = 0; _b < v->nb; _b++) {
        for (mfl_ment* _e = v->buckets[_b]; _e; _e = _e->next) {
            %s _val = *(%s*)_e->val;
%s            mfl_map_set(m, _e->ik, _e->sk, &_val);
        }
    }
    return m;`, vct, vct, vct, deep)
	default:
		td, ok := g.c.StructTypes()[typeStr]
		if !ok {
			return "", fmt.Errorf("copy: cannot copy a value of type %q", typeStr)
		}
		var b strings.Builder
		b.WriteString(fmt.Sprintf("%s r = v;\n", ct))
		for _, f := range td.Fields {
			fp, err := g.promoteCopier(f.Type)
			if err != nil {
				return "", err
			}
			if fp == "" {
				continue
			}
			fmt.Fprintf(&b, "    r.f_%s = %s(v.f_%s);\n", f.Name, fp, f.Name)
		}
		b.WriteString("    return r;")
		body = b.String()
	}

	fmt.Fprintf(&g.copyFns, "static %s %s(%s v) {\n    %s\n}\n", ct, name, ct, body)
	return name, nil
}

func (g *cgen) jsonSerializer(typeStr string) (string, error) {
	if name, ok := g.jsonMemo[typeStr]; ok {
		return name, nil
	}
	name := fmt.Sprintf("mfl_json_v%d", g.jsonID)
	g.jsonID++
	g.jsonMemo[typeStr] = name // reserve before recursion
	ct := cTypeName(typeStr)
	// A PROTOTYPE, BECAUSE TYPES RECURSE: a struct with a []Self field makes
	// the slice serializer reference the struct serializer reserved-but-not-yet
	// emitted (same hazard copyProtos solves for deepCopier, #639).
	fmt.Fprintf(&g.jsonProtos, "static char* %s(%s v);\n", name, ct)
	var body string

	switch {
	case typeStr == "int":
		body = "return mfl_str_i(v);"
	case typeStr == "float":
		body = "return mfl_json_d(v);"
	case typeStr == "bool":
		body = `return mfl_dup(v ? "true" : "false");`
	case typeStr == "string":
		body = "return mfl_json_str(v);"
	case typeStr == "bytes":
		body = "return mfl_json_str(mfl_base64_encode_bytes(v));"
	case strings.HasPrefix(typeStr, "[]"):
		elem := typeStr[2:]
		es, err := g.jsonSerializer(elem)
		if err != nil {
			return "", err
		}
		ect := cTypeName(elem)
		body = fmt.Sprintf(`mfl_sb sb; mfl_sb_init(&sb); mfl_sb_puts(&sb, "[");
    for (int64_t i = 0; i < v.len; i++) {
        if (i) mfl_sb_puts(&sb, ",");
        mfl_sb_puts(&sb, %s(((%s*)v.data)[i]));
    }
    mfl_sb_puts(&sb, "]");
    return mfl_sb_done(&sb);`, es, ect)
	case strings.HasPrefix(typeStr, "map["):
		kt, vt, err := splitMapType(typeStr)
		if err != nil {
			return "", err
		}
		vs, err := g.jsonSerializer(vt)
		if err != nil {
			return "", err
		}
		kct, vct := cTypeName(kt), cTypeName(vt)
		var keyJSON, getCall string
		if kt == "string" {
			keyJSON = "mfl_json_str(_k)"
			getCall = "mfl_map_get(v, 0, _k, &_val);"
		} else {
			keyJSON = "mfl_json_str(mfl_str_i(_k))"
			getCall = "mfl_map_get(v, _k, NULL, &_val);"
		}
		body = fmt.Sprintf(`mfl_slice _ks = mfl_map_keys(v);
    mfl_sb sb; mfl_sb_init(&sb); mfl_sb_puts(&sb, "{");
    for (int64_t i = 0; i < _ks.len; i++) {
        if (i) mfl_sb_puts(&sb, ",");
        %s _k = ((%s*)_ks.data)[i];
        %s _val; %s
        mfl_sb_puts(&sb, %s);
        mfl_sb_puts(&sb, ":");
        mfl_sb_puts(&sb, %s(_val));
    }
    mfl_sb_puts(&sb, "}");
    return mfl_sb_done(&sb);`, kct, kct, vct, getCall, keyJSON, vs)
	default:
		td, ok := g.c.StructTypes()[typeStr]
		if !ok {
			return "", fmt.Errorf("json: cannot serialize type %q", typeStr)
		}
		var b strings.Builder
		b.WriteString(`mfl_sb sb; mfl_sb_init(&sb); mfl_sb_puts(&sb, "{");` + "\n")
		for i, f := range td.Fields {
			fs, err := g.jsonSerializer(f.Type)
			if err != nil {
				return "", err
			}
			prefix := `"\"` + f.Name + `\":"`
			if i > 0 {
				prefix = `",\"` + f.Name + `\":"`
			}
			fmt.Fprintf(&b, "    mfl_sb_puts(&sb, %s);\n", prefix)
			fmt.Fprintf(&b, "    mfl_sb_puts(&sb, %s(v.f_%s));\n", fs, f.Name)
		}
		b.WriteString(`    mfl_sb_puts(&sb, "}");` + "\n")
		b.WriteString(`    return mfl_sb_done(&sb);`)
		body = b.String()
	}

	fmt.Fprintf(&g.jsonFns, "static char* %s(%s v) {\n    %s\n}\n", name, ct, body)
	return name, nil
}

// jsonParser ensures a C function exists that parses JSON (via a cursor) into a
// value of the given type, returning the function name. Mirrors jsonSerializer.
func (g *cgen) jsonParser(typeStr string) (string, error) {
	if name, ok := g.parseMemo[typeStr]; ok {
		return name, nil
	}
	name := fmt.Sprintf("mfl_jp_v%d", g.jsonID)
	g.jsonID++
	g.parseMemo[typeStr] = name
	ct := cTypeName(typeStr)
	fmt.Fprintf(&g.jsonProtos, "static %s %s(const char** p);\n", ct, name)
	var body string

	switch {
	case typeStr == "int":
		body = "return mfl_js_int(p);"
	case typeStr == "float":
		body = "return mfl_js_float(p);"
	case typeStr == "bool":
		body = "return mfl_js_bool(p);"
	case typeStr == "string":
		body = "return mfl_js_str(p);"
	case typeStr == "bytes":
		body = "return mfl_base64_decode_bytes(mfl_js_str(p));"
	case strings.HasPrefix(typeStr, "[]"):
		elem := typeStr[2:]
		ep, err := g.jsonParser(elem)
		if err != nil {
			return "", err
		}
		ect := cTypeName(elem)
		body = fmt.Sprintf(`mfl_slice s = {0};
    if (mfl_js_null(p)) return s;
    mfl_js_ws(p);
    if (**p == '[') {
        (*p)++; mfl_js_ws(p);
        if (**p != ']') {
            while (1) {
                %s _e = %s(p);
                s = mfl_append(s, &_e, sizeof(%s));
                if (mfl_js_more(p)) continue;
                break;
            }
        }
        mfl_js_ws(p); if (**p == ']') (*p)++;
    }
    return s;`, ect, ep, ect)
	case strings.HasPrefix(typeStr, "map["):
		kt, vt, err := splitMapType(typeStr)
		if err != nil {
			return "", err
		}
		vp, err := g.jsonParser(vt)
		if err != nil {
			return "", err
		}
		vct := cTypeName(vt)
		keyIsStr, setCall := 0, "mfl_map_set(m, strtoll(_k, 0, 10), 0, &_val);"
		if kt == "string" {
			keyIsStr, setCall = 1, "mfl_map_set(m, 0, _k, &_val);"
		}
		body = fmt.Sprintf(`mfl_map* m = mfl_make_map(%d, sizeof(%s));
    if (mfl_js_null(p)) return m;
    mfl_js_ws(p);
    if (**p == '{') {
        (*p)++; mfl_js_ws(p);
        if (**p != '}') {
            while (1) {
                char* _k = mfl_js_str(p); mfl_js_ws(p); if (**p == ':') (*p)++;
                %s _val = %s(p);
                %s
                if (mfl_js_more(p)) continue;
                break;
            }
        }
        mfl_js_ws(p); if (**p == '}') (*p)++;
    }
    return m;`, keyIsStr, vct, vct, vp, setCall)
	default:
		td, ok := g.c.StructTypes()[typeStr]
		if !ok {
			return "", fmt.Errorf("parse: cannot parse into type %q", typeStr)
		}
		var b strings.Builder
		// Omitted string fields must default to "" not NULL — an absent JSON key
		// leaves the field C-zeroed (NULL char*), which crashes len()/concat. Seed
		// them (recursively) exactly like a struct literal does. See stringZeroInits.
		if inits := g.stringZeroInits(typeStr); len(inits) > 0 {
			fmt.Fprintf(&b, "%s out = {%s};\n", ct, strings.Join(inits, ", "))
		} else {
			fmt.Fprintf(&b, "%s out = {0};\n", ct)
		}
		fills, err := g.mapZeroFills(typeStr, "out")
		if err != nil {
			return "", err
		}
		early := "return out;"
		if fills != "" {
			early = "{ " + fills + "return out; }"
		}
		b.WriteString("    if (mfl_js_null(p)) " + early + "\n")
		b.WriteString(`    mfl_js_ws(p);
    if (**p == '{') {
        (*p)++; mfl_js_ws(p);
        if (**p != '}') {
            while (1) {
                char _kb[64]; const char* _k = mfl_js_key(p, _kb, sizeof _kb); mfl_js_ws(p); if (**p == ':') (*p)++;
`)
		for i, f := range td.Fields {
			fp, err := g.jsonParser(f.Type)
			if err != nil {
				return "", err
			}
			kw := "if"
			if i > 0 {
				kw = "else if"
			}
			fmt.Fprintf(&b, "                %s (strcmp(_k, %q) == 0) out.f_%s = %s(p);\n", kw, f.Name, f.Name, fp)
		}
		b.WriteString(`                else mfl_js_skip(p);
                if (mfl_js_more(p)) continue;
                break;
            }
        }
        mfl_js_ws(p); if (**p == '}') (*p)++;
    }
`)
		if fills != "" {
			b.WriteString("    " + fills + "\n")
		}
		b.WriteString(`    return out;`)
		body = b.String()
	}

	fmt.Fprintf(&g.jsonFns, "static %s %s(const char** p) {\n    %s\n}\n", ct, name, body)
	return name, nil
}

func (g *cgen) call(ex *Call) (string, error) {
	return g.seqExprs(ex.Args, func(args []string) (string, error) {
		return g.callBody(ex, args)
	})
}

// callbackTrampoline emits a tiny static C wrapper matching a "cb(...)ret"
// extern parameter's raw function-pointer signature and returns its name.
//
// A closure literal's generated C function always takes a leading `void*
// _env` (codegen's signature(), for uniform dispatch through mfl_closure),
// even when it captures nothing and that parameter goes unused. A raw C
// callback type has no such slot, so the two signatures never match — the
// checker already rejected anything but a captureless *MakeClosure (#305
// Phase 4a), so we know statically which lifted function to call and can
// wrap it in a same-shaped function that just drops in NULL for the env.
func (g *cgen) callbackTrampoline(arg Expr, cbType string) (string, error) {
	mc, ok := arg.(*MakeClosure)
	if !ok {
		return "", fmt.Errorf("callback argument must be a captureless function literal")
	}
	name := g.c.ClosureCName(g.curFn, mc)
	params, ret := parseCallbackType(cbType)
	id := g.tmpID
	g.tmpID++
	var plist, callArgs []string
	for i, p := range params {
		plist = append(plist, fmt.Sprintf("%s _p%d", ffiCType(p), i))
		callArgs = append(callArgs, fmt.Sprintf("_p%d", i))
	}
	sig := strings.Join(plist, ", ")
	if sig == "" {
		sig = "void"
	}
	call := fmt.Sprintf("%s(NULL%s)", name, prependEach(", ", callArgs))
	retC := ffiCType(ret)
	body := call + ";"
	if retC != "void" {
		body = "return " + call + ";"
	}
	fn := fmt.Sprintf("_mfl_cb%d", id)
	fmt.Fprintf(&g.tramp, "static %s %s(%s) { %s }\n", retC, fn, sig, body)
	return fn, nil
}

// prependEach joins parts with sep and, if non-empty, prefixes the joined
// result with sep too (so a variadic call can splice it after a fixed arg).
func prependEach(sep string, parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	return sep + strings.Join(parts, sep)
}

func (g *cgen) callBody(ex *Call, args []string) (string, error) {
	// An explicit extern declaration shadows a builtin of the same name (matches
	// the type-checker), so a declared `fn sqrt(float) float` is called, not the
	// math builtin.
	if ef := g.c.ExternFn(ex.Callee); ef != nil {
		parts := make([]string, len(args))
		var pre, post []string // for inout (Name*) params: temp + writeback
		for i, a := range args {
			switch pt := ef.Params[i]; {
			case pt == "ptr": // MFL int -> opaque void*
				parts[i] = fmt.Sprintf("(void*)(intptr_t)(%s)", a)
			case isCallbackType(pt): // a captureless MFL closure -> its raw C fn pointer
				w, err := g.callbackTrampoline(ex.Args[i], pt)
				if err != nil {
					return "", err
				}
				parts[i] = w
			case strings.HasPrefix(pt, "*"): // *Name: deref an MFL int (ptr) to a C struct, by value
				parts[i] = fmt.Sprintf("(*(%s*)(intptr_t)(%s))", pt[1:], a)
			case strings.HasSuffix(pt, "*"): // Name*: pass an MFL cstruct by pointer, writing back (inout)
				base := pt[:len(pt)-1]
				tmp := fmt.Sprintf("_io%d", i)
				pre = append(pre, fmt.Sprintf("%s %s = mfl_to_%s(%s);", base, tmp, base, a))
				post = append(post, fmt.Sprintf("%s = mfl_from_%s(%s);", a, base, tmp))
				parts[i] = "&" + tmp
			case isFFIScalar(pt):
				parts[i] = fmt.Sprintf("(%s)(%s)", ffiCType(pt), a)
			default: // a cstruct, marshaled into the C layout
				parts[i] = fmt.Sprintf("mfl_to_%s(%s)", pt, a)
			}
		}
		call := fmt.Sprintf("%s(%s)", ef.Name, strings.Join(parts, ", "))
		if len(pre) > 0 {
			// an inout call: temp(s), the call, then write the modified struct(s)
			// back to the MFL variable(s). A GNU statement-expression (the call is
			// void in practice — UploadMesh etc.).
			return fmt.Sprintf("({ %s %s; %s })", strings.Join(pre, " "), call, strings.Join(post, " ")), nil
		}
		switch {
		case ef.Ret == "ptr": // void* -> MFL int
			return fmt.Sprintf("(int64_t)(intptr_t)(%s)", call), nil
		case ef.Ret == "string":
			// A C string result is borrowed — the callee may reuse or free its
			// buffer on a later call (#731). Copy it into the arena so held
			// strings stay stable; NULL maps to "" like every string op.
			return fmt.Sprintf("mfl_dup(mfl_s(%s))", call), nil
		case ef.Ret != "" && !isFFIScalar(ef.Ret):
			return fmt.Sprintf("mfl_from_%s(%s)", ef.Ret, call), nil
		}
		return call, nil
	}
	switch ex.Callee {
	case "len":
		switch g.c.NodeKind(g.curFn, ex.Args[0]) {
		case KSlice, KBytes:
			return fmt.Sprintf("((%s).len)", args[0]), nil
		case KMap:
			return fmt.Sprintf("mfl_map_len(%s)", args[0]), nil
		}
		return fmt.Sprintf("((int64_t)strlen(mfl_s(%s)))", args[0]), nil
	case "bytes":
		return fmt.Sprintf("mfl_bytes_from_str(%s)", args[0]), nil
	case "bytes_str":
		return fmt.Sprintf("mfl_bytes_str(%s)", args[0]), nil
	case "to_hex":
		return fmt.Sprintf("mfl_bytes_hex(%s)", args[0]), nil
	case "from_hex":
		return fmt.Sprintf("mfl_bytes_unhex(%s)", args[0]), nil
	case "byte_at":
		return fmt.Sprintf("mfl_byte_at(%s, %s)", args[0], args[1]), nil
	case "bytes_sub":
		return fmt.Sprintf("mfl_bytes_sub(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "bytes_index":
		return fmt.Sprintf("mfl_bytes_index(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "bytes_concat":
		return fmt.Sprintf("mfl_bytes_concat(%s, %s)", args[0], args[1]), nil
	case "bytes_xor":
		return fmt.Sprintf("mfl_bytes_xor(%s, %s)", args[0], args[1]), nil
	case "zlib_compress":
		g.usesZlib = true
		return fmt.Sprintf("mfl_zlib_compress(%s, %s)", args[0], args[1]), nil
	case "zlib_decompress":
		g.usesZlib = true
		return fmt.Sprintf("mfl_zlib_decompress(%s)", args[0]), nil
	case "deflate_compress":
		g.usesZlib = true
		return fmt.Sprintf("mfl_zlib_deflate_compress(%s, %s)", args[0], args[1]), nil
	case "deflate_decompress":
		g.usesZlib = true
		if len(args) == 2 {
			return fmt.Sprintf("mfl_zlib_deflate_decompress_max(%s, %s)", args[0], args[1]), nil
		}
		return fmt.Sprintf("mfl_zlib_deflate_decompress(%s)", args[0]), nil
	case "crc32":
		g.usesZlib = true
		return fmt.Sprintf("mfl_zlib_crc32(%s)", args[0]), nil
	case "image_decode":
		g.usesImage = true
		return fmt.Sprintf("mfl_image_decode(%s)", args[0]), nil
	case "image_free":
		g.usesImage = true
		return fmt.Sprintf("mfl_image_free(%s)", args[0]), nil
	case "image_width":
		g.usesImage = true
		return fmt.Sprintf("mfl_image_width(%s)", args[0]), nil
	case "image_height":
		g.usesImage = true
		return fmt.Sprintf("mfl_image_height(%s)", args[0]), nil
	case "image_channels":
		g.usesImage = true
		return fmt.Sprintf("mfl_image_channels(%s)", args[0]), nil
	case "image_pixels":
		g.usesImage = true
		return fmt.Sprintf("mfl_image_pixels(%s)", args[0]), nil
	case "image_resize":
		g.usesImage = true
		return fmt.Sprintf("mfl_image_resize(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "image_encode":
		g.usesImage = true
		return fmt.Sprintf("mfl_image_encode(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "image_diff":
		g.usesImage = true
		return fmt.Sprintf("mfl_image_diff(%s, %s)", args[0], args[1]), nil
	case "rand_bytes":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_rand(%s)", args[0]), nil
	case "sha256_bytes":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_sha256(%s)", args[0]), nil
	case "sha1_bytes":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_sha1(%s)", args[0]), nil
	case "md5_bytes":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_md5(%s)", args[0]), nil
	case "sha256_file":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_sha256_file(%s)", args[0]), nil
	case "sha1_file":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_sha1_file(%s)", args[0]), nil
	case "md5_file":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_md5_file(%s)", args[0]), nil
	case "hmac_sha256_bytes":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_hmac256(%s, %s)", args[0], args[1]), nil
	case "hkdf_sha256":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_hkdf(%s, %s, %s, %s)", args[0], args[1], args[2], args[3]), nil
	case "pbkdf2_sha256":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_pbkdf2(%s, %s, %s, %s)", args[0], args[1], args[2], args[3]), nil
	case "argon2d":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_argon2d(%s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5]), nil
	case "argon2i":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_argon2i(%s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5]), nil
	case "argon2id":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_argon2id(%s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5]), nil
	case "x25519_pub":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_x25519_pub(%s)", args[0]), nil
	case "x25519_shared":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_x25519_shared(%s, %s)", args[0], args[1]), nil
	case "ed25519_pub":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_ed25519_pub(%s)", args[0]), nil
	case "ed25519_sign":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_ed25519_sign(%s, %s)", args[0], args[1]), nil
	case "ed25519_verify":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_ed25519_verify(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "aes_gcm_encrypt":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_aes_gcm_enc(%s, %s, %s, %s)", args[0], args[1], args[2], args[3]), nil
	case "aes_gcm_decrypt":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_aes_gcm_dec(%s, %s, %s, %s)", args[0], args[1], args[2], args[3]), nil
	case "aes_cbc_encrypt":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_aes_cbc_enc(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "aes_cbc_decrypt":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_aes_cbc_dec(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "xeddsa_sign":
		g.usesXEdDSA = true
		return fmt.Sprintf("mfl_xeddsa_sign(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "xeddsa_verify":
		g.usesXEdDSA = true
		return fmt.Sprintf("mfl_xeddsa_verify(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "keccak256":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_keccak256(%s)", args[0]), nil
	case "secp256k1_pubkey":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_secp256k1_pubkey(%s)", args[0]), nil
	case "secp256k1_sign_recoverable":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_secp256k1_sign_recoverable(%s, %s)", args[0], args[1]), nil
	case "secp256k1_recover":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_secp256k1_recover(%s, %s)", args[0], args[1]), nil
	case "rsa_sign_pkcs1_sha256":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_rsa_sign_pkcs1_sha256(%s, %s)", args[0], args[1]), nil
	case "rsa_verify_pkcs1_sha256":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_rsa_verify_pkcs1_sha256(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "rsa_verify_jwk_sha256":
		g.usesCrypto = true
		return fmt.Sprintf("mfl_crypto_rsa_verify_jwk_sha256(%s, %s, %s, %s)", args[0], args[1], args[2], args[3]), nil
	case "has":
		ik, sk := g.mapKeyArgs(ex.Args[0], args[1])
		return fmt.Sprintf("mfl_map_has(%s, %s, %s)", args[0], ik, sk), nil
	case "delete":
		ik, sk := g.mapKeyArgs(ex.Args[0], args[1])
		return fmt.Sprintf("mfl_map_del(%s, %s, %s)", args[0], ik, sk), nil
	case "map_free":
		return fmt.Sprintf("mfl_map_free(%s)", args[0]), nil
	case "keys":
		return fmt.Sprintf("mfl_map_keys(%s)", args[0]), nil
	case "json":
		name, err := g.jsonSerializer(g.c.TypeString(g.curFn, ex.Args[0]))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s(%s)", name, args[0]), nil
	case "parse":
		// the witness (Args[1]) supplies the target type; its value is unused
		name, err := g.jsonParser(g.c.TypeString(g.curFn, ex.Args[1]))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("({ const char* _p = (%s); %s(&_p); })", args[0], name), nil
	case "http_body":
		return fmt.Sprintf("mfl_http_body(%s)", args[0]), nil
	case "to_upper":
		return fmt.Sprintf("mfl_to_upper(%s)", args[0]), nil
	case "to_lower":
		return fmt.Sprintf("mfl_to_lower(%s)", args[0]), nil
	case "trim":
		return fmt.Sprintf("mfl_trim(%s)", args[0]), nil
	case "contains":
		return fmt.Sprintf("mfl_contains(%s, %s)", args[0], args[1]), nil
	case "has_prefix":
		return fmt.Sprintf("mfl_has_prefix(%s, %s)", args[0], args[1]), nil
	case "json_valid":
		return fmt.Sprintf("mfl_json_valid(%s)", args[0]), nil
	case "has_suffix":
		return fmt.Sprintf("mfl_has_suffix(%s, %s)", args[0], args[1]), nil
	case "index":
		return fmt.Sprintf("mfl_index(%s, %s)", args[0], args[1]), nil
	case "substr":
		return fmt.Sprintf("mfl_substr(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "charat":
		return fmt.Sprintf("mfl_charat(%s, %s)", args[0], args[1]), nil
	case "replace":
		return fmt.Sprintf("mfl_replace(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "split":
		return fmt.Sprintf("mfl_split(%s, %s)", args[0], args[1]), nil
	case "join":
		return fmt.Sprintf("mfl_join(%s, %s)", args[0], args[1]), nil
	case "append":
		// &((T[1]){v})[0] yields a T* for any element type, including structs
		// (a plain &(T){v} would mis-init an aggregate field-by-field).
		ct := g.c.ElemCType(g.curFn, ex.Args[0])
		return fmt.Sprintf("mfl_append(%s, &((%s[1]){%s})[0], sizeof(%s))", args[0], ct, args[1], ct), nil
	case "sort":
		ct := g.c.ElemCType(g.curFn, ex.Args[0])
		lt, ok := map[string]string{
			"int64_t": "mfl_lt_i64", "double": "mfl_lt_f64", "char*": "mfl_lt_str",
		}[ct]
		if !ok {
			return "", fmt.Errorf("sort: element type %s has no ordering — use sort_by(xs, less) and say how to compare them", ct)
		}
		return fmt.Sprintf("mfl_sort_copy(%s, sizeof(%s), %s, NULL)", args[0], ct, lt), nil
	case "sort_by":
		ct := g.c.ElemCType(g.curFn, ex.Args[0])
		cmp := g.sortComparator(ct)
		id := g.tmpID
		g.tmpID++
		// The closure is materialized into a local so its address stays valid for
		// the duration of the sort; the comparator reads it back out of ctx.
		return fmt.Sprintf("({ mfl_closure _sc%d = %s; mfl_sort_copy(%s, sizeof(%s), %s, &_sc%d); })",
			id, args[1], args[0], ct, cmp, id), nil
	case "copy":
		// The kind check comes first because `typeStringSlot` renders neither a
		// closure nor a channel — both fall through to "int", which would make
		// `copy(f)` on a closure look like copying a scalar and hand back the
		// same closure with no complaint. A struct FIELD of function type does
		// carry its written type, so the recursion below catches those.
		switch g.c.NodeCType(g.curFn, ex.Args[0]) {
		case "mfl_closure":
			return "", fmt.Errorf("copy: a function value captures its environment by reference; copying it would not copy what it captured")
		case "mfl_chan*":
			return "", fmt.Errorf("copy: a channel is a rendezvous, not a value — copying one would give you a second handle to the same queue, which is what you already have")
		}
		ts := g.c.TypeString(g.curFn, ex.Args[0])
		fn, err := g.deepCopier(ts)
		if err != nil {
			return "", err
		}
		if fn == "" {
			// a scalar or a string: the value already is its own copy
			return args[0], nil
		}
		return fmt.Sprintf("%s(%s)", fn, args[0]), nil
	case "freeze":
		// freeze(v) -> v with its arena-backed payload copied into the MAIN
		// arena, so `go` arguments can share the pointer instead of
		// deep-copying (issue #873). Same rejection as copy for function
		// values: a closure's captures live behind env boxes this cannot see.
		if g.c.NodeCType(g.curFn, ex.Args[0]) == "mfl_closure" {
			return "", fmt.Errorf("freeze: a function value captures its environment by reference; freezing it would not freeze what it captured")
		}
		return g.freezeValue(g.c.TypeString(g.curFn, ex.Args[0]), args[0])
	case "sleep":
		return fmt.Sprintf("mfl_sleep(%s)", args[0]), nil
	case "exit":
		return fmt.Sprintf("mfl_exit(%s)", args[0]), nil
	case "flush":
		return "mfl_flush()", nil
	case "arena_reset":
		return "mfl_arena_reset()", nil
	case "escape":
		// copy one value into the enclosing arena so it survives the block
		if len(g.arenaStack) == 0 {
			return "", fmt.Errorf("escape: only valid inside an arena { } block (there is nothing to escape from)")
		}
		parent := g.arenaStack[len(g.arenaStack)-1]
		ct := g.c.NodeCType(g.curFn, ex.Args[0])
		switch ct {
		case "char*":
			return fmt.Sprintf("mfl_escape_str(_sp%d, %s)", parent, args[0]), nil
		case "mfl_bytes":
			return fmt.Sprintf("mfl_escape_bytes(_sp%d, %s)", parent, args[0]), nil
		case "int64_t", "double", "int":
			// a scalar holds no arena pointer: escaping it is a no-op, and
			// accepting it keeps generic helper code compiling
			return args[0], nil
		}
		return "", fmt.Errorf("escape: v1 supports string, bytes and scalars (got %s) — build the result as a string (e.g. json()/join()) before escaping it", ct)
	case "raw_mode":
		g.usesTTY = true
		return fmt.Sprintf("mfl_raw_mode(%s)", args[0]), nil
	case "read_key":
		g.usesTTY = true
		return "mfl_read_key()", nil
	case "base64_encode":
		return fmt.Sprintf("mfl_base64_encode(%s)", args[0]), nil
	case "base64_decode":
		return fmt.Sprintf("mfl_base64_decode(%s)", args[0]), nil
	case "base64_encode_bytes":
		return fmt.Sprintf("mfl_base64_encode_bytes(%s)", args[0]), nil
	case "base64_decode_bytes":
		return fmt.Sprintf("mfl_base64_decode_bytes(%s)", args[0]), nil
	case "url_encode":
		return fmt.Sprintf("mfl_url_encode(%s)", args[0]), nil
	case "url_decode":
		return fmt.Sprintf("mfl_url_decode(%s)", args[0]), nil
	case "sha256":
		return fmt.Sprintf("mfl_sha256(%s)", args[0]), nil
	case "hmac_sha256":
		return fmt.Sprintf("mfl_hmac_sha256(%s, %s)", args[0], args[1]), nil
	case "sqlite_open":
		g.usesSQLite = true
		return fmt.Sprintf("mfl_sqlite_open(%s)", args[0]), nil
	case "sqlite_exec":
		g.usesSQLite = true
		if len(args) == 3 {
			return fmt.Sprintf("mfl_sqlite_exec_p(%s, %s, %s)", args[0], args[1], args[2]), nil
		}
		return fmt.Sprintf("mfl_sqlite_exec(%s, %s)", args[0], args[1]), nil
	case "sqlite_query":
		g.usesSQLite = true
		if len(args) == 3 {
			return fmt.Sprintf("mfl_sqlite_query_p(%s, %s, %s)", args[0], args[1], args[2]), nil
		}
		return fmt.Sprintf("mfl_sqlite_query(%s, %s)", args[0], args[1]), nil
	case "sqlite_errmsg":
		g.usesSQLite = true
		return fmt.Sprintf("mfl_sqlite_errmsg(%s)", args[0]), nil
	case "sqlite_close":
		g.usesSQLite = true
		return fmt.Sprintf("mfl_sqlite_close(%s)", args[0]), nil
	case "regex_match":
		g.usesRegex = true
		return fmt.Sprintf("mfl_regex_match(%s, %s)", args[0], args[1]), nil
	case "regex_find":
		g.usesRegex = true
		return fmt.Sprintf("mfl_regex_find(%s, %s)", args[0], args[1]), nil
	case "regex_replace":
		g.usesRegex = true
		return fmt.Sprintf("mfl_regex_replace(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "regex_groups":
		g.usesRegex = true
		return fmt.Sprintf("mfl_regex_groups(%s, %s)", args[0], args[1]), nil
	case "str":
		switch g.c.NodeKind(g.curFn, ex.Args[0]) {
		case KFloat:
			return fmt.Sprintf("mfl_str_d(%s)", args[0]), nil
		case KBool:
			return fmt.Sprintf("mfl_str_b(%s)", args[0]), nil
		case KString:
			return args[0], nil
		}
		return fmt.Sprintf("mfl_str_i(%s)", args[0]), nil
	case "int":
		return fmt.Sprintf("((int64_t)(%s))", args[0]), nil
	case "float":
		return fmt.Sprintf("((double)(%s))", args[0]), nil
	case "f64_bits":
		return fmt.Sprintf("mfl_f64_bits((double)(%s))", args[0]), nil
	case "ult", "umulh":
		return fmt.Sprintf("mfl_%s(%s, %s)", ex.Callee, args[0], args[1]), nil
	case "udiv", "urem":
		suffix := ""
		if g.safe {
			suffix = "_chk"
		}
		return fmt.Sprintf("mfl_%s%s(%s, %s)", ex.Callee, suffix, args[0], args[1]), nil
	case "ushr":
		return fmt.Sprintf("mfl_ushr(%s, %s)", args[0], args[1]), nil
	case "f64_from_bits":
		return fmt.Sprintf("mfl_f64_from_bits((int64_t)(%s))", args[0]), nil
	case "sin", "cos", "tan", "asin", "acos", "atan", "exp", "log", "log2", "log10", "sqrt", "cbrt", "floor", "ceil", "round", "trunc", "abs":
		g.usesMath = true
		fn := ex.Callee
		if fn == "abs" {
			fn = "fabs"
		}
		return fmt.Sprintf("mfl_math_%s((double)(%s))", fn, args[0]), nil
	case "pow", "atan2", "fmod", "hypot":
		g.usesMath = true
		return fmt.Sprintf("mfl_math_%s((double)(%s), (double)(%s))", ex.Callee, args[0], args[1]), nil
	case "pi":
		g.usesMath = true
		return "mfl_math_pi()", nil
	case "noise2":
		g.usesNoise = true
		return fmt.Sprintf("mfl_noise2((double)(%s), (double)(%s))", args[0], args[1]), nil
	case "noise3":
		g.usesNoise = true
		return fmt.Sprintf("mfl_noise3((double)(%s), (double)(%s), (double)(%s))", args[0], args[1], args[2]), nil
	case "alloc":
		return fmt.Sprintf("mfl_raw_alloc(%s)", args[0]), nil
	case "free":
		return fmt.Sprintf("mfl_raw_free(%s)", args[0]), nil
	case "madvise_free":
		return fmt.Sprintf("mfl_madvise_free(%s, %s)", args[0], args[1]), nil
	case "poke_f32", "poke_f64":
		return fmt.Sprintf("mfl_%s(%s, %s, %s)", ex.Callee, args[0], args[1], args[2]), nil
	case "poke_i8", "poke_i16", "poke_i32", "poke_i64", "poke_u8", "poke_u16", "poke_u32", "poke_u64", "poke_ptr":
		return fmt.Sprintf("mfl_%s(%s, %s, %s)", ex.Callee, args[0], args[1], args[2]), nil
	case "peek_f32", "peek_f64":
		return fmt.Sprintf("mfl_%s(%s, %s)", ex.Callee, args[0], args[1]), nil
	case "peek_i8", "peek_i16", "peek_i32", "peek_i64", "peek_u8", "peek_u16", "peek_u32", "peek_u64", "peek_ptr":
		return fmt.Sprintf("mfl_%s(%s, %s)", ex.Callee, args[0], args[1]), nil
	case "dot_i8":
		return fmt.Sprintf("mfl_dot_i8(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "dot_q8":
		return fmt.Sprintf("mfl_dot_q8(%s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5]), nil
	case "matmul_q8_batch":
		return fmt.Sprintf("mfl_matmul_q8_batch(%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7], args[8], args[9], args[10]), nil
	case "dot_q4":
		return fmt.Sprintf("mfl_dot_q4(%s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5]), nil
	case "dot_q2":
		return fmt.Sprintf("mfl_dot_q2(%s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5]), nil
	case "matmul_q4_batch":
		return fmt.Sprintf("mfl_matmul_q4_batch(%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7], args[8], args[9], args[10]), nil
	case "matmul_q2_batch":
		return fmt.Sprintf("mfl_matmul_q2_batch(%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7], args[8], args[9], args[10]), nil
	case "dot_f32":
		return fmt.Sprintf("mfl_dot_f32(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "axpy_f32":
		return fmt.Sprintf("mfl_axpy_dispatch_f32(%s, %s, %s, %s)", args[0], args[1], args[2], args[3]), nil
	case "matmul_f32":
		return fmt.Sprintf("mfl_matmul_f32(%s, %s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5], args[6]), nil
	case "gemm_f32":
		return fmt.Sprintf("mfl_gemm_f32(%s, %s, %s, %s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7], args[8]), nil
	case "attn_causal_fwd_f32":
		return fmt.Sprintf("mfl_attn_causal_fwd_f32(%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7], args[8], args[9], args[10]), nil
	case "attn_causal_bwd_f32":
		return fmt.Sprintf("mfl_attn_causal_bwd_f32(%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7], args[8], args[9], args[10], args[11], args[12], args[13]), nil
	case "rmsnorm_fwd_f32":
		return fmt.Sprintf("mfl_rmsnorm_fwd_f32(%s, %s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5], args[6]), nil
	case "rmsnorm_bwd_f32":
		return fmt.Sprintf("mfl_rmsnorm_bwd_f32(%s, %s, %s, %s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7], args[8]), nil
	case "silu_mul_f32":
		return fmt.Sprintf("mfl_silu_mul_f32(%s, %s, %s, %s)", args[0], args[1], args[2], args[3]), nil
	case "silu_mul_bwd_f32":
		return fmt.Sprintf("mfl_silu_mul_bwd_f32(%s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5]), nil
	case "softmax_xent_f32":
		return fmt.Sprintf("mfl_softmax_xent_f32(%s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5]), nil
	case "conv2d_f32":
		return fmt.Sprintf("mfl_conv2d_f32(%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7], args[8], args[9], args[10], args[11]), nil
	case "add_vec_spatial_f32":
		return fmt.Sprintf("mfl_add_vec_spatial_f32(%s, %s, %s, %s)", args[0], args[1], args[2], args[3]), nil
	case "transpose_chw_f32":
		return fmt.Sprintf("mfl_transpose_chw_f32(%s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4]), nil
	case "transpose_add_chw_f32":
		return fmt.Sprintf("mfl_transpose_add_chw_f32(%s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5]), nil
	case "geglu_f32":
		return fmt.Sprintf("mfl_geglu_dispatch_f32(%s, %s, %s, %s)", args[0], args[1], args[2], args[3]), nil
	case "concat_chw_f32":
		return fmt.Sprintf("mfl_concat_chw_f32(%s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5]), nil
	case "layer_norm_batch_f32":
		return fmt.Sprintf("mfl_layer_norm_batch_f32(%s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5]), nil
	case "ocl_sync":
		return "mfl_ocl_sync_f32()", nil
	case "ocl_release":
		return "mfl_ocl_release_f32()", nil
	case "prof_print":
		return "mfl_prof_print()", nil
	case "group_norm_f32":
		return fmt.Sprintf("mfl_group_norm_f32(%s, %s, %s, %s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7], args[8]), nil
	case "group_norm_silu_f32":
		return fmt.Sprintf("mfl_group_norm_silu_f32(%s, %s, %s, %s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7], args[8]), nil
	case "attention_f32":
		return fmt.Sprintf("mfl_attention_f32(%s, %s, %s, %s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7], args[8]), nil
	case "attention_causal_f32":
		return fmt.Sprintf("mfl_attention_causal_f32(%s, %s, %s, %s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7], args[8]), nil
	case "silu_f32":
		return fmt.Sprintf("mfl_silu_f32(%s, %s)", args[0], args[1]), nil
	case "ocl_init":
		return "mfl_ocl_init_wrapper()", nil
	case "poke_bytes":
		return fmt.Sprintf("mfl_bytes_poke(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "ptr_bytes":
		return fmt.Sprintf("mfl_ptr_bytes(%s, %s)", args[0], args[1]), nil
	case "ptr_str":
		return fmt.Sprintf("mfl_ptr_str(%s)", args[0]), nil
	case "dial":
		g.usesNet = true
		return fmt.Sprintf("mfl_dial(%s, %s)", args[0], args[1]), nil
	case "listen":
		g.usesNet = true
		return fmt.Sprintf("mfl_listen(%s)", args[0]), nil
	case "listen_on":
		g.usesNet = true
		return fmt.Sprintf("mfl_listen_on(%s, %s)", args[0], args[1]), nil
	case "accept":
		g.usesNet = true
		return fmt.Sprintf("mfl_accept(%s)", args[0]), nil
	case "peer_addr":
		g.usesNet = true
		return fmt.Sprintf("mfl_peer_addr(%s)", args[0]), nil
	case "sock_reset":
		g.usesNet = true
		return fmt.Sprintf("mfl_sock_reset(%s)", args[0]), nil
	case "sock_shutdown":
		g.usesNet = true
		return fmt.Sprintf("mfl_sock_shutdown(%s, %s)", args[0], args[1]), nil
	case "socket_timeout":
		g.usesNet = true
		return fmt.Sprintf("mfl_socket_timeout(%s, %s)", args[0], args[1]), nil
	case "udp_socket":
		g.usesNet = true
		return fmt.Sprintf("mfl_udp_socket(%s)", args[0]), nil
	case "udp_sendto":
		g.usesNet = true
		return fmt.Sprintf("mfl_udp_sendto(%s, %s, %s, %s)", args[0], args[1], args[2], args[3]), nil
	case "read":
		g.usesNet = true
		return fmt.Sprintf("mfl_read(%s)", args[0]), nil
	case "read_bytes":
		g.usesNet = true
		return fmt.Sprintf("mfl_read_bytes(%s)", args[0]), nil
	case "read_bytes_exact":
		g.usesNet = true
		return fmt.Sprintf("mfl_read_bytes_exact(%s, %s)", args[0], args[1]), nil
	case "write":
		g.usesNet = true
		return fmt.Sprintf("mfl_write(%s, %s)", args[0], args[1]), nil
	case "close":
		if g.c.NodeKind(g.curFn, ex.Args[0]) == KChan {
			return fmt.Sprintf("mfl_chan_close(%s)", args[0]), nil
		}
		g.usesNet = true
		return fmt.Sprintf("mfl_close(%s)", args[0]), nil
	case "chan_free":
		if g.safe {
			return fmt.Sprintf("mfl_chan_free_chk(%s)", args[0]), nil
		}
		return fmt.Sprintf("mfl_chan_free(%s)", args[0]), nil
	case "input":
		return "mfl_input()", nil
	case "read_stdin":
		return "mfl_read_stdin()", nil
	case "args":
		return "mfl_args()", nil
	case "env":
		return fmt.Sprintf("mfl_env(%s)", args[0]), nil
	case "now":
		return "mfl_now()", nil
	case "now_ms":
		return "mfl_now_ms()", nil
	case "mono_ns":
		return "mfl_mono_ns()", nil
	case "time_fields":
		return fmt.Sprintf("mfl_time_fields(%s)", args[0]), nil
	case "time_format":
		return fmt.Sprintf("mfl_time_format(%s, %s)", args[0], args[1]), nil
	case "time_format_utc":
		return fmt.Sprintf("mfl_time_format_utc(%s, %s)", args[0], args[1]), nil
	case "time_make":
		return fmt.Sprintf("mfl_time_make(%s, %s, %s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5]), nil
	case "parse_int":
		return fmt.Sprintf("mfl_parse_int(%s)", args[0]), nil
	case "parse_float":
		return fmt.Sprintf("mfl_parse_float(%s)", args[0]), nil
	case "read_file":
		return fmt.Sprintf("mfl_read_file(%s)", args[0]), nil
	case "read_file_bytes":
		return fmt.Sprintf("mfl_read_file_bytes(%s)", args[0]), nil
	case "read_file_at":
		return fmt.Sprintf("mfl_read_file_at(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "write_bytes":
		g.usesNet = true
		return fmt.Sprintf("mfl_write_bytes(%s, %s)", args[0], args[1]), nil
	case "write_file":
		return fmt.Sprintf("mfl_write_file(%s, %s)", args[0], args[1]), nil
	case "write_file_at":
		return fmt.Sprintf("mfl_write_file_at(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "write_file_bytes":
		return fmt.Sprintf("mfl_write_file_bytes(%s, %s)", args[0], args[1]), nil
	case "write_file_raw":
		return fmt.Sprintf("mfl_write_file_raw(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "read_file_raw":
		return fmt.Sprintf("mfl_read_file_raw(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "rename":
		return fmt.Sprintf("mfl_rename_file(%s, %s)", args[0], args[1]), nil
	case "remove":
		return fmt.Sprintf("mfl_remove_file(%s)", args[0]), nil
	case "list_dir":
		return fmt.Sprintf("mfl_list_dir(%s)", args[0]), nil
	case "system":
		return fmt.Sprintf("mfl_system(%s)", args[0]), nil
	case "mkdir":
		return fmt.Sprintf("mfl_mkdir(%s)", args[0]), nil
	case "is_dir":
		return fmt.Sprintf("mfl_is_dir(%s)", args[0]), nil
	case "file_size":
		return fmt.Sprintf("mfl_file_size(%s)", args[0]), nil
	case "is_symlink":
		return fmt.Sprintf("mfl_is_symlink(%s)", args[0]), nil
	case "fsync":
		return fmt.Sprintf("mfl_fsync(%s)", args[0]), nil
	case "proc_spawn":
		return fmt.Sprintf("mfl_proc_spawn(%s)", args[0]), nil
	case "proc_write":
		return fmt.Sprintf("mfl_proc_write(%s, %s)", args[0], args[1]), nil
	case "proc_close_stdin":
		return fmt.Sprintf("mfl_proc_close_stdin(%s)", args[0]), nil
	case "proc_read_line":
		return fmt.Sprintf("mfl_proc_read_line(%s)", args[0]), nil
	case "proc_kill":
		return fmt.Sprintf("mfl_proc_kill(%s)", args[0]), nil
	case "proc_wait":
		return fmt.Sprintf("mfl_proc_wait(%s)", args[0]), nil
	case "https_get":
		g.usesTLS = true
		return fmt.Sprintf("mfl_https_get(%s)", args[0]), nil
	case "https_post":
		g.usesTLS = true
		return fmt.Sprintf("mfl_https_post(%s, %s)", args[0], args[1]), nil
	case "wss_open":
		g.usesWSS = true
		if len(args) == 2 {
			return fmt.Sprintf("mfl_wss_open_h(%s, %s)", args[0], args[1]), nil
		}
		return fmt.Sprintf("mfl_wss_open(%s)", args[0]), nil
	case "wss_send":
		g.usesWSS = true
		return fmt.Sprintf("mfl_wss_send(%s, %s)", args[0], args[1]), nil
	case "wss_recv":
		g.usesWSS = true
		return fmt.Sprintf("mfl_wss_recv(%s)", args[0]), nil
	case "wss_send_bin":
		g.usesWSS = true
		return fmt.Sprintf("mfl_wss_send_bin(%s, %s)", args[0], args[1]), nil
	case "wss_recv_bin":
		g.usesWSS = true
		return fmt.Sprintf("mfl_wss_recv_bin(%s)", args[0]), nil
	case "wss_close":
		g.usesWSS = true
		return fmt.Sprintf("mfl_wss_close(%s)", args[0]), nil
	case "ws_open":
		g.usesWS = true
		if len(args) == 2 {
			return fmt.Sprintf("mfl_ws_open_h(%s, %s)", args[0], args[1]), nil
		}
		return fmt.Sprintf("mfl_ws_open(%s)", args[0]), nil
	case "ws_send":
		g.usesWS = true
		return fmt.Sprintf("mfl_ws_send(%s, %s)", args[0], args[1]), nil
	case "ws_recv":
		g.usesWS = true
		return fmt.Sprintf("mfl_ws_recv(%s)", args[0]), nil
	case "ws_send_bin":
		g.usesWS = true
		return fmt.Sprintf("mfl_ws_send_bin(%s, %s)", args[0], args[1]), nil
	case "ws_recv_bin":
		g.usesWS = true
		return fmt.Sprintf("mfl_ws_recv_bin(%s)", args[0]), nil
	case "ws_close":
		g.usesWS = true
		return fmt.Sprintf("mfl_ws_close(%s)", args[0]), nil
	case "tls_client_fd":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_client_fd(%s, %s)", args[0], args[1]), nil
	case "tls_client_fd_ca":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_client_fd_ca(%s, %s, %s)", args[0], args[1], args[2]), nil
	case "tls_client_fd_pin":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_client_fd_pin(%s, %s)", args[0], args[1]), nil
	case "tls_session_get":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_session_get(%s)", args[0]), nil
	case "tls_session_reused":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_session_reused(%s)", args[0]), nil
	case "tls_client_fd_resume":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_client_fd_resume(%s, %s, %s, %s)", args[0], args[1], args[2], args[3]), nil
	case "tls_peer_cert_der":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_peer_cert_der(%s)", args[0]), nil
	case "tls_error":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_error(%s)", args[0]), nil
	case "tls_server_ctx":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_server_ctx(%s, %s)", args[0], args[1]), nil
	case "tls_accept":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_accept(%s, %s)", args[0], args[1]), nil
	case "tls_read":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_read_str(%s)", args[0]), nil
	case "tls_read_bytes":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_read_bytes_h(%s)", args[0]), nil
	case "tls_write":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_write_str(%s, %s)", args[0], args[1]), nil
	case "tls_write_bytes":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_write_bytes_h(%s, %s)", args[0], args[1]), nil
	case "tls_close":
		g.usesTLS = true
		return fmt.Sprintf("mfl_tls_close_h(%s)", args[0]), nil
	case "print", "println", "eprint", "eprintln":
		return "", fmt.Errorf("print/println/eprint/eprintln may only be used as a statement")
	}
	if !g.c.IsTopFunc(ex.Callee) {
		// a function-valued local variable, called by name
		params, ret := g.c.VarFuncSig(g.curFn, ex.Callee)
		return g.closureCall(g.varRef(ex.Callee), params, ret, args), nil
	}
	cname := g.c.CalleeCName(g.curFn, ex)
	inst := g.c.CalleeInst(g.curFn, ex)
	if g.c.SrcFunc(inst).Variadic {
		nfixed := len(g.c.SrcFunc(inst).Params) - 1
		call := append([]string{}, args[:nfixed]...)
		if ex.Spread {
			call = append(call, args[nfixed]) // pass the spread slice directly
		} else {
			// build a slice from the trailing arguments
			ect := g.c.ParamElemCType(inst, nfixed)
			id := g.tmpID
			g.tmpID++
			var b strings.Builder
			fmt.Fprintf(&b, "({ mfl_slice _v%d = {0};", id)
			for _, a := range args[nfixed:] {
				fmt.Fprintf(&b, " _v%d = mfl_append(_v%d, &((%s[1]){%s})[0], sizeof(%s));", id, id, ect, a, ect)
			}
			fmt.Fprintf(&b, " _v%d; })", id)
			call = append(call, b.String())
		}
		return fmt.Sprintf("%s(%s)", cname, strings.Join(call, ", ")), nil
	}
	return fmt.Sprintf("%s(%s)", cname, strings.Join(args, ", ")), nil
}

// closureCall invokes a function value: cast its fn pointer to the right
// signature and pass the environment as the leading argument.
func (g *cgen) closureCall(clos string, paramCTypes []string, retCType string, args []string) string {
	id := g.tmpID
	g.tmpID++
	fnSig := "(void*"
	for _, p := range paramCTypes {
		fnSig += ", " + p
	}
	fnSig += ")"
	callArgs := fmt.Sprintf("_c%d.env", id)
	for _, a := range args {
		callArgs += ", " + a
	}
	return fmt.Sprintf("({ mfl_closure _c%d = %s; ((%s(*)%s)_c%d.fn)(%s); })", id, clos, retCType, fnSig, id, callArgs)
}
