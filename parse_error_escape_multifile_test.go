package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #884: an unsupported string escape across several .src inputs must name the
// offending file and carry the chr()/bytes hint.
func TestBadEscapeNamesFileWithHint(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.src")
	bad := filepath.Join(dir, "bad.src")
	if err := os.WriteFile(good, []byte("func main() {\n    println(1)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("func f() {\n    s := \"x\\x01\"\n    println(s)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := composeSources([]string{good, bad})
	if err == nil {
		t.Fatal("expected error")
	}
	m := err.Error()
	if !strings.Contains(m, "bad.src") || strings.Contains(m, "good.src") || !strings.Contains(m, "unknown escape") || !strings.Contains(m, "chr()") {
		t.Errorf("want bad.src, the escape error and the chr() hint:\n%s", m)
	}
}
