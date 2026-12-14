package main

import (
	"strings"
	"testing"
)

// #841: an `export func` that is also called internally must export the
// instance the internal call sites actually use — not a second,
// default-int-typed instance emitted under the same export name.
func TestWasmExportReusesSoleInternalInstance(t *testing.T) {
	csrc, exports := compileWasm(t, `
export func half(x) (r) { r = float(x) * 0.5 }
export func twice(x) (r) { r = float(x) * 2.0 }
func main() { println(str(twice(1.5))) }
`)
	if len(exports) != 2 {
		t.Fatalf("exports = %v, want [half twice]", exports)
	}
	// exactly one export_name per export — no duplicate symbol for the host
	for _, name := range []string{"half", "twice"} {
		if n := strings.Count(csrc, `export_name("`+name+`")`); n != 1 {
			t.Fatalf("export_name(%q) appears %d times, want 1", name, n)
		}
	}
	// twice's only instance is the float one main calls: the host gets double,
	// not a second int64_t instance under the same name
	if strings.Contains(csrc, "mfl_twice_1") {
		t.Fatal("twice was instantiated twice under one export name")
	}
	if !strings.Contains(csrc, `export_name("twice"))) double mfl_twice_0(double v_x)`) {
		t.Fatal("twice export is not the float instance")
	}
}

// #841: an export used at two different type sets inside the program is
// ambiguous for the host — reject it on the wasm target the same way
// wasm-freestanding and android-lib already do.
func TestWasmExportRejectsMultipleTypeSets(t *testing.T) {
	prog, err := ParseProgram([]string{
		normalize("export func f(x) (r) { r = x + 1 }"),
		normalize("func main() { println(f(1))  println(f(1.5)) }"),
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, _, err := CompileToCTarget(prog, false, targetWasm); err == nil ||
		!strings.Contains(err.Error(), `export "f" is used with more than one set of types`) {
		t.Fatalf("expected multi-type export error, got %v", err)
	}
	// native has no host boundary: the same program still compiles
	if _, _, err := CompileToCTarget(prog, false, targetNative); err != nil {
		t.Fatalf("native compile should not reject multi-type exports: %v", err)
	}
}

// #841: `machin check` warns when an export parameter defaults to int while
// its only numeric use is float() — the host then must pass an i64 and any
// fraction is silently truncated.
func TestCheckWarnsExportFloatOnlyParam(t *testing.T) {
	src := "export func half(x) (r) { r = float(x) * 0.5 }\n" +
		"export func twice(x) (r) { r = float(x) * 2.0 }\n" +
		"func main() { println(str(twice(1.5))) }\n"
	r := analyzeSource(src, []string{"<t>"})
	if !r.OK {
		t.Fatalf("check failed: %+v", r.Diagnostics)
	}
	var found bool
	for _, w := range r.Warnings {
		if w.Code == "EXP001" {
			found = true
			if w.Decl != "half" || !strings.Contains(w.Message, `"x"`) {
				t.Fatalf("warning names the wrong decl/param: %+v", w)
			}
		}
	}
	if !found {
		t.Fatalf("expected an EXP001 warning for half's float()-only param, got %+v", r.Warnings)
	}
}

// The warning is narrow: int()-only params, unconstrained params, and params
// already pinned to float by an internal call site must not warn.
func TestCheckExportFloatWarningNegatives(t *testing.T) {
	for _, src := range []string{
		// int() consumes the param numerically but never as float
		"export func f(x) (r) { r = int(x) + 1 }\nfunc main() { println(1) }\n",
		// a param with no numeric-flex use at all stays a plain int default
		"export func add(a, b) (r) { r = a + b }\nfunc main() { println(add(1, 2)) }\n",
		// internal call site pins the export param to float — no int default
		"export func f(x) (r) { r = float(x) * 2.0 }\nfunc main() { println(f(1.5)) }\n",
	} {
		r := analyzeSource(src, []string{"<t>"})
		for _, w := range r.Warnings {
			if w.Code == "EXP001" {
				t.Fatalf("unexpected EXP001 for %q: %+v", src, w)
			}
		}
	}
}
