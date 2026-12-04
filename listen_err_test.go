package main

import (
	"fmt"
	"net"
	"strings"
	"testing"
)

// listen_err/listen_on_err (#807): the listen/listen_on variants that RETURN the
// failure reason instead of printing it with perror — a caller emitting one
// structured stderr line (e.g. JSON) must not get an extra unstructured one first.

// Success path: a free loopback bind returns the fd and an empty reason.
func TestListenOnErrBindsAndRejects(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `func main() {
		fd, why := listen_on_err("127.0.0.1", 0)
		bad, dns := listen_on_err("no.such.host.invalid", 0)
		println(str(fd >= 0) + " [" + why + "]")
		println(str(bad) + " [" + dns + "]")
		if fd >= 0 { close(fd) }
	}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got, want := strings.TrimSpace(out), "true []\n-1 [dns]"; got != want {
		t.Fatalf("listen_on_err = %q, want %q", got, want)
	}
}

// listen_err is the INADDR_ANY sibling: same (fd, err) shape, one int arg.
func TestListenErrBindsAndRejects(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `func main() {
		fd, why := listen_err(0)
		println(str(fd >= 0) + " [" + why + "]")
		if fd >= 0 { close(fd) }
	}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got, want := strings.TrimSpace(out), "true []"; got != want {
		t.Fatalf("listen_err = %q, want %q", got, want)
	}
}

// The point of the issue: a taken port reports "inuse" on the RETURN value and
// writes NOTHING to stderr — no perror line ahead of the caller's own error.
func TestListenErrReportsInuseWithoutStderr(t *testing.T) {
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Skipf("no loopback available: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	out, errs := runSplit(t, fmt.Sprintf(`func main() {
		fd, why := listen_err(%d)
		println(str(fd) + " [" + why + "]")
		eprintln("{\"error\":\"bind failed\",\"reason\":\"" + why + "\"}")
	}`, port))
	if got, want := strings.TrimSpace(out), "-1 [inuse]"; got != want {
		t.Fatalf("listen_err on a taken port = %q, want %q", got, want)
	}
	if errs != "{\"error\":\"bind failed\",\"reason\":\"inuse\"}\n" {
		t.Fatalf("stderr must carry ONLY the caller's own line, got %q", errs)
	}
}

// listen_on_err on an address that is not local reports "unavailable" — the
// issue's own example (203.0.113.77) — again with a clean stderr.
func TestListenOnErrReportsUnavailableWithoutStderr(t *testing.T) {
	out, errs := runSplit(t, `func main() {
		fd, why := listen_on_err("203.0.113.77", 8123)
		println(str(fd) + " [" + why + "]")
	}`)
	if got, want := strings.TrimSpace(out), "-1 [unavailable]"; got != want {
		t.Fatalf("listen_on_err = %q, want %q", got, want)
	}
	if errs != "" {
		t.Fatalf("listen_on_err must not write to stderr, got %q", errs)
	}
}

// The compatibility promise: listen/listen_on still perror, unchanged.
func TestListenStillPerrors(t *testing.T) {
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Skipf("no loopback available: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	_, errs := runSplit(t, fmt.Sprintf(`func main() {
		fd := listen(%d)
		println(str(fd))
		if fd >= 0 { close(fd) }
	}`, port))
	if !strings.Contains(errs, "listen") {
		t.Fatalf("listen must keep its perror line, stderr = %q", errs)
	}
}

// (int) -> (int, string) and (string, int) -> (int, string); the checker must
// agree, arity is enforced, and expression position is rejected like the other
// multi-return builtins.
func TestListenErrTypes(t *testing.T) {
	fn, _ := ParseFunc(normalize(`func main() { fd, e := listen_err(0)  println(str(fd) + e) }`))
	if _, err := Check(&Program{Funcs: []*FuncDecl{fn}}); err != nil {
		t.Fatalf("listen_err should type-check (int -> (int,string)): %v", err)
	}
	fn2, _ := ParseFunc(normalize(`func main() { fd, e := listen_on_err("127.0.0.1", 0)  println(str(fd) + e) }`))
	if _, err := Check(&Program{Funcs: []*FuncDecl{fn2}}); err != nil {
		t.Fatalf("listen_on_err should type-check (string,int -> (int,string)): %v", err)
	}
	bad, _ := ParseFunc(normalize(`func main() { fd, e := listen_err(0, 1)  println(str(fd) + e) }`))
	if _, err := Check(&Program{Funcs: []*FuncDecl{bad}}); err == nil {
		t.Fatal("listen_err with 2 args should be rejected")
	}
	expr, _ := ParseFunc(normalize(`func main() { println(str(listen_err(0))) }`))
	if _, err := Check(&Program{Funcs: []*FuncDecl{expr}}); err == nil {
		t.Fatal("listen_err in expression position should be rejected")
	}
}
