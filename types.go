package main

import (
	"fmt"
	"strings"
)

// MFL is statically typed, but types are inferred (no annotations) so the
// surface stays minimal. Inference is unification over a union-find of slots;
// every parameter, local, function return, and expression gets a slot.
//
// Kinds. KNum is the "flexible numeric" of an integer literal: it defaults to
// int but unifies up to float on contact with a float. Unresolved slots default
// to int (values) or void (a function that never returns one).

type Kind int

const (
	KVar Kind = iota // unbound
	KNum             // numeric literal, int unless unified with float
	KInt
	KFloat
	KBool
	KString
	KVoid
	KSlice  // []elem; element kind stored in the slot's elem slot
	KStruct // a named struct; name stored in the slot's sname
	KChan   // chan elem; element kind stored in the slot's elem slot
	KMap    // map[k]v; key/value kinds stored in mkey/mval slots
	KFunc   // a function value; signature stored in the slot's fsig
	KBytes  // a NUL-safe binary buffer (pointer + length)
)

func (k Kind) String() string {
	switch k {
	case KVar:
		return "var"
	case KNum:
		return "num"
	case KInt:
		return "int"
	case KFloat:
		return "float"
	case KBool:
		return "bool"
	case KString:
		return "string"
	case KVoid:
		return "void"
	case KSlice:
		return "slice"
	case KStruct:
		return "struct"
	case KChan:
		return "chan"
	case KMap:
		return "map"
	case KFunc:
		return "func"
	case KBytes:
		return "bytes"
	}
	return "?"
}

func isNumeric(k Kind) bool { return k == KInt || k == KFloat || k == KNum }

type Checker struct {
	free map[int]bool // roots of slots no constraint ever typed (before int defaulting)

	parent []int
	kind   []Kind
	elem   []int      // for KSlice/KChan slots: the element slot; -1 otherwise
	sname  []string   // for KStruct slots: the struct type name; "" otherwise
	mkey   []int      // for KMap slots: the key slot; -1 otherwise
	mval   []int      // for KMap slots: the value slot; -1 otherwise
	fsig   []*funcSig // for KFunc slots: the signature; nil otherwise

	structs map[string]*TypeDecl // declared struct types

	funcs     map[string]*FuncDecl
	funcParam map[string][]int
	funcRets  map[string][]int // one slot per return value (empty = void)

	vars       map[string]map[string]int // func -> var name -> slot
	localOrder map[string][]string       // func -> locals in declaration order
	nodeSlot   map[string]map[Node]int   // instance -> expr node -> slot

	// shared concrete slots (no inner type vars, safe to share)
	cBool, cString, cVoid, cInt, cFloat, cBytes int

	externs map[string]*ExternFunc // foreign C functions, by name

	pairs []int // flattened pairs: pairs[2i], pairs[2i+1]
	// pairSrc[i] is the expression that generated pairs[2i]/pairs[2i+1], kept as
	// an AST node and rendered only on failure (#551). When unification fails,
	// the failing constraint IS the conflicting use — naming it is the whole
	// difference between "'h' is num vs string" and "the string comes from
	// charat(s, i)". Not a line number: MFL's canonical form is one declaration
	// per line, so every expression inside a function shares its line.
	pairSrc []Expr
	// pairFn[i] is the source function that generated pairs[2i]/pairs[2i+1].
	// Anonymous slots (builtin args, append elements, returns) have no
	// variable for slotVar to name, so the mismatch message falls back to
	// "in \"fn\"" — without it the error is a bare "type mismatch: A vs B"
	// with nothing to bisect on.
	pairFn  []string
	curFn   string     // source function currently generating constraints
	curExpr Expr       // expression being constraint-generated; recorded by addPair
	plus    []plusCons // overloaded '+' constraints, resolved by fixpoint

	lenArgs   []int      // slots passed to len(); must resolve to string/slice/map
	strArgs   []int      // slots passed to str(); must resolve to a number, bool, or string
	fieldUses []fieldUse // struct field access/assign, resolved after solve
	indexUses []indexUse // x[i] access/assign, resolved after solve (slice or map)
	// indexClass lists, per union-find root, the indexUses whose base is in that class. Set only while
	// resolveDeferred runs and kept by union, so inferIndexBase does not rescan every use.
	indexClass map[int][]int
	rangeUses []rangeUse // for-range loops, resolved after solve
	sliceUses []sliceUse // x[lo:hi] slice-range, resolved after solve (slice, string, or bytes)

	// monomorphization: each call instantiates a fresh copy of the callee, so a
	// function is specialized per concrete call-site type (deduped at codegen).
	instFn       map[string]*FuncDecl               // instance name -> source function
	instStack    map[string]string                  // source name -> instance being generated (recursion)
	instOrder    []string                           // instances in creation order
	instCounter  int                                // unique instance ids
	callInst     map[string]map[*Call]string        // enclosing instance -> call node -> callee instance
	closureInst  map[string]map[*MakeClosure]string // enclosing instance -> closure node -> lambda instance
	cnameOf      map[string]string                  // instance -> C function name (deduped)
	reps         []string                           // representative instances (one C function each)
	exportSrc    map[string]bool                    // source names declared `export func`
	exportInst   map[string]string                  // export src name -> the instance the host calls (#841)
	floatArgs    []int                              // slots passed to float(); lets a warning spot int-defaulted export params
	numDefaulted map[int]bool                       // slot roots defaulted KNum->KInt (never concretely int)
	hasMainFn    bool                               // program defines a main function
	globalSlot   map[string]int                     // package-global name -> type slot
	globalOrder  []string                           // package globals in declaration order

	// diagnostic provenance (issue #551): tracks which slots a `:=` actually
	// redeclared, so a mismatch error only appends the "does not shadow" hint
	// when a redeclaration is genuinely involved, instead of on every local.
	redeclared []int // slots that a `:=` actually redeclared (reused an existing name)

	// instance reuse (#957): a finished instance whose parameter AND return
	// types came out fully concrete is recorded in reuseBySig; a later call
	// site with identically-typed arguments reuses it instead of generating
	// the whole body again. Without this, nested helper chains cost one
	// instantiation per call PATH — exponential in the call depth — even
	// though finalizeMono would collapse every copy to a single C function.
	reuseBySig map[string][]reuseCand

	// eagerErr is the first union failure seen while addPair applied
	// constraints eagerly (kinds must be known during instantiation for the
	// reuse above to fire at all). solve reports it before re-walking pairs.
	eagerErr error
	noEager  bool // legacy mode: no eager unions, no instance reuse
	eagerA   int
	eagerB   int
	eagerSrc Expr
	eagerFn  string

	prog   *Program          // the program being checked (for whole-program analyses)
	frozen *frozenAnalysis   // freeze() sharing facts, computed lazily (freeze.go)
}

// reuseCand is a finished instance eligible for call-site reuse: paramKey is
// the rigid (fully concrete) rendering of its parameter types; eligibility
// already required rigid returns too — see registerReuse.
type reuseCand struct {
	paramKey string
	inst     string
}

// isRedeclared reports whether any slot marked as `:=`-redeclared now belongs to
// the same equivalence class as root (root must already be c.find'd).
func (c *Checker) isRedeclared(root int) bool {
	for _, s := range c.redeclared {
		if c.find(s) == root {
			return true
		}
	}
	return false
}

// IsLocal reports whether name is a parameter or local of the given instance (so
// codegen can tell a shadowing local from a package global of the same name).
func (c *Checker) IsLocal(inst, name string) bool {
	_, ok := c.vars[inst][name]
	return ok
}

// IsGlobal reports whether name is a declared package global.
func (c *Checker) IsGlobal(name string) bool { _, ok := c.globalSlot[name]; return ok }

// GlobalOrder returns the package globals in declaration order.
func (c *Checker) GlobalOrder() []string { return c.globalOrder }

// GlobalCType returns the C type of a package global.
func (c *Checker) GlobalCType(name string) string { return c.ctypeSlot(c.globalSlot[name]) }

// GlobalKind returns the inferred kind of a package global (for zero values).
func (c *Checker) GlobalKind(name string) Kind { return c.kindOf(c.globalSlot[name]) }

// HasMain reports whether the program defines a main function.
func (c *Checker) HasMain() bool { return c.hasMainFn }

// ExportNames returns the source names of every `export func` that survived to a
// representative instance — the names a wasm build exports to the host (each C
// function carries an export_name attribute, so JS sees the clean name).
func (c *Checker) ExportNames() []string {
	seen := map[string]bool{}
	var out []string
	for _, inst := range c.reps {
		src := c.instFn[inst].Name
		if c.exportSrc[src] && !seen[src] {
			seen[src] = true
			out = append(out, src)
		}
	}
	return out
}

// ExportCName returns the C name of the single instance exported to the host
// under src — the export root's instance, which may be a reused internal
// instantiation (#841). Empty when src is not an export. Call after
// finalizeMono: deduplicated instances share the representative's C name, so
// comparing CName(inst) picks the rep that carries the export_name attribute.
func (c *Checker) ExportCName(src string) string {
	inst, ok := c.exportInst[src]
	if !ok {
		return ""
	}
	return c.cnameOf[inst]
}

// rangeUse defers a for-range: once base resolves, key/val are bound to the
// index+element (slice/string) or key+value (map) types.
type rangeUse struct {
	base   int
	key    int
	val    int
	hasVal bool
	// src is the ranged expression — kept so a deferred union failure can name
	// what supplied the conflicting type (issue #811).
	src Expr
	// in names the source function — see fieldUse.in.
	in string
}

// indexUse defers x[i]: once base resolves to a slice or map, idx and result
// are unified with the element (slice) or key/value (map) types.
type indexUse struct {
	base   int
	idx    int
	result int
	// src is the value expression (result mismatches); idxSrc the index
	// expression (index mismatches) — see rangeUse.src.
	src    Expr
	idxSrc Expr
	// in names the source function, so a deferred-resolution failure can say
	// where — same role as fieldUse.in.
	in string
}

// sliceUse defers x[lo:hi]: the result keeps the base's type, so once base
// resolves it must be a slice, string, or bytes — anything else would reach
// codegen as an mfl_subslice call on a non-slice and fail inside cc (#814).
type sliceUse struct {
	base int
	// in names the source function — same role as indexUse.in.
	in string
}

type plusCons struct {
	l, r, res int
	src       Expr   // the `+` expression, for the #551 mismatch cause
	fn        string // source function that generated the constraint
}

// funcSig is a function value's signature: parameter slots and a single return
// slot (ret < 0 means void).
type funcSig struct {
	params []int
	ret    int
}

// fieldUse defers a struct field access/assignment: once base resolves to a
// struct, result is unified with the field's declared type.
type fieldUse struct {
	base   int
	field  string
	result int
	// in is the function the field was touched in, kept solely so a type
	// mismatch on it can say where. `resolveDeferred` runs long after the
	// statement it came from, so there is nothing else left to name.
	in string
}

func newSlot(c *Checker, k Kind) int {
	c.parent = append(c.parent, len(c.parent))
	c.kind = append(c.kind, k)
	c.elem = append(c.elem, -1)
	c.sname = append(c.sname, "")
	c.mkey = append(c.mkey, -1)
	c.mval = append(c.mval, -1)
	c.fsig = append(c.fsig, nil)
	return len(c.parent) - 1
}

// newLocal makes a fresh slot for a named local of instance inst, registering it
// in the variable environment and declaration order. It folds the repeated
// newSlot + env-bind + localOrder-append pattern into one call so the binding
// sites (`:=`, range, select-recv, multi-assign) stay in lockstep.
func (c *Checker) newLocal(inst, name string) int {
	slot := newSlot(c, KVar)
	c.vars[inst][name] = slot
	c.localOrder[inst] = append(c.localOrder[inst], name)
	return slot
}

// newFuncSlot makes a KFunc slot with the given signature.
func newFuncSlot(c *Checker, sig *funcSig) int {
	s := newSlot(c, KFunc)
	c.fsig[s] = sig
	return s
}

// funcOf forces slot to be a function value of the given parameter arity and
// returns its signature.
func (c *Checker) funcOf(slot, arity int) (*funcSig, error) {
	r := c.find(slot)
	if c.kind[r] == KFunc && c.fsig[r] != nil {
		// Now that pairs union eagerly a slot can already be KFunc here; an
		// arity mismatch must still be an error, not an out-of-range params
		// access in the caller (previously only reachable via deferred solve).
		if len(c.fsig[r].params) != arity {
			return nil, fmt.Errorf("function arity mismatch: %d vs %d", arity, len(c.fsig[r].params))
		}
		return c.fsig[r], nil
	}
	params := make([]int, arity)
	for i := range params {
		params[i] = newSlot(c, KVar)
	}
	sig := &funcSig{params: params, ret: newSlot(c, KVar)}
	if _, err := c.union(slot, newFuncSlot(c, sig)); err != nil {
		return nil, err
	}
	return c.fsig[c.find(slot)], nil
}

// newMapSlot makes a KMap slot with the given key and value slots.
func newMapSlot(c *Checker, keySlot, valSlot int) int {
	s := newSlot(c, KMap)
	c.mkey[s] = keySlot
	c.mval[s] = valSlot
	return s
}

// mapKV forces slot to be a map and returns its key and value slots.
func (c *Checker) mapKV(slot int) (int, int, error) {
	r := c.find(slot)
	if c.kind[r] == KMap && c.mkey[r] >= 0 && c.mval[r] >= 0 {
		return c.mkey[r], c.mval[r], nil
	}
	k := newSlot(c, KVar)
	v := newSlot(c, KVar)
	m := newMapSlot(c, k, v)
	if _, err := c.union(slot, m); err != nil {
		return 0, 0, err
	}
	rr := c.find(slot)
	return c.mkey[rr], c.mval[rr], nil
}

// newSliceSlot makes a KSlice slot whose element is the given slot.
func newSliceSlot(c *Checker, elemSlot int) int {
	s := newSlot(c, KSlice)
	c.elem[s] = elemSlot
	return s
}

// newStructSlot makes a KStruct slot for the named struct type.
func newStructSlot(c *Checker, name string) int {
	s := newSlot(c, KStruct)
	c.sname[s] = name
	return s
}

// newChanSlot makes a KChan slot whose element is the given slot.
func newChanSlot(c *Checker, elemSlot int) int {
	s := newSlot(c, KChan)
	c.elem[s] = elemSlot
	return s
}

// chanElem forces slot to be a channel and returns its element slot.
func (c *Checker) chanElem(slot int) (int, error) {
	r := c.find(slot)
	if c.kind[r] == KChan && c.elem[r] >= 0 {
		return c.elem[r], nil
	}
	e := newSlot(c, KVar)
	s := newChanSlot(c, e)
	if _, err := c.union(slot, s); err != nil {
		return 0, err
	}
	return c.elem[c.find(slot)], nil
}

// typeSlot builds a fresh slot for a declared type string: int, float, bool,
// string, a struct name, or []elem.
func (c *Checker) typeSlot(t string) (int, error) {
	if strings.HasPrefix(t, "[]") {
		e, err := c.typeSlot(t[2:])
		if err != nil {
			return 0, err
		}
		return newSliceSlot(c, e), nil
	}
	if strings.HasPrefix(t, "chan ") {
		e, err := c.typeSlot(strings.TrimPrefix(t, "chan "))
		if err != nil {
			return 0, err
		}
		return newChanSlot(c, e), nil
	}
	if strings.HasPrefix(t, "map[") {
		kt, vt, err := splitMapType(t)
		if err != nil {
			return 0, err
		}
		ks, err := c.typeSlot(kt)
		if err != nil {
			return 0, err
		}
		vs, err := c.typeSlot(vt)
		if err != nil {
			return 0, err
		}
		return newMapSlot(c, ks, vs), nil
	}
	switch t {
	case "int":
		return newSlot(c, KInt), nil
	case "float":
		return newSlot(c, KFloat), nil
	case "bool":
		return newSlot(c, KBool), nil
	case "string":
		return newSlot(c, KString), nil
	case "bytes":
		return newSlot(c, KBytes), nil
	case "func":
		return newSlot(c, KFunc), nil // signature filled in by unification
	}
	if _, ok := c.structs[t]; ok {
		return newStructSlot(c, t), nil
	}
	return 0, fmt.Errorf("unknown type %q", t)
}

// splitMapType splits "map[KEY]VAL" into its key and value type strings,
// honoring nested brackets in the key (e.g. map[[]int]string).
func splitMapType(t string) (string, string, error) {
	inner := t[len("map["):]
	depth := 0
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '[':
			depth++
		case ']':
			if depth == 0 {
				return inner[:i], inner[i+1:], nil
			}
			depth--
		}
	}
	return "", "", fmt.Errorf("malformed map type %q", t)
}

// fieldType returns the declared type string of a struct field.
func (c *Checker) fieldType(structName, field string) (string, bool) {
	td, ok := c.structs[structName]
	if !ok {
		return "", false
	}
	for _, f := range td.Fields {
		if f.Name == field {
			return f.Type, true
		}
	}
	return "", false
}

// sliceElem forces slot to be a slice and returns its element slot.
func (c *Checker) sliceElem(slot int) (int, error) {
	r := c.find(slot)
	if c.kind[r] == KSlice && c.elem[r] >= 0 {
		return c.elem[r], nil
	}
	e := newSlot(c, KVar)
	s := newSliceSlot(c, e)
	if _, err := c.union(slot, s); err != nil {
		return 0, err
	}
	return c.elem[c.find(slot)], nil
}

func (c *Checker) find(i int) int {
	for c.parent[i] != i {
		c.parent[i] = c.parent[c.parent[i]]
		i = c.parent[i]
	}
	return i
}

// reconcile merges two kinds, returning the merged kind or an error.
func reconcile(a, b Kind) (Kind, error) {
	if a == b {
		return a, nil
	}
	if a == KVar {
		return b, nil
	}
	if b == KVar {
		return a, nil
	}
	// numeric flex
	if a == KNum && isNumeric(b) {
		return b, nil
	}
	if b == KNum && isNumeric(a) {
		return a, nil
	}
	return KVar, fmt.Errorf("type mismatch: %s vs %s", a, b)
}

func (c *Checker) union(a, b int) (bool, error) {
	ra, rb := c.find(a), c.find(b)
	if ra == rb {
		return false, nil
	}
	merged, err := reconcile(c.kind[ra], c.kind[rb])
	if err != nil {
		return false, err
	}
	// merge element slots when joining slices or channels
	var ea, eb int = -1, -1
	if merged == KSlice || merged == KChan {
		ea, eb = c.elem[ra], c.elem[rb]
	}
	if merged == KStruct {
		na, nb := c.sname[ra], c.sname[rb]
		if na != "" && nb != "" && na != nb {
			return false, fmt.Errorf("type mismatch: struct %s vs %s", na, nb)
		}
	}
	var sigA, sigB *funcSig
	if merged == KFunc {
		sigA, sigB = c.fsig[ra], c.fsig[rb]
		if sigA != nil && sigB != nil && len(sigA.params) != len(sigB.params) {
			return false, fmt.Errorf("function arity mismatch: %d vs %d", len(sigA.params), len(sigB.params))
		}
	}
	c.parent[rb] = ra
	if c.indexClass != nil && len(c.indexClass[rb]) > 0 {
		c.indexClass[ra] = append(c.indexClass[ra], c.indexClass[rb]...)
		delete(c.indexClass, rb)
	}
	c.kind[ra] = merged
	if merged == KSlice || merged == KChan {
		keep := ea
		if keep < 0 {
			keep = eb
		}
		c.elem[ra] = keep
		if ea >= 0 && eb >= 0 && ea != eb {
			if _, err := c.union(ea, eb); err != nil {
				return false, err
			}
		}
	}
	if merged == KStruct {
		if c.sname[ra] == "" {
			c.sname[ra] = c.sname[rb]
		}
	}
	if merged == KMap {
		mka, mkb := c.mkey[ra], c.mkey[rb]
		mva, mvb := c.mval[ra], c.mval[rb]
		if mka < 0 {
			c.mkey[ra] = mkb
		}
		if mva < 0 {
			c.mval[ra] = mvb
		}
		if mka >= 0 && mkb >= 0 && mka != mkb {
			if _, err := c.union(mka, mkb); err != nil {
				return false, err
			}
		}
		if mva >= 0 && mvb >= 0 && mva != mvb {
			if _, err := c.union(mva, mvb); err != nil {
				return false, err
			}
		}
	}
	if merged == KFunc {
		keep := sigA
		if keep == nil {
			keep = sigB
		}
		c.fsig[ra] = keep
		if sigA != nil && sigB != nil && sigA != sigB {
			for i := range sigA.params {
				if _, err := c.union(sigA.params[i], sigB.params[i]); err != nil {
					return false, err
				}
			}
			if sigA.ret >= 0 && sigB.ret >= 0 {
				if _, err := c.union(sigA.ret, sigB.ret); err != nil {
					return false, err
				}
			}
		}
	}
	return true, nil
}

func (c *Checker) kindOf(slot int) Kind { return c.kind[c.find(slot)] }

// returnArity finds a function's number of return values: the count in the
// first return statement that has values (searching nested blocks), else 0.
func returnArity(body []Stmt) int {
	for _, s := range body {
		switch st := s.(type) {
		case *ReturnStmt:
			if len(st.Vals) > 0 {
				return len(st.Vals)
			}
		case *IfStmt:
			if n := returnArity(st.Then); n > 0 {
				return n
			}
			if n := returnArity(st.Else); n > 0 {
				return n
			}
		case *WhileStmt:
			if n := returnArity(st.Body); n > 0 {
				return n
			}
		case *RangeStmt:
			if n := returnArity(st.Body); n > 0 {
				return n
			}
		case *ArenaStmt:
			if n := returnArity(st.Body); n > 0 {
				return n
			}
		}
	}
	return 0
}

// funcArity is a function's number of return values: its named returns, or the
// count inferred from its return statements.
func funcArity(fn *FuncDecl) int {
	if len(fn.Returns) > 0 {
		return len(fn.Returns)
	}
	return returnArity(fn.Body)
}

// describeSingleRHS says what the right-hand side of a multi-assignment
// actually yields, by name where there is a name to give. The mirror-image
// mistake — using a multi-return function as if it returned one — has always
// produced an excellent message ("grab returns 2 values; use a
// multi-assignment"), and this is that message's twin: the compiler knows the
// callee and its arity at this point and used to discard both.
func describeSingleRHS(c *Checker, rhs Expr) string {
	call, ok := rhs.(*Call)
	if !ok {
		return "the right-hand side is a single value"
	}
	if srcFn, isUser := c.funcs[call.Callee]; isUser {
		return fmt.Sprintf("%s returns %s", call.Callee, pluralVals(funcArity(srcFn)))
	}
	return fmt.Sprintf("%s yields a single value", call.Callee)
}

func pluralVars(n int) string {
	if n == 1 {
		return "1 variable on the left"
	}
	return fmt.Sprintf("%d variables on the left", n)
}

// srcFnName is a function's declared name: instantiated clones carry a "$N"
// suffix that is an implementation detail of specialization and means nothing
// to the person reading the error. `slotVar` already does this via instFn; a
// message built from a *FuncDecl has to do it by hand.
func srcFnName(name string) string {
	if i := strings.IndexByte(name, '$'); i >= 0 {
		return name[:i]
	}
	return name
}

func pluralVals(n int) string {
	if n == 1 {
		return "1 value"
	}
	return fmt.Sprintf("%d values", n)
}

// instantiateExport roots an `export func` (#841). When the function already
// has exactly one instance — created as a callee while main (or an earlier
// export) was checked — that instance IS the export: reusing it keeps the
// host-facing signature identical to the internal call site's instead of
// adding a second, default-int-typed instance that would also carry the
// export name. With zero or several instances there is no unique internal
// signature to reuse, so a fresh root instance is made (its unconstrained
// parameters default to int, as before).
func (c *Checker) instantiateExport(name string) (string, error) {
	var sole string
	n := 0
	for _, inst := range c.instOrder {
		if c.instFn[inst].Name == name {
			sole = inst
			n++
		}
	}
	if n == 1 {
		return sole, nil
	}
	return c.instantiate(name)
}

// instantiate creates a fresh specialization of a function (new parameter,
// return, and local slots) and generates its body's constraints. A recursive
// call reuses the in-progress instance (monomorphic recursion). The caller
// unifies the call arguments with the instance's parameters.
func (c *Checker) instantiate(name string) (string, error) {
	return c.instantiateArgs(name, nil, false)
}

// instantiateArgs is instantiate plus call-site awareness (#957). When the
// caller's argument slots are passed (preunify), they are unified with the
// new instance's parameters BEFORE the body is generated — so kinds flow
// into nested calls instead of arriving only after the whole subtree has
// been checked — and a finished instance with an identical rigid signature
// is reused instead of re-checking the body once per call path.
func (c *Checker) instantiateArgs(name string, argSlots []int, preunify bool) (string, error) {
	if cur, ok := c.instStack[name]; ok {
		return cur, nil
	}
	preunify = preunify && !c.noEager
	if preunify && len(argSlots) > 0 {
		if inst, ok := c.reusableInstance(name, argSlots); ok {
			return inst, nil
		}
	}
	fn := c.funcs[name]
	inst := fmt.Sprintf("%s$%d", name, c.instCounter)
	c.instCounter++
	c.instFn[inst] = fn
	c.instOrder = append(c.instOrder, inst)

	params := make([]int, len(fn.Params))
	env := map[string]int{}
	for i, p := range fn.Params {
		params[i] = newSlot(c, KVar)
		env[p] = params[i]
	}
	c.funcParam[inst] = params
	c.vars[inst] = env
	// return slots: when named, each is also a zero-initialized local in scope
	arity := len(fn.Returns)
	if arity == 0 {
		arity = returnArity(fn.Body)
	}
	rets := make([]int, arity)
	for i := range rets {
		rets[i] = newSlot(c, KVar)
		if i < len(fn.Returns) {
			env[fn.Returns[i]] = rets[i]
			c.localOrder[inst] = append(c.localOrder[inst], fn.Returns[i])
		}
	}
	c.funcRets[inst] = rets
	c.nodeSlot[inst] = map[Node]int{}
	c.callInst[inst] = map[*Call]string{}
	c.closureInst[inst] = map[*MakeClosure]string{}

	// Pin the parameters to the call's argument types up front: the caller
	// records the same constraint via addPair after we return, so this early
	// union changes only WHEN kinds are known, never the constraint set.
	// (Params are fresh KVar slots, so the union cannot fail here.)
	if preunify && len(argSlots) == len(params) {
		for i := range params {
			if _, err := c.union(params[i], argSlots[i]); err != nil && c.eagerErr == nil {
				c.eagerErr = err
				c.eagerA, c.eagerB, c.eagerSrc, c.eagerFn = params[i], argSlots[i], c.curExpr, c.curFn
			}
		}
	}

	prev, had := c.instStack[name]
	c.instStack[name] = inst
	prevFn := c.curFn
	c.curFn = name
	syn := &FuncDecl{Name: inst, Params: fn.Params, Returns: fn.Returns, Body: fn.Body, IsLambda: fn.IsLambda, NumCaptures: fn.NumCaptures}
	for _, s := range fn.Body {
		if err := c.genStmt(syn, s); err != nil {
			c.curFn = prevFn
			return "", err
		}
	}
	c.curFn = prevFn
	if had {
		c.instStack[name] = prev
	} else {
		delete(c.instStack, name)
	}
	c.registerReuse(inst, fn.Name, params, rets)
	return inst, nil
}

// rigidTypeString renders a slot's type only when it is fully concrete — no
// KVar or KNum reachable anywhere inside — and "" otherwise. Instance reuse
// (#957) keys on this: a signature that is not rigid can still be refined by
// a later call's context, which is precisely the polymorphism
// monomorphization exists for, so only rigid signatures may be shared.
func (c *Checker) rigidTypeString(slot int) string {
	r := c.find(slot)
	switch c.kind[r] {
	case KInt:
		return "int"
	case KFloat:
		return "float"
	case KBool:
		return "bool"
	case KString:
		return "string"
	case KBytes:
		return "bytes"
	case KVoid:
		return "void"
	case KStruct:
		if c.sname[r] == "" {
			return ""
		}
		return c.sname[r]
	case KSlice:
		if c.elem[r] >= 0 {
			if e := c.rigidTypeString(c.elem[r]); e != "" {
				return "[]" + e
			}
		}
	case KChan:
		if c.elem[r] >= 0 {
			if e := c.rigidTypeString(c.elem[r]); e != "" {
				return "chan " + e
			}
		}
	case KMap:
		if c.mkey[r] >= 0 && c.mval[r] >= 0 {
			if k := c.rigidTypeString(c.mkey[r]); k != "" {
				if v := c.rigidTypeString(c.mval[r]); v != "" {
					return "map[" + k + "]" + v
				}
			}
		}
	case KFunc:
		sig := c.fsig[r]
		if sig == nil {
			return ""
		}
		var b strings.Builder
		b.WriteString("func(")
		for i, p := range sig.params {
			if i > 0 {
				b.WriteByte(',')
			}
			s := c.rigidTypeString(p)
			if s == "" {
				return ""
			}
			b.WriteString(s)
		}
		b.WriteByte(')')
		if sig.ret >= 0 {
			s := c.rigidTypeString(sig.ret)
			if s == "" {
				return ""
			}
			b.WriteString("->" + s)
		}
		return b.String()
	}
	return ""
}

// registerReuse records a finished instance for call-site reuse (#957) when
// its whole signature — parameters AND returns — is fully concrete. Anything
// less could still be refined by a later call's context; reusing it would
// merge constraints that fresh instances keep apart (e.g. a return type each
// caller pins differently), so only rigid signatures qualify.
func (c *Checker) registerReuse(inst, src string, params, rets []int) {
	var b strings.Builder
	b.WriteByte('(')
	for i, p := range params {
		if i > 0 {
			b.WriteByte(',')
		}
		s := c.rigidTypeString(p)
		if s == "" {
			return
		}
		b.WriteString(s)
	}
	b.WriteByte(')')
	paramKey := b.String()
	b.WriteString("->(")
	for i, r := range rets {
		if i > 0 {
			b.WriteByte(',')
		}
		s := c.rigidTypeString(r)
		if s == "" {
			return
		}
		b.WriteString(s)
	}
	b.WriteByte(')')
	c.reuseBySig[src] = append(c.reuseBySig[src], reuseCand{paramKey: paramKey, inst: inst})
}

// reusableInstance returns a completed instance of name whose rigid parameter
// signature equals the call's argument types, if one exists. The caller still
// unifies the arguments with the instance's parameters and reads its returns,
// exactly as for a fresh instance — reuse only skips re-generating the body,
// which finalizeMono would have deduplicated anyway.
func (c *Checker) reusableInstance(name string, argSlots []int) (string, bool) {
	var b strings.Builder
	b.WriteByte('(')
	for i, a := range argSlots {
		if i > 0 {
			b.WriteByte(',')
		}
		s := c.rigidTypeString(a)
		if s == "" {
			return "", false
		}
		b.WriteString(s)
	}
	b.WriteByte(')')
	key := b.String()
	for _, cand := range c.reuseBySig[name] {
		if cand.paramKey == key {
			return cand.inst, true
		}
	}
	return "", false
}

// Check infers types for the program, returning an error on a type clash.
func Check(p *Program) (*Checker, error) {
	return checkImpl(p, false)
}

// CheckAll is Check with every declared function as an instantiation root
// (#645): `machin check --all` typechecks library functions that nothing
// calls yet — exactly the case where completeness matters more than
// dead-code pruning. Monomorphization is unchanged; this only widens the
// root set.
func CheckAll(p *Program) (*Checker, error) {
	return checkImpl(p, true)
}

func checkImpl(p *Program, allRoots bool) (*Checker, error) {
	return checkMode(p, allRoots, false)
}

// checkSurface types a library for `guide --framework` (#712): every function is
// a root, callers before callees, and c.free records the slots nothing constrained.
func checkSurface(p *Program) (*Checker, error) {
	return checkMode(p, true, true)
}

func checkMode(p *Program, allRoots, surface bool) (*Checker, error) {
	c, err := checkModeEager(p, allRoots, surface, true)
	if err != nil {
		// The eager path (#957) unions constraints in a different order than
		// the deferred walk, so its diagnostics can name a different pair.
		// Errors are rare: redo the check the legacy way for stable messages.
		return checkModeEager(p, allRoots, surface, false)
	}
	return c, err
}

func checkModeEager(p *Program, allRoots, surface, eager bool) (*Checker, error) {
	c := &Checker{
		noEager:      !eager,
		prog:         p,
		free:         map[int]bool{},
		funcs:        map[string]*FuncDecl{},
		funcParam:    map[string][]int{},
		funcRets:     map[string][]int{},
		vars:         map[string]map[string]int{},
		localOrder:   map[string][]string{},
		nodeSlot:     map[string]map[Node]int{},
		structs:      map[string]*TypeDecl{},
		instFn:       map[string]*FuncDecl{},
		instStack:    map[string]string{},
		reuseBySig:   map[string][]reuseCand{},
		callInst:     map[string]map[*Call]string{},
		closureInst:  map[string]map[*MakeClosure]string{},
		externs:      map[string]*ExternFunc{},
		exportInst:   map[string]string{},
		numDefaulted: map[int]bool{},
	}
	c.cBool = newSlot(c, KBool)
	c.cString = newSlot(c, KString)
	c.cVoid = newSlot(c, KVoid)
	c.cInt = newSlot(c, KInt)
	c.cFloat = newSlot(c, KFloat)
	c.cBytes = newSlot(c, KBytes)

	// 0. register struct types and validate their field types
	for _, td := range p.Types {
		if _, dup := c.structs[td.Name]; dup {
			return nil, fmt.Errorf("duplicate type %q", td.Name)
		}
		c.structs[td.Name] = td
	}
	for _, td := range p.Types {
		for _, f := range td.Fields {
			if err := c.checkTypeName(f.Type); err != nil {
				return nil, fmt.Errorf("type %s field %s: %w", td.Name, f.Name, err)
			}
		}
	}

	// 1. register functions
	var exported []string
	c.exportSrc = map[string]bool{}
	for _, fn := range p.Funcs {
		// A user function may not shadow a builtin: at call sites the builtin wins,
		// so the function would be silently ignored (a confusing footgun). Externs
		// may shadow a builtin (intentional — the FFI symbol replaces it).
		if isBuiltinName(fn.Name) {
			return nil, fmt.Errorf("function %q shadows the builtin %q — it would be silently ignored at call sites; rename it", fn.Name, fn.Name)
		}
		if _, dup := c.funcs[fn.Name]; dup {
			return nil, fmt.Errorf("duplicate function %q", fn.Name)
		}
		// Two parameters, two named returns, or a parameter and a named
		// return sharing a name all alias the same local slot in env (see
		// instantiate), and downstream that collides as two C declarations
		// of the same identifier — cc would reject it with an opaque
		// symbol error instead of a clear MFL-level diagnostic.
		seen := map[string]string{}
		for _, p := range fn.Params {
			if _, dup := seen[p]; dup {
				return nil, fmt.Errorf("function %q: duplicate parameter %q", fn.Name, p)
			}
			seen[p] = "parameter"
		}
		for _, r := range fn.Returns {
			switch seen[r] {
			case "parameter":
				return nil, fmt.Errorf("function %q: parameter %q has the same name as a named return value", fn.Name, r)
			case "named return value":
				return nil, fmt.Errorf("function %q: duplicate named return value %q", fn.Name, r)
			}
			seen[r] = "named return value"
		}
		c.funcs[fn.Name] = fn
		if fn.Exported {
			exported = append(exported, fn.Name)
			c.exportSrc[fn.Name] = true
		}
	}
	_, hasMain := c.funcs["main"]
	c.hasMainFn = hasMain
	// A program needs an entry point: a main, or — for a library target (wasm) —
	// at least one `export func`. Exported functions are reachability roots too.
	// `check --all` (#645) checks libraries that have neither — every declaration
	// is a root, so no entry point is required.
	if !hasMain && len(exported) == 0 && !allRoots {
		return nil, fmt.Errorf("no main function defined (and no exported functions)")
	}
	// register foreign (extern) functions; their signatures are fixed, not inferred
	var ffiTypeOK func(t string) bool
	ffiTypeOK = func(t string) bool {
		if t == "" || isFFIScalar(t) {
			return true
		}
		if isCallbackType(t) {
			// cb(t1,t2)ret (Phase 4a of #305): every param and the return must
			// themselves be plain FFI scalars — a callback can't take a cstruct
			// or another callback, since it degenerates to a raw C fn pointer.
			params, ret := parseCallbackType(t)
			for _, p := range params {
				if !isFFIScalar(p) {
					return false
				}
			}
			return ret == "" || isFFIScalar(ret)
		}
		if strings.HasPrefix(t, "*") {
			return true // *Name: deref an MFL int (ptr) to a header C type, by value
		}
		if strings.HasSuffix(t, "*") {
			_, ok := c.structs[strings.TrimSuffix(t, "*")]
			return ok // Name*: inout, pass an MFL cstruct by pointer with writeback
		}
		_, ok := c.structs[t]
		return ok
	}
	// the set of all declared cstruct names, so a cstruct field may be another
	// cstruct (nested by-value structs — e.g. raylib Camera3D holds Vector3s)
	cstructNames := map[string]bool{}
	for _, ed := range p.Externs {
		for _, cs := range ed.Structs {
			cstructNames[cs.Name] = true
		}
	}
	for _, ed := range p.Externs {
		for _, cs := range ed.Structs {
			for _, f := range cs.Fields {
				if !isFFINumeric(f.CType) && !cstructNames[f.CType] && f.CType != "ptr" {
					return nil, fmt.Errorf("cstruct %s field %s: %q is not a numeric C type, a declared cstruct, or ptr", cs.Name, f.Name, f.CType)
				}
			}
		}
		for _, ef := range ed.Funcs {
			f := ef
			if _, dup := c.externs[f.Name]; dup {
				return nil, fmt.Errorf("duplicate extern fn %q", f.Name)
			}
			if _, clash := c.funcs[f.Name]; clash {
				return nil, fmt.Errorf("extern fn %q clashes with a function", f.Name)
			}
			for _, pt := range f.Params {
				if !ffiTypeOK(pt) {
					return nil, fmt.Errorf("extern fn %s: unknown parameter type %q", f.Name, pt)
				}
			}
			if !ffiTypeOK(f.Ret) {
				return nil, fmt.Errorf("extern fn %s: unknown return type %q", f.Name, f.Ret)
			}
			c.externs[f.Name] = &f
		}
	}
	// 1b. package globals: type each one from its initializer, in declaration order
	//     (a later global may reference an earlier one). They live in a synthetic
	//     "$globals" context; references resolve through the globalSlot fallback in
	//     genExpr/AssignStmt, so functions and globals share the same variables.
	c.globalSlot = map[string]int{}
	if len(p.Globals) > 0 {
		gfn := &FuncDecl{Name: "$globals"}
		c.vars["$globals"] = map[string]int{}
		c.nodeSlot["$globals"] = map[Node]int{}
		c.callInst["$globals"] = map[*Call]string{}
		c.closureInst["$globals"] = map[*MakeClosure]string{}
		c.instStack["$globals"] = "$globals"
		for _, g := range p.Globals {
			vs, err := c.genExpr(gfn, g.Init)
			if err != nil {
				return nil, fmt.Errorf("global %s: %w", g.Name, err)
			}
			slot := newSlot(c, KVar)
			c.addPair(slot, vs)
			c.globalSlot[g.Name] = slot
			c.globalOrder = append(c.globalOrder, g.Name)
		}
		delete(c.instStack, "$globals")
	}
	// 2. instantiate from the roots; every reachable function is specialized per
	//    concrete call-site type (monomorphization). main is a root when present;
	//    each `export func` is also a root (kept even if main never calls it), with
	//    its parameter types inferred from the function body.
	if hasMain {
		if _, err := c.instantiate("main"); err != nil {
			return nil, err
		}
	}
	for _, name := range exported {
		inst, err := c.instantiateExport(name)
		if err != nil {
			return nil, err
		}
		c.exportInst[name] = inst
	}
	// --all (#645): every declaration with NO instance yet is also a root, so
	// unreachable library functions get typechecked too. Functions already
	// instantiated as callees are skipped — their bodies were checked under
	// real call-site types, and a free-param root would only add false
	// positives (e.g. an ambiguous struct field the caller already pinned).
	// Declaration order keeps instance naming deterministic.
	if allRoots {
		instantiated := map[string]bool{}
		for _, inst := range c.instOrder {
			instantiated[c.instFn[inst].Name] = true
		}
		roots := p.Funcs
		if surface {
			roots = callersFirst(p.Funcs)
		}
		for _, fn := range roots {
			if instantiated[fn.Name] {
				continue
			}
			instantiated[fn.Name] = true
			if _, err := c.instantiate(fn.Name); err != nil {
				return nil, err
			}
		}
	}
	// 3. solve
	if err := c.solve(); err != nil {
		return nil, diagContext(p, err)
	}
	// 3b. resolve deferred x[i] and struct field uses now that bases have a type
	if err := c.resolveDeferred(); err != nil {
		return nil, diagContext(p, err)
	}
	// 4. defaults — return slots (if any) default to int like other slots; a
	// function with no return slots is void.
	for i := range c.parent {
		r := c.find(i)
		if c.kind[r] == KVar {
			c.free[r] = true // unconstrained; only surfaceType tells it from a real int
		}
		if c.kind[r] == KNum {
			c.numDefaulted[r] = true // flexible numeric that was never concretely int
		}
		if c.kind[r] == KVar || c.kind[r] == KNum {
			c.kind[r] = KInt
		}
	}
	// 5. validate len() arguments now that kinds are fully resolved.
	for _, slot := range c.lenArgs {
		if k := c.kindOf(slot); k != KString && k != KSlice && k != KMap && k != KBytes {
			return nil, fmt.Errorf("len: argument must be a string, slice, map, or bytes, got %s", k)
		}
	}
	// 5b. validate str() arguments: a number, bool, or string.
	for _, slot := range c.strArgs {
		if k := c.kindOf(slot); !isNumeric(k) && k != KBool && k != KString {
			return nil, fmt.Errorf("str: argument must be a number, bool, or string, got %s", k)
		}
	}
	// 6. dedup instances by concrete signature and assign C names
	c.finalizeMono()
	// 7. freeze() contract (issue #873): writes through a read-only-shared
	// value — or handing one to a callee that writes through the parameter —
	// are compile errors, reported like any other check failure.
	if fa := c.analyzeFrozen(); len(fa.errs) > 0 {
		return nil, fmt.Errorf("%s", fa.errs[0])
	}
	return c, nil
}

// finalizeMono deduplicates instances that have identical concrete signatures
// (so a function used twice at the same type yields one C function) and assigns
// each unique instance a C name.
func (c *Checker) finalizeMono() {
	c.cnameOf = map[string]string{}
	repByKey := map[string]string{}
	perSrc := map[string]int{}
	for _, inst := range c.instOrder {
		key := c.instFn[inst].Name + "|" + c.sigString(inst)
		if rep, ok := repByKey[key]; ok {
			c.cnameOf[inst] = c.cnameOf[rep]
			continue
		}
		repByKey[key] = inst
		c.reps = append(c.reps, inst)
		src := c.instFn[inst].Name
		if src == "main" {
			c.cnameOf[inst] = "mfl_main"
		} else {
			c.cnameOf[inst] = fmt.Sprintf("mfl_%s_%d", src, perSrc[src])
			perSrc[src]++
		}
	}
}

// sigString is an instance's canonical concrete signature (for dedup).
func (c *Checker) sigString(inst string) string {
	var b strings.Builder
	b.WriteByte('(')
	for i, p := range c.funcParam[inst] {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(c.typeStringSlot(p))
	}
	b.WriteString(")->(")
	for i, r := range c.funcRets[inst] {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(c.typeStringSlot(r))
	}
	b.WriteByte(')')
	return b.String()
}

func (c *Checker) addPair(a, b int) {
	c.pairs = append(c.pairs, a, b)
	c.pairSrc = append(c.pairSrc, c.curExpr)
	c.pairFn = append(c.pairFn, c.curFn)
	if c.noEager {
		return
	}
	// Apply the equality now too: slot kinds must be known while function
	// bodies are still being instantiated, both for call-site instance reuse
	// (#957) and so nested calls see the types their arguments already have.
	// solve() re-walks the same pairs — a no-op for the ones unioned here —
	// and still owns the deferred `+`/index/field fixpoint. The first failure
	// is recorded and reported by solve, exactly as the deferred walk would.
	if _, err := c.union(a, b); err != nil && c.eagerErr == nil {
		c.eagerErr = err
		c.eagerA, c.eagerB, c.eagerSrc, c.eagerFn = a, b, c.curExpr, c.curFn
	}
}

// checkTypeName validates that a declared type string is known.
func (c *Checker) checkTypeName(t string) error {
	if strings.HasPrefix(t, "[]") {
		return c.checkTypeName(t[2:])
	}
	if strings.HasPrefix(t, "chan ") {
		return c.checkTypeName(strings.TrimPrefix(t, "chan "))
	}
	if strings.HasPrefix(t, "map[") {
		kt, vt, err := splitMapType(t)
		if err != nil {
			return err
		}
		if err := c.checkTypeName(kt); err != nil {
			return err
		}
		return c.checkTypeName(vt)
	}
	switch t {
	case "int", "float", "bool", "string", "bytes", "func":
		return nil
	}
	if _, ok := c.structs[t]; ok {
		return nil
	}
	return fmt.Errorf("unknown type %q", t)
}

// inferIndexBase commits an index expression's still-unbound base to a concrete
// kind (#645): `check --all` roots give parameters no caller to pin their type,
// so `xs[i]` alone cannot resolve. Every kind-forcing constraint (append,
// delete, arithmetic, …) has already run by the time this fires — a base still
// KVar is constrained ONLY by deferred uses, so either commitment yields a
// consistent typing for this throwaway instance. A concretely non-int index
// key (string/bool/struct/…) can only be a map; anything else defaults to
// slice, the common case. Ambiguity that matters (e.g. `m[k]` on a generic
// accessor) still typechecks — callers get their own instances.
func (c *Checker) inferIndexBase(iu indexUse) (bool, error) {
	root := c.find(iu.base)
	wantMap := false
	for _, k := range c.indexClass[root] {
		switch c.kindOf(c.indexUses[k].idx) {
		case KString, KBool, KStruct, KBytes, KSlice, KMap, KChan, KFunc:
			wantMap = true
		}
	}
	var bs int
	if wantMap {
		bs = newMapSlot(c, newSlot(c, KVar), newSlot(c, KVar))
	} else {
		bs = newSliceSlot(c, newSlot(c, KVar))
	}
	if _, err := c.union(iu.base, bs); err != nil {
		return false, err
	}
	return true, nil
}

// inferFieldStruct resolves a field access on an unbound base (#645) by
// finding the declared struct the access must mean: exactly one struct in the
// program may declare the field, otherwise the access is ambiguous and stays
// deferred. On a unique match it unifies the base with that struct's slot and
// reports true; the caller's next fixpoint round then resolves the result.
func (c *Checker) inferFieldStruct(fu fieldUse) (bool, error) {
	match := ""
	count := 0
	for name := range c.structs {
		if _, ok := c.fieldType(name, fu.field); ok {
			match = name
			count++
			if count > 1 {
				return false, nil
			}
		}
	}
	if count != 1 {
		return false, nil
	}
	ss, err := c.typeSlot(match)
	if err != nil {
		return false, err
	}
	if _, err := c.union(fu.base, ss); err != nil {
		return false, err
	}
	return true, nil
}

// resolveDeferred ties off deferred x[i] index and struct field uses. Each is
// resolved once its base expression has a concrete kind; resolving one may give
// another its type (e.g. m[k].field), so this runs to a fixpoint, re-solving
// after each round.
func (c *Checker) resolveDeferred() error {
	fieldDone := make([]bool, len(c.fieldUses))
	indexDone := make([]bool, len(c.indexUses))
	rangeDone := make([]bool, len(c.rangeUses))
	c.indexClass = map[int][]int{}
	for i, iu := range c.indexUses {
		r := c.find(iu.base)
		c.indexClass[r] = append(c.indexClass[r], i)
	}
	defer func() { c.indexClass = nil }()
	for {
		progressed := false
		for i, iu := range c.indexUses {
			if indexDone[i] {
				continue
			}
			// #645: an unbound base (a --all root param) gets committed to
			// slice/map so the index can resolve — see inferIndexBase.
			if c.kindOf(iu.base) == KVar {
				ok, err := c.inferIndexBase(iu)
				if err != nil {
					return err
				}
				if ok {
					progressed = true
				}
			}
			ok, err := c.tryIndex(iu)
			if err != nil {
				return err
			}
			if ok {
				indexDone[i] = true
				progressed = true
			}
		}
		for i, ru := range c.rangeUses {
			if rangeDone[i] {
				continue
			}
			ok, err := c.tryRange(ru)
			if err != nil {
				return err
			}
			if ok {
				rangeDone[i] = true
				progressed = true
			}
		}
		for i, fu := range c.fieldUses {
			if fieldDone[i] {
				continue
			}
			if c.kindOf(fu.base) != KStruct {
				// #645: an unbound base (a `check --all` root param, or an
				// `export func` with no caller to pin its type) can still be
				// inferred when exactly one declared struct has this field —
				// that is the only type the access can mean. Ambiguous or
				// already-committed bases stay deferred to the error below.
				if c.kindOf(fu.base) == KVar {
					ok, err := c.inferFieldStruct(fu)
					if err != nil {
						return err
					}
					// base is now a struct — leave fieldDone unset so the
					// next round resolves fu.result through the normal path.
					if ok {
						progressed = true
					}
				}
				continue
			}
			name := c.sname[c.find(fu.base)]
			ftype, ok := c.fieldType(name, fu.field)
			if !ok {
				return fmt.Errorf("struct %s has no field %q", name, fu.field)
			}
			fs, err := c.typeSlot(ftype)
			if err != nil {
				return err
			}
			if _, err := c.union(fu.result, fs); err != nil {
				return c.annotateField(err, name, fu)
			}
			fieldDone[i] = true
			progressed = true
		}
		if !progressed {
			break
		}
		if err := c.solve(); err != nil {
			return err
		}
	}
	for i, fu := range c.fieldUses {
		if !fieldDone[i] {
			return fmt.Errorf("cannot infer struct type for field .%s%s", fu.field, whereIn(fu.in))
		}
	}
	for i, iu := range c.indexUses {
		if !indexDone[i] {
			return fmt.Errorf("cannot index a non-slice/map value%s", whereIn(iu.in))
		}
	}
	// slice-range bases run AFTER the fixpoint: a KVar here is genuinely
	// unbound (a --all root param), so it defaults to a slice — the same
	// commitment inferIndexBase makes for x[i] (#645). Checking inside the
	// loop would misread a base still awaiting field/index resolution (e.g.
	// p.name[0:1] on a string field) as unbound and pin it to a slice.
	for _, su := range c.sliceUses {
		switch c.kindOf(su.base) {
		case KSlice, KString, KBytes:
		case KVar:
			bs := newSliceSlot(c, newSlot(c, KVar))
			if _, err := c.union(su.base, bs); err != nil {
				return err
			}
		default:
			return fmt.Errorf("cannot slice-range a non-slice/string/bytes value%s", whereIn(su.in))
		}
	}
	for i, ru := range c.rangeUses {
		if !rangeDone[i] {
			return fmt.Errorf("cannot range over this value (need a slice, map, string, or channel)%s", whereIn(ru.in))
		}
	}
	return nil
}

// whereIn renders " in <fn>" for deferred-resolution errors, or "" when the
// use has no recorded function.
func whereIn(fn string) string {
	if fn == "" {
		return ""
	}
	return " in " + fn
}

// tryRange resolves one for-range loop once its base kind is known.
func (c *Checker) tryRange(ru rangeUse) (bool, error) {
	switch c.kindOf(ru.base) {
	case KSlice:
		if _, err := c.union(ru.key, c.cInt); err != nil {
			return false, c.annotateMismatch(err, ru.key, c.cInt, ru.src, ru.in)
		}
		if ru.hasVal {
			e, err := c.sliceElem(ru.base)
			if err != nil {
				return false, err
			}
			if _, err := c.union(ru.val, e); err != nil {
				return false, c.annotateMismatch(err, ru.val, e, ru.src, ru.in)
			}
		}
		return true, nil
	case KString:
		if _, err := c.union(ru.key, c.cInt); err != nil {
			return false, c.annotateMismatch(err, ru.key, c.cInt, ru.src, ru.in)
		}
		if ru.hasVal {
			if _, err := c.union(ru.val, c.cString); err != nil {
				return false, c.annotateMismatch(err, ru.val, c.cString, ru.src, ru.in)
			}
		}
		return true, nil
	case KMap:
		ks, vs, err := c.mapKV(ru.base)
		if err != nil {
			return false, err
		}
		if _, err := c.union(ru.key, ks); err != nil {
			return false, c.annotateMismatch(err, ru.key, ks, ru.src, ru.in)
		}
		if ru.hasVal {
			if _, err := c.union(ru.val, vs); err != nil {
				return false, c.annotateMismatch(err, ru.val, vs, ru.src, ru.in)
			}
		}
		return true, nil
	case KChan:
		// for v := range ch — the single variable is the received element; the
		// loop ends when the channel is closed and drained.
		if ru.hasVal {
			return false, fmt.Errorf("range over a channel takes a single variable%s", whereIn(ru.in))
		}
		e, err := c.chanElem(ru.base)
		if err != nil {
			return false, err
		}
		if _, err := c.union(ru.key, e); err != nil {
			return false, c.annotateMismatch(err, ru.key, e, ru.src, ru.in)
		}
		return true, nil
	}
	return false, nil
}

// tryIndex resolves one x[i]: slice → (idx int, result elem); map → (idx key,
// result value). Returns false if the base kind is not yet known.
func (c *Checker) tryIndex(iu indexUse) (bool, error) {
	switch c.kindOf(iu.base) {
	case KSlice:
		e, err := c.sliceElem(iu.base)
		if err != nil {
			return false, err
		}
		if _, err := c.union(iu.idx, c.cInt); err != nil {
			return false, c.annotateMismatch(err, iu.idx, c.cInt, iu.idxSrc, iu.in)
		}
		if _, err := c.union(iu.result, e); err != nil {
			return false, c.annotateMismatch(err, iu.result, e, iu.src, iu.in)
		}
		return true, nil
	case KMap:
		ks, vs, err := c.mapKV(iu.base)
		if err != nil {
			return false, err
		}
		if _, err := c.union(iu.idx, ks); err != nil {
			return false, c.annotateMismatch(err, iu.idx, ks, iu.idxSrc, iu.in)
		}
		if _, err := c.union(iu.result, vs); err != nil {
			return false, c.annotateMismatch(err, iu.result, vs, iu.src, iu.in)
		}
		return true, nil
	}
	return false, nil
}

// slotVar names the source identifier (if any) behind slot, for a constraint
// generated in source function fn ("" = unknown) — used to turn a bare "string
// vs slice" into a diagnostic that names the offending variable. The second
// result is true for a function-local or parameter (as opposed to a package
// global): a local can collide because `:=` is function-scoped (issue #507).
//
// A variable whose own slot is in the constraint is named first, in whatever
// function it lives: that is a direct link. Otherwise a
// variable that was unified with slot is named, but only one visible to fn, and
// never through a shared basic-type slot: every string in the program joins
// cString's class, so membership there says nothing about this constraint and
// used to blame an unrelated variable in another function (#755).
// Iteration is in declaration order, so the chosen name is deterministic.
func (c *Checker) slotVar(slot int, fn string) (string, bool) {
	if who, local := c.findVar("", func(s int) bool { return s == slot }); who != "" {
		return who, local
	}
	root := c.find(slot)
	for _, shared := range []int{c.cBool, c.cString, c.cVoid, c.cInt, c.cFloat, c.cBytes} {
		if c.find(shared) == root {
			return "", false
		}
	}
	return c.findVar(fn, func(s int) bool { return c.find(s) == root })
}

// findVar returns the first global, or variable of fn's instances, whose slot matches.
func (c *Checker) findVar(fn string, match func(int) bool) (string, bool) {
	for _, name := range c.globalOrder {
		if match(c.globalSlot[name]) {
			return fmt.Sprintf("'%s'", name), false
		}
	}
	for _, inst := range c.instOrder {
		env := c.vars[inst]
		src := inst
		var names []string
		// parameters first (declaration order), then locals/named returns
		if f := c.instFn[inst]; f != nil {
			src = f.Name
			names = append(names, f.Params...)
		}
		if fn != "" && src != fn {
			continue
		}
		names = append(names, c.localOrder[inst]...)
		for _, name := range names {
			if s, ok := env[name]; ok && match(s) {
				return fmt.Sprintf("'%s' in %q", name, src), true
			}
		}
	}
	return "", false
}

// annotateMismatch enriches a bare `type mismatch: A vs B` from union() with the
// identifier whose types collided (e.g. a variable used as a string in one branch
// and a slice in another). The issue this addresses: the message named neither the
// line nor the variable, forcing a manual bisect to find the offender. Naming the
// identifier — and, via the enclosing function, the declaration `check` maps to a
// line — removes the guesswork. Non-mismatch errors and anonymous slots pass
// through unchanged.
// pairSrcAt returns the expression behind pairs[i]/pairs[i+1], or nil.
func (c *Checker) pairSrcAt(i int) Expr {
	if j := i / 2; j < len(c.pairSrc) {
		return c.pairSrc[j]
	}
	return nil
}

// pairFnAt returns the source function that generated pairs[i]/pairs[i+1].
func (c *Checker) pairFnAt(i int) string {
	if j := i / 2; j < len(c.pairFn) {
		return c.pairFn[j]
	}
	return ""
}

// mismatchCause renders the expression that produced the failing constraint,
// but only when it actually adds information: a bare identifier or literal just
// repeats what the message already says, and naming it would be noise.
func mismatchCause(e Expr) string {
	switch e.(type) {
	case nil, *Ident, *IntLit, *FloatLit, *StringLit, *BoolLit:
		return ""
	}
	r := &renderer{complete: true}
	src := r.expr(e, 0)
	if len(src) > 60 {
		src = src[:57] + "..."
	}
	return src
}

func (c *Checker) annotateMismatch(err error, a, b int, src Expr, fn string) error {
	msg := err.Error()
	if !strings.HasPrefix(msg, "type mismatch: ") {
		return err
	}
	who, _ := c.slotVar(a, fn)
	matched := a
	if who == "" {
		who, _ = c.slotVar(b, fn)
		matched = b
	}
	detail := strings.TrimPrefix(msg, "type mismatch: ")
	if who == "" {
		// Anonymous slots — a builtin argument, an append element, a return
		// value — have no variable for slotVar to name. Say which function
		// generated the constraint (and what expression caused it) instead of
		// leaving a bare "type mismatch: A vs B" to bisect by hand.
		if fn != "" {
			return fmt.Errorf("type mismatch in %q: %s%s", fn, detail, causeSuffix(src))
		}
		if cs := causeSuffix(src); cs != "" {
			return fmt.Errorf("%s%s", msg, cs)
		}
		return err
	}
	if c.isRedeclared(c.find(matched)) {
		// The colliding declarations bind one function-scoped slot that a `:=`
		// actually redeclared: MFL does not block-scope `:=`, so the same name in
		// disjoint branches unifies into a single variable rather than shadowing
		// (issue #551). Say so, since a reader with Go instincts expects two
		// independent block-local variables. Only append this hint when a `:=`
		// redeclaration is actually involved — otherwise it is a red herring.
		return fmt.Errorf("type mismatch for %s: %s%s; := does not shadow — variables are function-scoped", who, detail, causeSuffix(src))
	}
	return fmt.Errorf("type mismatch for %s: %s%s", who, detail, causeSuffix(src))
}

// annotateField names the struct field a deferred type mismatch was resolved
// through. `resolveDeferred` unions a field-use slot with the field's declared
// type long after the statement that produced it, so `annotateMismatch` has no
// variable to point at and the error came out as a bare "type mismatch: float
// vs int" — no file, no line, no name, in a compiler that reports local
// variable mismatches beautifully. The struct, the field and the function are
// all in hand at that point.
//
// If the value side does resolve to a variable, say that too: "field 'st' of P"
// tells you what was expected and "from 'best' in \"look\"" tells you what
// supplied it, and between them there is nothing left to bisect.
func (c *Checker) annotateField(err error, structName string, fu fieldUse) error {
	msg := err.Error()
	if !strings.HasPrefix(msg, "type mismatch: ") {
		return err
	}
	detail := strings.TrimPrefix(msg, "type mismatch: ")
	where := ""
	if fu.in != "" {
		where = fmt.Sprintf(" (in %q)", fu.in)
	}
	from := ""
	if who, _ := c.slotVar(fu.result, fu.in); who != "" {
		from = " — from " + who
	}
	return fmt.Errorf("type mismatch for field '%s' of %s: %s%s%s",
		fu.field, structName, detail, from, where)
}

// causeSuffix formats the conflicting expression for an error message.
func causeSuffix(src Expr) string {
	if cause := mismatchCause(src); cause != "" {
		return " — from " + cause
	}
	return ""
}

// tryPlus resolves a `+` constraint immediately when the operand kinds are
// already decidable — the same test solve() applies on every fixpoint round
// (either side string, or either side numeric). Undecidable operands stay in
// c.plus for solve(); resolving there again is a no-op.
func (c *Checker) tryPlus(l, r, res int, src Expr) {
	if c.noEager {
		return
	}
	kl, kr := c.kindOf(l), c.kindOf(r)
	if kl != KString && kr != KString && !isNumeric(kl) && !isNumeric(kr) {
		return
	}
	if _, err := c.union(l, r); err != nil && c.eagerErr == nil {
		c.eagerErr = err
		c.eagerA, c.eagerB, c.eagerSrc, c.eagerFn = l, r, src, c.curFn
	}
	if _, err := c.union(res, l); err != nil && c.eagerErr == nil {
		c.eagerErr = err
		c.eagerA, c.eagerB, c.eagerSrc, c.eagerFn = res, l, src, c.curFn
	}
}

func (c *Checker) solve() error {
	if c.eagerErr != nil {
		return c.annotateMismatch(c.eagerErr, c.eagerA, c.eagerB, c.eagerSrc, c.eagerFn)
	}
	for {
		changed := false
		for i := 0; i+1 < len(c.pairs); i += 2 {
			ch, err := c.union(c.pairs[i], c.pairs[i+1])
			if err != nil {
				return c.annotateMismatch(err, c.pairs[i], c.pairs[i+1], c.pairSrcAt(i), c.pairFnAt(i))
			}
			changed = changed || ch
		}
		for _, p := range c.plus {
			kl, kr := c.kindOf(p.l), c.kindOf(p.r)
			var a, b int = -1, -1
			if kl == KString || kr == KString {
				a, b = p.l, p.r
			} else if isNumeric(kl) || isNumeric(kr) {
				a, b = p.l, p.r
			} else {
				continue // undecided this round
			}
			ch1, err := c.union(a, b)
			if err != nil {
				return c.annotateMismatch(err, a, b, p.src, p.fn)
			}
			ch2, err := c.union(p.res, p.l)
			if err != nil {
				return c.annotateMismatch(err, p.res, p.l, p.src, p.fn)
			}
			changed = changed || ch1 || ch2
		}
		if !changed {
			return nil
		}
	}
}

// ---- constraint generation ----

func (c *Checker) genStmt(fn *FuncDecl, s Stmt) error {
	switch st := s.(type) {
	case *ExprStmt:
		_, err := c.genExpr(fn, st.X)
		return err
	case *AssignStmt:
		vs, err := c.genExpr(fn, st.Val)
		if err != nil {
			return err
		}
		// An assignment's constraint is caused by its right-hand side (#551):
		// `steps = split(...)` should blame split, not the bare name.
		prevAssign := c.curExpr
		c.curExpr = st.Val
		defer func() { c.curExpr = prevAssign }()
		if st.Name == "_" {
			// the blank identifier discards the value: never readable, never
			// allocated as a local, and it counts as neither a new binding nor
			// a reference to an existing one.
			c.addPair(newSlot(c, KVar), vs)
			return nil
		}
		env := c.vars[fn.Name]
		slot, ok := env[st.Name]
		if !ok {
			// `=` to a name that is a package global assigns the global (a local is
			// only created by `:=`, which may also shadow a global).
			if gs, isG := c.globalSlot[st.Name]; isG && st.Op == "=" {
				c.addPair(gs, vs)
				return nil
			}
			// `=` may only assign an already-visible variable; a new local is
			// introduced solely by `:=`. Assigning an undeclared name with `=` is
			// almost always a typo (`cofnig = …` for `config`), so reject it — the
			// same rule already enforced for the multi-assign form `a, b = …`.
			if st.Op == "=" {
				return fmt.Errorf("assignment to undefined variable %q", st.Name)
			}
			slot = c.newLocal(fn.Name, st.Name)
		} else if st.Op == ":=" {
			// name already bound and `:=` used again: this is the function-scoped
			// "redeclaration" case (issue #507) — := does not shadow here.
			c.redeclared = append(c.redeclared, slot)
		}
		c.addPair(slot, vs)
		return nil
	case *ReturnStmt:
		rets := c.funcRets[fn.Name]
		if len(st.Vals) == 0 {
			// a bare return is fine for a void function or one with named returns
			if len(rets) != 0 && len(fn.Returns) == 0 {
				return fmt.Errorf("%s: bare return in a function that returns %d values", fn.Name, len(rets))
			}
			return nil
		}
		if len(st.Vals) != len(rets) {
			return fmt.Errorf("%s: returns %d values but this return has %d", fn.Name, len(rets), len(st.Vals))
		}
		for i, v := range st.Vals {
			vs, err := c.genExpr(fn, v)
			if err != nil {
				return err
			}
			c.addPair(rets[i], vs)
		}
		return nil
	case *BreakStmt:
		return nil
	case *ContinueStmt:
		return nil
	case *MultiAssign:
		return c.genMultiAssign(fn, st)
	case *IfStmt:
		cs, err := c.genExpr(fn, st.Cond)
		if err != nil {
			return err
		}
		c.addPair(cs, c.cBool)
		for _, t := range st.Then {
			if err := c.genStmt(fn, t); err != nil {
				return err
			}
		}
		for _, e := range st.Else {
			if err := c.genStmt(fn, e); err != nil {
				return err
			}
		}
		return nil
	case *WhileStmt:
		cs, err := c.genExpr(fn, st.Cond)
		if err != nil {
			return err
		}
		c.addPair(cs, c.cBool)
		for _, t := range st.Body {
			if err := c.genStmt(fn, t); err != nil {
				return err
			}
		}
		return nil
	case *IndexAssign:
		xs, err := c.genExpr(fn, st.Target.X)
		if err != nil {
			return err
		}
		is, err := c.genExpr(fn, st.Target.Idx)
		if err != nil {
			return err
		}
		vs, err := c.genExpr(fn, st.Val)
		if err != nil {
			return err
		}
		c.indexUses = append(c.indexUses, indexUse{base: xs, idx: is, result: vs, src: st.Val, idxSrc: st.Target.Idx, in: srcFnName(fn.Name)})
		return nil
	case *FieldAssign:
		xs, err := c.genExpr(fn, st.Target.X)
		if err != nil {
			return err
		}
		vs, err := c.genExpr(fn, st.Val)
		if err != nil {
			return err
		}
		c.fieldUses = append(c.fieldUses, fieldUse{base: xs, field: st.Target.Name, result: vs, in: srcFnName(fn.Name)})
		return nil
	case *SendStmt:
		cs, err := c.genExpr(fn, st.Ch)
		if err != nil {
			return err
		}
		eslot, err := c.chanElem(cs)
		if err != nil {
			return err
		}
		vs, err := c.genExpr(fn, st.Val)
		if err != nil {
			return err
		}
		c.addPair(vs, eslot)
		return nil
	case *SelectStmt:
		env := c.vars[fn.Name]
		for i := range st.Cases {
			sc := &st.Cases[i]
			if sc.RecvCh != nil {
				cs, err := c.genExpr(fn, sc.RecvCh)
				if err != nil {
					return err
				}
				eslot, err := c.chanElem(cs)
				if err != nil {
					return err
				}
				if sc.Name != "" && sc.Name != "_" {
					slot, ok := env[sc.Name]
					if !ok {
						slot = c.newLocal(fn.Name, sc.Name)
					}
					c.addPair(slot, eslot)
				}
				if sc.OkName != "" && sc.OkName != "_" {
					slot, ok := env[sc.OkName]
					if !ok {
						slot = c.newLocal(fn.Name, sc.OkName)
					}
					c.addPair(slot, c.cBool)
				}
			} else {
				cs, err := c.genExpr(fn, sc.SendCh)
				if err != nil {
					return err
				}
				eslot, err := c.chanElem(cs)
				if err != nil {
					return err
				}
				vs, err := c.genExpr(fn, sc.SendVal)
				if err != nil {
					return err
				}
				c.addPair(vs, eslot)
			}
			for _, s := range sc.Body {
				if err := c.genStmt(fn, s); err != nil {
					return err
				}
			}
		}
		for _, s := range st.Default {
			if err := c.genStmt(fn, s); err != nil {
				return err
			}
		}
		return nil
	case *RangeStmt:
		xs, err := c.genExpr(fn, st.X)
		if err != nil {
			return err
		}
		env := c.vars[fn.Name]
		bind := func(name string) int {
			if name == "" || name == "_" {
				return newSlot(c, KVar) // throwaway, not bound to a name
			}
			if slot, ok := env[name]; ok {
				// := reuses the function-scoped binding rather than shadowing
				// (issue #507); mark it so a later mismatch can say so.
				c.redeclared = append(c.redeclared, slot)
				return slot
			}
			return c.newLocal(fn.Name, name)
		}
		keySlot := bind(st.Key)
		valSlot := bind(st.Val)
		c.rangeUses = append(c.rangeUses, rangeUse{base: xs, key: keySlot, val: valSlot, hasVal: st.Val != "", src: st.X, in: srcFnName(fn.Name)})
		for _, s := range st.Body {
			if err := c.genStmt(fn, s); err != nil {
				return err
			}
		}
		return nil
	case *GoStmt:
		if _, ok := c.funcs[st.Call.Callee]; !ok {
			return fmt.Errorf("go: %q is not a user function", st.Call.Callee)
		}
		_, err := c.genExpr(fn, st.Call)
		return err
	case *ArenaStmt:
		// flat function scope: the body's statements type-check as usual; only
		// allocation lifetime differs at runtime.
		for _, s := range st.Body {
			if err := c.genStmt(fn, s); err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("typecheck: unknown statement %T", s)
}

func (c *Checker) genExpr(fn *FuncDecl, e Expr) (int, error) {
	ns := c.nodeSlot[fn.Name]
	if s, ok := ns[e]; ok {
		return s, nil
	}
	prev := c.curExpr
	c.curExpr = e
	slot, err := c.genExprInner(fn, e)
	c.curExpr = prev
	if err != nil {
		return 0, err
	}
	ns[e] = slot
	return slot, nil
}

// undefinedIdent explains an unresolved identifier. A name that IS known, just
// not usable as a value (#710), says so and shows the wrapper to write.
func (c *Checker) undefinedIdent(in, name string) error {
	why := ""
	if f := c.funcs[name]; f != nil {
		why = funcValueObstacle(f)
		if why == "" {
			if in != "$globals" {
				// the only other way a value-able function goes unresolved: the
				// enclosing function declares the same name as a local later on
				return fmt.Errorf("%s: %q is used before the local of the same name is declared; that local shadows the function %q in the whole function — rename it", in, name, name)
			}
			why = "a global initializer cannot name it directly" // not closure-converted
		}
		why = "is a function and " + why
	} else if c.externs[name] != nil {
		why = "is an extern function, not a value"
	} else if isBuiltinName(name) {
		why = "is a builtin, not a value"
	}
	if why == "" {
		return fmt.Errorf("%s: undefined variable %q", in, name)
	}
	return fmt.Errorf("%s: %q %s; wrap it in a func literal: func(x) { return %s(x) }", in, name, why, name)
}

func (c *Checker) genExprInner(fn *FuncDecl, e Expr) (int, error) {
	switch ex := e.(type) {
	case *IntLit:
		return newSlot(c, KNum), nil
	case *FloatLit:
		return newSlot(c, KFloat), nil
	case *StringLit:
		return c.cString, nil
	case *BoolLit:
		return c.cBool, nil
	case *NilLit:
		return 0, fmt.Errorf("%s: nil is reserved but not implemented (no value type accepts nil yet)", fn.Name)
	case *Ident:
		if s, ok := c.vars[fn.Name][ex.Name]; ok {
			return s, nil
		}
		if s, ok := c.globalSlot[ex.Name]; ok { // a package global, in scope everywhere
			return s, nil
		}
		return 0, c.undefinedIdent(fn.Name, ex.Name)
	case *Unary:
		xs, err := c.genExpr(fn, ex.X)
		if err != nil {
			return 0, err
		}
		if ex.Op == "!" {
			c.addPair(xs, c.cBool)
			return c.cBool, nil
		}
		if ex.Op == "^" { // bitwise complement: int-only
			c.addPair(xs, c.cInt)
			return xs, nil
		}
		c.addPair(xs, newSlot(c, KNum))
		return xs, nil
	case *Binary:
		return c.genBinary(fn, ex)
	case *Call:
		return c.genCall(fn, ex)
	case *SliceLit:
		eslot, err := c.typeSlot(ex.Elem)
		if err != nil {
			return 0, err
		}
		s := newSliceSlot(c, eslot)
		for _, el := range ex.Elems {
			es, err := c.genExpr(fn, el)
			if err != nil {
				return 0, err
			}
			c.addPair(es, eslot)
		}
		return s, nil
	case *Index:
		xs, err := c.genExpr(fn, ex.X)
		if err != nil {
			return 0, err
		}
		is, err := c.genExpr(fn, ex.Idx)
		if err != nil {
			return 0, err
		}
		res := newSlot(c, KVar)
		c.indexUses = append(c.indexUses, indexUse{base: xs, idx: is, result: res, src: ex, idxSrc: ex.Idx, in: srcFnName(fn.Name)})
		return res, nil
	case *SliceExpr:
		xs, err := c.genExpr(fn, ex.X)
		if err != nil {
			return 0, err
		}
		if ex.Lo != nil {
			ls, err := c.genExpr(fn, ex.Lo)
			if err != nil {
				return 0, err
			}
			c.addPair(ls, c.cInt)
		}
		if ex.Hi != nil {
			hs, err := c.genExpr(fn, ex.Hi)
			if err != nil {
				return 0, err
			}
			c.addPair(hs, c.cInt)
		}
		res := newSlot(c, KVar)
		c.addPair(res, xs) // s[lo:hi] has the same type as s
		c.sliceUses = append(c.sliceUses, sliceUse{base: xs, in: srcFnName(fn.Name)})
		return res, nil
	case *MakeMap:
		ks, err := c.typeSlot(ex.Key)
		if err != nil {
			return 0, err
		}
		vs, err := c.typeSlot(ex.Val)
		if err != nil {
			return 0, err
		}
		return newMapSlot(c, ks, vs), nil
	case *MakeClosure:
		inst, err := c.instantiate(ex.FuncName)
		if err != nil {
			return 0, err
		}
		params := c.funcParam[inst]
		nc := len(ex.Captures)
		env := c.vars[fn.Name]
		for i, capName := range ex.Captures {
			capSlot, ok := env[capName]
			if !ok {
				return 0, fmt.Errorf("closure capture %q is not in scope", capName)
			}
			c.addPair(params[i], capSlot)
		}
		ret := c.cVoid
		switch rets := c.funcRets[inst]; len(rets) {
		case 0:
			ret = c.cVoid
		case 1:
			ret = rets[0]
		default:
			return 0, fmt.Errorf("a function value cannot return multiple values")
		}
		c.closureInst[fn.Name][ex] = inst
		return newFuncSlot(c, &funcSig{params: params[nc:], ret: ret}), nil
	case *CallValue:
		fs, err := c.genExpr(fn, ex.Fn)
		if err != nil {
			return 0, err
		}
		sig, err := c.funcOf(fs, len(ex.Args))
		if err != nil {
			return 0, err
		}
		for i, a := range ex.Args {
			as, err := c.genExpr(fn, a)
			if err != nil {
				return 0, err
			}
			c.addPair(sig.params[i], as)
		}
		return sig.ret, nil
	case *MakeChan:
		eslot, err := c.typeSlot(ex.Elem)
		if err != nil {
			return 0, err
		}
		return newChanSlot(c, eslot), nil
	case *MakeSlice:
		eslot, err := c.typeSlot(ex.Elem)
		if err != nil {
			return 0, err
		}
		lslot, err := c.genExpr(fn, ex.Len)
		if err != nil {
			return 0, err
		}
		c.addPair(lslot, c.cInt)
		if ex.Cap != nil {
			cslot, err := c.genExpr(fn, ex.Cap)
			if err != nil {
				return 0, err
			}
			c.addPair(cslot, c.cInt)
		}
		return newSliceSlot(c, eslot), nil
	case *Recv:
		cs, err := c.genExpr(fn, ex.Ch)
		if err != nil {
			return 0, err
		}
		return c.chanElem(cs)
	case *StructLit:
		return c.genStructLit(fn, ex)
	case *FieldAccess:
		xs, err := c.genExpr(fn, ex.X)
		if err != nil {
			return 0, err
		}
		res := newSlot(c, KVar)
		c.fieldUses = append(c.fieldUses, fieldUse{base: xs, field: ex.Name, result: res, in: srcFnName(fn.Name)})
		return res, nil
	}
	return 0, fmt.Errorf("typecheck: unknown expression %T", e)
}

func (c *Checker) genBinary(fn *FuncDecl, ex *Binary) (int, error) {
	ls, err := c.genExpr(fn, ex.L)
	if err != nil {
		return 0, err
	}
	rs, err := c.genExpr(fn, ex.R)
	if err != nil {
		return 0, err
	}
	switch ex.Op {
	case "+":
		res := newSlot(c, KVar)
		c.plus = append(c.plus, plusCons{l: ls, r: rs, res: res, src: ex, fn: c.curFn})
		c.tryPlus(ls, rs, res, ex)
		return res, nil
	case "-", "*", "/":
		c.addPair(ls, rs)
		c.addPair(ls, newSlot(c, KNum))
		return ls, nil
	case "%", "&", "|", "^", "<<", ">>":
		// integer-only operators (C's %, &, |, ^, <<, >>); reject non-int operands
		// at type-check time so the user gets a clean MFL error, not leaked cc output.
		c.addPair(ls, rs)
		c.addPair(ls, c.cInt)
		return ls, nil
	case "==", "!=", "<", "<=", ">", ">=":
		c.addPair(ls, rs)
		return c.cBool, nil
	case "&&", "||":
		c.addPair(ls, c.cBool)
		c.addPair(rs, c.cBool)
		return c.cBool, nil
	}
	return 0, fmt.Errorf("unknown operator %q", ex.Op)
}

// multiRetBuiltin reports the argument and return type slots for builtins that
// return multiple values via the Go-style `v, err := f()` idiom (err == "" means
// success). This is how error handling reaches the builtin layer: a call like
// http_get gives back (status, body, err) instead of collapsing failure to "".
func (c *Checker) multiRetBuiltin(name string) (args []int, rets []int, ok bool) {
	switch name {
	case "http_get":
		return []int{c.cString}, []int{c.cInt, c.cString, c.cString}, true
	case "http_request":
		return []int{c.cString, c.cString, newSliceSlot(c, c.cString), c.cString}, []int{c.cInt, c.cString, c.cString}, true
	case "json_get":
		return []int{c.cString, c.cString}, []int{c.cString, c.cString}, true
	case "exec":
		return []int{c.cString}, []int{c.cInt, c.cString, c.cString}, true
	case "mmap_file":
		return []int{c.cString}, []int{c.cInt, c.cInt}, true
	case "stat":
		return []int{c.cString}, []int{c.cInt, c.cInt, c.cInt}, true
	case "sock_read":
		return []int{c.cInt}, []int{c.cBytes, c.cString}, true
	case "dial_timeout":
		return []int{c.cString, c.cInt, c.cInt}, []int{c.cInt, c.cString}, true
	case "listen_on_err":
		return []int{c.cString, c.cInt}, []int{c.cInt, c.cString}, true
	case "udp_recvfrom":
		return []int{c.cInt}, []int{c.cBytes, c.cString, c.cInt}, true
	case "rsa_generate":
		return []int{c.cInt}, []int{c.cBytes, c.cBytes}, true
	case "x509_pubkey":
		return []int{c.cBytes}, []int{c.cBytes, c.cBytes}, true
	}
	return nil, nil, false
}

func (c *Checker) genMultiAssign(fn *FuncDecl, st *MultiAssign) error {
	env := c.vars[fn.Name]
	nameSlots := make([]int, len(st.Names))
	for i, n := range st.Names {
		if n == "_" {
			nameSlots[i] = newSlot(c, KVar)
			continue
		}
		slot, ok := env[n]
		if !ok {
			// `=` to a name that is a package global assigns the global (the
			// same fallback the single-assign form has); `:=` always introduces
			// a local, which may shadow a global.
			if gs, isG := c.globalSlot[n]; isG && st.Op == "=" {
				slot = gs
			} else {
				if st.Op == "=" {
					return fmt.Errorf("assignment to undefined variable %q", n)
				}
				slot = c.newLocal(fn.Name, n)
			}
		} else if st.Op == ":=" {
			c.redeclared = append(c.redeclared, slot)
		}
		nameSlots[i] = slot
	}

	if len(st.Rhs) == 1 {
		// comma-ok receive: v, ok := <-ch
		if recv, ok := st.Rhs[0].(*Recv); ok {
			if len(st.Names) != 2 {
				return fmt.Errorf("comma-ok receive needs exactly 2 variables: v, ok := <-ch")
			}
			cs, err := c.genExpr(fn, recv.Ch)
			if err != nil {
				return err
			}
			eslot, err := c.chanElem(cs)
			if err != nil {
				return err
			}
			c.addPair(nameSlots[0], eslot)
			c.addPair(nameSlots[1], c.cBool)
			return nil
		}
		// a multi-return builtin (e.g. http_get -> status, body, err)
		if call, ok := st.Rhs[0].(*Call); ok {
			if aks, rks, isMRB := c.multiRetBuiltin(call.Callee); isMRB {
				if len(call.Args) != len(aks) {
					return fmt.Errorf("%s: expected %d args, got %d", call.Callee, len(aks), len(call.Args))
				}
				for i, a := range call.Args {
					as, err := c.genExpr(fn, a)
					if err != nil {
						return err
					}
					c.addPair(as, aks[i])
				}
				if len(rks) != len(st.Names) {
					return fmt.Errorf("%s returns %d values but %d are assigned", call.Callee, len(rks), len(st.Names))
				}
				for i := range rks {
					c.addPair(nameSlots[i], rks[i])
				}
				return nil
			}
		}
		// a single call returning multiple values destructures across the names
		if call, ok := st.Rhs[0].(*Call); ok {
			if srcFn, isUser := c.funcs[call.Callee]; isUser && funcArity(srcFn) >= 2 {
				argSlots := make([]int, len(call.Args))
				for i, a := range call.Args {
					as, err := c.genExpr(fn, a)
					if err != nil {
						return err
					}
					argSlots[i] = as
				}
				inst, err := c.instantiateArgs(call.Callee, argSlots, !srcFn.Variadic)
				if err != nil {
					return err
				}
				params := c.funcParam[inst]
				if len(params) != len(call.Args) {
					return fmt.Errorf("%s: expected %d args, got %d", call.Callee, len(params), len(call.Args))
				}
				for i := range params {
					c.addPair(params[i], argSlots[i])
				}
				c.callInst[fn.Name][call] = inst
				rets := c.funcRets[inst]
				if len(rets) != len(st.Names) {
					return fmt.Errorf("%s returns %d values but %d are assigned (in %q)",
						call.Callee, len(rets), len(st.Names), srcFnName(fn.Name))
				}
				for i := range rets {
					c.addPair(nameSlots[i], rets[i])
				}
				return nil
			}
		}
		if len(st.Names) != 1 {
			return fmt.Errorf("%s: %s (in %q)", describeSingleRHS(c, st.Rhs[0]),
				pluralVars(len(st.Names)), srcFnName(fn.Name))
		}
		vs, err := c.genExpr(fn, st.Rhs[0])
		if err != nil {
			return err
		}
		c.addPair(nameSlots[0], vs)
		return nil
	}

	if len(st.Rhs) != len(st.Names) {
		return fmt.Errorf("%d variables but %d values", len(st.Names), len(st.Rhs))
	}
	for i, e := range st.Rhs {
		vs, err := c.genExpr(fn, e)
		if err != nil {
			return err
		}
		c.addPair(nameSlots[i], vs)
	}
	return nil
}

func (c *Checker) genStructLit(fn *FuncDecl, ex *StructLit) (int, error) {
	td, ok := c.structs[ex.Type]
	if !ok {
		return 0, fmt.Errorf("unknown struct type %q", ex.Type)
	}
	res := newStructSlot(c, ex.Type)
	if len(ex.FieldNames) > 0 {
		for i, fname := range ex.FieldNames {
			ftype, ok := c.fieldType(ex.Type, fname)
			if !ok {
				return 0, fmt.Errorf("struct %s has no field %q", ex.Type, fname)
			}
			fs, err := c.typeSlot(ftype)
			if err != nil {
				return 0, err
			}
			vs, err := c.genExpr(fn, ex.Vals[i])
			if err != nil {
				return 0, err
			}
			c.addPair(vs, fs)
		}
	} else if len(ex.Vals) > 0 {
		if len(ex.Vals) != len(td.Fields) {
			return 0, fmt.Errorf("struct %s: expected %d fields, got %d", ex.Type, len(td.Fields), len(ex.Vals))
		}
		for i, v := range ex.Vals {
			fs, err := c.typeSlot(td.Fields[i].Type)
			if err != nil {
				return 0, err
			}
			vs, err := c.genExpr(fn, v)
			if err != nil {
				return 0, err
			}
			c.addPair(vs, fs)
		}
	}
	return res, nil
}

// ffiSlot maps an FFI type name to its checker slot: a scalar's shared slot, a
// fresh struct slot for a cstruct name, or void for "".
func (c *Checker) ffiSlot(t string) int {
	if isCallbackType(t) {
		params, ret := parseCallbackType(t)
		psl := make([]int, len(params))
		for i, p := range params {
			psl[i] = c.ffiSlot(p)
		}
		retSlot := -1
		if ret != "" {
			retSlot = c.ffiSlot(ret)
		}
		return newFuncSlot(c, &funcSig{params: psl, ret: retSlot})
	}
	if strings.HasPrefix(t, "*") {
		return c.cInt // *Name: the MFL arg is a pointer held as an int
	}
	if strings.HasSuffix(t, "*") {
		return newStructSlot(c, strings.TrimSuffix(t, "*")) // Name*: the arg is a cstruct value (inout)
	}
	switch t {
	case "":
		return c.cVoid
	case "float", "f32", "f64":
		return c.cFloat
	case "bool":
		return c.cBool
	case "string":
		return c.cString
	}
	if isFFIScalar(t) {
		return c.cInt // every integer width is MFL int
	}
	return newStructSlot(c, t) // a cstruct value
}

// ExternFn returns the foreign-function signature for name, or nil.
func (c *Checker) ExternFn(name string) *ExternFunc { return c.externs[name] }

func (c *Checker) genCall(fn *FuncDecl, ex *Call) (int, error) {
	argSlots := make([]int, len(ex.Args))
	for i, a := range ex.Args {
		s, err := c.genExpr(fn, a)
		if err != nil {
			return 0, err
		}
		argSlots[i] = s
	}
	// An explicit extern declaration shadows a builtin of the same name, so a
	// program that declares e.g. `fn sqrt(float) float` gets its extern rather
	// than the math builtin.
	if ef, ok := c.externs[ex.Callee]; ok {
		if len(argSlots) != len(ef.Params) {
			return 0, fmt.Errorf("%s: expected %d args, got %d", ef.Name, len(ef.Params), len(argSlots))
		}
		for i, pt := range ef.Params {
			if isCallbackType(pt) {
				// Phase 4a (#305): a raw C fn pointer has no slot for a captured
				// env, so only a genuinely captureless MFL function may be passed.
				mc, ok := ex.Args[i].(*MakeClosure)
				if !ok {
					return 0, fmt.Errorf("%s: callback argument %d must be a function literal", ef.Name, i+1)
				}
				if len(mc.Captures) != 0 {
					return 0, fmt.Errorf("%s: callback argument %d captures %v; only captureless functions can be passed as a C callback", ef.Name, i+1, mc.Captures)
				}
			}
			c.addPair(argSlots[i], c.ffiSlot(pt))
		}
		return c.ffiSlot(ef.Ret), nil
	}
	switch ex.Callee {
	case "print", "println", "eprint", "eprintln":
		return c.cVoid, nil
	case "len":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("len: 1 arg")
		}
		// len works on strings or slices; codegen reads the resolved kind.
		// Record the arg so we can reject non-string/non-slice values (e.g.
		// an int) after solving, instead of emitting strlen() on a scalar.
		c.lenArgs = append(c.lenArgs, argSlots[0])
		return c.cInt, nil
	case "bytes":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("bytes: 1 arg (string)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cBytes, nil
	case "bytes_str":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("bytes_str: 1 arg (bytes)")
		}
		c.addPair(argSlots[0], c.cBytes)
		return c.cString, nil
	case "to_hex":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("to_hex: 1 arg (bytes)")
		}
		c.addPair(argSlots[0], c.cBytes)
		return c.cString, nil
	case "from_hex":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("from_hex: 1 arg (string)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cBytes, nil
	case "byte_at":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("byte_at: 2 args (bytes, index)")
		}
		c.addPair(argSlots[0], c.cBytes)
		c.addPair(argSlots[1], c.cInt)
		return c.cInt, nil
	case "bytes_sub":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("bytes_sub: 3 args (bytes, start, end)")
		}
		c.addPair(argSlots[0], c.cBytes)
		c.addPair(argSlots[1], c.cInt)
		c.addPair(argSlots[2], c.cInt)
		return c.cBytes, nil
	case "bytes_index":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("bytes_index: 3 args (haystack bytes, needle bytes, from int)")
		}
		c.addPair(argSlots[0], c.cBytes)
		c.addPair(argSlots[1], c.cBytes)
		c.addPair(argSlots[2], c.cInt)
		return c.cInt, nil
	case "bytes_concat":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("bytes_concat: 2 args (bytes, bytes)")
		}
		c.addPair(argSlots[0], c.cBytes)
		c.addPair(argSlots[1], c.cBytes)
		return c.cBytes, nil
	case "bytes_xor":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("bytes_xor: 2 args (data bytes, key bytes)")
		}
		c.addPair(argSlots[0], c.cBytes)
		c.addPair(argSlots[1], c.cBytes)
		return c.cBytes, nil
	case "zlib_compress":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("zlib_compress: 2 args (data bytes, level int)")
		}
		c.addPair(argSlots[0], c.cBytes)
		c.addPair(argSlots[1], c.cInt)
		return c.cBytes, nil
	case "zlib_decompress":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("zlib_decompress: 1 arg (data bytes)")
		}
		c.addPair(argSlots[0], c.cBytes)
		return c.cBytes, nil
	case "deflate_compress":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("deflate_compress: 2 args (data bytes, level int)")
		}
		c.addPair(argSlots[0], c.cBytes)
		c.addPair(argSlots[1], c.cInt)
		return c.cBytes, nil
	case "deflate_decompress":
		if len(argSlots) != 1 && len(argSlots) != 2 {
			return 0, fmt.Errorf("deflate_decompress: 1 or 2 args (data bytes[, max output int])")
		}
		c.addPair(argSlots[0], c.cBytes)
		if len(argSlots) == 2 {
			c.addPair(argSlots[1], c.cInt)
		}
		return c.cBytes, nil
	case "crc32":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("crc32: 1 arg (data bytes)")
		}
		c.addPair(argSlots[0], c.cBytes)
		return c.cInt, nil
	case "image_decode":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("image_decode: 1 arg (encoded image bytes)")
		}
		c.addPair(argSlots[0], c.cBytes)
		return c.cInt, nil
	case "image_free":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("image_free: 1 arg (image handle)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cVoid, nil
	case "image_width", "image_height", "image_channels":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("%s: 1 arg (image handle)", ex.Callee)
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "image_pixels":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("image_pixels: 1 arg (image handle)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cBytes, nil
	case "image_resize":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("image_resize: 3 args (image handle, width, height)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		c.addPair(argSlots[2], c.cInt)
		return c.cInt, nil
	case "image_encode":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("image_encode: 3 args (image handle, format string, jpeg quality int)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cString)
		c.addPair(argSlots[2], c.cInt)
		return c.cBytes, nil
	case "image_diff":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("image_diff: 2 args (image handle, image handle)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		return c.cInt, nil
	case "rand_bytes":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("rand_bytes: 1 arg (count)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cBytes, nil
	case "sha256_file", "sha1_file", "md5_file":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("%s: 1 arg (path)", ex.Callee)
		}
		c.addPair(argSlots[0], c.cString)
		return c.cString, nil
	case "sha256_bytes", "sha1_bytes", "md5_bytes", "x25519_pub", "ed25519_pub", "keccak256", "secp256k1_pubkey":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("%s: 1 arg (bytes)", ex.Callee)
		}
		c.addPair(argSlots[0], c.cBytes)
		return c.cBytes, nil
	case "hmac_sha256_bytes", "x25519_shared", "ed25519_sign", "secp256k1_sign_recoverable", "secp256k1_recover":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("%s: 2 args (bytes, bytes)", ex.Callee)
		}
		c.addPair(argSlots[0], c.cBytes)
		c.addPair(argSlots[1], c.cBytes)
		return c.cBytes, nil
	case "ed25519_verify":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("ed25519_verify: 3 args (pub, msg, sig — all bytes)")
		}
		for _, sl := range argSlots {
			c.addPair(sl, c.cBytes)
		}
		return c.cBool, nil
	case "rsa_sign_pkcs1_sha256":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("rsa_sign_pkcs1_sha256: 2 args (priv_pem, msg — both bytes)")
		}
		c.addPair(argSlots[0], c.cBytes)
		c.addPair(argSlots[1], c.cBytes)
		return c.cBytes, nil
	case "rsa_verify_pkcs1_sha256":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("rsa_verify_pkcs1_sha256: 3 args (pub_pem, msg, sig — all bytes)")
		}
		for _, sl := range argSlots {
			c.addPair(sl, c.cBytes)
		}
		return c.cBool, nil
	case "rsa_verify_jwk_sha256":
		if len(argSlots) != 4 {
			return 0, fmt.Errorf("rsa_verify_jwk_sha256: 4 args (n, e, msg, sig — all bytes)")
		}
		for _, sl := range argSlots {
			c.addPair(sl, c.cBytes)
		}
		return c.cBool, nil
	case "aes_cbc_encrypt", "aes_cbc_decrypt":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("%s: 3 args (key, iv, data — all bytes)", ex.Callee)
		}
		for _, sl := range argSlots {
			c.addPair(sl, c.cBytes)
		}
		return c.cBytes, nil
	case "aes_gcm_encrypt", "aes_gcm_decrypt":
		if len(argSlots) != 4 {
			return 0, fmt.Errorf("%s: 4 args (key, iv, data, aad — all bytes)", ex.Callee)
		}
		for _, sl := range argSlots {
			c.addPair(sl, c.cBytes)
		}
		return c.cBytes, nil
	case "xeddsa_sign":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("xeddsa_sign: 3 args (priv32, msg, random64 — all bytes)")
		}
		for _, sl := range argSlots {
			c.addPair(sl, c.cBytes)
		}
		return c.cBytes, nil
	case "xeddsa_verify":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("xeddsa_verify: 3 args (pub32, msg, sig64 — all bytes)")
		}
		for _, sl := range argSlots {
			c.addPair(sl, c.cBytes)
		}
		return c.cBool, nil
	case "hkdf_sha256":
		if len(argSlots) != 4 {
			return 0, fmt.Errorf("hkdf_sha256: 4 args (ikm, salt, info — bytes — and length int)")
		}
		c.addPair(argSlots[0], c.cBytes)
		c.addPair(argSlots[1], c.cBytes)
		c.addPair(argSlots[2], c.cBytes)
		c.addPair(argSlots[3], c.cInt)
		return c.cBytes, nil
	case "pbkdf2_sha256":
		if len(argSlots) != 4 {
			return 0, fmt.Errorf("pbkdf2_sha256: 4 args (password, salt — both bytes — iterations, dklen — both int)")
		}
		c.addPair(argSlots[0], c.cBytes)
		c.addPair(argSlots[1], c.cBytes)
		c.addPair(argSlots[2], c.cInt)
		c.addPair(argSlots[3], c.cInt)
		return c.cBytes, nil
	case "argon2d", "argon2i", "argon2id":
		if len(argSlots) != 6 {
			return 0, fmt.Errorf("%s: 6 args (password, salt — bytes — iterations, memoryKiB, parallelism, outLen — int)", ex.Callee)
		}
		c.addPair(argSlots[0], c.cBytes)
		c.addPair(argSlots[1], c.cBytes)
		c.addPair(argSlots[2], c.cInt)
		c.addPair(argSlots[3], c.cInt)
		c.addPair(argSlots[4], c.cInt)
		c.addPair(argSlots[5], c.cInt)
		return c.cBytes, nil
	case "append":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("append: 2 args")
		}
		eslot, err := c.sliceElem(argSlots[0])
		if err != nil {
			return 0, err
		}
		c.addPair(argSlots[1], eslot)
		return argSlots[0], nil
	case "copy":
		// copy(v) -> a value that shares no backing storage with v.
		//
		// MFL slices are a pointer, a length and a capacity, so `b := a` — and
		// passing one to a function, and assigning a struct that contains one —
		// copies the header and shares the elements. That is Go's semantics and
		// the right default, but there was no way to opt out of it: a deep copy
		// had to be written by hand, one line per slice field, and silently went
		// stale the moment a field was added.
		//
		// The result unifies with the argument, so `copy` is transparent to the
		// type system: whatever went in comes out.
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("copy: 1 arg (the value to copy)")
		}
		return argSlots[0], nil
	case "freeze":
		// freeze(v) -> v, marked read-only-shared (issue #873): its payload is
		// promoted into the main arena so `go`/channel hand-off can share the
		// pointer instead of deep-copying. Identity at the type level, like
		// copy/escape; the sharing facts live in freeze.go's analysis.
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("freeze: 1 arg (the value to share read-only)")
		}
		return argSlots[0], nil
	case "sleep":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("sleep: 1 arg")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cVoid, nil
	case "map_free":
		// Hands a main-arena map's memory back (#667). One arg, the map; the
		// map must not be used afterwards, exactly like free() for an FFI
		// pointer. A no-op on arena-allocated maps, which their arena owns.
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("map_free: 1 arg (map)")
		}
		if _, _, err := c.mapKV(argSlots[0]); err != nil {
			return 0, err
		}
		return c.cVoid, nil
	case "chan_free":
		// Hands a channel's memory back (#724). One arg, the channel; it must
		// not be used — or shared with another goroutine — afterwards, exactly
		// like free() for an FFI pointer. chanElem pins the arg to chan T.
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("chan_free: 1 arg (chan)")
		}
		if _, err := c.chanElem(argSlots[0]); err != nil {
			return 0, err
		}
		return c.cVoid, nil
	case "has", "delete":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("%s: 2 args (map, key)", ex.Callee)
		}
		ks, _, err := c.mapKV(argSlots[0])
		if err != nil {
			return 0, err
		}
		c.addPair(argSlots[1], ks)
		if ex.Callee == "has" {
			return c.cBool, nil
		}
		return c.cVoid, nil
	case "sort":
		// sort(xs) -> a NEW slice, ascending. Element type must be ordered
		// (int/float/string); codegen picks the comparator from it. (#580)
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("sort: 1 arg (slice)")
		}
		el, err := c.sliceElem(argSlots[0])
		if err != nil {
			return 0, err
		}
		return newSliceSlot(c, el), nil
	case "sort_by":
		// sort_by(xs, less) -> a NEW slice ordered by less(a, b) bool. Stable:
		// elements where neither compares less keep their input order.
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("sort_by: 2 args (slice, less func)")
		}
		el, err := c.sliceElem(argSlots[0])
		if err != nil {
			return 0, err
		}
		sig, err := c.funcOf(argSlots[1], 2)
		if err != nil {
			return 0, err
		}
		// less takes two elements and returns bool.
		c.addPair(sig.params[0], el)
		c.addPair(sig.params[1], el)
		c.addPair(sig.ret, c.cBool)
		return newSliceSlot(c, el), nil
	case "keys":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("keys: 1 arg (map)")
		}
		ks, _, err := c.mapKV(argSlots[0])
		if err != nil {
			return 0, err
		}
		return newSliceSlot(c, ks), nil
	case "json":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("json: 1 arg")
		}
		// any value serializes; codegen reads the resolved type
		return c.cString, nil
	case "parse":
		// parse(jsonString, witness) -> a value of the witness's type
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("parse: 2 args (json string, type witness)")
		}
		c.addPair(argSlots[0], c.cString)
		return argSlots[1], nil
	case "http_body":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("http_body: 1 arg")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cString, nil
	case "to_upper", "to_lower", "trim":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("%s: 1 arg", ex.Callee)
		}
		c.addPair(argSlots[0], c.cString)
		return c.cString, nil
	case "json_valid":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("json_valid: 1 arg")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cBool, nil
	case "contains", "has_prefix", "has_suffix":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("%s: 2 args", ex.Callee)
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cString)
		return c.cBool, nil
	case "index":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("index: 2 args")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cString)
		return c.cInt, nil
	case "substr":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("substr: 3 args (string, start, end)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cInt)
		c.addPair(argSlots[2], c.cInt)
		return c.cString, nil
	case "charat":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("charat: 2 args (string, index)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cInt)
		return c.cString, nil
	case "replace":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("replace: 3 args (string, old, new)")
		}
		for _, s := range argSlots {
			c.addPair(s, c.cString)
		}
		return c.cString, nil
	case "split":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("split: 2 args (string, sep)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cString)
		return newSliceSlot(c, c.cString), nil
	case "join":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("join: 2 args ([]string, sep)")
		}
		c.addPair(argSlots[0], newSliceSlot(c, c.cString))
		c.addPair(argSlots[1], c.cString)
		return c.cString, nil
	case "str":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("str: 1 arg")
		}
		// str accepts a number, bool, or string; the exact emission is picked by
		// the arg's resolved kind at codegen. Validated after solve (strArgs) so
		// we neither force the arg numeric (which rejected bool) nor lose safety.
		c.strArgs = append(c.strArgs, argSlots[0])
		return c.cString, nil
	case "int":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("int: 1 arg")
		}
		c.addPair(argSlots[0], newSlot(c, KNum))
		return c.cInt, nil
	case "float":
		// int -> float (and identity on float). The counterpart to int(): MFL
		// has no implicit int->float, so a concrete int (a function return,
		// byte_at, len, ...) needs this to enter float arithmetic.
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("float: 1 arg")
		}
		c.addPair(argSlots[0], newSlot(c, KNum))
		c.floatArgs = append(c.floatArgs, argSlots[0])
		return c.cFloat, nil
	case "f64_bits":
		// reinterpret a double's IEEE-754 bits as an int64 (for byte serialization)
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("f64_bits: 1 arg (float)")
		}
		c.addPair(argSlots[0], newSlot(c, KNum))
		return c.cInt, nil
	case "ult", "udiv", "urem", "umulh":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("%s: 2 args (int, int)", ex.Callee)
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		if ex.Callee == "ult" {
			return c.cBool, nil
		}
		return c.cInt, nil
	case "ushr":
		// logical (zero-filling) right shift; >> is arithmetic
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("ushr: 2 args (int, int)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		return c.cInt, nil
	case "f64_from_bits":
		// the inverse: int64 bit pattern -> double
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("f64_from_bits: 1 arg (int)")
		}
		c.addPair(argSlots[0], newSlot(c, KNum))
		return c.cFloat, nil
	case "sin", "cos", "tan", "asin", "acos", "atan", "exp", "log", "log2", "log10", "sqrt", "cbrt", "floor", "ceil", "round", "trunc", "abs":
		// native math (libm): numeric in, float out
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("%s: 1 arg", ex.Callee)
		}
		c.addPair(argSlots[0], newSlot(c, KNum))
		return c.cFloat, nil
	case "pow", "atan2", "fmod", "hypot":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("%s: 2 args", ex.Callee)
		}
		c.addPair(argSlots[0], newSlot(c, KNum))
		c.addPair(argSlots[1], newSlot(c, KNum))
		return c.cFloat, nil
	case "pi":
		if len(argSlots) != 0 {
			return 0, fmt.Errorf("pi: no args")
		}
		return c.cFloat, nil
	case "noise2":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("noise2: 2 args (x, y)")
		}
		c.addPair(argSlots[0], newSlot(c, KNum))
		c.addPair(argSlots[1], newSlot(c, KNum))
		return c.cFloat, nil
	case "noise3":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("noise3: 3 args (x, y, z)")
		}
		c.addPair(argSlots[0], newSlot(c, KNum))
		c.addPair(argSlots[1], newSlot(c, KNum))
		c.addPair(argSlots[2], newSlot(c, KNum))
		return c.cFloat, nil
	// raw heap memory: pointers are ints. For building C buffers/structs to hand
	// to a foreign API (e.g. a GPU vertex buffer via the FFI).
	case "alloc":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("alloc: 1 arg (byte count)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "free":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("free: 1 arg (pointer)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cVoid, nil
	case "madvise_free":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("madvise_free: 2 args (ptr, len)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		return c.cVoid, nil
	case "poke_f32", "poke_f64":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("%s: 3 args (ptr, byte offset, value)", ex.Callee)
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		c.addPair(argSlots[2], newSlot(c, KNum))
		return c.cVoid, nil
	case "poke_i8", "poke_i16", "poke_i32", "poke_i64", "poke_u8", "poke_u16", "poke_u32", "poke_u64", "poke_ptr":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("%s: 3 args (ptr, byte offset, value)", ex.Callee)
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		c.addPair(argSlots[2], c.cInt)
		return c.cVoid, nil
	case "peek_f32", "peek_f64":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("%s: 2 args (ptr, byte offset)", ex.Callee)
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		return c.cFloat, nil
	case "peek_i8", "peek_i16", "peek_i32", "peek_i64", "peek_u8", "peek_u16", "peek_u32", "peek_u64", "peek_ptr":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("%s: 2 args (ptr, byte offset)", ex.Callee)
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		return c.cInt, nil
	case "dot_i8":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("dot_i8: 3 args (ptr a, ptr b, count)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		c.addPair(argSlots[2], c.cInt)
		return c.cInt, nil
	case "dot_q8", "dot_q4", "dot_q2":
		if len(argSlots) != 6 {
			return 0, fmt.Errorf("%s: 6 args (xq, xs, wq, ws, n, gs)", ex.Callee)
		}
		for _, s := range argSlots {
			c.addPair(s, c.cInt)
		}
		return c.cFloat, nil
	case "matmul_q8_batch", "matmul_q4_batch", "matmul_q2_batch":
		if len(argSlots) != 11 {
			return 0, fmt.Errorf("%s: 11 args (ob, ostride, xq, xs, wq, ws, n, gs, B, lo, hi)", ex.Callee)
		}
		for _, s := range argSlots {
			c.addPair(s, c.cInt)
		}
		return c.cVoid, nil
	case "dot_f32":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("dot_f32: 3 args (ptr a, ptr b, count)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		c.addPair(argSlots[2], c.cInt)
		return c.cFloat, nil
	case "axpy_f32":
		if len(argSlots) != 4 {
			return 0, fmt.Errorf("axpy_f32: 4 args (ptr y, scale, ptr x, count)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], newSlot(c, KNum))
		c.addPair(argSlots[2], c.cInt)
		c.addPair(argSlots[3], c.cInt)
		return c.cVoid, nil
	case "matmul_f32":
		if len(argSlots) != 7 {
			return 0, fmt.Errorf("matmul_f32: 7 args (out, x, w, bias, n_in, n_out, batch)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		c.addPair(argSlots[2], c.cInt)
		c.addPair(argSlots[3], c.cInt)
		c.addPair(argSlots[4], c.cInt)
		c.addPair(argSlots[5], c.cInt)
		c.addPair(argSlots[6], c.cInt)
		return c.cVoid, nil
	case "gemm_f32":
		if len(argSlots) != 9 {
			return 0, fmt.Errorf("gemm_f32: 9 args (c, a, b, m, n, k, ta, tb, accumulate)")
		}
		for i := 0; i < 9; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		return c.cVoid, nil
	case "attn_causal_fwd_f32":
		if len(argSlots) != 11 {
			return 0, fmt.Errorf("attn_causal_fwd_f32: 11 args (q, k, v, probs, out, B, T, dim, kv_dim, heads, kv_heads)")
		}
		for i := 0; i < 11; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		return c.cVoid, nil
	case "attn_causal_bwd_f32":
		if len(argSlots) != 14 {
			return 0, fmt.Errorf("attn_causal_bwd_f32: 14 args (q, k, v, probs, d_out, dq, dk, dv, B, T, dim, kv_dim, heads, kv_heads)")
		}
		for i := 0; i < 14; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		return c.cVoid, nil
	case "rmsnorm_fwd_f32":
		if len(argSlots) != 7 {
			return 0, fmt.Errorf("rmsnorm_fwd_f32: 7 args (out, x, w, normed, n, rows, eps)")
		}
		for i := 0; i < 6; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		c.addPair(argSlots[6], newSlot(c, KNum))
		return c.cVoid, nil
	case "rmsnorm_bwd_f32":
		if len(argSlots) != 9 {
			return 0, fmt.Errorf("rmsnorm_bwd_f32: 9 args (dx, dout, w, x, normed, dw, n, rows, eps)")
		}
		for i := 0; i < 8; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		c.addPair(argSlots[8], newSlot(c, KNum))
		return c.cVoid, nil
	case "silu_mul_f32":
		if len(argSlots) != 4 {
			return 0, fmt.Errorf("silu_mul_f32: 4 args (out, h1, h3, n)")
		}
		for i := 0; i < 4; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		return c.cVoid, nil
	case "silu_mul_bwd_f32":
		if len(argSlots) != 6 {
			return 0, fmt.Errorf("silu_mul_bwd_f32: 6 args (dh1, dh3, dout, h1, h3, n)")
		}
		for i := 0; i < 6; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		return c.cVoid, nil
	case "softmax_xent_f32":
		if len(argSlots) != 6 {
			return 0, fmt.Errorf("softmax_xent_f32: 6 args (logits, targets_i32, probs, dlogits, rows, vocab)")
		}
		for i := 0; i < 6; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		return c.cFloat, nil
	case "conv2d_f32":
		if len(argSlots) != 12 {
			return 0, fmt.Errorf("conv2d_f32: 12 args (out, in, w, bias, c_in, c_out, h, w_dim, kh, kw, pad, stride)")
		}
		for i := 0; i < 12; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		return c.cVoid, nil
	case "add_vec_spatial_f32":
		if len(argSlots) != 4 {
			return 0, fmt.Errorf("add_vec_spatial_f32: 4 args (out, vec, channels, hw)")
		}
		for i := 0; i < 4; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		return c.cVoid, nil
	case "transpose_chw_f32":
		if len(argSlots) != 5 {
			return 0, fmt.Errorf("transpose_chw_f32: 5 args (out, in, channels, h, w)")
		}
		for i := 0; i < 5; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		return c.cVoid, nil
	case "transpose_add_chw_f32":
		if len(argSlots) != 6 {
			return 0, fmt.Errorf("transpose_add_chw_f32: 6 args (out, residual, in, channels, h, w)")
		}
		for i := 0; i < 6; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		return c.cVoid, nil
	case "geglu_f32":
		if len(argSlots) != 4 {
			return 0, fmt.Errorf("geglu_f32: 4 args (out, in, inner, seq)")
		}
		for i := 0; i < 4; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		return c.cVoid, nil
	case "concat_chw_f32":
		if len(argSlots) != 6 {
			return 0, fmt.Errorf("concat_chw_f32: 6 args (out, a, b, a_ch, b_ch, hw)")
		}
		for i := 0; i < 6; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		return c.cVoid, nil
	case "layer_norm_batch_f32":
		if len(argSlots) != 6 {
			return 0, fmt.Errorf("layer_norm_batch_f32: 6 args (out, in, w, b, seq, channels)")
		}
		for i := 0; i < 6; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		return c.cVoid, nil
	case "ocl_sync":
		return c.cVoid, nil
	case "ocl_release":
		return c.cVoid, nil
	case "prof_print":
		return c.cVoid, nil
	case "group_norm_f32":
		if len(argSlots) != 9 {
			return 0, fmt.Errorf("group_norm_f32: 9 args (out, in, w, b, channels, h, w_dim, groups, eps)")
		}
		for i := 0; i < 8; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		c.addPair(argSlots[8], newSlot(c, KNum))
		return c.cVoid, nil
	case "group_norm_silu_f32":
		if len(argSlots) != 9 {
			return 0, fmt.Errorf("group_norm_silu_f32: 9 args (out, in, w, b, channels, h, w_dim, groups, eps)")
		}
		for i := 0; i < 8; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		c.addPair(argSlots[8], newSlot(c, KNum))
		return c.cVoid, nil
	case "attention_f32":
		if len(argSlots) != 9 {
			return 0, fmt.Errorf("attention_f32: 9 args (q, k, v, out, seq, ctx_seq, channels, heads, scale)")
		}
		for i := 0; i < 8; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		c.addPair(argSlots[8], newSlot(c, KNum))
		return c.cVoid, nil
	case "attention_causal_f32":
		if len(argSlots) != 9 {
			return 0, fmt.Errorf("attention_causal_f32: 9 args (q, k, v, out, seq, ctx_seq, channels, heads, scale)")
		}
		for i := 0; i < 8; i++ {
			c.addPair(argSlots[i], c.cInt)
		}
		c.addPair(argSlots[8], newSlot(c, KNum))
		return c.cVoid, nil
	case "silu_f32":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("silu_f32: 2 args (buf, count)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		return c.cVoid, nil
	case "ocl_init":
		if len(argSlots) != 0 {
			return 0, fmt.Errorf("ocl_init: 0 args")
		}
		return c.cInt, nil
	case "poke_bytes":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("poke_bytes: 3 args (ptr, byte offset, bytes)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		c.addPair(argSlots[2], c.cBytes)
		return c.cVoid, nil
	case "ptr_bytes":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("ptr_bytes: 2 args (pointer, byte count)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		return c.cBytes, nil
	case "ptr_str":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("ptr_str: 1 arg (pointer to NUL-terminated bytes)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cString, nil
	case "listen", "accept":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("%s: 1 arg", ex.Callee)
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "dial":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("dial: 2 args (host string, port int)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cInt)
		return c.cInt, nil
	case "peer_addr":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("peer_addr: 1 arg (fd)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cString, nil
	case "sock_reset":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("sock_reset: 1 arg (fd)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "sock_shutdown":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("sock_shutdown: 2 args (fd, how string)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cString)
		return c.cInt, nil
	case "socket_timeout":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("socket_timeout: 2 args (fd, ms)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		return c.cInt, nil
	case "udp_socket":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("udp_socket: 1 arg (port int; 0 = ephemeral)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "udp_sendto":
		if len(argSlots) != 4 {
			return 0, fmt.Errorf("udp_sendto: 4 args (fd, host string, port int, payload bytes)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cString)
		c.addPair(argSlots[2], c.cInt)
		c.addPair(argSlots[3], c.cBytes)
		return c.cInt, nil
	case "read_file_at":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("read_file_at: 3 args (path string, offset int, nbytes int)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cInt)
		c.addPair(argSlots[2], c.cInt)
		return c.cBytes, nil
	case "listen_on":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("listen_on: 2 args (host string, port int)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cInt)
		return c.cInt, nil
	case "write_file_at":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("write_file_at: 3 args (path string, offset int, data bytes)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cInt)
		c.addPair(argSlots[2], c.cBytes)
		return c.cInt, nil
	case "read":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("read: 1 arg")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cString, nil
	case "read_bytes":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("read_bytes: 1 arg (fd)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cBytes, nil
	case "read_bytes_exact":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("read_bytes_exact: 2 args (fd, n int)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		return c.cBytes, nil
	case "input":
		if len(argSlots) != 0 {
			return 0, fmt.Errorf("input: no args")
		}
		return c.cString, nil
	case "raw_mode":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("raw_mode: 1 arg (on: 1 enable, 0 restore)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "read_key":
		if len(argSlots) != 0 {
			return 0, fmt.Errorf("read_key: no args")
		}
		return c.cString, nil
	case "read_stdin":
		if len(argSlots) != 0 {
			return 0, fmt.Errorf("read_stdin: no args")
		}
		return c.cString, nil
	case "args":
		if len(argSlots) != 0 {
			return 0, fmt.Errorf("args: no args")
		}
		return newSliceSlot(c, c.cString), nil
	case "env":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("env: 1 arg (variable name)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cString, nil
	case "now":
		if len(argSlots) != 0 {
			return 0, fmt.Errorf("now: no args")
		}
		return c.cInt, nil
	case "now_ms":
		if len(argSlots) != 0 {
			return 0, fmt.Errorf("now_ms: no args")
		}
		return c.cInt, nil
	case "mono_ns":
		if len(argSlots) != 0 {
			return 0, fmt.Errorf("mono_ns: no args")
		}
		return c.cInt, nil
	case "time_fields":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("time_fields: 1 arg (unix seconds)")
		}
		c.addPair(argSlots[0], c.cInt)
		return newSliceSlot(c, c.cInt), nil
	case "time_format", "time_format_utc":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("%s: 2 args (unix seconds, strftime pattern)", ex.Callee)
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cString)
		return c.cString, nil
	case "time_make":
		if len(argSlots) != 6 {
			return 0, fmt.Errorf("time_make: 6 args (year, month, day, hour, minute, second)")
		}
		for _, sl := range argSlots {
			c.addPair(sl, c.cInt)
		}
		return c.cInt, nil
	case "parse_int":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("parse_int: 1 arg (string)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cInt, nil
	case "parse_float":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("parse_float: 1 arg (string)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cFloat, nil
	case "read_file":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("read_file: 1 arg (path)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cString, nil
	case "read_file_bytes":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("read_file_bytes: 1 arg (path)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cBytes, nil
	case "write_bytes":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("write_bytes: 2 args (fd, bytes)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cBytes)
		return c.cInt, nil
	case "write_file":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("write_file: 2 args (path, content)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cString)
		return c.cInt, nil
	case "write_file_bytes":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("write_file_bytes: 2 args (path, bytes)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cBytes)
		return c.cInt, nil
	case "write_file_raw", "read_file_raw":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("%s: 3 args (path, ptr, nbytes)", ex.Callee)
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cInt)
		c.addPair(argSlots[2], c.cInt)
		return c.cInt, nil
	case "rename":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("rename: 2 args (from, to)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cString)
		return c.cInt, nil
	case "remove":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("remove: 1 arg (path)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cInt, nil
	case "list_dir":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("list_dir: 1 arg (path)")
		}
		c.addPair(argSlots[0], c.cString)
		return newSliceSlot(c, c.cString), nil
	case "fsync":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("fsync: 1 arg (path)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cInt, nil
	case "proc_spawn":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("proc_spawn: 1 arg(s)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cInt, nil
	case "proc_write":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("proc_write: 2 arg(s)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cBytes)
		return c.cInt, nil
	case "proc_close_stdin":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("proc_close_stdin: 1 arg(s)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "proc_read_line":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("proc_read_line: 1 arg(s)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cString, nil
	case "proc_kill":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("proc_kill: 1 arg(s)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "proc_wait":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("proc_wait: 1 arg(s)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "mkdir":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("mkdir: 1 arg (path)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cInt, nil
	case "is_dir":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("is_dir: 1 arg (path)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cBool, nil
	case "file_size":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("file_size: 1 arg (path)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cInt, nil
	case "is_symlink":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("is_symlink: 1 arg (path)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cBool, nil
	case "system":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("system: 1 arg (command string)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cInt, nil
	case "https_get":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("https_get: 1 arg (url string)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cString, nil
	case "https_post":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("https_post: 2 args (url string, body string)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cString)
		return c.cString, nil
	case "exit":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("exit: 1 arg (status code int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "flush":
		if len(argSlots) != 0 {
			return 0, fmt.Errorf("flush: no args")
		}
		return c.cInt, nil
	case "arena_reset":
		if len(argSlots) != 0 {
			return 0, fmt.Errorf("arena_reset: no args")
		}
		return c.cInt, nil
	case "escape":
		// identity at the type level: escape(x) has exactly x's type
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("escape: 1 arg (the value to copy out of the arena block)")
		}
		return argSlots[0], nil
	case "base64_encode", "base64_decode", "url_encode", "url_decode", "sha256":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("%s: 1 arg (string)", ex.Callee)
		}
		c.addPair(argSlots[0], c.cString)
		return c.cString, nil
	case "base64_encode_bytes":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("base64_encode_bytes: 1 arg (bytes)")
		}
		c.addPair(argSlots[0], c.cBytes)
		return c.cString, nil
	case "base64_decode_bytes":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("base64_decode_bytes: 1 arg (string)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cBytes, nil
	case "hmac_sha256":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("hmac_sha256: 2 args (key, message)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cString)
		return c.cString, nil
	case "sqlite_open":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("sqlite_open: 1 arg (path string)")
		}
		c.addPair(argSlots[0], c.cString)
		return c.cInt, nil
	case "sqlite_exec", "sqlite_query":
		if len(argSlots) != 2 && len(argSlots) != 3 {
			return 0, fmt.Errorf("%s: 2 or 3 args (db int, sql string[, params []string])", ex.Callee)
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cString)
		if len(argSlots) == 3 {
			c.addPair(argSlots[2], newSliceSlot(c, c.cString))
		}
		if ex.Callee == "sqlite_query" {
			return c.cString, nil
		}
		return c.cInt, nil
	case "sqlite_errmsg":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("sqlite_errmsg: 1 arg (db int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cString, nil
	case "sqlite_close":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("sqlite_close: 1 arg (db int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "regex_match":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("regex_match: 2 args (s, pattern)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cString)
		return c.cBool, nil
	case "regex_find":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("regex_find: 2 args (s, pattern)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cString)
		return c.cString, nil
	case "regex_replace":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("regex_replace: 3 args (s, pattern, repl)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cString)
		c.addPair(argSlots[2], c.cString)
		return c.cString, nil
	case "regex_groups":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("regex_groups: 2 args (s, pattern)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cString)
		return newSliceSlot(c, c.cString), nil
	case "http_get":
		return 0, fmt.Errorf("http_get returns 3 values; use: status, body, err := http_get(url)")
	case "sock_read":
		return 0, fmt.Errorf("sock_read returns 2 values; use: data, err := sock_read(fd)")
	case "listen_on_err":
		return 0, fmt.Errorf("listen_on_err returns 2 values; use: fd, err := listen_on_err(host, port)")
	case "dial_timeout":
		return 0, fmt.Errorf("dial_timeout returns 2 values; use: fd, err := dial_timeout(host, port, ms)")
	case "udp_recvfrom":
		return 0, fmt.Errorf("udp_recvfrom returns 3 values; use: data, addr, port := udp_recvfrom(fd)")
	case "http_request":
		return 0, fmt.Errorf("http_request returns 3 values; use: status, body, err := http_request(method, url, headers, body)")
	case "json_get":
		return 0, fmt.Errorf("json_get returns 2 values; use: value, err := json_get(json, path)")
	case "exec":
		return 0, fmt.Errorf("exec returns 3 values; use: code, out, err := exec(cmd)")
	case "mmap_file":
		return 0, fmt.Errorf("mmap_file returns 2 values; use: ptr, size := mmap_file(path)")
	case "stat":
		return 0, fmt.Errorf("stat returns 3 values; use: kind, size, mtime := stat(path)")
	case "rsa_generate":
		return 0, fmt.Errorf("rsa_generate returns 2 values; use: priv, pub := rsa_generate(bits)")
	case "x509_pubkey":
		return 0, fmt.Errorf("x509_pubkey returns 2 values; use: n, e := x509_pubkey(cert_der)")
	case "wss_open":
		if len(argSlots) != 1 && len(argSlots) != 2 {
			return 0, fmt.Errorf("wss_open: 1 or 2 args (url string[, headers []string])")
		}
		c.addPair(argSlots[0], c.cString)
		if len(argSlots) == 2 {
			c.addPair(argSlots[1], newSliceSlot(c, c.cString))
		}
		return c.cInt, nil
	case "wss_send":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("wss_send: 2 args (conn int, msg string)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cString)
		return c.cInt, nil
	case "wss_recv":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("wss_recv: 1 arg (conn int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cString, nil
	case "wss_send_bin":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("wss_send_bin: 2 args (conn int, payload bytes)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cBytes)
		return c.cInt, nil
	case "wss_recv_bin":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("wss_recv_bin: 1 arg (conn int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cBytes, nil
	case "wss_close":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("wss_close: 1 arg (conn int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "ws_open":
		if len(argSlots) != 1 && len(argSlots) != 2 {
			return 0, fmt.Errorf("ws_open: 1 or 2 args (url string[, headers []string])")
		}
		c.addPair(argSlots[0], c.cString)
		if len(argSlots) == 2 {
			c.addPair(argSlots[1], newSliceSlot(c, c.cString))
		}
		return c.cInt, nil
	case "ws_send":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("ws_send: 2 args (conn int, msg string)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cString)
		return c.cInt, nil
	case "ws_recv":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("ws_recv: 1 arg (conn int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cString, nil
	case "ws_send_bin":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("ws_send_bin: 2 args (conn int, payload bytes)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cBytes)
		return c.cInt, nil
	case "ws_recv_bin":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("ws_recv_bin: 1 arg (conn int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cBytes, nil
	case "ws_close":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("ws_close: 1 arg (conn int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "tls_client_fd":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("tls_client_fd: 2 args (fd int, hostname string)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cString)
		return c.cInt, nil
	case "tls_client_fd_ca":
		if len(argSlots) != 3 {
			return 0, fmt.Errorf("tls_client_fd_ca: 3 args (fd int, hostname string, ca_pem string)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cString)
		c.addPair(argSlots[2], c.cString)
		return c.cInt, nil
	case "tls_client_fd_pin":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("tls_client_fd_pin: 2 args (fd int, sha256_hex string)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cString)
		return c.cInt, nil
	case "tls_session_get":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("tls_session_get: 1 arg (tls int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cString, nil
	case "tls_session_reused":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("tls_session_reused: 1 arg (tls int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "tls_client_fd_resume":
		if len(argSlots) != 4 {
			return 0, fmt.Errorf("tls_client_fd_resume: 4 args (fd int, hostname string, ca_pem string, session string)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cString)
		c.addPair(argSlots[2], c.cString)
		c.addPair(argSlots[3], c.cString)
		return c.cInt, nil
	case "tls_peer_cert_der":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("tls_peer_cert_der: 1 arg (tls int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cBytes, nil
	case "tls_error":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("tls_error: 1 arg (tls int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cString, nil
	case "tls_server_ctx":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("tls_server_ctx: 2 args (certfile, keyfile — both string)")
		}
		c.addPair(argSlots[0], c.cString)
		c.addPair(argSlots[1], c.cString)
		return c.cInt, nil
	case "tls_accept":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("tls_accept: 2 args (ctx int, fd int)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cInt)
		return c.cInt, nil
	case "tls_read":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("tls_read: 1 arg (tls int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cString, nil
	case "tls_read_bytes":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("tls_read_bytes: 1 arg (tls int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cBytes, nil
	case "tls_write":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("tls_write: 2 args (tls int, data string)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cString)
		return c.cInt, nil
	case "tls_write_bytes":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("tls_write_bytes: 2 args (tls int, data bytes)")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cBytes)
		return c.cInt, nil
	case "tls_close":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("tls_close: 1 arg (tls int)")
		}
		c.addPair(argSlots[0], c.cInt)
		return c.cInt, nil
	case "write":
		if len(argSlots) != 2 {
			return 0, fmt.Errorf("write: 2 args")
		}
		c.addPair(argSlots[0], c.cInt)
		c.addPair(argSlots[1], c.cString)
		return c.cInt, nil
	case "close":
		if len(argSlots) != 1 {
			return 0, fmt.Errorf("close: 1 arg")
		}
		// arg is an fd (int) or a channel — codegen dispatches on its kind. Don't
		// pin it to int, so close(ch) type-checks.
		return c.cVoid, nil
	}
	if _, isFunc := c.funcs[ex.Callee]; !isFunc {
		// not a top-level function — maybe a function-valued local variable
		if slot, isVar := c.vars[fn.Name][ex.Callee]; isVar {
			sig, err := c.funcOf(slot, len(argSlots))
			if err != nil {
				return 0, err
			}
			for i := range argSlots {
				c.addPair(sig.params[i], argSlots[i])
			}
			return sig.ret, nil
		}
		return 0, fmt.Errorf("%s: call to undefined function %q", fn.Name, ex.Callee)
	}
	// instantiate a specialization of the callee for this call site; non-
	// variadic calls also pre-unify the argument types and may reuse a
	// finished instance with an identical rigid signature (#957)
	inst, err := c.instantiateArgs(ex.Callee, argSlots, !c.funcs[ex.Callee].Variadic)
	if err != nil {
		return 0, err
	}
	params := c.funcParam[inst]
	c.callInst[fn.Name][ex] = inst
	if c.funcs[ex.Callee].Variadic {
		nfixed := len(params) - 1
		vparam := params[nfixed] // the variadic parameter is a slice
		if ex.Spread {
			if len(argSlots) != nfixed+1 {
				return 0, fmt.Errorf("%s: expected %d args before the spread, got %d", ex.Callee, nfixed, len(argSlots)-1)
			}
			for i := 0; i < nfixed; i++ {
				c.addPair(params[i], argSlots[i])
			}
			c.addPair(vparam, argSlots[nfixed]) // spread slice IS the variadic slice
		} else {
			if len(argSlots) < nfixed {
				return 0, fmt.Errorf("%s: expected at least %d args, got %d", ex.Callee, nfixed, len(argSlots))
			}
			for i := 0; i < nfixed; i++ {
				c.addPair(params[i], argSlots[i])
			}
			elem, err := c.sliceElem(vparam)
			if err != nil {
				return 0, err
			}
			for i := nfixed; i < len(argSlots); i++ {
				c.addPair(argSlots[i], elem)
			}
		}
	} else {
		if len(params) != len(argSlots) {
			return 0, fmt.Errorf("%s: expected %d args, got %d", ex.Callee, len(params), len(argSlots))
		}
		for i := range params {
			c.addPair(params[i], argSlots[i])
		}
	}
	rets := c.funcRets[inst]
	switch len(rets) {
	case 0:
		return c.cVoid, nil
	case 1:
		return rets[0], nil
	default:
		return 0, fmt.Errorf("%s returns %d values; use a multi-assignment (a, b := %s(...))", ex.Callee, len(rets), ex.Callee)
	}
}

// ---- queries used by codegen ----

func (c *Checker) RetArity(fn string) int { return len(c.funcRets[fn]) }

// RetNames returns the named return identifiers of an instance (empty if none).
func (c *Checker) RetNames(inst string) []string { return c.instFn[inst].Returns }

// ParamElemCType returns the element C type of a slice-typed parameter.
func (c *Checker) ParamElemCType(fn string, i int) string {
	r := c.find(c.funcParam[fn][i])
	if c.kind[r] == KSlice && c.elem[r] >= 0 {
		return c.ctypeSlot(c.elem[r])
	}
	return "int64_t"
}
func (c *Checker) RetKindAt(fn string, i int) Kind { return c.kindOf(c.funcRets[fn][i]) }
func (c *Checker) ParamKind(fn string, i int) Kind {
	return c.kindOf(c.funcParam[fn][i])
}
func (c *Checker) VarKind(fn, name string) Kind { return c.kindOf(c.vars[fn][name]) }
func (c *Checker) Locals(fn string) []string    { return c.localOrder[fn] }

// slotOf returns the slot an expression node was assigned in a given instance.
func (c *Checker) slotOf(inst string, n Node) int { return c.nodeSlot[inst][n] }

func (c *Checker) NodeKind(inst string, n Node) Kind { return c.kindOf(c.slotOf(inst, n)) }

// ElemKindOf returns the element kind of a slice- or channel-typed node.
func (c *Checker) ElemKindOf(inst string, n Node) Kind {
	r := c.find(c.slotOf(inst, n))
	if (c.kind[r] == KSlice || c.kind[r] == KChan) && c.elem[r] >= 0 {
		return c.kindOf(c.elem[r])
	}
	return KInt
}

// ctypeSlot renders the C type of a slot, resolving struct names and slices.
func (c *Checker) ctypeSlot(slot int) string {
	r := c.find(slot)
	switch c.kind[r] {
	case KFloat:
		return "double"
	case KBool:
		return "int"
	case KString:
		return "char*"
	case KBytes:
		return "mfl_bytes"
	case KVoid:
		return "void"
	case KSlice:
		return "mfl_slice"
	case KStruct:
		return "mfl_" + c.sname[r]
	case KChan:
		return "mfl_chan*"
	case KMap:
		return "mfl_map*"
	case KFunc:
		return "mfl_closure"
	}
	return "int64_t"
}

func (c *Checker) RetCTypeAt(fn string, i int) string { return c.ctypeSlot(c.funcRets[fn][i]) }
func (c *Checker) ParamCType(fn string, i int) string { return c.ctypeSlot(c.funcParam[fn][i]) }
func (c *Checker) VarCType(fn, name string) string    { return c.ctypeSlot(c.vars[fn][name]) }

// VarTypeString is the MFL type string of a named variable in an instance —
// used by goStmt to classify a closure's captured variables for the arena-
// boundary deep copy (#314).
func (c *Checker) VarTypeString(fn, name string) string { return c.typeStringSlot(c.vars[fn][name]) }
func (c *Checker) NodeCType(inst string, n Node) string { return c.ctypeSlot(c.slotOf(inst, n)) }

// ElemCType renders the C type of a slice- or channel-node's element.
func (c *Checker) ElemCType(inst string, n Node) string {
	r := c.find(c.slotOf(inst, n))
	if (c.kind[r] == KSlice || c.kind[r] == KChan) && c.elem[r] >= 0 {
		return c.ctypeSlot(c.elem[r])
	}
	return "int64_t"
}

// ElemTypeString is the MFL type string of a slice/channel element (e.g.
// "string", "int", a struct name) — used to compute channel string offsets.
func (c *Checker) ElemTypeString(inst string, n Node) string {
	r := c.find(c.slotOf(inst, n))
	if (c.kind[r] == KSlice || c.kind[r] == KChan) && c.elem[r] >= 0 {
		return c.typeStringSlot(c.elem[r])
	}
	return "int"
}

// Types returns the declared struct types (codegen emits a C typedef per type).
func (c *Checker) StructTypes() map[string]*TypeDecl { return c.structs }

// IsTopFunc reports whether name is a top-level function (vs a closure value).
func (c *Checker) IsTopFunc(name string) bool { _, ok := c.funcs[name]; return ok }

// ---- monomorphization queries for codegen ----

// Reps returns the representative instances — one C function is emitted per one.
func (c *Checker) Reps() []string { return c.reps }

// CName is an instance's C function name.
func (c *Checker) CName(inst string) string { return c.cnameOf[inst] }

// SrcFunc returns the source function an instance specializes.
func (c *Checker) SrcFunc(inst string) *FuncDecl { return c.instFn[inst] }

// CalleeInst is the callee instance for a call node inside an enclosing instance.
func (c *Checker) CalleeInst(encl string, call *Call) string {
	return c.callInst[encl][call]
}

// CalleeCName is the C name to call for a call node inside an enclosing instance.
func (c *Checker) CalleeCName(encl string, call *Call) string {
	return c.cnameOf[c.callInst[encl][call]]
}

// ClosureCName is the C name of the lambda a MakeClosure builds, in context.
func (c *Checker) ClosureCName(encl string, mc *MakeClosure) string {
	return c.cnameOf[c.closureInst[encl][mc]]
}

// ClosureInst returns the lambda instance a MakeClosure builds, in context.
func (c *Checker) ClosureInst(encl string, mc *MakeClosure) string {
	return c.closureInst[encl][mc]
}

// sigCTypes returns the parameter and return C types of a function-valued slot.
func (c *Checker) sigCTypes(slot int) ([]string, string) {
	r := c.find(slot)
	if c.kind[r] == KFunc && c.fsig[r] != nil {
		sig := c.fsig[r]
		ps := make([]string, len(sig.params))
		for i, p := range sig.params {
			ps[i] = c.ctypeSlot(p)
		}
		return ps, c.ctypeSlot(sig.ret)
	}
	return nil, "int64_t"
}

func (c *Checker) NodeFuncSig(inst string, n Node) ([]string, string) {
	return c.sigCTypes(c.slotOf(inst, n))
}
func (c *Checker) VarFuncSig(fn, name string) ([]string, string) {
	return c.sigCTypes(c.vars[fn][name])
}

// TypeString renders a node's resolved type as a canonical string (int, float,
// bool, string, a struct name, []T, map[K]V) — used to key JSON serializers.
func (c *Checker) TypeString(inst string, n Node) string { return c.typeStringSlot(c.slotOf(inst, n)) }

func (c *Checker) typeStringSlot(slot int) string {
	r := c.find(slot)
	switch c.kind[r] {
	case KFloat:
		return "float"
	case KBool:
		return "bool"
	case KString:
		return "string"
	case KBytes:
		return "bytes" // was missing: a bytes channel element / go argument read as "int" (#658)
	case KStruct:
		return c.sname[r]
	case KSlice:
		return "[]" + c.typeStringSlot(c.elem[r])
	case KChan:
		return "chan " + c.typeStringSlot(c.elem[r])
	case KMap:
		return "map[" + c.typeStringSlot(c.mkey[r]) + "]" + c.typeStringSlot(c.mval[r])
	case KVoid:
		return "void"
	}
	return "int"
}

// map key/value accessors for a map-typed node (used by codegen).
func (c *Checker) MapKeyKind(inst string, n Node) Kind { return c.mapPart(inst, n, true, true).(Kind) }
func (c *Checker) MapValCType(inst string, n Node) string {
	return c.mapPart(inst, n, false, false).(string)
}
func (c *Checker) MapKeyCType(inst string, n Node) string {
	return c.mapPart(inst, n, true, false).(string)
}

func (c *Checker) mapPart(inst string, n Node, key bool, asKind bool) interface{} {
	r := c.find(c.slotOf(inst, n))
	slot := -1
	if c.kind[r] == KMap {
		if key {
			slot = c.mkey[r]
		} else {
			slot = c.mval[r]
		}
	}
	if slot < 0 {
		if asKind {
			return KInt
		}
		return "int64_t"
	}
	if asKind {
		return c.kindOf(slot)
	}
	return c.ctypeSlot(slot)
}
