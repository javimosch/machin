package main

import (
	"strings"
	"testing"
)

// freeze(v) — share a read-only value across goroutines without copying it
// (#873). `go` arguments and channel sends deep-copy heap data across the
// per-goroutine arena boundary, which is the right default for race freedom —
// but it left no way to let several goroutines READ one large immutable value
// (a renderer's scene) without one full copy per worker. freeze() promotes the
// payload into the immortal main arena once; every worker then shares the
// pointer, and the analysis below rejects the writes that would break the
// read-only contract.

// The issue's acceptance shape: several goroutines each sum one big slice.
// Pixels (here: sums) are identical either way — the win is that the workers
// share one payload instead of each materializing a private copy.
func TestFreezeSharesSliceAcrossGoroutines(t *testing.T) {
	prog := progFromSrc(t, `
func worker(d, k, out) {
    s := 0
    i := 0
    n := len(d)
    for i < n {
        s = s + d[i]
        i = i + 1
    }
    out <- s + k
}
func main() {
    n := 100000
    data := make([]int, n)
    i := 0
    for i < n {
        data[i] = i % 7
        i = i + 1
    }
    shared := freeze(data)
    out := make(chan int)
    j := 0
    for j < 4 {
        go worker(shared, j, out)
        j = j + 1
    }
    total := 0
    k := 0
    for k < 4 {
        total = total + (<-out)
        k = k + 1
    }
    println("total", total)
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	// each worker sums the whole array: 4 * sum(i%7) + (0+1+2+3)
	want := 4*sumMod7(100000) + 6
	if !strings.Contains(out, "total "+itoa(want)) {
		t.Fatalf("got %q, want total %d", out, want)
	}
}

func sumMod7(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s += i % 7
	}
	return s
}

// The frozen payload must be a DISTINCT copy: freeze(g) on a mutable global
// cannot alias it, or a later write to g would corrupt every worker's view.
func TestFreezeGlobalDoesNotAlias(t *testing.T) {
	prog := progFromSrc(t, `
var g = make([]int, 0)
func worker(d, out) {
    s := 0
    i := 0
    for i < len(d) {
        s = s + d[i]
        i = i + 1
    }
    out <- s
}
func main() {
    g = make([]int, 100)
    i := 0
    for i < 100 {
        g[i] = i
        i = i + 1
    }
    shared := freeze(g)
    g[0] = 999
    out := make(chan int)
    go worker(shared, out)
    println("got", <-out)
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "got 4950") {
		t.Fatalf("frozen value aliased the mutable global: %q", out)
	}
}

// A write through the frozen name is a compile error — the whole point is
// that the payload is shared read-only.
func TestFreezeRejectsWriteThroughFrozen(t *testing.T) {
	prog := progFromSrc(t, `
func main() {
    data := make([]int, 4)
    shared := freeze(data)
    shared[0] = 1
    println("done")
}`)
	_, err := Check(prog)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze write error, got %v", err)
	}
}

// A callee that writes through the parameter it receives is rejected at the
// go site: passing shared there would hand a writer the immortal payload.
func TestFreezeRejectsCalleeWrite(t *testing.T) {
	prog := progFromSrc(t, `
func bad(d) {
    d[0] = 99
}
func main() {
    data := make([]int, 4)
    shared := freeze(data)
    go bad(shared)
    sleep(10)
}`)
	_, err := Check(prog)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze callee-write error, got %v", err)
	}
}

// append() may grow a slice in place — writing through a frozen one is the
// same contract violation as an index assign.
func TestFreezeRejectsAppend(t *testing.T) {
	prog := progFromSrc(t, `
func main() {
    data := make([]int, 4)
    shared := freeze(data)
    _ = append(shared, 1)
}`)
	_, err := Check(prog)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze append error, got %v", err)
	}
}

// Rebinding the name ends the mark: `shared = make(...)` makes it an ordinary
// mutable value again, writes and all.
func TestFreezeRebindUnfreezes(t *testing.T) {
	prog := progFromSrc(t, `
func main() {
    data := make([]int, 4)
    shared := freeze(data)
    shared = make([]int, 4)
    shared[0] = 7
    println("ok", shared[0])
}`)
	if _, err := Check(prog); err != nil {
		t.Fatalf("rebind should unfreeze: %v", err)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "ok 7") {
		t.Fatalf("got %q", out)
	}
}

// A frozen capture inside a closure argument shares the payload too — the
// env box is malloc'd either way, only the data pointer needed protecting.
func TestFreezeClosureCapture(t *testing.T) {
	prog := progFromSrc(t, `
func runit(f) {
    f()
}
func main() {
    data := make([]int, 10)
    i := 0
    for i < 10 {
        data[i] = i * i
        i = i + 1
    }
    shared := freeze(data)
    out := make(chan int)
    f := func() {
        s := 0
        j := 0
        for j < len(shared) {
            s = s + shared[j]
            j = j + 1
        }
        out <- s
    }
    go runit(f)
    println("closure sum", <-out)
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "closure sum 285") {
		t.Fatalf("got %q", out)
	}
}

// Strings are immutable, so freeze() on one shares the bytes — the go-arg
// path still skips its freeze/thaw because there is nothing arena-bound left.
func TestFreezeString(t *testing.T) {
	prog := progFromSrc(t, `
func shouter(s, out) {
    out <- s
}
func main() {
    msg := "hello world this is a somewhat long string to freeze"
    shared := freeze(msg)
    out := make(chan string)
    go shouter(shared, out)
    println("got", <-out)
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "got hello world") {
		t.Fatalf("got %q", out)
	}
}

// Channel sends are unchanged: a frozen value sent on a channel still
// deep-copies, because the receiver's mark does not survive the receive and a
// receiver write must stay private.
func TestFreezeChannelSendStillCopies(t *testing.T) {
	prog := progFromSrc(t, `
func worker(out) {
    v := <-out
    v[0] = 42
    println("worker sees", v[0])
}
func main() {
    data := make([]int, 4)
    data[0] = 1
    shared := freeze(data)
    out := make(chan []int)
    go worker(out)
    out <- shared
    sleep(50)
    println("main sees", data[0])
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "worker sees 42") || !strings.Contains(out, "main sees 1") {
		t.Fatalf("channel send must still copy: %q", out)
	}
}

// freeze on a scalar is the identity — the analysis may mark it frozen, but
// scalar go-args were never marshaled anyway.
func TestFreezeScalar(t *testing.T) {
	prog := progFromSrc(t, `
func idd(x, out) {
    out <- x + 1
}
func main() {
    out := make(chan int)
    go idd(freeze(41), out)
    println("got", <-out)
}`)
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "got 42") {
		t.Fatalf("got %q", out)
	}
}

// A closure that WRITES a captured variable can outlive the freeze() call and
// mutate the shared payload — freezing such a name is a compile error.
func TestFreezeRejectsClosureCaptureWrite(t *testing.T) {
	prog := progFromSrc(t, `
func runit(f) {
    f()
}
func main() {
    data := make([]int, 4)
    shared := freeze(data)
    f := func() {
        shared[0] = 1
    }
    go runit(f)
    sleep(10)
}`)
	_, err := Check(prog)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze capture-write error, got %v", err)
	}
}

// The same closure created BEFORE the freeze still poisons it: the capture is
// a shared box, so `shared = freeze(data)` cannot make the earlier closure's
// writes safe.
func TestFreezeRejectsPreExistingClosureWrite(t *testing.T) {
	prog := progFromSrc(t, `
func runit(f) {
    f()
}
func main() {
    data := make([]int, 4)
    shared := data
    f := func() {
        shared[0] = 1
    }
    shared = freeze(data)
    go runit(f)
    sleep(10)
}`)
	_, err := Check(prog)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze capture-write error, got %v", err)
	}
}

// A frozen package global may only be rebound to another frozen value —
// rebinding it to a mutable one would leave earlier sharers reading a payload
// the new value can still alias.
func TestFreezeRejectsGlobalRebind(t *testing.T) {
	prog := progFromSrc(t, `
var g = freeze(make([]int, 4))
func main() {
    g = make([]int, 4)
    println("done")
}`)
	_, err := Check(prog)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze global-rebind error, got %v", err)
	}
}

// A channel receive produces a fresh private copy: the frozen mark does not
// survive it, so writing the received value is fine even under the same name.
func TestFreezeRecvUnfreezes(t *testing.T) {
	prog := progFromSrc(t, `
func sender(ch, v) {
    ch <- v
}
func main() {
    data := make([]int, 4)
    shared := freeze(data)
    out := make(chan []int)
    go sender(out, shared)
    v := <-out
    v[0] = 9
    println("ok", v[0], data[0])
}`)
	if _, err := Check(prog); err != nil {
		t.Fatalf("receive should unfreeze: %v", err)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "ok 9 0") {
		t.Fatalf("got %q", out)
	}
}

// The emitted go-arg struct for a frozen slice must carry the value itself —
// no _jN JSON blob, no serializer — while an unfrozen sibling still gets its
// marshal fields. This is the memory win the issue measured.
func TestFreezeSkipsGoArgMarshal(t *testing.T) {
	out := cgentestOut(t, `func worker(d, k) { println(str(d[0] + k)) }
func main() {
    data := make([]int, 4)
    shared := freeze(data)
    go worker(shared, 1)
    sleep(10)
}`)
	if strings.Contains(out, "panic") {
		t.Fatalf("cgentest panicked:\n%s", out)
	}
	if !strings.Contains(out, "struct mfl_go_") {
		t.Fatalf("no go trampoline emitted:\n%s", out)
	}
	// the frozen arg shares the slice header: a0 present, no _j0 JSON field
	if strings.Contains(out, "_j0") {
		t.Fatalf("frozen arg still marshals through JSON:\n%s", out)
	}
}

func freezeCheckErr(t *testing.T, src string) error {
	t.Helper()
	_, err := Check(progFromSrc(t, src))
	return err
}

// A frozen value forwarded through a function-valued callback
// (`go invoke(mutate, shared)` with `invoke(f, s) { f(s) }`) reaches a writer
// the access summary cannot see — rejected (Codex P1 on #960).
func TestFreezeRejectsIndirectCallbackWrite(t *testing.T) {
	err := freezeCheckErr(t, `
func mutate(d) {
    d[0] = 9
}
func invoke(f, s) {
    f(s)
}
func main() {
    shared := freeze(make([]int, 4))
    go invoke(mutate, shared)
    sleep(10)
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze indirect-callee error, got %v", err)
	}
}

// ...also through a second forwarding hop.
func TestFreezeRejectsIndirectCallbackTwoHops(t *testing.T) {
	err := freezeCheckErr(t, `
func mutate(d) {
    d[0] = 9
}
func invoke(f, s) {
    f(s)
}
func outer(f, s) {
    invoke(f, s)
}
func main() {
    shared := freeze(make([]int, 4))
    go outer(mutate, shared)
    sleep(10)
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze indirect-callee error, got %v", err)
	}
}

// Calling a local function value directly with a frozen argument is rejected.
func TestFreezeRejectsFuncValueCallWithFrozenArg(t *testing.T) {
	err := freezeCheckErr(t, `
func main() {
    shared := freeze(make([]int, 4))
    f := func(d) {
        d[0] = 1
    }
    f(shared)
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze function-value error, got %v", err)
	}
}

// A callee that only READS its frozen argument stays accepted.
func TestFreezeAllowsReadOnlyCallee(t *testing.T) {
	err := freezeCheckErr(t, `
func peek(d) {
    println(d[0])
}
func main() {
    shared := freeze(make([]int, 4))
    go peek(shared)
    sleep(10)
}`)
	if err != nil {
		t.Fatalf("read-only callee should be accepted: %v", err)
	}
}

// After `if cond { shared = freeze(..) }` the value MAY be the shared payload:
// a write must still be rejected (the AND-merge used to forget the fact).
func TestFreezeRejectsWriteAfterConditionalFreeze(t *testing.T) {
	err := freezeCheckErr(t, `
func main() {
    shared := make([]int, 4)
    if len(args()) > 100 {
        shared = freeze(shared)
    }
    shared[0] = 1
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected maybe-frozen write error, got %v", err)
	}
}

// ...and the same through a loop-carried rebind.
func TestFreezeRejectsWriteAfterLoopFreeze(t *testing.T) {
	err := freezeCheckErr(t, `
func main() {
    shared := make([]int, 4)
    i := 0
    for i < 2 {
        if i == 1 {
            shared = freeze(shared)
        }
        i = i + 1
    }
    shared[0] = 1
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected maybe-frozen write error, got %v", err)
	}
}

// Rebinding to a fresh mutable value clears the maybe fact.
func TestFreezeMaybeClearedByRebind(t *testing.T) {
	err := freezeCheckErr(t, `
func main() {
    shared := make([]int, 4)
    if len(args()) > 100 {
        shared = freeze(shared)
    }
    shared = make([]int, 4)
    shared[0] = 1
}`)
	if err != nil {
		t.Fatalf("fresh rebind should clear the maybe fact: %v", err)
	}
}

// A closure writing ITS captured `shared` must not poison an unrelated
// same-named local in another function (binding, not name, is the key).
func TestFreezeCaptureWriteScopedToBinding(t *testing.T) {
	err := freezeCheckErr(t, `
func other() {
    shared := make([]int, 2)
    f := func() {
        shared[0] = 1
    }
    f()
}
func main() {
    shared := freeze(make([]int, 4))
    go peek(shared)
    other()
    sleep(10)
}
func peek(d) {
    println(d[0])
}`)
	if err != nil {
		t.Fatalf("unrelated same-named local must not collide: %v", err)
	}
}

// #967: writes through a frozen value reached via an alias must still be
// compile errors. Each case is one of the N1-N5 holes from the issue.
func TestFreezeRejectsAliasedWrites(t *testing.T) {
	cases := map[string]string{
		"N1 callee alias": `
func w(d) { x := d  x[0] = 7 }
func main() { shared := freeze(make([]int,4))  w(shared) }`,
		"N1 multi-assign": `
func w(d) { x, y := d, d  y[0] = 7  println(len(x)) }
func main() { shared := freeze(make([]int,4))  w(shared) }`,
		"N1 struct field": `
type Box struct { d []int }
func w(d) { b := Box{d: d}  b.d[0] = 1 }
func main() { shared := freeze(make([]int,4))  w(shared) }`,
		"N1 range nested": `
func w(rows) { for _, r := range rows { r[0] = 1 } }
func main() { shared := freeze([][]int{make([]int,2)})  w(shared) }`,
		"N1 through identity": `
func id(d) { return d }
func w(d) { y := id(d)  y[0] = 1 }
func main() { shared := freeze(make([]int,4))  w(shared) }`,
		"N2 closure alias": `
func run(f) { f() }
func main() { shared := freeze(make([]int,4))  f := func(){ y := shared  y[0] = 7 }  go run(f) }`,
		"N2 closure identity": `
func id(d) { return d }
func run(f) { f() }
func main() { shared := freeze(make([]int,4))  f := func(){ y := id(shared)  y[0] = 7 }  go run(f) }`,
		"N3 return alias": `
func id(d) { return d }
func main() { shared := freeze(make([]int,4))  x := id(shared)  x[0] = 7 }`,
		"N3 multi return": `
func two(d) { return d, 1 }
func main() { shared := freeze(make([]int,4))  x, n := two(shared)  x[0] = n }`,
		"N3 global getter": `
var G = freeze(make([]int,4))
func get() { return G }
func main() { x := get()  x[0] = 7 }`,
		"N4 struct": `
type Box struct { d []int }
func main() { shared := freeze(make([]int,4))  b := Box{d: shared}  b.d[0] = 7 }`,
		"N4 slice literal": `
func main() { shared := freeze(make([]int,4))  ss := [][]int{shared}  ss[0][0] = 7 }`,
		"N4 map store": `
func main() { shared := freeze(make([]int,4))  m := make(map[string][]int)  m["a"] = shared  m["a"][0] = 7 }`,
		"N5 global store": `
var H = make([]int,0)
func keep(d) { H = d }
func main() { shared := freeze(make([]int,4))  keep(shared)  H[0] = 7 }`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			prog := progFromSrc(t, src)
			_, err := Check(prog)
			if err == nil || !strings.Contains(err.Error(), "freeze:") {
				t.Fatalf("expected freeze error, got %v", err)
			}
		})
	}
}

// H1/H2 (#969): closure-return and callee-forwarded aliases of a frozen value.
func TestFreezeRejectsClosureAndForwardedAliases(t *testing.T) {
	cases := map[string]string{
		"H1 closure return": `
func main() { shared := freeze(make([]int,4))  f := func(){ return shared }  x := f()  x[0] = 7 }`,
		"H1 closure return via local": `
func main() { shared := freeze(make([]int,4))  f := func(){ y := shared  return y }  x := f()  x[0] = 7 }`,
		"H1 closure returns arg": `
func main() { shared := freeze(make([]int,4))  f := func(a){ return a }  x := f(shared)  x[0] = 7 }`,
		"H1 closure return field write": `
type Box struct { d []int }
func main() { shared := freeze(make([]int,4))  f := func(){ return Box{d: shared} }  b := f()  b.d[0] = 7 }`,
		"H2 forwarded alias": `
func inner(d) { d[0] = 7 }
func outer(d) { x := d  inner(x) }
func main() { shared := freeze(make([]int,4))  outer(shared) }`,
		"H2 go": `
func inner(d) { d[0] = 7 }
func outer(d) { x := d  inner(x) }
func main() { shared := freeze(make([]int,4))  go outer(shared) }`,
		"H2 lambda": `
func inner(d) { d[0] = 7 }
func main() { shared := freeze(make([]int,4))  f := func(){ x := shared  inner(x) }  f() }`,
		"H2 go lambda": `
func inner(d) { d[0] = 7 }
func run(f) { f() }
func main() { shared := freeze(make([]int,4))  f := func(){ x := shared  inner(x) }  go run(f) }`,
		"H2 forwarded through identity": `
func id(d) { return d }
func inner(d) { d[0] = 7 }
func outer(d) { inner(id(d)) }
func main() { shared := freeze(make([]int,4))  outer(shared) }`,
		"H2 forwarded to func value": `
func outer(d, f) { x := d  f(x) }
func main() { shared := freeze(make([]int,4))  outer(shared, func(a){ a[0] = 1 }) }`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Check(progFromSrc(t, src))
			if err == nil || !strings.Contains(err.Error(), "freeze:") {
				t.Fatalf("expected freeze error, got %v", err)
			}
		})
	}
}

// Read-only use of closure results and forwarded aliases must keep compiling.
func TestFreezeAllowsReadOnlyClosureAndForwarding(t *testing.T) {
	src := `
func sum(d) { s := 0  for _, v := range d { s = s + v }  return s }
func outer(d) { x := d  return sum(x) }
func main() {
    shared := freeze(make([]int,4))
    f := func(){ return shared }
    x := f()
    println(len(x), outer(shared))
}`
	if err := freezeCheckErr(t, src); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
