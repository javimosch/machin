# C shims — calling platform frameworks from MFL

machin's `extern` blocks speak plain C: functions, scalars, by-value structs,
opaque pointers, and `cb(...)` callbacks (a captureless MFL function passed as
a raw C function pointer). That covers libc and C libraries directly — raylib,
sqlite, OpenSSL, zlib — with no shim at all.

It does **not** cover APIs that only exist as Objective-C, Swift, or C++.
On macOS that is most of the interesting system surface: **ScreenCaptureKit**,
**AVFoundation**, AppKit, Metal, and the Swift-only frameworks. The recipe for
those is a small **C-ABI shim**: a `.m`/`.mm` file that wraps the framework in
`extern "C"` functions, compiled into a static library, declared in an MFL
`extern` block. machin never sees Objective-C — the shim is just another C
library, linked with the usual `cflags`/`link`/`--ldflags` machinery.

The callback half of the recipe — getting events *back* into MFL when the
framework calls you on its own threads — is covered by
`ffi_foreign_thread_test.go`, which exercises exactly that path with a real
compiled shim: a `shim.c` built into `libshimcb.a` and linked through the
extern block's `link`, minus only the `-framework` flag (which exists on
macOS alone). The framework-side code can't run on CI's Linux runners, but
the machin-side mechanics are identical on every platform.

## 1. Write the shim

The shim has one job: translate between the framework's object/block/delegate
world and C's function-pointer world. ObjC completion-handler **blocks** and
**delegates** are not C function pointers, so the shim keeps a small registry
and bridges them.

```objc
// sckshim.m — ScreenCaptureKit: enumerate displays, report the count.
// Build: clang -O2 -fobjc-arc -c sckshim.m -o sckshim.o \
//          -framework ScreenCaptureKit -framework Foundation
//        libtool -static -o libsckshim.a sckshim.o
#import <ScreenCaptureKit/ScreenCaptureKit.h>

typedef void (*displays_cb)(void* ctx, int64_t count);

static displays_cb g_cb;
static void* g_ctx;

void sck_list_displays(void* ctx, displays_cb cb) {
    g_cb = cb;
    g_ctx = ctx;
    [SCShareableContent getShareableContentWithCompletionHandler:
        ^(SCShareableContent* content, NSError* error) {
            if (g_cb) g_cb(g_ctx, (int64_t)content.displays.count);
        }];
}
```

Rules of thumb for the shim:

- Export only `extern "C"` functions (in `.m`, wrap them or compile as C++ and
  use `extern "C"` — never let an ObjC name reach the linker).
- Pass context explicitly (`void* ctx`) — the MFL side sends `0`/`ptr` values,
  the shim may use the pointer for its own registry if it needs more than one
  outstanding callback.
- The shim **owns** Objective-C objects. If it stores an `SCStream` or a
  delegate in a property/ivar, ARC keeps it alive; MFL only ever holds the
  raw pointer value (`ptr`, an `int`) and must not dereference it.
- Copy any string the framework hands you into storage the callback owns —
  `NSString` pointers die with the autorelease pool of the callback's queue.

## 2. Link it

```sh
clang -O2 -fobjc-arc -c sckshim.m -o sckshim.o \
    -framework ScreenCaptureKit -framework Foundation \
    -framework CoreMedia -framework CoreVideo
libtool -static -o libsckshim.a sckshim.o
```

Then build the MFL program. `link "name"` emits `-lname`, so the archive goes
in a `-L` directory; `-framework` is a *linker* flag, not a `-l` library, so it
travels on `--ldflags` (or an extern `cflags`, which the `cc` driver also
accepts):

```go
extern "sckshim" {
    cflags "-I/path/to/shim"        // where sckshim.h lives
    link "sckshim"                  // -lsckshim, found via --ldflags -L
    fn sck_list_displays(ptr, cb(ptr, int))
}

var q = make(chan int)   // package global: captureless callbacks can't
                         // capture locals, so shared state lives here

func main() {
    sck_list_displays(0, func(ctx, n) { q <- n })
    println("displays:", <-q)
}
```

```sh
machin build app.mfl -o app \
    --cflags "-I/path/to/shim" \
    --ldflags "-L/path/to/shim -framework ScreenCaptureKit -framework Foundation -framework CoreMedia -framework CoreVideo"
```

Keep machine-specific paths out of the source (`--cflags`/`--ldflags`), the
same rule as every other vendored library.

## 3. Callbacks from non-machin threads

Frameworks deliver events on their own dispatch queues — **threads machin
never created**. Passing an MFL function as a `cb(...)` argument hands the C
side a raw function pointer, and it fires correctly on whatever thread calls
it (verified by `ffi_foreign_thread_test.go`: a pthread shim invokes the
callback, the callback allocates, returns a value, and sends on a channel).

The mechanics, and the rules that follow:

- **Captureless only.** The literal (or a top-level function name) must not
  capture locals — a raw C fn pointer has no env slot. Shared state goes in
  **package globals**: `var q = make(chan int)` is reachable from a
  captureless literal.
- **Allocations land in the main arena.** `mfl_arena_cur` is `_Thread_local`
  and unset on a foreign thread, so the first allocation pins that thread to
  `mfl_main_arena` — the *same* arena the main goroutine uses. Light allocation
  inside a callback is fine; heavy allocation racing main-thread allocation is
  a data race on the arena free-list. Marshal bulk work back through a
  channel and allocate on an MFL goroutine instead.
- **Channels are safe across the boundary — on a *different* thread.** Send,
  recv, and close are pthread-mutex protected and payloads are malloc'd
  (stable across arenas), so `q <- v` from a foreign-thread callback is the
  recommended way to get data back into MFL; an unbounded send never blocks
  and a receive on the MFL side parks the goroutine until the framework
  delivers. **But the sender and receiver must be different threads**: a
  channel node is tagged with its sender's per-thread serial (#673) and a
  receiver refuses its own nodes, so a callback the C side invokes
  *synchronously on the calling thread* that does `q <- v` deadlocks the
  later `<-q` on that same thread. Async framework callbacks take the working
  path; for a synchronous delegate use the callback's return value or a
  package-global instead of a channel hop (or have the shim hop threads).
- **Strings are call-scoped.** A `cb(string)` parameter is a `const char*`
  into MFL arena memory — valid for the duration of the call. If the callback
  needs it later, copy it (send it over the channel — channel payloads are
  deep-copied). A `string` *result* is copied by MFL automatically.
- **`ptr`/`int` carries opaque objects.** An Objective-C object pointer is
  just a pointer: declare it `ptr` (or `int`) end to end. The shim owns the
  object's lifetime (ARC); MFL holds the value, never dereferences it.
- **Panics are fatal.** A panic inside a foreign-thread callback
  (divide-by-zero, an out-of-bounds under `--safe`, an explicit `panic`)
  prints `panic: ...` and `exit(1)`s the whole process — the `mfl_trap`
  longjmp only exists on MFL goroutines/host calls (and only in library
  builds), so there is nothing to catch it. Keep callback bodies total:
  marshal raw values out, validate on the MFL side.
- **Async means waiting.** The framework calls back *later*, possibly after
  `main` would have returned. Park on a channel receive (or keep the run loop
  alive) — do not expect the callback to have fired when the registering call
  returns.

A top-level function name works as a callback too (`sck_list_displays(0,
on_displays)` where `func on_displays(ctx, n) { ... }`), which reads better
than an inline literal for anything non-trivial.

## 4. The three frameworks from #853

- **ScreenCaptureKit** (macOS 12.3+; screen recording needs the TCC
  ScreenCapture permission): `SCShareableContent` for displays/windows,
  `SCStream` + `SCStreamOutput`/`SCStreamDelegate` for frames. Everything is
  completion-handler blocks or delegate callbacks on private queues — the
  block→C-fn-pointer bridge above is required. Frames arrive as
  `CMSampleBuffer`s; the shim extracts `CVPixelBuffer`s and hands MFL a `ptr`
  plus geometry ints (copying pixels is the shim's job — MFL has no
  CoreVideo surface).
- **Accessibility**: mostly *already C* — `AXUIElement*`, `AXObserver`, and
  the ApplicationServices C API take plain C function pointers
  (`AXObserverCallback` is `void (*)(AXObserver*, AXUIElementRef, CFStringRef,
  CFDictionaryRef)`). Try a **direct extern** first
  (`cflags "-framework ApplicationServices"`, `link` nothing — the framework
  flag does the work); shim only the pieces that are ObjC-only. `CFStringRef`
  params map to `ptr`; the shim should copy them to `char*` before calling
  back, since CoreFoundation objects are not NUL-terminated C strings.
- **AVFoundation**: `AVCaptureSession`, `AVCaptureDevice`,
  `AVCaptureVideoDataOutput` are Objective-C with delegate protocols — full
  shim territory. The delegate's `captureOutput:didOutputSampleBuffer:` maps
  cleanly onto `cb(ptr ctx, ptr pixelBuffer, int64_t pts)`; retain the session
  in the shim and expose `av_start`/`av_stop`/`av_release`.

None of the framework-side code paths can be exercised by machin's CI (they
need a Mac and, for ScreenCaptureKit, a real display + TCC grant), so the
recipe above is a documented pattern, not a tested one — the *machin* side
(foreign-thread `cb(...)` dispatch, channel marshaling, arena behavior) is
what `ffi_foreign_thread_test.go` pins down.
