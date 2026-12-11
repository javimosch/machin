package main

import (
	"strings"
	"testing"
)

// A mismatch on a literal argument used to name the first string variable in the
// whole program, because all strings share one type slot (#755).
func TestMismatchIsNotBlamedOnAnUnrelatedVariable(t *testing.T) {
	prog := progFromSrc(t, `
func a() { name := "x"
    return name
}
func main() {
    println(a())
    println(str(byte_at("s", 0)))
}`)
	_, err := CompileToC(prog, false)
	if err == nil {
		t.Fatal("byte_at(string) typechecked")
	}
	msg := err.Error()
	if !strings.Contains(msg, `in "main"`) || !strings.Contains(msg, `byte_at("s", 0)`) || strings.Contains(msg, "name") {
		t.Fatalf("misattributed: %s", msg)
	}
}

// A deferred x[i] = v type conflict used to surface union()'s bare
// "type mismatch: A vs B" — no function, no line (issue #811, same defect as
// the range path). It now names the enclosing function like every other
// deferred-resolution error.
func TestIndexAssignMismatchNamesFunction(t *testing.T) {
	prog := progFromSrc(t, `
func main() {
	s := []int{1, 2}
	s[0] = "x"
	println(s[0])
}`)
	_, err := CompileToC(prog, false)
	if err == nil {
		t.Fatal("assigning a string into []int typechecked")
	}
	if msg := err.Error(); !strings.Contains(msg, `in "main"`) {
		t.Fatalf("index-assign mismatch names nothing: %s", msg)
	}
}
