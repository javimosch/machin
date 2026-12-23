package main

import (
	"fmt"
	"net"
	"strings"
	"testing"
)

// #807: a port held by a listen_on_err fd reports "Address already in use"
// to a second caller, and binds again once the first fd is closed.
func TestListenOnErrRebindAfterClose(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	out, rerr := RunCaptured(progFromSrc(t, fmt.Sprintf(`
func main() {
    a, wa := listen_on_err("127.0.0.1", %d)
    b, wb := listen_on_err("127.0.0.1", %d)
    println("second " + str(b) + " [" + wb + "]")
    if a >= 0 {
        close(a)
    }
    c, wc := listen_on_err("127.0.0.1", %d)
    println("third " + str(c >= 0) + " [" + wc + "]" + str(len(wa)))
    if c >= 0 {
        close(c)
    }
}`, port, port, port)))
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	if !strings.Contains(out, "second -1 [Address already in use]") ||
		!strings.Contains(out, "third true []0") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}
