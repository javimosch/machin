package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// BuildWindowsLinked/BuildMacOSLinked unpack the vendored SQLite/zlib sources
// and compile in the CA bundle for TLS programs before invoking `zig cc` —
// all before the link itself. These branches are toolchain-independent, so
// drive them with a program using all three; the zig link may fail (no mingw
// OpenSSL / macOS OpenSSL in the test env) and that is fine — reaching the
// link stage is what this pins. See issue #977 (nightly coverage floor).
func TestCrossBuildUnpacksBundledSources(t *testing.T) {
	prog := progFromSrc(t, `func main() {
    body := https_get("https://example.com")
    println(len(body))
    println(len(zlib_decompress(zlib_compress(bytes("hi hi"), 5))))
    db := sqlite_open("x.db")
    sqlite_exec(db, "CREATE TABLE IF NOT EXISTS t(id INTEGER PRIMARY KEY)")
    sqlite_close(db)
}`)
	// Dummy library dirs: only the -I/-L flags consume them, and the zig link
	// is expected to fail without real headers — which is the point.
	sslDir := t.TempDir()
	t.Setenv("MACHIN_WIN_OPENSSL", sslDir)
	t.Setenv("MACHIN_MACOS_OPENSSL", sslDir)

	builds := map[string]func(string) error{
		"windows": func(out string) error { return BuildWindows(prog, out, false) },
		"macos":   func(out string) error { return BuildMacOS(prog, out, false, targetMacOSArm64) },
	}
	for name, build := range builds {
		err := build(filepath.Join(t.TempDir(), "app"))
		if err == nil {
			continue // a fully provisioned zig+libs host links for real
		}
		// Anything before the zig invocation is a real failure; the link
		// step itself reports through zigPath().
		if !strings.Contains(err.Error(), zigPath()) && !strings.Contains(err.Error(), "zig") {
			t.Fatalf("%s build failed before the zig link stage: %v", name, err)
		}
	}
}
