# machweb — a tiny backend framework for MFL

`machweb` is a minimal web framework **written in MFL**. You compose it ahead of
your app and compile the result to a native binary — your backend is a single
self-contained executable with no runtime dependencies.

## Hello, server

`app.src`:

```go
func main() {
    serve(48080, func(req) {
        if req.path == "/" {
            return ok_text("hello from machweb")
        }
        return not_found()
    })
}
```

Compose with the framework, compile, run:

```sh
machin encode framework/machweb.src app.src > app.mfl
machin run app.mfl
# or: ./framework/run.sh app.src
```

`machin encode` accepts multiple source files and concatenates them, so the
framework's functions and yours end up in **one shared global namespace** — not
two separate modules. If your app defines a function or type with the same name
as one machweb already defines (`route`, `param`, `serve`, `dispatch`,
`Request`, `Response`, …), that's a name collision, not a shadow: `machin
check`/`build`/`run` reject it with a `duplicate function`/`duplicate type`
error (#88). Pick a different name for your app-level declaration.

## API

A handler is a closure `func(Request) Response`. `serve(port, handler)` runs the
server, dispatching every request to it in its own goroutine (whose memory is
reclaimed when the response is sent).

**Request** — `req.method`, `req.path`, `req.body`, and `header(req, name)` for a
request header (case-insensitive; `""` if absent — handy for `Authorization`).
The full request body is
read before dispatch (it keeps reading until `Content-Length` bytes arrive, so a
`POST` whose body lands in a later TCP segment than its headers — as browsers
often send — still parses).

**Response builders:**

| Builder | Status / type |
|---------|---------------|
| `ok_text(body)` | 200, `text/plain` |
| `ok_html(body)` | 200, `text/html` |
| `ok_json(body)` | 200, `application/json` |
| `created(body)` | 201, `application/json` |
| `bad_request(msg)` | 400, `text/plain` |
| `not_found()` | 404, `text/plain` |

**Helpers:**

- `param(path, prefix)` — the path segment after a prefix, e.g.
  `param("/users/42", "/users/") == "42"`.
- `json(x)` / `parse(s, T{})` — serialize / parse JSON (built into machin).

## Map-based router

For exact `METHOD PATH` matching, register handlers on a router (a
`map[string]func`) and serve it:

```go
func main() {
    r := new_router()
    route(r, "GET",  "/",          func(req) { return ok_text("home") })
    route(r, "GET",  "/api/todos", func(req) { return ok_json(json(todos())) })
    route(r, "POST", "/api/echo",  func(req) { return ok_json(req.body) })
    serve_router(48080, r)
}
```

Unmatched method+path combinations return `404` automatically. See
`framework/router_app.src`. (For dynamic segments like `/hello/<name>`, use the
plain `serve(port, handler)` form with `param`.)

## Example

`example.src` is a small JSON todo API. Run it:

```sh
./framework/run.sh framework/example.src
curl localhost:48080/
curl localhost:48080/api/todos
curl localhost:48080/hello/machine
curl -X POST -d '{"id":9,"title":"posted","done":true}' localhost:48080/api/echo
```

Because the whole thing compiles to native code, the request path is just C: no
interpreter, no allocations beyond the per-request arena.

---

## Also here: `flags.src` — a CLI flag parser

[`flags.src`](flags.src) is a small command-line flag parser, composed the same
way (`machin encode framework/flags.src yourtool.src > app.mfl`). It handles
short/long flags, the `=` and space value forms, bool flags, defaults,
positionals, and an auto `--help`:

```go
fs := new_flags("mytool")
fs = flag_str(fs, "out", "o", "-", "output file")
fs = flag_int(fs, "count", "c", "1", "how many")
fs = flag_bool(fs, "verbose", "v", "chatty output")
fs = parse_flags(fs, args())
if flag_on(fs, "help") { println(flag_usage(fs))  return }
n := flag_int_val(fs, "count")   // typed getters
rest := flag_args(fs)            // positionals
```

The value store uses maps (reference types) so updates survive the `Flags`
struct being passed by value. The
[machin-http](https://github.com/javimosch/machin-http) tool is built on it.

## MongoDB client (`bson.src` + `mongo.src`)

A pure-MFL MongoDB client (OP_MSG, SCRAM-SHA-256). Compose `bson.src` then `mongo.src`
ahead of your app. Plain TCP only: no TLS, SRV, replica sets or transactions. SCRAM-SHA-256
needs a user created with that mechanism (`mechanisms: ["SCRAM-SHA-256"]`). Tested against
MongoDB 4.2 (wire 8) and 7.x; a standalone server has no transactions, so use single-document
writes.

Connection-level functions take `c` (from `mongo_open` / `mongo_acquire`); each has a
default-connection twin `mongo_*` without `c`. Documents, filters, sorts and updates are
finished BSON docs (`bson_finish(bson_str(bson_new(), "k", "v"))`); replies are JSON strings.

| function | does |
|---|---|
| `mins(c,db,coll,doc) (ok)` / `minserr` | insert one; `minserr` returns the error text |
| `mfind(c,db,coll,filter)`, `mfindall`, `mfindid` | find (follows `getMore`) |
| `mfindx(c,db,coll,filter,sort,limit) (docs)` / `mfindx_err` | find with a sort doc and a limit (0 = all) |
| `mupdate(c,db,coll,filter,update,upsert) (n)` / `mupdate_err (n, err)` | ONE update statement; n = matched + upserted, -1 on a server error |
| `mindex(c,db,coll,name,keys,unique) (ok)` / `mindex_err` | `createIndexes`; an identical existing index is success |
| `mserver(c) (maxWire, version)` | `isMaster` + `buildInfo`; `0`/`""` when refused (wire 8 = 4.2) |
| `mauth_err(c,authdb,user,pw)` | SCRAM login, returns the error text (`18: Authentication failed.`) |
| `mongo_errtext(reply)`, `mongo_errcode(text)` | `"<code>: <errmsg>"` for `ok:0` / `writeErrors` / `writeConcernError`; `11000` = duplicate key |

```go
// idempotent insert: running it twice leaves ONE document
soi := bson_finish(bson_subdoc(bson_new(), "$setOnInsert", bson_finish(bson_str(bson_new(), "v", "1"))))
mupdate(c, "db", "items", bson_finish(bson_str(bson_new(), "_id", "a")), soi, 1)

// compare-and-swap on a revision: n == 1 you won, n == 0 you lost the race
f := bson_finish(bson_i32(bson_str(bson_new(), "_id", "a"), "rev", 3))
u := bson_finish(bson_subdoc(bson_new(), "$inc", bson_finish(bson_i32(bson_new(), "rev", 1))))
n := mupdate(c, "db", "items", f, u, 0)

// duplicate key vs other failures
err := minserr(c, "db", "items", doc)
if mongo_errcode(err) == 11000 { /* already there */ }
```

Pure tests: `machin test framework/bson.src framework/mongo.src framework/tests/mongo_test.src`.
Live checks (throwaway server only): `MACHIN_MONGO_TEST=1 go test -run TestMongoStore`.
