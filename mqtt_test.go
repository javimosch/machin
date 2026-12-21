package main

import (
	"encoding/binary"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"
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

// ---- a tiny in-process fake MQTT 3.1.1 broker (Go side, no external broker) ----

// mqttReadPkt reads one MQTT packet -> (type, flags, body-after-fixed-header).
func mqttReadPkt(r io.Reader) (byte, byte, []byte, error) {
	var fh [1]byte
	if _, err := io.ReadFull(r, fh[:]); err != nil {
		return 0, 0, nil, err
	}
	rem := 0
	mult := 1
	for i := 0; i < 4; i++ {
		var b [1]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return 0, 0, nil, err
		}
		rem += int(b[0]&127) * mult
		mult *= 128
		if b[0]&128 == 0 {
			break
		}
	}
	body := make([]byte, rem)
	if _, err := io.ReadFull(r, body); err != nil {
		return 0, 0, nil, err
	}
	return fh[0] >> 4, fh[0] & 15, body, nil
}

// mqttWritePkt writes one MQTT packet (type, flags, body).
func mqttWritePkt(w io.Writer, typ, flags byte, body []byte) {
	rl := []byte{}
	n := len(body)
	for {
		d := byte(n % 128)
		n /= 128
		if n > 0 {
			d |= 128
		}
		rl = append(rl, d)
		if n == 0 {
			break
		}
	}
	pkt := append([]byte{typ<<4 | flags}, rl...)
	pkt = append(pkt, body...)
	w.Write(pkt)
}

// mqttParsePublish splits a PUBLISH body -> (topic, payload, qos, packet id).
func mqttParsePublish(flags byte, body []byte) (string, []byte, int, uint16) {
	qos := int((flags >> 1) & 3)
	tlen := int(binary.BigEndian.Uint16(body[0:2]))
	topic := string(body[2 : 2+tlen])
	off := 2 + tlen
	var pid uint16
	if qos > 0 {
		pid = binary.BigEndian.Uint16(body[off : off+2])
		off += 2
	}
	return topic, body[off:], qos, pid
}

type mqttBrokerEvent struct {
	kind    string
	topic   string
	payload []byte
	qos     int
}

type mqttConnectInfo struct {
	proto     string
	level     byte
	flags     byte
	keepalive int
	clientID  string
	user      string
	pass      string
}

// mqttFakeBroker accepts ONE connection, checks CONNECT, replies CONNACK
// (conackRC), then serves the packet loop until DISCONNECT/EOF. Every inbound
// packet kind lands on events; every PUBLISH is PUBACK'd (QoS 1) and echoed
// back on "test/echo" with the same payload.
func mqttFakeBroker(t *testing.T, conn net.Conn, conackRC byte, events chan<- mqttBrokerEvent, conns chan<- mqttConnectInfo) {
	defer conn.Close()
	typ, _, body, err := mqttReadPkt(conn)
	if err != nil || typ != 1 {
		t.Errorf("broker: expected CONNECT, got typ=%d err=%v", typ, err)
		return
	}
	// CONNECT body: 00 04 "MQTT" 04 flags keepalive(2) clientid(2+len) [user] [pass]
	info := mqttConnectInfo{}
	if len(body) >= 10 && body[0] == 0 && body[1] == 4 && string(body[2:6]) == "MQTT" {
		info.proto = "MQTT"
		info.level = body[6]
		info.flags = body[7]
		info.keepalive = int(binary.BigEndian.Uint16(body[8:10]))
		off := 10
		if off+2 <= len(body) {
			clen := int(binary.BigEndian.Uint16(body[off : off+2]))
			off += 2
			if off+clen <= len(body) {
				info.clientID = string(body[off : off+clen])
				off += clen
			}
		}
		if info.flags&128 != 0 && off+2 <= len(body) {
			ulen := int(binary.BigEndian.Uint16(body[off : off+2]))
			off += 2
			if off+ulen <= len(body) {
				info.user = string(body[off : off+ulen])
				off += ulen
			}
		}
		if info.flags&64 != 0 && off+2 <= len(body) {
			plen := int(binary.BigEndian.Uint16(body[off : off+2]))
			off += 2
			if off+plen <= len(body) {
				info.pass = string(body[off : off+plen])
			}
		}
	}
	conns <- info
	mqttWritePkt(conn, 2, 0, []byte{0, conackRC})
	if conackRC != 0 {
		return
	}
	for {
		typ, flags, pbody, err := mqttReadPkt(conn)
		if err != nil {
			return
		}
		switch typ {
		case 3: // PUBLISH
			topic, payload, qos, pid := mqttParsePublish(flags, pbody)
			events <- mqttBrokerEvent{kind: "publish", topic: topic, payload: payload, qos: qos}
			if qos == 1 {
				mqttWritePkt(conn, 4, 0, []byte{byte(pid >> 8), byte(pid)})
			}
			etopic := "test/echo"
			eb := []byte{byte(len(etopic) >> 8), byte(len(etopic))}
			eb = append(eb, []byte(etopic)...)
			eb = append(eb, payload...)
			mqttWritePkt(conn, 3, 0, eb)
		case 8: // SUBSCRIBE: body = pid(2) + [filter(2+len) + qos]...
			pid := binary.BigEndian.Uint16(pbody[0:2])
			flen := int(binary.BigEndian.Uint16(pbody[2:4]))
			filter := string(pbody[4 : 4+flen])
			qos := pbody[4+flen]
			events <- mqttBrokerEvent{kind: "sub", topic: filter, qos: int(qos)}
			mqttWritePkt(conn, 9, 0, []byte{byte(pid >> 8), byte(pid), qos})
		case 10: // UNSUBSCRIBE: body = pid(2) + filter(2+len)...
			pid := binary.BigEndian.Uint16(pbody[0:2])
			flen := int(binary.BigEndian.Uint16(pbody[2:4]))
			filter := string(pbody[4 : 4+flen])
			events <- mqttBrokerEvent{kind: "unsub", topic: filter}
			mqttWritePkt(conn, 11, 0, []byte{byte(pid >> 8), byte(pid)})
		case 12: // PINGREQ
			events <- mqttBrokerEvent{kind: "pingreq"}
			mqttWritePkt(conn, 13, 0, nil)
		case 14: // DISCONNECT
			events <- mqttBrokerEvent{kind: "disconnect"}
			return
		}
	}
}

// mqttServe accepts conns on ln until it closes, running the fake broker on
// each. conns carries each CONNECT's parsed fields back to the test.
func mqttServe(t *testing.T, ln net.Listener, conackRC byte, events chan<- mqttBrokerEvent, conns chan<- mqttConnectInfo) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go mqttFakeBroker(t, conn, conackRC, events, conns)
	}
}

// Full client flow against the fake broker: CONNECT/CONNACK (rc surfaced),
// SUBSCRIBE/SUBACK, QoS 0 + QoS 1 PUBLISH both ways (PUBACK), a keep-alive
// PINGREQ driven by an idle mqtt_next, UNSUBSCRIBE/UNSUBACK, DISCONNECT — and
// the CONNECT packet's wire fields verified broker-side. NUL bytes in the
// payload prove the bytes payload path is NUL-safe.
func TestMQTTProtocol(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	events := make(chan mqttBrokerEvent, 32)
	conns := make(chan mqttConnectInfo, 4)
	go mqttServe(t, ln, 0, events, conns)
	port := ln.Addr().(*net.TCPAddr).Port

	app := `
func main() {
    c, rc, err := mqtt_connect("127.0.0.1", ` + itoa(port) + `, "machin-test", 1, 1, 0, "alice", "s3cret")
    println("connect rc=" + str(rc) + " err=[" + err + "]")
    if rc == 0 {
        g, serr := mqtt_subscribe(c, "test/#", 1)
        println("sub granted=" + str(g) + " err=[" + serr + "]")
        perr := mqtt_publish(c, "test/a", from_hex("0041ff"))
        println("pub0 err=[" + perr + "]")
        topic, payload, nerr := mqtt_next(c, 5000)
        println("next1 topic=" + topic + " hex=" + to_hex(payload) + " err=[" + nerr + "]")
        qerr := mqtt_publish_qos1(c, "test/b", bytes("qos1-data"))
        println("pub1 err=[" + qerr + "]")
        t2, p2, nerr2 := mqtt_next(c, 5000)
        println("next2 topic=" + t2 + " str=" + bytes_str(p2) + " err=[" + nerr2 + "]")
        uerr := mqtt_unsubscribe(c, "test/#")
        println("unsub err=[" + uerr + "]")
        sleep(1200)
        t3, p3, nerr3 := mqtt_next(c, 400)
        println("next3 topic=" + t3 + " err=[" + nerr3 + "]")
        mqtt_close(c)
    }
}`
	out, err := RunCaptured(mqttProg(t, app))
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	for _, want := range []string{
		"connect rc=0 err=[]",
		"sub granted=1 err=[]",
		"pub0 err=[]",
		`next1 topic=test/echo hex=0041ff err=[]`,
		"pub1 err=[]",
		"next2 topic=test/echo str=qos1-data err=[]",
		"unsub err=[]",
		"next3 topic= err=[timeout]",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}

	// broker-side assertions: CONNECT fields + the packet/event sequence
	info := <-conns
	if info.proto != "MQTT" || info.level != 4 {
		t.Fatalf("CONNECT should offer MQTT level 4, got proto=%q level=%d", info.proto, info.level)
	}
	if info.clientID != "machin-test" || info.user != "alice" || info.pass != "s3cret" {
		t.Fatalf("CONNECT credentials wrong: %+v", info)
	}
	if info.keepalive != 1 || info.flags&2 == 0 {
		t.Fatalf("CONNECT flags wrong: keepalive=%d flags=%d", info.keepalive, info.flags)
	}
	seen := map[string]int{}
	deadline := time.Now().Add(3 * time.Second)
	for seen["disconnect"] == 0 && time.Now().Before(deadline) {
		select {
		case ev := <-events:
			seen[ev.kind]++
			if ev.kind == "publish" && ev.qos == 1 && string(ev.payload) != "qos1-data" {
				t.Fatalf("broker saw bad qos1 payload %q", ev.payload)
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	for _, kind := range []string{"sub", "publish", "pingreq", "unsub", "disconnect"} {
		if seen[kind] == 0 {
			t.Fatalf("broker never saw %q (events: %v)", kind, seen)
		}
	}
}

// A broker that refuses the CONNECT with a non-zero CONNACK return code: the
// client surfaces rc verbatim (here 4 = bad username/password) with err="".
func TestMQTTConnackRefused(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	events := make(chan mqttBrokerEvent, 8)
	conns := make(chan mqttConnectInfo, 4)
	go mqttServe(t, ln, 4, events, conns)
	port := ln.Addr().(*net.TCPAddr).Port

	app := `
func main() {
    c, rc, err := mqtt_connect("127.0.0.1", ` + itoa(port) + `, "machin", 30, 1, 0, "", "")
    println("connect rc=" + str(rc) + " err=[" + err + "]")
    mqtt_close(c)
}`
	out, err := RunCaptured(mqttProg(t, app))
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "connect rc=4 err=[]") {
		t.Fatalf("expected the broker's rc=4 surfaced, got:\n%s", out)
	}
}
