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
// FFI pointer are the programmer's contract, like arena_reset().

import "fmt"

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
	// errs are the contract violations, one per write site.
	errs []string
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
	}
	// package globals: `var x = freeze(e)` freezes the global for every reader.
	for _, g := range c.prog.Globals {
		if frozenCallee(g.Init) {
			fa.globals[g.Name] = true
		} else if id, ok := g.Init.(*Ident); ok && fa.globals[id.Name] {
			fa.globals[g.Name] = true
		}
	}
	sum := accessSummary(c.prog)
	seen := map[*FuncDecl]bool{}
	for _, inst := range c.reps {
		f := c.instFn[inst]
		if f == nil || seen[f] {
			continue
		}
		seen[f] = true
		fs := &frozenFunc{fa: fa, sum: sum, fn: f.Name}
		fs.scan(f.Body, map[string]bool{})
	}
	c.frozen = fa
	return fa
}

// frozenFunc is one function's forward-scan context. `fr` maps a variable
// name to "definitely frozen at the current program point" and is threaded
// explicitly through every helper (branch scans would clobber a shared field).
type frozenFunc struct {
	fa  *frozenAnalysis
	sum map[string][]paramAcc
	fn  string
}

func cloneFrozen(m map[string]bool) map[string]bool {
	out := make(map[string]bool, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// mergeFrozen ANDs two branch outcomes: a var stays frozen only if it is
// frozen on EVERY path — the may-not-have-run direction is the safe one for a
// copy elision.
func mergeFrozen(a, b map[string]bool) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		if b[k] {
			out[k] = true
		}
	}
	return out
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
// a sub-value of a frozen aggregate shares the same immortal payload.
func (s *frozenFunc) isF(fr map[string]bool, e Expr) bool {
	if e == nil {
		return false
	}
	if frozenCallee(e) {
		return true
	}
	if r, ok := frozenRoot(e); ok {
		return fr[r] || s.fa.globals[r]
	}
	return false
}

// rootFrozen reports whether a place expression's root variable is frozen.
func (s *frozenFunc) rootFrozen(fr map[string]bool, e Expr) (string, bool) {
	r, ok := frozenRoot(e)
	if !ok {
		return "", false
	}
	if fr[r] || s.fa.globals[r] {
		return r, true
	}
	return "", false
}

func (s *frozenFunc) err(format string, args ...interface{}) {
	s.fa.errs = append(s.fa.errs, fmt.Sprintf(format, args...))
}

// frozenWriteErr is the shared diagnostic for writes through a frozen value.
func (s *frozenFunc) frozenWriteErr(what, root string) {
	s.err("freeze: %s through frozen `%s` in `%s` — it is shared read-only across goroutines; copy() it first if you need a private mutable value", what, root, s.fn)
}

// calleeWritesFrozen checks every arg of a call/go against the callee's access
// summary: a write through a parameter that aliases a frozen value is a race
// waiting to happen, so it is a compile error.
func (s *frozenFunc) calleeWritesFrozen(fr map[string]bool, callee string, args []Expr, site string) {
	accs, ok := s.sum[callee]
	if !ok {
		return // builtin, extern, or unknown: no summary to violate
	}
	for i, a := range args {
		if !s.isF(fr, a) {
			continue
		}
		root := ""
		if r, ok := frozenRoot(a); ok {
			root = r
		} else if frozenCallee(a) {
			root = "the freeze() result"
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
		fr[t.Name] = s.isF(fr, t.Val)
	case *MultiAssign:
		for _, e := range t.Rhs {
			s.expr(fr, e)
		}
		if len(t.Rhs) == len(t.Names) {
			for i, n := range t.Names {
				if n != "_" {
					fr[n] = s.isF(fr, t.Rhs[i])
				}
			}
		} else {
			for _, n := range t.Names {
				if n != "_" {
					fr[n] = false
				}
			}
		}
	case *IndexAssign:
		if r, ok := s.rootFrozen(fr, t.Target); ok {
			s.frozenWriteErr("write", r)
		}
		s.expr(fr, t.Target.Idx)
		s.expr(fr, t.Val)
	case *FieldAssign:
		if r, ok := s.rootFrozen(fr, t.Target); ok {
			s.frozenWriteErr("write", r)
		}
		s.expr(fr, t.Val)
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
					cf[ci] = fr[cap] || s.fa.globals[cap]
				}
				capFlags[i] = cf
			}
		}
		s.fa.goArgs[t] = flags
		if len(capFlags) > 0 {
			s.fa.goCapFrozen[t] = capFlags
		}
		s.calleeWritesFrozen(fr, t.Call.Callee, t.Call.Args, "the `go` site")
	case *IfStmt:
		s.expr(fr, t.Cond)
		frThen := s.scan(t.Then, cloneFrozen(fr))
		frElse := s.scan(t.Else, cloneFrozen(fr))
		return mergeFrozen(frThen, frElse)
	case *WhileStmt:
		s.expr(fr, t.Cond)
		bodyOut := s.scan(t.Body, cloneFrozen(fr))
		return mergeFrozen(fr, bodyOut)
	case *RangeStmt:
		s.expr(fr, t.X)
		rf := cloneFrozen(fr)
		fv := s.isF(fr, t.X)
		if t.Key != "" && t.Key != "_" {
			rf[t.Key] = fv
		}
		if t.Val != "" && t.Val != "_" {
			rf[t.Val] = fv
		}
		bodyOut := s.scan(t.Body, rf)
		return mergeFrozen(fr, bodyOut)
	case *SelectStmt:
		// case channel operands and send values are evaluated in the incoming
		// state (a select does not sequence its cases); bodies merge AND-wise.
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
			outs = append(outs, s.scan(t.Cases[i].Body, cloneFrozen(fr)))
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
		s.calleeWritesFrozen(fr, t.Callee, t.Args, "the call")
		for _, a := range t.Args {
			s.expr(fr, a)
		}
	case *CallValue:
		for _, a := range t.Args {
			s.expr(fr, a)
		}
		s.expr(fr, t.Fn)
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
		s.scan(t.Body, cloneFrozen(fr))
	case *Unary:
		s.expr(fr, t.X)
	case *Binary:
		s.expr(fr, t.L)
		s.expr(fr, t.R)
	case *Recv:
		s.expr(fr, t.Ch)
	}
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
