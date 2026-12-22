package main

import (
	"strings"
	"testing"
)

// listen_on_err with the explicit wildcard host "0.0.0.0" binds like the empty
// host does: a valid fd and an empty reason (#807).
func TestListenOnErrExplicitWildcardBinds(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    fd, why := listen_on_err("0.0.0.0", 0)
    println(str(fd >= 0) + " [" + why + "]")
    if fd >= 0 { close(fd) }
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "true []") {
		t.Fatalf("0.0.0.0 should bind with an empty reason; got:\n%s", out)
	}
}
