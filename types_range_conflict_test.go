package main

import (
	"strings"
	"testing"
)

// These tests exercise the union-failure error branches inside tryRange
// (types.go) for each range-able kind: slice, string, and map. Each case
// assigns a loop variable a value incompatible with the type tryRange
// infers for it (e.g. slice index must be int, map value must match the
// map's value type), forcing the union() call inside tryRange to fail.

func TestRangeSliceKeyTypeConflict(t *testing.T) {
	prog, err := ParseProgram([]string{
		`func main() { s := []int{1, 2, 3} for i := range s { i = "oops" } }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Check(prog); err == nil || !strings.Contains(err.Error(), "type mismatch") {
		t.Fatalf("expected type mismatch error, got %v", err)
	}
}

func TestRangeSliceValueTypeConflict(t *testing.T) {
	prog, err := ParseProgram([]string{
		`func main() { s := []int{1, 2, 3} for i, v := range s { v = "oops" println(i) } }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Check(prog); err == nil || !strings.Contains(err.Error(), "type mismatch") {
		t.Fatalf("expected type mismatch error, got %v", err)
	}
}

func TestRangeStringKeyTypeConflict(t *testing.T) {
	prog, err := ParseProgram([]string{
		`func main() { s := "hi" for i := range s { i = "oops" } }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Check(prog); err == nil || !strings.Contains(err.Error(), "type mismatch") {
		t.Fatalf("expected type mismatch error, got %v", err)
	}
}

func TestRangeStringValueTypeConflict(t *testing.T) {
	prog, err := ParseProgram([]string{
		`func main() { s := "hi" for i, c := range s { c = 5 println(i) } }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Check(prog); err == nil || !strings.Contains(err.Error(), "type mismatch") {
		t.Fatalf("expected type mismatch error, got %v", err)
	}
}

func TestRangeMapKeyTypeConflict(t *testing.T) {
	prog, err := ParseProgram([]string{
		`func main() { m := make(map[string]int) m["a"] = 1 for k := range m { k = 5 } }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Check(prog); err == nil || !strings.Contains(err.Error(), "type mismatch") {
		t.Fatalf("expected type mismatch error, got %v", err)
	}
}

func TestRangeMapValueTypeConflict(t *testing.T) {
	prog, err := ParseProgram([]string{
		`func main() { m := make(map[string]int) m["a"] = 1 for k, v := range m { v = "oops" println(k) } }`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := Check(prog); err == nil || !strings.Contains(err.Error(), "type mismatch") {
		t.Fatalf("expected type mismatch error, got %v", err)
	}
}

// Issue #811: two range loops reusing `n` with different element types is a
// type error (variables are function-scoped — issue #507), but the deferred
// range resolution used to return union()'s bare "type mismatch: A vs B" with
// no variable, function, or cause. The error must now name all three.
func TestRangeReuseDifferentTypeNamesVariable(t *testing.T) {
	prog := progFromSrc(t, `
type P struct {
	name string
}
func f() (r) {
	for _, n := range []P{P{name: "x"}} {
		println(n.name)
	}
	for _, n := range []string{"y"} {
		println(n)
	}
	return 0
}
func main() { f() }
`)
	_, err := CompileToC(prog, false)
	if err == nil {
		t.Fatal("reusing a range variable with a different type typechecked")
	}
	msg := err.Error()
	for _, want := range []string{"'n'", `"f"`, "does not shadow", "function-scoped"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q missing %q", msg, want)
		}
	}
}

// The same reuse with the SAME element type stays legal — function scope means
// one binding, not one binding per loop.
func TestRangeReuseSameTypeCompiles(t *testing.T) {
	prog := progFromSrc(t, `
func main() {
	for _, n := range []int{1, 2} { println(n) }
	for _, n := range []int{3} { println(n + 1) }
}
`)
	if _, err := CompileToC(prog, false); err != nil {
		t.Fatalf("same-type range reuse should compile: %v", err)
	}
}
