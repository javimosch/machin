package main

import (
	"fmt"
	"net"
	"runtime"
	"testing"
)

// #823: listen_on/accept/dial (and the other fd-returning builtins) must hand
// out close-on-exec fds, like Go's net/os defaults — a system()/exec() child
// must not inherit a listening socket. A jailed child once kept the port bound
// after its parent died, and the restarted parent hit EADDRINUSE.
//
// The check asks the kernel: fcntl(fd, F_GETFD) & FD_CLOEXEC (both are 1 on
// every POSIX). F_GETFD/FD_CLOEXEC are POSIX constants, not Linux-only.
func TestSocketFdsAreCloseOnExec(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fcntl is POSIX-only; winsock handles are non-inheritable already")
	}
	// Pick a free port and hand it to the program. The window between Close()
	// and the program's bind is microscopic — the same exposure every
	// fixed-port test in this suite already takes.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	prog, err := ParseProgram([]string{
		`extern "c" { header "fcntl.h" fn fcntl(i32, i32, i32) i32 }`,
		`func cloexec(fd) { if (fd < 0) { return -1 } return fcntl(fd, 1, 0) & 1 }`,
		fmt.Sprintf(`func main() {
			lo := listen_on("127.0.0.1", %d)
			if (lo < 0) { println("nobind"); return }
			l := listen(%d)
			u := udp_socket(0)
			c := dial("127.0.0.1", %d)
			a := accept(lo)
			println(str(cloexec(lo)))
			println(str(cloexec(l)))
			println(str(cloexec(u)))
			println(str(cloexec(c)))
			println(str(cloexec(a)))
			close(lo) close(l) close(u) close(c) close(a)
		}`, port, 0, port),
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if want := "1\n1\n1\n1\n1\n"; out != want {
		t.Fatalf("FD_CLOEXEC flags: got %q, want %q", out, want)
	}
}
