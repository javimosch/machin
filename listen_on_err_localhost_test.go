package main

import (
	"strings"
	"testing"
)

// listen_on_err on the host name "localhost" on a free port succeeds with an
// empty reason.
func TestListenOnErrLocalhostSucceeds(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    fd, why := listen_on_err("localhost", 0)
    println(str(fd >= 0) + " [" + why + "]")
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "true []") {
		t.Fatalf("localhost should bind with an empty reason; got:\n%s", out)
	}
}
