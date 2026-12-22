package main

import (
	"strings"
	"testing"
)

// listen_on_err with port 0 (the lowest in-range port) asks the OS for a free
// port: it binds, the reason is empty, and two calls get distinct sockets (#807).
func TestListenOnErrPortZeroBindsTwice(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    a, wa := listen_on_err("127.0.0.1", 0)
    b, wb := listen_on_err("127.0.0.1", 0)
    println(str(a >= 0) + " " + str(b >= 0) + " " + str(a != b) + " [" + wa + wb + "]")
    if a >= 0 { close(a) }
    if b >= 0 { close(b) }
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "true true true []") {
		t.Fatalf("port 0 should bind twice with empty reasons; got:\n%s", out)
	}
}
