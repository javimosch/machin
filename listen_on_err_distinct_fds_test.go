package main

import (
	"strings"
	"testing"
)

// #807: two successful listen_on_err calls on port 0 yield distinct,
// non-negative fds, each with an empty reason.
func TestListenOnErrPortZeroTwiceDistinctFds(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    a, wa := listen_on_err("127.0.0.1", 0)
    b, wb := listen_on_err("127.0.0.1", 0)
    println("ok " + str(a >= 0 && b >= 0 && a != b && len(wa) == 0 && len(wb) == 0))
    if a >= 0 {
        close(a)
    }
    if b >= 0 {
        close(b)
    }
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "ok true") {
		t.Fatalf("expected distinct fds with empty reasons; got:\n%s", out)
	}
}
