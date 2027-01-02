package main

// arena_check.go — compile-time arena escape analysis (ARENA001).
//
// An `arena { }` block reclaims everything allocated inside it in bulk when the block ends
// (codegen swaps a fresh arena in, runs the body, then frees the whole chain). That is sound
// ONLY if nothing allocated inside the block is still reachable afterwards — otherwise the
// surviving reference dangles into freed memory. Until now that "nothing escapes" contract was
// the machine-author's word (see the ArenaStmt doc comment); this proves it.
//
// The analysis is conservative where it looks, and advisory: a location it cannot prove safe is
// reported as ARENA001 (phase "arena"), naming the escaping assignment. A clean result is not a
// proof (see the limits in arena_store.go).
//
// Taint tracks PROVENANCE: taint originates only from values ALLOCATED INSIDE the block (string
// concatenation, a heap-returning call, a slice literal, …) and propagates variable→variable.
// Pre-existing values — parameters, variables declared outside the block, globals — are not
// tainted, so passing them out is correctly safe. The crux of precision is a result-kind gate:
// a value can carry arena memory only if its own result kind is heap-carrying, so `len(s)` (a
// KInt) does not escape even though it consumes an arena string — which keeps the canonical
// accumulator `total = total + len(s)` clean.
//
// Scope: this file judges the assignments written in the block itself; arena_store.go adds
// stores made by callees and closures, through second names, and over channels. Channel sends of
// plain data are NOT escapes: the
// runtime deep-copies values crossing a channel (string freeze/thaw + JSON ser/des for
// aggregates), so the receiver never observes the arena buffer. Struct-field granularity is
// coarse (a struct built from any tainted field is tainted).

import "sort"

type arenaFinding struct {
	Decl   string // enclosing function
	Code   string // ARENA001
	Detail string // human-readable escaping-site message
}

func (af arenaFinding) toDiagnostic() Diagnostic {
	return Diagnostic{
		Severity: "warning", // advisory: an escape finding never fails check/build
		Phase:    "arena",
		Code:     af.Code,
		Message:  af.Detail,
	}
}

// arenaHeapKind reports whether a slot's kind carries a pointer into an arena (so a value of
// that kind, freshly allocated, would dangle after the block's reclamation). KFunc is included
// because a closure value can hold arena memory through a captured variable (see the
// *MakeClosure case in carriesArena): its captures are read at the make site (inside the block)
// and stored in the closure's block-outliving environment.
//
// narrow leaves out a struct whose only pointers are strings or bytes. It is used
// for a global the runtime copies into, where this warning did not fire before.
func arenaHeapKind(c *Checker, slot int, narrow bool) bool {
	switch c.kindOf(slot) {
	case KString, KSlice, KBytes, KMap, KFunc, KChan:
		return true
	case KStruct:
		if narrow {
			return typeSharesHeap(c, c.sname[c.find(slot)], 0) || arenaTypeHasChan(c, slot, 0)
		}
		// a string or bytes field is a pointer into the arena just as a slice is
		copied, bare := asHolds(c, slot, 0)
		return copied || bare
	}
	return false
}

// arenaTypeHasChan reports whether a value of this slot's type can carry a channel
// pointer — directly (chan T) or nested inside a struct field, slice element, or
// map key/value. Channels are the one heap kind a channel send or go-argument does
// NOT deep-copy (the runtime copies strings/slices/maps across those boundaries,
// but a chan is a bare mfl_chan*), so an arena-allocated channel crossing either
// one dangles when the block is reclaimed (#740).
func arenaTypeHasChan(c *Checker, slot int, depth int) bool {
	if depth > 8 {
		return false
	}
	r := c.find(slot)
	switch c.kind[r] {
	case KChan:
		return true
	case KSlice:
		if c.elem[r] >= 0 {
			return arenaTypeHasChan(c, c.elem[r], depth+1)
		}
	case KMap:
		if c.mkey[r] >= 0 && arenaTypeHasChan(c, c.mkey[r], depth+1) {
			return true
		}
		if c.mval[r] >= 0 {
			return arenaTypeHasChan(c, c.mval[r], depth+1)
		}
	case KStruct:
		if td := c.structs[c.sname[r]]; td != nil {
			for _, f := range td.Fields {
				if fs, err := c.typeSlot(f.Type); err == nil && arenaTypeHasChan(c, fs, depth+1) {
					return true
				}
			}
		}
	}
	return false
}

// arenaPlaceString encodes an assignable place as a path string: a bare variable is its name,
// a field access appends ".field", an index appends "#" (all indices of a container share one
// key). ok=false for a place not rooted in a plain variable. This is the taint key: tracking
// taint per place (not per whole variable) lets a field-assign of arena memory into an inner
// struct taint just that field, so escaping the struct is caught while extracting a different,
// clean field is not.
func arenaPlaceString(e Expr) (string, bool) {
	switch t := e.(type) {
	case *Ident:
		return t.Name, true
	case *FieldAccess:
		if p, ok := arenaPlaceString(t.X); ok {
			return p + "." + t.Name, true
		}
	case *Index:
		if p, ok := arenaPlaceString(t.X); ok {
			return p + "#", true
		}
	case *SliceExpr:
		if p, ok := arenaPlaceString(t.X); ok {
			return p + "#", true
		}
	}
	return "", false
}

// arenaIsPrefixPath reports whether path a is an ancestor-or-equal of path b — a == b, or b
// continues a at a place boundary (a ".field" or "#" step). Delimiter-aware so "p" is an
// ancestor of "p.items" and "p#" but not of "ptr".
func arenaIsPrefixPath(a, b string) bool {
	if len(a) > len(b) || b[:len(a)] != a {
		return false
	}
	if len(a) == len(b) {
		return true
	}
	c := b[len(a)]
	return c == '.' || c == '#'
}

// detectArenaEscapes returns one finding per arena block from which an allocated value escapes.
func detectArenaEscapes(prog *Program, c *Checker) []arenaFinding {
	// Nothing to do (and no summary to compute) unless the program uses an arena.
	hasArena := false
	for _, f := range prog.Funcs {
		arenaFindEach(f.Body, func(*ArenaStmt) { hasArena = true })
	}
	hasReset := false
	for _, f := range prog.Funcs {
		arenaFindCall(f.Body, "arena_reset", func() { hasReset = true })
	}
	if !hasArena && !hasReset {
		return nil
	}
	retProv := computeRetProv(prog, c) // interprocedural return-provenance summary
	// Which globals does calling f fill with memory it allocated? (#539) Without
	// this, `arena { build() }` where build() does `g = out` is invisible: the
	// assignment is one stack frame deeper than the block.
	globalWrites := computeGlobalWrites(prog, c, retProv)

	var out []arenaFinding
	seen := map[string]bool{} // dedup per (function, detail)
	if hasReset {
		out = append(out, detectArenaResetHazards(prog, c, retProv, globalWrites)...)
	}
	for _, inst := range c.reps {
		f := c.instFn[inst]
		if f == nil {
			continue
		}
		arenaFindEach(f.Body, func(a *ArenaStmt) {
			inner := arenaInnerDeclared(a.Body)
			// taint is keyed by PLACE path ("p", "p.items", "p#"), not by whole variable, so a
			// field/element holding arena memory is tracked at that granularity.
			tainted := map[string]bool{}
			// placeCarries: does any tainted place lie on the same chain as `path`? A tainted
			// ancestor means the whole value is arena (reading a sub-part carries); a tainted
			// descendant means some part is arena (reading the whole value carries).
			placeCarries := func(path string) bool {
				for k := range tainted {
					if arenaIsPrefixPath(k, path) || arenaIsPrefixPath(path, k) {
						return true
					}
				}
				return false
			}
			// setPlace assigns `path` wholesale: drop `path` and every descendant (they are
			// replaced), then re-taint `path` if the new value carries arena memory. Ancestors and
			// siblings are untouched (assigning p.a says nothing about p.b or p as a whole).
			setPlace := func(path string, tv bool) {
				for k := range tainted {
					if arenaIsPrefixPath(path, k) {
						delete(tainted, k)
					}
				}
				if tv {
					tainted[path] = true
				}
			}

			// narrow is set while judging a value stored into a copied global
			narrow := false
			var carriesArena func(e Expr) bool
			carriesArena = func(e Expr) bool {
				// result-kind gate: only a heap-carrying result can hold arena memory
				if slot, ok := c.nodeSlot[inst][e]; ok && !arenaHeapKind(c, slot, narrow) {
					return false
				}
				switch t := e.(type) {
				case *Ident:
					return placeCarries(t.Name) // params/outer/globals are pre-existing, never tainted
				case *Binary:
					return true // a heap-kind binary is a string concatenation — allocated here
				case *Call:
					// escape(x) copies x into the ENCLOSING arena before this block is
					// reclaimed, so its result provably outlives the block: it is the one
					// sanctioned way to carry an answer out (codegen emits mfl_escape_*).
					if t.Callee == "escape" {
						return false
					}
					// interprocedural: the call carries arena memory only if the callee allocates
					// fresh heap, or passes through an argument that is itself arena-tainted
					cs := retProv[t.Callee]
					if cs == nil {
						return true // builtin / unknown callee: conservatively a fresh allocation
					}
					if cs.fresh {
						return true
					}
					for i := range cs.pass {
						if i < len(t.Args) && carriesArena(t.Args[i]) {
							return true
						}
					}
					return false
				case *SliceLit:
					return true
				case *SliceExpr:
					return true // mfl_subslice always allocates a fresh copy
				case *MakeChan:
					return true // inside an arena block the header is arena-allocated (#740)
				case *MakeSlice, *MakeMap:
					return !narrow
				case *Recv:
					// the receiver gets its own copy, except of a channel or closure
					if narrow {
						return false
					}
					if slot, ok := c.nodeSlot[inst][e]; ok {
						copied, _ := asHolds(c, slot, 0)
						return copied
					}
					return false
				case *MakeClosure:
					// a closure created here dangles if it captures a variable that currently
					// holds arena memory: the capture is read at this make site (inside the
					// block) but lives on in the closure's malloc'd, block-outliving environment,
					// so calling the closure after the block reads freed arena memory. (The
					// closure's own env is stable; it is the captured VALUE that dangles.)
					for _, cap := range t.Captures {
						if placeCarries(cap) {
							return true
						}
					}
					return false
				case *StructLit:
					for _, v := range t.Vals {
						if carriesArena(v) {
							return true
						}
					}
					return false
				case *Index:
					if p, ok := arenaPlaceString(t); ok {
						return placeCarries(p)
					}
					return carriesArena(t.X)
				case *FieldAccess:
					if p, ok := arenaPlaceString(t); ok {
						return placeCarries(p)
					}
					return carriesArena(t.X)
				case *Unary:
					return carriesArena(t.X)
				}
				return false
			}
			// closureCaps records, per local variable, the capture list of the
			// MakeClosure most recently assigned to it — a func-typed local's
			// captures are invisible at a `go f()` / `ch <- f` use site.
			closureCaps := map[string][]string{}
			chanCaps := func(caps []string) bool {
				for _, cap := range caps {
					if slot, ok := c.vars[inst][cap]; ok &&
						arenaTypeHasChan(c, slot, 0) && placeCarries(cap) {
						return true
					}
				}
				return false
			}
			// chanCarrier reports whether e would smuggle an arena-allocated
			// CHANNEL across a boundary the runtime cannot deep-copy — a `go`
			// argument, a channel send, a select send case (#740). A func-typed
			// value is checked through the captures of the closure most recently
			// assigned to it. Strings, slices and maps cross safely (freeze/thaw,
			// JSON round-trip), but a chan value is a raw mfl_chan* that dangles
			// once the block reclaims the header.
			chanCarrier := func(e Expr) bool {
				if mc, ok := e.(*MakeClosure); ok {
					return chanCaps(mc.Captures)
				}
				if id, ok := e.(*Ident); ok {
					if slot, ok2 := c.vars[inst][id.Name]; ok2 && c.kindOf(slot) == KFunc {
						return chanCaps(closureCaps[id.Name])
					}
				}
				if !carriesArena(e) {
					return false
				}
				slot, ok := c.nodeSlot[inst][e]
				return ok && arenaTypeHasChan(c, slot, 0)
			}
			// chanPlace names the escaping value for the message, when it is a
			// plain variable/field place.
			chanPlace := func(e Expr) string {
				if p, ok := arenaPlaceString(e); ok {
					return "`" + p + "`"
				}
				return "a channel"
			}
			flag := func(code, detail string) {
				key := f.Name + "\x00" + code + "\x00" + detail
				if seen[key] {
					return
				}
				seen[key] = true
				out = append(out, arenaFinding{Decl: f.Name, Code: code, Detail: detail})
			}
			// into judges a value stored into name or something inside it
			into := func(name string, v Expr) bool {
				narrow = !inner[name] && arenaCopiedGlobal(c, inst, name)
				tv := carriesArena(v)
				narrow = false
				return tv
			}
			var scan func(body []Stmt)
			scan = func(body []Stmt) {
				for _, s := range body {
					switch st := s.(type) {
					case *AssignStmt:
						if mc, ok := st.Val.(*MakeClosure); ok {
							closureCaps[st.Name] = mc.Captures
						} else {
							delete(closureCaps, st.Name)
						}
						tv := into(st.Name, st.Val)
						if inner[st.Name] {
							setPlace(st.Name, tv) // propagate within the block
						} else if tv {
							flag("ARENA001", "`"+st.Name+"` outlives this arena block but is assigned a value allocated inside it — it dangles after the block's memory is reclaimed")
						}
					case *MultiAssign:
						for i, n := range st.Names {
							var v Expr
							if len(st.Rhs) == len(st.Names) {
								v = st.Rhs[i]
							} else if len(st.Rhs) == 1 {
								v = st.Rhs[0]
							}
							if mc, ok := v.(*MakeClosure); ok {
								closureCaps[n] = mc.Captures
							} else {
								delete(closureCaps, n)
							}
							tv := v != nil && into(n, v)
							if inner[n] {
								setPlace(n, tv)
							} else if tv {
								flag("ARENA001", "`"+n+"` outlives this arena block but is assigned a value allocated inside it — it dangles after the block's memory is reclaimed")
							}
						}
					case *ExprStmt:
						// A call whose callee assigns a global memory it allocated: the
						// store happens inside this block, so the global dangles once the
						// block is reclaimed — the interprocedural half of ARENA001 (#539).
						if call, ok := st.X.(*Call); ok {
							for _, g := range arenaCallWrites(call.Callee, globalWrites) {
								flag("ARENA001", "`"+g+"` outlives this arena block but `"+call.Callee+"()` assigns it a value allocated inside it — it dangles after the block's memory is reclaimed")
							}
						}
					case *ReturnStmt:
						// ARENA002: ANY return inside an arena block is a control-flow bug — the
						// generated code returns before the block's `mfl_arena_cur = _sp; arena_free`
						// cleanup, so it leaks the block's allocations AND leaves the current-arena
						// pointer dangling into the freed stack frame (later allocations are UB).
						// Independent of the returned value; false-positive-free.
						flag("ARENA002", "a `return` inside this arena block skips the block's cleanup — the block's memory is leaked and the current-arena pointer is left dangling (later allocations corrupt); move the `return` after the arena block")
					case *IndexAssign:
						if r, _, ok := placeOf(st.Target); ok {
							if inner[r] {
								// an inner container gains arena memory at this element — taint that
								// place so escaping the whole container later is caught.
								if p, ok2 := arenaPlaceString(st.Target); ok2 {
									setPlace(p, carriesArena(st.Val))
								}
							} else if into(r, st.Val) {
								flag("ARENA001", "`"+r+"` outlives this arena block but is stored an element allocated inside it — it dangles after the block's memory is reclaimed")
							}
						}
					case *FieldAssign:
						if r, _, ok := placeOf(st.Target); ok {
							if inner[r] {
								if p, ok2 := arenaPlaceString(st.Target); ok2 {
									setPlace(p, carriesArena(st.Val))
								}
							} else if into(r, st.Val) {
								flag("ARENA001", "`"+r+"` outlives this arena block but is stored a field allocated inside it — it dangles after the block's memory is reclaimed")
							}
						}
					case *GoStmt:
						// go f(c): the spawned goroutine gets the same mfl_chan* —
						// go-arguments deep-copy strings/slices/maps but a chan is a
						// bare pointer, so an arena channel handed to a goroutine
						// dangles when the block ends while the goroutine still runs.
						// A local closure callee is checked through the captures
						// recorded for it; a closure literal's captures are not
						// inspected (the same documented shared-value caveat as any
						// go-closure).
						if chanCaps(closureCaps[st.Call.Callee]) {
							flag("ARENA001", "`"+st.Call.Callee+"` outlives this arena block but is spawned with `go` while capturing a channel allocated inside it — the channel's header is reclaimed when the block ends and the goroutine would hold a dangling channel; make the channel outside the block")
						}
						for _, a := range st.Call.Args {
							if chanCarrier(a) {
								flag("ARENA001", chanPlace(a)+" carries a channel allocated inside this arena block into `go` — the spawned goroutine can outlive the block and its copy is the same pointer, which dangles after the block's memory is reclaimed")
								break
							}
						}
					case *SendStmt:
						// ch <- c: a chan element is memcpy'd, not deep-copied, so the
						// receiver holds the same arena header.
						if chanCarrier(st.Val) {
							flag("ARENA001", chanPlace(st.Val)+" carries a channel allocated inside this arena block across a channel send — the receiver's copy is the same pointer, which dangles after the block's memory is reclaimed")
						}
					case *SelectStmt:
						for _, sc := range st.Cases {
							if sc.SendCh != nil && chanCarrier(sc.SendVal) {
								flag("ARENA001", chanPlace(sc.SendVal)+" carries a channel allocated inside this arena block across a select send — the receiver's copy is the same pointer, which dangles after the block's memory is reclaimed")
							}
							scan(sc.Body)
						}
						scan(st.Default)
					case *IfStmt:
						scan(st.Then)
						scan(st.Else)
					case *WhileStmt:
						scan(st.Body)
					case *RangeStmt:
						scan(st.Body)
					case *ArenaStmt:
						scan(st.Body)
					}
				}
			}
			scan(a.Body)
		})
	}
	if hasArena {
		out = append(out, detectArenaStores(prog, c, out)...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Decl != out[j].Decl {
			return out[i].Decl < out[j].Decl
		}
		return out[i].Detail < out[j].Detail
	})
	return out
}

// arenaFindEach invokes fn on every ArenaStmt reachable in body, recursing into nested blocks.
func arenaFindEach(body []Stmt, fn func(*ArenaStmt)) {
	for _, s := range body {
		switch st := s.(type) {
		case *ArenaStmt:
			fn(st)
			arenaFindEach(st.Body, fn)
		case *IfStmt:
			arenaFindEach(st.Then, fn)
			arenaFindEach(st.Else, fn)
		case *WhileStmt:
			arenaFindEach(st.Body, fn)
		case *RangeStmt:
			arenaFindEach(st.Body, fn)
		case *SelectStmt:
			for _, sc := range st.Cases {
				arenaFindEach(sc.Body, fn)
			}
			arenaFindEach(st.Default, fn)
		}
	}
}

// arenaInnerDeclared collects names bound (:=, range key/val, multi :=) lexically inside body —
// the variables local to the arena block, which die with it and so cannot escape.
func arenaInnerDeclared(body []Stmt) map[string]bool {
	m := map[string]bool{}
	var walk func([]Stmt)
	walk = func(ss []Stmt) {
		for _, s := range ss {
			switch st := s.(type) {
			case *AssignStmt:
				if st.Op == ":=" {
					m[st.Name] = true
				}
			case *MultiAssign:
				if st.Op == ":=" {
					for _, n := range st.Names {
						m[n] = true
					}
				}
			case *RangeStmt:
				if st.Key != "" && st.Key != "_" {
					m[st.Key] = true
				}
				if st.Val != "" && st.Val != "_" {
					m[st.Val] = true
				}
				walk(st.Body)
			case *SelectStmt:
				for _, sc := range st.Cases {
					if sc.Name != "" && sc.Name != "_" {
						m[sc.Name] = true
					}
					if sc.OkName != "" && sc.OkName != "_" {
						m[sc.OkName] = true
					}
					walk(sc.Body)
				}
				walk(st.Default)
			case *IfStmt:
				walk(st.Then)
				walk(st.Else)
			case *WhileStmt:
				walk(st.Body)
			case *ArenaStmt:
				walk(st.Body)
			}
		}
	}
	walk(body)
	return m
}


// arenaFindCall invokes hit for every call to `name` anywhere in body.
func arenaFindCall(body []Stmt, name string, hit func()) {
	for _, s := range body {
		switch st := s.(type) {
		case *ExprStmt:
			if call, ok := st.X.(*Call); ok && call.Callee == name {
				hit()
			}
		case *IfStmt:
			arenaFindCall(st.Then, name, hit)
			arenaFindCall(st.Else, name, hit)
		case *WhileStmt:
			arenaFindCall(st.Body, name, hit)
		case *RangeStmt:
			arenaFindCall(st.Body, name, hit)
		case *ArenaStmt:
			arenaFindCall(st.Body, name, hit)
		case *SelectStmt:
			for _, sc := range st.Cases {
				arenaFindCall(sc.Body, name, hit)
			}
			arenaFindCall(st.Default, name, hit)
		}
	}
}

// detectArenaResetHazards reports ARENA003: a package global still holding
// memory allocated on the arena when `arena_reset()` drops it (#540).
//
// arena_reset() frees the arena wholesale and trusts the author to have dropped
// every live reference. Which globals survive is not obvious and was not
// diagnosed:
//
//	string literal      survives   (static storage)
//	env("X") / args()   survives   (re-derivation sources, off the arena chain)
//	computed string     CORRUPTED  (arena-allocated; its pages are reused)
//
// Measured: a global built as `"tok-" + env("T") + "-end"` read back as `1`
// after a reset plus allocation churn — no crash, no diagnostic, exit 0. The
// failure only appears once the freed pages are reused, which makes casual
// testing actively misleading; it cost grange an "integrity checker reports
// malformed pages on files that are fine" hunt.
//
// A forward scan per function: a global assigned a FRESH value is live from that
// point; assigning it a non-fresh value (a literal, env(), a parameter) clears
// it; reaching arena_reset() with any live global is the finding.
func detectArenaResetHazards(prog *Program, c *Checker, retProv map[string]*provSummary, globalWrites map[string]map[string]bool) []arenaFinding {
	var out []arenaFinding
	seen := map[string]bool{}
	for _, inst := range c.reps {
		f := c.instFn[inst]
		if f == nil {
			continue
		}
		isParam := map[string]bool{}
		for _, p := range f.Params {
			isParam[p] = true
		}
		localFresh := map[string]bool{}
		fr := &arenaFreshness{c: c, inst: inst, retProv: retProv, isParam: isParam, localFresh: localFresh}
		live := map[string]bool{} // globals currently holding arena memory

		var scan func(body []Stmt)
		scan = func(body []Stmt) {
			for i, st := range body {
				switch t := st.(type) {
				case *AssignStmt:
					if _, isGlobal := c.globalSlot[t.Name]; isGlobal {
						if _, shadowed := c.vars[inst][t.Name]; !shadowed {
							live[t.Name] = fr.of(t.Val) // a non-fresh value clears it
						}
					} else {
						localFresh[t.Name] = fr.of(t.Val)
					}
				case *ExprStmt:
					call, ok := t.X.(*Call)
					if !ok {
						continue
					}
					if call.Callee == "arena_reset" {
						// A LOCAL holding arena memory is corrupted identically — the
						// issue and the guide table both frame this as a globals
						// problem, but `x := "a" + env("T")` read after a reset comes
						// back as garbage the same way. Only flag one that is actually
						// READ after the reset: most locals are dead by then, and a
						// finding nobody can act on is worse than none.
						after := map[string]bool{}
						arenaReadIdents(body[i+1:], after)
						for _, l := range sortedLiveGlobals(localFresh) {
							if !after[l] {
								continue
							}
							if _, isGlobal := c.globalSlot[l]; isGlobal {
								continue
							}
							detail := "`" + l + "` holds memory allocated on the arena and is read after `arena_reset()` frees it — it reads as garbage (no crash, no diagnostic). Move the read before the reset, or re-derive the value after it"
							key := f.Name + "\x00" + detail
							if !seen[key] {
								seen[key] = true
								out = append(out, arenaFinding{Decl: f.Name, Code: "ARENA003", Detail: detail})
							}
						}
						for _, g := range sortedLiveGlobals(live) {
							detail := "`" + g + "` still holds memory allocated on the arena when `arena_reset()` frees it — after the reset it reads as garbage (no crash, no diagnostic). Re-derive it from a literal, `env()` or `args()` after the reset, or keep it off the arena"
							key := f.Name + "\x00" + detail
							if !seen[key] {
								seen[key] = true
								out = append(out, arenaFinding{Decl: f.Name, Code: "ARENA003", Detail: detail})
							}
						}
						continue
					}
					for g := range globalWrites[call.Callee] {
						live[g] = true
					}
				case *IfStmt:
					scan(t.Then)
					scan(t.Else)
				case *WhileStmt:
					scan(t.Body)
				case *RangeStmt:
					scan(t.Body)
				case *ArenaStmt:
					scan(t.Body)
				case *SelectStmt:
					for _, sc := range t.Cases {
						scan(sc.Body)
					}
					scan(t.Default)
				}
			}
		}
		scan(f.Body)
	}
	return out
}

func sortedLiveGlobals(live map[string]bool) []string {
	var gs []string
	for g, ok := range live {
		if ok {
			gs = append(gs, g)
		}
	}
	sort.Strings(gs)
	return gs
}


// arenaReadIdents collects every identifier read in body (approximate: names
// appearing anywhere in an expression), used to tell whether a local is still
// live after an arena_reset().
func arenaReadIdents(body []Stmt, out map[string]bool) {
	var expr func(e Expr)
	expr = func(e Expr) {
		switch t := e.(type) {
		case nil:
			return
		case *Ident:
			out[t.Name] = true
		case *Binary:
			expr(t.L)
			expr(t.R)
		case *Unary:
			expr(t.X)
		case *Index:
			expr(t.X)
			expr(t.Idx)
		case *FieldAccess:
			expr(t.X)
		case *Call:
			for _, a := range t.Args {
				expr(a)
			}
		case *SliceLit:
			for _, el := range t.Elems {
				expr(el)
			}
		case *StructLit:
			for _, v := range t.Vals {
				expr(v)
			}
		}
	}
	for _, s := range body {
		switch t := s.(type) {
		case *ExprStmt:
			expr(t.X)
		case *AssignStmt:
			expr(t.Val)
		case *ReturnStmt:
			for _, v := range t.Vals {
				expr(v)
			}
		case *IfStmt:
			expr(t.Cond)
			arenaReadIdents(t.Then, out)
			arenaReadIdents(t.Else, out)
		case *WhileStmt:
			expr(t.Cond)
			arenaReadIdents(t.Body, out)
		case *RangeStmt:
			expr(t.X)
			arenaReadIdents(t.Body, out)
		case *ArenaStmt:
			arenaReadIdents(t.Body, out)
		case *SelectStmt:
			for _, sc := range t.Cases {
				if sc.RecvCh != nil {
					expr(sc.RecvCh)
				} else {
					expr(sc.SendCh)
					expr(sc.SendVal)
				}
				arenaReadIdents(sc.Body, out)
			}
			arenaReadIdents(t.Default, out)
		}
	}
}
