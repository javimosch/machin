package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"
	"time"
)

// resetPeer accepts connections and records how each one ended.
func resetPeer(t *testing.T) (int, <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ends := make(chan string, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(8 * time.Second))
				buf := make([]byte, 1)
				if _, err := io.ReadFull(c, buf); err != nil {
					ends <- "no first byte"
					return
				}
				for {
					_, err := c.Read(buf)
					if err == nil {
						continue
					}
					if errors.Is(err, io.EOF) && buf[0] == 'h' {
						// Half-closed by the client; the reset follows. Only the FIRST send
						// tells: after a mere close() it succeeds and a later one fails, while
						// after a reset it fails at once (Linux says EPIPE here).
						time.Sleep(2000 * time.Millisecond)
						if _, werr := c.Write([]byte("x")); werr == nil {
							ends <- "first send after half-close succeeded"
						} else if errors.Is(werr, syscall.EPIPE) || errors.Is(werr, syscall.ECONNRESET) {
							ends <- "reset after half-close"
						} else {
							ends <- "after half-close: " + werr.Error()
						}
						return
					}
					switch {
					case errors.Is(err, syscall.ECONNRESET):
						ends <- "reset"
					case errors.Is(err, io.EOF):
						ends <- "clean"
					default:
						ends <- err.Error()
					}
					return
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, ends
}

func wantEnd(t *testing.T, ends <-chan string, want string) {
	t.Helper()
	select {
	case got := <-ends:
		if got != want {
			t.Fatalf("peer saw %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("peer saw nothing, want %q", want)
	}
}

// The peer must see a reset although another goroutine is blocked reading the
// socket, and that read must wake without reporting a clean end. No
// socket_timeout is set, so nothing else can end it.
func TestSockResetWithBlockedReader(t *testing.T) {
	port, ends := resetPeer(t)
	reader := `func reader(fd, done) {
    data, e := sock_read(fd)
    done <- str(len(data)) + " " + e
}`
	main := fmt.Sprintf(`func main() {
    fd := dial("127.0.0.1", %d)
    _ := write(fd, "b")
    done := make(chan string)
    go reader(fd, done)
    sleep(200)
    println("reset " + str(sock_reset(fd)))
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
    println(got)
    println("again " + str(sock_reset(fd)))
    close(fd)
    sleep(300)
}`, port)
	wantLines(t, runNative(t, reader, main), "reset 0", "woke: 0 error", "again -1")
	wantEnd(t, ends, "reset")
}

// A connection already shut down for writing can still be reset.
func TestSockResetAfterHalfClose(t *testing.T) {
	port, ends := resetPeer(t)
	main := fmt.Sprintf(`func main() {
    fd := dial("127.0.0.1", %d)
    _ := write(fd, "h")
    sleep(100)
    println(str(sock_shutdown(fd, "write")))
    sleep(150)
    println(str(sock_reset(fd)))
    close(fd)
    sleep(3500)
}`, port)
	wantLines(t, runNative(t, main), "0", "0")
	wantEnd(t, ends, "reset after half-close")
}

// Only a connected TCP socket is reset: on a UDP or listening socket the same
// system call would silently change what the socket is.
func TestSockResetRefusesOtherSockets(t *testing.T) {
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()
	main := fmt.Sprintf(`func main() {
    println(str(sock_reset(-1)) + " " + str(sock_reset(0)) + " " + str(sock_reset(4294967299)))
    u := udp_socket(0)
    println(str(sock_reset(u)))
    l := listen_on("127.0.0.1", %d)
    println(str(l >= 0) + " " + str(sock_reset(l)))
    c := dial("127.0.0.1", %d)
    println(str(c >= 0))
    a := accept(l)
    println(str(a >= 0))
    close(c)
    close(a)
    close(l)
    close(u)
}`, port, port)
	wantLines(t, runNative(t, main), "-1 -1 -1", "-1", "true -1", "true", "true")
}
