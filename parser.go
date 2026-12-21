package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

type Parser struct {
	toks    []Token
	pos     int
	structs map[string]bool // known struct type names (for T{...} literals)
	tmpCnt  int             // counter for compiler-generated temp names (multi-assign lvalue destructuring)
}

// newTempName returns a fresh, source-unreachable local variable name, used
// to destructure a multi-assign into a field/index destination: the value is
// first bound to a temp by the call, then stored into place.
func (p *Parser) newTempName() string {
	p.tmpCnt++
	return fmt.Sprintf("_matmp%d", p.tmpCnt)
}

func (p *Parser) peek() Token { return p.toks[p.pos] }
func (p *Parser) next() Token {
	t := p.toks[p.pos]
	if p.pos < len(p.toks)-1 {
		p.pos++
	}
	return t
}

func (p *Parser) expect(kind TokKind, val string) (Token, error) {
	t := p.peek()
	if t.Kind != kind || (val != "" && t.Val != val) {
		return t, fmt.Errorf("expected %q, got %q at pos %d", val, t.Val, t.Pos)
	}
	return p.next(), nil
}

// ParseFunc parses a single decoded function source into a FuncDecl.
func ParseFunc(src string) (*FuncDecl, error) { return ParseFuncWith(src, nil) }

// ParseFuncWith parses a function, recognizing T{...} literals for the given
// known struct type names.
func ParseFuncWith(src string, structs map[string]bool) (*FuncDecl, error) {
	toks, err := Lex(src)
	if err != nil {
		return nil, err
	}
	p := &Parser{toks: toks, structs: structs}
	fn, err := p.parseFuncDecl()
	if err != nil {
		return nil, err
	}
	if p.peek().Kind != TEOF {
		return nil, fmt.Errorf("trailing tokens after function: %q", p.peek().Val)
	}
	return fn, nil
}

// ParseProgram parses decoded top-level declarations (each was one base64
// line). Type declarations are parsed first so their names are known when
// parsing functions, which lets `T{...}` be disambiguated from a block.
func ParseProgram(decls []string) (*Program, error) {
	prog := &Program{}
	structs := map[string]bool{}
	var funcSrcs []string
	var globalSrcs []string
	for _, src := range decls {
		toks, err := Lex(src)
		if err != nil {
			return nil, err
		}
		if toks[0].Kind == TKeyword && toks[0].Val == "type" {
			td, err := ParseType(src)
			if err != nil {
				return nil, err
			}
			prog.Types = append(prog.Types, td)
			structs[td.Name] = true
		} else if toks[0].Kind == TKeyword && toks[0].Val == "extern" {
			ed, err := ParseExtern(src)
			if err != nil {
				return nil, err
			}
			prog.Externs = append(prog.Externs, ed)
		} else if toks[0].Kind == TKeyword && toks[0].Val == "var" {
			globalSrcs = append(globalSrcs, src)
		} else {
			funcSrcs = append(funcSrcs, src)
		}
	}
	// a cstruct is also a first-class MFL struct (int/float fields); synthesize
	// its TypeDecl so MFL code can construct and field-access it.
	cstructNames := map[string]bool{}
	for _, ed := range prog.Externs {
		for _, cs := range ed.Structs {
			cstructNames[cs.Name] = true
		}
	}
	for _, ed := range prog.Externs {
		for _, cs := range ed.Structs {
			if cs.Opaque {
				// an opaque handle: wrap the real C type (from the header) by value;
				// no MFL fields to construct or access.
				prog.Types = append(prog.Types, &TypeDecl{Name: cs.Name, COpaque: cs.Name})
				structs[cs.Name] = true
				continue
			}
			fields := make([]Field, len(cs.Fields))
			for i, f := range cs.Fields {
				// a cstruct field may be another cstruct (nested by-value struct)
				if cstructNames[f.CType] {
					fields[i] = Field{Name: f.Name, Type: f.CType}
				} else {
					fields[i] = Field{Name: f.Name, Type: ffiMFLType(f.CType)}
				}
			}
			prog.Types = append(prog.Types, &TypeDecl{Name: cs.Name, Fields: fields})
			structs[cs.Name] = true
		}
	}
	for _, src := range globalSrcs {
		gv, err := ParseGlobalWith(src, structs)
		if err != nil {
			return nil, err
		}
		prog.Globals = append(prog.Globals, gv)
	}
	for _, src := range funcSrcs {
		fn, err := ParseFuncWith(src, structs)
		if err != nil {
			return nil, err
		}
		prog.Funcs = append(prog.Funcs, fn)
	}
	liftClosures(prog) // closure conversion: lift function literals to top level
	return prog, nil
}

// ParseGlobal parses a top-level package variable: `var name = expr`.
func ParseGlobal(src string) (*GlobalVar, error) { return ParseGlobalWith(src, nil) }

// ParseGlobalWith parses a global with the program's struct names in scope, so an
// initializer may be a struct composite literal (`var cfg = Config{...}`).
func ParseGlobalWith(src string, structs map[string]bool) (*GlobalVar, error) {
	toks, err := Lex(src)
	if err != nil {
		return nil, err
	}
	p := &Parser{toks: toks, structs: structs}
	if _, err := p.expect(TKeyword, "var"); err != nil {
		return nil, err
	}
	nameTok, err := p.expect(TIdent, "")
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(TOp, "="); err != nil {
		return nil, fmt.Errorf("global %q: expected `= <expr>` (a package var needs an initializer)", nameTok.Val)
	}
	val, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if p.peek().Kind != TEOF {
		return nil, fmt.Errorf("trailing tokens after global %q: %q", nameTok.Val, p.peek().Val)
	}
	return &GlobalVar{Name: nameTok.Val, Init: val}, nil
}

// ParseExtern parses a single extern declaration (foreign C functions).
func ParseExtern(src string) (*ExternDecl, error) {
	toks, err := Lex(src)
	if err != nil {
		return nil, err
	}
	p := &Parser{toks: toks}
	ed, err := p.parseExternDecl()
	if err != nil {
		return nil, err
	}
	if p.peek().Kind != TEOF {
		return nil, fmt.Errorf("trailing tokens after extern: %q", p.peek().Val)
	}
	return ed, nil
}

// isExternDirective reports whether a word starts an extern-block directive
// (and so cannot be a function's return type).
func isExternDirective(s string) bool {
	return s == "header" || s == "link" || s == "cflags" || s == "fn" || s == "cstruct"
}

// parseExternDecl parses:
//
//	extern "lib" { header "h.h" link "l" cflags "..." fn Name(t, t) ret ... }
func (p *Parser) parseExternDecl() (*ExternDecl, error) {
	if _, err := p.expect(TKeyword, "extern"); err != nil {
		return nil, err
	}
	lib, err := p.expect(TString, "")
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(TPunct, "{"); err != nil {
		return nil, err
	}
	ed := &ExternDecl{Lib: lib.Val}
	str := func(dst *string) error {
		s, err := p.expect(TString, "")
		if err != nil {
			return err
		}
		*dst = s.Val
		return nil
	}
	for p.peek().Val != "}" && p.peek().Kind != TEOF {
		kw := p.next()
		switch kw.Val {
		case "header":
			if err := str(&ed.Header); err != nil {
				return nil, err
			}
		case "link":
			var l string
			if err := str(&l); err != nil {
				return nil, err
			}
			ed.Links = append(ed.Links, l)
		case "cflags":
			if err := str(&ed.CFlags); err != nil {
				return nil, err
			}
		case "cstruct":
			name, err := p.expect(TIdent, "")
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(TPunct, "{"); err != nil {
				return nil, err
			}
			var fields []ExternField
			for p.peek().Val != "}" && p.peek().Kind != TEOF {
				fname, err := p.expect(TIdent, "") // field name, then its C type
				if err != nil {
					return nil, err
				}
				ct := p.next()
				if ct.Kind != TIdent {
					return nil, fmt.Errorf("cstruct %s: expected a C type for field %s, got %q", name.Val, fname.Val, ct.Val)
				}
				fields = append(fields, ExternField{Name: fname.Val, CType: ct.Val})
				for p.peek().Val == "," || p.peek().Val == ";" {
					p.next()
				}
			}
			if _, err := p.expect(TPunct, "}"); err != nil {
				return nil, err
			}
			ed.Structs = append(ed.Structs, ExternStruct{Name: name.Val, Fields: fields, Opaque: len(fields) == 0})
		case "fn":
			name, err := p.expect(TIdent, "")
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(TPunct, "("); err != nil {
				return nil, err
			}
			var params []string
			for p.peek().Val != ")" && p.peek().Kind != TEOF {
				// cb(t1, t2)ret is a C callback parameter: a plain function pointer
				// (no closure environment), taking the given FFI scalar types and
				// returning ret ("" means void). Phase 4a (issue #305): only
				// captureless MFL functions may be passed here — the checker enforces
				// that, since a raw C fn pointer has no slot for a captured env.
				if p.peek().Kind == TIdent && p.peek().Val == "cb" && p.pos+1 < len(p.toks) && p.toks[p.pos+1].Val == "(" {
					p.next() // "cb"
					p.next() // "("
					var cbParams []string
					for p.peek().Val != ")" && p.peek().Kind != TEOF {
						pt := p.next()
						if pt.Kind != TIdent {
							return nil, fmt.Errorf("extern fn %s: expected a callback parameter type, got %q", name.Val, pt.Val)
						}
						cbParams = append(cbParams, pt.Val)
						for p.peek().Val == "," {
							p.next()
						}
					}
					if _, err := p.expect(TPunct, ")"); err != nil {
						return nil, err
					}
					cbRet := ""
					if p.peek().Kind == TIdent && !isExternDirective(p.peek().Val) {
						cbRet = p.next().Val
					}
					params = append(params, "cb("+strings.Join(cbParams, ",")+")"+cbRet)
					for p.peek().Val == "," {
						p.next()
					}
					continue
				}
				// a leading * means "deref this pointer (an MFL int) and pass the
				// pointed-to C struct by value" — e.g. fn LoadModelFromMesh(*Mesh).
				prefix := ""
				if p.peek().Val == "*" {
					p.next()
					prefix = "*"
				}
				t := p.next() // a scalar FFI type or a cstruct name; validated by the checker
				if t.Kind != TIdent {
					return nil, fmt.Errorf("extern fn %s: expected a parameter type, got %q", name.Val, t.Val)
				}
				// a trailing * means "pass this MFL cstruct by pointer, writing the
				// modified struct back" (inout) — e.g. fn UploadMesh(Mesh*, bool).
				suffix := ""
				if p.peek().Val == "*" {
					p.next()
					suffix = "*"
				}
				params = append(params, prefix+t.Val+suffix)
				for p.peek().Val == "," {
					p.next()
				}
			}
			if _, err := p.expect(TPunct, ")"); err != nil {
				return nil, err
			}
			ret := ""
			if p.peek().Kind == TIdent && !isExternDirective(p.peek().Val) {
				ret = p.next().Val // an explicit return type; absence means void
			}
			ed.Funcs = append(ed.Funcs, ExternFunc{Name: name.Val, Params: params, Ret: ret})
		default:
			return nil, fmt.Errorf("extern: expected header/link/cflags/cstruct/fn, got %q", kw.Val)
		}
	}
	if _, err := p.expect(TPunct, "}"); err != nil {
		return nil, err
	}
	if len(ed.Funcs) == 0 && len(ed.Structs) == 0 {
		return nil, fmt.Errorf("extern %q: no fn or cstruct declarations", ed.Lib)
	}
	return ed, nil
}

// ParseType parses a single decoded struct type declaration.
func ParseType(src string) (*TypeDecl, error) {
	toks, err := Lex(src)
	if err != nil {
		return nil, err
	}
	p := &Parser{toks: toks}
	td, err := p.parseTypeDecl()
	if err != nil {
		return nil, err
	}
	if p.peek().Kind != TEOF {
		return nil, fmt.Errorf("trailing tokens after type: %q", p.peek().Val)
	}
	return td, nil
}

// parseTypeDecl parses: type Name struct { field type  field type ... }
func (p *Parser) parseTypeDecl() (*TypeDecl, error) {
	if _, err := p.expect(TKeyword, "type"); err != nil {
		return nil, err
	}
	name, err := p.expect(TIdent, "")
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(TKeyword, "struct"); err != nil {
		return nil, err
	}
	if _, err := p.expect(TPunct, "{"); err != nil {
		return nil, err
	}
	var fields []Field
	for p.peek().Val != "}" && p.peek().Kind != TEOF {
		fname, err := p.expect(TIdent, "")
		if err != nil {
			return nil, err
		}
		ftype, err := p.parseTypeName()
		if err != nil {
			return nil, err
		}
		fields = append(fields, Field{Name: fname.Val, Type: ftype})
		for p.peek().Val == ";" || p.peek().Val == "," {
			p.next()
		}
	}
	if _, err := p.expect(TPunct, "}"); err != nil {
		return nil, err
	}
	return &TypeDecl{Name: name.Val, Fields: fields}, nil
}

// parseTypeName parses a field/element type: int, float, bool, string, a struct
// name, or []elem.
func (p *Parser) parseTypeName() (string, error) {
	if p.peek().Val == "[" {
		p.next()
		if _, err := p.expect(TPunct, "]"); err != nil {
			return "", err
		}
		elem, err := p.parseTypeName()
		if err != nil {
			return "", err
		}
		return "[]" + elem, nil
	}
	if p.peek().Val == "map" {
		p.next()
		if _, err := p.expect(TPunct, "["); err != nil {
			return "", err
		}
		key, err := p.parseTypeName()
		if err != nil {
			return "", err
		}
		if _, err := p.expect(TPunct, "]"); err != nil {
			return "", err
		}
		val, err := p.parseTypeName()
		if err != nil {
			return "", err
		}
		return "map[" + key + "]" + val, nil
	}
	if p.peek().Val == "chan" {
		p.next()
		elem, err := p.parseTypeName()
		if err != nil {
			return "", err
		}
		return "chan " + elem, nil
	}
	if p.peek().Val == "func" { // a function value; its signature is inferred
		p.next()
		return "func", nil
	}
	t := p.next()
	if t.Kind != TIdent {
		return "", fmt.Errorf("expected a type name, got %q", t.Val)
	}
	return t.Val, nil
}

func (p *Parser) parseFuncDecl() (*FuncDecl, error) {
	exported := false
	if p.peek().Kind == TKeyword && p.peek().Val == "export" {
		p.next()
		exported = true
	}
	if _, err := p.expect(TKeyword, "func"); err != nil {
		return nil, err
	}
	nameTok, err := p.expect(TIdent, "")
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(TPunct, "("); err != nil {
		return nil, err
	}
	var params []string
	variadic := false
	for p.peek().Val != ")" {
		pt, err := p.expect(TIdent, "")
		if err != nil {
			return nil, err
		}
		params = append(params, pt.Val)
		if p.peek().Val == "..." { // variadic: must be the last parameter
			p.next()
			variadic = true
			break
		}
		if p.peek().Val == "," {
			p.next()
		} else {
			break
		}
	}
	if _, err := p.expect(TPunct, ")"); err != nil {
		return nil, err
	}
	// optional named return values: func f(a, b) (q, r) { ... }
	var returns []string
	if p.peek().Val == "(" {
		p.next()
		for p.peek().Val != ")" {
			rt, err := p.expect(TIdent, "")
			if err != nil {
				return nil, err
			}
			returns = append(returns, rt.Val)
			if p.peek().Val == "," {
				p.next()
			} else {
				break
			}
		}
		if _, err := p.expect(TPunct, ")"); err != nil {
			return nil, err
		}
	}
	// optional declarative contract clauses: `requires <expr>` / `ensures <expr>`,
	// zero or more, between the return clause and the body. Each predicate is a
	// full boolean expression; the loop stops at the body's `{`.
	var requires, ensures []Expr
	for {
		t := p.peek()
		if t.Kind == TIdent && (t.Val == "requires" || t.Val == "ensures") {
			p.next()
			pred, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if t.Val == "requires" {
				requires = append(requires, pred)
			} else {
				ensures = append(ensures, pred)
			}
			continue
		}
		break
	}
	body, err := p.parseBlock()
	if err != nil {
		return nil, err
	}
	return &FuncDecl{Name: nameTok.Val, Params: params, Returns: returns, Requires: requires, Ensures: ensures, Variadic: variadic, Body: body, Exported: exported}, nil
}

func (p *Parser) parseBlock() ([]Stmt, error) {
	if _, err := p.expect(TPunct, "{"); err != nil {
		return nil, err
	}
	var stmts []Stmt
	for !p.atPunct("}") && p.peek().Kind != TEOF {
		ss, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, ss...)
		// optional semicolons
		for p.atPunct(";") {
			p.next()
		}
	}
	if _, err := p.expect(TPunct, "}"); err != nil {
		return nil, err
	}
	return stmts, nil
}

// parseStmt parses one syntactic statement. It returns a slice because a
// multi-assign into a field/index destination (e.g. `ns.rng, v = next(s.rng)`)
// desugars into several AST statements: a temp-destructuring MultiAssign
// followed by the field/index stores.
func (p *Parser) parseStmt() ([]Stmt, error) {
	t := p.peek()
	if t.Kind == TKeyword {
		switch t.Val {
		case "return":
			p.next()
			if p.atPunct("}") || p.atPunct(";") {
				return []Stmt{&ReturnStmt{}}, nil
			}
			vals, err := p.parseExprList()
			if err != nil {
				return nil, err
			}
			return []Stmt{&ReturnStmt{Vals: vals}}, nil
		case "break":
			p.next()
			return []Stmt{&BreakStmt{}}, nil
		case "continue":
			p.next()
			return []Stmt{&ContinueStmt{}}, nil
		case "if":
			s, err := p.parseIf()
			if err != nil {
				return nil, err
			}
			return []Stmt{s}, nil
		case "while":
			s, err := p.parseWhile()
			if err != nil {
				return nil, err
			}
			return []Stmt{s}, nil
		case "for":
			s, err := p.parseFor()
			if err != nil {
				return nil, err
			}
			return []Stmt{s}, nil
		case "arena":
			p.next()
			body, err := p.parseBlock()
			if err != nil {
				return nil, err
			}
			return []Stmt{&ArenaStmt{Body: body}}, nil
		case "go":
			p.next()
			call, err := p.parsePostfix()
			if err != nil {
				return nil, err
			}
			c, ok := call.(*Call)
			if !ok {
				return nil, fmt.Errorf("go requires a function call")
			}
			return []Stmt{&GoStmt{Call: c}}, nil
		case "select":
			s, err := p.parseSelect()
			if err != nil {
				return nil, err
			}
			return []Stmt{s}, nil
		case "var":
			p.next()
			nameTok, err := p.expect(TIdent, "")
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(TOp, "="); err != nil {
				return nil, err
			}
			val, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			return []Stmt{&AssignStmt{Name: nameTok.Val, Op: ":=", Val: val}}, nil
		}
	}
	// declaration: ident := expr
	if t.Kind == TIdent && isPunctTok(p.toks[p.pos+1], ":=") {
		name := p.next().Val
		p.next() // :=
		val, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		return []Stmt{&AssignStmt{Name: name, Op: ":=", Val: val}}, nil
	}
	// expression, possibly an assignment target (ident = / slice[i] =), the
	// first destination of a multi-assign (x, y = ... / x, y := ...), or the
	// channel of a send statement (ch <- v) — parseExprForStmt (unlike parseExpr)
	// does NOT reinterpret a trailing `<-` as `<` + unary `-`, so it's left
	// here for the send-statement check below to claim.
	x, err := p.parseExprForStmt()
	if err != nil {
		return nil, err
	}
	if p.atPunct(",") {
		return p.parseMultiAssign(x)
	}
	if p.atPunct("<-") { // channel send: ch <- v
		p.next()
		val, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		return []Stmt{&SendStmt{Ch: x, Val: val}}, nil
	}
	if p.atPunct("=") {
		p.next()
		val, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		switch lhs := x.(type) {
		case *Ident:
			return []Stmt{&AssignStmt{Name: lhs.Name, Op: "=", Val: val}}, nil
		case *Index:
			return []Stmt{&IndexAssign{Target: lhs, Val: val}}, nil
		case *FieldAccess:
			return []Stmt{&FieldAssign{Target: lhs, Val: val}}, nil
		default:
			return nil, fmt.Errorf("cannot assign to %T", x)
		}
	}
	return []Stmt{&ExprStmt{X: x}}, nil
}

func (p *Parser) parseIf() (Stmt, error) {
	p.next() // if
	cond, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	then, err := p.parseBlock()
	if err != nil {
		return nil, err
	}
	var els []Stmt
	if p.peek().Kind == TKeyword && p.peek().Val == "else" {
		p.next()
		if p.peek().Kind == TKeyword && p.peek().Val == "if" {
			s, err := p.parseIf()
			if err != nil {
				return nil, err
			}
			els = []Stmt{s}
		} else {
			els, err = p.parseBlock()
			if err != nil {
				return nil, err
			}
		}
	}
	return &IfStmt{Cond: cond, Then: then, Else: els}, nil
}

func (p *Parser) parseWhile() (Stmt, error) {
	p.next() // while
	cond, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	body, err := p.parseBlock()
	if err != nil {
		return nil, err
	}
	return &WhileStmt{Cond: cond, Body: body}, nil
}

// parseSelect parses: select { case <comm>: <stmts> ... [default: <stmts>] }
// where <comm> is `v := <-ch`, `<-ch`, or `ch <- v`. `case`/`default` are matched
// contextually (not reserved words).
func (p *Parser) parseSelect() (Stmt, error) {
	p.next() // select
	if _, err := p.expect(TPunct, "{"); err != nil {
		return nil, err
	}
	sel := &SelectStmt{}
	for !p.atPunct("}") && p.peek().Kind != TEOF {
		t := p.peek()
		kw := t.Val
		if t.Kind == TIdent && kw == "default" {
			p.next()
			if _, err := p.expect(TPunct, ":"); err != nil {
				return nil, err
			}
			body, err := p.parseSelectBody()
			if err != nil {
				return nil, err
			}
			sel.Default = body
			sel.HasDefault = true
			continue
		}
		if t.Kind != TIdent || kw != "case" {
			return nil, fmt.Errorf("select: expected 'case' or 'default', got %q", kw)
		}
		p.next() // case
		var sc SelectCase
		if p.atPunct("<-") {
			// case <-ch:  (receive, discard)
			p.next()
			ch, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			sc.RecvCh = ch
			sc.Name = "_"
		} else if p.peek().Kind == TIdent && (isPunctTok(p.toks[p.pos+1], ":=") || isPunctTok(p.toks[p.pos+1], ",")) {
			// case v := <-ch:   or   case v, ok := <-ch:
			name := p.next().Val
			okName := ""
			if p.atPunct(",") {
				p.next() // ,
				ok2, e := p.expect(TIdent, "")
				if e != nil {
					return nil, e
				}
				okName = ok2.Val
			}
			if _, err := p.expect(TOp, ":="); err != nil {
				return nil, err
			}
			if _, err := p.expect(TOp, "<-"); err != nil {
				return nil, err
			}
			ch, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			sc.RecvCh = ch
			sc.Name = name
			sc.OkName = okName
		} else {
			// case ch <- v:  (send) — use parseExprForStmt, not parseExpr: the
			// latter reinterprets a trailing `<-` as `<` + unary `-` (issue #208),
			// which would swallow the very `<-` this branch needs to see next.
			ch, err := p.parseExprForStmt()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(TOp, "<-"); err != nil {
				return nil, err
			}
			val, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			sc.SendCh = ch
			sc.SendVal = val
		}
		if _, err := p.expect(TPunct, ":"); err != nil {
			return nil, err
		}
		body, err := p.parseSelectBody()
		if err != nil {
			return nil, err
		}
		sc.Body = body
		sel.Cases = append(sel.Cases, sc)
	}
	if _, err := p.expect(TPunct, "}"); err != nil {
		return nil, err
	}
	return sel, nil
}

// parseSelectBody parses the statements of one select case, up to the next
// case/default or the closing brace.
func (p *Parser) parseSelectBody() ([]Stmt, error) {
	var stmts []Stmt
	for {
		t := p.peek()
		if t.Kind == TEOF || p.atPunct("}") ||
			(t.Kind == TIdent && (t.Val == "case" || t.Val == "default")) {
			break
		}
		ss, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, ss...)
		for p.atPunct(";") {
			p.next()
		}
	}
	return stmts, nil
}

// parseExprList parses one or more comma-separated expressions.
func (p *Parser) parseExprList() ([]Expr, error) {
	var list []Expr
	for {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		list = append(list, e)
		if !p.atPunct(",") {
			break
		}
		p.next()
	}
	return list, nil
}

// parseMultiAssign parses `first, dest, ... (:=|=) rhs`, where first is the
// already-parsed leading destination. Each destination may be an identifier,
// a field access (a.b.c), or an index (xs[i]) — matching what single-assignment
// already accepts. `:=` still requires plain identifiers, since it declares.
func (p *Parser) parseMultiAssign(first Expr) ([]Stmt, error) {
	targets := []Expr{first}
	for p.atPunct(",") {
		p.next()
		e, err := p.parseExprForStmt()
		if err != nil {
			return nil, err
		}
		targets = append(targets, e)
	}
	op := p.peek().Val
	if op != ":=" && op != "=" {
		return nil, fmt.Errorf("expected := or = after name list, got %q", op)
	}
	p.next()
	rhs, err := p.parseExprList()
	if err != nil {
		return nil, err
	}

	allIdent := true
	for _, t := range targets {
		if _, ok := t.(*Ident); !ok {
			allIdent = false
			break
		}
	}
	if op == ":=" && !allIdent {
		return nil, fmt.Errorf("cannot declare a field or index with :=")
	}
	if allIdent {
		names := make([]string, len(targets))
		for i, t := range targets {
			names[i] = t.(*Ident).Name
		}
		return []Stmt{&MultiAssign{Names: names, Op: op, Rhs: rhs}}, nil
	}

	// Mixed lvalues: the call runs once, destructuring into temporaries, then
	// each destination is stored into left to right (as Go does).
	names := make([]string, len(targets))
	var stores []Stmt
	for i, t := range targets {
		switch lhs := t.(type) {
		case *Ident:
			if lhs.Name == "_" {
				names[i] = "_"
				continue
			}
			tmp := p.newTempName()
			names[i] = tmp
			stores = append(stores, &AssignStmt{Name: lhs.Name, Op: "=", Val: &Ident{Name: tmp}})
		case *Index:
			tmp := p.newTempName()
			names[i] = tmp
			stores = append(stores, &IndexAssign{Target: lhs, Val: &Ident{Name: tmp}})
		case *FieldAccess:
			tmp := p.newTempName()
			names[i] = tmp
			stores = append(stores, &FieldAssign{Target: lhs, Val: &Ident{Name: tmp}})
		default:
			return nil, fmt.Errorf("cannot assign to %T", t)
		}
	}
	stmts := make([]Stmt, 0, 1+len(stores))
	stmts = append(stmts, &MultiAssign{Names: names, Op: ":=", Rhs: rhs})
	stmts = append(stmts, stores...)
	return stmts, nil
}

// parseRange parses `IDENT [, IDENT] := range EXPR { ... }` (the `for` already
// consumed). The first name is the index/key, the optional second is the value.
func (p *Parser) parseRange() (Stmt, error) {
	key, err := p.expect(TIdent, "")
	if err != nil {
		return nil, err
	}
	val := ""
	if p.atPunct(",") {
		p.next()
		vt, err := p.expect(TIdent, "")
		if err != nil {
			return nil, err
		}
		val = vt.Val
	}
	if _, err := p.expect(TOp, ":="); err != nil {
		return nil, err
	}
	if _, err := p.expect(TKeyword, "range"); err != nil {
		return nil, err
	}
	x, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	body, err := p.parseBlock()
	if err != nil {
		return nil, err
	}
	return &RangeStmt{Key: key.Val, Val: val, X: x, Body: body}, nil
}

// parseFor handles Go's looping forms, desugared onto WhileStmt:
//
//	for { ... }        infinite loop
//	for cond { ... }   loop while cond
func (p *Parser) parseFor() (Stmt, error) {
	p.next() // for
	if p.atPunct("{") {
		body, err := p.parseBlock()
		if err != nil {
			return nil, err
		}
		return &WhileStmt{Cond: &BoolLit{Val: true}, Body: body}, nil
	}
	// range header: `for IDENT [, IDENT] := range EXPR`
	if p.peek().Kind == TIdent && (isPunctTok(p.toks[p.pos+1], ":=") || isPunctTok(p.toks[p.pos+1], ",")) {
		return p.parseRange()
	}
	cond, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	body, err := p.parseBlock()
	if err != nil {
		return nil, err
	}
	return &WhileStmt{Cond: cond, Body: body}, nil
}

// ---- Expression parsing (precedence climbing) ----

var precedence = map[string]int{
	"||": 1,
	"&&": 2,
	"==": 3, "!=": 3,
	"<": 4, "<=": 4, ">": 4, ">=": 4,
	"+": 5, "-": 5, "|": 5, "^": 5,
	"*": 6, "/": 6, "%": 6, "<<": 6, ">>": 6, "&": 6,
}

func (p *Parser) parseExpr() (Expr, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	return p.parseBinaryFrom(left, 1)
}

// parseExprForStmt is parseExpr for the ONE context where a bare `<-`
// immediately after the parsed expression must NOT be reinterpreted: the
// leading expression of a simple statement, which may turn out to be the
// channel of a send (ch <- v). Every other caller (if/while conditions,
// assignment/return values, call arguments, nested sub-expressions, ...) uses
// parseExpr, which does reinterpret it — see parseBinaryFrom.
func (p *Parser) parseExprForStmt() (Expr, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	if p.atPunct("<-") {
		// don't split: this may be a channel send (ch <- v) — leave `<-`
		// for parseSimpleStmt's send-statement check to claim.
		return left, nil
	}
	return p.parseBinaryFrom(left, 1)
}

// parseBinaryFrom is precedence-climbing from an already-parsed left operand.
func (p *Parser) parseBinaryFrom(left Expr, minPrec int) (Expr, error) {
	for {
		t := p.peek()
		if t.Kind != TOp {
			break
		}
		// `x < -1`: machin's canonical form tightens whitespace, so `< -1`
		// becomes byte-adjacent and the lexer greedily merges it into one
		// `<-` token — indistinguishable, at the lexer, from a channel
		// receive/send marker. `<-` is never a valid infix operator, so if
		// we're looking for one and see it, the only sensible reading is `<`
		// followed by unary `-` on the next operand (issue #208). A genuine
		// channel send's `<-` is never reached here: parseExprForStmt (used
		// only for a statement's leading expression) stops at it before
		// calling this method, leaving it for the send-statement check.
		if t.Val == "<-" {
			ltPrec := precedence["<"]
			if ltPrec < minPrec {
				break
			}
			p.next() // consume the merged `<-`
			operand, err := p.parseUnary()
			if err != nil {
				return nil, err
			}
			right, err := p.parseBinaryFrom(&Unary{Op: "-", X: operand}, ltPrec+1)
			if err != nil {
				return nil, err
			}
			left = &Binary{Op: "<", L: left, R: right}
			continue
		}
		prec, ok := precedence[t.Val]
		if !ok || prec < minPrec {
			break
		}
		op := p.next().Val
		rightOperand, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		right, err := p.parseBinaryFrom(rightOperand, prec+1)
		if err != nil {
			return nil, err
		}
		left = &Binary{Op: op, L: left, R: right}
	}
	return left, nil
}

func (p *Parser) parseUnary() (Expr, error) {
	t := p.peek()
	if t.Kind == TOp && (t.Val == "-" || t.Val == "!" || t.Val == "^") {
		p.next()
		x, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return &Unary{Op: t.Val, X: x}, nil
	}
	if t.Kind == TOp && t.Val == "<-" { // channel receive
		p.next()
		ch, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return &Recv{Ch: ch}, nil
	}
	return p.parsePostfix()
}

// parsePostfix parses a primary followed by any number of [index] operators.
func (p *Parser) parsePostfix() (Expr, error) {
	x, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	for p.atPunct("[") || p.atPunct(".") || p.atPunct("(") {
		switch p.peek().Val {
		case ".":
			p.next()
			name, err := p.expect(TIdent, "")
			if err != nil {
				return nil, err
			}
			x = &FieldAccess{X: x, Name: name.Val}
		case "(":
			args, _, err := p.parseCallArgs()
			if err != nil {
				return nil, err
			}
			x = &CallValue{Fn: x, Args: args}
		default: // "["
			p.next()
			if p.peek().Val == ":" { // x[:hi]
				p.next()
				var hi Expr
				if p.peek().Val != "]" {
					hi, err = p.parseExpr()
					if err != nil {
						return nil, err
					}
				}
				if _, err := p.expect(TPunct, "]"); err != nil {
					return nil, err
				}
				x = &SliceExpr{X: x, Hi: hi}
				break
			}
			first, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if p.peek().Val == ":" { // x[lo:hi] or x[lo:]
				p.next()
				var hi Expr
				if p.peek().Val != "]" {
					hi, err = p.parseExpr()
					if err != nil {
						return nil, err
					}
				}
				if _, err := p.expect(TPunct, "]"); err != nil {
					return nil, err
				}
				x = &SliceExpr{X: x, Lo: first, Hi: hi}
				break
			}
			if _, err := p.expect(TPunct, "]"); err != nil {
				return nil, err
			}
			x = &Index{X: x, Idx: first}
		}
	}
	return x, nil
}

func (p *Parser) parsePrimary() (Expr, error) {
	t := p.peek()
	switch t.Kind {
	case TInt:
		p.next()
		n, err := strconv.ParseInt(t.Val, 0, 64) // base 0: decimal, 0x hex, 0b binary, 0o octal
		if err != nil {
			// A non-decimal literal (0x/0b/0o) is a bit pattern, not a magnitude: if it
			// fits in 64 bits unsigned, reinterpret it as its two's-complement int value
			// instead of erroring, matching how the arithmetic already treats overflow.
			isDecimal := len(t.Val) < 2 || t.Val[0] != '0' || (t.Val[1] != 'x' && t.Val[1] != 'X' && t.Val[1] != 'b' && t.Val[1] != 'B' && t.Val[1] != 'o' && t.Val[1] != 'O')
			if !isDecimal {
				if u, uerr := strconv.ParseUint(t.Val, 0, 64); uerr == nil {
					return &IntLit{Val: int64(u)}, nil
				}
				return nil, fmt.Errorf("literal %s exceeds 64-bit range (max 0xFFFFFFFFFFFFFFFF)", t.Val)
			}
			return nil, fmt.Errorf("decimal literal %s exceeds int range (max %d); for a bit pattern, write it in hex/binary/octal instead", t.Val, int64(math.MaxInt64))
		}
		return &IntLit{Val: n}, nil
	case TFloat:
		p.next()
		f, err := strconv.ParseFloat(t.Val, 64)
		if err != nil {
			return nil, err
		}
		return &FloatLit{Val: f}, nil
	case TString:
		p.next()
		return &StringLit{Val: t.Val}, nil
	case TKeyword:
		switch t.Val {
		case "true":
			p.next()
			return &BoolLit{Val: true}, nil
		case "false":
			p.next()
			return &BoolLit{Val: false}, nil
		case "nil":
			p.next()
			return &NilLit{}, nil
		case "make":
			return p.parseMake()
		case "func":
			return p.parseFuncLit()
		}
		return nil, fmt.Errorf("unexpected keyword %q", t.Val)
	case TIdent:
		p.next()
		if p.atPunct("(") {
			return p.parseCall(t.Val)
		}
		if p.atPunct("{") && p.structs[t.Val] {
			return p.parseStructLit(t.Val)
		}
		return &Ident{Name: t.Val}, nil
	case TPunct:
		if t.Val == "(" {
			p.next()
			x, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(TPunct, ")"); err != nil {
				return nil, err
			}
			return x, nil
		}
		if t.Val == "[" {
			return p.parseSliceLit()
		}
	}
	return nil, fmt.Errorf("unexpected token %q at pos %d", t.Val, t.Pos)
}

// parseMake parses make(chan T) or make(map[K]V).
func (p *Parser) parseMake() (Expr, error) {
	p.next() // make
	if _, err := p.expect(TPunct, "("); err != nil {
		return nil, err
	}
	switch p.peek().Val {
	case "chan":
		p.next()
		elem, err := p.parseTypeName()
		if err != nil {
			return nil, err
		}
		if p.peek().Kind == TPunct && p.peek().Val == "," {
			return nil, fmt.Errorf("make(chan T, n): channels are unbounded, a capacity argument is not supported; use make(chan T) (at pos %d)", p.peek().Pos)
		}
		if _, err := p.expect(TPunct, ")"); err != nil {
			return nil, err
		}
		return &MakeChan{Elem: elem}, nil
	case "map":
		p.next()
		if _, err := p.expect(TPunct, "["); err != nil {
			return nil, err
		}
		key, err := p.parseTypeName()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(TPunct, "]"); err != nil {
			return nil, err
		}
		val, err := p.parseTypeName()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(TPunct, ")"); err != nil {
			return nil, err
		}
		return &MakeMap{Key: key, Val: val}, nil
	}
	if p.peek().Kind == TPunct && p.peek().Val == "[" {
		// make([]T, n) / make([]T, len, cap)
		p.next()
		if _, err := p.expect(TPunct, "]"); err != nil {
			return nil, err
		}
		elem, err := p.parseTypeName()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(TPunct, ","); err != nil {
			return nil, err
		}
		length, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		ms := &MakeSlice{Elem: elem, Len: length}
		if p.peek().Kind == TPunct && p.peek().Val == "," {
			p.next()
			capacity, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			ms.Cap = capacity
		}
		if _, err := p.expect(TPunct, ")"); err != nil {
			return nil, err
		}
		return ms, nil
	}
	return nil, fmt.Errorf("make: expected chan, map or []T, got %q", p.peek().Val)
}

// parseStructLit parses Point{x: 1, y: 2} (keyed) or Point{1, 2} (positional).
func (p *Parser) parseStructLit(typeName string) (Expr, error) {
	if _, err := p.expect(TPunct, "{"); err != nil {
		return nil, err
	}
	lit := &StructLit{Type: typeName}
	for !p.atPunct("}") && p.peek().Kind != TEOF {
		// keyed?  ident ':' expr
		if p.peek().Kind == TIdent && isPunctTok(p.toks[p.pos+1], ":") {
			name := p.next().Val
			p.next() // ':'
			val, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			lit.FieldNames = append(lit.FieldNames, name)
			lit.Vals = append(lit.Vals, val)
		} else {
			val, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			lit.Vals = append(lit.Vals, val)
		}
		if p.atPunct(",") {
			p.next()
		} else {
			break
		}
	}
	if _, err := p.expect(TPunct, "}"); err != nil {
		return nil, err
	}
	if len(lit.FieldNames) != 0 && len(lit.FieldNames) != len(lit.Vals) {
		return nil, fmt.Errorf("struct literal %s mixes keyed and positional fields", typeName)
	}
	return lit, nil
}

// parseSliceLit parses a typed slice literal: []int{1, 2, 3} or []string{}.
func (p *Parser) parseSliceLit() (Expr, error) {
	if _, err := p.expect(TPunct, "["); err != nil {
		return nil, err
	}
	if _, err := p.expect(TPunct, "]"); err != nil {
		return nil, err
	}
	elem, err := p.parseTypeName() // any type: a name, func, []T, map[K]V, chan T
	if err != nil {
		return nil, fmt.Errorf("slice element type: %w", err)
	}
	if _, err := p.expect(TPunct, "{"); err != nil {
		return nil, err
	}
	var elems []Expr
	for !p.atPunct("}") && p.peek().Kind != TEOF {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		elems = append(elems, e)
		if p.atPunct(",") {
			p.next()
		} else {
			break
		}
	}
	if _, err := p.expect(TPunct, "}"); err != nil {
		return nil, err
	}
	return &SliceLit{Elem: elem, Elems: elems}, nil
}

func (p *Parser) parseCall(callee string) (Expr, error) {
	args, spread, err := p.parseCallArgs()
	if err != nil {
		return nil, err
	}
	return &Call{Callee: callee, Args: args, Spread: spread}, nil
}

// parseCallArgs parses a parenthesized argument list, reporting whether the
// final argument is spread (`expr...`).
// isPunctTok reports whether token t is the given punctuation/operator —
// distinct from a string literal that merely has the same value (e.g. ";").
func isPunctTok(t Token, val string) bool {
	return (t.Kind == TPunct || t.Kind == TOp) && t.Val == val
}

// atPunct reports whether the next token is the given punctuation/operator —
// distinct from a string literal that merely has the same value (e.g. ")").
func (p *Parser) atPunct(val string) bool {
	return isPunctTok(p.peek(), val)
}

func (p *Parser) parseCallArgs() ([]Expr, bool, error) {
	if _, err := p.expect(TPunct, "("); err != nil {
		return nil, false, err
	}
	var args []Expr
	spread := false
	for !p.atPunct(")") && p.peek().Kind != TEOF {
		a, err := p.parseExpr()
		if err != nil {
			return nil, false, err
		}
		args = append(args, a)
		if p.atPunct("...") { // spread: must be the last argument
			p.next()
			spread = true
			break
		}
		if p.atPunct(",") {
			p.next()
		} else {
			break
		}
	}
	if _, err := p.expect(TPunct, ")"); err != nil {
		return nil, false, err
	}
	return args, spread, nil
}

// parseFuncLit parses an anonymous function: func(a, b) { ... }.
func (p *Parser) parseFuncLit() (Expr, error) {
	p.next() // func
	if _, err := p.expect(TPunct, "("); err != nil {
		return nil, err
	}
	var params []string
	for p.peek().Val != ")" {
		pt, err := p.expect(TIdent, "")
		if err != nil {
			return nil, err
		}
		params = append(params, pt.Val)
		if p.peek().Val == "," {
			p.next()
		} else {
			break
		}
	}
	if _, err := p.expect(TPunct, ")"); err != nil {
		return nil, err
	}
	body, err := p.parseBlock()
	if err != nil {
		return nil, err
	}
	return &FuncLit{Params: params, Body: body}, nil
}
