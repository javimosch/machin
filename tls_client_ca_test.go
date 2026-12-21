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

// TestTLSClientFdCA: tls_client_fd_ca (#889) completes a verified handshake
// against a private CA supplied by the caller, and rejects a wrong CA or a
// wrong name — verification is never skipped.
func TestTLSClientFdCA(t *testing.T) {
	const port = 17662
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test Device CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "SERIAL123"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{"SERIAL123"},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))

	// an unrelated CA, to prove only the supplied anchor is trusted
	otherKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	otherTmpl := *caTmpl
	otherTmpl.SerialNumber = big.NewInt(9)
	otherTmpl.Subject = pkix.Name{CommonName: "Other CA"}
	otherDER, _ := x509.CreateCertificate(rand.Reader, &otherTmpl, &otherTmpl, &otherKey.PublicKey, otherKey)
	otherPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: otherDER}))

	ln, err := net.Listen("tcp", "127.0.0.1:"+itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				tc := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}})
				if tc.Handshake() == nil {
					tc.Write([]byte("hello\n"))
				}
			}()
		}
	}()

	run := func(name, ca string) string {
		src := `func main() {
	fd := dial("127.0.0.1", ` + itoa(port) + `)
	if fd < 0 { println("dial fail") exit(1) }
	tls := tls_client_fd_ca(fd, "` + name + `", ` + quoteGo(strings.ReplaceAll(ca, "\n", `\n`)) + `)
	if tls == 0 { println("REJECTED") exit(0) }
	println("ACCEPTED")
	tls_close(tls)
}`
		bin, err := os.CreateTemp("", "mfl-tlsca-*")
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
		return string(out)
	}
	if got := run("SERIAL123", caPEM); got != "ACCEPTED\n" {
		t.Errorf("private CA + right name: got %q", got)
	}
	if got := run("SERIAL123", otherPEM); got != "REJECTED\n" {
		t.Errorf("wrong CA: got %q", got)
	}
	if got := run("wrong-name", caPEM); got != "REJECTED\n" {
		t.Errorf("wrong name: got %q", got)
	}
	if got := run("SERIAL123", "not a pem"); got != "REJECTED\n" {
		t.Errorf("garbage CA: got %q", got)
	}
}
