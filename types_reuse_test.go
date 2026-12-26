package main

import (
	"fmt"
	"strings"
	"testing"
)

// TestInstanceReuseNestedHelpers is the #957 reproducer: each function calls
// the next one twice. Instantiation used to follow call PATHS, so depth n
// cost 2^n instances (and ran out of memory around n=20) even though every
// copy deduplicated to one C function. With rigid-signature reuse the count
// must stay linear.
func TestInstanceReuseNestedHelpers(t *testing.T) {
	const depth = 24
	var decls []string
	for i := 0; i < depth; i++ {
		decls = append(decls, fmt.Sprintf(
			"func f%d(x) (v) { v = f%d(x) + f%d(x + 1.0) }", i, i+1, i+1))
	}
	decls = append(decls,
		fmt.Sprintf("func f%d(x) (v) { v = x * 0.5 }", depth),
		"func main() { println(str(f0(1.0))) }")

	c := checkerFromProgram(t, decls...)
	// One instance per function plus main — nowhere near the 2^depth call
	// paths the old per-call-site instantiation produced.
	if got, want := len(c.instOrder), depth+2; got != want {
		t.Fatalf("instances: got %d, want %d (linear, not per-call-path)", got, want)
	}
	if got := len(c.Reps()); got != depth+2 {
		t.Fatalf("reps: got %d, want %d", got, depth+2)
	}
}

// TestInstanceReuseKeepsPolymorphism guards the other side of #957: reuse may
// only fire on rigid signatures, so a function called at two different types
// must still get two instances.
func TestInstanceReuseKeepsPolymorphism(t *testing.T) {
	c := checkerFromProgram(t,
		"func poly(x) (v) { v = x * 2 }",
		"func main() { a := poly(3)  b := poly(2.5)  println(str(a), str(b)) }")

	var sigs []string
	for _, inst := range c.Reps() {
		if c.instFn[inst].Name == "poly" {
			sigs = append(sigs, c.sigString(inst))
		}
	}
	if len(sigs) != 2 {
		t.Fatalf("poly instances: got %v, want 2 distinct signatures", sigs)
	}
}

// TestInstanceReuseKeepsReturnPolymorphism covers the subtle case reuse must
// NOT merge: same rigid argument types, but each caller pins the (otherwise
// unconstrained) return differently. Fresh instances keep the two signatures
// apart; sharing one instance would force a spurious conflict.
func TestInstanceReuseKeepsReturnPolymorphism(t *testing.T) {
	c := checkerFromProgram(t,
		"func f(x) (v) { }",
		`func main() { a := f(1.0) + "s"  b := f(2.0) + 1  println(a, b) }`)

	var sigs []string
	for _, inst := range c.Reps() {
		if c.instFn[inst].Name == "f" {
			sigs = append(sigs, c.sigString(inst))
		}
	}
	if len(sigs) != 2 {
		t.Fatalf("f instances: got %v, want 2 distinct return signatures", sigs)
	}
	for _, s := range sigs {
		if !strings.HasPrefix(s, "(float)") {
			t.Fatalf("f signature %q: want float params", s)
		}
	}
}
