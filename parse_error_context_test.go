package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #884: parse errors from encode/build name the file:line:col, show the
// offending source line with a caret, and hint at Go-isms.
func TestParseErrorContext(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name, src string
		want      []string
	}{
		{"chan", "func main() {\n    ch := make(chan int, 64)\n    println(1)\n}\n",
			[]string{"chan.src:2:24", "ch := make(chan int, 64)", "channels are unbounded"}},
		{"esc", "func main() {\n    println(\"a\\x01\")\n}\n",
			[]string{"esc.src:2:15", "println(\"a\\x01\")", "only \\n"}},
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
		if !strings.Contains(m, "^") {
			t.Errorf("%s: missing caret:\n%s", c.name, m)
		}
		for _, w := range c.want {
			if !strings.Contains(m, w) {
				t.Errorf("%s: missing %q in:\n%s", c.name, w, m)
			}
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

// #884: `machin build`/`run` read loose .mfl through loadMFL — the same
// file:line:col + source line + hint must appear there too.
func TestParseErrorContextLoadMFL(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "bad.mfl")
	src := "func main() {\n    ch := make(chan int, 64)\n    println(1)\n}\n"
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := loadMFL(p)
	if err == nil {
		t.Fatal("expected error")
	}
	m := err.Error()
	for _, w := range []string{"bad.mfl:2:24", "ch := make(chan int, 64)", "channels are unbounded", "^"} {
		if !strings.Contains(m, w) {
			t.Errorf("loadMFL error missing %q in:\n%s", w, m)
		}
	}
}

// #884: a parse error inside a top-level `var` initializer also gets context.
func TestParseErrorContextGlobalVar(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "g.src")
	src := "var ch = make(chan int, 8)\n\nfunc main() {\n    println(1)\n}\n"
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := composeSources([]string{p})
	if err == nil {
		t.Fatal("expected error")
	}
	m := err.Error()
	for _, w := range []string{"g.src:1:", "make(chan int, 8)", "channels are unbounded"} {
		if !strings.Contains(m, w) {
			t.Errorf("var decl error missing %q in:\n%s", w, m)
		}
	}
}
