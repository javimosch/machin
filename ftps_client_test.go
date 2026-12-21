package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// ftpsCtrl is a minimal in-memory FTPS server for tests: implicit TLS (and,
// with explicit=true, AUTH TLS upgrade), EPSV/PASV data channels that MUST
// resume the control TLS session — the vsftpd require_ssl_reuse contract —
// plus USER/PASS/PBSZ/PROT/TYPE/LIST/MLSD/RETR/STOR/DELE/SIZE/CWD/PWD/QUIT.
type ftpsCtrl struct {
	cfg      *tls.Config
	explicit bool
	files    map[string][]byte
	mu       sync.Mutex
	resumed  chan bool
	dataLn   net.Listener // pending passive listener
}

func newFtpsCtrl(cert tls.Certificate, explicit bool) *ftpsCtrl {
	return &ftpsCtrl{
		cfg:      &tls.Config{Certificates: []tls.Certificate{cert}},
		explicit: explicit,
		files: map[string][]byte{
			"/x.bin":       []byte("hello"),
			"/dir/big.3mf": []byte("PK\x03\x04fake-3mf"),
			"/del.bin":     []byte("bye"),
		},
		resumed: make(chan bool, 32),
	}
}

func ftpsReadLine(c net.Conn) (string, error) {
	var b []byte
	one := make([]byte, 1)
	for {
		n, err := c.Read(one)
		if n <= 0 || err != nil {
			return "", err
		}
		if one[0] == '\n' {
			return strings.TrimRight(string(b), "\r"), nil
		}
		b = append(b, one[0])
		if len(b) > 4096 {
			return "", fmt.Errorf("line too long")
		}
	}
}

func (s *ftpsCtrl) reply(c net.Conn, code int, text string) {
	fmt.Fprintf(c, "%d %s\r\n", code, text)
}

// serve runs the control-connection loop until the client QUITs or disconnects.
func (s *ftpsCtrl) serve(raw net.Conn) {
	defer raw.Close()
	conn := raw
	var tc *tls.Conn
	if !s.explicit {
		tc = tls.Server(raw, s.cfg)
		if tc.Handshake() != nil {
			return
		}
		conn = tc
	}
	s.reply(conn, 220, "ftps test ready")
	cwd := "/"
	for {
		line, err := ftpsReadLine(conn)
		if err != nil {
			return
		}
		if line == "" {
			continue
		}
		verb := strings.ToUpper(strings.Fields(line+" ")[0])
		arg := ""
		if len(line) > len(strings.Fields(line+" ")[0]) {
			arg = strings.TrimSpace(line[len(strings.Fields(line+" ")[0]):])
		}
		switch verb {
		case "AUTH":
			if arg == "TLS" {
				s.reply(conn, 234, "AUTH TLS ok")
				tc = tls.Server(raw, s.cfg)
				if tc.Handshake() != nil {
					return
				}
				conn = tc
			} else {
				s.reply(conn, 504, "only TLS")
			}
		case "PBSZ", "PROT", "TYPE":
			s.reply(conn, 200, "ok")
		case "USER":
			s.reply(conn, 331, "password required")
		case "PASS":
			s.reply(conn, 230, "logged in")
		case "EPSV", "PASV":
			s.dropData()
			dl, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				s.reply(conn, 425, "cannot listen")
				break
			}
			s.mu.Lock()
			s.dataLn = dl
			s.mu.Unlock()
			p := dl.Addr().(*net.TCPAddr).Port
			if verb == "EPSV" {
				fmt.Fprintf(conn, "229 Entering Extended Passive Mode (|||%d|)\r\n", p)
			} else {
				fmt.Fprintf(conn, "227 Entering Passive Mode (127,0,0,1,%d,%d)\r\n", p/256, p%256)
			}
		case "LIST", "MLSD", "RETR", "STOR":
			s.transfer(conn, verb, arg)
		case "DELE":
			s.mu.Lock()
			_, had := s.files[arg]
			delete(s.files, arg)
			s.mu.Unlock()
			if had {
				s.reply(conn, 250, "deleted")
			} else {
				s.reply(conn, 550, "no such file")
			}
		case "SIZE":
			s.mu.Lock()
			b, had := s.files[arg]
			s.mu.Unlock()
			if had {
				s.reply(conn, 213, fmt.Sprintf("%d", len(b)))
			} else {
				s.reply(conn, 550, "no such file")
			}
		case "CWD":
			if _, had := s.files[arg+"/"]; had || arg == "/dir" || arg == "/" {
				cwd = arg
				s.reply(conn, 250, "cwd ok")
			} else {
				s.reply(conn, 550, "no such dir")
			}
		case "PWD":
			fmt.Fprintf(conn, "257 \"%s\" is current\r\n", cwd)
		case "QUIT":
			s.reply(conn, 221, "bye")
			s.dropData()
			return
		default:
			s.reply(conn, 502, "not implemented")
		}
	}
}

func (s *ftpsCtrl) dropData() {
	s.mu.Lock()
	if s.dataLn != nil {
		s.dataLn.Close()
		s.dataLn = nil
	}
	s.mu.Unlock()
}

// transfer handles one data command: 150, accept+TLS-wrap the pending data
// conn (recording DidResume), move bytes, 226.
func (s *ftpsCtrl) transfer(conn net.Conn, verb, arg string) {
	s.mu.Lock()
	dl := s.dataLn
	s.dataLn = nil
	s.mu.Unlock()
	if dl == nil {
		s.reply(conn, 425, "no data listener")
		return
	}
	defer dl.Close()

	var data []byte
	var ok bool
	if verb == "RETR" {
		s.mu.Lock()
		b, had := s.files[arg]
		s.mu.Unlock()
		if !had {
			s.reply(conn, 550, "no such file")
			return
		}
		data, ok = b, true
	}
	if verb == "LIST" || verb == "MLSD" {
		var sb strings.Builder
		if verb == "MLSD" {
			s.mu.Lock()
			for k := range s.files {
				if strings.HasPrefix(k, arg) {
					sb.WriteString("modify=20260101000000;size=" + fmt.Sprint(len(s.files[k])) + ";type=file\r\n" + k + "\r\n")
				}
			}
			s.mu.Unlock()
		} else {
			sb.WriteString("-rw-r--r-- 1 o g 15 Jan 01 00:00 big.3mf\r\n")
			sb.WriteString("-rw-r--r-- 1 o g 5 Jan 01 00:00 x.bin\r\n")
		}
		data, ok = []byte(sb.String()), true
	}
	if verb == "STOR" {
		s.reply(conn, 150, "opening data")
		dc, err := dl.Accept()
		if err != nil {
			return
		}
		dt := tls.Server(dc, s.cfg)
		if dt.Handshake() != nil {
			dt.Close()
			return
		}
		s.resumed <- dt.ConnectionState().DidResume
		b, _ := io.ReadAll(dt)
		dt.Close()
		s.mu.Lock()
		s.files[arg] = b
		s.mu.Unlock()
		s.reply(conn, 226, "stored")
		return
	}

	s.reply(conn, 150, "opening data")
	dc, err := dl.Accept()
	if err != nil {
		return
	}
	dt := tls.Server(dc, s.cfg)
	if dt.Handshake() != nil {
		dt.Close()
		return
	}
	s.resumed <- dt.ConnectionState().DidResume
	if ok {
		dt.Write(data)
	}
	dt.Close()
	s.reply(conn, 226, "transfer complete")
}

func startFtps(t *testing.T, explicit bool) (port int, srv *ftpsCtrl) {
	t.Helper()
	dir := t.TempDir()
	caPath, certPath, keyPath := genCAAndLeaf(t, dir)
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port = ln.Addr().(*net.TCPAddr).Port
	t.Cleanup(func() { ln.Close() })
	srv = newFtpsCtrl(cert, explicit)
	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.serve(raw)
		}
	}()
	t.Setenv("SSL_CERT_FILE", caPath)
	return port, srv
}

// ftpsAppBody is the shared MFL exercise program; %s = connect fn, %d = port.
const ftpsAppBody = `func main() {
	c, cerr := %s("localhost", %d, "", "u", "p")
	if cerr != "" { println("connect fail: " + cerr) exit(1) }
	text, lerr := ftps_list(c, "/dir")
	println("list_ok=" + str(lerr == ""))
	println("list_has=" + str(index(text, "big.3mf") >= 0))
	mtext, merr := ftps_mlsd(c, "/dir")
	println("mlsd_ok=" + str(merr == ""))
	println("mlsd_has=" + str(index(mtext, "type=file") >= 0))
	data, rerr := ftps_retr(c, "/x.bin")
	println("retr_ok=" + str(rerr == ""))
	println("retr_data=" + bytes_str(data))
	serr := ftps_stor(c, "/up.bin", bytes("UPLOAD"))
	println("stor_ok=" + str(serr == ""))
	usz, uerr := ftps_size(c, "/up.bin")
	println("usize=" + str(usz) + " ok=" + str(uerr == ""))
	sz, zerr := ftps_size(c, "/x.bin")
	println("size=" + str(sz) + " ok=" + str(zerr == ""))
	derr := ftps_dele(c, "/del.bin")
	println("dele=" + str(derr == ""))
	derr2 := ftps_dele(c, "/del.bin")
	println("dele2=" + str(derr2 != ""))
	cwerr := ftps_cwd(c, "/dir")
	println("cwd=" + str(cwerr == ""))
	dir, perr := ftps_pwd(c)
	println("pwd=" + str(perr == "") + " dir=" + dir)
	ftps_close(c)
	println("done")
}`

func runFtpsApp(t *testing.T, src string) string {
	t.Helper()
	data, err := os.ReadFile("framework/ftps.src")
	if err != nil {
		t.Skip("framework/ftps.src not found")
	}
	prog, perr := progFromSrcErr(string(data) + src)
	if perr != nil {
		t.Fatalf("parse: %v", perr)
	}
	bin, err := os.CreateTemp("", "mfl-ftps-*")
	if err != nil {
		t.Fatal(err)
	}
	bin.Close()
	defer os.Remove(bin.Name())
	if err := BuildBinary(prog, bin.Name(), false); err != nil {
		t.Fatalf("ftps app failed to compile: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin.Name())
	// SSL_CERT_FILE was set via t.Setenv in startFtps — inherited here.
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ftps app failed: %v\n%s", err, out)
	}
	return string(out)
}

func checkFtpsOutput(t *testing.T, out string) {
	t.Helper()
	want := []string{
		"list_ok=true", "list_has=true",
		"mlsd_ok=true", "mlsd_has=true",
		"retr_ok=true", "retr_data=hello",
		"stor_ok=true", "usize=6 ok=true",
		"size=5 ok=true",
		"dele=true", "dele2=true",
		"cwd=true", "pwd=true dir=/dir",
		"done",
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Fatalf("output missing %q:\n%s", w, out)
		}
	}
}

func drainResumed(t *testing.T, srv *ftpsCtrl, want int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for i := 0; i < want; i++ {
		select {
		case r := <-srv.resumed:
			if !r {
				t.Error("data conn did NOT resume the control session")
			}
		case <-deadline:
			t.Fatalf("only %d/%d data conns reported", i, want)
		}
	}
}

// TestFTPSImplicit: implicit FTPS (TLS from byte 0) — the Bambu Lab :990 case.
// Every data conn must resume the control session.
func TestFTPSImplicit(t *testing.T) {
	port, srv := startFtps(t, false)
	out := runFtpsApp(t, fmt.Sprintf(ftpsAppBody, "ftps_connect_implicit", port))
	t.Logf("output:\n%s", out)
	checkFtpsOutput(t, out)
	// 4 data transfers: LIST, MLSD, RETR, STOR
	drainResumed(t, srv, 4)
}

// TestFTPSExplicit: AUTH TLS upgrade mid-stream — plaintext greeting, 234,
// tls_client_fd in place, then the same session.
func TestFTPSExplicit(t *testing.T) {
	port, srv := startFtps(t, true)
	out := runFtpsApp(t, fmt.Sprintf(ftpsAppBody, "ftps_connect", port))
	t.Logf("output:\n%s", out)
	checkFtpsOutput(t, out)
	drainResumed(t, srv, 4)
}
