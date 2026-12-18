package main

import (
	"bytes"
	"compress/gzip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// #517 Phase 0: the windows target compiles the POSIX-independent core. These
// checks are toolchain-free (they exercise CompileToCTarget), mirroring the
// zig-free branches the wasm tests cover.

// SQLite is SUPPORTED on windows as of #517: the same bundled amalgamation the
// native --static build uses, which carries its own Win32 VFS. The preflight must
// therefore let it through — the rejection this replaces was the gap, not a rule.
//
// This checks the preflight and the emitted C only; that the produced .exe
// actually RUNS is verified by CI executing it on a windows-latest runner, since
// compiling a PE proves nothing about whether it works (#549).
func TestWindowsAcceptsSqlite(t *testing.T) {
	prog, err := ParseProgram([]string{normalize(`func main() {
    db := sqlite_open("x.db")
    sqlite_exec(db, "CREATE TABLE IF NOT EXISTS t(id INTEGER PRIMARY KEY)")
    sqlite_close(db)
}`)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	csrc, _, err := CompileToCTarget(prog, false, targetWindows)
	if err != nil {
		t.Fatalf("windows preflight must accept SQLite now: %v", err)
	}
	if !strings.Contains(csrc, "mfl_sqlite_open") {
		t.Fatal("emitted C should contain the sqlite glue")
	}
	// The glue must reach SQLite through its own header, not a POSIX shim.
	if !strings.Contains(csrc, "sqlite3.h") {
		t.Fatal("emitted C should include sqlite3.h so the bundled amalgamation satisfies it")
	}
}

// zlib is SUPPORTED on windows as of #517: the vendored deflate/inflate subset is
// compiled in, so there is no mingw libz for a user to find. As with SQLite, this
// checks the preflight only — that the .exe RUNS is verified by CI executing it on
// a windows-latest runner.
func TestWindowsAcceptsZlib(t *testing.T) {
	prog, err := ParseProgram([]string{normalize(`func main() {
    c := zlib_compress(bytes("hello hello"), 6)
    println(len(zlib_decompress(c)))
}`)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	csrc, _, err := CompileToCTarget(prog, false, targetWindows)
	if err != nil {
		t.Fatalf("windows preflight must accept zlib now: %v", err)
	}
	if !strings.Contains(csrc, "mfl_zlib_compress") {
		t.Fatal("emitted C should contain the zlib glue")
	}
}

// The vendored archive must contain exactly what the windows build compiles, and
// nothing that drags in the gz* file API. A silently truncated tarball would only
// show up as a link error inside a cross-compile.
func TestVendoredZlibSourcesAreComplete(t *testing.T) {
	dir, csrcs, err := unpackZlibSources()
	if err != nil {
		t.Fatalf("unpack: %v", err)
	}
	defer os.RemoveAll(dir)
	if len(csrcs) != 9 {
		t.Fatalf("expected 9 .c files, got %d: %v", len(csrcs), csrcs)
	}
	for _, want := range []string{"zlib.h", "zconf.h", "gzguts.h", "inffixed.h"} {
		if _, err := os.Stat(filepath.Join(dir, want)); err != nil {
			t.Fatalf("vendored zlib is missing %s: %v", want, err)
		}
	}
	for _, unwanted := range []string{"gzread.c", "gzwrite.c", "gzlib.c", "infback.c"} {
		if _, err := os.Stat(filepath.Join(dir, unwanted)); err == nil {
			t.Fatalf("%s should not be vendored — machin exposes no gz*/infback API", unwanted)
		}
	}
}

// regex is SUPPORTED on windows as of #517: mingw-w64 has no <regex.h>, so the
// build compiles the vendored TRE (vendor/tre) — a POSIX ERE drop-in whose
// tre/regex.h maps regcomp/regexec/regfree onto tre_*. Byte-oriented, matching
// the C-locale semantics the native build's system regexec already gives.
func TestWindowsAcceptsRegex(t *testing.T) {
	prog, err := ParseProgram([]string{normalize(`func main() {
    println(regex_match("a.c", "abc"))
    println(regex_find("xx123yy", "[0-9]+"))
    gs := regex_groups("key=val", "([a-z]+)=([a-z]+)")
    println(len(gs))
    println(regex_replace("a1b2", "[0-9]", "#"))
}`)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	csrc, _, err := CompileToCTarget(prog, false, targetWindows)
	if err != nil {
		t.Fatalf("windows target must accept regex now: %v", err)
	}
	if !strings.Contains(csrc, "mfl_regex_match") || !strings.Contains(csrc, "#include <regex.h>") {
		t.Fatal("emitted C should contain the regex runtime")
	}

	// End-to-end PE link — self-contained (TRE is vendored, no external libs),
	// gated only on a runnable zig like TestWindowsBuildsPE.
	if err := exec.Command(zigPath(), "version").Run(); err != nil {
		t.Skipf("zig not runnable (%v) — skipping windows regex PE build", err)
	}
	out := t.TempDir() + "/re.exe"
	if err := BuildWindows(prog, out, false); err != nil {
		t.Fatalf("BuildWindows (regex): %v", err)
	}
	b, _ := os.ReadFile(out)
	if len(b) < 2 || b[0] != 'M' || b[1] != 'Z' {
		t.Fatal("regex output is not a PE executable")
	}
}

// The vendored TRE archive must unpack to the layout the build expects:
// lib/*.c (minus the TRE_APPROX-only matcher), tre/*.h, the regex.h shim, and
// the hand-generated tre-config.h. A silently truncated tarball would only
// show up as a compile error deep inside a cross-compile.
func TestVendoredTRESources(t *testing.T) {
	dir, csrcs, err := unpackTRESources()
	if err != nil {
		t.Fatalf("unpack: %v", err)
	}
	defer os.RemoveAll(dir)
	if len(csrcs) != 12 {
		t.Fatalf("expected 12 .c files (approx matcher excluded), got %d: %v", len(csrcs), csrcs)
	}
	for _, want := range []string{
		"regex.h", "tre/tre.h", "tre/regex.h", "tre/tre-config.h",
		"lib/regcomp.c", "lib/regexec.c", "lib/tre-parse.c",
	} {
		if _, err := os.Stat(filepath.Join(dir, want)); err != nil {
			t.Fatalf("vendored TRE is missing %s: %v", want, err)
		}
	}
	for _, c := range csrcs {
		if strings.HasSuffix(c, "tre-match-approx.c") {
			t.Fatal("tre-match-approx.c must not be compiled (no TRE_APPROX)")
		}
	}
}

// unpackVendorTar's corrupt-input paths: a non-gzip blob fails at the gzip
// reader, and a gzip of non-tar bytes fails at the first tar header. The blob
// vars are package-level so a test can substitute them.
func TestUnpackVendorTarBadBlob(t *testing.T) {
	old := treSrcTarGz
	defer func() { treSrcTarGz = old }()

	treSrcTarGz = []byte("this is not gzip")
	if _, _, err := unpackTRESources(); err == nil {
		t.Fatal("expected a gzip error for a corrupt blob")
	}

	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	gw.Write([]byte("not a tar archive"))
	gw.Close()
	treSrcTarGz = buf.Bytes()
	if _, _, err := unpackTRESources(); err == nil {
		t.Fatal("expected a tar error for a gzip'd non-tar blob")
	}
}

// select is the CHANNEL select statement, not POSIX select(2) — it compiles to a
// poll over tryrecv with a 1ms sleep, and touches no fd_set, no <sys/select.h>.
// The preflight rejected it anyway; that was over-cautious, not a real blocker
// (#517). Whether the resulting .exe actually runs is verified by CI executing a
// goroutines+channels+select program on a windows-latest runner — the first time
// winpthreads is exercised there, since the sqlite and zlib gates are both
// single-threaded.
func TestWindowsAcceptsSelect(t *testing.T) {
	prog, err := ParseProgram([]string{
		normalize(`func worker(ch) { ch <- 42 }`),
		normalize(`func main() {
    a := make(chan int)
    b := make(chan int)
    go worker(a)
    got := 0
    select {
    case v := <-a:
        got = v
    case v := <-b:
        got = v
    }
    println(got)
}`)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	csrc, _, err := CompileToCTarget(prog, false, targetWindows)
	if err != nil {
		t.Fatalf("windows preflight must accept select now: %v", err)
	}
	// It must not USE the POSIX select machinery to do it. The <sys/select.h>
	// include is present but sits inside `#ifndef _WIN32`, so it is dead text on
	// this target — asserting on the raw include would be checking the wrong
	// thing. What matters is that no fd_set is ever manipulated.
	for _, posix := range []string{"FD_SET(", "fd_set ", "select("} {
		if strings.Contains(csrc, posix) {
			t.Fatalf("windows select emitted POSIX %q — it should be a channel poll only", posix)
		}
	}
	// And it really is a channel poll: the select lowers to tryrecv.
	if !strings.Contains(csrc, "tryrecv") {
		t.Fatal("expected the select to lower to a channel tryrecv poll")
	}
}

// A stdio/compute/goroutine/json program must pass the windows preflight, and
// the emitted C must NOT pull in the POSIX socket/tty runtime (which native
// always emits) — that's what lets it cross-compile without winsock/termios.
func TestWindowsCoreOmitsPosixRuntime(t *testing.T) {
	typ := `type P struct { name string  age int }`
	main := `func main() {
	xs := []P{}
	xs = append(xs, P{name: "x", age: 3})
	println(json(xs))
	ch := make(chan int)
	go send42(ch)
	println(str(<-ch))
}`
	send := `func send42(ch) { ch <- 42 }`

	prog, err := ParseProgram([]string{normalize(typ), normalize(send), normalize(main)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	winC, _, err := CompileToCTarget(prog, false, targetWindows)
	if err != nil {
		t.Fatalf("windows compile: %v", err)
	}
	// mfl_listen / mfl_raw_mode are net/tty-runtime symbols; native emits them
	// unconditionally, windows must not for a program that uses neither.
	for _, sym := range []string{"mfl_listen(", "mfl_raw_mode("} {
		if strings.Contains(winC, sym) {
			t.Fatalf("windows C should not contain the POSIX-runtime symbol %q", sym)
		}
	}
	// sanity: the same program on native DOES emit that runtime, proving the
	// difference is target-driven, not that the symbol simply moved.
	natC, _, err := CompileToCTarget(prog, false, targetNative)
	if err != nil {
		t.Fatalf("native compile: %v", err)
	}
	if !strings.Contains(natC, "mfl_listen(") {
		t.Fatal("native C unexpectedly lacks the socket runtime — test assumption broken")
	}
}

// #517 Phase N: TCP sockets (dial/listen/accept/read/write/close) are now
// supported on the windows target via winsock2, so a net program must pass the
// preflight and emit the winsock startup + the ws2_32 dependency marker.
func TestWindowsNetCompiles(t *testing.T) {
	// a client (dial) and a server (listen/accept) both exercise the socket runtime
	src := `func main() {
	fd := dial("example.com", 80)
	write(fd, "GET / HTTP/1.0\r\n\r\n")
	println(read(fd))
	close(fd)
	sfd := listen(8080)
	c := accept(sfd)
	println(peer_addr(c))
	close(c)
	close(sfd)
}`
	prog, err := ParseProgram([]string{normalize(src)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	winC, _, err := CompileToCTarget(prog, false, targetWindows)
	if err != nil {
		t.Fatalf("windows net compile should succeed (Phase N), got: %v", err)
	}
	// winsock is initialized (WSAStartup) and the socket runtime is present.
	if !strings.Contains(winC, "WSAStartup") {
		t.Fatal("windows net C should call WSAStartup (winsock init)")
	}
	if !strings.Contains(winC, "closesocket") {
		t.Fatal("windows net C should use closesocket, not close(), on sockets")
	}
	// end-to-end link to a PE (gated on a runnable zig — links ws2_32)
	if err := exec.Command(zigPath(), "version").Run(); err != nil {
		t.Skipf("zig not runnable (%v) — skipping windows net PE link", err)
	}
	out := t.TempDir() + "/net.exe"
	if err := BuildWindows(prog, out, false); err != nil {
		t.Fatalf("BuildWindows (net): %v", err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 2 || b[0] != 'M' || b[1] != 'Z' {
		t.Fatalf("net output is not a PE executable: first bytes %q", b[:min(8, len(b))])
	}
}

// #517 Phase TLS: HTTPS/TLS + the OpenSSL crypto builtins now compile for the
// windows target, linking a user-supplied mingw OpenSSL. The preflight no longer
// rejects them, the emitted C includes OpenSSL + the strcasestr shim, and
// BuildWindows demands MACHIN_WIN_OPENSSL (a clear error, not a cryptic link fail).
func TestWindowsTLSCompiles(t *testing.T) {
	src := `func main() {
	code, body, err := http_get("https://example.com")
	println(str(code) + " " + str(len(body)) + err)
}`
	prog, err := ParseProgram([]string{normalize(src)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// preflight lifted: TLS compiles to C for windows
	winC, _, err := CompileToCTarget(prog, false, targetWindows)
	if err != nil {
		t.Fatalf("windows TLS compile should succeed (Phase TLS), got: %v", err)
	}
	if !strings.Contains(winC, "openssl/ssl.h") {
		t.Fatal("windows TLS C should include OpenSSL")
	}
	if !strings.Contains(winC, "mfl_strcasestr") {
		t.Fatal("windows TLS C should define the mingw strcasestr shim")
	}

	// BuildWindows must demand a user-supplied OpenSSL with a clear message.
	t.Setenv("MACHIN_WIN_OPENSSL", "")
	err = BuildWindows(prog, t.TempDir()+"/a.exe", false)
	if err == nil || !strings.Contains(err.Error(), "MACHIN_WIN_OPENSSL") {
		t.Fatalf("expected a MACHIN_WIN_OPENSSL requirement error, got: %v", err)
	}

	// End-to-end link, gated on BOTH a runnable zig and a mingw OpenSSL being
	// present (CI has neither → skips); proves the winsock+OpenSSL link is real.
	sslDir := os.Getenv("MACHIN_WIN_OPENSSL_TEST")
	if sslDir == "" {
		t.Skip("set MACHIN_WIN_OPENSSL_TEST to a mingw OpenSSL dir to link-test windows TLS")
	}
	if err := exec.Command(zigPath(), "version").Run(); err != nil {
		t.Skipf("zig not runnable: %v", err)
	}
	t.Setenv("MACHIN_WIN_OPENSSL", sslDir)
	out := t.TempDir() + "/https.exe"
	if err := BuildWindows(prog, out, false); err != nil {
		t.Fatalf("BuildWindows (TLS): %v", err)
	}
	b, _ := os.ReadFile(out)
	if len(b) < 2 || b[0] != 'M' || b[1] != 'Z' {
		t.Fatal("TLS output is not a PE executable")
	}
}

// A program that uses only wss_* or https_* (no socket builtin) still needs the
// socket runtime the TLS code calls into (#847).
func TestWindowsTLSOnlyPullsSocketRuntime(t *testing.T) {
	for name, src := range map[string]string{
		"wss": `func main() {
	ws := wss_open("wss://example.com", []string{})
	wss_close(ws)
}`,
		"https": `func main() {
	code, body, err := http_get("https://example.com")
	println(str(code) + body + err)
}`,
	} {
		prog, err := ParseProgram([]string{normalize(src)})
		if err != nil {
			t.Fatalf("%s: parse: %v", name, err)
		}
		winC, _, err := CompileToCTarget(prog, false, targetWindows)
		if err != nil {
			t.Fatalf("%s: compile: %v", name, err)
		}
		if !strings.Contains(winC, "static mfl_conn_tls_io mfl_conn_tls;") {
			t.Fatalf("%s: windows C lacks the socket runtime", name)
		}

		sslDir := os.Getenv("MACHIN_WIN_OPENSSL_TEST")
		if sslDir == "" || exec.Command(zigPath(), "version").Run() != nil {
			continue // link check needs zig and a mingw OpenSSL
		}
		t.Setenv("MACHIN_WIN_OPENSSL", sslDir)
		if err := BuildWindows(prog, t.TempDir()+"/a.exe", false); err != nil {
			t.Fatalf("%s: BuildWindows: %v", name, err)
		}
	}
}

// windowsLinkLibs picks the -L/-l tail for a windows build. -lssl only when
// TLS is used (crypto/XEdDSA need libcrypto alone); XEdDSA additionally needs
// libsodium's -L/-l; system libs follow whichever subsystems are present.
func TestWindowsLinkLibs(t *testing.T) {
	cases := []struct {
		name                   string
		tls, ossl, sodium, net bool
		want                   []string
	}{
		{"none", false, false, false, false, nil},
		{"net only", false, false, false, true, []string{"-lws2_32"}},
		{"tls", true, true, false, false,
			[]string{"-L/ssl/lib", "-lssl", "-lcrypto", "-lws2_32", "-lcrypt32", "-lbcrypt", "-ladvapi32"}},
		{"crypto no tls", false, true, false, false,
			[]string{"-L/ssl/lib", "-lcrypto", "-lws2_32", "-lcrypt32", "-lbcrypt", "-ladvapi32"}},
		{"xeddsa", false, true, true, false,
			[]string{"-L/ssl/lib", "-lcrypto", "-L/sodium/lib", "-lsodium", "-lws2_32", "-lcrypt32", "-lbcrypt", "-ladvapi32"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := windowsLinkLibs(c.tls, c.ossl, c.sodium, c.net, "/ssl", "/sodium")
			if strings.Join(got, " ") != strings.Join(c.want, " ") {
				t.Fatalf("windowsLinkLibs = %v, want %v", got, c.want)
			}
		})
	}
}

// #517 XEdDSA: xeddsa_sign/verify cross-compile for Windows, linking a
// user-supplied mingw libsodium (the runtime declares the symbols itself, so
// only libsodium.a is needed — no headers). The preflight no longer rejects
// them, the emitted C contains the XEdDSA runtime, and BuildWindows demands
// both MACHIN_WIN_OPENSSL (XEdDSA uses OpenSSL SHA-512) and MACHIN_WIN_SODIUM.
func TestWindowsXEdDSACompiles(t *testing.T) {
	src := `func main() {
	priv := bytes("01234567890123456789012345678901")
	pub := bytes("01234567890123456789012345678901")
	msg := bytes("hello")
	rnd := bytes("0123456789012345678901234567890123456789012345678901234567890123")
	sig := xeddsa_sign(priv, msg, rnd)
	ok := xeddsa_verify(pub, msg, sig)
	println(ok)
}`
	prog, err := ParseProgram([]string{normalize(src)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	winC, _, err := CompileToCTarget(prog, false, targetWindows)
	if err != nil {
		t.Fatalf("windows XEdDSA compile should succeed, got: %v", err)
	}
	for _, sym := range []string{"mfl_xeddsa_sign", "mfl_xeddsa_verify", "mflx_mont_to_ed"} {
		if !strings.Contains(winC, sym) {
			t.Fatalf("windows XEdDSA C should contain %q", sym)
		}
	}
	if !strings.Contains(winC, "openssl/evp.h") {
		t.Fatal("windows XEdDSA C should include OpenSSL")
	}

	// BuildWindows must demand MACHIN_WIN_OPENSSL first (XEdDSA needs OpenSSL).
	t.Setenv("MACHIN_WIN_OPENSSL", "")
	t.Setenv("MACHIN_WIN_SODIUM", "")
	err = BuildWindows(prog, t.TempDir()+"/xeddsa.exe", false)
	if err == nil || !strings.Contains(err.Error(), "MACHIN_WIN_OPENSSL") {
		t.Fatalf("expected a MACHIN_WIN_OPENSSL requirement error, got: %v", err)
	}

	// With OpenSSL set, it must demand MACHIN_WIN_SODIUM for libsodium.
	t.Setenv("MACHIN_WIN_OPENSSL", "/tmp/fake-openssl")
	err = BuildWindows(prog, t.TempDir()+"/xeddsa.exe", false)
	if err == nil || !strings.Contains(err.Error(), "MACHIN_WIN_SODIUM") {
		t.Fatalf("expected a MACHIN_WIN_SODIUM requirement error, got: %v", err)
	}

	// End-to-end link, gated on runnable zig + mingw OpenSSL + libsodium.
	sslDir := os.Getenv("MACHIN_WIN_OPENSSL_TEST")
	sodiumDir := os.Getenv("MACHIN_WIN_SODIUM_TEST")
	if sslDir == "" || sodiumDir == "" {
		t.Skip("set MACHIN_WIN_OPENSSL_TEST and MACHIN_WIN_SODIUM_TEST to a mingw OpenSSL and libsodium dir to link-test windows XEdDSA")
	}
	if err := exec.Command(zigPath(), "version").Run(); err != nil {
		t.Skipf("zig not runnable: %v", err)
	}
	t.Setenv("MACHIN_WIN_OPENSSL", sslDir)
	t.Setenv("MACHIN_WIN_SODIUM", sodiumDir)
	out := t.TempDir() + "/xeddsa.exe"
	if err := BuildWindows(prog, out, false); err != nil {
		t.Fatalf("BuildWindows (XEdDSA): %v", err)
	}
	b, _ := os.ReadFile(out)
	if len(b) < 2 || b[0] != 'M' || b[1] != 'Z' {
		t.Fatal("XEdDSA output is not a PE executable")
	}
}

// End-to-end: cross-compile a real program to a Windows PE. Gated on a working
// zig (the snap wrapper is often broken; set $ZIG to the real binary), so CI
// without a windows-capable zig skips rather than fails.
func TestWindowsBuildsPE(t *testing.T) {
	if err := exec.Command(zigPath(), "version").Run(); err != nil {
		t.Skipf("zig not runnable (%v) — skipping windows PE build", err)
	}
	prog, err := ParseProgram([]string{normalize(`func main() {
	i := 0
	total := 0
	while i < 100 { arena { s := "row-" + str(i)  total = total + len(s) }  i = i + 1 }
	println("total=" + str(total))
	arena_reset()
}`)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out := t.TempDir() + "/a.exe"
	if err := BuildWindows(prog, out, false); err != nil {
		t.Fatalf("BuildWindows: %v", err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 2 || b[0] != 'M' || b[1] != 'Z' {
		t.Fatalf("output is not a PE executable (missing MZ header): first bytes %q", b[:min(8, len(b))])
	}
}

// Terminal raw mode is SUPPORTED on windows as of #517: termios has no Windows
// equivalent, so raw_mode maps onto SetConsoleMode (clearing the two flags that
// cook input) and read_key onto _kbhit/_getch, falling back to a peek so a
// redirected stdin can never block.
//
// The preflight must let it through, and — this is the part worth pinning — both
// targets must agree OFF a tty, which is the only shape CI can actually run. On
// a pipe, tcgetattr and GetConsoleMode both fail, so raw_mode is -1 on both, and
// read_key still returns immediately with either "" or the byte that is waiting.
// TestTTYOffATtyContract below fixes that contract on POSIX; the windows-run CI
// job asserts the identical output from the .exe.
func TestWindowsAcceptsTTY(t *testing.T) {
	prog, err := ParseProgram([]string{normalize(`func main() { r := raw_mode(1)  println(str(r) + read_key())  raw_mode(0) }`)})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	c, _, err := CompileToCTarget(prog, false, targetWindows)
	if err != nil {
		t.Fatalf("windows target must accept raw_mode/read_key: %v", err)
	}
	// The console path, not the termios one.
	for _, want := range []string{"SetConsoleMode", "GetConsoleMode", "_kbhit", "PeekNamedPipe", "#include <conio.h>"} {
		if !strings.Contains(c, want) {
			t.Fatalf("emitted C is missing %q", want)
		}
	}
	if strings.Contains(c, "tcsetattr(STDIN_FILENO") && !strings.Contains(c, "#ifdef _WIN32") {
		t.Fatal("the termios path must be behind a _WIN32 guard")
	}
}

// #810: the windows target honours extern-block cflags/link and the
// --cflags/--ldflags flags — they reach the `zig cc` command line in the same
// positions the native build gives them. Each input is load-bearing here: the
// extern cflags' -I finds vt.h, --cflags' -I finds the vt2.h it includes,
// extern link emits -lvt, and --ldflags' -L finds libvt.a. Before the fix the
// extern cflags were silently dropped ('vt.h' file not found) and
// --cflags/--ldflags were rejected outright.
func TestWindowsHonoursLinkFlags(t *testing.T) {
	if err := exec.Command(zigPath(), "version").Run(); err != nil {
		t.Skipf("zig not runnable (%v) — skipping windows FFI link-flag build", err)
	}
	dir := t.TempDir()
	inc2 := filepath.Join(dir, "inc2")
	if err := os.Mkdir(inc2, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(path, body string) {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// vt.h is found via the extern block's cflags -I<dir>; the <vt2.h> it
	// pulls in is found only via --cflags -I<dir>/inc2.
	write(filepath.Join(dir, "vt.h"), "#include <vt2.h>\n")
	write(filepath.Join(inc2, "vt2.h"), "int vt_val(void);\n")
	c := filepath.Join(dir, "vt.c")
	write(c, "#include \"vt.h\"\nint vt_val(void){return 42;}\n")
	obj := filepath.Join(dir, "vt.o")
	// zig ar, not the host ar: BSD ar's __.SYMDEF index is one lld-link's COFF
	// reader can misresolve (the archive then looks empty — "undefined symbol"
	// with no other diagnostic), which is what the macOS shard hit (#852).
	// llvm-ar's GNU-format index is read identically on every host.
	for _, cmd := range []*exec.Cmd{
		exec.Command(zigPath(), "cc", "-target", "x86_64-windows-gnu", "-I"+inc2, "-c", c, "-o", obj),
		exec.Command(zigPath(), "ar", "rcs", filepath.Join(dir, "libvt.a"), obj),
	} {
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("cannot build the windows fixture archive: %v %s", err, out)
		}
	}
	src := filepath.Join(dir, "app.src")
	write(src, "extern \"vt\" {\n header \"vt.h\"\n cflags \"-I"+dir+"\"\n link \"vt\"\n fn vt_val() int\n}\nfunc main() { println(vt_val()) }\n")
	_, text, err := composeSources([]string{src})
	if err != nil {
		t.Fatal(err)
	}
	mfl := filepath.Join(dir, "app.mfl")
	write(mfl, text)
	exe := filepath.Join(dir, "app.exe")
	if err := cmdBuild([]string{mfl, "--target", "windows", "-o", exe,
		"--cflags", "-I" + inc2, "--ldflags", "-L" + dir}); err != nil {
		t.Fatalf("windows build with extern cflags/link + --cflags/--ldflags: %v", err)
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 2 || b[0] != 'M' || b[1] != 'Z' {
		t.Fatal("output is not a PE executable")
	}
	// --static-link stays native-only: its archive probe asks the host cc,
	// which knows nothing of the windows-gnu library dirs.
	if err := cmdBuild([]string{mfl, "--target", "windows", "-o", exe, "--static-link", "vt"}); err == nil || !strings.Contains(err.Error(), "static-link") {
		t.Fatalf("expected a --static-link rejection, got: %v", err)
	}
}

// The cross-target contract, pinned on POSIX. CI asserts byte-identical output
// from the windows .exe for the same two stdin shapes.
func TestTTYOffATtyContract(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles and runs a binary")
	}
	bin := filepath.Join(t.TempDir(), "tty")
	src := `func main() {
	r := raw_mode(1)
	println("raw_mode=" + str(r))
	k := read_key()
	println("key=[" + k + "]")
	raw_mode(0)
	println("restored")
}`
	if err := BuildBinary(&Program{Funcs: parseFuncs(t, src)}, bin, false); err != nil {
		t.Fatalf("compile: %v", err)
	}
	for _, c := range []struct{ name, stdin, want string }{
		{"empty stdin", "", "raw_mode=-1\nkey=[]\nrestored\n"},
		{"a byte waiting", "Z", "raw_mode=-1\nkey=[Z]\nrestored\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command(bin)
			cmd.Stdin = strings.NewReader(c.stdin)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("run: %v\n%s", err, out)
			}
			if string(out) != c.want {
				t.Fatalf("off a tty, got %q, want %q", out, c.want)
			}
		})
	}
}
