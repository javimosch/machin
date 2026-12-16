package main

import (
	"bufio"
	"crypto/tls"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// #844, the deterministic half of TestWSSConcurrentSendAndRecv: here wss_recv is
// already parked when the send starts, and the server stays silent until that
// frame arrives, so a recv that holds the lock while waiting always fails.
func TestWSSSendWhileRecvParked(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a TLS server and compiles a binary")
	}
	certPath, keyPath := genSelfSignedCert(t, t.TempDir(), "localhost")
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		br := bufio.NewReader(conn)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if line == "\r\n" {
				break
			}
		}
		conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"))
		// masked client frame "hi": 2 header + 4 mask + 2 payload bytes
		if _, err := io.ReadFull(br, make([]byte, 8)); err != nil {
			return
		}
		conn.Write([]byte{0x81, 3, 'a', 'c', 'k'})
		time.Sleep(200 * time.Millisecond)
	}()

	rx := `func rx(h, done) { done <- wss_recv(h) }`
	src := `func main() {
	h := wss_open("wss://localhost:` + itoa(port) + `/")
	if h == 0 { println("open fail") exit(1) }
	done := make(chan string)
	go rx(h, done)
	sleep(300)
	wss_send(h, "hi")
	println("got=" + <-done)
	wss_close(h)
}`
	bin := t.TempDir() + "/c"
	if err := BuildBinary(&Program{Funcs: parseFuncs(t, rx, src)}, bin, false); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("timeout", "10", bin)
	cmd.Env = append(os.Environ(), "SSL_CERT_FILE="+certPath)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "got=ack") {
		t.Fatalf("send during a blocked recv failed: %v\n%s", err, out)
	}
}
