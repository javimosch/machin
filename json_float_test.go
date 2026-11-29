package main

import (
	"strings"
	"testing"
)

// json() must write floats so they read back exactly (#774): %g kept 6
// significant digits, so saving and loading silently changed the value.
func TestJSONFloatRoundTrips(t *testing.T) {
	out := strings.TrimSpace(runFullProg(t, `type W struct { v float  xs []float }
func main() {
    third := 1.0
    third = third / 3.0
    sum := 0.1
    sum = sum + 0.2
    vals := []float{1234567.89, 100000005.0, third, sum, 0.1, -2.5, 0.0, 1e300, 5e-324, 9007199254740993.0}
    i := 0
    while i < len(vals) {
        j := json(vals[i])
        if parse_float(j) != vals[i] { println("LOST " + j) }
        i = i + 1
    }
    println(json(1234567.89))
    println(json(0.1))
    println(json(100000005.0))
    println(json(sum))
    w := parse(json(W{v: third, xs: []float{1234567.89, sum}}), W{})
    println(str(w.v == third && w.xs[0] == 1234567.89 && w.xs[1] == sum))
    println(str(1234567.89))
}`))
	want := "1234567.89\n0.1\n100000005\n0.30000000000000004\ntrue\n1.23457e+06"
	if out != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
}

// Short decimals are written without snprintf. The text must be what the general
// path writes, at the edges of that shortcut too: where %g switches to an
// exponent, at 15 digits, and past 9 decimal places.
func TestJSONFloatShortDecimalEdges(t *testing.T) {
	cases := []struct{ lit, want string }{
		{"0.0001", "0.0001"}, {"0.000099999", "9.9999e-05"}, {"0.0 - 0.0001", "-0.0001"},
		{"999999999999999.0", "999999999999999"}, {"1000000000000000.0", "1e+15"},
		{"99999999999999.9", "99999999999999.9"}, {"100.0", "100"}, {"0.0 - 0.5", "-0.5"},
		{"2.000000001", "2.000000001"}, {"0.123456789", "0.123456789"}, {"0.1234567891", "0.1234567891"},
		{"48.856614", "48.856614"}, {"1795956981.5", "1795956981.5"}, {"0.0", "0"},
	}
	var body, want strings.Builder
	for _, c := range cases {
		body.WriteString("    println(json(" + c.lit + "))\n")
		want.WriteString(c.want + "\n")
	}
	got := runProg(t, "func main() {\n"+body.String()+"}")
	if got != want.String() {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want.String())
	}
}
