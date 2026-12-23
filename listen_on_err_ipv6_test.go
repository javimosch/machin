package main

import (
	"net"
	"strings"
	"testing"
)

// listen_on_err on the IPv6 loopback literal "::1" succeeds with an empty
// reason (skipped where the host has no IPv6 loopback).
func TestListenOnErrIPv6LoopbackSucceeds(t *testing.T) {
	if l, err := net.Listen("tcp6", "[::1]:0"); err != nil {
		t.Skip("no IPv6 loopback")
	} else {
		l.Close()
	}
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    fd, why := listen_on_err("::1", 0)
    println(str(fd >= 0) + " [" + why + "]")
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "true []") {
		t.Fatalf("::1 should bind with an empty reason; got:\n%s", out)
	}
}
