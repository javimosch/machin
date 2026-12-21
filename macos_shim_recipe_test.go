package main

import (
	"strings"
	"testing"
)

// The macOS-frameworks recipe in docs/LANGUAGE.md links a C-ABI shim with
// -framework flags passed through cflags. Pin that the documented extern block
// parses and keeps the flags verbatim (Refs #853).
func TestMacOSShimRecipeExternParses(t *testing.T) {
	src := `extern "shim" {
    cflags "-I./shim -L./shim -framework ScreenCaptureKit -framework Foundation"
    link "shim"
    header "shim.h"
    fn shim_capture_png(string) i32
}`
	ed, err := ParseExtern(src)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ed.CFlags, "-framework ScreenCaptureKit -framework Foundation") {
		t.Errorf("cflags lost the -framework flags: %q", ed.CFlags)
	}
}
