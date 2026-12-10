package main

// HTTP keep-alive in machweb's serve (#830): several requests per connection,
// and framing strict enough that one request cannot smuggle the next.

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const keepAliveApp = `
func handle(req) (res) {
    res = ok_text(req.method + " " + req.path + " [" + req.body + "]")
    if req.path == "/tag" { res = with_etag(ok_text("tagged"), "v1") }
    if req.path == "/bin" { res = ok_bytes("application/octet-stream", bytes("abc")) }
}
`

func TestMachwebKeepAlive(t *testing.T) {
	port := freeLoopbackPort(t)
	dir := t.TempDir()
	data, err := os.ReadFile("framework/machweb.src")
	if err != nil {
		t.Fatal(err)
	}
	main := fmt.Sprintf("\nfunc main() { set_max_body(100) set_keep_alive(300) serve_on(\"127.0.0.1\", %d, func(req) { return handle(req) }) }\n", port)
	bin := filepath.Join(dir, "server")
	if err := BuildBinary(progFromSrc(t, string(data)+keepAliveApp+main), bin, false); err != nil {
		t.Fatalf("build: %v", err)
	}
	cmd := exec.Command(bin)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })

	dial := func(t *testing.T) (net.Conn, *bufio.Reader) {
		t.Helper()
		var c net.Conn
		var err error
		for i := 0; i < 200; i++ {
			if c, err = net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
				c.SetDeadline(time.Now().Add(10 * time.Second))
				t.Cleanup(func() { c.Close() })
				return c, bufio.NewReader(c)
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("dial: %v", err)
		return nil, nil
	}
	read := func(t *testing.T, r *bufio.Reader, method string) (string, *http.Response) {
		t.Helper()
		res, err := http.ReadResponse(r, &http.Request{Method: method})
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return string(body), res
	}
	closed := func(t *testing.T, r *bufio.Reader) {
		t.Helper()
		if rest, _ := io.ReadAll(r); len(rest) != 0 {
			t.Fatalf("unexpected bytes before close: %q", rest)
		}
	}

	t.Run("sequential, binary, HEAD", func(t *testing.T) {
		c, r := dial(t)
		for _, step := range []struct{ method, path, want string }{
			{"GET", "/a", "GET /a []"},
			{"GET", "/bin", "abc"},
			{"HEAD", "/h", ""},
			{"GET", "/b", "GET /b []"},
		} {
			fmt.Fprintf(c, "%s %s HTTP/1.1\r\nHost: x\r\n\r\n", step.method, step.path)
			if got, res := read(t, r, step.method); got != step.want || res.Close {
				t.Fatalf("%s %s: got %q close=%v", step.method, step.path, got, res.Close)
			}
		}
		closed(t, r) // the idle timeout ends it
	})
	t.Run("304 keeps the connection", func(t *testing.T) {
		c, r := dial(t)
		io.WriteString(c, "GET /tag HTTP/1.1\r\nIf-None-Match: \"v1\"\r\n\r\nGET /n HTTP/1.1\r\n\r\n")
		if _, res := read(t, r, "GET"); res.StatusCode != 304 || res.Close {
			t.Fatalf("got %d close=%v", res.StatusCode, res.Close)
		}
		if got, _ := read(t, r, "GET"); got != "GET /n []" {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("pipelined with bodies", func(t *testing.T) {
		c, r := dial(t)
		io.WriteString(c, "POST /1 HTTP/1.1\r\nContent-Length: 2\r\n\r\nhiPOST /2 HTTP/1.1\r\nContent-Length: 3\r\n\r\nyouGET /3 HTTP/1.1\r\nConnection: close\r\n\r\n")
		for _, want := range []string{"POST /1 [hi]", "POST /2 [you]", "GET /3 []"} {
			if got, _ := read(t, r, "GET"); got != want {
				t.Fatalf("got %q want %q", got, want)
			}
		}
		closed(t, r)
	})
	t.Run("split across packets", func(t *testing.T) {
		c, r := dial(t)
		for _, part := range []string{"POST /s HT", "TP/1.1\r\nContent-Le", "ngth: 4\r\n\r\nab", "cd"} {
			io.WriteString(c, part)
			time.Sleep(30 * time.Millisecond)
		}
		if got, _ := read(t, r, "POST"); got != "POST /s [abcd]" {
			t.Fatalf("got %q", got)
		}
	})
	// each of these must be answered once and closed, never reading on
	for name, head := range map[string]string{
		"HTTP/1.0":          "GET /x HTTP/1.0\r\n\r\n",
		"chunked":           "POST /x HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n",
		"two lengths":       "POST /x HTTP/1.1\r\nContent-Length: 0\r\nContent-Length: 5\r\n\r\n",
		"bad length":        "POST /x HTTP/1.1\r\nContent-Length: 1x\r\n\r\n",
		"space colon":       "POST /x HTTP/1.1\r\nContent-Length : 0\r\n\r\n",
		"bare LF":           "POST /x HTTP/1.1\r\nA: b\nContent-Length: 5\r\n\r\n",
		"body over the cap": "POST /x HTTP/1.1\r\nContent-Length: 101\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			c, r := dial(t)
			io.WriteString(c, head+"GET /smuggled HTTP/1.1\r\n\r\n")
			if _, res := read(t, r, "POST"); !res.Close {
				t.Fatal("connection kept open")
			}
			rest, _ := io.ReadAll(r)
			if strings.Contains(string(rest), "smuggled") {
				t.Fatalf("second request served: %q", rest)
			}
		})
	}
	t.Run("lookalike header is not a length", func(t *testing.T) {
		c, r := dial(t)
		io.WriteString(c, "GET /l HTTP/1.1\r\nX-Content-Length: 30\r\n\r\nGET /m HTTP/1.1\r\n\r\n")
		for _, want := range []string{"GET /l []", "GET /m []"} {
			if got, _ := read(t, r, "GET"); got != want {
				t.Fatalf("got %q want %q", got, want)
			}
		}
	})
}
