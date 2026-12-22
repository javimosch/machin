package main

import (
	"strings"
	"testing"
)

// A port outside 0..65535 used to be truncated to 16 bits by htons/getaddrinfo
// and silently bound a different port (70000 bound 4464). It must fail instead.
func TestListenOnErrRejectsOutOfRangePort(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    fd, why := listen_on_err("127.0.0.1", 70000)
    println(str(fd) + " " + why)
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "-1 port out of range") {
		t.Fatalf("port 70000 should fail with a reason; got:\n%s", out)
	}
}
