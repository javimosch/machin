package main

import (
	"os"
	"strings"
	"testing"
)

func mqttProg(t *testing.T, app string) *Program {
	t.Helper()
	data, err := os.ReadFile("framework/mqtt.src")
	if err != nil {
		t.Skip("framework/mqtt.src not found")
	}
	prog, perr := progFromSrcErr(string(data) + app)
	if perr != nil {
		t.Fatalf("parse: %v", perr)
	}
	return prog
}

// A scripted in-process broker: checks the CONNECT bytes, answers CONNACK, SUBACK,
// PUBACK, then pushes a QoS 1 PUBLISH (expecting the client's PUBACK) and a QoS 0 one.
func TestMqttClient(t *testing.T) {
	app := `
func broker(srv) {
    conn := accept(srv)
    r := read_bytes(conn)
    println("connect=" + to_hex(r))
    write_bytes(conn, from_hex("20020000"))
    r = read_bytes(conn)
    println("sub=" + to_hex(r))
    write_bytes(conn, from_hex("9003000101"))
    r = read_bytes(conn)
    println("pub=" + to_hex(r))
    write_bytes(conn, from_hex("40020007"))
    write_bytes(conn, from_hex("d000"))
    write_bytes(conn, from_hex("32" + "0b" + "0003612f62" + "0009" + "6869" + "00ff"))
    r = read_bytes(conn)
    println("ack=" + to_hex(r))
    write_bytes(conn, from_hex("3008" + "0003612f63" + "7a7a00"))
    sleep(100)
    close(conn)
}
func main() {
    srv := listen(18391)
    go broker(srv)
    sleep(80)
    fd := dial("127.0.0.1", 18391)
    c, rc := mqtt_connect(fd, "cid", "u", "p", 60)
    println("rc=" + str(rc))
    println("granted=" + str(mqtt_subscribe(c, "a/#", 1)))
    println("acked=" + str(mqtt_publish1(c, "t", bytes("hi"), 7)))
    t1, p1, e1 := mqtt_next(c)
    println("m1=" + t1 + ":" + to_hex(p1) + ":" + e1)
    t2, p2, e2 := mqtt_next(c)
    println("m2=" + t2 + ":" + to_hex(p2) + ":" + e2)
    _, _, e3 := mqtt_next(c)
    println("e3=" + e3)
}`
	out, err := RunCaptured(mqttProg(t, app))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, want := range []string{
		// CONNECT: len 0x1b, "MQTT", level 4, flags user+pass+clean=0xc2, keepalive 60, cid, u, p
		"connect=10150004" + "4d515454" + "04c2003c" + "0003636964" + "000175" + "000170",
		"rc=0",
		"sub=82080001" + "0003612f23" + "01",
		"granted=1",
		"pub=3207" + "000174" + "0007" + "6869",
		"acked=1",
		"ack=40020009",
		"m1=a/b:686900ff:",
		"m2=a/c:7a7a00:",
		"e3=eof",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}
