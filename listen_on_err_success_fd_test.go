package main

import (
	"strings"
	"testing"
)

// #807: a successful listen_on_err returns a non-negative fd (not the -1
// failure value) together with an empty reason.
func TestListenOnErrSuccessFdNonNegative(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    fd, why := listen_on_err("127.0.0.1", 0)
    println(str(fd >= 0) + " " + str(len(why) == 0))
    if fd >= 0 {
        close(fd)
    }
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "true true") {
		t.Fatalf("want fd>=0 with empty reason; got:\n%s", out)
	}
}
