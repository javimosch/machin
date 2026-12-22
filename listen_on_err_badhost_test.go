package main

import (
	"strings"
	"testing"
)

// #807: binding an address the host does not own fails with -1; listen_on_err
// must hand back the reason as a value, and nothing may reach stderr.
func TestListenOnErrNonLocalHostReportsReason(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    fd, why := listen_on_err("203.0.113.77", 8123)
    println(fd)
    println(len(why) > 0)
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "-1") || !strings.Contains(out, "true") {
		t.Fatalf("want fd -1 and a non-empty reason; got:\n%s", out)
	}
	if strings.Contains(out, "listen_on:") {
		t.Fatalf("perror line leaked into output:\n%s", out)
	}
}
