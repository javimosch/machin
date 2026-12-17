package main

import (
	"runtime"
	"strings"
	"testing"
)

// proc_* are POSIX-only builtins (fork/exec/pipe/waitpid): streaming subprocess
// pipes, the interactive counterpart of buffered exec() (#856). The stubs make
// off-POSIX targets compile, but the behavior tests need a real fork/exec.
func skipIfNoProc(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("proc_* is POSIX-only (fork/exec/pipe); Windows gets failure stubs")
	}
}

// The core round-trip: spawn a coprocess, stream stdin, read stdout line by
// line, then kill/wait/close the handle.
func TestProcSpawnWriteReadLine(t *testing.T) {
	skipIfNoProc(t)
	prog := progFromSrc(t, `
func main() {
    h := proc_spawn("cat")
    if h == 0 { println("spawn failed"); return }
    println("wrote=" + str(proc_write(h, "ping\npong\n")))
    l, ok := proc_read_line(h)
    println("l1=" + l + " ok=" + str(ok))
    l, ok = proc_read_line(h)
    println("l2=" + l + " ok=" + str(ok))
    proc_kill(h)
    println("wait=" + str(proc_wait(h)))   // SIGKILL -> -1
    proc_close(h)
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	want := "wrote=10 l1=ping ok=1 l2=pong ok=1 wait=-1"
	if got := strings.Join(strings.Fields(out), " "); got != want {
		t.Fatalf("proc pipe round-trip = %q, want %q", got, want)
	}
}

// EOF vs empty line: an empty line reads ("", 1); EOF reads ("", 0). A command
// that exits on its own closes the pipe — read_line then reports ok=0 and
// proc_wait collects the real exit code.
func TestProcReadLineEOFAndExitCode(t *testing.T) {
	skipIfNoProc(t)
	prog := progFromSrc(t, `
func main() {
    h := proc_spawn("printf 'a\n\nb\nlast'; exit 3")
    l, ok := proc_read_line(h)
    println(l + "|" + str(ok))          // a|1
    l, ok = proc_read_line(h)
    println("'" + l + "'|" + str(ok))   // ''|1  — empty line, NOT eof
    l, ok = proc_read_line(h)
    println(l + "|" + str(ok))          // b|1
    l, ok = proc_read_line(h)
    println(l + "|" + str(ok))          // last|1 — unterminated tail
    l, ok = proc_read_line(h)
    println("'" + l + "'|" + str(ok))   // ''|0  — eof
    println("wait=" + str(proc_wait(h)))
    proc_close(h)
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	want := "a|1 ''|1 b|1 last|1 ''|0 wait=3"
	if got := strings.Join(strings.Fields(out), " "); got != want {
		t.Fatalf("proc eof/exit = %q, want %q", got, want)
	}
}

// stderr is merged into the stdout stream (the 2>&1 merge), so diagnostics
// arrive on the same proc_read_line channel.
func TestProcStderrMerged(t *testing.T) {
	skipIfNoProc(t)
	prog := progFromSrc(t, `
func main() {
    h := proc_spawn("echo out; echo err 1>&2")
    l, ok := proc_read_line(h)
    println(l + "|" + str(ok))
    l, ok = proc_read_line(h)
    println(l + "|" + str(ok))
    l, ok = proc_read_line(h)
    println("'" + l + "'|" + str(ok))
    proc_wait(h)
    proc_close(h)
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	// out and err may interleave, but both must arrive before EOF
	if !strings.Contains(out, "out|") || !strings.Contains(out, "err|") || !strings.Contains(out, "''|0") {
		t.Fatalf("stderr merge missing lines: %q", out)
	}
}

// proc_close on a still-running child kills and reaps it — no zombie, and the
// call itself must not hang.
func TestProcCloseKillsRunningChild(t *testing.T) {
	skipIfNoProc(t)
	prog := progFromSrc(t, `
func main() {
    h := proc_spawn("sleep 60")
    if h == 0 { println("spawn failed"); return }
    println("close=" + str(proc_close(h)))
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := strings.TrimSpace(out); got != "close=0" {
		t.Fatalf("proc_close = %q, want %q", got, "close=0")
	}
}

// Bad handles degrade to failure values, never a crash.
func TestProcBadHandles(t *testing.T) {
	skipIfNoProc(t)
	prog := progFromSrc(t, `
func main() {
    println("spawn-empty=" + str(proc_spawn("")))
    println("write=" + str(proc_write(0, "x")))
    println("wait=" + str(proc_wait(0)))
    println("kill=" + str(proc_kill(0)))
    println("close=" + str(proc_close(0)))
    l, ok := proc_read_line(0)
    println("read='" + l + "' ok=" + str(ok))
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	// proc_spawn("") runs `sh -c ""` which exits 0 immediately — a valid handle,
	// so only the handle-0 calls are asserted.
	for _, want := range []string{"write=-1", "wait=-1", "kill=-1", "close=-1", "read='' ok=0"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output %q", want, out)
		}
	}
}

// proc_read_line is multi-assign only; a single-value use is a type error.
func TestProcReadLineMultiAssignOnly(t *testing.T) {
	bad := `func main() { h := proc_spawn("cat")  l := proc_read_line(h)  println(l) }`
	if _, err := CompileToC(&Program{Funcs: parseFuncs(t, bad)}, false); err == nil || !strings.Contains(err.Error(), "proc_read_line returns 2 values") {
		t.Fatalf("single-value proc_read_line should error helpfully, got: %v", err)
	}
}

// Arity/type misuse is a clean compile error for every proc_* builtin.
func TestProcArityErrors(t *testing.T) {
	cases := []struct{ src, want string }{
		{`func main() { h := proc_spawn() }`, "proc_spawn: 1 arg"},
		{`func main() { h := proc_spawn("cat")  proc_write(h) }`, "proc_write: 2 args"},
		{`func main() { h := proc_spawn("cat")  proc_wait() }`, "proc_wait: 1 arg"},
		{`func main() { h := proc_spawn("cat")  proc_kill(h, 1) }`, "proc_kill: 1 arg"},
		{`func main() { h := proc_spawn("cat")  proc_close(h, h) }`, "proc_close: 1 arg"},
		{`func main() { h := proc_spawn("cat")  l, ok := proc_read_line()  println(l + str(ok)) }`, "proc_read_line: expected 1 args"},
	}
	for _, tc := range cases {
		if _, err := CompileToC(&Program{Funcs: parseFuncs(t, tc.src)}, false); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got %v, want error containing %q", tc.src, err, tc.want)
		}
	}
}

// The proc runtime is emitted only when a proc_* builtin is used (the
// feature-gated prelude pattern — a program that never spawns pays nothing).
func TestProcRuntimeGated(t *testing.T) {
	plain := `func main() { println("hi") }`
	c, err := CompileToC(&Program{Funcs: parseFuncs(t, plain)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c, "mfl_proc_spawn") {
		t.Fatal("proc runtime must not be emitted for a program that never calls proc_*")
	}
	uses := `func main() { h := proc_spawn("cat")  l, ok := proc_read_line(h)  println(l + str(ok))  proc_close(h) }`
	c, err = CompileToC(&Program{Funcs: parseFuncs(t, uses)}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"mfl_proc_spawn", "mfl_proc_read_line", "mfl_proc_line_result", "mfl_proc_close"} {
		if !strings.Contains(c, want) {
			t.Fatalf("proc program must emit %s", want)
		}
	}
}
