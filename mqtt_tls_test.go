package main

import (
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
	"strings"
	"testing"
	"time"
)

// TestMqttOverTLS: framework/mqtt.src speaks MQTT through a tls handle from
// tls_client_fd_ca (a LAN broker on 8883 with a private CA) — mqtt_connect_tls,
// subscribe, an incoming PUBLISH, and a clean disconnect (#890).
func TestMqttOverTLS(t *testing.T) {
	const port = 18392
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Broker CA"},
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
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "broker"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{"broker"},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))

	ln, err := net.Listen("tcp", "127.0.0.1:"+itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		tc := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}})
		if tc.Handshake() != nil {
			return
		}
		buf := make([]byte, 256)
		n, _ := tc.Read(buf)
		seen := string(buf[:n])
		tc.Write([]byte{0x20, 0x02, 0x00, 0x00}) // CONNACK accepted
		n, _ = tc.Read(buf)
		seen += "|" + string(buf[:n])
		tc.Write([]byte{0x90, 0x03, 0x00, 0x01, 0x00})                         // SUBACK QoS 0
		tc.Write([]byte{0x30, 0x08, 0x00, 0x03, 'a', '/', 'b', 'h', 'i', '!'}) // PUBLISH a/b "hi!"
		rest, _ := io.ReadAll(tc)
		got <- seen + "|" + string(rest)
	}()

	app := `
func main() {
    fd := dial("127.0.0.1", ` + itoa(port) + `)
    h := tls_client_fd_ca(fd, "broker", ` + quoteGo(strings.ReplaceAll(caPEM, "\n", `\n`)) + `)
    if h == 0 { println("TLS FAIL") exit(1) }
    c, rc := mqtt_connect_tls(fd, h, "cid", "", "", 60)
    println("rc=" + str(rc))
    println("granted=" + str(mqtt_subscribe(c, "a/#", 0)))
    t1, p1, e1 := mqtt_next(c)
    println("m=" + t1 + ":" + to_hex(p1) + ":" + e1)
    mqtt_disconnect(c)
}`
	out, err := RunCaptured(mqttProg(t, app))
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	for _, want := range []string{"rc=0", "granted=0", "m=a/b:686921:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	select {
	case s := <-got:
		if !strings.HasPrefix(s, "\x10") || !strings.HasSuffix(s, "\xe0\x00") {
			t.Errorf("broker saw %q", s)
		}
	case <-time.After(10 * time.Second):
		t.Error("broker never saw the disconnect")
	}
}
