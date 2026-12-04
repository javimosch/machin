//go:build linux

package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// sockPeer is a loopback server whose behaviour per connection is chosen by the
// first byte the client sends.
func sockPeer(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold); ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c *net.TCPConn) {
				defer c.Close()
				c.SetDeadline(time.Now().Add(20 * time.Second))
				cmd := make([]byte, 1)
				if _, err := io.ReadFull(c, cmd); err != nil {
					return
				}
				switch cmd[0] {
				case 'c': // send, then close in order
					c.Write([]byte("a\x00c"))
				case 'r': // send, then reset
					c.Write([]byte("abc"))
					time.Sleep(200 * time.Millisecond)
					c.SetLinger(0)
				case 's': // silent
					<-hold
				case 'd': // answer late
					time.Sleep(300 * time.Millisecond)
					c.Write([]byte("late"))
				case 'h': // answer only once the client has half-closed
					req, err := io.ReadAll(c)
					if err == nil {
						c.Write(append([]byte("got "), req...))
					}
				}
			}(conn.(*net.TCPConn))
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func wantLines(t *testing.T, out string, want ...string) {
	t.Helper()
	got := strings.Split(strings.TrimSpace(out), "\n")
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("output:\n%s\nwant:\n%s", out, strings.Join(want, "\n"))
	}
}

const sockDrain = `func drain(fd) (s) {
    why := ""
    n := 0
    for why == "" {
        data, e := sock_read(fd)
        if e != "" && len(data) != 0 { println("data with an error") }
        n = n + len(data)
        why = e
    }
    s = str(n) + " " + why
}`

// A normal close, a reset and a timeout must be told apart: read_bytes returns
// empty for all three. The first payload holds a NUL byte.
func TestSockReadTellsEOFResetTimeout(t *testing.T) {
	port := sockPeer(t)
	main := fmt.Sprintf(`func main() {
    for _, what := range []string{"c", "r", "s"} {
        fd := dial("127.0.0.1", %d)
        _ := socket_timeout(fd, 700)
        _ := write(fd, what)
        println(what + " " + drain(fd))
        close(fd)
    }
    data, e := sock_read(-1)
    println(str(len(data)) + " " + e)
}`, port)
	wantLines(t, runNative(t, sockDrain, main), "c 3 eof", "r 3 reset", "s 0 timeout", "0 error")
}

// Shutting down reading wakes a read blocked in another goroutine. No
// socket_timeout is set, so nothing else can end the read.
func TestSockShutdownWakesBlockedRead(t *testing.T) {
	port := sockPeer(t)
	reader := `func reader(fd, done) {
    data, e := sock_read(fd)
    done <- str(len(data)) + " " + e
}`
	wake := `func wake(port, how) {
    fd := dial("127.0.0.1", port)
    _ := write(fd, "s")
    done := make(chan string)
    go reader(fd, done)
    sleep(200)
    select {
    case early := <-done:
        println("returned early: " + early)
    default:
        println("blocked")
    }
    println("shutdown " + str(sock_shutdown(fd, how)))
    i := 0
    got := "did not wake"
    while i < 100 && got == "did not wake" {
        select {
        case r := <-done:
            got = "woke: " + r
        default:
            sleep(20)
            i = i + 1
        }
    }
    println(how + " " + got)
}`
	main := fmt.Sprintf(`func main() { wake(%d, "read")  wake(%d, "both") }`, port, port)
	wantLines(t, runNative(t, reader, wake, main),
		"blocked", "shutdown 0", "read woke: 0 eof", "blocked", "shutdown 0", "both woke: 0 eof")
}

// shutdown(write) gives the peer end of stream while this side still reads, and a
// bad `how` is an error that shuts nothing down.
func TestSockShutdownWriteKeepsReading(t *testing.T) {
	port := sockPeer(t)
	main := fmt.Sprintf(`func main() {
    fd := dial("127.0.0.1", %d)
    _ := socket_timeout(fd, 3000)
    _ := write(fd, "h")
    println("bad " + str(sock_shutdown(fd, "writes")) + " " + str(sock_shutdown(fd, "")))
    println("still open " + str(write(fd, "ping")))
    println("shut " + str(sock_shutdown(fd, "write")))
    println("write after " + str(write(fd, "x")))
    data, e := sock_read(fd)
    println(bytes_str(data) + " [" + e + "]")
    println(drain(fd))
    close(fd)
    println("closed fd " + str(sock_shutdown(fd, "both")))
}`, port)
	wantLines(t, runNative(t, sockDrain, main),
		"bad -1 -1", "still open 4", "shut 0", "write after -1", "got ping []", "0 eof", "closed fd -1")
}

func TestDialTimeoutResults(t *testing.T) {
	port := sockPeer(t)
	gone, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	refused := gone.Addr().(*net.TCPAddr).Port
	gone.Close()
	// The reply comes 300 ms late and no socket_timeout is set: an fd left
	// non-blocking would report "timeout" at once instead of waiting for it.
	main := fmt.Sprintf(`func try(host, port, ms) {
    fd, e := dial_timeout(host, port, ms)
    println(str(fd) + " " + e)
}
func main() {
    for _, ms := range []int{2000, 0} {
        fd, e := dial_timeout("127.0.0.1", %d, ms)
        println(str(fd >= 0) + " [" + e + "]")
        _ := write(fd, "d")
        data, why := sock_read(fd)
        println(bytes_str(data) + " [" + why + "]")
        close(fd)
    }
    try("127.0.0.1", %d, 2000)
    try("no-such-host.invalid", 80, 2000)
    try("127.0.0.1", 70000, 2000)
}`, port, refused)
	fns := strings.SplitN(main, "\nfunc main", 2)
	wantLines(t, runNative(t, fns[0], "func main"+fns[1]),
		"true []", "late []", "true []", "late []", "-1 refused", "-1 dns", "-1 error")
}

// A listener with backlog 0 that never accepts: once its queue is full Linux
// drops further SYNs, so a connect gets no answer, with no external network.
func TestDialTimeoutExpires(t *testing.T) {
	s, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	defer syscall.Close(s)
	if err := syscall.Bind(s, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if err := syscall.Listen(s, 0); err != nil {
		t.Fatalf("listen: %v", err)
	}
	sa, err := syscall.Getsockname(s)
	if err != nil {
		t.Fatalf("getsockname: %v", err)
	}
	port := sa.(*syscall.SockaddrInet4).Port
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	full := false
	for i := 0; i < 8 && !full; i++ {
		c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
		if err != nil {
			ne, ok := err.(net.Error)
			full = ok && ne.Timeout()
			if !full {
				break
			}
			continue
		}
		defer c.Close()
	}
	if !full {
		t.Skip("this kernel does not drop SYNs on a full accept queue")
	}
	main := fmt.Sprintf(`func main() {
    t := now_ms()
    fd, e := dial_timeout("127.0.0.1", %d, 400)
    d := now_ms() - t
    println(str(fd) + " " + e)
    println(str(d >= 350 && d < 1500))
}`, port)
	wantLines(t, runNative(t, main), "-1 timeout", "true")
}

// A recorded run replays from the trace alone: the results and reasons come back
// with no peer.
func TestSockBuiltinsRecordReplay(t *testing.T) {
	port := sockPeer(t)
	src := fmt.Sprintf(`func main() {
    fd, e := dial_timeout("127.0.0.1", %d, 2000)
    println(str(fd >= 0) + " [" + e + "]")
    _ := write(fd, "c")
    println(str(sock_shutdown(fd, "write")) + " " + str(sock_shutdown(fd, "no")))
    println(drain(fd))
    close(fd)
}`, port)
	var fns []*FuncDecl
	for _, f := range []string{sockDrain, src} {
		fn, err := ParseFunc(normalize(f))
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		fns = append(fns, fn)
	}
	dir := t.TempDir()
	bin, trace := filepath.Join(dir, "p"), filepath.Join(dir, "trace")
	if err := BuildBinary(&Program{Funcs: fns}, bin, false); err != nil {
		t.Fatalf("build: %v", err)
	}
	run := func(env string) string {
		cmd := exec.Command(bin)
		cmd.Env = append(os.Environ(), env)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("run %s: %v\n%s", env, err, out)
		}
		return string(out)
	}
	rec := run("MFL_RR_RECORD=" + trace)
	wantLines(t, rec, "true []", "0 -1", "3 eof")
	// replay reads everything from the trace
	b, err := os.ReadFile(trace)
	if err != nil || len(b) == 0 {
		t.Fatalf("trace: %v", err)
	}
	if rep := run("MFL_RR_REPLAY=" + trace); rep != rec {
		t.Fatalf("replay = %q, record = %q", rep, rec)
	}
}

// The windows and wasm targets emit the net runtime only on demand, so each
// multi-return socket builtin must ask for it on its own.
func TestSockMultiReturnEmitsNetRuntime(t *testing.T) {
	for src, want := range map[string]string{
		`func main() { f, e := dial_timeout("h", 1, 1)  println(f, e) }`: "static mfl_dial_timeout_result mfl_dial_timeout(",
		`func main() { d, e := sock_read(0)  println(len(d), e) }`:       "static mfl_sock_read_result mfl_sock_read(",
		`func main() { f, e := listen_err(0)  println(f, e) }`:           "static mfl_listen_result mfl_listen_err(",
		`func main() { f, e := listen_on_err("h", 1)  println(f, e) }`:   "static mfl_listen_result mfl_listen_on_err(",
	} {
		fn, err := ParseFunc(normalize(src))
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		c, _, err := CompileToCTarget(&Program{Funcs: []*FuncDecl{fn}}, false, targetWindows)
		if err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		if !strings.Contains(c, want) {
			t.Fatalf("%q: the windows C lacks %q", src, want)
		}
	}
}

// A zero-value string is not a direction, nor a host.
func TestSockZeroValueStrings(t *testing.T) {
	main := `func main() {
    s := make([]string, 1)
    println(sock_shutdown(0, s[0]))
    fd, e := dial_timeout(s[0], 80, 500)
    println(str(fd) + " " + e)
}`
	wantLines(t, runNative(t, main), "-1", "-1 dns")
}

func TestSockMultiAssignOnly(t *testing.T) {
	for src, want := range map[string]string{
		`func main() { x := sock_read(0)  println(len(x)) }`:             "sock_read returns 2 values",
		`func main() { x := dial_timeout("h", 1, 1)  println(x) }`:       "dial_timeout returns 2 values",
		`func main() { println(sock_shutdown(0, 1)) }`:                   "",
		`func main() { a, b, c := sock_read(0)  println(len(a), b, c) }`: "",
	} {
		fn, err := ParseFunc(normalize(src))
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		_, err = Check(&Program{Funcs: []*FuncDecl{fn}})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q: error = %v, want one containing %q", src, err, want)
		}
	}
}
