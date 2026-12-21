package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// #891: tls_session_get exports a client session; tls_client_fd_resume offers
// it on a second fd, and the server sees a resumed handshake.
func TestTLSSessionResume(t *testing.T) {
	const port = 17664
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ftps.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, DNSNames: []string{"ftps.test"},
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))

	ln, err := net.Listen("tcp", "127.0.0.1:"+itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				tc := tls.Server(conn, cfg)
				if tc.Handshake() != nil {
					return
				}
				if tc.ConnectionState().DidResume {
					tc.Write([]byte("RESUMED\n"))
				} else {
					tc.Write([]byte("FULL\n"))
				}
				buf := make([]byte, 1)
				tc.Read(buf) // hold open until the client closes
			}()
		}
	}()

	src := `func main() {
	fd := dial("127.0.0.1", ` + itoa(port) + `)
	a := tls_client_fd_ca(fd, "ftps.test", "` + strings.ReplaceAll(caPEM, "\n", `\n`) + `")
	if a == 0 { println("ca fail") exit(1) }
	println(trim(tls_read(a)))
	s := tls_session_get(a)
	if len(s) == 0 { println("no session") exit(1) }
	fd2 := dial("127.0.0.1", ` + itoa(port) + `)
	if tls_client_fd_resume(fd2, "ftps.test", "` + strings.ReplaceAll(caPEM, "\n", `\n`) + `", "00") != 0 { println("bad session accepted") exit(1) }
	b := tls_client_fd_resume(fd2, "ftps.test", "` + strings.ReplaceAll(caPEM, "\n", `\n`) + `", s)
	if b == 0 { println("resume fail") exit(1) }
	println(trim(tls_read(b)))
	println(tls_session_reused(b))
	println(tls_session_reused(a))
	tls_close(b)
	tls_close(a)
}`
	bin, err := os.CreateTemp("", "mfl-tlssess-*")
	if err != nil {
		t.Fatal(err)
	}
	bin.Close()
	defer os.Remove(bin.Name())
	if err := BuildBinary(&Program{Funcs: parseFuncs(t, src)}, bin.Name(), false); err != nil {
		t.Fatalf("compile: %v", err)
	}
	out, err := exec.Command(bin.Name()).CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if got, want := string(out), "FULL\nRESUMED\n1\n0\n"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
}
