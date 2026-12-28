package main

import (
	"encoding/binary"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// #858: the macOS target cross-compiles via `zig cc -target <arch>-macos`.
// zig ships a macOS SDK sysroot (libSystem.tbd + Libc headers), so no Apple
// SDK is needed; the emitted C is the native target's — the prelude's
// __APPLE__ branches do the platform work under the C compiler. These checks
// mirror the windows target's: toolchain-free ones exercise CompileToCTarget
// and the link planning; the Mach-O builds are gated on a runnable zig like
// the PE builds are.

// The whole design rests on one invariant: a macOS build emits byte-identical
// C to a native build, so the selfhost parity gates and every __APPLE__ path in
// the prelude apply unchanged. Pin it — a future divergence must be deliberate.
func TestMacOSEmitsSameCAsNative(t *testing.T) {
	prog, err := ParseProgram([]string{
		normalize(`func worker(ch) { ch <- 42 }`),
		normalize(`func main() {
    ch := make(chan int)
    go worker(ch)
    println(str(<-ch))
}`)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	natC, _, err := CompileToCTarget(prog, false, targetNative)
	if err != nil {
		t.Fatalf("native compile: %v", err)
	}
	for _, target := range []string{targetMacOSArm64, targetMacOSX86_64} {
		macC, _, err := CompileToCTarget(prog, false, target)
		if err != nil {
			t.Fatalf("%s compile: %v", target, err)
		}
		if macC != natC {
			t.Fatalf("%s emitted C differs from native — the targets are meant to share it", target)
		}
	}
}

func TestMacOSZigTriples(t *testing.T) {
	if got := macosZigTriple(targetMacOSArm64); got != "aarch64-macos" {
		t.Fatalf("macos-arm64 triple = %q", got)
	}
	if got := macosZigTriple(targetMacOSX86_64); got != "x86_64-macos" {
		t.Fatalf("macos-x86_64 triple = %q", got)
	}
}

// The -L/-l/-rpath tail: -lssl only when TLS is used (crypto/XEdDSA need
// libcrypto alone), rpath for keg-only Homebrew dylibs, and nothing for
// libm/pthread/dl — all inside libSystem.
func TestMacOSLinkLibs(t *testing.T) {
	if got := macosLinkLibs(false, false, false, "", ""); len(got) != 0 {
		t.Fatalf("plain program should link nothing extra, got %v", got)
	}
	got := macosLinkLibs(true, true, false, "/opt/homebrew/opt/openssl@3", "")
	want := []string{"-L/opt/homebrew/opt/openssl@3/lib", "-Wl,-rpath,/opt/homebrew/opt/openssl@3/lib", "-lssl", "-lcrypto"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("TLS libs = %v, want %v", got, want)
	}
	got = macosLinkLibs(false, true, true, "/ossl", "/sodium")
	want = []string{
		"-L/ossl/lib", "-Wl,-rpath,/ossl/lib", "-lcrypto",
		"-L/sodium/lib", "-Wl,-rpath,/sodium/lib", "-lsodium",
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("crypto+XEdDSA libs = %v, want %v", got, want)
	}
}

// --static-link resolves archives through the host cc's search path, which
// knows nothing of the macOS dirs — rejected before any compilation happens.
func TestMacOSRejectsStaticLink(t *testing.T) {
	prog, err := ParseProgram([]string{normalize(`func main() { println("x") }`)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	err = BuildMacOSLinked(prog, t.TempDir()+"/x", false, targetMacOSArm64, LinkOptions{StaticLinks: []string{"foo"}})
	if err == nil || !strings.Contains(err.Error(), "--static-link") {
		t.Fatalf("expected a --static-link rejection, got %v", err)
	}
}

// cmdBuild rejects --static for the macOS targets up front (ld64 cannot
// statically link libSystem) — before the source file is even read.
func TestMacOSRejectsStaticFlag(t *testing.T) {
	for _, target := range []string{targetMacOSArm64, targetMacOSX86_64} {
		err := cmdBuild([]string{"does-not-exist.mfl", "--target", target, "--static"})
		if err == nil || !strings.Contains(err.Error(), "--static") {
			t.Fatalf("%s --static: expected rejection, got %v", target, err)
		}
	}
}

// TLS/crypto/XEdDSA link OpenSSL/libsodium built for macOS, which the caller
// supplies — zig's sysroot has neither. The error must name the env var, not
// fail later inside the linker.
func TestMacOSTLSNeedsOpenSSL(t *testing.T) {
	t.Setenv("MACHIN_MACOS_OPENSSL", "")
	t.Setenv("MACHIN_MACOS_SODIUM", "")
	prog, err := ParseProgram([]string{normalize(`func main() {
    body := https_get("https://example.com")
    println(len(body))
}`)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	err = BuildMacOS(prog, t.TempDir()+"/tls", false, targetMacOSArm64)
	if err == nil || !strings.Contains(err.Error(), "MACHIN_MACOS_OPENSSL") {
		t.Fatalf("expected a MACHIN_MACOS_OPENSSL requirement, got %v", err)
	}
}

// machOHeader reads the Mach-O magic + cputype so a test can prove the file is
// a Mach-O for the requested arch, not just "some bytes".
func machOHeader(t *testing.T, path string) (magic uint32, cputype uint32) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if len(b) < 8 {
		t.Fatalf("%s: too small for a Mach-O header", path)
	}
	return binary.LittleEndian.Uint32(b[0:4]), binary.LittleEndian.Uint32(b[4:8])
}

func requireZig(t *testing.T) {
	t.Helper()
	if err := exec.Command(zigPath(), "version").Run(); err != nil {
		t.Skipf("zig not runnable (%v) — skipping macOS Mach-O build", err)
	}
}

// A hello-world program cross-compiles to a real Mach-O for BOTH arches —
// the CPU type in the header proves which triple zig used.
func TestMacOSBuildsMachO(t *testing.T) {
	requireZig(t)
	prog, err := ParseProgram([]string{normalize(`func main() {
    println("hello macos")
    println(6 * 7)
}`)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for _, tc := range []struct {
		target  string
		cputype uint32
	}{
		{targetMacOSArm64, 0x0100000c},  // CPU_TYPE_ARM64 | CPU_ARCH_ABI64
		{targetMacOSX86_64, 0x01000007}, // CPU_TYPE_X86_64
	} {
		out := t.TempDir() + "/app"
		if err := BuildMacOS(prog, out, false, tc.target); err != nil {
			t.Fatalf("BuildMacOS (%s): %v", tc.target, err)
		}
		magic, cputype := machOHeader(t, out)
		if magic != 0xfeedfacf {
			t.Fatalf("%s: bad Mach-O magic %#x", tc.target, magic)
		}
		if cputype != tc.cputype {
			t.Fatalf("%s: cputype %#x, want %#x", tc.target, cputype, tc.cputype)
		}
	}
}

// The risky part of the target is what the sysroot lacks: SQLite and zlib are
// compiled in from the vendored sources (no libsqlite3/libz tbd), while regex
// uses the sysroot's own <regex.h>. A program exercising all three must link.
func TestMacOSBuildsBundledLibs(t *testing.T) {
	requireZig(t)
	prog, err := ParseProgram([]string{normalize(`func main() {
    println(regex_match("a.c", "abc"))
    println(len(zlib_decompress(zlib_compress(bytes("hi hi"), 5))))
    db := sqlite_open("x.db")
    sqlite_exec(db, "CREATE TABLE IF NOT EXISTS t(id INTEGER PRIMARY KEY)")
    sqlite_close(db)
    println("done")
}`)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out := t.TempDir() + "/app"
	if err := BuildMacOS(prog, out, false, targetMacOSArm64); err != nil {
		t.Fatalf("BuildMacOS (bundled libs): %v", err)
	}
	magic, _ := machOHeader(t, out)
	if magic != 0xfeedfacf {
		t.Fatalf("bad Mach-O magic %#x", magic)
	}
}
