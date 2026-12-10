package main

import "testing"

// mono_ns (monotonic nanoseconds): never goes backwards, advances across a
// sleep, and counts in nanoseconds rather than a coarser unit.
func TestMonoNs(t *testing.T) {
	got := runNative(t, `func main(){ a := mono_ns() b := mono_ns() println(b >= a) c := mono_ns() sleep(20) d := mono_ns() - c println(d >= 15000000) println(d < 5000000000) }`)
	want := "true\ntrue\ntrue\n"
	if got != want {
		t.Fatalf("mono_ns: got %q, want %q", got, want)
	}
}
