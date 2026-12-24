package main

import (
	"strings"
	"testing"
)

// #807: the reason is meant to be embedded in a program's own (e.g. JSON)
// error line, so it must be a single line with no "listen_on:" prefix and no
// trailing newline.
func TestListenOnErrReasonIsPlainSingleLine(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    fd, why := listen_on_err("203.0.113.77", 8123)
    println(fd)
    println("[" + why + "]")
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 2 || lines[0] != "-1" {
		t.Fatalf("want fd line and one reason line, got %q", out)
	}
	r := lines[1]
	if !strings.HasPrefix(r, "[") || !strings.HasSuffix(r, "]") || len(r) <= 2 || strings.Contains(r, "listen_on") {
		t.Fatalf("reason not plain single-line text: %q", r)
	}
}
