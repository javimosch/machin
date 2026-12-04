package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// listen_try / listen_on_try are listen/listen_on's binds with the failure
// reason returned as a string instead of a perror line on stderr (#807):
// (fd, "") or (-1, "in_use"|"permission"|"unavailable"|"dns"|"error").
// listen/listen_on keep their stderr line for compatibility.

// runListenBin builds a one-function program to a temp binary and runs it,
// returning stdout and stderr separately — RunCaptured folds stderr into the
// error only on failure, which cannot prove a SUCCESSFUL run stayed silent.
func runListenBin(t *testing.T, src string) (string, string) {
	t.Helper()
	fn, err := ParseFunc(normalize(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	bin := filepath.Join(t.TempDir(), "p")
	if err := BuildBinary(&Program{Funcs: []*FuncDecl{fn}}, bin, false); err != nil {
		t.Fatalf("build: %v", err)
	}
	var so, se strings.Builder
	cmd := exec.Command(bin)
	cmd.Stdout = &so
	cmd.Stderr = &se
	if err := cmd.Run(); err != nil {
		t.Fatalf("run: %v\nstderr:\n%s", err, se.String())
	}
	return so.String(), se.String()
}

func TestListenTryTypes(t *testing.T) {
	for _, src := range []string{
		`func main() { fd, why := listen_try(0)  println(str(fd), why) }`,
		`func main() { fd, why := listen_on_try("127.0.0.1", 0)  println(str(fd), why) }`,
	} {
		fn, err := ParseFunc(normalize(src))
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		if _, err := Check(&Program{Funcs: []*FuncDecl{fn}}); err != nil {
			t.Fatalf("%q should type-check: %v", src, err)
		}
	}
	for src, want := range map[string]string{
		`func main() { x := listen_try(0)  println(x) }`:               "listen_try returns 2 values",
		`func main() { x := listen_on_try("h", 1)  println(x) }`:       "listen_on_try returns 2 values",
		`func main() { println(listen_try(0)) }`:                       "listen_try returns 2 values",
		`func main() { fd, e := listen_try()  println(fd, e) }`:        "",
		`func main() { fd, e := listen_try(1, 2)  println(fd, e) }`:    "",
		`func main() { fd, e := listen_on_try("h")  println(fd, e) }`:  "",
		`func main() { fd, e := listen_on_try(1, 2)  println(fd, e) }`: "",
	} {
		fn, err := ParseFunc(normalize(src))
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		_, err = Check(&Program{Funcs: []*FuncDecl{fn}})
		if err == nil {
			t.Fatalf("%q should be rejected", src)
		}
		if want != "" && !strings.Contains(err.Error(), want) {
			t.Fatalf("%q: error = %v, want one containing %q", src, err, want)
		}
	}
}

// A free port binds and reports "" — the happy path must not look like a failure.
func TestListenTryBindsFreePort(t *testing.T) {
	out, se := runListenBin(t, fmt.Sprintf(`func main() {
    fd, why := listen_try(%d)
    println(str(fd >= 0) + " [" + why + "]")
    close(fd)
    lfd, lwhy := listen_on_try("127.0.0.1", %d)
    println(str(lfd >= 0) + " [" + lwhy + "]")
    close(lfd)
}`, freeLoopbackPort(t), freeLoopbackPort(t)))
	if out != "true []\ntrue []\n" {
		t.Fatalf("output = %q", out)
	}
	if se != "" {
		t.Fatalf("stderr must be empty, got %q", se)
	}
}

// A held port reports "in_use" from BOTH variants — and, the point of the
// issue, writes nothing to stderr while doing it.
func TestListenTryReportsInUseWithoutStderr(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback available: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	out, se := runListenBin(t, fmt.Sprintf(`func main() {
    fd, why := listen_on_try("127.0.0.1", %d)
    println(str(fd) + " " + why)
    fd2, why2 := listen_try(%d)
    println(str(fd2) + " " + why2)
}`, port, port))
	if out != "-1 in_use\n-1 in_use\n" {
		t.Fatalf("output = %q", out)
	}
	if se != "" {
		t.Fatalf("listen_*_try must not write to stderr, got %q", se)
	}
}

// Every failure class the runtime can produce, plus the compatibility control:
// old listen_on still prints its perror line — exactly one stderr line, and it
// is listen_on's, proving listen_on_try added none of its own.
func TestListenTryFailureClassesAndCompat(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback available: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	out, se := runListenBin(t, fmt.Sprintf(`func main() {
    fd, why := listen_on_try("127.0.0.1", %d)
    println("inuse " + str(fd) + " " + why)
    u, wu := listen_on_try("203.0.113.77", 8123)
    println("unavail " + str(u) + " " + wu)
    d, wd := listen_on_try("no.such.host.invalid", 0)
    println("dns " + str(d) + " " + wd)
    p, wp := listen_try(70000)
    println("range " + str(p) + " " + wp)
    old := listen_on("203.0.113.77", %d)
    println("old " + str(old))
}`, port, port))
	want := "inuse -1 in_use\nunavail -1 unavailable\ndns -1 dns\nrange -1 error\nold -1\n"
	if out != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
	// exactly one stderr line: the old builtin's perror, unchanged
	if !strings.HasPrefix(se, "listen_on:") || strings.Count(strings.TrimRight(se, "\n"), "\n") != 0 {
		t.Fatalf("stderr should be exactly listen_on's perror line, got %q", se)
	}
}

// The windows and wasm targets emit the net runtime only on demand, so each
// multi-return listen builtin must ask for it on its own.
func TestListenTryEmitsNetRuntime(t *testing.T) {
	for src, want := range map[string]string{
		`func main() { f, e := listen_try(1)  println(f, e) }`:         "static mfl_listen_result mfl_listen_try(",
		`func main() { f, e := listen_on_try("h", 1)  println(f, e) }`: "static mfl_listen_result mfl_listen_on_try(",
	} {
		fn, err := ParseFunc(normalize(src))
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		c, _, err := CompileToCTarget(&Program{Funcs: []*FuncDecl{fn}}, false, targetWindows)
		if err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		if !strings.Contains(c, want) {
			t.Fatalf("%q: the windows C lacks %q", src, want)
		}
	}
}

// Record/replay: the (fd, err) pair is logged like dial_timeout's, so a
// recorded run replays from the trace alone.
func TestListenTryRecordReplay(t *testing.T) {
	src := `func main() {
    fd, why := listen_try(0)
    println(str(fd >= 0) + " [" + why + "]")
    bad, w := listen_on_try("no.such.host.invalid", 0)
    println(str(bad) + " " + w)
}`
	fn, err := ParseFunc(normalize(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	dir := t.TempDir()
	bin, trace := filepath.Join(dir, "p"), filepath.Join(dir, "trace")
	if err := BuildBinary(&Program{Funcs: []*FuncDecl{fn}}, bin, false); err != nil {
		t.Fatalf("build: %v", err)
	}
	run := func(env string) string {
		cmd := exec.Command(bin)
		cmd.Env = append(os.Environ(), env)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("run %s: %v\n%s", env, err, out)
		}
		return string(out)
	}
	rec := run("MFL_RR_RECORD=" + trace)
	if rec != "true []\n-1 dns\n" {
		t.Fatalf("record = %q", rec)
	}
	rep := run("MFL_RR_REPLAY=" + trace)
	if rep != rec {
		t.Fatalf("replay = %q, record = %q", rep, rec)
	}
}
