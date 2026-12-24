package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// exec() and system() called from a goroutine must return (issue #954 reported a
// hang inside an SDL host; a plain binary must not).
func TestExecInGoroutine(t *testing.T) {
	bin, err := os.CreateTemp("", "mfl-exec-go-*")
	if err != nil {
		t.Fatal(err)
	}
	bin.Close()
	defer os.Remove(bin.Name())
	src := `func worker(ch) {
		code, out, err := exec("echo hi")
		ch <- "c=" + str(code) + " o=" + trim(out)
	}`
	src2 := `func main() {
		ch := make(chan string)
		go worker(ch)
		println(<-ch)
	}`
	if err := BuildBinary(&Program{Funcs: parseFuncs(t, src, src2)}, bin.Name(), false); err != nil {
		t.Fatalf("build: %v", err)
	}
	cmd := exec.Command(bin.Name())
	done := make(chan struct{})
	var out []byte
	go func() { out, err = cmd.CombinedOutput(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		cmd.Process.Kill()
		t.Fatal("exec() inside a goroutine hung")
	}
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "c=0 o=hi" {
		t.Fatalf("got %q", got)
	}
}
