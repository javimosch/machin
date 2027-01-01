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
	"path/filepath"
	"testing"
	"time"
)

// genCAAndLeaf writes a throwaway CA plus a "localhost"/127.0.0.1 leaf signed by
// it (PEM) into dir, returning (caPath, certPath, keyPath). The MFL TLS client
// verifies against the system store, so tests point OpenSSL at the CA via
// SSL_CERT_FILE — SSL_CTX_set_default_verify_paths honors it.
func genCAAndLeaf(t *testing.T, dir string) (caPath, certPath, keyPath string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "mfl-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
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
	caPath = filepath.Join(dir, "ca.pem")
	writePEM(t, caPath, "CERTIFICATE", caDER)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	writePEM(t, certPath, "CERTIFICATE", leafDER)
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, keyPath, "EC PRIVATE KEY", keyDER)
	return caPath, certPath, keyPath
}

func writePEM(t *testing.T, path, typ string, der []byte) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := pem.Encode(f, &pem.Block{Type: typ, Bytes: der}); err != nil {
		t.Fatal(err)
	}
}

// TestTLSSessionResumeData: tls_session_get exports a live conn's session and
// tls_client_fd_resume offers it on a second conn — the FTPS data-channel
// primitive (#891). A Go TLS server accepts the control conn, echoes one
// round trip (so the client's OpenSSL has processed the TLS1.3
// NewSessionTicket), then accepts the data conn and asserts
// ConnectionState().DidResume — i.e. the second handshake really resumed.
func TestTLSSessionResumeData(t *testing.T) {
	// Below the ephemeral range — see tls_server_test.go.
	const port = 17670
	dir := t.TempDir()
	caPath, certPath, keyPath := genCAAndLeaf(t, dir)
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:"+itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	resumed := make(chan bool, 1)
	// ONE shared Config: Go lazily generates the TLS1.3 SessionTicketKey inside
	// it — two Configs would mean two keys and conn2 could never resume conn1.
	srvCfg := &tls.Config{Certificates: []tls.Certificate{cert}}
	go func() {
		// control conn: handshake, one echo round trip, stay open
		raw1, err := ln.Accept()
		if err != nil {
			return
		}
		c1 := tls.Server(raw1, srvCfg)
		if err := c1.Handshake(); err != nil {
			return
		}
		buf := make([]byte, 64)
		n, err := c1.Read(buf)
		if err != nil {
			return
		}
		c1.Write([]byte("pong:" + string(buf[:n])))

		// data conn: handshake must RESUME the control session
		raw2, err := ln.Accept()
		if err != nil {
			resumed <- false
			return
		}
		c2 := tls.Server(raw2, srvCfg)
		if err := c2.Handshake(); err != nil {
			resumed <- false
			return
		}
		resumed <- c2.ConnectionState().DidResume
		c2.Write([]byte("data-ok"))
		c2.Close()
		c1.Close()
	}()

	src := `func main() {
	fd := dial("localhost", ` + itoa(port) + `)
	if fd < 0 { println("dial fail") exit(1) }
	t := tls_client_fd(fd, "localhost")
	if t == 0 { println("tls fail") exit(1) }
	write(t, "ping")
	r := read(t)
	println("ctrl=" + r)
	sess := tls_session_get(t)
	println("sess=" + str(len(sess)))
	if len(sess) == 0 { println("no session") exit(1) }
	fd2 := dial("localhost", ` + itoa(port) + `)
	if fd2 < 0 { println("dial2 fail") exit(1) }
	t2 := tls_client_fd_resume(fd2, "localhost", "", sess)
	if t2 == 0 { println("resume fail") exit(1) }
	write(t2, "x")
	d := read(t2)
	println("data=" + d)
	tls_close(t)
	tls_close(t2)
}`
	bin, err := os.CreateTemp("", "mfl-tls-sess-*")
	if err != nil {
		t.Fatal(err)
	}
	bin.Close()
	defer os.Remove(bin.Name())
	if err := BuildBinary(&Program{Funcs: parseFuncs(t, src)}, bin.Name(), false); err != nil {
		t.Fatalf("session-resume program failed to compile: %v", err)
	}

	cmd := exec.Command(bin.Name())
	cmd.Env = append(os.Environ(), "SSL_CERT_FILE="+caPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("running the session-resume program failed: %v\n%s", err, out)
	}
	t.Logf("program output:\n%s", out)

	select {
	case ok := <-resumed:
		if !ok {
			t.Fatal("server reports the data conn did NOT resume the control session")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server never finished the data handshake")
	}
}

// TestTLSSessionGetBadHandle: tls_session_get on a dead/plain handle returns
// an empty string rather than crashing.
func TestTLSSessionGetBadHandle(t *testing.T) {
	src := `func main() {
	b := tls_session_get(0)
	println("empty=" + str(len(b)))
	b2 := tls_session_get(42)
	println("empty2=" + str(len(b2)))
}`
	bin, err := os.CreateTemp("", "mfl-tls-sess-empty-*")
	if err != nil {
		t.Fatal(err)
	}
	bin.Close()
	defer os.Remove(bin.Name())
	if err := BuildBinary(&Program{Funcs: parseFuncs(t, src)}, bin.Name(), false); err != nil {
		t.Fatalf("program failed to compile: %v", err)
	}
	out, err := exec.Command(bin.Name()).CombinedOutput()
	if err != nil {
		t.Fatalf("run failed: %v\n%s", err, out)
	}
	if got := string(out); got != "empty=0\nempty2=0\n" {
		t.Fatalf("got %q, want empty bytes for dead handles", got)
	}
}

