package main

import (
	"strings"
	"testing"
)

// #807: 65536 is the first out-of-range port. listen_on_err must fail with -1
// and a non-empty reason instead of wrapping to port 0 and binding.
func TestListenOnErrPortJustOutOfRange(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    fd, why := listen_on_err("127.0.0.1", 65536)
    println(str(fd) + " " + str(len(why) > 0))
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "-1 true") {
		t.Fatalf("port 65536 should fail with a reason; got:\n%s", out)
	}
}
