package main

import (
	"strings"
	"testing"
)

// proc_spawn streams a child's stdin/stdout instead of buffering the whole run
// like exec: write a line, read the reply, close stdin, wait for the exit code.
func TestProcStreamRoundTrip(t *testing.T) {
	src := `func main() {
		h := proc_spawn("while read l; do echo got:$l; done; exit 3")
		println(str(h > 0))
		println(str(proc_write(h, bytes("a\nb\n"))))
		print(proc_read_line(h))
		print(proc_read_line(h))
		println(str(proc_close_stdin(h)))
		println(str(len(proc_read_line(h))))
		println(str(proc_wait(h)))
		println(str(proc_wait(h)))
	}`
	fn, err := ParseFunc(normalize(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RunCaptured(&Program{Funcs: []*FuncDecl{fn}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got, want := strings.TrimSpace(out), "true\n0\ngot:a\ngot:b\n0\n0\n3\n-1"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestProcKill(t *testing.T) {
	src := `func main() {
		h := proc_spawn("sleep 30")
		println(str(proc_kill(h)))
		println(str(proc_wait(h)))
	}`
	fn, err := ParseFunc(normalize(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RunCaptured(&Program{Funcs: []*FuncDecl{fn}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got, want := strings.TrimSpace(out), "0\n143"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
