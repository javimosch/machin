package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #884: parse errors from encode/build name the file:line, show the source
// with a caret, and hint at Go-isms.
func TestParseErrorContext(t *testing.T) {
	dir := t.TempDir()
	cases := []struct{ name, src, want string }{
		{"chan", "func main() {\n    ch := make(chan int, 64)\n    println(1)\n}\n", "channels are unbounded"},
		{"esc", "func main() {\n    println(\"a\\x01\")\n}\n", "only \\n"},
	}
	for _, c := range cases {
		p := filepath.Join(dir, c.name+".src")
		if err := os.WriteFile(p, []byte(c.src), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, err := composeSources([]string{p})
		if err == nil {
			t.Fatalf("%s: expected error", c.name)
		}
		m := err.Error()
		if !strings.Contains(m, c.name+".src:1") || !strings.Contains(m, "^") || !strings.Contains(m, c.want) {
			t.Errorf("%s: missing context/hint:\n%s", c.name, m)
		}
	}
}

// #884: with several input files the error names the file that holds the
// offending declaration, not the first one.
func TestParseErrorContextNamesOffendingFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.src")
	bad := filepath.Join(dir, "bad.src")
	if err := os.WriteFile(good, []byte("func helper() {\n    println(1)\n}\n"), 0o644); err != nil {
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
	if !strings.Contains(m, "bad.src") || strings.Contains(m, "good.src") {
		t.Errorf("error should name bad.src only:\n%s", m)
	}
}

// #884: the "(at pos N)" form used by the make(chan T, n) error must place the
// caret at the offending offset, not at column 0.
func TestParseErrorContextCaretForParenthesizedPos(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.src")
	if err := os.WriteFile(p, []byte("func main() {\n    ch := make(chan int, 64)\n    println(1)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := composeSources([]string{p})
	if err == nil {
		t.Fatal("expected error")
	}
	for _, l := range strings.Split(err.Error(), "\n") {
		if strings.HasSuffix(l, "^") {
			if strings.TrimSuffix(l, "^") == "  " {
				t.Errorf("caret at column 0:\n%s", err)
			}
			return
		}
	}
	t.Errorf("no caret line:\n%s", err)
}
