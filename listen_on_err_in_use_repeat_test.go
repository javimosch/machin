package main

import (
	"fmt"
	"net"
	"strings"
	"testing"
)

// #807: a failed listen_on_err leaves no state behind; repeating the call on
// a taken port yields the same fd and reason both times.
func TestListenOnErrInUseRepeatable(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	out, rerr := RunCaptured(progFromSrc(t, fmt.Sprintf(`
func main() {
    fd1, why1 := listen_on_err("127.0.0.1", %d)
    fd2, why2 := listen_on_err("127.0.0.1", %d)
    println("same " + str(fd1 == fd2 && why1 == why2))
}`, port, port)))
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	if !strings.Contains(out, "same true") {
		t.Fatalf("repeat failures differ; got:\n%s", out)
	}
}
