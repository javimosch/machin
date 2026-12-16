package main

// #844: a wss handle is one SSL*, and OpenSSL does not allow it inside two
// threads at once. These tests drive a REAL TLS WebSocket echo server with an
// MFL client that sends from one goroutine while another blocks in wss_recv —
// the full-duplex shape realtime clients need — plus a wss_close racing a
// parked wss_recv.

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// wssReadFrame reads one server-side frame: client frames are masked, so the
// mask key is stripped here. Returns the opcode and payload.
func wssReadFrame(c net.Conn) (byte, []byte, error) {
	h := make([]byte, 2)
	if _, err := io.ReadFull(c, h); err != nil {
		return 0, nil, err
	}
	op := h[0] & 0x0f
	n := uint64(h[1] & 0x7f)
	if n == 126 {
		e := make([]byte, 2)
		if _, err := io.ReadFull(c, e); err != nil {
			return 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(e))
	} else if n == 127 {
		e := make([]byte, 8)
		if _, err := io.ReadFull(c, e); err != nil {
			return 0, nil, err
		}
		n = binary.BigEndian.Uint64(e)
	}
	var mask [4]byte
	if h[1]&0x80 != 0 {
		if _, err := io.ReadFull(c, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	pl := make([]byte, n)
	if _, err := io.ReadFull(c, pl); err != nil {
		return 0, nil, err
	}
	for i := range pl {
		pl[i] ^= mask[i%4]
	}
	return op, pl, nil
}

// wssWriteFrame writes one unmasked server->client frame.
func wssWriteFrame(c net.Conn, op byte, pl []byte) error {
	h := []byte{0x80 | op}
	switch n := len(pl); {
	case n < 126:
		h = append(h, byte(n))
	case n < 65536:
		h = append(h, 126, byte(n>>8), byte(n))
	default:
		h = append(h, 127, 0, 0, 0, 0, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
	if _, err := c.Write(append(h, pl...)); err != nil {
		return err
	}
	return nil
}

// wssEchoServer accepts ONE TLS connection, answers the upgrade, then echoes
// every text/binary frame back until the client closes. done is closed when
// the handler returns.
func wssEchoServer(t *testing.T, ln net.Listener, done chan<- struct{}) {
	t.Helper()
	conn, err := ln.Accept()
	if err != nil {
		close(done)
		return
	}
	defer conn.Close()
	defer close(done)
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	// read the upgrade head one byte at a time so no frame byte is swallowed
	var head []byte
	for {
		b := make([]byte, 1)
		if _, err := io.ReadFull(conn, b); err != nil {
			return
		}
		head = append(head, b[0])
		if len(head) >= 4 && string(head[len(head)-4:]) == "\r\n\r\n" {
			break
		}
		if len(head) > 8192 {
			return
		}
	}
	if _, err := conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")); err != nil {
		return
	}
	for {
		op, pl, err := wssReadFrame(conn)
		if err != nil {
			return
		}
		switch op {
		case 0x8:
			return
		case 0x9:
			wssWriteFrame(conn, 0xA, pl)
		case 0x1, 0x2:
			if err := wssWriteFrame(conn, op, pl); err != nil {
				return
			}
		}
	}
}

// runWSSClientTimeout is runWSSClient with a deadline: a regression here parks
// a goroutine forever, and CombinedOutput alone would hang the test binary.
func runWSSClientTimeout(t *testing.T, src, certPath string, timeout time.Duration) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "mfl-wss-client")
	if err := BuildBinary(progFromSrc(t, src), bin, false); err != nil {
		t.Fatalf("wss client failed to compile: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = append(os.Environ(), "SSL_CERT_FILE="+certPath)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("client did not finish in %v\n%s", timeout, out)
	}
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	return string(out)
}

func TestWSSConcurrentSendAndRecv(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a TLS server and compiles a binary")
	}
	dir := t.TempDir()
	certPath, keyPath := genSelfSignedCert(t, dir, "localhost")
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go wssEchoServer(t, ln, done)
	t.Cleanup(func() { ln.Close(); <-done })
	port := ln.Addr().(*net.TCPAddr).Port

	src := `func sender(h, n, done) {
    i := 0
    while i < n {
        wss_send(h, "m" + str(i))
        i = i + 1
    }
    done <- 1
}
func main() {
    h := wss_open("wss://localhost:` + itoa(port) + `/chat")
    if h == 0 { println("open fail") exit(1) }
    done := make(chan int)
    go sender(h, 200, done)
    got := 0
    empty := 0
    while got + empty < 200 {
        m := wss_recv(h)
        if len(m) == 0 { empty = empty + 1 } else { got = got + 1 }
    }
    <-done
    wss_close(h)
    println("got=" + str(got) + " empty=" + str(empty))
}`
	out := runWSSClientTimeout(t, src, certPath, 60*time.Second)
	if !strings.Contains(out, "got=200 empty=0") {
		t.Fatalf("concurrent send/recv lost messages:\n%s", out)
	}
}

// wss_close while another goroutine is parked in wss_recv must wake the
// receiver (close returns ""), not leave it blocked on a dead SSL*.
func TestWSSCloseWakesBlockedRecv(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a TLS server and compiles a binary")
	}
	dir := t.TempDir()
	certPath, keyPath := genSelfSignedCert(t, dir, "localhost")
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go wssEchoServer(t, ln, done)
	t.Cleanup(func() { ln.Close(); <-done })
	port := ln.Addr().(*net.TCPAddr).Port

	src := `func reader(h, done) {
    n := 0
    while n < 100000 {
        m := wss_recv(h)
        if len(m) == 0 { done <- 1 return }
        n = n + 1
    }
    done <- 0
}
func main() {
    h := wss_open("wss://localhost:` + itoa(port) + `/chat")
    if h == 0 { println("open fail") exit(1) }
    done := make(chan int)
    go reader(h, done)
    sleep(200)
    wss_close(h)
    r := <-done
    println("reader=" + str(r))
}`
	out := runWSSClientTimeout(t, src, certPath, 60*time.Second)
	if !strings.Contains(out, "reader=1") {
		t.Fatalf("blocked wss_recv did not wake on wss_close:\n%s", out)
	}
}
