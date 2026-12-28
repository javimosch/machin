package main

// freeze(v) — share a read-only value across goroutines without copying it
// (issue #873).
//
// `go` arguments and channel sends deep-copy heap data across the per-goroutine
// arena boundary (SPEC.md §12). That is the right default for race freedom, but
// it leaves no way to let several goroutines READ one large immutable value — a
// renderer's scene, say — without one full copy per worker.
//
// `freeze(v)` marks v read-only-shared: its arena-backed payload (slice
// backings, map contents, string/bytes bytes, recursively through structs) is
// promoted into the MAIN arena — which lives until process exit — exactly like
// a package-global store (#648). After that, handing the value to `go` needs no
// marshaling at all: every worker shares the same immortal payload, and
// read-only sharing cannot race.
//
// Scope: `go` arguments (and frozen captures inside closure arguments) only.
// Channel sends still deep-copy — a received value loses the frozen mark, so
// eliding the send-side copy would let a receiver write shared memory the
// race checker cannot see. That is a possible follow-up, not this change.
//
// This file is the compile-time half: a flow-sensitive scan that knows WHICH
// expressions hold frozen values at each program point, and rejects the writes
// that would break the contract. The scan is purely syntactic plus the call
// graph's access summary, so it runs once per program and serves the type
// checker (violations are compile errors), codegen (skip the copy), and the
// race checker (frozen go-args cannot race).
//
// What is NOT covered (documented in SPEC.md): the mark does not survive being
// laundered through a channel receive or an untyped recomputation — `got :=
// <-ch` is not frozen even if every send on ch was. Writes hidden behind an
// FFI pointer are the programmer's contract, like arena_reset(). A closure
// that WRITES a captured variable poisons the variable's frozen mark at the
// closure's creation point, and freezing a name any closure writes through a
// capture is a compile error — so a missed write can cost a copy, never
// soundness.

import (
	"fmt"
	"strings"
)

type closureSite struct {
	fn string
	mc *MakeClosure
}

// pendingBind is a name bound to a frozen value inside fn; it is checked
// against the closures created in that SAME function once every scan is done.
type pendingBind struct{ fn, name string }

// frozenAnalysis records, per program point that crosses a goroutine boundary,
// which go-arguments are frozen — plus the contract violations found along the
// way.
type frozenAnalysis struct {
	// goArgs[st][i] is true when arg i of the go-call st is frozen at that point.
	goArgs map[*GoStmt][]bool
	// goCapFrozen[st][i][ci] is true when capture ci of closure arg i is frozen.
	goCapFrozen map[*GoStmt]map[int][]bool
	// globals are package-level names bound to freeze() results.
	globals map[string]bool
	// lambdaWrites[name] is true when some lifted lambda writes through a
	// capture of that name — freezing such a name is a compile error, because
	// the closure may already exist and write the shared payload later.
	// lambdas maps a lifted lambda's FuncName to its declaration.
	lambdas map[string]*FuncDecl
	// prog is retained so the call-graph access summary and the lambda-write
	// index can be computed lazily — programs that never call freeze() pay
	// only for the syntactic scan, not for accessSummary.
	prog         *Program
	sum          map[string][]paramAcc
	sumDone      bool
	closureSites []closureSite
	pendingBinds []pendingBind
	byName       map[string]*FuncDecl
	// errs are the contract violations, one per write site.
	errs []string
}

// accessSum returns the call graph's parameter-access summary, computing it on
// first use. Only freeze-using programs ever reach it (calleeWritesFrozen and
// captureWritten are the sole callers, both gated on frozen values existing).
func (fa *frozenAnalysis) accessSum() map[string][]paramAcc {
	if !fa.sumDone {
		fa.sum = accessSummary(fa.prog)
		fa.sumDone = true
	}
	return fa.sum
}

// funcDecl finds a function by (instantiated) name.
func (fa *frozenAnalysis) funcDecl(name string) *FuncDecl {
	if fa.byName == nil {
		fa.byName = map[string]*FuncDecl{}
		for _, f := range fa.prog.Funcs {
			fa.byName[f.Name] = f
		}
	}
	return fa.byName[name]
}

// resolveBinds reports frozen bindings whose name is written through by a
// closure created in the SAME function (keyed by function + capture name, so
// an unrelated same-spelled local elsewhere does not collide). It runs after
// every scan, because the closure may be created after the freeze() call.
func (fa *frozenAnalysis) resolveBinds() {
	if len(fa.pendingBinds) == 0 {
		return
	}
	written := map[string]bool{}
	for _, cs := range fa.closureSites {
		fn := fa.lambdas[cs.mc.FuncName]
		for _, cap := range cs.mc.Captures {
			if !written[cs.fn+"\x00"+cap] && captureWritten(fn, cap, fa, map[string]bool{}) {
				written[cs.fn+"\x00"+cap] = true
			}
		}
	}
	seen := map[string]bool{}
	for _, pb := range fa.pendingBinds {
		k := pb.fn + "\x00" + pb.name
		if written[k] && !seen[k] {
			seen[k] = true
			fa.errs = append(fa.errs, fmt.Sprintf("freeze: `%s` is written through by a closure capture — the write would hit memory shared read-only across goroutines; rename the captured variable or keep the value mutable", pb.name))
		}
	}
}

// frozenCallee reports whether e is a call to the freeze builtin.
func frozenCallee(e Expr) bool {
	c, ok := e.(*Call)
	return ok && c.Callee == "freeze" && !c.Spread && len(c.Args) == 1
}

// analyzeFrozen scans every instantiated function once and returns the sharing
// facts codegen and the race checker consult. Violations are collected on the
// result; Check reports the first as a compile error.
func (c *Checker) analyzeFrozen() *frozenAnalysis {
	if c.frozen != nil {
		return c.frozen
	}
	fa := &frozenAnalysis{
		goArgs:      map[*GoStmt][]bool{},
		goCapFrozen: map[*GoStmt]map[int][]bool{},
		globals:     map[string]bool{},
		lambdas:     map[string]*FuncDecl{},
		prog:        c.prog,
	}
	// package globals: `var x = freeze(e)` freezes the global for every reader.
	for _, g := range c.prog.Globals {
		if frozenCallee(g.Init) {
			fa.globals[g.Name] = true
		} else if id, ok := g.Init.(*Ident); ok && fa.globals[id.Name] {
			fa.globals[g.Name] = true
		}
	}
	for _, f := range c.prog.Funcs {
		if f.IsLambda {
			fa.lambdas[f.Name] = f
		}
	}
	// The lambda-write index and the access summary are computed lazily on
	// first use — see lambdaWriter/accessSum. Non-freeze programs never pay
	// for either.
	seen := map[*FuncDecl]bool{}
	for _, inst := range c.reps {
		f := c.instFn[inst]
		if f == nil || seen[f] {
			continue
		}
		seen[f] = true
		fs := &frozenFunc{fa: fa, fn: f.Name, locals: localNames(f.Params, f.Body), errSeen: map[string]bool{}}
		for _, r := range f.Returns {
			fs.locals[r] = true // named returns are locals too
		}
		fs.scan(f.Body, map[string]bool{})
	}
	fa.resolveBinds()
	c.frozen = fa
	return fa
}

// frozenFunc is one function's forward-scan context. `fr` maps a variable
// name to "definitely frozen at the current program point" and is threaded
// explicitly through every helper (branch scans would clobber a shared field).
type frozenFunc struct {
	fa      *frozenAnalysis
	fn      string
	locals  map[string]bool // names bound in this function (params + declared)
	errSeen map[string]bool
}

func cloneFrozen(m map[string]bool) map[string]bool {
	out := make(map[string]bool, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func frozenEq(a, b map[string]bool) bool {
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	for k, v := range b {
		if a[k] != v {
			return false
		}
	}
	return true
}

// mergeFrozen ANDs two branch outcomes: a var stays frozen only if it is
// frozen on EVERY path — the may-not-have-run direction is the safe one for a
// copy elision. Both maps store explicit false entries for rebound names, so
// the check must test the values, not just key presence.
func mergeFrozen(a, b map[string]bool) map[string]bool {
	out := map[string]bool{}
	// "?name" keys are the MAY-be-frozen fact: a name frozen on some but not
	// every path. It never licenses a copy elision (that needs the definite
	// fact) but it still forbids writes — the write may hit the shared payload.
	for k, av := range a {
		if !av {
			continue
		}
		if strings.HasPrefix(k, "?") {
			out[k] = true
		} else if b[k] {
			out[k] = true
		} else {
			out["?"+k] = true
		}
	}
	for k, bv := range b {
		if !bv {
			continue
		}
		if strings.HasPrefix(k, "?") {
			out[k] = true
		} else if !a[k] {
			out["?"+k] = true
		}
	}
	return out
}

// setF records the definite frozen fact for name and drops any may-fact: the
// name was just rebound, so the old payload no longer flows through it.
func setF(fr map[string]bool, name string, frozen bool) {
	fr[name] = frozen
	delete(fr, "?"+name)
}

// frozenRoot peels a place expression (index, field — in any nesting) down to
// its base variable name. SliceExpr is deliberately absent: `x[lo:hi]` on a
// slice returns a FRESH COPY (SPEC.md), not a view of x's backing, so a
// subslice shares nothing with the frozen payload. The path is irrelevant
// here — frozenness is a property of the root.
func frozenRoot(e Expr) (string, bool) {
	switch t := e.(type) {
	case *Ident:
		return t.Name, true
	case *Index:
		return frozenRoot(t.X)
	case *FieldAccess:
		return frozenRoot(t.X)
	}
	return "", false
}

// isF reports whether expr e holds a frozen value at this point: a freeze()
// call result, a frozen variable/global, or a place (index/field) inside one —
// a sub-value of a frozen aggregate shares the same immortal payload. A local
// name shadows a same-named frozen global: only the local's own mark counts.
func (s *frozenFunc) isF(fr map[string]bool, e Expr) bool {
	if e == nil {
		return false
	}
	if frozenCallee(e) {
		return true
	}
	if r, ok := frozenRoot(e); ok {
		return fr[r] || (!s.locals[r] && s.fa.globals[r])
	}
	return false
}

// isFW is isF widened with the may-be-frozen fact: the value is frozen on at
// least one path, so a write through it must still be rejected.
func (s *frozenFunc) isFW(fr map[string]bool, e Expr) bool {
	if s.isF(fr, e) {
		return true
	}
	_, ok := s.rootFrozen(fr, e)
	return ok
}

// rootFrozen reports whether a place expression's root variable is frozen.
func (s *frozenFunc) rootFrozen(fr map[string]bool, e Expr) (string, bool) {
	r, ok := frozenRoot(e)
	if !ok {
		return "", false
	}
	if fr[r] || fr["?"+r] || (!s.locals[r] && s.fa.globals[r]) {
		return r, true
	}
	return "", false
}

func (s *frozenFunc) err(format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	if s.errSeen[msg] {
		return // loop rescans re-report the same site; one diagnostic is enough
	}
	s.errSeen[msg] = true
	s.fa.errs = append(s.fa.errs, msg)
}

// frozenWriteErr is the shared diagnostic for writes through a frozen value.
func (s *frozenFunc) frozenWriteErr(what, root string) {
	s.err("freeze: %s through frozen `%s` in `%s` — it is shared read-only across goroutines; copy() it first if you need a private mutable value", what, root, s.fn)
}

// freezeBindErr rejects binding a name that a lifted lambda already writes
// through a capture: the closure can outlive the freeze() call and mutate the
// shared payload, and earlier `go` sites may already hold it.
func (s *frozenFunc) freezeBindErr(name string) {
	s.fa.pendingBinds = append(s.fa.pendingBinds, pendingBind{s.fn, name})
}

// bindFrozenVal applies the post-assignment frozen fact for one target name,
// given the RHS's frozenness already evaluated (MultiAssign evaluates every
// RHS before any destination is rebound, so `x, y = y, x` reads the pre-swap
// marks for both).
func (s *frozenFunc) bindFrozenVal(fr map[string]bool, name string, frozen bool) {
	if name == "_" {
		return
	}
	if s.locals[name] {
		setF(fr, name, frozen)
		if frozen {
			s.freezeBindErr(name)
		}
		return
	}
	if s.fa.globals[name] {
		// rebinding a frozen global to a mutable value would leave every
		// earlier sharer reading a payload the new value can still alias —
		// refuse; freeze() the new value too if sharing is intended.
		if !frozen {
			s.err("freeze: cannot rebind frozen global `%s` to a mutable value — freeze() the new value or use a different global", name)
		}
		return
	}
	// not bound in this function: an undeclared name the type checker will
	// reject, or (inside a lifted lambda's own scan) nothing — captures are
	// params, hence locals. No fact to record.
}

// bindFrozen evaluates the RHS frozenness, then binds — the single-target
// form of bindFrozenVal.
func (s *frozenFunc) bindFrozen(fr map[string]bool, name string, val Expr) {
	s.bindFrozenVal(fr, name, s.isF(fr, val))
	s.bindMay(fr, name, val)
}

// mayAlias reports whether e may hold a frozen payload without being the
// frozen value itself: a container literal holding one, append(.., frozen), or
// a call whose result can alias a frozen argument or a frozen global (#967).
// Such values stay COPIED at `go` sites (only the definite mark elides the
// copy) but writes through them are rejected like writes through the original.
func (s *frozenFunc) mayAlias(fr map[string]bool, e Expr) bool {
	if s.isFW(fr, e) {
		return true
	}
	al := map[string]bool{}
	for k, v := range fr {
		if v {
			al[strings.TrimPrefix(k, "?")] = true
		}
	}
	return carries(e, al, s.locals, s.fa, map[string]bool{})
}

// bindMay records the may-alias fact for a name just bound to val; a
// non-frozen global receiving an aliased value is rejected outright.
func (s *frozenFunc) bindMay(fr map[string]bool, name string, val Expr) {
	if name == "_" || !s.mayAlias(fr, val) {
		return
	}
	if s.locals[name] {
		if !fr[name] {
			fr["?"+name] = true
		}
		s.freezeBindErr(name)
		return
	}
	if !s.fa.globals[name] {
		s.err("freeze: a value aliasing a frozen payload is stored into package global `%s` in `%s` — the global is mutable, so writes through it would hit shared memory; store copy() instead", name, s.fn)
	}
}

// storeMay handles `c[i] = v` / `c.f = v`: when v aliases a frozen payload the
// container c now does too.
func (s *frozenFunc) storeMay(fr map[string]bool, target Expr, val Expr) {
	if !s.mayAlias(fr, val) {
		return
	}
	r, ok := frozenRoot(target)
	if !ok {
		return
	}
	if s.locals[r] {
		if !fr[r] {
			fr["?"+r] = true
		}
		return
	}
	if !s.fa.globals[r] {
		s.err("freeze: a value aliasing a frozen payload is stored into package global `%s` in `%s` — store copy() instead", r, s.fn)
	}
}

// calleeWritesFrozen checks every arg of a call/go against the callee's access
// summary: a write through a parameter that aliases a frozen value is a race
// waiting to happen, so it is a compile error.
func (s *frozenFunc) calleeWritesFrozen(fr map[string]bool, callee string, args []Expr, site string) {
	// Cheap gate first: only a call that actually receives a frozen value can
	// violate the contract, and only then is the access summary worth building.
	hasFrozen := false
	for _, a := range args {
		if s.isFW(fr, a) {
			hasFrozen = true
			break
		}
	}
	if !hasFrozen {
		return
	}
	accs, ok := s.fa.accessSum()[callee]
	if !ok {
		return // builtin, extern, or unknown: no summary to violate
	}
	decl := s.fa.funcDecl(callee)
	for i, a := range args {
		if !s.isFW(fr, a) {
			continue
		}
		root := ""
		if r, ok := frozenRoot(a); ok {
			root = r
		} else if frozenCallee(a) {
			root = "the freeze() result"
		}
		// accessSummary ignores calls through function values, so also ask the
		// conservative write scan: a parameter handed to an unknown callee
		// (`f(s)` with f a func value) counts as written, transitively.
		if decl != nil && i < len(decl.Params) && captureWritten(decl, decl.Params[i], s.fa, map[string]bool{}) {
			s.err("freeze: `%s` may write through its parameter (directly or via a function value it calls), which aliases frozen `%s` passed at %s — pass copy(%s) or keep the value mutable", callee, root, site, root)
			return
		}
		for _, ca := range accs {
			if ca.idx == i && ca.write {
				s.err("freeze: `%s` writes through its parameter, which aliases frozen `%s` passed at %s — pass copy(%s) or keep the value mutable", callee, root, site, root)
				return
			}
		}
	}
}

// scan walks a statement list in order, threading the frozen-var map. It
// returns the map state after the list (branch bodies merge with AND).
func (s *frozenFunc) scan(ss []Stmt, fr map[string]bool) map[string]bool {
	for _, st := range ss {
		fr = s.scanStmt(st, fr)
	}
	return fr
}

func (s *frozenFunc) scanStmt(st Stmt, fr map[string]bool) map[string]bool {
	switch t := st.(type) {
	case *AssignStmt:
		s.expr(fr, t.Val)
		s.bindFrozen(fr, t.Name, t.Val)
	case *MultiAssign:
		for _, e := range t.Rhs {
			s.expr(fr, e)
		}
		if len(t.Rhs) == len(t.Names) {
			vals := make([]bool, len(t.Rhs))
			for i, e := range t.Rhs {
				vals[i] = s.isF(fr, e)
			}
			may := make([]bool, len(t.Rhs))
			for i, e := range t.Rhs {
				may[i] = s.mayAlias(fr, e)
			}
			for i, n := range t.Names {
				s.bindFrozenVal(fr, n, vals[i])
				if may[i] {
					s.bindMay(fr, n, t.Rhs[i])
				}
			}
		} else {
			may := false
			for _, e := range t.Rhs {
				may = may || s.mayAlias(fr, e)
			}
			for _, n := range t.Names {
				if n != "_" {
					setF(fr, n, false)
					if may && s.locals[n] {
						fr["?"+n] = true
						s.freezeBindErr(n)
					}
				}
			}
		}
	case *IndexAssign:
		if r, ok := s.rootFrozen(fr, t.Target); ok {
			s.frozenWriteErr("write", r)
		}
		s.expr(fr, t.Target.Idx)
		s.expr(fr, t.Val)
		s.storeMay(fr, t.Target, t.Val)
	case *FieldAssign:
		if r, ok := s.rootFrozen(fr, t.Target); ok {
			s.frozenWriteErr("write", r)
		}
		s.expr(fr, t.Val)
		s.storeMay(fr, t.Target, t.Val)
	case *SendStmt:
		s.expr(fr, t.Ch)
		s.expr(fr, t.Val)
	case *GoStmt:
		flags := make([]bool, len(t.Call.Args))
		capFlags := map[int][]bool{}
		for i, a := range t.Call.Args {
			s.expr(fr, a)
			flags[i] = s.isF(fr, a)
			if mc, ok := a.(*MakeClosure); ok {
				cf := make([]bool, len(mc.Captures))
				for ci, cap := range mc.Captures {
					cf[ci] = fr[cap] || (!s.locals[cap] && s.fa.globals[cap])
				}
				capFlags[i] = cf
			}
		}
		// A go-site inside a loop body is scanned once per fixpoint round;
		// AND-merge so an argument is shared only when frozen on EVERY
		// iteration, not just the first.
		if old, ok := s.fa.goArgs[t]; ok {
			for i := range flags {
				flags[i] = flags[i] && old[i]
			}
		}
		s.fa.goArgs[t] = flags
		if len(capFlags) > 0 {
			if s.fa.goCapFrozen[t] == nil {
				s.fa.goCapFrozen[t] = map[int][]bool{}
			}
			for i, cf := range capFlags {
				if old, ok := s.fa.goCapFrozen[t][i]; ok {
					for ci := range cf {
						cf[ci] = cf[ci] && old[ci]
					}
				}
				s.fa.goCapFrozen[t][i] = cf
			}
		}
		s.calleeWritesFrozen(fr, t.Call.Callee, t.Call.Args, "the `go` site")
	case *IfStmt:
		s.expr(fr, t.Cond)
		frThen := s.scan(t.Then, cloneFrozen(fr))
		frElse := s.scan(t.Else, cloneFrozen(fr))
		return mergeFrozen(frThen, frElse)
	case *WhileStmt:
		s.expr(fr, t.Cond)
		return s.scanLoop(t.Body, fr, nil)
	case *RangeStmt:
		s.expr(fr, t.X)
		fv := s.isF(fr, t.X)
		return s.scanLoop(t.Body, fr, func(head map[string]bool) {
			_, mayF := s.rootFrozen(fr, t.X)
			mayF = mayF && !fv
			if t.Key != "" && t.Key != "_" {
				setF(head, t.Key, fv)
				head["?"+t.Key] = mayF
			}
			if t.Val != "" && t.Val != "_" {
				setF(head, t.Val, fv)
				head["?"+t.Val] = mayF
			}
		})
	case *SelectStmt:
		// case channel operands and send values are evaluated in the incoming
		// state (a select does not sequence its cases); bodies merge AND-wise.
		// A receive binding gets a FRESH private copy — the frozen mark does
		// not survive a channel receive, so the binding starts unfrozen even
		// when it reuses an existing local's name.
		for i := range t.Cases {
			sc := &t.Cases[i]
			if sc.RecvCh != nil {
				s.expr(fr, sc.RecvCh)
			} else {
				s.expr(fr, sc.SendCh)
				s.expr(fr, sc.SendVal)
			}
		}
		outs := []map[string]bool{}
		for i := range t.Cases {
			sc := &t.Cases[i]
			bfr := cloneFrozen(fr)
			if sc.RecvCh != nil {
				if sc.Name != "" && sc.Name != "_" {
					setF(bfr, sc.Name, false)
				}
				if sc.OkName != "" && sc.OkName != "_" {
					setF(bfr, sc.OkName, false)
				}
			}
			outs = append(outs, s.scan(sc.Body, bfr))
		}
		if t.HasDefault {
			outs = append(outs, s.scan(t.Default, cloneFrozen(fr)))
		} else {
			outs = append(outs, cloneFrozen(fr)) // no case may fire: state unchanged
		}
		out := outs[0]
		for _, o := range outs[1:] {
			out = mergeFrozen(out, o)
		}
		return out
	case *ArenaStmt:
		return s.scan(t.Body, fr)
	case *ExprStmt:
		s.expr(fr, t.X)
	case *ReturnStmt:
		for _, e := range t.Vals {
			s.expr(fr, e)
		}
	}
	return fr
}

// scanLoop scans a loop body to a frozen-facts fixpoint: the head state is
// AND-merged with each iteration's output until it stops shrinking (it can
// only lose frozen marks, so this terminates), and go-site flags recorded
// inside AND-merge across rounds. Without this, `go f(x); x = mutable` in a
// loop would keep the first iteration's share-the-pointer decision for a
// value that is mutable on later iterations. The bound is the number of
// bindable names plus one — each round that changes anything removes at least
// one frozen mark, so this always reaches the fixpoint.
func (s *frozenFunc) scanLoop(body []Stmt, fr map[string]bool, bind func(map[string]bool)) map[string]bool {
	head := cloneFrozen(fr)
	if bind != nil {
		bind(head)
	}
	for i := 0; i <= len(s.locals)+1; i++ {
		out := s.scan(body, cloneFrozen(head))
		merged := mergeFrozen(head, out)
		if frozenEq(merged, head) {
			break
		}
		head = merged
	}
	// Post-loop state: what is frozen on EVERY way out — the pre-loop state
	// (zero iterations) AND-merged with the fixpoint head (which already ANDs
	// every iteration's output). Loop bindings do not escape: merging with
	// the pre-bind fr drops them.
	return mergeFrozen(fr, head)
}

// expr scans expressions for contract violations (writes through frozen
// values, frozen args passed to writing callees).
func (s *frozenFunc) expr(fr map[string]bool, e Expr) {
	switch t := e.(type) {
	case nil:
		return
	case *Call:
		// append/delete write through their container argument.
		if len(t.Args) > 0 {
			switch t.Callee {
			case "append":
				if r, ok := s.rootFrozen(fr, t.Args[0]); ok {
					s.frozenWriteErr("append in place", r)
				}
			case "delete":
				if r, ok := s.rootFrozen(fr, t.Args[0]); ok {
					s.frozenWriteErr("delete", r)
				}
			}
		}
		if s.locals[t.Callee] && s.fa.funcDecl(t.Callee) == nil {
			// call through a local function value: unknown callee
			for _, a := range t.Args {
				if s.isFW(fr, a) {
					s.err("freeze: a frozen value is passed to function value `%s` in `%s` — the callee is unknown and may write through it; call a named function or pass copy()", t.Callee, s.fn)
					break
				}
			}
		}
		s.calleeWritesFrozen(fr, t.Callee, t.Args, "the call")
		for _, a := range t.Args {
			s.expr(fr, a)
		}
	case *CallValue:
		for _, a := range t.Args {
			if s.isFW(fr, a) {
				s.err("freeze: a frozen value is passed to a function value in `%s` — the callee is unknown and may write through it; call a named function or pass copy()", s.fn)
			}
			s.expr(fr, a)
		}
		s.expr(fr, t.Fn)
	case *MakeClosure:
		s.fa.closureSites = append(s.fa.closureSites, closureSite{s.fn, t})
		// A closure that WRITES a captured variable poisons the variable's
		// frozen mark NOW: the closure may be invoked any time after this
		// point, so every later hand-off must fall back to copying. (Globals
		// are never captured — a lambda references them directly and the
		// per-function scan already rejects writes to frozen globals.)
		if fn := s.fa.lambdas[t.FuncName]; fn != nil {
			for _, cap := range t.Captures {
				if fr[cap] && captureWritten(fn, cap, s.fa, map[string]bool{}) {
					fr[cap] = false
				}
			}
		}
	case *Index:
		s.expr(fr, t.X)
		s.expr(fr, t.Idx)
	case *FieldAccess:
		s.expr(fr, t.X)
	case *SliceExpr:
		s.expr(fr, t.X)
		if t.Lo != nil {
			s.expr(fr, t.Lo)
		}
		if t.Hi != nil {
			s.expr(fr, t.Hi)
		}
	case *StructLit:
		for _, v := range t.Vals {
			s.expr(fr, v)
		}
	case *SliceLit:
		for _, v := range t.Elems {
			s.expr(fr, v)
		}
	case *FuncLit:
		// unreachable post-lift (lambdas are MakeClosure by check time), but
		// keep the scan total for hand-built ASTs in tests.
		saved := s.locals
		s.locals = localNames(t.Params, t.Body)
		s.scan(t.Body, cloneFrozen(fr))
		s.locals = saved
	case *Unary:
		s.expr(fr, t.X)
	case *Binary:
		s.expr(fr, t.L)
		s.expr(fr, t.R)
	case *Recv:
		s.expr(fr, t.Ch)
	}
}

// captureWritten reports whether the lifted lambda fn writes through the
// capture param `name` — its boxed env cell, shared by reference with the
// enclosing scope. Direct rebinds and index/field writes count, as do
// append/delete on the container and writes a callee performs through a
// parameter the capture is passed to (via the access summary). Nested
// closures that re-capture the same name are followed. `name` doubles as the
// leading param name inside fn (lift() copies capture names into Params).
func captureWritten(fn *FuncDecl, name string, fa *frozenAnalysis, seen map[string]bool) bool {
	if fn == nil || seen[fn.Name+"\x00"+name] {
		return false
	}
	seen[fn.Name+"\x00"+name] = true

	locals := localNames(fn.Params, fn.Body)
	// al = every local that may alias the payload `name` refers to (#967):
	// `x := d`, `Box{d: d}`, `for _, r := range d`, `y := id(d)`, a container
	// stored into. A write through ANY of them is a write through `name`.
	al := aliasSet(fn, name, fa, seen)
	var wexpr func(e Expr) bool
	wexpr = func(e Expr) bool {
		switch t := e.(type) {
		case nil:
			return false
		case *Call:
			if locals[t.Callee] && fa.funcDecl(t.Callee) == nil {
				// `f(x)` where f is a local/param function VALUE: an unknown
				// callee that may write through anything it is given.
				for _, a := range t.Args {
					if r, ok := frozenRoot(a); ok && al[r] {
						return true
					}
				}
			}
			if len(t.Args) > 0 {
				switch t.Callee {
				case "append", "delete":
					if r, ok := frozenRoot(t.Args[0]); ok && al[r] {
						return true
					}
				}
			}
			for j, a := range t.Args {
				// any expression that may carry the payload counts, not just
				// the bare capture: `x := d; inner(x)`, `inner(id(d))` (#969 H2)
				if !carries(a, al, locals, fa, seen) {
					continue
				}
				for _, ca := range fa.accessSum()[t.Callee] {
					if ca.idx == j && ca.write {
						return true
					}
				}
				// a known callee that forwards the parameter to a function
				// value is invisible to accessSummary — follow it.
				if cd := fa.funcDecl(t.Callee); cd != nil && j < len(cd.Params) && captureWritten(cd, cd.Params[j], fa, seen) {
					return true
				}
			}
			for _, a := range t.Args {
				if wexpr(a) {
					return true
				}
			}
			return false
		case *CallValue:
			// an unknown callee may write through anything it is given
			for _, a := range t.Args {
				if r, ok := frozenRoot(a); ok && al[r] {
					return true
				}
				if wexpr(a) {
					return true
				}
			}
			return wexpr(t.Fn)
		case *MakeClosure:
			for _, c := range t.Captures {
				if al[c] {
					if nf := fa.lambdas[t.FuncName]; nf != nil && captureWritten(nf, c, fa, seen) {
						return true
					}
				}
			}
			return false
		case *Index:
			return wexpr(t.X) || wexpr(t.Idx)
		case *FieldAccess:
			return wexpr(t.X)
		case *SliceExpr:
			if wexpr(t.X) {
				return true
			}
			if t.Lo != nil && wexpr(t.Lo) {
				return true
			}
			return t.Hi != nil && wexpr(t.Hi)
		case *StructLit:
			for _, v := range t.Vals {
				if wexpr(v) {
					return true
				}
			}
			return false
		case *SliceLit:
			for _, v := range t.Elems {
				if wexpr(v) {
					return true
				}
			}
			return false
		case *FuncLit:
			return false // unreachable post-lift
		case *Unary:
			return wexpr(t.X)
		case *Binary:
			return wexpr(t.L) || wexpr(t.R)
		case *Recv:
			return wexpr(t.Ch)
		}
		return false
	}

	var stmtsWrite func(ss []Stmt) bool
	var wstmt func(st Stmt) bool
	wstmt = func(st Stmt) bool {
		switch t := st.(type) {
		case *AssignStmt:
			// any assignment to the capture name writes its box — `:=` can
			// redeclare into the same slot, `=` writes it directly
			if t.Name == name {
				return true
			}
			if !locals[t.Name] && carries(t.Val, al, locals, fa, seen) {
				return true // stored into a package global: escapes the analysis
			}
			return wexpr(t.Val)
		case *MultiAssign:
			for _, n := range t.Names {
				if n == name {
					return true
				}
			}
			for _, e := range t.Rhs {
				if wexpr(e) {
					return true
				}
			}
			return false
		case *IndexAssign:
			if r, ok := frozenRoot(t.Target); ok && al[r] {
				return true
			}
			return wexpr(t.Target.Idx) || wexpr(t.Val)
		case *FieldAssign:
			if r, ok := frozenRoot(t.Target); ok && al[r] {
				return true
			}
			return wexpr(t.Val)
		case *SendStmt:
			return wexpr(t.Ch) || wexpr(t.Val)
		case *GoStmt:
			return wexpr(t.Call)
		case *IfStmt:
			return wexpr(t.Cond) || stmtsWrite(t.Then) || stmtsWrite(t.Else)
		case *WhileStmt:
			return wexpr(t.Cond) || stmtsWrite(t.Body)
		case *RangeStmt:
			return wexpr(t.X) || stmtsWrite(t.Body)
		case *ArenaStmt:
			return stmtsWrite(t.Body)
		case *SelectStmt:
			for i := range t.Cases {
				sc := &t.Cases[i]
				if sc.RecvCh != nil {
					if wexpr(sc.RecvCh) {
						return true
					}
				} else if wexpr(sc.SendCh) || wexpr(sc.SendVal) {
					return true
				}
				if stmtsWrite(sc.Body) {
					return true
				}
			}
			return stmtsWrite(t.Default)
		case *ExprStmt:
			return wexpr(t.X)
		case *ReturnStmt:
			for _, e := range t.Vals {
				if wexpr(e) {
					return true
				}
			}
		}
		return false
	}
	stmtsWrite = func(ss []Stmt) bool {
		for _, s := range ss {
			if wstmt(s) {
				return true
			}
		}
		return false
	}
	return stmtsWrite(fn.Body)
}

// Checker accessors for codegen and the race checker.

// FrozenGoArg reports whether arg i of the go-call st holds a frozen value.
func (c *Checker) FrozenGoArg(st *GoStmt, i int) bool {
	flags := c.analyzeFrozen().goArgs[st]
	return i >= 0 && i < len(flags) && flags[i]
}

// FrozenGoCapture reports whether capture ci of closure arg i of st is frozen.
func (c *Checker) FrozenGoCapture(st *GoStmt, i, ci int) bool {
	m := c.analyzeFrozen().goCapFrozen[st]
	if m == nil {
		return false
	}
	flags := m[i]
	return ci >= 0 && ci < len(flags) && flags[ci]
}

// carries reports whether e may hold (a sub-value of) a payload that one of
// the names in `al` — or a frozen global — refers to.
func carries(e Expr, al, locals map[string]bool, fa *frozenAnalysis, seen map[string]bool) bool {
	switch t := e.(type) {
	case *Ident:
		return al[t.Name] || (!locals[t.Name] && fa.globals[t.Name])
	case *Index:
		return carries(t.X, al, locals, fa, seen)
	case *FieldAccess:
		return carries(t.X, al, locals, fa, seen)
	case *StructLit:
		for _, v := range t.Vals {
			if carries(v, al, locals, fa, seen) {
				return true
			}
		}
	case *SliceLit:
		for _, v := range t.Elems {
			if carries(v, al, locals, fa, seen) {
				return true
			}
		}
	case *MakeClosure:
		// a closure capturing an aliased name can hand it back when called
		// (#969 H1); the closure value itself is then an alias carrier.
		for _, c := range t.Captures {
			if al[c] {
				return true
			}
		}
	case *CallValue:
		if carries(t.Fn, al, locals, fa, seen) {
			return true
		}
		for _, a := range t.Args {
			if carries(a, al, locals, fa, seen) {
				return true
			}
		}
	case *Call:
		if al[t.Callee] && locals[t.Callee] {
			return true // call through an aliased/capturing function value
		}
		if t.Callee == "append" {
			for _, a := range t.Args {
				if carries(a, al, locals, fa, seen) {
					return true
				}
			}
			return false
		}
		cd := fa.funcDecl(t.Callee)
		if cd == nil {
			if locals[t.Callee] { // call through a function value: unknown
				for _, a := range t.Args {
					if carries(a, al, locals, fa, seen) {
						return true
					}
				}
			}
			return false
		}
		if returnsFrozenGlobal(cd, fa, seen) {
			return true
		}
		for j, a := range t.Args {
			if j < len(cd.Params) && carries(a, al, locals, fa, seen) && returnsParam(cd, cd.Params[j], fa, seen) {
				return true
			}
		}
	}
	return false
}

// frzWalk visits every statement of ss, nested bodies included.
func frzWalk(ss []Stmt, f func(Stmt)) {
	for _, st := range ss {
		f(st)
		switch t := st.(type) {
		case *IfStmt:
			frzWalk(t.Then, f)
			frzWalk(t.Else, f)
		case *WhileStmt:
			frzWalk(t.Body, f)
		case *RangeStmt:
			frzWalk(t.Body, f)
		case *ArenaStmt:
			frzWalk(t.Body, f)
		case *SelectStmt:
			for i := range t.Cases {
				frzWalk(t.Cases[i].Body, f)
			}
			frzWalk(t.Default, f)
		}
	}
}

// aliasSet computes, flow-insensitively, the locals of fn that may alias the
// payload `name` points to.
func aliasSet(fn *FuncDecl, name string, fa *frozenAnalysis, seen map[string]bool) map[string]bool {
	al := map[string]bool{name: true}
	locals := localNames(fn.Params, fn.Body)
	for changed := true; changed; {
		changed = false
		add := func(n string) {
			if n != "" && n != "_" && !al[n] {
				al[n] = true
				changed = true
			}
		}
		frzWalk(fn.Body, func(st Stmt) {
			switch t := st.(type) {
			case *AssignStmt:
				if locals[t.Name] && carries(t.Val, al, locals, fa, seen) {
					add(t.Name)
				}
			case *MultiAssign:
				if len(t.Rhs) == len(t.Names) {
					for i, n := range t.Names {
						if carries(t.Rhs[i], al, locals, fa, seen) {
							add(n)
						}
					}
				} else {
					for _, e := range t.Rhs {
						if carries(e, al, locals, fa, seen) {
							for _, n := range t.Names {
								add(n)
							}
						}
					}
				}
			case *IndexAssign:
				if carries(t.Val, al, locals, fa, seen) {
					if r, ok := frozenRoot(t.Target); ok {
						add(r)
					}
				}
			case *FieldAssign:
				if carries(t.Val, al, locals, fa, seen) {
					if r, ok := frozenRoot(t.Target); ok {
						add(r)
					}
				}
			case *RangeStmt:
				if carries(t.X, al, locals, fa, seen) {
					add(t.Key)
					add(t.Val)
				}
			}
		})
	}
	return al
}

// returnsParam reports whether fn may return (a sub-value of) its parameter p.
func returnsParam(fn *FuncDecl, p string, fa *frozenAnalysis, seen map[string]bool) bool {
	k := "ret\x00" + fn.Name + "\x00" + p
	if seen[k] {
		return false
	}
	seen[k] = true
	al := aliasSet(fn, p, fa, seen)
	locals := localNames(fn.Params, fn.Body)
	found := false
	frzWalk(fn.Body, func(st Stmt) {
		if r, ok := st.(*ReturnStmt); ok {
			for _, v := range r.Vals {
				if carries(v, al, locals, fa, seen) {
					found = true
				}
			}
		}
	})
	return found
}

// returnsFrozenGlobal reports whether fn may return a frozen global's payload.
func returnsFrozenGlobal(fn *FuncDecl, fa *frozenAnalysis, seen map[string]bool) bool {
	if len(fa.globals) == 0 {
		return false
	}
	k := "retg\x00" + fn.Name
	if seen[k] {
		return false
	}
	seen[k] = true
	al := aliasSet(fn, "", fa, seen)
	locals := localNames(fn.Params, fn.Body)
	found := false
	frzWalk(fn.Body, func(st Stmt) {
		if r, ok := st.(*ReturnStmt); ok {
			for _, v := range r.Vals {
				if carries(v, al, locals, fa, seen) {
					found = true
				}
			}
		}
	})
	return found
}
