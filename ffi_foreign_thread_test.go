package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The macOS-frameworks recipe (docs/LANGUAGE.md) tells shim authors to queue
// results produced on a framework-owned thread and have machin poll for them,
// instead of calling into machin from a foreign thread. Pin that pattern: a C
// shim delivers on its own pthread and machin reads the result by polling
// (Refs #853).
func TestFFIForeignThreadPollPattern(t *testing.T) {
	dir := t.TempDir()
	hdr := `#include <pthread.h>
static volatile long shim_slot = -1;
static pthread_t shim_th;
static void* shim_work(void* a){ (void)a; shim_slot = 42; return 0; }
static void shim_start(void){ pthread_create(&shim_th, 0, shim_work, 0); }
static long shim_poll(void){ pthread_join(shim_th, 0); return shim_slot; }
`
	if err := os.WriteFile(filepath.Join(dir, "shim.h"), []byte(hdr), 0o644); err != nil {
		t.Fatal(err)
	}
	prog, err := ParseProgram([]string{
		`extern "shim" { cflags "-I` + dir + ` -lpthread" header "shim.h" fn shim_start() fn shim_poll() int }`,
		`func main(){ shim_start(); println("got", shim_poll()) }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out != "got 42\n" {
		t.Fatalf("got %q, want \"got 42\\n\"", out)
	}
}

// deliver events on their own dispatch queues — threads machin never created.
// An MFL `cb(...)` extern parameter degenerates to a raw C fn pointer, so a C
// shim can hand it to the framework and the callback fires on whatever thread
// the framework chooses. This test proves that path end to end with a REAL
// compiled shim: shim.c is built into libshimcb.a and linked through the
// extern block's `link` (the same shape as the docs/FFI-SHIM.md recipe, minus
// `-framework`, which only exists on macOS). The pthread worker invokes the
// callback off the main thread; inside it the MFL side allocates (its
// _Thread_local arena pointer is unset on foreign threads, so allocations land
// in the shared main arena), returns a value through a second cb, and hands
// work back through a channel (channel ops are pthread-mutex protected, so a
// send from a foreign thread is safe).
func TestFFICallbackFromForeignThread(t *testing.T) {
	dir := t.TempDir()
	hdr := `#include <stdint.h>
void mfl_shim_init(void);
int64_t mfl_shim_call_on_thread(void (*cb)(int64_t), int64_t n);
int64_t mfl_shim_call_ret(int64_t (*cb)(int64_t), int64_t n);
`
	shim := `#include "shim.h"
#include <pthread.h>

static pthread_t mfl_shim_main_tid;

void mfl_shim_init(void) { mfl_shim_main_tid = pthread_self(); }

typedef struct {
    void (*cb)(int64_t);
    int64_t n;
    int64_t different; /* out: 1 when cb ran off the main thread */
} mfl_shim_job;

static void* mfl_shim_worker(void* p) {
    mfl_shim_job* j = (mfl_shim_job*)p;
    j->cb(j->n);
    j->different = pthread_equal(pthread_self(), mfl_shim_main_tid) ? 0 : 1;
    return NULL;
}

int64_t mfl_shim_call_on_thread(void (*cb)(int64_t), int64_t n) {
    mfl_shim_job j;
    j.cb = cb; j.n = n; j.different = -1;
    pthread_t t;
    if (pthread_create(&t, NULL, mfl_shim_worker, &j) != 0) return -2;
    pthread_join(t, NULL);
    return j.different;
}

int64_t mfl_shim_call_ret(int64_t (*cb)(int64_t), int64_t n) {
    return cb(n); /* return-value marshaling through the same cb(...) param */
}
`
	for name, data := range map[string]string{"shim.h": hdr, "shim.c": shim} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Build the shim into a static archive — the shape the FFI-SHIM recipe
	// prescribes (clang -c + libtool/ar), linked via `link "shimcb"` + -L.
	obj := filepath.Join(dir, "shim.o")
	if out, err := exec.Command(ccPath(), "-O2", "-pthread", "-I"+dir, "-c", filepath.Join(dir, "shim.c"), "-o", obj).CombinedOutput(); err != nil {
		t.Fatalf("compile shim: %v\n%s", err, out)
	}
	if out, err := exec.Command("ar", "rcs", filepath.Join(dir, "libshimcb.a"), obj).CombinedOutput(); err != nil {
		t.Fatalf("archive shim: %v\n%s", err, out)
	}
	prog, err := ParseProgram([]string{
		`extern "shimcb" { cflags "-I` + dir + ` -L` + dir + `" link "shimcb" header "shim.h" fn mfl_shim_init() fn mfl_shim_call_on_thread(cb(int), int) i64 fn mfl_shim_call_ret(cb(int)int, int) i64 }`,
		`var q = make(chan int)`,
		`func main(){
			mfl_shim_init()
			r := mfl_shim_call_on_thread(func(n){
				s := "tick" + str(n)
				println("cb on foreign thread:", s)
				q <- n * 2
			}, 21)
			println("ran on different thread:", r)
			println("channel got:", <-q)
			println("cb returned:", mfl_shim_call_ret(func(n){ return n + 1 }, 41))
		}`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	want := "cb on foreign thread: tick21\nran on different thread: 1\nchannel got: 42\ncb returned: 42\n"
	if out != want {
		t.Fatalf("foreign-thread callback: got %q, want %q", out, want)
	}
}

// The other half of the threading contract: when the C side invokes the
// callback SYNCHRONOUSLY on the calling thread, a channel round-trip back to
// that same thread deadlocks. mfl_chan_send tags each node with the sender's
// per-thread serial (mfl_thread_serial, #673) and a receiver refuses its own
// nodes — correct for goroutines, but a same-thread callback is the same
// "goroutine". The foreign-thread case above works precisely because the
// pthread gets a different serial. macOS framework callbacks are async on
// other queues so they take the working path; a synchronous delegate would
// need a return value or a global instead of a channel hop.
func TestFFICallbackSameThreadChanRoundTripDeadlocks(t *testing.T) {
	dir := t.TempDir()
	hdr := "static void invoke2(void* ctx, void (*cb)(void*, int64_t), int64_t n){ cb(ctx, n); }\n"
	if err := os.WriteFile(filepath.Join(dir, "cb.h"), []byte(hdr), 0o644); err != nil {
		t.Fatal(err)
	}
	prog, err := ParseProgram([]string{
		`extern "cb" { cflags "-I` + dir + `" header "cb.h" fn invoke2(ptr, cb(ptr, int), int) }`,
		`var q = make(chan int)`,
		`func main(){ invoke2(0, func(ctx, n){ q <- n }, 5)  println(<-q) }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	bin, err := os.CreateTemp("", "mfl-cbdeadlock-*")
	if err != nil {
		t.Fatal(err)
	}
	bin.Close()
	defer os.Remove(bin.Name())
	if err := BuildBinary(prog, bin.Name(), false); err != nil {
		t.Fatalf("build: %v", err)
	}
	// timeout guard like deadlock_test.go's buildRunExit: a missed detection
	// must fail the test, not hang the suite.
	cmd := exec.Command("timeout", "15", bin.Name())
	out, _ := cmd.CombinedOutput()
	if cmd.ProcessState.ExitCode() != 2 || !strings.Contains(string(out), "deadlock") {
		t.Fatalf("expected the same-thread channel round-trip to deadlock (exit 2); got code=%d out=%q",
			cmd.ProcessState.ExitCode(), out)
	}
}

// cb(ptr, ...) params and cb(...)ptr returns cross the trampoline as void*
// outside but int64_t inside the lifted lambda — the trampoline must marshal
// through intptr_t or the emitted C is a constraint violation GCC14 rejects
// (this is the shape docs/FFI-SHIM.md prescribes for ObjC object pointers).
func TestFFICallbackPtrMarshal(t *testing.T) {
	dir := t.TempDir()
	hdr := `static void invoke2(void* ctx, void (*cb)(void*, int64_t), int64_t n){ cb(ctx, n); }
static void* invoke_ret(void* (*cb)(void*, int64_t), void* ctx, int64_t n){ return cb(ctx, n); }
`
	if err := os.WriteFile(filepath.Join(dir, "cb.h"), []byte(hdr), 0o644); err != nil {
		t.Fatal(err)
	}
	prog, err := ParseProgram([]string{
		`extern "cb" { cflags "-I` + dir + `" header "cb.h" fn invoke2(ptr, cb(ptr, int), int) fn invoke_ret(cb(ptr, int)ptr, ptr, int) i64 }`,
		`func main(){
			invoke2(0, func(ctx, n){ println("ctx", ctx, "n", n) }, 5)
			println("ret", invoke_ret(func(ctx, n){ return ctx + n }, 40, 2))
		}`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	want := "ctx 0 n 5\nret 42\n"
	if out != want {
		t.Fatalf("ptr callback marshal: got %q, want %q", out, want)
	}
}

// A callback argument that captures a local is still rejected — the raw C fn
// pointer has no env slot, foreign thread or not (#305 Phase 4a).
func TestFFICallbackForeignThreadRejectsCaptures(t *testing.T) {
	dir := t.TempDir()
	hdr := "static void invoke_cb(void (*cb)(int64_t), int64_t n){ cb(n); }\n"
	if err := os.WriteFile(filepath.Join(dir, "cb.h"), []byte(hdr), 0o644); err != nil {
		t.Fatal(err)
	}
	prog, err := ParseProgram([]string{
		`extern "cb" { cflags "-I` + dir + `" header "cb.h" fn invoke_cb(cb(int), int) }`,
		`var q = make(chan int)`,
		`func main(){ x := 7  invoke_cb(func(n){ q <- x + n }, 1)  println(<-q) }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Check(prog); err == nil || !strings.Contains(err.Error(), "captureless") {
		t.Fatalf("expected a captureless-callback error, got %v", err)
	}
}
