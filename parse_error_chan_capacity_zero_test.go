package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #884: even a capacity of 0 (Go's "unbuffered" spelling) is rejected with
// the unbounded-channel hint rather than a bare byte-offset error.
func TestChanCapacityZeroHint(t *testing.T) {
	f := filepath.Join(t.TempDir(), "z.src")
	if err := os.WriteFile(f, []byte("func main() {\n    ch := make(chan string, 0)\n    println(1)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := composeSources([]string{f})
	if err == nil {
		t.Fatal("expected error")
	}
	m := err.Error()
	if !strings.Contains(m, "z.src") || !strings.Contains(m, "channels are unbounded") {
		t.Errorf("want z.src and the unbounded-channel hint:\n%s", m)
	}
}
