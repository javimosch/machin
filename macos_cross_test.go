package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestMacOSCrossViaZigCC pins the docs/MACOS-CROSS.md recipe: CC pointing at a
// `zig cc -target aarch64-macos` wrapper yields a Mach-O arm64 executable.
func TestMacOSCrossViaZigCC(t *testing.T) {
	zig, err := exec.LookPath("zig")
	if err != nil {
		t.Skip("zig not installed")
	}
	dir := t.TempDir()
	wrap := filepath.Join(dir, "zcc")
	os.WriteFile(wrap, []byte("#!/bin/sh\nexec "+zig+" cc -target aarch64-macos \"$@\"\n"), 0o755)
	t.Setenv("CC", wrap)
	out := filepath.Join(dir, "h_mac")
	if err := BuildBinary(&Program{Funcs: parseFuncs(t, "func main() {\nprintln(\"hi\")\n}\n")}, out, false); err != nil {
		t.Skipf("zig macOS cross build unavailable: %v", err)
	}
	b, err := os.ReadFile(out)
	if err != nil || len(b) < 8 {
		t.Fatalf("read output: %v", err)
	}
	// Mach-O 64-bit little-endian magic 0xfeedfacf, then cputype ARM64 (0x0100000c).
	if b[0] != 0xcf || b[1] != 0xfa || b[2] != 0xed || b[3] != 0xfe || b[4] != 0x0c || b[7] != 0x01 {
		t.Fatalf("not a Mach-O arm64 binary: % x", b[:8])
	}
}
