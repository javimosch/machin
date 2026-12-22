package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #884: with several .src inputs, the parse error must name the file that
// holds the mistake, not the first one.
func TestParseErrorNamesOffendingFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.src")
	bad := filepath.Join(dir, "bad.src")
	if err := os.WriteFile(good, []byte("func helper() int {\n    return 1\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("func main() {\n    println(\"a\\q\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := composeSources([]string{good, bad})
	if err == nil {
		t.Fatal("expected error")
	}
	m := err.Error()
	if !strings.Contains(m, "bad.src:1") || strings.Contains(m, "good.src") {
		t.Errorf("error should name bad.src only:\n%s", m)
	}
}
