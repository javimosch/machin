package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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

// testCA is a throwaway private CA — the LAN-device shape issue #889 is about
// (a Bambu-style private CA). issue() mints a leaf it signed.
type testCA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte // the trust anchor the client supplies
}

func newTestCA(t *testing.T) testCA {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test Private CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{
		cert:    caCert,
		key:     caKey,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
	}
}

// issue mints a server leaf (CN=cn, SAN localhost/127.0.0.1) signed by the CA,
// returning the tls.Certificate and the leaf DER's SHA-256 pin (lowercase hex).
func (ca testCA) issue(t *testing.T, cn string, expired bool) (tls.Certificate, string) {
	t.Helper()
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	notAfter := time.Now().Add(24 * time.Hour)
	if expired {
		notAfter = time.Now().Add(-time.Hour)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-2 * time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{cn},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, ca.cert, &leafKey.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	leafCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	leafKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})
	leafCert, err := tls.X509KeyPair(leafCertPEM, leafKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(leafDER)
	return leafCert, hex.EncodeToString(sum[:])
}

// serveTLSCA starts a Go TLS server presenting cert on 127.0.0.1:0 and
// returns its port; each conn gets one read then an "echo:"+payload reply.
func serveTLSCA(t *testing.T, cert tls.Certificate) int {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4096)
				n, err := c.Read(buf)
				if err != nil {
					return
				}
				io.WriteString(c, "echo:"+string(buf[:n]))
			}(c)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// TestTLSClientCA: an MFL client verifies a private-CA peer via
// tls_client_fd_ca, reads its leaf via tls_peer_cert_der, connects by pin via
// tls_client_fd_pin, and reports the right tls_error word for the name /
// chain / pin / ca / expired failures — issue #889.
func TestTLSClientCA(t *testing.T) {
	dir := t.TempDir()
	ca := newTestCA(t)
	leaf, pinHex := ca.issue(t, "localhost", false)
	expLeaf, _ := ca.issue(t, "localhost", true) // same CA, expired leaf -> "expired"
	port := serveTLSCA(t, leaf)
	expPort := serveTLSCA(t, expLeaf)

	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, ca.certPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	src := `func main() {
	ca := read_file(` + quoteGo(caPath) + `)
	c := dial("127.0.0.1", ` + itoa(port) + `)
	if c < 0 { println("dial fail")  exit(1) }
	t := tls_client_fd_ca(c, "localhost", ca)
	if t == 0 { println("ca fail: " + tls_error(0))  exit(1) }
	der := tls_peer_cert_der(t)
	println("der=" + str(len(der)) + " fp=" + to_hex(sha256_bytes(der)))
	tls_write(t, "ping")
	println(tls_read(t))
	tls_close(t)

	c2 := dial("127.0.0.1", ` + itoa(port) + `)
	t2 := tls_client_fd_ca(c2, "wrong.example", ca)
	println("wrongname handle=" + str(t2) + " err=" + tls_error(0))
	close(c2)

	c3 := dial("127.0.0.1", ` + itoa(port) + `)
	t3 := tls_client_fd(c3, "localhost")
	println("bundle handle=" + str(t3) + " err=" + tls_error(0))
	close(c3)

	c4 := dial("127.0.0.1", ` + itoa(port) + `)
	t4 := tls_client_fd_pin(c4, "` + pinHex + `")
	if t4 == 0 { println("pin fail: " + tls_error(0))  exit(1) }
	tls_write(t4, "yo")
	println(tls_read(t4))
	tls_close(t4)

	c5 := dial("127.0.0.1", ` + itoa(port) + `)
	t5 := tls_client_fd_pin(c5, "0000000000000000000000000000000000000000000000000000000000000000")
	println("badpin handle=" + str(t5) + " err=" + tls_error(0))
	close(c5)

	c6 := dial("127.0.0.1", ` + itoa(port) + `)
	t6 := tls_client_fd_ca(c6, "localhost", "not a pem")
	println("badca handle=" + str(t6) + " err=" + tls_error(0))
	close(c6)

	c7 := dial("127.0.0.1", ` + itoa(expPort) + `)
	t7 := tls_client_fd_ca(c7, "localhost", ca)
	println("expired handle=" + str(t7) + " err=" + tls_error(0))
	close(c7)
}`

	bin, err := os.CreateTemp("", "mfl-tls-ca-*")
	if err != nil {
		t.Fatal(err)
	}
	bin.Close()
	defer os.Remove(bin.Name())
	if err := BuildBinary(&Program{Funcs: parseFuncs(t, src)}, bin.Name(), false); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(bin.Name()).CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	got := string(out)
	wantBits := []string{
		"der=", "fp=" + pinHex,
		"echo:ping",
		"wrongname handle=0 err=name",
		"bundle handle=0 err=chain",
		"echo:yo",
		"badpin handle=0 err=pin",
		"badca handle=0 err=ca",
		"expired handle=0 err=expired",
	}
	for _, w := range wantBits {
		if !strings.Contains(got, w) {
			t.Fatalf("output missing %q\ngot:\n%s", w, got)
		}
	}
}
