package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFFIMath exercises Phase-1 C FFI end to end: an extern declaration with a
// header + link, a direct call to the foreign function, and linking via -lm.
func TestFFIMath(t *testing.T) {
	prog, err := ParseProgram([]string{
		`extern "m" { header "math.h" link "m" fn sqrt(float) float fn pow(float, float) float }`,
		`func main(){ println(sqrt(2.0)) println(pow(2.0, 10.0)) }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if want := "1.41421\n1024\n"; out != want {
		t.Fatalf("FFI math: got %q, want %q", out, want)
	}
}

// A foreign call with the wrong argument count is a clean MFL type error, not a
// leaked cc failure.
func TestFFIArgCountChecked(t *testing.T) {
	prog, err := ParseProgram([]string{
		`extern "m" { header "math.h" link "m" fn sqrt(float) float }`,
		`func main(){ println(sqrt(1.0, 2.0)) }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Check(prog); err == nil || !strings.Contains(err.Error(), "expected 1 args") {
		t.Fatalf("expected an arg-count error, got %v", err)
	}
}

// TestFFIStructReturn marshals a C struct returned by value: libc's
// div_t div(int, int) (no external library needed).
func TestFFIStructReturn(t *testing.T) {
	prog, err := ParseProgram([]string{
		`extern "c" { header "stdlib.h" cstruct div_t { quot i32  rem i32 } fn div(i32, i32) div_t }`,
		`func main(){ r := div(17, 5) println(r.quot, r.rem) }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out != "3 2\n" {
		t.Fatalf("struct return: got %q, want \"3 2\\n\"", out)
	}
}

// TestFFIStructPass marshals an MFL struct into a C struct passed by value (and
// back). It compiles against a header written into a temp dir via `cflags -I`.
func TestFFIStructPass(t *testing.T) {
	dir := t.TempDir()
	hdr := `typedef struct { int x; int y; } Pt;
static int pt_sum(Pt p){ return p.x + p.y; }
static Pt pt_make(int x, int y){ Pt p; p.x = x; p.y = y; return p; }
`
	if err := os.WriteFile(filepath.Join(dir, "pt.h"), []byte(hdr), 0o644); err != nil {
		t.Fatal(err)
	}
	prog, err := ParseProgram([]string{
		`extern "pt" { cflags "-I` + dir + `" header "pt.h" cstruct Pt { x i32  y i32 } fn pt_sum(Pt) i32 fn pt_make(i32, i32) Pt }`,
		`func main(){ p := pt_make(3, 4) println(pt_sum(p)) println(pt_sum(Pt{10, 20})) }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out != "7\n30\n" {
		t.Fatalf("struct pass: got %q, want \"7\\n30\\n\"", out)
	}
}

// TestFFIPointerHandle round-trips an opaque C handle (a FILE*) through MFL as a
// `ptr`: open, write, close — then Go verifies the file C actually wrote.
func TestFFIPointerHandle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.txt")
	prog, err := ParseProgram([]string{
		`extern "c" { header "stdio.h" fn fopen(string, string) ptr fn fputs(string, ptr) i32 fn fclose(ptr) i32 }`,
		`func main(){ f := fopen("` + path + `", "w") fputs("via void* handle", f) fclose(f) }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := RunCaptured(prog); err != nil {
		t.Fatalf("run: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != "via void* handle" {
		t.Fatalf("opaque handle round-trip: file has %q", got)
	}
}

// TestFFIStringResultCopied: an extern fn returning `string` hands back a
// borrowed C pointer; machin must copy it, or a callee that reuses a static
// buffer silently rewrites strings the program already holds (#731). A NULL
// return maps to "" like every other string op.
func TestFFIStringResultCopied(t *testing.T) {
	dir := t.TempDir()
	hdr := `#include <stdio.h>
static const char* label(long long n) {
    static char buf[32];
    snprintf(buf, sizeof buf, "item %lld", n);
    return buf;
}
static const char* nothing(void) { return 0; }
`
	if err := os.WriteFile(filepath.Join(dir, "repro.h"), []byte(hdr), 0o644); err != nil {
		t.Fatal(err)
	}
	prog, err := ParseProgram([]string{
		`extern "repro" { cflags "-I` + dir + `" header "repro.h" fn label(int) string fn nothing() string }`,
		`func main(){
			a := label(1)
			c := label(2) + ""
			println("a = " + a)
			b := label(3)
			println("a = " + a)
			println("b = " + b)
			println("c = " + c)
			xs := []string{}
			xs = append(xs, label(4))
			xs = append(xs, label(5))
			println(xs[0] + ", " + xs[1])
			println("null -> '" + nothing() + "'")
		}`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	want := "a = item 1\na = item 1\nb = item 3\nc = item 2\nitem 4, item 5\nnull -> ''\n"
	if out != want {
		t.Fatalf("extern string copy: got %q, want %q", out, want)
	}
}

// TestFFIMultipleLink parses several `link` directives, in order — needed for a
// real library like raylib (-lraylib -lGL -lm -lpthread -ldl -lrt -lX11).
func TestFFIMultipleLink(t *testing.T) {
	ed, err := ParseExtern(`extern "rl" { link "raylib" link "GL" link "m" fn f() }`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := strings.Join(ed.Links, ","); got != "raylib,GL,m" {
		t.Fatalf("links: got %q, want \"raylib,GL,m\"", got)
	}
}

// TestFFICallback exercises Phase 4a of #305: a captureless MFL function
// literal passed as a `cb(...)` extern parameter degenerates to a raw C fn
// pointer (no trampoline, no environment) and fires when the C helper calls it.
func TestFFICallback(t *testing.T) {
	dir := t.TempDir()
	hdr := "static void invoke_cb(void (*cb)(int64_t), int64_t n){ cb(n); }\n"
	if err := os.WriteFile(filepath.Join(dir, "cb.h"), []byte(hdr), 0o644); err != nil {
		t.Fatal(err)
	}
	prog, err := ParseProgram([]string{
		`extern "cb" { cflags "-I` + dir + `" header "cb.h" fn invoke_cb(cb(int), int) }`,
		`func main(){ invoke_cb(func(n){ println("called with", n) }, 42) }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out != "called with 42\n" {
		t.Fatalf("callback: got %q, want \"called with 42\\n\"", out)
	}
}

// TestFFICallbackForeignThread exercises the macOS-framework callback shape
// (#853): the C side invokes the MFL callback on a thread machin did not
// create — the way an Objective-C framework delivers a delegate callback on
// its own queue — and the callback's return value marshals back correctly.
func TestFFICallbackForeignThread(t *testing.T) {
	dir := t.TempDir()
	hdr := `#include <pthread.h>
#include <stdlib.h>
#include <stdint.h>
typedef struct { int64_t (*cb)(int64_t); int64_t n; int64_t out; } mfl_cb_job;
static void* mfl_cb_foreign_main(void* p){
    mfl_cb_job* j = (mfl_cb_job*)p;
    j->out = j->cb(j->n);
    return NULL;
}
static int64_t invoke_cb_foreign(int64_t (*cb)(int64_t), int64_t n){
    mfl_cb_job j;
    j.cb = cb; j.n = n; j.out = -1;
    pthread_t t;
    if (pthread_create(&t, NULL, mfl_cb_foreign_main, &j) != 0) return -1;
    pthread_join(t, NULL);
    return j.out;
}
`
	if err := os.WriteFile(filepath.Join(dir, "cb_foreign.h"), []byte(hdr), 0o644); err != nil {
		t.Fatal(err)
	}
	prog, err := ParseProgram([]string{
		`extern "cb" { cflags "-I` + dir + `" header "cb_foreign.h" fn invoke_cb_foreign(cb(int)int, int) int }`,
		`func main(){ r := invoke_cb_foreign(func(n){ println("foreign thread got", n) return n * 21 }, 2) println("result", r) }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if want := "foreign thread got 2\nresult 42\n"; out != want {
		t.Fatalf("foreign-thread callback: got %q, want %q", out, want)
	}
}

// The robust foreign-thread pattern (#853): the callback only sends a scalar
// on a package-global channel — malloc + mutex, no arena — and an MFL
// goroutine does the allocating. Globals are referenced, not captured, so the
// literal stays captureless.
func TestFFICallbackForeignThreadChan(t *testing.T) {
	dir := t.TempDir()
	hdr := `#include <pthread.h>
#include <stdint.h>
typedef struct { void (*cb)(int64_t); int64_t n; } mfl_cb_job2;
static void* mfl_cb_foreign2_main(void* p){
    mfl_cb_job2* j = (mfl_cb_job2*)p;
    j->cb(j->n);
    return NULL;
}
static void invoke_cb_foreign2(int64_t (*cb)(int64_t), int64_t n){
    mfl_cb_job2 j;
    j.cb = cb; j.n = n;
    pthread_t t;
    if (pthread_create(&t, NULL, mfl_cb_foreign2_main, &j) == 0) pthread_join(t, NULL);
}
`
	if err := os.WriteFile(filepath.Join(dir, "cb_foreign2.h"), []byte(hdr), 0o644); err != nil {
		t.Fatal(err)
	}
	prog, err := ParseProgram([]string{
		`extern "cb" { cflags "-I` + dir + `" header "cb_foreign2.h" fn invoke_cb_foreign2(cb(int), int) }`,
		`var events = make(chan int)`,
		`func main(){ invoke_cb_foreign2(func(n){ events <- n * 10 }, 4) v := <-events println("got", v) }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out != "got 40\n" {
		t.Fatalf("foreign-thread chan callback: got %q, want \"got 40\\n\"", out)
	}
}

// A callback argument that captures a variable is a compile error, not a
// runtime crash: a raw C fn pointer has no slot for a captured environment.
func TestFFICallbackRejectsCaptures(t *testing.T) {
	dir := t.TempDir()
	hdr := "static void invoke_cb(void (*cb)(int64_t), int64_t n){ cb(n); }\n"
	if err := os.WriteFile(filepath.Join(dir, "cb.h"), []byte(hdr), 0o644); err != nil {
		t.Fatal(err)
	}
	prog, err := ParseProgram([]string{
		`extern "cb" { cflags "-I` + dir + `" header "cb.h" fn invoke_cb(cb(int), int) }`,
		`func main(){ x := 1  invoke_cb(func(n){ println(x, n) }, 42) }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Check(prog); err == nil || !strings.Contains(err.Error(), "captureless") {
		t.Fatalf("expected a captureless-callback error, got %v", err)
	}
}
