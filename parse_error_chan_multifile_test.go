package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #884: the make(chan T, n) hint must also work across several .src inputs,
// naming the offending file and line.
func TestChanCapacityHintNamesFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.src")
	bad := filepath.Join(dir, "bad.src")
	if err := os.WriteFile(good, []byte("func helper() (int) {\n    return 1\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("func main() {\n    ch := make(chan int, 64)\n    println(1)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := composeSources([]string{good, bad})
	if err == nil {
		t.Fatal("expected error")
	}
	m := err.Error()
	if !strings.Contains(m, "bad.src") || strings.Contains(m, "good.src") || !strings.Contains(m, "channels are unbounded") {
		t.Errorf("want bad.src and the unbounded-channel hint:\n%s", m)
	}
}
