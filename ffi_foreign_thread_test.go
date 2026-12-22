package main

import (
	"os"
	"path/filepath"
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
