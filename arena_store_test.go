package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// arena_store_test.go — ARENA001 for stores that happen away from the block's
// own statements: through a callee, through a closure, and over a channel.

func arena001(t *testing.T, src string) []arenaFinding {
	t.Helper()
	var out []arenaFinding
	for _, f := range arenaEscapes(t, splitDecls(src)...) {
		if f.Code == "ARENA001" {
			out = append(out, f)
		}
	}
	return out
}

// splitDecls cuts a fixture at lines that start a top-level declaration.
func splitDecls(src string) []string {
	var out []string
	cur := ""
	for _, ln := range strings.Split(src, "\n") {
		if (strings.HasPrefix(ln, "func ") || strings.HasPrefix(ln, "type ") || strings.HasPrefix(ln, "var ")) && cur != "" {
			out = append(out, cur)
			cur = ""
		}
		cur += " " + strings.TrimSpace(ln)
	}
	return append(out, cur)
}

func TestArenaStoreElsewhereIsReported(t *testing.T) {
	cases := []struct{ name, src, want string }{
		{"param_element", `func set(w, i) { w[0] = "el-" + str(i) }
func main() { w := []string{"b"}
arena { set(w, 7) }
println(w[0]) }`, "`w` outlives"},
		{"param_field_of_element", `type E struct { name string }
func set(w, i) { w[0].name = "p-" + str(i) }
func main() { w := []E{E{name: "b"}}
arena { set(w, 1) }
println(w[0].name) }`, "`set()`"},
		{"param_whole_struct", `type E struct { name string }
func set(w, i) { w[0] = E{name: "p-" + str(i)} }
func main() { w := []E{E{name: "b"}}
arena { set(w, 1) }
println(w[0].name) }`, "`w` outlives"},
		{"direct_struct_of_string", `type E struct { name string }
func main() { w := []E{E{name: "b"}}
arena { w[0] = E{name: "d-" + str(1)} }
println(w[0].name) }`, "`w` outlives"},
		{"returned_value", `func mk(i) (r) { r = "ret-" + str(i) }
func set(w, i) { w[0] = mk(i) }
func main() { w := []string{"a"}
arena { set(w, 3) }
println(w[0]) }`, "`w` outlives"},
		{"two_hops_map", `func b(m, i) { m["k"] = "v-" + str(i) }
func a(m, i) { b(m, i) }
func main() { m := make(map[string]string)
arena { a(m, 1) }
println(m["k"]) }`, "`a()`"},
		{"callee_alias_local", `func set(g, i) { row := g[0]
row[0] = "r-" + str(i) }
func main() { g := [][]string{[]string{"a"}}
arena { set(g, 1) }
println(g[0][0]) }`, "`g` outlives"},
		{"block_alias_local", `func main() { g := [][]string{[]string{"a"}}
arena { row := g[0]
row[0] = "r-" + str(1) }
println(g[0][0]) }`, "`g` outlives"},
		{"fresh_argument_stored", `func put(w, s) { w[0] = s }
func main() { w := []string{"a"}
arena { put(w, "x" + str(1)) }
println(w[0]) }`, "`put()`"},
		{"global_through_parameter", `var g = []string{"a"}
func set(w, i) { w[0] = "e" + str(i) }
func main() { arena { set(g, 1) }
println(g[0]) }`, "`g` outlives"},
		{"global_through_alias", `var g = [][]string{[]string{"a"}}
func set(i) { row := g[0]
row[0] = "e" + str(i) }
func main() { arena { set(1) }
println(g[0][0]) }`, "`g` outlives"},
		{"call_in_expression", `func set(w) (r) { w[0] = "e" + str(1)
r = 1 }
func main() { w := []string{"a"}
arena { n := set(w)
println(str(n)) }
println(w[0]) }`, "`w` outlives"},
		{"escape_in_callee_block", `func set(w, i) { arena { w[0] = escape("e" + str(i)) } }
func main() { w := []string{"a"}
arena { set(w, 1) }
println(w[0]) }`, "`set()`"},
		{"closure_captured_slice", `func main() { w := []string{"a"}
set := func(i) { w[0] = "cl-" + str(i) }
arena { set(8) }
println(w[0]) }`, "closure `set`"},
		{"closure_captured_variable", `func main() { s := ""
set := func(i) { s = "cl-" + str(i)
println(s) }
arena { set(8) }
println(s) }`, "`s` outlives"},
		{"closure_defined_in_block", `func main() { w := []string{"a"}
arena { set := func() { w[0] = "in-" + str(1) }
set() }
println(w[0]) }`, "`w` outlives"},
		{"closure_passed_to_callee", `func run(f) { f() }
func main() { s := ""
arena { run(func() { s = "hi-" + str(1)
println(s) }) }
println(s) }`, "`s` outlives"},
		{"closure_stored_by_callee", `type H struct { run func }
func set(h, i) { s := "s-" + str(i)
h[0].run = func() { println(s) } }
func main() { h := []H{H{run: func() { println("a") }}}
arena { set(h, 1) }
f := h[0].run
f() }`, "`h` outlives"},
		{"global_struct_holding_closure", `type E struct { run func }
var g = []E{}
func main() { arena { s := "x" + str(1)
g = []E{E{run: func() { println(s) }}} }
f := g[0].run
f() }`, "`g` outlives"},
		{"recv_into_outer", `func feed(c) { c <- "x" }
func main() { c := make(chan string)
go feed(c)
s := ""
arena { s = <-c }
println(s) }`, "`s` outlives"},
		{"recv_in_callee", `func feed(c) { c <- "x" }
func take(w, c) { w[0] = <-c }
func main() { c := make(chan string)
go feed(c)
w := []string{"a"}
arena { take(w, c) }
println(w[0]) }`, "`take()`"},
		{"make_slice_into_outer", `func main() { w := [][]int{[]int{1}}
arena { w[0] = make([]int, 3) }
println(str(len(w[0]))) }`, "`w` outlives"},
		{"closure_sent", `func main() { c := make(chan func)
arena { s := "c-" + str(1)
c <- func() { println(s) } }
f := <-c
f() }`, "sent on a channel"},
		{"closure_sent_by_callee", `func tx(c, i) { s := "c-" + str(i)
c <- func() { println(s) } }
func main() { c := make(chan func)
arena { tx(c, 1) }
f := <-c
f() }`, "`tx()` sends"},
		{"channel_sent_by_callee", `func tx(d) { c := make(chan int)
d <- c }
func main() { d := make(chan chan int)
arena { tx(d) }
x := <-d
close(x) }`, "`tx()` sends"},
	}
	for _, tc := range cases {
		fs := arena001(t, tc.src)
		ok := false
		for _, f := range fs {
			if f.Decl == "main" && strings.Contains(f.Detail, tc.want) {
				ok = true
			}
		}
		if !ok {
			t.Errorf("%s: want a finding containing %q, got %+v", tc.name, tc.want, fs)
		}
	}
}

// Every program here is correct: nothing allocated in a block outlives it.
func TestArenaStoreElsewhereNoFalsePositive(t *testing.T) {
	cases := []struct{ name, src string }{
		{"per_frame_update", `type E struct { x int
name string
tags []string }
func update(w) { i := 0
while i < len(w) { e := w[i]
e.x = e.x + 1
w[i] = e
i = i + 1 } }
func main() { w := []E{E{x: 0, name: "n" + str(1), tags: []string{"a"}}}
arena { update(w) }
println(w[0].name) }`},
		{"swaps", `func swap(w) { t := w[0]
w[0] = w[1]
w[1] = t }
func main() { w := []string{"a", "b"}
arena { swap(w) }
println(w[0]) }`},
		{"share_rows", `func share(r) { r[1] = r[0] }
func main() { r := [][]int{[]int{1}, []int{2}}
arena { share(r) }
println(str(r[1][0])) }`},
		{"literal_and_old_values", `func set(w, m, s) { w[0] = "lit"
w[1] = s
m["a"] = s }
func main() { w := []string{"a", "b"}
m := make(map[string]string)
p := "p" + str(1)
arena { set(w, m, p) }
println(w[0]) }`},
		// the runtime copies what is stored straight into a global
		{"global_store_in_callee", `var g = []string{"a"}
var h = ""
func set(s) { g[0] = "e" + s
h = s }
func main() { arena { set("a" + str(1)) }
println(g[0] + h) }`},
		{"global_struct_of_strings", `type E struct { name string }
var g = E{name: "a"}
var h = E{name: "a"}
func set() { h = E{name: "c" + str(1)} }
func main() { arena { g = E{name: "b" + str(1)}
set() }
println(g.name + h.name) }`},
		{"global_made_or_received", `var g = []int{}
var h = ""
func feed(c) { c <- "x" }
func main() { c := make(chan string)
go feed(c)
arena { g = make([]int, 2)
h = <-c }
println(h + str(len(g))) }`},
		{"scalars_only", `type E struct { x int
name string }
func step(w, m, s) { w[0].x = w[0].x + len("a" + s)
m[0] = len(s + "!") }
func main() { w := []E{E{x: 1, name: "n"}}
m := make(map[int]int)
arena { step(w, m, "q" + str(1)) }
println(str(w[0].x)) }`},
		{"callee_fills_block_local", `func fill(out, n) { out[0] = "f" + str(n) }
func main() { total := 0
arena { tmp := []string{""}
fill(tmp, 1)
total = total + len(tmp[0]) }
println(str(total)) }`},
		{"callee_mutates_struct_copy", `type P struct { name string }
func relabel(p) (n) { p.name = "x" + p.name
n = len(p.name) }
func main() { p := P{name: "a"}
n := 0
arena { n = relabel(p) }
println(p.name + str(n)) }`},
		{"pure_helper", `func join2(a, b) (r) { parts := []string{}
parts = append(parts, a)
parts = append(parts, b)
r = join(parts, ",") }
func main() { n := 0
arena { n = len(join2("a", "b")) }
println(str(n)) }`},
		{"closure_scalar", `func main() { n := 0
w := []int{0}
add := func(i) { n = n + len("a" + str(i))
w[0] = n }
arena { add(1) }
println(str(w[0])) }`},
		{"closure_local_to_block", `func main() { arena { s := ""
f := func() { s = "a" + str(1)
println(s) }
f()
println(s) } }`},
		{"escaped", `func main() { w := []string{"a"}
s := ""
arena { s = escape("e" + str(1)) }
println(s + w[0]) }`},
		{"recv_scalar_and_channel", `func feed(c, d) { c <- 1
d <- c }
func main() { c := make(chan int)
d := make(chan chan int)
go feed(c, d)
n := 0
e := c
arena { n = <-c
e = <-d }
close(e)
println(str(n)) }`},
		{"send_closure_over_old_value", `func tx(c, s) { c <- func() { println(s) } }
func main() { c := make(chan func)
s := "o" + str(1)
arena { tx(c, s) }
f := <-c
f() }`},
		{"send_strings", `func tx(c, i) { c <- []string{"a" + str(i)} }
func main() { c := make(chan []string)
arena { tx(c, 1) }
x := <-c
println(x[0]) }`},
	}
	for _, tc := range cases {
		if fs := arena001(t, tc.src); len(fs) != 0 {
			t.Errorf("%s: correct program, got %+v", tc.name, fs)
		}
	}
}

// recursiveStruct is `type N struct` with n slice-of-itself fields and a string.
func recursiveStruct(n int) (decl, lit string) {
	decl, lit = "type N struct {\n", "N{"
	for i := 0; i < n; i++ {
		decl += fmt.Sprintf("f%d []N\n", i)
		lit += fmt.Sprintf("f%d: []N{}, ", i)
	}
	return decl + "s string\n}\n", lit + `s: "a" + str(1)}`
}

// A type walk that revisits a struct once per path costs fields^depth: ten slice
// fields of the struct itself used to exhaust memory.
func TestArenaRecursiveStructTypesAreLinear(t *testing.T) {
	decl, lit := recursiveStruct(40)
	src := decl + `func main() { w := []N{}
arena { x := []N{}
y := ` + lit + `
x = append(x, y)
println(x[0].s) }
println(str(len(w))) }`
	within(t, 5*time.Second, func() {
		if fs := arena001(t, src); len(fs) != 0 {
			t.Errorf("block-local values, got %+v", fs)
		}
	})

	// the same shape sent on a channel walks the type looking for a channel
	send := decl + `func main() { c := make(chan N)
arena { y := ` + lit + `
c <- y }
x := <-c
println(x.s) }`
	within(t, 5*time.Second, func() {
		if fs := arena001(t, send); len(fs) != 0 {
			t.Errorf("a copied struct send, got %+v", fs)
		}
	})
}

// A chain of by-value structs, each holding the next one many times.
func TestArenaSharedStructTypesAreLinear(t *testing.T) {
	src := ""
	const n, width = 12, 12
	for i := 0; i < n; i++ {
		src += fmt.Sprintf("type S%d struct {\n", i)
		for j := 0; j < width; j++ {
			src += fmt.Sprintf("f%d S%d\n", j, i+1)
		}
		src += "}\n"
	}
	src += fmt.Sprintf("type S%d struct {\nn int\n}\n", n)
	src += `var g = []S0{}
func put(w, v) { w[0] = v }
func main() { arena { v := S0{}
w := []S0{v}
put(w, v)
g = w } }`
	within(t, 5*time.Second, func() { arena001(t, src) })
}

// A channel buried under more levels than the old depth limit is still found.
func TestArenaDeepStructChannelIsReported(t *testing.T) {
	src := ""
	for i := 0; i < 20; i++ {
		src += fmt.Sprintf("type D%d struct {\nnext []D%d\n}\n", i, i+1)
	}
	src += `type D20 struct {
c chan int
}
func main() { c := make(chan D0)
arena { y := D0{next: []D1{}}
c <- y }
x := <-c
println(str(len(x.next))) }`
	if fs := arena001(t, src); len(fs) == 0 {
		t.Errorf("want a finding for a struct that can carry a channel")
	}
}

// One function walk per function, not one per arena block.
func TestArenaManyBlocksCheckTime(t *testing.T) {
	src := `func set(w, i) { w[0] = "e" + str(i) }
func main() { w := []string{"a"}
n := 0
`
	for i := 0; i < 2000; i++ {
		src += fmt.Sprintf("x%d := \"v\" + str(n)\nn = n + len(x%d)\narena { set(w, n) }\n", i, i)
	}
	src += "println(w[0]) }"
	within(t, 8*time.Second, func() {
		if fs := arena001(t, src); len(fs) != 1 {
			t.Errorf("want one finding, got %d", len(fs))
		}
	})
}

func within(t *testing.T, limit time.Duration, f func()) {
	t.Helper()
	start := time.Now()
	f()
	if d := time.Since(start); d > limit {
		t.Errorf("check took %v, limit %v", d, limit)
	}
}
