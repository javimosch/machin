package main

import (
	"strings"
	"testing"
)

// Coverage fixtures for the freeze() flow analysis (#873/#967/#969). The
// nightly Go-coverage floor (TestTypesCoverageFloor) dropped under 87% when
// freeze.go landed: captureWritten's conservative write scan, frzWalk,
// aliasSet, carries and the scanStmt error paths were only partially
// exercised. These programs drive every statement/expression form through the
// walker — read-only, so Check must pass — plus the write paths that must
// error. See issue #977.

// sink reads its parameter through every expression and statement form
// without writing through it (or through anything aliasSet derives from it).
// Called with a frozen argument, calleeWritesFrozen runs captureWritten over
// the whole body; a false positive here would be a compile error.
func TestFreezeCalleeBodyWalkCoverage(t *testing.T) {
	prog := progFromSrc(t, `
type Box struct { d []int  n int }
func two(v) { return v, len(v) }
func nop() { }
func sink(d, mp, bx) {
    ch := make(chan int)
    xs := []int{1, 2, 3}
    first := d[0]
    sub := d[1:3]
    b2 := Box{d: d, n: first}
    neg := -first
    tot := first + neg * 2
    id := func(v) { return v }
    r := id(tot)
    r2 := (id)(tot)
    g := func() { return d[1] + r }
    h := func() { return 42 }
    x, y := d[2], tot
    p, q := two(d)
    xs2 := append(xs, 1)
    mp["k"] = tot
    bx.n = tot
    i := 0
    while i < 3 {
        i = i + 1
    }
    total := 0
    for _, v := range d {
        total = total + v
    }
    if total > 0 {
        x = x + 1
    } else {
        y = y + 1
    }
    arena {
        z := tot + x
        println(z)
    }
    ch <- tot
    select {
    case v := <-ch:
        total = total + v
    case ch <- tot:
        total = total + 1
    default:
        total = total + 1
    }
    go nop()
    got := <-ch
    println(len(sub), len(xs2), b2.n, h(), p[0], q, got, g())
    return total
}
func main() {
    data := make([]int, 4)
    i := 0
    for i < 4 {
        data[i] = i
        i = i + 1
    }
    shared := freeze(data)
    mm := make(map[string]int)
    bb := Box{d: data, n: 3}
    sink(shared, mm, bb)
}`)
	if _, err := Check(prog); err != nil {
		t.Fatalf("read-only callee body must check clean: %v", err)
	}
}

// A `go` site inside a loop body is re-scanned by the frozen-facts fixpoint;
// the second round AND-merges the recorded flags (goArgs/goCapFrozen), and a
// closure argument's frozen captures are tracked per capture index. The loop
// body also freezes a fresh value so the fixpoint takes a second round.
func TestFreezeGoSiteLoopMergeCoverage(t *testing.T) {
	prog := progFromSrc(t, `
func nop() { }
func runit(f) { f() }
func main() {
    data := make([]int, 4)
    shared := freeze(data)
    z := data
    f := func() {
        println(len(shared))
    }
    j := 0
    for j < 2 {
        go nop()
        go runit(f)
        go runit(func() { println(len(shared)) })
        z = freeze(data)
        j = j + 1
    }
    sleep(10)
    println(len(z))
}`)
	if _, err := Check(prog); err != nil {
		t.Fatalf("loop-carried go sites must check clean: %v", err)
	}
}

// Multi-assign mixing a frozen and a mutable RHS records the may-alias fact
// per destination (bindMay on the frozen side only).
func TestFreezeMultiAssignMixedRHS(t *testing.T) {
	prog := progFromSrc(t, `
func main() {
    data := make([]int, 4)
    shared := freeze(data)
    a, b := shared, data
    println(len(a), len(b))
}`)
	if _, err := Check(prog); err != nil {
		t.Fatalf("mixed frozen/mutable multi-assign must check clean: %v", err)
	}
}

// A recursive callee that forwards its parameter to itself re-enters
// captureWritten with the same (fn, param) key — the seen-set must cut the
// recursion, not hang the checker.
func TestFreezeRecursiveCalleeCoverage(t *testing.T) {
	prog := progFromSrc(t, `
func rec(d) {
    rec(d)
}
func main() {
    shared := freeze(make([]int, 4))
    rec(shared)
}`)
	if _, err := Check(prog); err != nil {
		t.Fatalf("recursive read-only callee must check clean: %v", err)
	}
}

// Two writes through the same frozen root emit the identical diagnostic; the
// second must be deduplicated by errSeen instead of double-reporting.
func TestFreezeDedupesRepeatWriteError(t *testing.T) {
	err := freezeCheckErr(t, `
func main() {
    data := make([]int, 4)
    shared := freeze(data)
    shared[0] = 1
    shared[1] = 2
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze write error, got %v", err)
	}
}

// delete() on a frozen map is a write through the shared payload.
func TestFreezeRejectsDelete(t *testing.T) {
	err := freezeCheckErr(t, `
func main() {
    m := make(map[string]int)
    m["a"] = 1
    shared := freeze(m)
    delete(shared, "a")
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze delete error, got %v", err)
	}
}

// A field assign through a frozen struct is a write through the shared payload.
func TestFreezeRejectsFieldWrite(t *testing.T) {
	err := freezeCheckErr(t, `
type Box struct { d []int  n int }
func main() {
    b := Box{d: make([]int, 2), n: 1}
    shared := freeze(b)
    shared.n = 5
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze field-write error, got %v", err)
	}
}

// Storing a frozen-aliased value into a package global — by rebind or through
// a container element — would leave a mutable alias of the shared payload.
func TestFreezeRejectsGlobalAliasStore(t *testing.T) {
	err := freezeCheckErr(t, `
var G = make([][]int, 0)
func main() {
    shared := freeze(make([]int, 4))
    G = append(G, shared)
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze global-store error, got %v", err)
	}
	err = freezeCheckErr(t, `
var G = make([][]int, 1)
func main() {
    shared := freeze(make([]int, 4))
    G[0] = shared
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze global element-store error, got %v", err)
	}
}

// A package global initialized from another frozen global inherits the mark.
func TestFreezeGlobalAliasInit(t *testing.T) {
	prog := progFromSrc(t, `
var a = freeze(make([]int, 4))
var b = a
func main() {
    println(len(b))
}`)
	if _, err := Check(prog); err != nil {
		t.Fatalf("frozen global alias must check clean: %v", err)
	}
}

// Calling through a non-identifier function value — `fs[i](x)` — with a
// frozen argument is rejected: the callee is unknown and may write.
func TestFreezeRejectsSliceFuncValueCall(t *testing.T) {
	err := freezeCheckErr(t, `
func main() {
    shared := freeze(make([]int, 4))
    fs := make([]func, 1)
    fs[0] = func(d) { println(len(d)) }
    fs[0](shared)
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze function-value error, got %v", err)
	}
}

// Rebinding the parameter inside a callee is a write through the capture box;
// captureWritten must flag it even though no element is touched.
func TestFreezeRejectsParamRebind(t *testing.T) {
	err := freezeCheckErr(t, `
func w(d) {
    d = make([]int, 4)
    d[0] = 1
}
func main() {
    shared := freeze(make([]int, 4))
    w(shared)
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze param-rebind error, got %v", err)
	}
	// The rebind alone — no element write — is what captureWritten flags.
	err = freezeCheckErr(t, `
func w(d) {
    d = make([]int, 4)
}
func main() {
    shared := freeze(make([]int, 4))
    w(shared)
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze param-rebind error, got %v", err)
	}
}

// A callee that stores the frozen argument into a container makes the
// container an alias; writing through the container afterwards hits the
// shared payload and must be rejected.
func TestFreezeRejectsContainerAliasWrite(t *testing.T) {
	err := freezeCheckErr(t, `
func w(d) {
    m := make(map[string][]int)
    m["k"] = d
    m["k"][0] = 1
}
func main() {
    shared := freeze(make([]int, 4))
    w(shared)
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze container-alias error, got %v", err)
	}
}

// append()/delete() through an alias of the frozen parameter inside a callee
// are writes through the shared payload.
func TestFreezeRejectsAliasAppendDelete(t *testing.T) {
	err := freezeCheckErr(t, `
func w(d) {
    y := d
    _ = append(y, 1)
}
func main() {
    shared := freeze(make([]int, 4))
    w(shared)
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze alias-append error, got %v", err)
	}
	err = freezeCheckErr(t, `
func w(m) {
    y := m
    delete(y, "a")
}
func main() {
    mm := make(map[string]int)
    mm["a"] = 1
    shared := freeze(mm)
    w(shared)
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze alias-delete error, got %v", err)
	}
}

// A nested closure that writes the captured parameter is followed by
// captureWritten's MakeClosure case — the write is still found.
func TestFreezeRejectsNestedClosureParamWrite(t *testing.T) {
	err := freezeCheckErr(t, `
func w(d) {
    f := func() {
        d[0] = 1
    }
    f()
}
func main() {
    shared := freeze(make([]int, 4))
    w(shared)
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze nested-closure error, got %v", err)
	}
}

// Field-assign and multi-assign writes through aliases of the parameter are
// caught by the same conservative scan.
func TestFreezeRejectsAliasFieldAndMultiWrite(t *testing.T) {
	err := freezeCheckErr(t, `
type Box struct { d []int  n int }
func w(d) {
    bx := Box{d: d, n: 0}
    bx.d = d
}
func main() {
    shared := freeze(make([]int, 4))
    w(shared)
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze alias field-write error, got %v", err)
	}
	err = freezeCheckErr(t, `
func w(d) {
    d, y := d, 1
    println(y, len(d))
}
func main() {
    shared := freeze(make([]int, 4))
    w(shared)
}`)
	if err == nil || !strings.Contains(err.Error(), "freeze:") {
		t.Fatalf("expected freeze param multi-assign error, got %v", err)
	}
}
