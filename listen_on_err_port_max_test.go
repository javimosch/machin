package main

import (
	"strings"
	"testing"
)

// #807: 65535 is the last valid port. listen_on_err must not reject it as
// out of range; either it binds (empty reason) or fails with an OS reason
// (e.g. the port is taken), never the range error and never a silent failure.
func TestListenOnErrPortMaxIsInRange(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    fd, why := listen_on_err("127.0.0.1", 65535)
    if fd >= 0 {
        println("bound " + str(len(why) == 0))
        close(fd)
    } else {
        println("failed " + str(len(why) > 0))
    }
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "bound true") && !strings.Contains(out, "failed true") {
		t.Fatalf("port 65535 should bind or fail with a reason; got:\n%s", out)
	}
}
