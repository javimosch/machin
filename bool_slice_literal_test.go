package main

import (
	"strings"
	"testing"
)

// A bool is a 4-byte C int, so a []bool must be written 4 bytes an item too. The
// non-empty literal used the 8-byte int builder, which left a zero between every
// pair of items: nine trues read back as five.

func TestBoolSliceLiteralKeepsEveryItem(t *testing.T) {
	prog := progFromSrc(t, `
func count(xs) (n) {
    for _, b := range xs { if b { n = n + 1 } }
}

func show(xs) (s) {
    s = ""
    for _, b := range xs { if b { s = s + "1" } else { s = s + "0" } }
}

func main() {
    a := []bool{true, true, true, true, true, true, true, true, true}
    println("nine=" + str(count(a)) + "/" + str(len(a)))
    println("mixed=" + show([]bool{true, false, false, true, true, false, true}))
    t := true
    f := false
    x := 3
    println("exprs=" + show([]bool{t, f, x > 2, x == 4, !f, t && f, x != 0}))
    a[8] = false
    a = append(a, true)
    println("edited=" + show(a))
    println("nested=" + show([][]bool{[]bool{false, true, true}}[0]))
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, want := range []string{"nine=9/9\n", "mixed=1001101\n", "exprs=1010101\n", "edited=1111111101\n", "nested=011\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// The same width fault for a map keyed by bool: its keys were collected 8 bytes
// apiece and read back 4 bytes apiece by keys, range, json and copy.
func TestBoolMapKeysReadBack(t *testing.T) {
	prog := progFromSrc(t, `
func main() {
    m := make(map[bool]int)
    m[true] = 10
    m[false] = 20
    sum := 0
    for k, v := range m { if k { sum = sum + v * 100 } else { sum = sum + v } }
    println("range=" + str(sum))
    yes := 0
    ks := keys(m)
    for _, k := range ks { if k { yes = yes + 1 } }
    println("keys=" + str(yes) + "/" + str(len(ks)))
    c := copy(m)
    println("copy=" + str(c[true]) + "," + str(c[false]) + "," + str(len(c)))
    j := json(m)
    println("json=" + str(contains(j, "\"1\":10")) + str(contains(j, "\"0\":20")))
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, want := range []string{"range=1020\n", "keys=1/2\n", "copy=10,20,2\n", "json=truetrue\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}
