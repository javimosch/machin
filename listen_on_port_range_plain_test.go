package main

import (
	"strings"
	"testing"
)

// listen_on (the non-_err form) must also reject a port outside 0..65535
// instead of truncating it to 16 bits and binding a different port.
func TestListenOnRejectsOutOfRangePort(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    println(listen_on("127.0.0.1", 70000))
    println(listen_on("127.0.0.1", -1))
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "-1\n-1") {
		t.Fatalf("out-of-range ports should return -1; got:\n%s", out)
	}
}
