package main

import (
	"strings"
	"testing"
)

// compileWasm is a tiny helper: encode loose source, parse, and compile for the
// wasm target, returning the emitted C and the exported names.
func compileWasm(t *testing.T, srcs ...string) (string, []string) {
	t.Helper()
	var decls []string
	for _, s := range srcs {
		blocks, err := splitFunctions(s)
		if err != nil {
			t.Fatalf("split: %v", err)
		}
		for _, b := range blocks {
			decls = append(decls, normalize(b))
		}
	}
	prog, err := ParseProgram(decls)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	csrc, exports, err := CompileToCTarget(prog, false, targetWasm)
	if err != nil {
		t.Fatalf("compile wasm: %v", err)
	}
	return csrc, exports
}

const wasmApp = `
extern "env" {
    fn set_html(string)
}
func view(n) (s) { s = "n=" + str(n * n) }
export func render(n) { set_html(view(n)) }
`

// A wasm module needs no main: an export func is its own reachability root, and
// the host drives the module through it. The native C entry point is omitted.
func TestWasmExportRootsWithoutMain(t *testing.T) {
	csrc, exports := compileWasm(t, wasmApp)
	if len(exports) != 1 || exports[0] != "render" {
		t.Fatalf("exports = %v, want [render]", exports)
	}
	if !strings.Contains(csrc, "mfl_render") {
		t.Fatal("render was tree-shaken despite being exported")
	}
	if !strings.Contains(csrc, "mfl_view") {
		t.Fatal("view (reachable from the export) was not emitted")
	}
	if strings.Contains(csrc, "int main(int argc") {
		t.Fatal("wasm target should not emit a native int main entry point")
	}
}

// FFI imports become wasm imports (import_module/import_name) so the host (JS)
// supplies them; exports carry export_name so the host sees the clean name.
func TestWasmImportAndExportAttributes(t *testing.T) {
	csrc, _ := compileWasm(t, wasmApp)
	if !strings.Contains(csrc, `import_module("env")`) || !strings.Contains(csrc, `import_name("set_html")`) {
		t.Fatal("FFI extern was not tagged as a wasm import")
	}
	if !strings.Contains(csrc, `export_name("render")`) {
		t.Fatal("exported function was not tagged with export_name")
	}
}

// The POSIX socket/tty runtime is pay-as-you-go under wasm: a frontend module
// that touches neither pulls in no socket()/termios symbols.
func TestWasmOmitsUnusedPosixRuntime(t *testing.T) {
	csrc, _ := compileWasm(t, wasmApp)
	for _, sym := range []string{"socket(", "SO_REUSEADDR", "mfl_listen", "mfl_dial", "tcsetattr", "mfl_raw_mode"} {
		if strings.Contains(csrc, sym) {
			t.Fatalf("wasm module pulled in unused POSIX symbol %q", sym)
		}
	}
}

// But when the program does use sockets, the net runtime is emitted (so a wasm
// program that genuinely dials is still well-formed C).
func TestWasmKeepsUsedNetRuntime(t *testing.T) {
	csrc, _ := compileWasm(t, `
extern "env" { fn log_i(i32) }
export func ping() { fd := dial("host", 80)  log_i(int(fd)) }
`)
	if !strings.Contains(csrc, "mfl_dial") {
		t.Fatal("net runtime omitted despite dial() being called")
	}
}

// #841: an `export func` the program already calls exports THAT instance's
// signature — not a second, unconstrained root instantiation that defaults to
// int and is emitted under the same export_name.
func TestWasmExportReusesInternalInstance(t *testing.T) {
	csrc, exports := compileWasm(t, `
export func half(x) (r) { r = float(x) * 0.5 }
export func twice(x) (r) { r = float(x) * 2.0 }
func main() { println(str(twice(1.5))) }
`)
	if len(exports) != 2 {
		t.Fatalf("exports = %v, want [half twice]", exports)
	}
	// twice is called with a float internally: exactly one instance, one
	// export_name, and it takes a double — not a second int64_t twin.
	if n := strings.Count(csrc, `export_name("twice")`); n != 1 {
		t.Fatalf("export_name(\"twice\") emitted %d times, want 1", n)
	}
	if !strings.Contains(csrc, `export_name("twice"))) double mfl_twice_`) {
		t.Fatal("twice export does not take a double parameter")
	}
	if n := strings.Count(csrc, `export_name("half")`); n != 1 {
		t.Fatalf("export_name(\"half\") emitted %d times, want 1", n)
	}
}

// #841: an `export func` used at two different type sets cannot pick one
// signature for the host — the wasm build rejects it instead of emitting two
// functions under one export name. Native is unaffected (no export_name is
// emitted there).
func TestWasmExportRejectsMultipleInstantiations(t *testing.T) {
	prog := progFromSrc(t, `
export func f(x) (r) { r = x + 1 }
func main() { println(str(f(1)))  println(str(f(1.5))) }
`)
	if _, _, err := CompileToCTarget(prog, false, targetWasm); err == nil ||
		!strings.Contains(err.Error(), `export "f" is used with more than one set of types`) {
		t.Fatalf("wasm compile err = %v, want the multi-instantiation export error", err)
	}
	if _, _, err := CompileToCTarget(prog, false, targetNative); err != nil {
		t.Fatalf("native compile should still accept it: %v", err)
	}
}

// The native target is unchanged: it always carries the POSIX runtime and emits
// the int main entry point, and FFI externs stay plain (no wasm attributes).
func TestNativeTargetUnchanged(t *testing.T) {
	prog, err := ParseProgram([]string{normalize("func main() { println(1) }")})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	csrc, exports, err := CompileToCTarget(prog, false, targetNative)
	if err != nil {
		t.Fatalf("compile native: %v", err)
	}
	if len(exports) != 0 {
		t.Fatalf("native exports = %v, want none", exports)
	}
	if !strings.Contains(csrc, "mfl_listen") || !strings.Contains(csrc, "mfl_raw_mode") {
		t.Fatal("native target should always carry the full POSIX runtime")
	}
	if !strings.Contains(csrc, "int main(int argc") {
		t.Fatal("native target must emit int main")
	}
	if strings.Contains(csrc, "import_module") {
		t.Fatal("native target must not emit wasm import attributes")
	}
}
