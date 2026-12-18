package main

import (
	"strings"
	"testing"
)

// #873: there is no `freeze` yet, but a package global is the supported way to
// share one large read-only value across goroutines without a per-goroutine
// deep copy. Written once before the `go` statements, only read afterwards, it
// is race-free under --race-safe and every worker sees the same data.
func TestSharedGlobalReadOnlyAcrossGoroutines(t *testing.T) {
	scene := `var scene = []int{}`
	sum := `func sum(id, out) {
	s := 0
	i := 0
	for i < len(scene) {
		s = s + scene[i]
		i = i + 1
	}
	out <- s
}`
	main := `func main() {
	i := 0
	for i < 20000 {
		scene = append(scene, i)
		i = i + 1
	}
	out := make(chan int)
	g := 0
	for g < 8 {
		go sum(g, out)
		g = g + 1
	}
	t := 0
	g = 0
	for g < 8 {
		t = t + <-out
		g = g + 1
	}
	println(t)
}`
	var decls []string
	for _, d := range []string{scene, sum, main} {
		decls = append(decls, normalize(d))
	}
	prog, err := ParseProgram(decls)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := raceGate(prog); err != nil {
		t.Fatalf("--race-safe rejects the shared read-only global: %v", err)
	}
	out := runProg(t, scene, sum, main)
	// 8 workers x sum(0..19999) = 8 * 199990000
	if got := strings.TrimSpace(out); got != "1599920000" {
		t.Fatalf("got %q, want 1599920000", got)
	}
}
