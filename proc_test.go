package main

import (
	"runtime"
	"strings"
	"testing"
)

// spawn(argv) -> (pid, stdin_fd, stdout_fd, stderr_fd): streaming subprocess
// pipes — argv is literal (no shell), write/read_line/proc_wait/proc_kill drive
// the child while it still runs (issue #856).
func TestSpawnBuiltin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("spawn pipes are POSIX-only")
	}
	prog := progFromSrc(t, `
func main() {
    pid, in, out, err := spawn([]string{"cat"})
    if pid < 0 { println("spawn failed")  return }
    _ = write(in, "alpha\nbeta\n")
    println("l1=" + read_line(out))
    println("l2=" + read_line(out))
    _ = write(in, "gamma\n")
    println("l3=" + read_line(out))
    _ = proc_kill(pid, 9)
    println("killed=" + str(proc_wait(pid)))
    close(in)  close(out)  close(err)
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := strings.Join(strings.Fields(out), " "); got != "l1=alpha l2=beta l3=gamma killed=137" {
		t.Fatalf("spawn stream = %q, want %q", got, "l1=alpha l2=beta l3=gamma killed=137")
	}
}

// spawn captures the child's stderr on its own pipe and proc_wait reports the
// real exit code (128+signal when killed).
func TestSpawnStderrAndExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("spawn pipes are POSIX-only")
	}
	prog := progFromSrc(t, `
func main() {
    pid, in, out, err := spawn([]string{"sh", "-c", "echo to-out; echo to-err >&2; exit 3"})
    if pid < 0 { println("spawn failed")  return }
    println("o=" + read_line(out))
    println("e=" + read_line(err))
    println("code=" + str(proc_wait(pid)))
    close(in)  close(out)  close(err)

    pid2, in2, _, _ := spawn([]string{"sleep", "30"})
    _ = proc_kill(pid2, 15)
    println("sig=" + str(proc_wait(pid2)))
    close(in2)
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := strings.Join(strings.Fields(out), " "); got != "o=to-out e=to-err code=3 sig=143" {
		t.Fatalf("spawn stderr/exit = %q, want %q", got, "o=to-out e=to-err code=3 sig=143")
	}
}

// A missing binary fails spawn without panicking: pid -1, no pipes.
func TestSpawnMissingBinary(t *testing.T) {
	prog := progFromSrc(t, `
func main() {
    pid, in, out, err := spawn([]string{"/definitely-not-a-real-binary-xyz"})
    println("pid=" + str(pid) + " fds=" + str(in) + "," + str(out) + "," + str(err))
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := strings.TrimSpace(out); got != "pid=-1 fds=-1,-1,-1" {
		t.Fatalf("spawn missing binary = %q, want %q", got, "pid=-1 fds=-1,-1,-1")
	}
}

// proc_wait on a non-child pid reports -1 rather than hanging or crashing.
func TestProcWaitBadPid(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("spawn pipes are POSIX-only")
	}
	prog := progFromSrc(t, `
func main() {
    println("wait=" + str(proc_wait(999999)))
    println("kill=" + str(proc_kill(999999, 9)))
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := strings.Join(strings.Fields(out), " "); got != "wait=-1 kill=-1" {
		t.Fatalf("bad pid = %q, want %q", got, "wait=-1 kill=-1")
	}
}

// spawn is multi-assign only, like exec.
func TestSpawnMultiAssignOnly(t *testing.T) {
	prog := progFromSrc(t, `func main() { x := spawn([]string{"true"})  println(x) }`)
	if _, err := RunCaptured(prog); err == nil || !strings.Contains(err.Error(), "spawn returns 4 values") {
		t.Fatalf("single-assign spawn: got %v, want a multi-assign type error", err)
	}
}
