package main

import (
	"strings"
	"testing"
)

// ETag helpers: etag() is the content's SHA-256 hex, etag_bytes() the
// binary-safe variant, if_none_match() understands lists, W/ prefixes and "*",
// with_etag() sets res.etag + the quoted ETag header, and not_modified() is a
// 304 carrying the tag.
func TestMachwebEtagHelpers(t *testing.T) {
	app := `
func mkreq( inm) (req) {
    req = parse_request("GET / HTTP/1.1\r\nHost: x\r\nIf-None-Match: " + inm + "\r\n\r\n")
}
func main() {
    t1 := etag("hello")
    println("etag_len=" + str(len(t1)))
    println("etag_hex=" + t1)
    println("etag_bytes_len=" + str(len(etag_bytes(from_hex("0011ff00")))))
    println("match_exact=" + str(if_none_match(mkreq("\"" + t1 + "\""), t1)))
    println("match_list=" + str(if_none_match(mkreq("\"other\", W/\"" + t1 + "\""), t1)))
    println("match_star=" + str(if_none_match(mkreq("*"), t1)))
    println("match_miss=" + str(if_none_match(mkreq("\"nope\""), t1)))
    println("match_empty=" + str(if_none_match(mkreq(""), t1)))
    r := with_etag(ok_html("<h1>"), "v1")
    println("etag_field=" + r.etag)
    println("etag_hdr=" + r.extra[len(r.extra) - 1])
    println("etag_bad=" + str(with_etag(ok_text("x"), "a\"b").refused))
    nm := not_modified("v1")
    println("nm_status=" + nm.status + " etag=" + nm.etag)
    pre, st := etag_precondition(mkreq("\"v1\""), r)
    println("pre304=" + st + "|" + pre)
    pre2, st2 := etag_precondition(mkreq("\"other\""), r)
    println("pre_miss=[" + pre2 + "]" + st2)
}`
	out, err := RunCaptured(machwebProg(t, app))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, want := range []string{
		"etag_len=64",
		// sha256("hello")
		"etag_hex=2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824",
		"etag_bytes_len=64",
		"match_exact=1",
		"match_list=1", // second list member, weak W/ prefix
		"match_star=1",
		"match_miss=0",
		"match_empty=0",
		"etag_field=v1",
		`etag_hdr=ETag: "v1"`,
		"etag_bad=with_etag", // a '"' in the tag refuses the response
		"nm_status=304 Not Modified etag=v1",
		"pre304=304 Not Modified|HTTP/1.1 304 Not Modified\r\nETag: \"v1\"\r\nConnection: close\r\n\r\n",
		"pre_miss=[]",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// End-to-end conditional GET over the socket: a with_etag response carries the
// ETag header; a matching If-None-Match gets a 304 with no body; a non-GET
// method gets 412.
func TestMachwebEtag304(t *testing.T) {
	app := loopbackHelpers + `
func serve_all(srv, handler) {
    for {
        conn := accept(srv)
        go machweb_handle(conn, handler)
    }
}
func handle(req) (res) {
    tag := etag("hello")
    if if_none_match(req, tag) == 1 {
        res = not_modified(tag)
        return
    }
    res = with_etag(ok_html("<h1>hi</h1>"), tag)
}
func main() {
    port := 18241
    srv := listen(port)
    if srv < 0 { println("listen-failed")  return }
    go serve_all(srv, func(req) { return handle(req) })
    sleep(50)
    tag := etag("hello")
    c := dial("127.0.0.1", port)
    if c < 0 { println("dial-failed")  return }
    write(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
    r1 := read_all(c)
    close(c)
    sleep(20)
    c2 := dial("127.0.0.1", port)
    write(c2, "GET / HTTP/1.1\r\nHost: x\r\nIf-None-Match: \"" + tag + "\"\r\n\r\n")
    r2 := read_all(c2)
    close(c2)
    sleep(20)
    c3 := dial("127.0.0.1", port)
    write(c3, "POST / HTTP/1.1\r\nHost: x\r\nIf-None-Match: \"" + tag + "\"\r\nContent-Length: 0\r\n\r\n")
    r3 := read_all(c3)
    close(c3)
    println("R1<" + r1 + ">")
    println("R2<" + r2 + ">")
    println("R3<" + r3 + ">")
}`
	out, err := RunCaptured(machwebProg(t, app))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if strings.Contains(out, "listen-failed") || strings.Contains(out, "dial-failed") {
		t.Fatalf("loopback setup failed:\n%s", out)
	}
	if !strings.Contains(out, "200 OK") || !strings.Contains(out, "ETag: \""+etagSHA256Hello+"\"") || !strings.Contains(out, "<h1>hi</h1>") {
		t.Fatalf("first request should be a 200 carrying the ETag; got:\n%s", out)
	}
	if !strings.Contains(out, "HTTP/1.1 304 Not Modified\r\nETag: \""+etagSHA256Hello+"\"\r\nConnection: close\r\n\r\n") {
		t.Fatalf("matching If-None-Match should get a bare 304 + ETag; got:\n%s", out)
	}
	if !strings.Contains(out, "HTTP/1.1 412 Precondition Failed") {
		t.Fatalf("If-None-Match on POST should get 412; got:\n%s", out)
	}
}

const etagSHA256Hello = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"

// The response cache: store/lookup round-trip preserves the whole response
// (status, ctype, body, binary body, etag, cookies, extra headers), hits skip
// the render, invalidation and clear work, the cap refuses new keys only, and
// stream/refused responses are not stored.
func TestMachwebResponseCache(t *testing.T) {
	app := `
func main() {
    cache_init(2)
    r := ok_html("page")
    r = with_etag(r, "v1")
    r = with_header(r, "X-Extra", "yes")
    r = set_cookie(r, "sid", "abc")
    s1 := cache_store("a", r)
    s2 := cache_store("b", ok_text("b"))
    s3 := cache_store("c", ok_text("c"))
    println("stores=" + str(s1) + str(s2) + str(s3) + " len=" + str(cache_len()))
    h, ok := cache_lookup("a")
    println("hit=" + str(ok) + " status=" + h.status + " ctype=" + h.ctype + " body=" + h.body + " etag=" + h.etag)
    println("hdrs=" + str(len(h.extra)) + ":" + h.extra[0] + "|" + h.extra[1] + " cookies=" + str(len(h.cookies)))
    h2, ok2 := cache_lookup("c")
    println("cap_miss=" + str(ok2))
    s4 := cache_store("b", ok_text("b2"))
    println("update=" + str(s4))
    hb, _ := cache_lookup("b")
    println("updated_body=" + hb.body)
    g := cache_invalidate("a")
    println("gone=" + str(g) + " len=" + str(cache_len()))
    _, ok5 := cache_lookup("a")
    println("after_inv=" + str(ok5))
    st := stream_response("200 OK", "text/plain", func(conn) { w := write(conn, "x") })
    s5 := cache_store("s", st)
    println("stream_refused=" + str(s5))
    bad := with_header(ok_text("x"), "Bad\nName", "1")
    s6 := cache_store("bad", bad)
    println("refused_refused=" + str(s6))
    bin := ok_bytes("application/octet-stream", from_hex("00ff0042"))
    s7 := cache_store("bin", bin)
    hb2, ok7 := cache_lookup("bin")
    println("bin=" + str(s7) + str(ok7) + str(hb2.is_bin) + " len=" + str(len(hb2.bin)) + " hex=" + to_hex(hb2.bin))
    cache_clear()
    println("cleared=" + str(cache_len()))
}`
	out, err := RunCaptured(machwebProg(t, app))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, want := range []string{
		"stores=110 len=2", // cap=2: third NEW key refused
		"hit=1 status=200 OK ctype=text/html; charset=utf-8 body=page etag=v1",
		`hdrs=2:ETag: "v1"|X-Extra: yes cookies=1`,
		"cap_miss=0",   // "c" never stored (at cap)
		"update=1",     // existing key still updates at cap
		"updated_body=b2",
		"gone=1 len=1",
		"after_inv=0",
		"stream_refused=0",
		"refused_refused=0",
		"bin=111 len=4 hex=00ff0042", // binary body round-trips NUL-safe
		"cleared=0",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}
