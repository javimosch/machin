package main

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// runNative parses readable function sources, round-trips them through base64
// (the real machine-first path), compiles to native via cc, runs, and returns
// stdout.
func runNative(t *testing.T, funcs ...string) string {
	t.Helper()
	var fns []*FuncDecl
	for _, f := range funcs {
		enc := base64.StdEncoding.EncodeToString([]byte(normalize(f)))
		raw, err := base64.StdEncoding.DecodeString(enc)
		if err != nil {
			t.Fatalf("b64: %v", err)
		}
		fn, err := ParseFunc(string(raw))
		if err != nil {
			t.Fatalf("parse %q: %v", f, err)
		}
		fns = append(fns, fn)
	}
	out, err := RunCaptured(&Program{Funcs: fns})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return out
}

func TestArithmetic(t *testing.T) {
	if got := runNative(t, `func main() { println(2 + 3 * 4) }`); got != "14\n" {
		t.Fatalf("got %q", got)
	}
}

func TestRecursionAndLoop(t *testing.T) {
	got := runNative(t,
		`func fib(n) { if n < 2 { return n } return fib(n-1) + fib(n-2) }`,
		`func main() { println(fib(10)) }`)
	if got != "55\n" {
		t.Fatalf("got %q", got)
	}
}

func TestStringsAndBools(t *testing.T) {
	if got := runNative(t, `func main() { println("a" + "b", 1 == 1, !false) }`); got != "ab true true\n" {
		t.Fatalf("got %q", got)
	}
}

func TestFloatInference(t *testing.T) {
	// k starts int but unifies to float via 2.0 * k; division is float.
	got := runNative(t, `func main() { k := 0 println(7 / 2, 2.0 * k + 7.0 / 2.0) }`)
	if got != "3 3.5\n" {
		t.Fatalf("got %q", got)
	}
}

func TestStringBuilding(t *testing.T) {
	got := runNative(t,
		`func bin(n) { if n < 2 { return str(n) } return bin(n/2) + str(n%2) }`,
		`func main() { println(bin(10)) }`)
	if got != "1010\n" {
		t.Fatalf("got %q", got)
	}
}

func TestSlices(t *testing.T) {
	got := runNative(t,
		`func main() { xs := []int{1, 2, 3} xs = append(xs, 4) xs[0] = 10 s := 0 i := 0 for i < len(xs) { s = s + xs[i] i = i + 1 } println(s, len(xs)) }`)
	if got != "19 4\n" {
		t.Fatalf("got %q", got)
	}
}

func TestSliceParamInference(t *testing.T) {
	got := runNative(t,
		`func first(xs) { return xs[0] }`,
		`func main() { println(first([]string{"a", "b"})) }`)
	if got != "a\n" {
		t.Fatalf("got %q", got)
	}
}

func TestGoroutine(t *testing.T) {
	got := runNative(t,
		`func w() { println("hi") }`,
		`func main() { go w() sleep(50) println("done") }`)
	if got != "hi\ndone\n" {
		t.Fatalf("got %q", got)
	}
}

// runProg runs a whole program (struct types + functions) through the native path.
func runProg(t *testing.T, srcs ...string) string {
	t.Helper()
	var decls []string
	for _, s := range srcs {
		decls = append(decls, normalize(s))
	}
	prog, err := ParseProgram(decls)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return out
}

func TestStructFieldsAndAssign(t *testing.T) {
	got := runProg(t,
		`type P struct { x int  y int }`,
		`func main() { p := P{x: 3, y: 4} p.x = 10 println(p.x + p.y) }`)
	if got != "14\n" {
		t.Fatalf("got %q", got)
	}
}

func TestStructParamReturnAndSlice(t *testing.T) {
	got := runProg(t,
		`type P struct { x int  y int }`,
		`func mk(a, b) { return P{x: a, y: b} }`,
		`func main() { ps := []P{} ps = append(ps, mk(1, 2)) ps = append(ps, mk(3, 4)) s := 0 i := 0 for i < len(ps) { s = s + ps[i].x + ps[i].y i = i + 1 } println(s, len(ps)) }`)
	if got != "10 2\n" {
		t.Fatalf("got %q", got)
	}
}

func TestStructFieldTypeMismatch(t *testing.T) {
	prog, err := ParseProgram([]string{
		normalize(`type P struct { x int }`),
		normalize(`func main() { p := P{x: "no"} println(p.x) }`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Check(prog); err == nil {
		t.Fatal("expected field type mismatch error")
	}
}

func TestMapStringKeys(t *testing.T) {
	got := runProg(t,
		`func main() { m := make(map[string]int) m["a"] = 1 m["a"] = m["a"] + 5 println(m["a"], m["missing"], has(m, "a"), has(m, "z"), len(m)) }`)
	if got != "6 0 true false 1\n" {
		t.Fatalf("got %q", got)
	}
}

// The map must stay correct across many bucket-array grows (rehash). 5000
// string-keyed inserts trigger ~9 doublings from the initial 16 buckets; every
// key must remain retrievable afterward, and a re-read of an early key proves
// rehash preserved entries. (Also guards the O(N^2) insert perf regression: a
// non-growing table makes this loop crawl.)
func TestMapGrowRehash(t *testing.T) {
	got := runProg(t, `func main() {
	m := make(map[string]int)
	i := 0
	while i < 5000 { m["k" + str(i)] = i * 2  i = i + 1 }
	ok := 0
	i = 0
	while i < 5000 { if has(m, "k" + str(i)) && m["k" + str(i)] == i * 2 { ok = ok + 1 }  i = i + 1 }
	println(len(m), ok, m["k0"], m["k4999"], has(m, "nope"))
}`)
	if got != "5000 5000 0 9998 false\n" {
		t.Fatalf("map grow/rehash: got %q", got)
	}
}

func TestMapIntKeysAndDelete(t *testing.T) {
	got := runProg(t,
		`func main() { m := make(map[int]string) m[1] = "one" m[2] = "two" delete(m, 1) println(m[1], m[2], len(m), has(m, 1)) }`)
	if got != " two 1 false\n" {
		t.Fatalf("got %q", got)
	}
}

func TestMapKeysSliceSum(t *testing.T) {
	got := runProg(t,
		`func main() { m := make(map[int]int) m[3] = 30 m[7] = 70 ks := keys(m) s := 0 i := 0 for i < len(ks) { s = s + m[ks[i]] i = i + 1 } println(s) }`)
	if got != "100\n" {
		t.Fatalf("got %q", got)
	}
}

func TestJSONScalarsAndSlice(t *testing.T) {
	got := runProg(t, `func main() { println(json(42), json(true), json([]int{1, 2, 3})) }`)
	if got != "42 true [1,2,3]\n" {
		t.Fatalf("got %q", got)
	}
}

func TestJSONStringEscape(t *testing.T) {
	// MFL string  he said "hi"  ->  JSON  "he said \"hi\""
	got := runProg(t, `func main() { println(json("he said \"hi\"")) }`)
	if got != "\"he said \\\"hi\\\"\"\n" {
		t.Fatalf("got %q", got)
	}
}

func TestJSONStructAndMap(t *testing.T) {
	got := runProg(t,
		`type P struct { x int  y string }`,
		`func main() { println(json(P{x: 1, y: "ab"})) m := make(map[string]int) m["k"] = 7 println(json(m)) }`)
	if got != "{\"x\":1,\"y\":\"ab\"}\n{\"k\":7}\n" {
		t.Fatalf("got %q", got)
	}
}

func TestJSONParseStructRoundTrip(t *testing.T) {
	got := runProg(t,
		`type P struct { x int  y string  ok bool }`,
		`func main() { p := parse(json(P{x: 5, y: "hi", ok: true}), P{}) println(p.x, p.y, p.ok) }`)
	if got != "5 hi true\n" {
		t.Fatalf("got %q", got)
	}
}

func TestJSONParseStructToleratesOrderAndExtras(t *testing.T) {
	got := runProg(t,
		`type P struct { a int  b int }`,
		`func main() { p := parse("{\"b\":2,\"extra\":9,\"a\":1}", P{}) println(p.a, p.b) }`)
	if got != "1 2\n" {
		t.Fatalf("got %q", got)
	}
}

func TestJSONParseSliceAndMap(t *testing.T) {
	got := runProg(t,
		`func main() { xs := parse("[10, 20, 30]", []int{}) m := parse("{\"k\":9}", make(map[string]int)) println(len(xs), xs[2], m["k"]) }`)
	if got != "3 30 9\n" {
		t.Fatalf("got %q", got)
	}
}

// bytes serialize as base64 JSON strings so binary payloads (NULs, non-UTF8)
// survive a json()/parse() round-trip — the path channel sends and global
// promotion use for structs containing slices of bytes (#648 follow-up).
func TestJSONBytesRoundTrip(t *testing.T) {
	got := runProg(t,
		`type B struct { buf []bytes }`,
		`func main() { buf := append([]bytes{}, bytes("hi"))  buf = append(buf, from_hex("ff00fe"))  b := B{buf: buf}  p := parse(json(b), B{}) println(len(p.buf), bytes_str(p.buf[0]), to_hex(p.buf[1])) }`)
	if got != "2 hi ff00fe\n" {
		t.Fatalf("got %q", got)
	}
}

// parse() must decode \uXXXX JSON escapes (UTF-8 encoding the code point) --
// #311: the old parser dropped the backslash and leaked the literal "uXXXX"
// text through, silently corrupting any JSON with an escaped non-ASCII char
// (common: LLM API responses escaping an em-dash, curly quote, etc).
func TestJSONParseUnicodeEscape(t *testing.T) {
	got := runProg(t,
		`type T struct { s string }`,
		`func main() { t := parse("{\"s\":\"a\\u000bb\\u2014d\"}", T{}) println(t.s) }`)
	want := "ab—d\n"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A surrogate pair (😀, an astral character outside the BMP) must
// combine into a single code point, not two separate replacement-ish values.
func TestJSONParseSurrogatePair(t *testing.T) {
	got := runProg(t,
		`type T struct { s string }`,
		`func main() { t := parse("{\"s\":\"emoji=\\uD83D\\uDE00 end\"}", T{}) println(t.s) }`)
	want := "emoji=\U0001F600 end\n"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A malformed \u escape (non-hex digits, or truncated at end of string) must
// degrade safely -- the literal "u" plus whatever follows, not a crash or an
// out-of-bounds read.
func TestJSONParseMalformedUnicodeEscape(t *testing.T) {
	got := runProg(t,
		`type T struct { s string  t string }`,
		`func main() { v := parse("{\"s\":\"bad=\\uZZZZend\",\"t\":\"short=\\u12\"}", T{}) println(v.s) println(v.t) }`)
	want := "bad=uZZZZend\nshort=u12\n"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestHTTPBody(t *testing.T) {
	got := runProg(t,
		`func main() { println(http_body("POST / HTTP/1.1\r\nHost: x\r\n\r\nthe-body")) }`)
	if got != "the-body\n" {
		t.Fatalf("got %q", got)
	}
}

func TestStringOps(t *testing.T) {
	got := runProg(t,
		`func main() { s := "Hello, World" println(to_upper(s), substr(s, 7, 12), index(s, "World"), contains(s, "lo"), has_prefix(s, "He"), has_suffix(s, "ld")) }`)
	if got != "HELLO, WORLD World 7 true true true\n" {
		t.Fatalf("got %q", got)
	}
}

func TestStringSplitJoinReplaceTrim(t *testing.T) {
	got := runProg(t,
		`func main() { p := split("a,b,c", ",") println(len(p), p[1], join(p, "-"), replace("a.b.c", ".", "/"), trim("  hi  ")) }`)
	if got != "3 b a-b-c a/b/c hi\n" {
		t.Fatalf("got %q", got)
	}
}

func TestStringRouteParse(t *testing.T) {
	// the request-routing pattern: split a request line, extract a path segment
	got := runProg(t,
		`func main() { f := split("GET /users/42 HTTP/1.1", " ") seg := split(f[1], "/") println(f[0], seg[1], seg[2]) }`)
	if got != "GET users 42\n" {
		t.Fatalf("got %q", got)
	}
}

func TestJSONStructWithSliceField(t *testing.T) {
	// the shape the self-host /api/info endpoint serializes
	got := runProg(t,
		`type Info struct { name string  tags []string }`,
		`func main() { i := Info{name: "MFL", tags: []string{"a", "b"}} println(json(i)) }`)
	if got != "{\"name\":\"MFL\",\"tags\":[\"a\",\"b\"]}\n" {
		t.Fatalf("got %q", got)
	}
}

func TestArenaAllocChurn(t *testing.T) {
	// heavy allocation churn with a live accumulator (arena alloc/realloc path)
	got := runProg(t,
		`func main() { acc := "" i := 0 for i < 5000 { junk := "x" + str(i) if i % 1000 == 0 { acc = acc + "|" } i = i + 1 } println(len(acc)) }`)
	if got != "5\n" {
		t.Fatalf("got %q", got)
	}
}

func TestArenaGoroutineReclaim(t *testing.T) {
	// each goroutine builds a string in its own arena, sends the length (a value,
	// not a pointer), and its arena is freed on return — no corruption.
	got := runProg(t,
		`func work(c) { s := "" i := 0 for i < 100 { s = s + "x" i = i + 1 } c <- len(s) }`,
		`func main() { c := make(chan int) go work(c) go work(c) println(<-c + <-c) }`)
	if got != "200\n" {
		t.Fatalf("got %q", got)
	}
}

func TestGenericIdentity(t *testing.T) {
	// one source function specialized at int, string, and float
	got := runProg(t,
		`func id(x) { return x }`,
		`func main() { println(id(7), id("hi"), id(2.5)) }`)
	if got != "7 hi 2.5\n" {
		t.Fatalf("got %q", got)
	}
}

func TestGenericContainer(t *testing.T) {
	got := runProg(t,
		`func third(xs) { return xs[2] }`,
		`func main() { println(third([]int{1, 2, 3}), third([]string{"a", "b", "c"})) }`)
	if got != "3 c\n" {
		t.Fatalf("got %q", got)
	}
}

func TestGenericHigherOrder(t *testing.T) {
	// a generic map over slices, used at two element types
	got := runProg(t,
		`func mapped(xs, f) { out := []int{} for _, v := range xs { out = append(out, f(v)) } return out }`,
		`func sumlen(xs) { s := 0 for _, v := range xs { s = s + v } return s }`,
		`func main() { a := mapped([]int{1, 2, 3}, func(x) { return x * 10 }) println(a[0], a[2]) }`)
	if got != "10 30\n" {
		t.Fatalf("got %q", got)
	}
}

func TestClosureCapture(t *testing.T) {
	got := runProg(t,
		`func adder(n) { return func(x) { return x + n } }`,
		`func main() { inc := adder(1) add10 := adder(10) println(inc(5), add10(5)) }`)
	if got != "6 15\n" {
		t.Fatalf("got %q", got)
	}
}

func TestClosureHigherOrder(t *testing.T) {
	got := runProg(t,
		`func apply(f, x) { return f(x) }`,
		`func main() { factor := 3 println(apply(func(x) { return x * factor }, 7)) }`)
	if got != "21\n" {
		t.Fatalf("got %q", got)
	}
}

func TestClosureIIFE(t *testing.T) {
	got := runProg(t, `func main() { println(func(a, b) { return a * b }(6, 7)) }`)
	if got != "42\n" {
		t.Fatalf("got %q", got)
	}
}

func TestMapOfClosuresRouter(t *testing.T) {
	// the map-based router pattern: handler closures stored in map[string]func,
	// dispatched by key, with a miss fallback
	got := runProg(t,
		`func reg(m, k, h) { m[k] = h }`,
		`func dispatch(m, k, x) (out) { if has(m, k) { h := m[k] out = h(x) } else { out = -1 } }`,
		`func main() { r := make(map[string]func) reg(r, "double", func(x) { return x * 2 }) reg(r, "square", func(x) { return x * x }) println(dispatch(r, "double", 5), dispatch(r, "square", 5), dispatch(r, "nope", 5), len(r)) }`)
	if got != "10 25 -1 2\n" {
		t.Fatalf("got %q", got)
	}
}

func TestFrameworkDispatchPattern(t *testing.T) {
	// the machweb pattern: a handler closure returning a struct, dispatched
	// through a function that calls it (as serve -> handle -> handler does)
	got := runProg(t,
		`type Resp struct { code int  body string }`,
		`func dispatch(h, n) (r) { r = h(n) }`,
		`func main() { res := dispatch(func(x) { return Resp{code: 200, body: str(x * 2)} }, 21) println(res.code, res.body) }`)
	if got != "200 42\n" {
		t.Fatalf("got %q", got)
	}
}

func TestVariadicCollect(t *testing.T) {
	got := runProg(t,
		`func sum(nums...) { t := 0 for _, n := range nums { t = t + n } return t }`,
		`func main() { println(sum(), sum(1, 2, 3), sum(10, 20, 30, 40)) }`)
	if got != "0 6 100\n" {
		t.Fatalf("got %q", got)
	}
}

func TestVariadicSpreadAndFixed(t *testing.T) {
	got := runProg(t,
		`func tail(first, rest...) { n := len(rest) return first + n }`,
		`func main() { xs := []int{7, 7, 7} println(tail(100, 1, 2), tail(100, xs...)) }`)
	if got != "102 103\n" {
		t.Fatalf("got %q", got)
	}
}

func TestVariadicGeneric(t *testing.T) {
	// one variadic function used at int and string
	got := runProg(t,
		`func cat(parts...) { s := "" for _, p := range parts { s = s + p } return s }`,
		`func count(parts...) { return len(parts) }`,
		`func main() { println(cat("a", "b", "c"), count(1, 2, 3, 4)) }`)
	if got != "abc 4\n" {
		t.Fatalf("got %q", got)
	}
}

func TestNamedReturnsBare(t *testing.T) {
	got := runProg(t,
		`func divmod(a, b) (q, r) { q = a / b r = a % b return }`,
		`func main() { q, r := divmod(17, 5) println(q, r) }`)
	if got != "3 2\n" {
		t.Fatalf("got %q", got)
	}
}

func TestNamedReturnsFallthrough(t *testing.T) {
	// no explicit return: the named value is returned at the end
	got := runProg(t,
		`func inc(n) (m) { m = n + 1 }`,
		`func main() { println(inc(41)) }`)
	if got != "42\n" {
		t.Fatalf("got %q", got)
	}
}

func TestNamedReturnsMixedExplicit(t *testing.T) {
	got := runProg(t,
		`func clamp(x, lo, hi) (y) { y = x if x < lo { return lo } if x > hi { return hi } return }`,
		`func main() { println(clamp(5, 0, 10), clamp(-3, 0, 10), clamp(99, 0, 10)) }`)
	if got != "5 0 10\n" {
		t.Fatalf("got %q", got)
	}
}

func TestMultiReturnDestructure(t *testing.T) {
	got := runProg(t,
		`func divmod(a, b) { return a / b, a % b }`,
		`func main() { q, r := divmod(17, 5) println(q, r) }`)
	if got != "3 2\n" {
		t.Fatalf("got %q", got)
	}
}

func TestMultiReturnCommaOk(t *testing.T) {
	got := runProg(t,
		`func lookup(m, k) { return m[k], has(m, k) }`,
		`func main() { m := make(map[string]int) m["x"] = 7 v, ok := lookup(m, "x") w, no := lookup(m, "y") println(v, ok, w, no) }`)
	if got != "7 true 0 false\n" {
		t.Fatalf("got %q", got)
	}
}

func TestMultiReturnIgnoreAndSwap(t *testing.T) {
	got := runProg(t,
		`func pair() { return 10, 20 }`,
		`func main() { _, b := pair() x := 1 y := 2 x, y = y, x println(b, x, y) }`)
	if got != "20 2 1\n" {
		t.Fatalf("got %q", got)
	}
}

func TestMultiReturnInExprIsError(t *testing.T) {
	prog, err := ParseProgram([]string{
		normalize(`func two() { return 1, 2 }`),
		normalize(`func main() { x := two() println(x) }`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Check(prog); err == nil {
		t.Fatal("expected error using a 2-value function in single-value context")
	}
}

func TestRangeSlice(t *testing.T) {
	got := runProg(t, `func main() { xs := []int{2, 4, 6} s := 0 for i, v := range xs { s = s + i * v } println(s) }`)
	if got != "16\n" { // 0*2 + 1*4 + 2*6
		t.Fatalf("got %q", got)
	}
}

func TestRangeStringChars(t *testing.T) {
	got := runProg(t, `func main() { out := "" for i, c := range "xyz" { out = out + c } println(out) }`)
	if got != "xyz\n" {
		t.Fatalf("got %q", got)
	}
}

func TestRangeMapValues(t *testing.T) {
	// iteration order is unspecified, so sum (order-independent)
	got := runProg(t, `func main() { m := make(map[string]int) m["a"] = 1 m["b"] = 2 m["c"] = 3 s := 0 for k, v := range m { s = s + v } println(s) }`)
	if got != "6\n" {
		t.Fatalf("got %q", got)
	}
}

func TestRangeKeyOnly(t *testing.T) {
	got := runProg(t, `func main() { xs := []int{9, 9, 9, 9} c := 0 for i := range xs { c = i } println(c) }`)
	if got != "3\n" {
		t.Fatalf("got %q", got)
	}
}

func TestChannelSendRecv(t *testing.T) {
	got := runProg(t,
		`func send(c) { c <- 42 }`,
		`func main() { ch := make(chan int) go send(ch) println(<-ch) }`)
	if got != "42\n" {
		t.Fatalf("got %q", got)
	}
}

func TestChannelFanIn(t *testing.T) {
	// three values produced on a goroutine, summed by main via the channel
	got := runProg(t,
		`func prod(c) { i := 1 for i <= 3 { c <- i * 10 i = i + 1 } }`,
		`func main() { c := make(chan int) go prod(c) s := 0 i := 0 for i < 3 { s = s + <-c i = i + 1 } println(s) }`)
	if got != "60\n" {
		t.Fatalf("got %q", got)
	}
}

func TestChannelElemInference(t *testing.T) {
	// the channel element type is inferred from the send, used by recv
	got := runProg(t,
		`func main() { c := make(chan string) go reply(c) println(<-c) }`,
		`func reply(c) { c <- "pong" }`)
	if got != "pong\n" {
		t.Fatalf("got %q", got)
	}
}

func TestTypeMismatch(t *testing.T) {
	fn, err := ParseFunc(normalize(`func main() { x := 1 x = "s" }`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Check(&Program{Funcs: []*FuncDecl{fn}}); err == nil {
		t.Fatal("expected type mismatch error")
	}
}

func TestSplitFunctions(t *testing.T) {
	fns, err := splitFunctions("func a() { return 1 }\n\nfunc b() { return 2 }\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(fns) != 2 {
		t.Fatalf("expected 2 funcs, got %d", len(fns))
	}
}

// The OpenSSL/TLS runtime is emitted only when a program calls https_get/
// https_post; TLS-free programs must stay libc-only (no OpenSSL pulled in).
func TestHTTPSRuntimeGating(t *testing.T) {
	tls := &Program{Funcs: parseFuncs(t, `func main() { println(https_get("https://example.com")) }`)}
	c, err := CompileToC(tls, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "mfl_http_do") || !strings.Contains(c, "openssl/ssl.h") {
		t.Fatal("a program using https_get must emit the OpenSSL TLS runtime")
	}
	plain := &Program{Funcs: parseFuncs(t, `func main() { println("hi") }`)}
	c2, err := CompileToC(plain, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c2, "mfl_https_") || strings.Contains(c2, "openssl") {
		t.Fatal("a TLS-free program must stay libc-only (no OpenSSL emitted)")
	}
}

// http_get returns (status, body, err) via the v, err := idiom — the multi-return
// builtin path. Compiling must wire the destructure; using it as a single value
// must fail with a helpful message.
func TestHTTPGetMultiReturn(t *testing.T) {
	prog := &Program{Funcs: parseFuncs(t, `func main() { s, b, e := http_get("https://x") println(str(s) + b + e) }`)}
	c, err := CompileToC(prog, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "mfl_http_result") || !strings.Contains(c, "mfl_http_get") {
		t.Fatal("http_get multi-return must emit the result struct + accessor")
	}
	// single-value misuse is a clear typecheck error, not a silent miscompile
	bad := &Program{Funcs: parseFuncs(t, `func main() { x := http_get("https://x") println(x) }`)}
	if _, err := CompileToC(bad, false); err == nil || !strings.Contains(err.Error(), "returns 3 values") {
		t.Fatalf("single-value http_get should error helpfully, got: %v", err)
	}
}

// http_request(method, url, []string headers, body) -> (status, body, err): an
// authenticated request with caller-supplied header lines. Same multi-return
// path as http_get; compiling must wire the accessor and gate the TLS runtime.
func TestHTTPRequest(t *testing.T) {
	src := `func main() { h := []string{"Authorization: Bearer x"}  s, b, e := http_request("POST", "https://x", h, "{}")  println(str(s) + b + e) }`
	c, err := CompileToC(&Program{Funcs: parseFuncs(t, src)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "mfl_http_request") || !strings.Contains(c, "mfl_http_result") {
		t.Fatal("http_request must emit the result struct + accessor")
	}
	if !strings.Contains(c, "SSL_new") && !strings.Contains(c, "mfl_tls_dial_e") {
		t.Fatal("http_request must gate in the OpenSSL TLS runtime")
	}
	// single-value misuse errors helpfully, like http_get
	bad := `func main() { h := []string{}  x := http_request("GET", "https://x", h, "")  println(x) }`
	if _, err := CompileToC(&Program{Funcs: parseFuncs(t, bad)}, false); err == nil || !strings.Contains(err.Error(), "returns 3 values") {
		t.Fatalf("single-value http_request should error helpfully, got: %v", err)
	}
}

// The HTTP client speaks both plain http:// (a raw TCP socket) and https:// (TLS)
// from the same path — so the generated client must contain the plain-socket
// transport, and must NOT keep the old "scheme" rejection.
func TestHTTPPlainAndTLS(t *testing.T) {
	c, err := CompileToC(&Program{Funcs: parseFuncs(t, `func main() { s, b, e := http_get("http://x")  println(str(s) + b + e) }`)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "mfl_tcp_dial_e") || !strings.Contains(c, "mfl_http_readall") {
		t.Fatal("the HTTP client must emit the plain-socket transport")
	}
	if !strings.Contains(c, "mfl_tls_dial_e") {
		t.Fatal("the HTTP client must still emit the TLS transport")
	}
	if strings.Contains(c, `R.err = mfl_dup_arena("scheme"`) {
		t.Fatal("the old http:// 'scheme' rejection must be gone")
	}
}

// A string (or a struct's string fields) allocated in a short-lived goroutine
// and sent over a channel must survive that goroutine's arena being reclaimed —
// the channel deep-copies strings on send and adopts them on receive.
func TestChannelStringArena(t *testing.T) {
	// prod allocates each string in its own goroutine arena, sends it, then
	// returns (arena reclaimed) — work and main must still see valid strings.
	prod := `func prod(jobs) { i := 0 for i < 4 { jobs <- "u-" + str(i) i = i + 1 } close(jobs) }`
	work := `func work(jobs, out) { for u := range jobs { out <- u + "!" } close(out) }`
	main := `func main() {
	jobs := make(chan string) out := make(chan string)
	go work(jobs, out)
	go prod(jobs)
	acc := ""
	for v := range out { acc = acc + v + " " }
	println(acc)
}`
	out, _ := buildRun(t, main, prod, work)
	if out != "u-0! u-1! u-2! u-3! \n" {
		t.Fatalf("channel string arena: got %q", out)
	}
}

// Slices and maps sent over a channel from a short-lived goroutine are deep-
// copied (via a JSON round-trip), so their backings survive the sender's arena.
func TestChannelSliceMap(t *testing.T) {
	prodS := `func prodS(jobs) { i := 0 for i < 3 { jobs <- []string{"a" + str(i), "b" + str(i)} i = i + 1 } close(jobs) }`
	prodM := `func prodM(jobs) { i := 0 for i < 2 { m := make(map[string]int) m["k"] = i * 7 jobs <- m i = i + 1 } close(jobs) }`
	main := `func main() {
	sj := make(chan []string)
	go prodS(sj)
	acc := ""
	for s := range sj { for _, e := range s { acc = acc + e } acc = acc + " " }
	println(acc)
	mj := make(chan map[string]int)
	go prodM(mj)
	macc := ""
	for m := range mj { macc = macc + str(m["k"]) + " " }
	println(macc)
}`
	out, _ := buildRun(t, main, prodS, prodM)
	if out != "a0b0 a1b1 a2b2 \n0 7 \n" {
		t.Fatalf("channel slice/map: got %q", out)
	}
}

// #648: a value stored into package-global storage from a goroutine must be
// copied into the main arena — the child's arena is freed when it exits, so an
// unpromoted string/slice/map/struct global would dangle. Covers plain assign,
// multi-assign, field assign, and index assign into globals.
func TestGlobalArenaPromote(t *testing.T) {
	out := buildRunProg(t,
		`var gname = ""`,
		`var glabel = ""`,
		`var goflags = []string{}`,
		`var gnotes = make(map[string]string)`,
		`type Cfg struct { n int  tag string }`,
		`var gcfg = Cfg{n: 0, tag: ""}`,
		`func writer(done) {
			part := "world"
			gname = "hello-" + part
			gname, glabel = "m-" + part, "n-" + part
			goflags = []string{"a" + part, "b" + part}
			gnotes["k"] = "v-" + part
			gcfg = Cfg{n: 7, tag: "t-" + part}
			gcfg.tag = "u-" + part
			goflags[0] = "z" + part
			done <- 1
		}`,
		`func main() {
			done := make(chan int)
			go writer(done)
			<-done
			sleep(30)
			i := 0
			for i < 300 {
				junk := "reclaim-padding-" + str(i) + "-xxxxxxxxxxxxxxxxxxxxxxxxxxxx"
				if len(junk) < 0 { println(junk) }
				i = i + 1
			}
			println(gname)
			println(glabel)
			println(goflags[0] + " " + goflags[1])
			println(gnotes["k"])
			println(str(gcfg.n) + " " + gcfg.tag)
		}`,
	)
	want := "m-world\nn-world\nzworld bworld\nv-world\n7 u-world\n"
	if out != want {
		t.Fatalf("global arena promote: got %q, want %q", out, want)
	}
}

// Store targets rooted at non-identifier expressions exercise globalRootName's
// peel/default paths: a slice-expression root still resolves to the global
// (mfl_subslice copies, so the write lands in a throwaway copy — gs stays 5),
// a call root resolves to nothing and stores unpromoted (#648).
func TestGlobalPromoteEdgeTargets(t *testing.T) {
	got := runProg(t,
		`var gs = []int{}`,
		`func get() (s) { s = []int{1,2}  return s }`,
		`func main() { gs = []int{5,6}  gs[0:1][0] = 9  get()[0] = 3  _ = get()  println(gs[0]) }`)
	if got != "5\n" {
		t.Fatalf("got %q", got)
	}
}

// Multi-assign from a multi-return call into globals inside a goroutine:
// the tuple path routes each result through promoteGlobal like the parallel
// and single-value paths do (#648).
func TestGlobalPromoteMultiReturn(t *testing.T) {
	out := buildRunProg(t,
		`var ga = ""`,
		`var gb = 0`,
		`func mkpair() { return "p" + "q", 20 + 22 }`,
		`func writer(done) { ga, gb = mkpair()  done <- 1 }`,
		`func main() { done := make(chan int)  go writer(done)  <-done  sleep(30)  println(ga)  println(str(gb)) }`)
	want := "pq\n42\n"
	if out != want {
		t.Fatalf("global multi-return promote: got %q, want %q", out, want)
	}
}

// A struct with a bytes field stored into a global exercises the bytes arm of
// chanStrOffsets / mfl_promote_strs (negative field offsets, #648).
func TestGlobalPromoteBytesField(t *testing.T) {
	out := buildRunProg(t,
		`type B struct { tag string  data bytes }`,
		`var gb = B{tag: "", data: bytes("")}`,
		`func writer(done) { gb = B{tag: "t" + "1", data: bytes("d" + "x")}  done <- 1 }`,
		`func main() { done := make(chan int)  go writer(done)  <-done  sleep(30)  println(gb.tag)  println(bytes_str(gb.data)) }`)
	want := "t1\ndx\n"
	if out != want {
		t.Fatalf("global bytes-field promote: got %q, want %q", out, want)
	}
}

// #783: a slice (or struct holding one) assigned to a package global from
// inside an arena { } block is deep-copied into the main arena by a typed
// copier — not JSON round-tripped. The copy must carry strings and nested
// slice backings too, or the global dangles once the block's arena is freed.
func TestGlobalPromoteArenaSlice(t *testing.T) {
	out := buildRunProg(t,
		`type Item struct { tag string  n int  vals []int }`,
		`var gxs = []int{}`,
		`var gitems = []Item{}`,
		`var gnested = [][]string{}`,
		`var gm = make(map[string]int)`,
		`var gmi = make(map[int]string)`,
		`var gmv = make(map[string][]int)`,
		`var gbs = []bytes{}`,
		`func main() {
			arena {
				xs := []int{}
				i := 0
				while i < 500 { xs = append(xs, i)  i = i + 1 }
				gxs = xs
				items := []Item{}
				j := 0
				while j < 20 {
					items = append(items, Item{tag: "t" + str(j), n: j, vals: []int{j, j * 2}})
					j = j + 1
				}
				gitems = items
				gnested = [][]string{[]string{"a" + "1"}, []string{"b" + "2", "c" + "3"}}
				m := make(map[string]int)
				m["a"] = 1
				m["b"] = 2
				gm = m
				mi := make(map[int]string)
				mi[7] = "s" + "e"
				gmi = mi
				mv := make(map[string][]int)
				mv["k"] = []int{4, 5}
				gmv = mv
				gbs = []bytes{bytes("x" + "y"), bytes("z")}
			}
			junk := ""
			k := 0
			while k < 400 {
				junk = junk + "reclaim-padding-" + str(k)
				k = k + 1
			}
			if len(junk) < 0 { println(junk) }
			println(len(gxs), gxs[499])
			println(len(gitems), gitems[19].tag, gitems[19].vals[1], gitems[19].n)
			println(gnested[1][0] + gnested[1][1])
			println(str(gm["a"] + gm["b"]))
			println(gmi[7])
			println(str(gmv["k"][0] + gmv["k"][1]))
			println(bytes_str(gbs[0]) + bytes_str(gbs[1]))
		}`)
	want := "500 499\n20 t19 38 19\nb2c3\n3\nse\n9\nxyz\n"
	if out != want {
		t.Fatalf("global arena slice promote: got %q, want %q", out, want)
	}
}

// Channels and func values carry no arena payload — a chan is a malloc'd
// handle (mfl_make_chan) and a closure env is heap-allocated — so composites
// containing them promote by carrying the handle through, where copy()
// refuses the same types outright.
func TestGlobalPromoteChanAndFunc(t *testing.T) {
	for _, tc := range []struct {
		name  string
		decls []string
		want  string
	}{
		{"slice-of-chan", []string{
			`var chs = make([]chan int, 0)`,
			`func main() { c := make(chan int)  chs = append(chs, c)  println(len(chs)) }`,
		}, "1\n"},
		{"map-of-chan", []string{
			`var gm = make(map[string]chan int)`,
			`func main() { m := make(map[string]chan int)  c := make(chan int)  m["k"] = c  gm = m  println(len(gm)) }`,
		}, "1\n"},
		{"func-field", []string{
			`type W struct { f func  xs []int }`,
			`var gw = W{xs: []int{}}`,
			`func main() { gw = W{xs: []int{1}}  println(len(gw.xs)) }`,
		}, "1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := buildRunProg(t, tc.decls...)
			if out != tc.want {
				t.Fatalf("got %q, want %q", out, tc.want)
			}
		})
	}
}

// A []chan global stored from a goroutine: the slice backing is rebuilt in
// the main arena while the channel handles — malloc'd, not arena — pass
// through and stay valid after the goroutine's arena is reclaimed.
func TestGlobalPromoteChanSliceFromGoroutine(t *testing.T) {
	out := buildRunProg(t,
		`var gchs = make([]chan int, 0)`,
		`func writer(done) { gchs = append(gchs, done)  done <- 1  done <- 2 }`,
		`func main() { done := make(chan int)  go writer(done)  <-done  sleep(30)  v := <-gchs[0]  println(str(v) + " " + str(len(gchs))) }`)
	want := "2 1\n"
	if out != want {
		t.Fatalf("global chan-slice promote: got %q, want %q", out, want)
	}
}

// The copier has no representation for a type outside the builtin/struct
// universe — promoteCopier reports it rather than emitting a bad copy.
func TestPromoteCopierRejectsUnknownType(t *testing.T) {
	prog := &Program{
		Funcs: []*FuncDecl{
			{Name: "main", Params: []string{}, Returns: []string{}, Body: []Stmt{}},
		},
	}
	c, err := Check(prog)
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	g := &cgen{c: c, pcopyMemo: map[string]string{}}
	if _, err := g.promoteCopier("nosuchtype"); err == nil {
		t.Fatal("expected promoteCopier to reject an unknown type")
	}
}

// A string (or a struct's string fields) built in a short-lived goroutine and
// passed as a `go` call ARGUMENT (not sent over a channel) must survive that
// goroutine's arena being reclaimed -- the exact machweb pattern from #310:
// `go background_work(ag, conv)` then the handler returns. Stress it with
// concurrent spawns + allocation churn (the freed arena's memory must be
// likely to get reused before the corruption would show up on the old,
// unprotected codegen -- validated manually: ~25/30 corrupted on the old
// codegen, 0/30 on the fixed one, across repeated runs). Results are
// collected over a channel and printed once from main, single-threaded --
// concurrent println from 30 goroutines is its own (unrelated) source of
// interleaved stdout, which would make this test flaky for a reason that has
// nothing to do with #310.
func TestGoArgStringSurvivesSpawnerArena(t *testing.T) {
	typ := `type Agent struct { name string  greeting string }`
	work := `func background_work(ag, conv, results) {
	sleep(15)
	results <- "conv=" + conv + " name=" + ag.name + " greet=" + ag.greeting
}`
	spawn := `func spawn_one(n, results) {
	conv := "conv-id-0123456789-" + str(n)
	ag := Agent{name: "assistant-name-padding-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx", greeting: "hello-greeting-padding-yyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyy"}
	go background_work(ag, conv, results)
}`
	churn := `func churn(n) {
	i := 0
	for i < 400 {
		s := "garbage-churn-padding-zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz-" + str(n) + "-" + str(i)
		if len(s) < 0 { println(s) }
		i = i + 1
	}
}`
	main := `func main() {
	results := make(chan string)
	i := 0
	for i < 30 {
		go spawn_one(i, results)
		go churn(i)
		i = i + 1
	}
	acc := ""
	j := 0
	for j < 30 { acc = acc + <-results + "\n" j = j + 1 }
	println(acc)
}`
	out := runProg(t, typ, work, spawn, churn, main)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 30 {
		t.Fatalf("expected 30 lines, got %d:\n%s", len(lines), out)
	}
	seen := map[string]bool{}
	for _, l := range lines {
		if !strings.Contains(l, "name=assistant-name-padding-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx") ||
			!strings.Contains(l, "greet=hello-greeting-padding-yyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyy") ||
			!strings.Contains(l, "conv=conv-id-0123456789-") {
			t.Fatalf("corrupted go-call argument (use-after-free, #310): %q", l)
		}
		seen[l] = true
	}
	if len(seen) != 30 {
		t.Fatalf("expected 30 distinct conv ids, got %d (duplicate = aliased/corrupted memory):\n%s", len(seen), out)
	}
}

// A struct field that is a slice, passed as a `go` call argument, must survive
// the spawning goroutine's arena via the JSON round-trip path (the same one
// channels use for slice/map elements) -- #310's other codegen branch.
// Results are collected over a channel and printed once, for the same
// stdout-interleaving reason as TestGoArgStringSurvivesSpawnerArena.
func TestGoArgSliceSurvivesSpawnerArena(t *testing.T) {
	typ := `type Bag struct { tags []string  id int }`
	consume := `func consume(b, results) {
	sleep(12)
	s := ""
	i := 0
	for i < len(b.tags) { s = s + b.tags[i] + "," i = i + 1 }
	results <- "id=" + str(b.id) + " tags=" + s
}`
	spawn := `func spawn_one(n, results) {
	b := Bag{tags: []string{"alpha-" + str(n), "beta-" + str(n), "gamma-" + str(n)}, id: n}
	go consume(b, results)
}`
	churn := `func churn(n) {
	i := 0
	for i < 300 {
		s := "garbage-" + str(n) + "-" + str(i) + "-zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"
		if len(s) < 0 { println(s) }
		i = i + 1
	}
}`
	main := `func main() {
	results := make(chan string)
	i := 0
	for i < 20 {
		go spawn_one(i, results)
		go churn(i)
		i = i + 1
	}
	acc := ""
	j := 0
	for j < 20 { acc = acc + <-results + "\n" j = j + 1 }
	println(acc)
}`
	out := runProg(t, typ, consume, spawn, churn, main)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 20 {
		t.Fatalf("expected 20 lines (old codegen segfaults on this pattern), got %d:\n%s", len(lines), out)
	}
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		want := fmt.Sprintf("id=%d tags=alpha-%d,beta-%d,gamma-%d,", i, i, i, i)
		found := false
		for _, l := range lines {
			if l == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing or corrupted %q in:\n%s", want, out)
		}
		seen[want] = true
	}
	if len(seen) != 20 {
		t.Fatalf("expected 20 distinct ids, got %d", len(seen))
	}
}

// close(ch) ends a range-over-channel: workers draining a closed jobs channel
// stop cleanly, and a closed buffered channel is drained before the range ends.
func TestChannelClose(t *testing.T) {
	sq := `func sq(jobs, out) { for j := range jobs { out <- j*j } out <- -1 }`
	main := `func main() {
	jobs := make(chan int) out := make(chan int)
	go sq(jobs, out)
	n := 1 for n <= 4 { jobs <- n n = n + 1 }
	close(jobs)
	sum := 0 done := false
	for done == false { r := <- out if r == -1 { done = true } if r != -1 { sum = sum + r } }
	println(str(sum))
	buf := make(chan int) buf <- 10 buf <- 20 close(buf)
	t := 0 for v := range buf { t = t + v }
	println(str(t))
}`
	out, _ := buildRun(t, main, sq)
	if out != "30\n30\n" { // 1+4+9+16=30 ; 10+20=30
		t.Fatalf("close/range: got %q, want %q", out, "30\n30\n")
	}
}

// #673: a goroutine must never receive its OWN queued send — the old queue
// delivered it, so `ch <- 1; <-ch` in one goroutine (the keeper-lock idiom)
// satisfied itself and spun at 100% CPU. A select recv now reports "not ready"
// for a self-sent head node; after close() the drain still delivers it (close
// preserves FIFO order and self-delivery no longer matters).
func TestChannelNoSelfDelivery(t *testing.T) {
	main := `func main() {
	ch := make(chan int)
	ch <- 5
	select {
	case v := <-ch:
		println("self-delivered " + str(v))
	default:
		println("not ready")
	}
	close(ch)
	v, ok := <-ch
	println(str(v) + " " + str(ok))
}`
	out, _ := buildRun(t, main)
	if out != "not ready\n5 true\n" {
		t.Fatalf("no-self-delivery: got %q, want %q", out, "not ready\n5 true\n")
	}
}

// flush() forces buffered stdout out; it compiles to fflush and is a no-op on
// captured output (which sees everything anyway), so just assert it runs.
func TestFlush(t *testing.T) {
	prog := &Program{Funcs: parseFuncs(t, `func main() { print("a") flush() print("b") flush() }`)}
	c, err := CompileToC(prog, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "mfl_flush()") {
		t.Fatal("flush() must compile to mfl_flush()")
	}
	out, _ := buildRun(t, `func main() { print("a") flush() print("b") flush() }`)
	if out != "ab" {
		t.Fatalf("flush: got %q, want %q", out, "ab")
	}
}

// SQLite: open in-memory, create/insert, and query back a JSON row array
// (INTEGER unquoted, TEXT escaped) — links libsqlite3 only because sqlite_* is used.
func TestSQLite(t *testing.T) {
	main := `func main() {
	db := sqlite_open(":memory:")
	sqlite_exec(db, "CREATE TABLE t(n int, s text)")
	sqlite_exec(db, "INSERT INTO t VALUES(1, 'a')")
	sqlite_exec(db, "INSERT INTO t VALUES(2, 'b')")
	println(sqlite_query(db, "SELECT n, s FROM t ORDER BY n"))
	sqlite_close(db)
}`
	out, _ := buildRun(t, main)
	if out != "[{\"n\":1,\"s\":\"a\"},{\"n\":2,\"s\":\"b\"}]\n" {
		t.Fatalf("sqlite: got %q", out)
	}
}

// Parameterized queries bind a []string to the ? placeholders — injection-safe
// (a value containing SQL is stored literally, not executed).
func TestSQLiteParams(t *testing.T) {
	main := `func main() {
	db := sqlite_open(":memory:")
	sqlite_exec(db, "CREATE TABLE u(name TEXT)")
	sqlite_exec(db, "INSERT INTO u VALUES(?)", []string{"'; DROP TABLE u; --"})
	r := sqlite_query(db, "SELECT name FROM u WHERE name = ?", []string{"'; DROP TABLE u; --"})
	println(r)
	sqlite_close(db)
}`
	out, _ := buildRun(t, main)
	if out != "[{\"name\":\"'; DROP TABLE u; --\"}]\n" {
		t.Fatalf("sqlite params: got %q", out)
	}
}

// #672: sqlite_query must distinguish SQL failure from a valid empty result —
// "" means broken (sqlite_errmsg says why), "[]" means zero rows.
func TestSQLiteQueryError(t *testing.T) {
	main := `func main() {
	db := sqlite_open(":memory:")
	sqlite_exec(db, "CREATE TABLE t(a int)")
	bad := sqlite_query(db, "SELECT a AS isnull FROM t")
	el := len(sqlite_errmsg(db))
	empty := sqlite_query(db, "SELECT a AS a FROM t WHERE a = 999")
	println(str(len(bad)) + " " + str(len(empty)) + " " + str(el))
	sqlite_close(db)
}`
	out, _ := buildRun(t, main)
	fields := strings.Fields(out)
	if len(fields) != 3 || fields[0] != "0" || fields[1] != "2" || fields[2] == "0" {
		t.Fatalf("sqlite error signaling: got %q, want '0 2 <nonzero>'", out)
	}
}

// #646: sqlite_exec returns the sqlite3 result code — 0 on success, nonzero on
// failure (e.g. 19 SQLITE_CONSTRAINT). The rc channel exists; this pins it.
func TestSQLiteExecRc(t *testing.T) {
	main := `func main() {
	db := sqlite_open(":memory:")
	sqlite_exec(db, "CREATE TABLE t(k TEXT PRIMARY KEY)")
	a := sqlite_exec(db, "INSERT INTO t VALUES(?)", []string{"x"})
	b := sqlite_exec(db, "INSERT INTO t VALUES(?)", []string{"x"})
	println(str(a) + " " + str(b))
	sqlite_close(db)
}`
	out, _ := buildRun(t, main)
	fields := strings.Fields(out)
	if len(fields) != 2 || fields[0] != "0" || fields[1] == "0" {
		t.Fatalf("sqlite_exec rc: got %q, want '0 <nonzero>'", out)
	}
}

// url_encode follows RFC 3986 (space -> %20, reserved chars escaped, unreserved
// kept); url_decode reverses it and also treats '+' as space.
func TestURLEncoding(t *testing.T) {
	main := `func main() {
	println(url_encode("a b&c=d/e?f+g~h"))
	println(url_decode("a%20b%26c%3Dd%2Fe%3Ff%2Bg~h"))
	println(url_decode("a+b%20c"))
	println(url_decode(url_encode("héllo, wörld! 100%")))
}`
	out, _ := buildRun(t, main)
	want := "a%20b%26c%3Dd%2Fe%3Ff%2Bg~h\n" +
		"a b&c=d/e?f+g~h\n" +
		"a b c\n" +
		"héllo, wörld! 100%\n"
	if out != want {
		t.Fatalf("url encoding: got %q, want %q", out, want)
	}
}

// bytes is a NUL-safe binary buffer: it must survive an embedded zero byte that
// would truncate a string, round-trip through hex, and support len/byte_at/
// sub/concat. The "00" in the middle is the whole point.
func TestBytes(t *testing.T) {
	main := `func main() {
	b := from_hex("48650061ff")            // H e \0 a 0xff  — has an embedded NUL
	println(str(len(b)))                    // 5, not 2 (a string would stop at the NUL)
	println(to_hex(b))
	println(str(byte_at(b, 4)))             // 255
	println(to_hex(bytes_sub(b, 1, 3)))     // "6500"
	println(to_hex(bytes_concat(from_hex("aa"), from_hex("bbcc"))))
	println(to_hex(bytes("ABC")))           // 414243
	println(b)                              // println of bytes prints hex
}`
	out, _ := buildRun(t, main)
	want := "5\n48650061ff\n255\n6500\naabbcc\n414243\n48650061ff\n"
	if out != want {
		t.Fatalf("bytes: got %q, want %q", out, want)
	}
}

// bytes is a first-class declarable type: usable as a struct field (and mutable),
// a map value, and a function return — not just an inferred local.
func TestBytesDeclarable(t *testing.T) {
	out := runProg(t,
		`type Box struct { id int  data bytes }`,
		`func main() {
	b := Box{id: 7, data: from_hex("deadbeef")}
	b.data = bytes_concat(b.data, from_hex("99"))
	m := make(map[string]bytes)
	m["k"] = from_hex("00ff")
	println(str(b.id) + " " + to_hex(b.data) + " " + to_hex(m["k"]))
}`)
	if out != "7 deadbeef99 00ff\n" {
		t.Fatalf("declarable bytes: got %q", out)
	}
}

// The OpenSSL-backed crypto builtins over bytes: digests match known vectors,
// X25519 agreement holds, Ed25519 sign/verify works (and rejects tampering), and
// AES-GCM round-trips (with auth failure -> empty on a wrong AAD).
func TestCrypto(t *testing.T) {
	main := `func main() {
	println(to_hex(sha256_bytes(bytes("abc"))))
	println(to_hex(hmac_sha256_bytes(bytes("key"), bytes("msg"))))
	a := rand_bytes(32)  b := rand_bytes(32)
	println(to_hex(x25519_shared(a, x25519_pub(b))) == to_hex(x25519_shared(b, x25519_pub(a))))
	seed := rand_bytes(32)  m := bytes("hi")
	sig := ed25519_sign(seed, m)
	println(ed25519_verify(ed25519_pub(seed), m, sig))
	println(ed25519_verify(ed25519_pub(seed), bytes("no"), sig))
	k := rand_bytes(32)  iv := rand_bytes(12)
		ct := aes_gcm_encrypt(k, iv, m, bytes(""))
	println(bytes_str(aes_gcm_decrypt(k, iv, ct, bytes(""))) == "hi")
	println(str(len(aes_gcm_decrypt(k, iv, ct, bytes("x")))))
	// pbkdf2_sha256: deterministic, correct length, different salt → different hash
	println(to_hex(pbkdf2_sha256(bytes("password"), bytes("salt"), 1, 20)) == to_hex(pbkdf2_sha256(bytes("password"), bytes("salt"), 1, 20)))
	println(str(len(to_hex(pbkdf2_sha256(bytes("password"), bytes("salt"), 1, 20)))) == "40")
}`
	out, _ := buildRun(t, main)
	want := "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad\n" +
		"2d93cbc1be167bcb1637a4a23cbff01a7878f0c50ee833954ea5221bb1b8c628\n" +
		"true\ntrue\nfalse\ntrue\n0\ntrue\ntrue\n"
	if out != want {
		t.Fatalf("crypto: got %q, want %q", out, want)
	}
}

// Keccak-256 (Ethereum's hash, distinct from NIST SHA3-256) against the two
// canonical published test vectors.
func TestKeccak256(t *testing.T) {
	main := `func main() {
	println(to_hex(keccak256(bytes(""))))
	println(to_hex(keccak256(bytes("abc"))))
}`
	out, _ := buildRun(t, main)
	want := "c5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470\n" +
		"4e03657aea45a94fc7d47ba826c8d667c0d1e6e33a64a036ec44f58fa12d6c45\n"
	if out != want {
		t.Fatalf("keccak256: got %q, want %q", out, want)
	}
}

// secp256k1 (Ethereum signing): pubkey derivation against the well-known
// generator-point vector (priv=1 -> pub=G), a cross-check against a signature
// independently produced by Python's coincurve (a real libsecp256k1 binding —
// a different codebase than OpenSSL, so this catches curve/recovery-math bugs
// a self-consistent OpenSSL-only round trip could hide), and a self round-trip
// (sign then recover reproduces the signer's own pubkey).
func TestSecp256k1(t *testing.T) {
	main := `func main() {
	// priv=1 -> pub is the secp256k1 generator point G (a public constant)
	g := secp256k1_pubkey(from_hex("0000000000000000000000000000000000000000000000000000000000000001"))
	println(to_hex(g))

	// cross-check vs a signature generated independently by Python coincurve/libsecp256k1
	priv := from_hex("307fb3b1869f707a2ca5136904ed3c1de1d5ce097b493de4f303d9adcf07b748")
	expectedPub := "042a9d3210951b9765dbab10f8e846b4d1835053c2e58dfcf41cfe437d03e7ca0740289a468bbb05ec363aeafd881a3b2ba9d38d37f402366993d9ddb026ea4887"
	println(to_hex(secp256k1_pubkey(priv)) == expectedPub)
	hash := from_hex("da8f53d107c2678f816c59ae65d92a666e1aa8377fb97ba3854607860e80bc7f")
	rs := from_hex("36878653aa09d6e72d2cd43574b1e4324268765645d9b7393888d72f8c69d93f28e99499d061809b07adcd0bb75491ea7dac64851705053315af742ce46b35b4")
	sig := bytes_concat(rs, from_hex("1b"))
	println(to_hex(secp256k1_recover(hash, sig)) == expectedPub)

	// self round-trip: sign with a fresh random key, recover reproduces the pubkey
	p2 := rand_bytes(32)
	pub2 := secp256k1_pubkey(p2)
	msg := keccak256(bytes("machin eip712 self-test"))
	sig2 := secp256k1_sign_recoverable(p2, msg)
	println(str(len(sig2)))
	v := byte_at(sig2, 64)
	println(v == 27 || v == 28)
	println(to_hex(secp256k1_recover(msg, sig2)) == to_hex(pub2))

	// a bad signature must not recover (empty bytes, not a garbage point)
	println(str(len(secp256k1_recover(msg, from_hex("00")))))
}`
	out, _ := buildRun(t, main)
	want := "0479be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798483ada7726a3c4655da4fbfc0e1108a8fd17b448a68554199c47d08ffb10d4b8\n" +
		"true\ntrue\n65\ntrue\ntrue\n0\n"
	if out != want {
		t.Fatalf("secp256k1: got %q, want %q", out, want)
	}
}

// XEdDSA (Curve25519 signatures) is gated like the other external runtimes:
// emitted only when xeddsa_* is used. Compile-level (linking needs libsodium-dev,
// so the behavioral check lives in machin-signal/machin-wapair, not the suite).
func TestXEdDSAGating(t *testing.T) {
	src := `func main() { sig := xeddsa_sign(rand_bytes(32), bytes("m"), rand_bytes(64))  println(xeddsa_verify(rand_bytes(32), bytes("m"), sig)) }`
	c, err := CompileToC(&Program{Funcs: parseFuncs(t, src)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "mfl_xeddsa_sign") || !strings.Contains(c, "mfl_xeddsa_verify") || !strings.Contains(c, "mflx_mont_to_ed") {
		t.Fatal("a program using xeddsa_* must emit the XEdDSA runtime")
	}
	// a crypto-free program must not pull it in
	c2, err := CompileToC(&Program{Funcs: parseFuncs(t, `func main() { println("hi") }`)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c2, "mfl_xeddsa_") {
		t.Fatal("a program not using xeddsa_* must not emit the XEdDSA runtime")
	}
}

// Bitwise operators (& | ^ << >> and unary ^) plus hex/binary/octal int literals:
// precedence matches Go (<< >> & like * / %; | ^ like + -), int-only.
func TestBitwise(t *testing.T) {
	main := `func main() {
	println(str(0xff & 0x0f) + " " + str(0xf0 | 0x0f) + " " + str(0xff ^ 0x0f))
	println(str(1 << 8) + " " + str(0xabcd >> 8) + " " + str(^0))
	println(str(0b1010) + " " + str(0o17) + " " + str(0xa5 >> 4 & 0x0f))
	println(str(1 | 2 << 1))
}`
	out, _ := buildRun(t, main)
	want := "15 255 240\n256 171 -1\n10 15 10\n5\n"
	if out != want {
		t.Fatalf("bitwise: got %q, want %q", out, want)
	}
	// int-only: a float operand is a clean type error, not leaked cc output
	bad := `func main() { x := 1.5  println(str(x & 2)) }`
	if _, err := CompileToC(&Program{Funcs: parseFuncs(t, bad)}, false); err == nil {
		t.Fatal("bitwise on a float operand should be a type error")
	}
}

// issue #208: `encode` tightens whitespace, so `x < -1` becomes byte-adjacent
// `x<-1` in canonical form — and the lexer used to greedily merge `<` and `-`
// into a single channel-receive token there, so a valid comparison against a
// negative literal failed to parse AFTER the round trip through canonical
// form. buildRun exercises the real pipeline (loose source -> tighten -> lex
// -> parse -> compile -> run), the same path that broke.
func TestLessThanNegative(t *testing.T) {
	main := `func main() {
	x := 5
	if x < -1 { println("neg") } else { println("ok") }
	h := 0.5
	if h < -0.7 { println("below") } else { println("above") }
	// precedence: && binds looser than <, so this must parse as a && (b < -1)
	a := true
	b := 10
	if a && b < -1 { println("wrong") } else { println("precedence-ok") }
	// the implicit unary minus still composes with what follows it
	c := 5
	if c < -1 + 10 { println("chain-ok") } else { println("chain-wrong") }
}`
	out, _ := buildRun(t, main)
	want := "ok\nabove\nprecedence-ok\nchain-ok\n"
	if out != want {
		t.Fatalf("x < -1 after tightening: got %q, want %q", out, want)
	}
}

// Same fix, non-regression: `ch <- v` (channel send) is lexically the exact
// same ambiguous shape (IDENT immediately followed by `<-`) as `x < -1` in
// canonical form, and must still be recognized as a send, not split into a
// comparison.
func TestLessThanNegativeChannelSendUnaffected(t *testing.T) {
	out := runNative(t,
		`func recv(ch) { v := <-ch  println("got " + str(v)) }`,
		`func main() { ch := make(chan int)  go recv(ch)  ch <- 42  sleep(50) }`)
	if out != "got 42\n" {
		t.Fatalf("channel send regressed: got %q", out)
	}
}

// Opaque FFI handles: `cstruct Name {}` (empty body) wraps a by-value C struct
// machin can hold and pass back without naming its fields — for APIs whose
// structs contain pointers (raylib Sound/Music, ...). Codegen-level (no link).
func TestOpaqueHandle(t *testing.T) {
	src := []string{
		`extern "audio" { header "audio.h" cstruct Sound {} fn LoadSound(string) Sound fn PlaySound(Sound) }`,
		`func main() { s := LoadSound("a.wav")  PlaySound(s) }`,
	}
	prog, err := ParseProgram(src)
	if err != nil {
		t.Fatal(err)
	}
	c, err := CompileToC(prog, false)
	if err != nil {
		t.Fatal(err)
	}
	// the MFL wrapper holds the real C type by value in one hidden field...
	if !strings.Contains(c, "typedef struct { Sound _c; } mfl_Sound;") {
		t.Fatal("opaque handle must wrap the real C type in mfl_Sound._c")
	}
	// ...and marshaling copies the whole struct in/out, not field-by-field
	if !strings.Contains(c, "mfl_to_Sound(mfl_Sound m) { return m._c; }") {
		t.Fatal("opaque handle marshaling must copy the whole C struct")
	}
	if !strings.Contains(c, "mfl_from_Sound") {
		t.Fatal("opaque handle must marshal the FFI return back to MFL")
	}
}

// Native math builtins (libm), linked -lm only when used; an explicit extern of
// the same name shadows the builtin.
func TestMathBuiltins(t *testing.T) {
	main := `func main() {
	println(str(sqrt(9.0)) + " " + str(pow(2.0, 8.0)) + " " + str(floor(3.9)) + " " + str(ceil(3.1)))
	println(str(abs(0.0 - 7.0)) + " " + str(hypot(3.0, 4.0)) + " " + str(round(2.5)))
	println(str(cos(0.0)) + " " + str(atan2(0.0, 1.0)))
}`
	out, _ := buildRun(t, main)
	want := "3 256 3 4\n7 5 3\n1 0\n"
	if out != want {
		t.Fatalf("math: got %q, want %q", out, want)
	}
	// gated: a math-free program emits no math runtime (so it never links -lm)
	plain, err := CompileToC(&Program{Funcs: parseFuncs(t, `func main() { println("hi") }`)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, "mfl_math_") {
		t.Fatal("math runtime must not be emitted for a math-free program")
	}
	// an explicit extern declaration shadows the builtin of the same name
	prog, err := ParseProgram([]string{
		`extern "m" { header "math.h" link "m" fn sqrt(float) float }`,
		`func main() { println(str(sqrt(1.0, 2.0))) }`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Check(prog); err == nil || !strings.Contains(err.Error(), "expected 1 args") {
		t.Fatalf("extern sqrt should shadow the builtin (arity-checked), got %v", err)
	}
}

// Raw heap memory: alloc + typed poke/peek round-trip, then free. (Pointers are
// ints; for building C buffers/structs to hand to a foreign API.)
func TestRawMemory(t *testing.T) {
	main := `func main() {
	p := alloc(32)
	poke_f32(p, 0, 1.5)
	poke_i32(p, 8, 7)
	poke_u8(p, 12, 200)
	println(str(peek_f32(p, 0)) + " " + str(peek_i32(p, 8)) + " " + str(peek_i32(p, 12)))
	free(p)
}`
	out, _ := buildRun(t, main)
	if out != "1.5 7 200\n" {
		t.Fatalf("raw memory: got %q, want %q", out, "1.5 7 200\n")
	}
}

// peek_i8 sign-extends, peek_u8 zero-extends: the same 0xF6 byte reads back as
// -10 and 246. Driven by int8 quantized-matmul kernels (machin-colibri), where
// a signed byte load in the inner loop is the difference between a
// vectorizable `acc += x[k]*w[k]` and a shift/mask chain.
func TestRawMemoryPeekI8U8(t *testing.T) {
	main := `func main() {
	p := alloc(8)
	poke_u8(p, 0, 246)
	poke_u8(p, 1, 127)
	println(str(peek_i8(p, 0)) + " " + str(peek_u8(p, 0)) + " " + str(peek_i8(p, 1)))
	free(p)
}`
	out, _ := buildRun(t, main)
	if out != "-10 246 127\n" {
		t.Fatalf("raw memory peek_i8/u8: got %q, want %q", out, "-10 246 127\n")
	}
}

// The full peek/poke width matrix (#675): every integer width round-trips with
// the named sign extension, f64 keeps full precision, and peek_ptr reads back a
// pointer-sized value. i16/u16 are the int16 ground-height / fixed-point case
// that motivated the issue.
func TestRawMemoryWidthMatrix(t *testing.T) {
	main := `func main() {
	p := alloc(64)
	poke_i8(p, 0, -100)
	poke_u8(p, 1, 250)
	poke_i16(p, 2, -12345)
	poke_u16(p, 4, 65535)
	poke_i32(p, 8, -70000)
	poke_u32(p, 12, 4000000000)
	poke_i64(p, 16, -9000000000)
	poke_u64(p, 24, 0x7FFFFFFFFFFFFFFF)
	poke_f32(p, 32, 2.5)
	poke_f64(p, 40, 3.14159265358979)
	poke_ptr(p, 48, p)
	println(str(peek_i8(p, 0)) + " " + str(peek_u8(p, 1)))
	println(str(peek_i16(p, 2)) + " " + str(peek_u16(p, 4)))
	println(str(peek_i32(p, 8)) + " " + str(peek_u32(p, 12)))
	println(str(peek_i64(p, 16)) + " " + str(peek_u64(p, 24)))
	println(str(peek_f32(p, 32)) + " " + str(peek_f64(p, 40)))
	println(str(peek_ptr(p, 48) == p))
	free(p)
}`
	out, _ := buildRun(t, main)
	want := "-100 250\n-12345 65535\n-70000 4000000000\n-9000000000 9223372036854775807\n2.5 3.14159\ntrue\n"
	if out != want {
		t.Fatalf("raw memory width matrix: got %q, want %q", out, want)
	}
}

// dot_i8: signed-byte dot product over raw buffers. 3*(-4) + 100*100 + (-128)*2
// = 9732 exercises sign handling on both sides; a second call over the same
// buffer at an offset checks pointer arithmetic composes.
func TestRawMemoryDotI8(t *testing.T) {
	main := `func main() {
	a := alloc(4)
	b := alloc(4)
	poke_u8(a, 0, 3)   poke_u8(b, 0, 252)
	poke_u8(a, 1, 100) poke_u8(b, 1, 100)
	poke_u8(a, 2, 128) poke_u8(b, 2, 2)
	poke_u8(a, 3, 7)   poke_u8(b, 3, 7)
	println(str(dot_i8(a, b, 3)) + " " + str(dot_i8(a + 3, b + 3, 1)))
	free(a)
	free(b)
}`
	out, _ := buildRun(t, main)
	if out != "9732 49\n" {
		t.Fatalf("dot_i8: got %q, want %q", out, "9732 49\n")
	}
}

// dot_q8: the grouped, dual-scaled int8 dot. Two groups of gs=2.
//
//	group0: x=[2,3] w=[4,5]  dot=23,  xs=0.5 ws=2.0 -> 23*1.0   = 23
//	group1: x=[1,-2] w=[3,1] dot=1,   xs=0.25 ws=4.0 -> 1*1.0   = 1
//
// total 24.0. Verifies grouping, per-group dual scaling, and signedness.
func TestRawMemoryDotQ8(t *testing.T) {
	main := `func main() {
	xq := alloc(4)  wq := alloc(4)
	xs := alloc(8)  ws := alloc(8)
	poke_u8(xq, 0, 2)  poke_u8(xq, 1, 3)  poke_u8(xq, 2, 1)  poke_u8(xq, 3, 254)
	poke_u8(wq, 0, 4)  poke_u8(wq, 1, 5)  poke_u8(wq, 2, 3)  poke_u8(wq, 3, 1)
	poke_f32(xs, 0, 0.5)  poke_f32(xs, 4, 0.25)
	poke_f32(ws, 0, 2.0)  poke_f32(ws, 4, 4.0)
	println(str(dot_q8(xq, xs, wq, ws, 4, 2)))
	free(xq) free(wq) free(xs) free(ws)
}`
	out, _ := buildRun(t, main)
	if out != "24\n" {
		t.Fatalf("dot_q8: got %q, want %q", out, "24\n")
	}
}

// dot_q4: grouped dual-scaled int4 (split-nibble). One group gs=4. w=[1,-2,3,0]
// stored +8 packed: byte0=9|11<<4=185, byte1=6|8<<4=134. x=[2,3,1,4], xs=2, ws=1.
// dot = 2*1+3*-2+1*3+4*0 = -1, *2*1 = -2.
func TestRawMemoryDotQ4(t *testing.T) {
	main := `func main() {
	xq := alloc(4)  wq := alloc(2)  xs := alloc(4)  ws := alloc(4)
	poke_u8(xq,0,2)  poke_u8(xq,1,3)  poke_u8(xq,2,1)  poke_u8(xq,3,4)
	poke_u8(wq,0,185)  poke_u8(wq,1,134)
	poke_f32(xs,0,2.0)  poke_f32(ws,0,1.0)
	println(str(dot_q4(xq, xs, wq, ws, 4, 4)))
	free(xq) free(wq) free(xs) free(ws)
}`
	out, _ := buildRun(t, main)
	if out != "-2\n" {
		t.Fatalf("dot_q4: got %q, want %q", out, "-2\n")
	}
}

// dot_f32 + axpy_f32: vectorized float kernels. dot_f32([1.5,2,3],[4,0.5,2])=12.0;
// axpy_f32(y,2.0,x,3): y=[10,20,30] += 2*[1,2,3] = [12,24,36].
func TestRawMemoryFloatKernels(t *testing.T) {
	main := `func main() {
	a := alloc(12)  b := alloc(12)
	poke_f32(a,0,1.5)  poke_f32(a,4,2.0)  poke_f32(a,8,3.0)
	poke_f32(b,0,4.0)  poke_f32(b,4,0.5)  poke_f32(b,8,2.0)
	println(str(dot_f32(a, b, 3)))
	y := alloc(12)  x := alloc(12)
	poke_f32(y,0,10.0)  poke_f32(y,4,20.0)  poke_f32(y,8,30.0)
	poke_f32(x,0,1.0)   poke_f32(x,4,2.0)   poke_f32(x,8,3.0)
	axpy_f32(y, 2.0, x, 3)
	println(str(peek_f32(y,0)) + " " + str(peek_f32(y,4)) + " " + str(peek_f32(y,8)))
	free(a) free(b) free(y) free(x)
}`
	out, _ := buildRun(t, main)
	if out != "13\n12 24 36\n" {
		t.Fatalf("float kernels: got %q, want %q", out, "13\n12 24 36\n")
	}
}

// mmap_file: write a known binary blob, memory-map it, read fields back through
// peek_* (zero-copy path for large on-disk buffers, e.g. a model checkpoint).
// Bytes: 0x12345678 LE | f32 2.5 (0x40200000 LE) | u8 200 | pad -> 16 bytes.
// A missing path returns (0, 0), not a crash.
func TestMmapFile(t *testing.T) {
	main := `func main() {
	write_file_bytes("/tmp/mfl-mmap-test.bin", from_hex("7856341200002040c800000000000000"))
	ptr, n := mmap_file("/tmp/mfl-mmap-test.bin")
	if ptr == 0 { println("mmap failed")  return }
	println(str(n) + " " + str(peek_i32(ptr, 0)) + " " + str(peek_f32(ptr, 4)) + " " + str(peek_u8(ptr, 8)))
	pp, pn := mmap_file("/no/such/file/here")
	println(str(pp) + " " + str(pn))
	remove("/tmp/mfl-mmap-test.bin")
}`
	out, _ := buildRun(t, main)
	want := "16 305419896 2.5 200\n0 0\n"
	if out != want {
		t.Fatalf("mmap_file: got %q, want %q", out, want)
	}
}

// poke_u16 and poke_ptr had no test coverage. There's no matching peek_u16 /
// peek_ptr builtin, so verify each write via peek_i32 against a zeroed
// region: on a little-endian host the untouched high bytes stay 0, so the
// wrong width or a swapped store would show up as a mismatched readback.
func TestRawMemoryU16AndPtr(t *testing.T) {
	main := `func main() {
	p := alloc(16)
	poke_i32(p, 0, 0)
	poke_i32(p, 8, 0)
	poke_u16(p, 0, 4660)
	poke_ptr(p, 8, 305419896)
	println(str(peek_i32(p, 0)) + " " + str(peek_i32(p, 8)))
	free(p)
}`
	out, _ := buildRun(t, main)
	if out != "4660 305419896\n" {
		t.Fatalf("raw memory u16/ptr: got %q, want %q", out, "4660 305419896\n")
	}
}

// madvise_free(ptr, len): MADV_DONTNEED hint to drop resident pages of an mmap
// region (idle release). On a misaligned/anonymous pointer it's a safe no-op;
// the point is that it compiles, runs, and never crashes the program.
func TestFileRawRoundtrip(t *testing.T) {
	main := `func main() {
	p := alloc(32)
	poke_i32(p, 0, 12345)  poke_i32(p, 8, 67890)  poke_f32(p, 16, 3.5)
	n := write_file_raw("/tmp/mfl_raw_test.bin", p, 32)
	q := alloc(32)
	m := read_file_raw("/tmp/mfl_raw_test.bin", q, 32)
	remove("/tmp/mfl_raw_test.bin")
	println(str(n) + " " + str(m) + " " + str(peek_i32(q,0)) + " " + str(peek_i32(q,8)) + " " + str(peek_f32(q,16)))
}`
	out, _ := buildRun(t, main)
	if out != "32 32 12345 67890 3.5\n" {
		t.Fatalf("write/read_file_raw: got %q", out)
	}
}

// #668: procfs/sysfs files report st_size 0 but yield bytes on read — read_file
// and read_file_bytes must read to EOF, not trust the size. /proc is Linux-only;
// skip elsewhere (the stat guard keeps this portable, no runtime import needed).
func TestReadFileProcfs(t *testing.T) {
	if _, err := os.Stat("/proc/self/status"); err != nil {
		t.Skip("no procfs")
	}
	main := `func main() {
	txt := read_file("/proc/self/status")
	b := read_file_bytes("/proc/self/status")
	println(str(len(txt)) + " " + str(len(b)))
}`
	out, _ := buildRun(t, main)
	fields := strings.Fields(out)
	if len(fields) != 2 || fields[0] != fields[1] || fields[0] == "0" {
		t.Fatalf("procfs read: got %q, want two equal nonzero lengths", out)
	}
}

func TestMatmulQ8Batch(t *testing.T) {
	// matmul_q8_batch(ob,ostride,xq,xs,wq,ws,n,gs,B,lo,hi) must equal per-position dot_q8.
	main := `func main() {
	n := 64  gs := 64  B := 2  out := 3
	xq := alloc(B*n)  xs := alloc(B*(n/gs)*4)  wq := alloc(out*n)  ws := alloc(out*(n/gs)*4)
	i := 0
	while i < B*n { poke_u8(xq, i, (i%7) & 255)  i = i + 1 }
	i = 0
	while i < out*n { poke_u8(wq, i, (i%5) & 255)  i = i + 1 }
	i = 0
	while i < B { poke_f32(xs, i*4, 0.5)  i = i + 1 }
	i = 0
	while i < out { poke_f32(ws, i*4, 0.25)  i = i + 1 }
	ob := alloc(B*out*4)
	matmul_q8_batch(ob, out, xq, xs, wq, ws, n, gs, B, 0, out)
	ok := 1
	b := 0
	while b < B {
		o := 0
		while o < out {
			ref := dot_q8(xq + b*n, xs + b*(n/gs)*4, wq + o*n, ws + o*(n/gs)*4, n, gs)
			if peek_f32(ob, (b*out + o)*4) != ref { ok = 0 }
			o = o + 1
		}
		b = b + 1
	}
	if ok == 1 { println("match") } else { println("MISMATCH") }
}`
	out, _ := buildRun(t, main)
	if out != "match\n" {
		t.Fatalf("matmul_q8_batch: got %q, want %q", out, "match\n")
	}
}

func TestMadviseFree(t *testing.T) {
	main := `func main() {
	p := alloc(8192)
	poke_i32(p, 0, 42)
	madvise_free(p, 4096)
	println("ok " + str(peek_i32(p, 0)))
	free(p)
}`
	out, _ := buildRun(t, main)
	if !strings.HasPrefix(out, "ok ") {
		t.Fatalf("madvise_free: got %q, want prefix %q", out, "ok ")
	}
}

// The `*Name` FFI param convention: deref an MFL int (pointer) and pass the
// pointed-to C struct by value (e.g. LoadModelFromMesh(*Mesh)). Codegen-level.
func TestFFIDerefParam(t *testing.T) {
	prog, err := ParseProgram([]string{
		`extern "g" { header "g.h" cstruct Model {} fn LoadFrom(*Thing) Model }`,
		`func main() { m := LoadFrom(0)  println(str(0)) }`,
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := CompileToC(prog, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "(*(Thing*)(intptr_t)") {
		t.Fatal("*Name param must deref the pointer and pass the C struct by value")
	}
}

// A cstruct field may be a pointer (`ptr`) — held as an int in MFL, cast through
// void* at the boundary (so the C compiler lays out a struct like raylib's Mesh).
func TestPointerCStructField(t *testing.T) {
	prog, err := ParseProgram([]string{
		`extern "g" { header "g.h" cstruct Buf { n i32 data ptr } fn Use(Buf) }`,
		`func main() { b := Buf{4, alloc(16)}  Use(b)  println(str(b.n)) }`,
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := CompileToC(prog, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, ".data = (void*)(intptr_t)m.f_data") {
		t.Fatal("a ptr cstruct field must marshal through void*")
	}
}

// `Name*` (inout): pass an MFL cstruct by pointer and write the modified struct
// back to the variable after the call (e.g. UploadMesh(Mesh*)).
func TestInoutStructParam(t *testing.T) {
	prog, err := ParseProgram([]string{
		`extern "g" { header "g.h" cstruct S { n i32 } fn Up(S*) }`,
		`func main() { s := S{1}  Up(s)  println(str(s.n)) }`,
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := CompileToC(prog, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "mfl_to_S(v_s)") || !strings.Contains(c, "= mfl_from_S(_io") || !strings.Contains(c, "Up(&_io") {
		t.Fatal("Name* must pass &temp and write the struct back to the variable")
	}
}

// Nested cstructs: a cstruct field whose type is another cstruct (by-value
// struct of by-value structs — e.g. raylib Camera3D holds Vector3s). The MFL
// wrapper nests the inner mfl_ type and marshaling recurses. Codegen-level.
func TestNestedCStruct(t *testing.T) {
	src := []string{
		`extern "g" { header "g.h" cstruct V3 { x f32 y f32 z f32 } cstruct Cam { pos V3 fovy f32 } fn Begin(Cam) }`,
		`func main() { c := Cam{V3{1.0, 2.0, 3.0}, 45.0}  Begin(c) }`,
	}
	prog, err := ParseProgram(src)
	if err != nil {
		t.Fatal(err)
	}
	c, err := CompileToC(prog, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "mfl_V3 f_pos;") {
		t.Fatal("nested cstruct field must be the inner mfl_ type")
	}
	if !strings.Contains(c, "mfl_from_V3(c.pos)") || !strings.Contains(c, "mfl_to_V3(m.f_pos)") {
		t.Fatal("nested cstruct field must marshal recursively")
	}
}

// #650: a user struct holding an extern cstruct must emit the cstruct's mfl_
// typedef first — p.Types lists user types before synthesized cstructs, so
// declaration order alone produced `mfl_Theme{ mfl_Color f_bg }` before
// `mfl_Color` existed (check passed, cc failed). Same hazard one level down:
// a cstruct nesting a later-declared cstruct needs the inner converters
// defined first. Assert the emitted order directly.
func TestCStructTypedefOrder(t *testing.T) {
	src := []string{
		`extern "g" { header "g.h" cstruct Outer { i Inner } cstruct Inner { v i32 } cstruct Color { r u8 g u8 b u8 a u8 } fn Use(Outer) }`,
		`type Wrap struct { o Outer  c Color }`,
		`type Theme struct { bg Color }`,
		`func main() { w := Wrap{}  t := Theme{}  println(str(w.o.i.v) + " " + str(t.bg.r)) }`,
	}
	prog, err := ParseProgram(src)
	if err != nil {
		t.Fatal(err)
	}
	c, err := CompileToC(prog, false)
	if err != nil {
		t.Fatal(err)
	}
	before := func(a, b string) {
		t.Helper()
		ia, ib := strings.Index(c, a), strings.Index(c, b)
		if ia < 0 || ib < 0 || ia > ib {
			t.Fatalf("typedef order: %q (at %d) must precede %q (at %d)", a, ia, b, ib)
		}
	}
	before("} mfl_Inner;", "mfl_Inner f_i;")     // nested cstruct typedef
	before("} mfl_Color;", "mfl_Color f_bg;")    // user struct -> cstruct field
	before("} mfl_Outer;", "mfl_Outer f_o;")     // user struct -> cstruct field
	before("mfl_from_Inner(", "mfl_from_Outer(") // converter order
}

// Issue #552: a narrow cstruct field (u8/u16/i32/...) silently truncates at the
// FFI boundary while the MFL-side value keeps the full int64 — reading the
// field back does not reveal it. Under --safe, mfl_to_<Struct> must instead
// range-check the field and panic rather than wrap.
func TestNarrowCStructFieldSafe(t *testing.T) {
	src := []string{
		`extern "g" { header "g.h" cstruct Color { r u8 g u8 b u8 a u8 } fn Use(Color) }`,
		`func main() { c := Color{360, 0, 0, 255}  Use(c) }`,
	}

	prog, err := ParseProgram(src)
	if err != nil {
		t.Fatal(err)
	}
	unsafeC, err := CompileToC(prog, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(unsafeC, "mfl_narrow(m.f_r") {
		t.Fatal("default (non-safe) build must not emit a narrowing check — silent truncation is the documented fast path")
	}
	if !strings.Contains(unsafeC, "(uint8_t)m.f_r") {
		t.Fatal("default build must still plain-cast the narrow field")
	}

	prog2, err := ParseProgram(src)
	if err != nil {
		t.Fatal(err)
	}
	safeC, err := CompileToC(prog2, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(safeC, `mfl_narrow(m.f_r, 0, 255, "u8 field 'r'")`) {
		t.Fatal("--safe build must range-check a narrow cstruct field and panic on overflow")
	}
}

// Every narrow FFI integer width gets its own range check under --safe —
// i8/i16/i32 sign-extend bounds, u8/u16/u32 zero-extend (#552).
func TestNarrowCStructFieldSafeAllWidths(t *testing.T) {
	src := []string{
		`extern "g" { header "g.h" cstruct N { a i8 b i16 c i32 d u8 e u16 f u32 } fn Use(N) }`,
		`func main() { n := N{1, 2, 3, 4, 5, 6}  Use(n) }`,
	}
	prog, err := ParseProgram(src)
	if err != nil {
		t.Fatal(err)
	}
	safeC, err := CompileToC(prog, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`mfl_narrow(m.f_a, -128, 127`,
		`mfl_narrow(m.f_b, -32768, 32767`,
		`mfl_narrow(m.f_c, -2147483648, 2147483647`,
		`mfl_narrow(m.f_d, 0, 255`,
		`mfl_narrow(m.f_e, 0, 65535`,
		`mfl_narrow(m.f_f, 0, 4294967295`,
	} {
		if !strings.Contains(safeC, want) {
			t.Fatalf("--safe build missing range check %q", want)
		}
	}
}

// Perlin noise builtins: deterministic, in ~[-1,1], continuous; gated (-lm only
// when used).
func TestNoise(t *testing.T) {
	main := `func main() {
	a := noise2(3.5, 1.2)
	b := noise2(3.5, 1.2)
	ok := "no"  if a == b { ok = "yes" }
	inr := "no"  if a > 0.0 - 1.0 { if a < 1.0 { inr = "yes" } }
	near := "no"  d := noise2(3.5, 1.2) - noise2(3.51, 1.2)  if d < 0.2 { if d > 0.0 - 0.2 { near = "yes" } }
	println(ok + " " + inr + " " + near + " " + str(noise3(0.0, 0.0, 0.0)))
}`
	out, _ := buildRun(t, main)
	// deterministic, in range, continuous; noise3 at the origin is ~0
	if !strings.HasPrefix(out, "yes yes yes ") {
		t.Fatalf("noise: got %q", out)
	}
	// gated: a noise-free program emits no noise runtime
	plain, err := CompileToC(&Program{Funcs: parseFuncs(t, `func main() { println("hi") }`)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, "mfl_noise") {
		t.Fatal("noise runtime must not be emitted for a noise-free program")
	}
}

// float() lifts a concrete int into float arithmetic (the counterpart to int()).
// MFL has no implicit int->float, so a value typed int (a function return,
// byte_at, len, ...) can't mix with a float without this.
func TestFloatCast(t *testing.T) {
	main := `func main() {
	xs := []int{7, 0, 0}
	avg := float(xs[0]) / 2.0
	println(str(avg) + " " + str(float(3.5)) + " " + str(int(float(9))))
}`
	out, _ := buildRun(t, main)
	want := "3.5 3.5 9\n"
	if out != want {
		t.Fatalf("float: got %q, want %q", out, want)
	}
	// float() of a non-number is a type error
	bad := `func main() { println(str(float("x"))) }`
	if _, err := CompileToC(&Program{Funcs: parseFuncs(t, bad)}, false); err == nil {
		t.Fatal("float of a string should be a type error")
	}
}

// str() over each accepted kind: number, bool, and string. Bool renders as
// "true"/"false" (the papercut fix); a non-stringable kind is a clean error.
func TestStrKinds(t *testing.T) {
	main := `func main() {
	println(str(42) + " " + str(3.5))
	println(str(true) + " " + str(false) + " " + str(10 > 3))
	println(str("hi"))
}`
	out, _ := buildRun(t, main)
	want := "42 3.5\ntrue false true\nhi\n"
	if out != want {
		t.Fatalf("str: got %q, want %q", out, want)
	}
	// a slice (or any non-number/bool/string) is still a type error
	bad := `func main() { xs := []int{1, 2}  println(str(xs)) }`
	if _, err := CompileToC(&Program{Funcs: parseFuncs(t, bad)}, false); err == nil {
		t.Fatal("str of a slice should be a type error")
	}
}

// Terminal input builtins: raw_mode (int -> int) and read_key (-> string).
// Interactive behavior can't be unit-tested, so this checks the type contract
// and that the C transport helpers are emitted.
func TestTerminalInput(t *testing.T) {
	src := `func main() { r := raw_mode(1)  k := read_key()  if k == "q" { println("bye " + str(r)) }  raw_mode(0) }`
	c, err := CompileToC(&Program{Funcs: parseFuncs(t, src)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "mfl_raw_mode") || !strings.Contains(c, "mfl_read_key") {
		t.Fatal("terminal input must emit mfl_raw_mode / mfl_read_key")
	}
	// raw_mode needs its on/off argument
	bad := `func main() { raw_mode() }`
	if _, err := CompileToC(&Program{Funcs: parseFuncs(t, bad)}, false); err == nil {
		t.Fatal("raw_mode() with no argument should be an arity error")
	}
}

// SHA-256 and HMAC-SHA256 against published test vectors (must be byte-exact).
func TestHashes(t *testing.T) {
	main := `func main() {
	println(sha256("abc"))
	println(hmac_sha256("key", "The quick brown fox jumps over the lazy dog"))
}`
	out, _ := buildRun(t, main)
	want := "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad\n" +
		"f7bc83f430538424b13298e6aa6fb143ef4d59a14946175997479dbc2d1a3cd8\n"
	if out != want {
		t.Fatalf("hash: got %q, want %q", out, want)
	}
}

// base64 encode/decode, round-trip, and lenient url-safe (JWT) decoding.
func TestBase64(t *testing.T) {
	main := `func main() {
	e := base64_encode("hi machin")
	rt := "no"  if base64_decode(e) == "hi machin" { rt = "yes" }
	jwt := base64_decode("eyJhbGciOiJIUzI1NiJ9")
	println(e + "|" + rt + "|" + jwt)
}`
	out, _ := buildRun(t, main)
	if out != "aGkgbWFjaGlu|yes|{\"alg\":\"HS256\"}\n" {
		t.Fatalf("base64: got %q", out)
	}
}

// POSIX regex builtins: match, find, capture groups, and replace-all.
func TestRegex(t *testing.T) {
	main := `func main() {
	ok := "false"  if regex_match("a@b.co", "^[a-z]+@[a-z]+\\.[a-z]+$") { ok = "true" }
	g := regex_groups("2026-06-22", "([0-9]+)-([0-9]+)-([0-9]+)")
	gs := ""  if len(g) == 4 { gs = g[1] + "/" + g[2] + "/" + g[3] }
	println(ok + "|" + regex_find("id 4821 x", "[0-9]+") + "|" + gs + "|" + regex_replace("5-9", "[0-9]+", "#"))
}`
	out, _ := buildRun(t, main)
	if out != "true|4821|2026/06/22|#-#\n" {
		t.Fatalf("regex: got %q", out)
	}
}

// A malformed pattern must fail safe per docs/LANGUAGE.md rather than crash:
// match->false, find->"", groups->empty slice, replace->input unchanged.
func TestRegexBadPattern(t *testing.T) {
	main := `func main() {
	ok := "false"  if regex_match("abc", "[a-z") { ok = "true" }
	g := regex_groups("abc", "[a-z")
	println(ok + "|" + regex_find("abc", "[a-z") + "|" + str(len(g)) + "|" + regex_replace("abc", "[a-z", "x"))
}`
	out, _ := buildRun(t, main)
	if out != "false||0|abc\n" {
		t.Fatalf("regex bad pattern: got %q", out)
	}
}

// Operands and arguments evaluate left-to-right (Go semantics), even when they
// have side effects — `g() + g()` on a counter yields 1 then 2, not 2 then 1.
func TestEvalOrderLeftToRight(t *testing.T) {
	mk := `func mk() (f) { n := 0  f = func() { n = n + 1  return n } }`
	two := `func two(a, b) (s) { s = str(a) + "," + str(b) }`
	main := `func main() {
	g := mk()  println(str(g()) + " " + str(g()))
	h := mk()  println(two(h(), h()))
	k := mk()  xs := []int{k(), k(), k()}  println(str(xs[0]) + str(xs[1]) + str(xs[2]))
}`
	out, _ := buildRun(t, main, mk, two)
	if out != "1 2\n1,2\n123\n" {
		t.Fatalf("eval order: got %q, want %q", out, "1 2\n1,2\n123\n")
	}
}

// comma-ok receive (v, ok := <-ch) reports false once a channel is closed and
// drained — both standalone and inside a select case (which fires on close).
func TestCommaOkReceive(t *testing.T) {
	prod := `func prod(ch) { i := 0 for i < 3 { ch <- i * 2 i = i + 1 } close(ch) }`
	// standalone comma-ok loop
	standalone := `func main() { ch := make(chan int) go prod(ch) sleep(30) sum := 0 for { v, ok := <- ch if ok == false { break } sum = sum + v } println(str(sum)) }`
	out, _ := buildRun(t, standalone, prod)
	if out != "6\n" {
		t.Fatalf("standalone comma-ok: got %q, want %q", out, "6\n")
	}
	// comma-ok inside select: fires on close with ok == false
	sel := `func main() { ch := make(chan int) go prod(ch) sleep(30) sum := 0 done := false for done == false { select { case v, ok := <- ch: if ok == false { done = true } if ok { sum = sum + v } } } println(str(sum)) }`
	out2, _ := buildRun(t, sel, prod)
	if out2 != "6\n" {
		t.Fatalf("select comma-ok: got %q, want %q", out2, "6\n")
	}
}

// select waits on multiple channels: it takes a ready receive, falls to default
// when nothing is ready, and supports the timer/result timeout pattern.
func TestSelect(t *testing.T) {
	prod := `func prod(ch, v) { ch <- v }`
	main := `func main() {
	a := make(chan int) b := make(chan int)
	go prod(a, 100)
	sleep(20)
	r := 0
	select { case x := <-a: r = x  case y := <-b: r = y }
	println("got " + str(r))
	e := make(chan int)
	select { case z := <-e: println(str(z))  default: println("default") }
}`
	out, _ := buildRun(t, main, prod)
	if out != "got 100\ndefault\n" {
		t.Fatalf("select: got %q, want %q", out, "got 100\ndefault\n")
	}
}

// json_get(json, path) navigates a jq-style path and returns (value, err) — the
// second multi-return builtin, runnable end-to-end (no network).
func TestJSONGet(t *testing.T) {
	main := `func main() { j := "{\"a\":{\"b\":[10,20,30]},\"n\":\"hi\"}" v, e := json_get(j, ".a.b[1]") println(v + "|" + e) v2, e2 := json_get(j, ".n") println(v2 + "|" + e2) v3, e3 := json_get(j, ".missing") println(v3 + "|" + e3) }`
	out, _ := buildRun(t, main)
	if !strings.Contains(out, "20|\n") || !strings.Contains(out, "\"hi\"|\n") || !strings.Contains(out, "|notfound\n") {
		t.Fatalf("json_get output unexpected: %q", out)
	}
}

// Binary WebSocket frames: wss_send_bin takes a bytes payload, wss_recv_bin
// returns bytes. Compiling must wire the binary framing + bytes type and gate in
// the WS/TLS runtime.
func TestWSSBinary(t *testing.T) {
	src := `func main() { c := wss_open("wss://x")  wss_send_bin(c, from_hex("00ff"))  b := wss_recv_bin(c)  println(to_hex(b)) }`
	c, err := CompileToC(&Program{Funcs: parseFuncs(t, src)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "mfl_wss_send_bin") || !strings.Contains(c, "mfl_wss_recv_bin") {
		t.Fatal("binary wss must emit mfl_wss_send_bin / mfl_wss_recv_bin")
	}
	if !strings.Contains(c, "mfl_bytes") || !strings.Contains(c, "mfl_tls_dial") {
		t.Fatal("binary wss must use the bytes type and the TLS core")
	}
}

// The WebSocket runtime is emitted only when a program calls wss_*; it shares
// the TLS core (mfl_tls_dial) with HTTPS but pulls in the WS framing separately.
func TestWSSRuntimeGating(t *testing.T) {
	ws := &Program{Funcs: parseFuncs(t, `func main() { c := wss_open("wss://x") println(wss_recv(c)) }`)}
	c, err := CompileToC(ws, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "mfl_wss_open") || !strings.Contains(c, "mfl_tls_dial") || !strings.Contains(c, "openssl/ssl.h") {
		t.Fatal("a program using wss_* must emit the WebSocket runtime atop the TLS core")
	}
	// HTTPS-only must NOT pull in the WSS framing.
	https := &Program{Funcs: parseFuncs(t, `func main() { println(https_get("https://x")) }`)}
	c2, err := CompileToC(https, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c2, "mfl_wss_") {
		t.Fatal("an HTTPS-only program must not emit the WebSocket runtime")
	}
	if !strings.Contains(c2, "mfl_tls_dial") {
		t.Fatal("HTTPS must build on the shared TLS core (mfl_tls_dial)")
	}
}

// break exits the nearest loop; continue skips to the next iteration — in
// bare for{}, condition for-loops, and range loops.
func TestBreakContinue(t *testing.T) {
	sumUntil := `func sum_until(limit) (s) { s = 0 i := 0 for { if i >= 100 { break } i = i + 1 if i % 2 == 0 { continue } if i > limit { break } s = s + i } }`
	firstEven := `func first_even(xs) (v) { v = -1 for _, x := range xs { if x % 2 == 1 { continue } v = x break } }`
	main := `func main() { println(sum_until(10)) println(first_even([]int{3, 7, 4, 8})) }`
	out, _ := buildRun(t, main, sumUntil, firstEven)
	if out != "25\n4\n" {
		t.Fatalf("break/continue: got %q, want %q", out, "25\n4\n")
	}
}

// Braces inside string literals (e.g. a function that builds JSON) and after
// // comments must not be counted as block delimiters when splitting.
func TestSplitFunctionsBracesInStrings(t *testing.T) {
	src := "func j(v) (s) { s = \"{\\\"x\\\":\" + v + \"}\" }\n\n" +
		"func k() (s) { s = index(b, \"}\") // trailing } in a comment\n}\n"
	fns, err := splitFunctions(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(fns) != 2 {
		t.Fatalf("expected 2 funcs, got %d: %v", len(fns), fns)
	}
}

// #82: splitFunctions had no direct test for multi-level nesting or its own
// "unbalanced braces" error path (only splitFunctionsLoc — check.go's
// separate, duplicated copy of the same brace-counting loop — had one, via
// TestCheckUnbalancedBraces). A regression in either copy's depth tracking
// would ship undetected.
func TestSplitFunctionsNestedBraces(t *testing.T) {
	src := `func f(xs) (n) {
    n = 0
    for i, v := range xs {
        if v > 0 {
            while n < v {
                n = n + 1
            }
        }
    }
}

func main() { println(f([]int{1, 2})) }
`
	fns, err := splitFunctions(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(fns) != 2 {
		t.Fatalf("expected 2 funcs (one with 4 levels of nested braces), got %d: %v", len(fns), fns)
	}
}

func TestSplitFunctionsUnbalancedBraces(t *testing.T) {
	_, err := splitFunctions("func broken() {\n    if x {\n")
	if err == nil {
		t.Fatal("expected an unbalanced-braces error, got nil")
	}
	if !strings.Contains(err.Error(), "unbalanced braces") {
		t.Fatalf("expected an 'unbalanced braces' error, got: %v", err)
	}
}

// #82: stripLineComment had zero direct test coverage.
func TestStripLineComment(t *testing.T) {
	cases := []struct{ in, want string }{
		{`x := 1 // trailing comment`, `x := 1 `},
		{`s := "http://example.com"`, `s := "http://example.com"`}, // // inside a string is not a comment
		{`s := "a // b" // real comment`, `s := "a // b" `},
		{`s := "a\"//b" // real comment`, `s := "a\"//b" `}, // escaped quote keeps the string open past the //
		{`no comment here`, `no comment here`},
		{`// whole line is a comment`, ``},
	}
	for _, c := range cases {
		if got := stripLineComment(c.in); got != c.want {
			t.Errorf("stripLineComment(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// #82: cmdEncode's core (composeSources, extracted for `machin test` too) had
// no test proving multi-file concatenation preserves declaration order, that
// the result round-trips through loadMFL, or that a type error surfaces
// rather than silently emitting bad output.
func TestComposeSourcesMultiFileOrder(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.src")
	second := filepath.Join(dir, "second.src")
	if err := os.WriteFile(first, []byte(`func a() (s) { s = "A" }`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(second, []byte(`func main() { println(a()) }`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, out, err := composeSources([]string{first, second})
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	ia, im := strings.Index(out, "func a("), strings.Index(out, "func main(")
	if ia < 0 || im < 0 || ia > im {
		t.Fatalf("expected first.src's decl before second.src's in the composed output, got:\n%s", out)
	}
}

func TestComposeSourcesRoundTripsThroughLoadMFL(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "app.src")
	if err := os.WriteFile(src, []byte(`func main() { println("hi from round-trip") }`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, out, err := composeSources([]string{src})
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	mflPath := filepath.Join(dir, "app.mfl")
	if err := os.WriteFile(mflPath, []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	prog, err := loadMFL(mflPath)
	if err != nil {
		t.Fatalf("loadMFL on composeSources' own output: %v", err)
	}
	out2, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out2 != "hi from round-trip\n" {
		t.Fatalf("got %q", out2)
	}
}

func TestComposeSourcesSurfacesTypeError(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "bad.src")
	if err := os.WriteFile(src, []byte(`func main() { undefined_function_xyz() }`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := composeSources([]string{src}); err == nil {
		t.Fatal("expected a typecheck error for a call to an undefined function, got nil")
	}
}
