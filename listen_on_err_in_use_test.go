package main

import (
	"fmt"
	"net"
	"strings"
	"testing"
)

// listen_on_err on a port another socket is already listening on returns -1
// and the OS reason "Address already in use".
func TestListenOnErrAddressInUse(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	out, rerr := RunCaptured(progFromSrc(t, fmt.Sprintf(`
func main() {
    fd, why := listen_on_err("127.0.0.1", %d)
    println(str(fd) + " [" + why + "]")
}`, port)))
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	if !strings.Contains(out, "-1 [Address already in use]") {
		t.Fatalf("want in-use reason; got:\n%s", out)
	}
}
