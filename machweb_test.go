package main

import (
	"os"
	"strings"
	"testing"
)

// machwebProg composes framework/machweb.src (the server framework) with a test
// app and parses it. machweb has no extern block — its net builtins (listen/accept/
// read/write) compile but are only reached from serve(), which the tests never call,
// so the pure request/response/router logic runs natively under RunCaptured.
func machwebProg(t *testing.T, app string) *Program {
	t.Helper()
	data, err := os.ReadFile("framework/machweb.src")
	if err != nil {
		t.Skip("framework/machweb.src not found")
	}
	prog, perr := progFromSrcErr(string(data) + app)
	if perr != nil {
		t.Fatalf("parse: %v", perr)
	}
	return prog
}

// parse_request must split the request line, extract the body after the blank line,
// and build a lowercased header map; header() is case-insensitive and "" when absent;
// param() returns the path segment after a prefix.
func TestMachwebParseRequest(t *testing.T) {
	app := `
func main() {
    raw := "POST /users/42 HTTP/1.1\r\nHost: ex\r\nContent-Type: application/json\r\nContent-Length: 7\r\n\r\n{\"a\":1}"
    req := parse_request(raw)
    println("method=" + req.method)
    println("path=" + req.path)
    println("body=" + req.body)
    println("ctype=" + header(req, "Content-Type"))
    println("clen=" + header(req, "content-length"))
    println("host=" + header(req, "HOST"))
    println("missing=[" + header(req, "X-Nope") + "]")
    println("param=" + param(req.path, "/users/"))
    println("noprefix=[" + param(req.path, "/posts/") + "]")
}`
	out, err := RunCaptured(machwebProg(t, app))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, want := range []string{
		"method=POST", "path=/users/42", "body={\"a\":1}",
		"ctype=application/json", // header name is case-insensitive
		"clen=7",
		"host=ex",
		"missing=[]",  // absent header -> ""
		"param=42",    // segment after the prefix
		"noprefix=[]", // prefix that doesn't match -> ""
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// content_length reads the Content-Length value from a header block (and is 0 when
// the header is absent) — this is what read_request uses to wait for a full body.
func TestMachwebContentLength(t *testing.T) {
	app := `
func main() {
    println("a=" + str(content_length("GET / HTTP/1.1\r\nContent-Length: 42\r\nHost: x\r\n")))
    println("b=" + str(content_length("GET / HTTP/1.1\r\nHost: x\r\n")))
    println("c=" + str(content_length("POST / HTTP/1.1\r\ncontent-length: 5\r\n")))
}`
	out, err := RunCaptured(machwebProg(t, app))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, want := range []string{"a=42", "b=0", "c=5"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// The response builders set the right status line and content type, and is_bin=0
// for text bodies (so machweb_handle writes the text path, not the bytes path).
func TestMachwebResponseBuilders(t *testing.T) {
	app := `
func main() {
    j := ok_json("[]")
    println("json=" + j.status + "|" + j.ctype + "|" + str(j.is_bin))
    h := ok_html("<h1>")
    println("html=" + h.ctype)
    println("nf=" + not_found().status)
    b := bad_request("nope")
    println("bad=" + b.status + "|" + b.body)
    println("created=" + created("{}").status)
}`
	out, err := RunCaptured(machwebProg(t, app))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, want := range []string{
		"json=200 OK|application/json|0",
		"html=text/html; charset=utf-8",
		"nf=404 Not Found",
		"bad=400 Bad Request|nope",
		"created=201 Created",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// Cookies: parse named values from the request's Cookie header. Signed sessions:
// value + HMAC tag; verify accepts the intact cookie and rejects a tampered tag or
// the wrong secret — the client can read the value but cannot forge it.
func TestMachwebCookiesAndSessions(t *testing.T) {
	app := `
func main() {
    req := parse_request("GET / HTTP/1.1\r\nCookie: sid=abc; theme=dark\r\n\r\n")
    println("sid=" + cookie(req, "sid"))
    println("theme=" + cookie(req, "theme"))
    println("missing=[" + cookie(req, "nope") + "]")
    signed := session_sign("k", "user:42")
    v, ok := session_verify("k", signed)
    println("verify=" + v + ":" + str(ok))
    bad := substr(signed, 0, len(signed) - 1) + "0"
    _, t2 := session_verify("k", bad)
    println("tampered=" + str(t2))
    _, w := session_verify("wrong", signed)
    println("wrongsecret=" + str(w))
    // a Set-Cookie line carries the signed value + safe attributes
    r := set_session(ok_html("x"), "k", "sid", "user:42")
    println("setcookie=" + cookie_lines(r))
}`
	out, err := RunCaptured(machwebProg(t, app))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, want := range []string{
		"sid=abc", "theme=dark", "missing=[]",
		"verify=user:42:1",                   // intact cookie verifies, value recovered
		"tampered=0",                         // a flipped tag byte fails
		"wrongsecret=0",                      // a different secret fails
		"setcookie=Set-Cookie: sid=user:42.", // signed value embeds the cleartext
		"HttpOnly; SameSite=Lax",             // safe defaults
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// The map-based router dispatches "METHOD PATH" to its handler closure and falls
// back to 404 for an unregistered route.
func TestMachwebRouterDispatch(t *testing.T) {
	app := `
func mkreq(method, path) (r) { r = Request{method: method, path: path, body: "", headers: make(map[string]string)} }
func main() {
    r := new_router()
    route(r, "GET", "/", func(req) { return ok_text("home") })
    route(r, "GET", "/users", func(req) { return ok_json("[1,2]") })
    route(r, "POST", "/users", func(req) { return created("{}") })
    println("get_root=" + dispatch(r, mkreq("GET", "/")).body)
    println("get_users=" + dispatch(r, mkreq("GET", "/users")).body)
    println("post_users=" + dispatch(r, mkreq("POST", "/users")).status)
    println("unknown=" + dispatch(r, mkreq("DELETE", "/x")).status)
    println("wrong_method=" + dispatch(r, mkreq("PUT", "/users")).status)
}`
	out, err := RunCaptured(machwebProg(t, app))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, want := range []string{
		"get_root=home",
		"get_users=[1,2]",
		"post_users=201 Created", // method is part of the key
		"unknown=404 Not Found",
		"wrong_method=404 Not Found", // GET /users registered, PUT /users is not
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// ETag / conditional GET (opt-in): etag_tag builds a quoted strong tag from a
// content hash; etag() adds the ETag header and answers 304 — empty body, tag
// kept — when If-None-Match matches exactly, weakly (W/), in a list, or via
// "*"; a non-match stays 200. Re-tagging replaces the header (no duplicate),
// and a stream response is tagged but never 304'd.
func TestMachwebETag(t *testing.T) {
	app := `
func mkreq(inm) (r) {
    raw := "GET /page HTTP/1.1\r\nHost: ex\r\n"
    if inm != "" { raw = raw + "If-None-Match: " + inm + "\r\n" }
    raw = raw + "\r\n"
    r = parse_request(raw)
}
func main() {
    body := "<h1>hi</h1>"
    tag := etag_tag(body)
    println("taglen=" + str(len(tag)))
    println("tagq=" + str(charat(tag, 0)) + str(charat(tag, len(tag) - 1)))
    println("det=" + str(etag_tag(body) == tag))
    println("diff=" + str(etag_tag("other") != tag))
    res := etag(mkreq(""), ok_html(body), tag)
    println("plain=" + res.status + "|" + res.body)
    println("hdr=" + join(res.extra, ";"))
    res2 := etag(mkreq(tag), ok_html(body), tag)
    println("match=" + res2.status + "|body=[" + res2.body + "]")
    println("matchhdr=" + join(res2.extra, ";"))
    println("weak=" + etag(mkreq("W/" + tag), ok_html(body), tag).status)
    println("list=" + etag(mkreq("\"other\", " + tag), ok_html(body), tag).status)
    println("star=" + etag(mkreq("*"), ok_html(body), tag).status)
    println("miss=" + etag(mkreq("\"deadbeef\""), ok_html(body), tag).status)
    // with_etag alone tags without answering 304
    println("withonly=" + with_etag(ok_html(body), tag).status)
    // re-tagging a tagged response keeps exactly one ETag header
    twice := etag(mkreq(""), etag(mkreq(""), ok_html(body), tag), tag)
    n := 0
    for _, e := range twice.extra { if has_prefix(e, "ETag:") { n = n + 1 } }
    println("etagcount=" + str(n))
    // binary bodies tag via etag_tag_bytes and 304 the same way
    bb := from_hex("610062")
    tb := etag_tag_bytes(bb)
    rb := etag(mkreq(tb), ok_bytes("application/octet-stream", bb), tb)
    println("bin=" + rb.status + "|" + str(rb.is_bin))
    // a stream response keeps its tag but is never answered 304
    rs := etag(mkreq(tag), sse(func(conn) {}), tag)
    println("stream=" + rs.status + "|" + str(rs.is_stream))
}`
	out, err := RunCaptured(machwebProg(t, app))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, want := range []string{
		"taglen=66",             // '"' + 64 hex + '"'
		"tagq=\"\"",             // quoted entity-tag
		"det=true", "diff=true", // content hash is deterministic + sensitive
		"plain=200 OK|<h1>hi</h1>",
		"hdr=ETag: \"", // 200 carries the ETag header
		"match=304 Not Modified|body=[]",
		"matchhdr=ETag: \"", // 304 keeps the validator
		"weak=304 Not Modified",
		"list=304 Not Modified",
		"star=304 Not Modified",
		"miss=200 OK",
		"withonly=200 OK",
		"etagcount=1",            // re-tagging replaces, never duplicates
		"bin=304 Not Modified|0", // binary body -> 304 clears is_bin
		"stream=200 OK|1",        // stream tagged, never 304'd
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// In-memory response cache (opt-in, actor-owned): set/get round-trips a full
// Response (status, body, cookies, extra headers, NUL-safe binary bodies);
// miss/del/ttl-expiry/size/clear behave; stream + refused responses aren't
// stored; concurrent workers see no corruption; without cache_init() gets
// miss and sets drop without hanging.
func TestMachwebResponseCache(t *testing.T) {
	app := `
func cworker(id, done) {
    i := 0
    while i < 10 {
        k := "k" + str(id) + "-" + str(i)
        cache_set(k, ok_text("v" + str(id) + "-" + str(i)))
        i = i + 1
    }
    i = 0
    while i < 10 {
        k := "k" + str(id) + "-" + str(i)
        c, hit := cache_get(k)
        if hit == 1 && c.body != "v" + str(id) + "-" + str(i) { println("CORRUPT " + k) }
        i = i + 1
    }
    done <- id
}
func main() {
    // uninitialized: gets miss, sets drop, size 0 — no hang
    _, h0 := cache_get("/none")
    println("uninit=" + str(h0) + "|" + str(cache_size()))
    cache_set("/none", ok_text("x"))
    println("uninit2=" + str(cache_size()))
    set_cache_max(64)
    cache_init()
    res := ok_html("<p>v1</p>")
    res = set_cookie(res, "k", "v")
    res = with_header(res, "X-Test", "yes")
    cache_set("/a", res)
    c, hit := cache_get("/a")
    println("hit=" + str(hit) + "|" + c.status + "|" + c.body)
    println("hdrs=" + cookie_lines(c))
    _, hmiss := cache_get("/b")
    println("miss=" + str(hmiss))
    cache_del("/a")
    _, hdel := cache_get("/a")
    println("del=" + str(hdel))
    cache_set_ttl("/t", ok_text("ttl"), 40)
    _, httl := cache_get("/t")
    println("ttl1=" + str(httl))
    sleep(80)
    _, httl2 := cache_get("/t")
    println("ttl2=" + str(httl2))
    cache_set("/x", ok_text("x"))
    println("size=" + str(cache_size()))
    cache_set("/s", sse(func(conn) {}))
    _, hs := cache_get("/s")
    println("stream=" + str(hs))
    bad := with_header(ok_text("b"), "bad:name", "v")
    cache_set("/r", bad)
    _, hr := cache_get("/r")
    println("refused=" + str(hr))
    bb := from_hex("610062")
    cache_set("/bin", ok_bytes("application/octet-stream", bb))
    cb, hb := cache_get("/bin")
    println("bin=" + str(hb) + "|" + str(cb.is_bin) + "|" + str(len(cb.bin)) + "|" + str(byte_at(cb.bin, 1)))
    done := make(chan int)
    go cworker(0, done)
    go cworker(1, done)
    go cworker(2, done)
    go cworker(3, done)
    i := 0
    while i < 4 { <-done  i = i + 1 }
    println("workers done, size=" + str(cache_size()))
    cache_clear()
    println("size2=" + str(cache_size()))
}`
	out, err := RunCaptured(machwebProg(t, app))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if strings.Contains(out, "CORRUPT") {
		t.Fatalf("concurrent cache reads returned wrong bodies:\n%s", out)
	}
	for _, want := range []string{
		"uninit=0|0", // get misses + size 0 before cache_init
		"uninit2=0",  // set before cache_init drops silently
		"hit=1|200 OK|<p>v1</p>",
		"hdrs=Set-Cookie: k=v; Path=/; HttpOnly; SameSite=Lax",
		"X-Test: yes", // extra headers round-trip too
		"miss=0",
		"del=0",
		"ttl1=1",
		"ttl2=0",                // expired entry misses (and is reaped)
		"size=1",                // only "/x" survives: /a del'd, /t expired
		"stream=0",              // stream responses are not stored
		"refused=0",             // refused responses are not stored
		"bin=1|1|3|0",           // binary body: is_bin kept, NUL byte intact
		"workers done, size=42", // /x + /bin + 40 worker keys
		"size2=0",               // cache_clear drops everything
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// The cache's share-by-communicating design must stay race- and
// deadlock-clean under `machin check`: the entry map has exactly one accessor
// (the actor goroutine) and handlers synchronize through channels only. This
// pins the property the whole design rests on — a regression here means a
// handler is touching cache_map directly.
func TestMachwebCacheRaceClean(t *testing.T) {
	data, err := os.ReadFile("framework/machweb.src")
	if err != nil {
		t.Skip("framework/machweb.src not found")
	}
	app := `
func handle(req) (res) {
    key := req.method + " " + req.path
    c, hit := cache_get(key)
    if hit == 1 {
        res = etag(req, c, etag_tag(c.body))
        return
    }
    res = ok_html("<h1>page</h1>")
    res = etag(req, res, etag_tag(res.body))
    cache_set(key, res)
    return
}
func main() {
    set_cache_max(128)
    cache_init()
    serve(0, func(req) { return handle(req) })
}`
	prog, perr := progFromSrcErr(string(data) + app)
	if perr != nil {
		t.Fatalf("parse: %v", perr)
	}
	c, cerr := Check(prog)
	if cerr != nil {
		t.Fatalf("typecheck: %v", cerr)
	}
	for _, rf := range detectRaces(prog, c) {
		t.Fatalf("data race in cache/etag app: %s on `%s` in %s(): %s",
			rf.Kind, rf.Root, rf.Decl, strings.Join(rf.Writers, " || "))
	}
	for _, df := range detectDeadlocks(prog, c) {
		t.Fatalf("deadlock finding in cache/etag app: %+v", df)
	}
}
