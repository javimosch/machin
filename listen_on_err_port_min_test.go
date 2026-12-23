package main

import (
	"strings"
	"testing"
)

// #807: port 0 is valid (ephemeral) but -1 is not. listen_on_err must reject
// port -1 with a non-empty reason and fd -1, not bind or crash.
func TestListenOnErrPortMinusOneRejected(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    fd, why := listen_on_err("127.0.0.1", -1)
    println("fd " + str(fd))
    println("reason " + str(len(why) > 0))
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "fd -1") || !strings.Contains(out, "reason true") {
		t.Fatalf("port -1 should fail with fd -1 and a reason; got:\n%s", out)
	}
}
