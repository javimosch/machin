package main

// arena_store.go — ARENA001 for stores the block does not spell out itself.
//
// arena_check.go judges the assignments written inside an `arena { }` block.
// The same dangling store is just as easy to write one step away:
//
//	func set(w, i) { w[0] = "el-" + str(i) }      // a callee
//	set := func(i) { w[0] = "cl-" + str(i) }      // a closure
//	arena { row := grid[0]  row[0] = "x" + s }    // a second name for an outer slice
//	arena { c <- func() { println(s) } }          // a closure over block memory, sent
//
// This pass reports those. It tracks, for every value, which things it may be
// (or point into):
//
//	F        memory allocated here
//	P<i>     parameter i (while summarising a function)
//	G<name>  a package global
//	O<name>  a variable declared outside the block being checked
//	C<n>     closure number n of this function
//
// Each function gets a summary of what it stores where, computed to a fixpoint
// over the call graph; a block is then checked against the summaries of what it
// calls. Like the rest of ARENA001 it is advisory and incomplete: no finding does
// not show a block is safe. Known misses: goroutines (their stores use their own
// arena), closures kept in globals, closures put in a slice by a literal or
// append and called later, and call chains long enough to outrun the fixpoint
// limit below.

import (
	"sort"
	"strconv"
	"strings"
)

type asSet map[string]bool

func (s asSet) add(o asSet) bool {
	changed := false
	for k := range o {
		if !s[k] {
			s[k] = true
			changed = true
		}
	}
	return changed
}

func (s asSet) sorted() []string {
	out := make([]string, 0, len(s))
	for k := range s {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// onlyFP keeps the atoms that mean something outside the function: F and P<i>.
func (s asSet) onlyFP() asSet {
	out := asSet{}
	for k := range s {
		if k == "F" || k[0] == 'P' {
			out[k] = true
		}
	}
	return out
}

// asEffect is one thing calling a function may do.
//
//	's' store src into what dst points at
//	'r' rebind the captured variable dst (closures only)
//	'd' send src on a channel
//	'c' call the function value passed as dst
type asEffect struct {
	op       byte
	dst, src string
}

type asSummary struct {
	effects map[asEffect]bool
	rets    []asSet
}

type asPass struct {
	c    *Checker
	sums map[string]*asSummary
	fns  map[string]*FuncDecl
}

// asFrame walks one function body, or one arena block of it.
type asFrame struct {
	p        *asPass
	inst     string
	f        *FuncDecl
	vars     map[string]asSet
	closures *[]*MakeClosure
	ids      map[*MakeClosure]int
	inner    map[string]bool // non-nil: block mode, names declared in the block
	seed     map[string]asSet
	changed  bool
	depth    int
	scoped   int // arena blocks entered, for escape()
	report   func(detail, root string)
}

// arenaCopiedGlobal reports whether the runtime copies whatever is stored
// straight into global name: everything but channels and closures.
func arenaCopiedGlobal(c *Checker, inst, name string) bool {
	slot, ok := c.globalSlot[name]
	if !ok {
		return false
	}
	if _, shadowed := c.vars[inst][name]; shadowed {
		return false
	}
	_, bare := asHolds(c, slot, 0)
	return !bare
}

// asHolds reports whether a value of this slot holds memory that is copied on a
// channel hand-off (copied) or passed across as a bare pointer (bare).
func asHolds(c *Checker, slot, depth int) (copied, bare bool) {
	if depth > 8 {
		return false, false
	}
	r := c.find(slot)
	switch c.kind[r] {
	case KString, KBytes:
		return true, false
	case KChan, KFunc:
		return false, true
	case KSlice:
		if c.elem[r] >= 0 {
			_, bare = asHolds(c, c.elem[r], depth+1)
		}
		return true, bare
	case KMap:
		if c.mval[r] >= 0 {
			_, bare = asHolds(c, c.mval[r], depth+1)
		}
		return true, bare
	case KStruct:
		t := arenaStructTraits(c, c.sname[r])
		return t.copied, t.bare
	}
	return false, false
}

func (w *asFrame) slotOf(e Expr) (int, bool) {
	s, ok := w.p.c.nodeSlot[w.inst][e]
	return s, ok
}

// gate drops everything from a value whose type cannot point anywhere.
func (w *asFrame) gate(e Expr, s asSet) asSet {
	if slot, ok := w.slotOf(e); ok {
		if cp, br := asHolds(w.p.c, slot, 0); !cp && !br {
			return asSet{}
		}
	}
	return s
}

func (w *asFrame) isGlobal(name string) bool {
	if _, ok := w.p.c.globalSlot[name]; !ok {
		return false
	}
	_, shadowed := w.p.c.vars[w.inst][name]
	return !shadowed
}

func (w *asFrame) isCapture(name string) (int, bool) {
	for i := 0; i < w.f.NumCaptures && i < len(w.f.Params); i++ {
		if w.f.Params[i] == name {
			return i, true
		}
	}
	return 0, false
}

func (w *asFrame) outer(name string) bool { return w.inner != nil && !w.inner[name] }

func (w *asFrame) read(name string) asSet {
	out := asSet{}
	switch {
	case w.isGlobal(name):
		out["G"+name] = true
	case w.outer(name):
		out["O"+name] = true
		for k := range w.seed[name] {
			if k[0] == 'C' {
				out[k] = true
			}
		}
	default:
		out.add(w.vars[name])
	}
	return out
}

func (w *asFrame) grow(name string, s asSet) {
	if w.vars[name] == nil {
		w.vars[name] = asSet{}
	}
	if w.vars[name].add(s) {
		w.changed = true
	}
}

func (w *asFrame) effect(op byte, dst, src string) {
	if w.inner != nil {
		return
	}
	sum := w.p.sums[w.f.Name]
	e := asEffect{op, dst, src}
	if !sum.effects[e] {
		sum.effects[e] = true
		w.changed = true
	}
}

// storedInGlobal records a store written straight into global name. The runtime
// copies such a value into the main arena, except for a channel or a closure.
func (w *asFrame) storedInGlobal(name string, v asSet) {
	if _, bare := asHolds(w.p.c, w.p.c.globalSlot[name], 0); !bare {
		return
	}
	for s := range v.onlyFP() {
		w.effect('s', "G"+name, s)
	}
}

// asVia says how a store was reached, for the message.
type asVia struct {
	call    string // callee name
	closure string // closure variable
	alias   string // second name the block stored through
}

const asTail = " a value allocated inside it — it dangles after the block's memory is reclaimed"

func (w *asFrame) escape(root string, via asVia) {
	if w.report == nil {
		return
	}
	how := " is stored through `" + via.alias + "`"
	if via.call != "" {
		how = " `" + via.call + "()` stores into it"
	} else if via.closure != "" {
		how = " closure `" + via.closure + "` stores into it"
	}
	if via.call == "" && via.closure == "" {
		how = " it" + how
	}
	w.report("`"+root+"` outlives this arena block but"+how+asTail, root)
}

// store records that something reachable as dst may now hold src.
func (w *asFrame) store(dst, src asSet, via asVia) {
	for _, d := range dst.sorted() {
		switch d[0] {
		case 'P':
			for s := range src.onlyFP() {
				w.effect('s', d, s)
			}
		case 'G':
			for s := range src.onlyFP() {
				w.effect('s', d, s)
			}
			if w.inner != nil && src["F"] {
				w.escape(d[1:], via)
			}
		case 'O':
			if src["F"] {
				w.escape(d[1:], via)
			}
		}
	}
}

// pureLocal reports whether a value aliases nothing that outlives the frame.
func asPureLocal(s asSet) bool {
	for k := range s {
		if k[0] == 'P' || k[0] == 'G' || k[0] == 'O' {
			return false
		}
	}
	return true
}

func (w *asFrame) send(val Expr, v asSet, via asVia) {
	slot, ok := w.slotOf(val)
	if !ok {
		return
	}
	if _, bare := asHolds(w.p.c, slot, 0); !bare {
		return
	}
	for s := range v.onlyFP() {
		w.effect('d', "", s)
	}
	// a channel sent straight from the block is arena_check.go's finding
	if w.inner != nil && v["F"] && w.report != nil && !arenaTypeHasChan(w.p.c, slot, 0) {
		w.report("a closure holding a value allocated inside this arena block is sent on a channel — the receiver's copy points into memory reclaimed when the block ends", "")
	}
}

// subst turns a callee's source atom into the caller's atoms.
func asSubst(src string, args []asSet) asSet {
	if src == "F" {
		return asSet{"F": true}
	}
	i, _ := strconv.Atoi(src[1:])
	if i < len(args) {
		return args[i]
	}
	return asSet{}
}

// apply performs the effects of calling fn with args. roots names the variable
// behind each argument ("" if none); mc is the closure being called, if any.
func (w *asFrame) apply(fn string, args []asSet, roots []string, mc *MakeClosure, via asVia) {
	sum := w.p.sums[fn]
	if sum == nil {
		return
	}
	effs := make([]asEffect, 0, len(sum.effects))
	for e := range sum.effects {
		effs = append(effs, e)
	}
	sort.Slice(effs, func(i, j int) bool {
		a, b := effs[i], effs[j]
		if a.op != b.op {
			return a.op < b.op
		}
		if a.dst != b.dst {
			return a.dst < b.dst
		}
		return a.src < b.src
	})
	for _, e := range effs {
		switch e.op {
		case 's', 'r':
			src := asSubst(e.src, args)
			if e.dst[0] == 'G' {
				w.store(asSet{e.dst: true}, src, via)
				continue
			}
			i, _ := strconv.Atoi(e.dst[1:])
			if i >= len(args) {
				continue
			}
			if e.op == 'r' {
				if mc != nil && i < len(mc.Captures) {
					w.rebind(mc.Captures[i], src, via)
				}
				continue
			}
			w.store(args[i], src, via)
			if roots[i] != "" && !w.outer(roots[i]) && asPureLocal(args[i]) {
				w.grow(roots[i], src)
			}
		case 'd':
			src := asSubst(e.src, args)
			for s := range src.onlyFP() {
				w.effect('d', "", s)
			}
			if w.inner != nil && src["F"] && w.report != nil {
				name := via.call
				if name == "" {
					name = via.closure
				}
				w.report("`"+name+"()` sends a channel or closure allocated inside this arena block on a channel — the receiver's copy points into memory reclaimed when the block ends", "")
			}
		case 'c':
			i, _ := strconv.Atoi(e.dst[1:])
			if i < len(args) {
				w.callValue(args[i], nil, nil, "")
			}
		}
	}
}

// rebind is a closure assigning to a variable it captured.
func (w *asFrame) rebind(name string, src asSet, via asVia) {
	if i, ok := w.isCapture(name); ok {
		for s := range src.onlyFP() {
			w.effect('r', "P"+strconv.Itoa(i), s)
		}
	}
	if w.outer(name) {
		if src["F"] {
			w.escape(name, via)
		}
		return
	}
	w.grow(name, src)
}

// callValue calls whatever closures fn may be.
func (w *asFrame) callValue(fn asSet, args []asSet, roots []string, name string) asSet {
	ret := asSet{}
	known := false
	for _, atom := range fn.sorted() {
		switch atom[0] {
		case 'P':
			i, _ := strconv.Atoi(atom[1:])
			if _, capture := w.isCapture(w.f.Params[i]); !capture {
				w.effect('c', atom, "")
			}
		case 'C':
			n, _ := strconv.Atoi(atom[1:])
			mc := (*w.closures)[n]
			if w.depth > 4 {
				continue
			}
			known = true
			all := []asSet{}
			rs := []string{}
			for _, cap := range mc.Captures {
				all = append(all, w.read(cap))
				rs = append(rs, cap)
			}
			all = append(all, args...)
			rs = append(rs, roots...)
			label := name
			if label == "" {
				label = "func literal"
			}
			w.depth++
			w.apply(mc.FuncName, all, rs, mc, asVia{closure: label})
			w.depth--
			if s := w.p.sums[mc.FuncName]; s != nil && len(s.rets) > 0 {
				for src := range s.rets[0] {
					ret.add(asSubst(src, all))
				}
			}
		}
	}
	if !known {
		ret["F"] = true
	}
	return ret
}

// args evaluates a call's arguments.
func (w *asFrame) args(es []Expr) ([]asSet, []string) {
	args := make([]asSet, len(es))
	roots := make([]string, len(es))
	for i, a := range es {
		args[i] = w.eval(a)
		if r, _, ok := placeOf(a); ok {
			roots[i] = r
		}
	}
	return args, roots
}

// call returns what each result of a call may be.
func (w *asFrame) call(t *Call) []asSet {
	args, roots := w.args(t.Args)
	one := func(s asSet) []asSet { return []asSet{s} }
	if fn := w.p.fns[t.Callee]; fn != nil {
		w.apply(t.Callee, args, roots, nil, asVia{call: t.Callee})
		var out []asSet
		for _, r := range w.p.sums[t.Callee].rets {
			s := asSet{}
			for src := range r {
				if src[0] == 'G' {
					s[src] = true
				} else {
					s.add(asSubst(src, args))
				}
			}
			out = append(out, s)
		}
		return out
	}
	if _, local := w.p.c.vars[w.inst][t.Callee]; local || w.isGlobal(t.Callee) {
		return one(w.callValue(w.read(t.Callee), args, roots, t.Callee))
	}
	switch t.Callee {
	case "escape":
		// into the enclosing arena: safe for the block that calls it, but from a
		// function's own block it lands in the caller's current arena
		if w.inner != nil || w.scoped == 0 {
			return one(asSet{})
		}
		return one(asSet{"F": true})
	case "env", "args", "freeze":
		return one(asSet{})
	case "append":
		s := asSet{"F": true}
		if len(args) == 2 {
			s.add(args[0])
			if args[1]["F"] {
				s["F"] = true
			}
		}
		return one(s)
	}
	return one(asSet{"F": true})
}

// eval returns what e may be, performing the effects of the calls inside it.
func (w *asFrame) eval(e Expr) asSet {
	out := asSet{}
	switch t := e.(type) {
	case *Ident:
		out = w.read(t.Name)
	case *Binary:
		w.eval(t.L)
		w.eval(t.R)
		out["F"] = true
	case *Unary:
		out = w.eval(t.X)
	case *Index:
		w.eval(t.Idx)
		out = w.eval(t.X)
	case *FieldAccess:
		out = w.eval(t.X)
	case *SliceExpr:
		w.eval(t.X)
		if t.Lo != nil {
			w.eval(t.Lo)
		}
		if t.Hi != nil {
			w.eval(t.Hi)
		}
		out["F"] = true
	case *SliceLit:
		for _, el := range t.Elems {
			w.eval(el)
		}
		out["F"] = true
	case *StructLit:
		for _, v := range t.Vals {
			out.add(w.eval(v))
		}
	case *MakeChan:
		out["F"] = true
	case *MakeSlice:
		w.eval(t.Len)
		if t.Cap != nil {
			w.eval(t.Cap)
		}
		out["F"] = true
	case *MakeMap:
		out["F"] = true
	case *Recv:
		w.eval(t.Ch)
		// the receiver gets a copy of everything but channels and closures
		if slot, ok := w.slotOf(e); ok {
			if cp, _ := asHolds(w.p.c, slot, 0); cp {
				out["F"] = true
			}
		}
	case *MakeClosure:
		n, ok := w.ids[t]
		if !ok {
			n = len(*w.closures)
			*w.closures = append(*w.closures, t)
			w.ids[t] = n
		}
		out["C"+strconv.Itoa(n)] = true
		for _, cap := range t.Captures {
			out.add(w.read(cap).onlyFP())
		}
		return out
	case *Call:
		if rs := w.call(t); len(rs) > 0 {
			out = rs[0]
		}
	case *CallValue:
		fn := w.eval(t.Fn)
		args, roots := w.args(t.Args)
		name := ""
		if r, _, ok := placeOf(t.Fn); ok {
			name = r
		}
		out = w.callValue(fn, args, roots, name)
	}
	return w.gate(e, out)
}

// assign is `name = v` or `name := v`.
func (w *asFrame) assign(name string, v asSet) {
	if name == "_" {
		return
	}
	if slot, ok := w.p.c.vars[w.inst][name]; ok {
		if cp, br := asHolds(w.p.c, slot, 0); !cp && !br {
			return
		}
	}
	if w.isGlobal(name) {
		// written in the block itself: arena_check.go's finding
		w.storedInGlobal(name, v)
		return
	}
	if i, ok := w.isCapture(name); ok {
		for s := range v.onlyFP() {
			w.effect('r', "P"+strconv.Itoa(i), s)
		}
	}
	if !w.outer(name) {
		w.grow(name, v)
	}
}

// into is `x[i] = v` or `x.f = v`, possibly nested.
func (w *asFrame) into(target Expr, v asSet) {
	indexed := false
	var base Expr // the slice or map the innermost-written element belongs to
	for x := target; ; {
		if ix, ok := x.(*Index); ok {
			w.eval(ix.Idx)
			if !indexed {
				indexed, base = true, ix.X
			}
			x = ix.X
		} else if fa, ok := x.(*FieldAccess); ok {
			x = fa.X
		} else {
			break
		}
	}
	root, _, ok := placeOf(target)
	if !ok {
		if indexed {
			w.store(w.eval(base), v, asVia{alias: "an expression"})
		}
		return
	}
	// a direct store to an outer variable or global is arena_check.go's finding
	direct := w.inner != nil && !w.inner[root]
	if w.isGlobal(root) {
		w.storedInGlobal(root, v)
		return
	}
	if !indexed {
		// a field of a struct held by value
		if i, capture := w.isCapture(root); capture {
			for s := range v.onlyFP() {
				w.effect('r', "P"+strconv.Itoa(i), s)
			}
		}
		if !direct {
			w.grow(root, v)
		}
		return
	}
	dst := w.eval(base)
	if !direct {
		w.store(dst, v, asVia{alias: root})
		if asPureLocal(dst) {
			w.grow(root, v)
		}
	}
}

func (w *asFrame) bind(name string, from asSet) {
	if name != "" && name != "_" {
		w.assign(name, from)
	}
}

func (w *asFrame) stmts(body []Stmt) {
	for _, s := range body {
		switch st := s.(type) {
		case *ExprStmt:
			w.eval(st.X)
		case *AssignStmt:
			w.assign(st.Name, w.eval(st.Val))
		case *MultiAssign:
			if len(st.Rhs) == len(st.Names) {
				vals := make([]asSet, len(st.Rhs))
				for i, r := range st.Rhs {
					vals[i] = w.eval(r)
				}
				for i, n := range st.Names {
					w.assign(n, vals[i])
				}
			} else if len(st.Rhs) == 1 {
				var rs []asSet
				if call, ok := st.Rhs[0].(*Call); ok {
					rs = w.call(call)
				} else {
					rs = []asSet{w.eval(st.Rhs[0])}
				}
				for i, n := range st.Names {
					if i < len(rs) {
						w.assign(n, rs[i])
					} else if len(rs) == 1 {
						w.assign(n, rs[0])
					}
				}
			}
		case *IndexAssign:
			w.into(st.Target, w.eval(st.Val))
		case *FieldAssign:
			w.into(st.Target, w.eval(st.Val))
		case *SendStmt:
			w.eval(st.Ch)
			w.send(st.Val, w.eval(st.Val), asVia{})
		case *ReturnStmt:
			for i, v := range st.Vals {
				w.ret(i, w.eval(v))
			}
		case *GoStmt:
			w.args(st.Call.Args)
		case *IfStmt:
			w.eval(st.Cond)
			w.stmts(st.Then)
			w.stmts(st.Else)
		case *WhileStmt:
			w.eval(st.Cond)
			w.stmts(st.Body)
		case *RangeStmt:
			x := w.eval(st.X)
			w.bind(st.Key, x)
			w.bind(st.Val, x)
			w.stmts(st.Body)
		case *ArenaStmt:
			w.scoped++
			w.stmts(st.Body)
			w.scoped--
		case *SelectStmt:
			for _, sc := range st.Cases {
				if sc.RecvCh != nil {
					w.eval(sc.RecvCh)
					w.bind(sc.Name, asSet{"F": true})
				} else {
					w.eval(sc.SendCh)
					w.send(sc.SendVal, w.eval(sc.SendVal), asVia{})
				}
				w.stmts(sc.Body)
			}
			w.stmts(st.Default)
		}
	}
}

func (w *asFrame) ret(i int, v asSet) {
	if w.inner != nil {
		return
	}
	sum := w.p.sums[w.f.Name]
	for len(sum.rets) <= i {
		sum.rets = append(sum.rets, asSet{})
	}
	for s := range v {
		if s[0] != 'C' && s[0] != 'O' && !sum.rets[i][s] {
			sum.rets[i][s] = true
			w.changed = true
		}
	}
}

// frame walks inst's whole body until its locals stop changing.
func (p *asPass) frame(inst string, f *FuncDecl) (*asFrame, bool) {
	w := &asFrame{p: p, inst: inst, f: f, vars: map[string]asSet{}, closures: &[]*MakeClosure{}, ids: map[*MakeClosure]int{}}
	for i, n := range f.Params {
		w.vars[n] = asSet{"P" + strconv.Itoa(i): true}
	}
	any := false
	for i := 0; i < 30; i++ {
		w.changed = false
		w.stmts(f.Body)
		for j, r := range f.Returns {
			w.ret(j, w.read(r))
		}
		if !w.changed {
			break
		}
		any = true
	}
	return w, any
}

// detectArenaStores returns the findings arena_check.go cannot see. reported
// holds what it already found, so a variable is not reported twice.
func detectArenaStores(prog *Program, c *Checker, reported []arenaFinding) []arenaFinding {
	p := &asPass{c: c, sums: map[string]*asSummary{}, fns: map[string]*FuncDecl{}}
	for _, f := range prog.Funcs {
		p.fns[f.Name] = f
		p.sums[f.Name] = &asSummary{effects: map[asEffect]bool{}}
	}
	// summaries: only what is new to a summary counts towards the fixpoint
	size := func() int {
		n := 0
		for _, s := range p.sums {
			n += len(s.effects)
			for _, r := range s.rets {
				n += len(r)
			}
		}
		return n
	}
	for i := 0; i < 40; i++ {
		before := size()
		for _, inst := range c.reps {
			if f := c.instFn[inst]; f != nil {
				p.frame(inst, f)
			}
		}
		if size() == before {
			break
		}
	}

	known := map[string]bool{}
	for _, af := range reported {
		if af.Code == "ARENA001" && strings.HasPrefix(af.Detail, "`") {
			known[af.Decl+"\x00"+af.Detail[:strings.Index(af.Detail[1:], "`")+2]] = true
		}
	}
	var out []arenaFinding
	seen := map[string]bool{}
	for _, inst := range c.reps {
		f := c.instFn[inst]
		if f == nil {
			continue
		}
		var fw *asFrame // the whole function, walked once for all its blocks
		arenaFindEach(f.Body, func(a *ArenaStmt) {
			if fw == nil {
				fw, _ = p.frame(inst, f)
			}
			bw := &asFrame{p: p, inst: inst, f: f, vars: map[string]asSet{}, closures: fw.closures, ids: fw.ids,
				inner: arenaInnerDeclared(a.Body), seed: fw.vars}
			emit := func(detail, root string) {
				key := f.Name + "\x00" + detail
				if seen[key] || (root != "" && known[f.Name+"\x00`"+root+"`"]) {
					return
				}
				seen[key] = true
				out = append(out, arenaFinding{Decl: f.Name, Code: "ARENA001", Detail: detail})
			}
			for i := 0; i < 30; i++ {
				bw.changed = false
				bw.stmts(a.Body)
				if !bw.changed {
					break
				}
			}
			bw.report = emit
			bw.stmts(a.Body)
		})
	}
	return out
}
