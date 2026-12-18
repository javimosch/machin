package main

import (
	"strings"
	"testing"
)

// #883: closures made in one loop share the box of a captured string. Each
// `go` spawn must freeze/thaw its own copy, or a second spawn freezes a
// pointer an earlier goroutine already freed (heap corruption).
func TestGoClosureSharedStringCell(t *testing.T) {
	work := `func work(ch, f) {
	n := f(1)
	ch <- n
}`
	main := `func main() {
	token := "0123456789abcdef0123456789abcdef0123456789abcdef"
	ch := make(chan int)
	total := 0
	round := 0
	for round < 100 {
		k := 0
		for k < 40 {
			go work(ch, func(x) { return len(token) + x })
			k = k + 1
		}
		k = 0
		for k < 40 {
			total = total + <-ch
			k = k + 1
		}
		round = round + 1
	}
	println(total)
}`
	for i := 0; i < 3; i++ {
		out := runProg(t, work, main)
		if strings.TrimSpace(out) != "196000" {
			t.Fatalf("run %d: got %q, want 196000", i, out)
		}
	}
}
