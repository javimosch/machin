package main

import (
	"strings"
	"testing"
)

// resolveDeferred decides slice or map for a still-unbound base from every index use in the base's
// class. Here two elements of one list join that class only while resolveDeferred runs, and the
// string key that makes it a map is on the other one, so union must keep Checker.indexClass.
func TestIndexBaseSeesKeysOfAClassMergedWhileResolving(t *testing.T) {
	typ := "type T struct {\n  rows []map[string]int\n  k string\n}"
	f := `func f(s) (r) {
  x := s.rows
  first := x[0]
  second := x[1]
  r = second[s.k] + first["b"]
}`
	main := `func main() {
  m := make(map[string]int)
  m["a"] = 2
  m["b"] = 5
  println(f(T{[]map[string]int{m, m}, "a"}))
}`
	if got := strings.TrimSpace(runProg(t, typ, f, main)); got != "7" {
		t.Fatalf("want 7, got %q", got)
	}
}
