package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// #891: framework/ftps.src logs in over AUTH TLS and its data connection resumes the
// control session; the fake server refuses a data handshake that did not resume.
func TestFtpsClient(t *testing.T) {
	data, err := os.ReadFile("framework/ftps.src")
	if err != nil {
		t.Skip("framework/ftps.src not found")
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ftps.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, DNSNames: []string{"ftps.test"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	cfg := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}

	ctl, _ := net.Listen("tcp", "127.0.0.1:0")
	dl, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ctl.Close()
	defer dl.Close()
	dport := dl.Addr().(*net.TCPAddr).Port
	stored := make(chan string, 1)

	go func() {
		c, err := ctl.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		c.Write([]byte("220 hi\r\n"))
		br := bufio.NewReader(c)
		br.ReadString('\n') // AUTH TLS
		c.Write([]byte("234 go\r\n"))
		tc := tls.Server(c, cfg)
		if tc.Handshake() != nil {
			return
		}
		r := bufio.NewReader(tc)
		for {
			l, err := r.ReadString('\n')
			if err != nil {
				return
			}
			cmd := strings.TrimSpace(l)
			switch {
			case strings.HasPrefix(cmd, "USER"):
				tc.Write([]byte("331 pw\r\n"))
			case strings.HasPrefix(cmd, "PASS"):
				tc.Write([]byte("230 ok\r\n"))
			case cmd == "PBSZ 0", cmd == "PROT P", cmd == "TYPE I":
				tc.Write([]byte("200 ok\r\n"))
			case cmd == "EPSV":
				tc.Write([]byte("500 no\r\n"))
			case cmd == "PASV":
				tc.Write([]byte("227 Entering Passive Mode (127,0,0,1," + itoa(dport/256) + "," + itoa(dport%256) + ")\r\n"))
			case strings.HasPrefix(cmd, "RETR"), strings.HasPrefix(cmd, "STOR"):
				tc.Write([]byte("150 go\r\n"))
				dc, err := dl.Accept()
				if err != nil {
					return
				}
				dt := tls.Server(dc, cfg)
				if dt.Handshake() != nil || !dt.ConnectionState().DidResume {
					dc.Close()
					tc.Write([]byte("425 session not reused\r\n"))
					continue
				}
				if strings.HasPrefix(cmd, "RETR") {
					dt.Write([]byte("hello ftps"))
				} else {
					b, rerr := io.ReadAll(dt)
					t.Logf("stor read %q %v", b, rerr)
					stored <- string(b)
				}
				dt.Close()
				tc.Write([]byte("226 done\r\n"))
			case cmd == "QUIT":
				return
			}
		}
	}()

	app := `
func main() {
    f, err := ftps_connect("127.0.0.1", ` + itoa(ctl.Addr().(*net.TCPAddr).Port) + `, "` + strings.ReplaceAll(caPEM, "\n", `\n`) + `", "u", "p")
    println("connect=" + err)
    d, e := ftps_retr(f, "a.txt")
    println("retr=" + bytes_str(d) + "|" + e)
    println("stor=" + ftps_stor(f, "b.txt", bytes("up")) + "|")
    ftps_close(f)
}`
	prog, perr := progFromSrcErr(string(data) + app)
	if perr != nil {
		t.Fatalf("parse: %v", perr)
	}
	out, err := RunCaptured(prog)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	for _, want := range []string{"connect=\n", "retr=hello ftps|\n", "stor=|\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	select {
	case s := <-stored:
		if s != "up" {
			t.Errorf("stored %q", s)
		}
	case <-time.After(3 * time.Second):
		t.Error("nothing stored")
	}
}
