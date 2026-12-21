package main

import (
	"bytes"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// listen() reports a bind failure by returning -1, so the guard every MFL server
// is written with actually runs.
//
// It used to call exit(1), which made `if srv < 0 { ... }` dead code in every
// server ever written against the documented `(int) -> int` signature — the one
// case the guard existed for was the one case it could not catch (#643).
func TestListenReturnsMinusOneOnBindFailure(t *testing.T) {
	// hold the port for real, and keep holding it while the MFL program runs
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Skipf("no loopback available: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	out, err := RunCaptured(progFromSrc(t, fmt.Sprintf(`
func main() {
    srv := listen(%d)
    if srv < 0 { println("guard works")  return }
    println("bound the taken port: " + str(srv))
}`, port)))
	if err != nil {
		t.Fatalf("a taken port must not kill the process: %v", err)
	}
	if !strings.Contains(out, "guard works") {
		t.Fatalf("the `if srv < 0` guard should have run; got:\n%s", out)
	}
}

// The happy path still hands back a usable fd — the fix must not turn every
// successful listen into a failure.
func TestListenStillSucceedsOnAFreePort(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, fmt.Sprintf(`
func main() {
    srv := listen(%d)
    if srv < 0 { println("unexpectedly failed")  return }
    close(srv)
    println("bound")
}`, freeLoopbackPort(t))))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "bound") {
		t.Fatalf("a free port should bind; got:\n%s", out)
	}
}

// An unguarded caller must not spin. `for { accept(server) }` with server == -1
// is an unrecoverable mistake, not a transient accept error: it says so and
// stops, rather than pegging a core forever.
func TestAcceptOnNegativeFdReportsInsteadOfSpinning(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    conn := accept(0 - 1)
    println("returned " + str(conn))
}`))
	if err == nil {
		t.Fatalf("accept(-1) should not succeed; output:\n%s", out)
	}
	// RunCaptured folds the child's stderr into the error (#642), which is the
	// only place this message can appear.
	if !strings.Contains(err.Error(), "not a listening socket") {
		t.Fatalf("the error should name the cause; got: %v\noutput:\n%s", err, out)
	}
}

// listen_on_err hands back the failure reason and prints nothing to stderr (#807).
func TestListenOnErrReturnsReason(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback available: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	out, err := RunCaptured(progFromSrc(t, fmt.Sprintf(`
func main() {
    fd, why := listen_on_err("127.0.0.1", %d)
    println(fd)
    println(why)
    fd2, why2 := listen_on_err("127.0.0.1", 0)
    if fd2 >= 0 { println("ok:" + why2)  close(fd2) }
}`, port)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "-1\n") || !strings.Contains(strings.ToLower(out), "in use") || !strings.Contains(out, "ok:\n") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}

// The point of listen_on_err (#807) is that a failed bind prints NOTHING to
// stderr, unlike listen_on, which still writes its perror line. Pin both sides
// so the silent variant cannot regress into the noisy one.
func TestListenOnErrIsSilentOnStderr(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback available: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	stderrOf := func(body string) string {
		bin := filepath.Join(t.TempDir(), "prog")
		if err := BuildBinary(progFromSrc(t, "func main() {\n"+body+"\n}"), bin, false); err != nil {
			t.Fatal(err)
		}
		var se bytes.Buffer
		cmd := exec.Command(bin)
		cmd.Stderr = &se
		if err := cmd.Run(); err != nil {
			t.Fatalf("run: %v\n%s", err, se.String())
		}
		return se.String()
	}
	if got := stderrOf(fmt.Sprintf(`_, why := listen_on_err("127.0.0.1", %d)
    println(why)`, port)); got != "" {
		t.Fatalf("listen_on_err wrote to stderr: %q", got)
	}
	if got := stderrOf(fmt.Sprintf(`println(listen_on("127.0.0.1", %d))`, port)); got == "" {
		t.Fatalf("listen_on is documented to print a perror line on failure")
	}
}

// A host that cannot be resolved also fails with -1 and a non-empty reason,
// not just an address-in-use bind failure (#807).
func TestListenOnErrReportsUnresolvableHost(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    fd, why := listen_on_err("no-such-host.invalid", 0)
    println(fd)
    if len(why) > 0 { println("reason") }
}`))
	if err != nil {
		t.Fatal(err)
	}
	if out != "-1\nreason\n" {
		t.Fatalf("unexpected output:\n%q", out)
	}
}

// The guide tells callers of listen(port) to use listen_on_err("", port) when
// they want the failure reason (#807). The empty host means every interface, so
// it must collide with a wildcard holder exactly as listen(port) would.
func TestListenOnErrEmptyHostMatchesListen(t *testing.T) {
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Skipf("no loopback available: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	out, err := RunCaptured(progFromSrc(t, fmt.Sprintf(`
func main() {
    fd, why := listen_on_err("", %d)
    println(fd)
    println(why)
}`, port)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "-1\n") || !strings.Contains(strings.ToLower(out), "in use") {
		t.Fatalf("empty host should report the taken port; got:\n%s", out)
	}
}

// On success listen_on_err hands back a usable fd and an empty reason.
func TestListenOnErrSucceedsWithEmptyReason(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, fmt.Sprintf(`
func main() {
    fd, why := listen_on_err("127.0.0.1", %d)
    if fd < 0 { println("failed: " + why)  return }
    close(fd)
    println("bound [" + why + "]")
}`, freeLoopbackPort(t))))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "bound []") {
		t.Fatalf("a free port should bind with an empty reason; got:\n%s", out)
	}
}

// A taken port reports a reason, and once the holder closes, the same call
// binds again with an empty reason: no stale failure text leaks across calls.
func TestListenOnErrRetryAfterRelease(t *testing.T) {
	port := freeLoopbackPort(t)
	out, err := RunCaptured(progFromSrc(t, fmt.Sprintf(`
func main() {
    a, wa := listen_on_err("127.0.0.1", %[1]d)
    b, wb := listen_on_err("127.0.0.1", %[1]d)
    if b >= 0 || len(wb) == 0 { println("second bind should fail with a reason")  return }
    close(a)
    c, wc := listen_on_err("127.0.0.1", %[1]d)
    if c < 0 { println("retry failed: " + wc)  return }
    close(c)
    println("ok [" + wa + "][" + wc + "]")
}`, port)))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "ok [][]") {
		t.Fatalf("retry after release should bind with an empty reason; got:\n%s", out)
	}
}

// The guide is where an agent learns that listen/listen_on print a perror line
// and that listen_on_err is the silent variant (#807). Pin that all three
// entries point at each other so the discoverability does not rot.
func TestGuideListenEntriesPointAtListenOnErr(t *testing.T) {
	by := map[string]guideBuiltin{}
	for _, b := range machinGuide().Builtins {
		by[b.Name] = b
	}
	for _, name := range []string{"listen", "listen_on"} {
		b, ok := by[name]
		if !ok {
			t.Fatalf("guide has no %s entry", name)
		}
		if !strings.Contains(b.Summary, "listen_on_err") || !strings.Contains(b.Summary, "perror") {
			t.Errorf("%s summary must mention the perror line and listen_on_err: %q", name, b.Summary)
		}
	}
	e, ok := by["listen_on_err"]
	if !ok {
		t.Fatal("guide has no listen_on_err entry")
	}
	if e.Sig != "(string, int) -> (int, string)" || !strings.Contains(e.Summary, "MULTI-ASSIGN ONLY") {
		t.Errorf("listen_on_err entry drifted: %q / %q", e.Sig, e.Summary)
	}
}

// A port that cannot be bound (negative) must fail with -1 and a non-empty
// reason rather than wrapping to some other port or crashing (#807).
func TestListenOnErrRejectsNegativePort(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    fd, why := listen_on_err("127.0.0.1", -1)
    if fd >= 0 { close(fd)  println("bound unexpectedly")  return }
    if len(why) == 0 { println("empty reason")  return }
    println("rejected")
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "rejected") {
		t.Fatalf("negative port should fail with a reason; got:\n%s", out)
	}
}

// listen_err is the same quiet (fd, err) shape for the INADDR_ANY bind that
// listen(port) hardcodes (#807): the reason comes back as a value, nothing
// reaches stderr.
func TestListenErrReturnsReason(t *testing.T) {
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Skipf("no loopback available: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	out, err := RunCaptured(progFromSrc(t, fmt.Sprintf(`
func main() {
    fd, why := listen_err(%d)
    println(fd)
    println(why)
    fd2, why2 := listen_err(0)
    if fd2 >= 0 { println("ok:" + why2)  close(fd2) }
}`, port)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "-1\n") || !strings.Contains(strings.ToLower(out), "in use") || !strings.Contains(out, "ok:\n") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}

// listen_err returns two values, so a single-value position must be rejected
// with the same guidance the other multi-return builtins give.
func TestListenErrIsMultiAssignOnly(t *testing.T) {
	fn, _ := ParseFunc(normalize(`func main() { srv := listen_err(8080)  println(str(srv)) }`))
	if _, err := Check(&Program{Funcs: []*FuncDecl{fn}}); err == nil {
		t.Fatal("listen_err in single-value position should be rejected")
	} else if !strings.Contains(err.Error(), "listen_err returns 2 values") {
		t.Fatalf("the error should name the fix; got: %v", err)
	}
}
