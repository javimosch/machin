package main

import (
	"strings"
	"testing"
)

// listen(port) (the one-argument form) must also reject a port outside
// 0..65535 with -1 rather than truncating it to 16 bits (#807).
func TestListenPlainRejectsOutOfRangePort(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    println(listen(65536))
    println(listen(-1))
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "-1\n-1") {
		t.Fatalf("out-of-range ports should return -1; got:\n%s", out)
	}
}
