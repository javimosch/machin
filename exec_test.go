package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// exec(cmd) -> (exit_code, stdout, stderr): captures both streams separately and the
// exit status. The dogfood gap from issue #277 (port mongo-vault to MFL).
func TestExecBuiltin(t *testing.T) {
	bin, err := os.CreateTemp("", "mfl-exec-*")
	if err != nil {
		t.Fatal(err)
	}
	bin.Close()
	defer os.Remove(bin.Name())
	src := `func main() {
		code, out, err := exec("echo OUT; echo ERR 1>&2; exit 7")
		println("c=" + str(code) + " o=" + trim(out) + " e=" + trim(err))
	}`
	if err := BuildBinary(&Program{Funcs: parseFuncs(t, src)}, bin.Name(), false); err != nil {
		t.Fatalf("build: %v", err)
	}
	out, err := exec.Command(bin.Name()).CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "c=7 o=OUT e=ERR" {
		t.Fatalf("exec capture wrong: got %q, want %q", got, "c=7 o=OUT e=ERR")
	}
}

// exec() must handle exit code 0 (success) as well as nonzero exit codes.
func TestExecZeroExit(t *testing.T) {
	bin, err := os.CreateTemp("", "mfl-exec-zero-*")
	if err != nil {
		t.Fatal(err)
	}
	bin.Close()
	defer os.Remove(bin.Name())
	src := `func main() {
		code, out, err := exec("echo success")
		println("c=" + str(code) + " o=" + trim(out) + " e=" + trim(err))
	}`
	if err := BuildBinary(&Program{Funcs: parseFuncs(t, src)}, bin.Name(), false); err != nil {
		t.Fatalf("build: %v", err)
	}
	out, err := exec.Command(bin.Name()).CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "c=0 o=success e=" {
		t.Fatalf("exec zero exit: got %q, want %q", got, "c=0 o=success e=")
	}
}

// #954: exec()/system() inside a `go` worker must return — on the SDL host a
// fork-based spawn wedged in a pthread_atfork child handler and the goroutine
// never came back. Process spawning now goes through posix_spawn, which POSIX
// requires NOT to run atfork handlers.
func TestExecSystemInsideGoroutine(t *testing.T) {
	prog := progFromSrc(t, `
var gch = make(chan string)
func worker() {
	code, out, err := exec("echo hi")
	sc := system("exit 3")
	gch <- "c=" + str(code) + " o=" + trim(out) + " e=" + trim(err) + " s=" + str(sc)
}
func main() {
	go worker()
	println(<-gch)
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got, want := strings.TrimSpace(out), "c=0 o=hi e= s=3"; got != want {
		t.Fatalf("exec/system in goroutine: got %q, want %q", got, want)
	}
}

// #954 review: system() ignored SIGINT in the parent while waiting; the
// posix_spawn path must too, or Ctrl-C during exec() kills the host.
func TestExecParentSurvivesSigintFromChild(t *testing.T) {
	prog := progFromSrc(t, `
func main() {
	code, out, err := exec("kill -INT $PPID; echo alive")
	println("c=" + str(code) + " o=" + trim(out) + " e=" + trim(err))
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got, want := strings.TrimSpace(out), "c=0 o=alive e="; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
