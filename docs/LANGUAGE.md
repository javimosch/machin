# MFL Language Reference

MFL (Machine-First Language) is a statically-typed, Go-flavored language shaped
for machine authoring: minimal syntax, no type annotations, one canonical
function per line. Its on-disk form is plain canonical text. It compiles to
native code through C (`cc -O2`).

This document describes the surface syntax — which is exactly what a `.mfl` file
contains, one normalized declaration per line.

> For the complete, version-exact surface (every keyword and builtin with
> signatures, idioms, gotchas), run `machin guide` (`--text` for prose) — it is
> generated from the compiler's own catalog and cannot drift. This tour is a
> readable companion.

---

## Source form

A `.mfl` file is a sequence of declarations:

- **One function (or type) per line.** Each non-blank line is one `func ...` or
  `type ...`, normalized to a single line.
- **A blank line separates declarations.**
- The source is plain canonical text — greppable and diffable. You author intent
  and let agents write the code; nothing is hidden behind an encoding.

```bash
# It is just text — read or grep it directly:
cat examples/demo.mfl
grep -l fizzbuzz examples/*.mfl
```

A dense base64 "packed" form is available for distribution via `machin pack`;
`machin run` reads either form.

### Authoring: `machin encode`

You don't hand-write canonical `.mfl` — you author readable, Go-like text in a
`.src` file (loose whitespace, comments, multiple declarations however you
like to lay them out) and run:

```bash
machin encode file1.src file2.src ... > program.mfl
```

`encode` concatenates the given `.src` files in order (so a shared module can
precede an app-specific file), splits the combined text into per-function
blocks, strips comments, and normalizes each block to the single-line
canonical form described above. The result is parsed and type-checked before
it is printed — `encode` fails loudly on a type error rather than emitting a
broken `.mfl`. To canonicalize a single library file of a larger program, use
`machin encode --no-check lib.src` (text only: no parse, no typecheck).

`framework/` is a worked example of this workflow: `framework/run.sh` builds
an app's `.mfl` with exactly this pattern —
`./machin encode framework/machweb.src "$app" > framework/app.mfl` — layering
an app's `.src` on top of the shared `machweb.src` framework module.

---

## Types

Types are inferred by unification — there are **no type annotations**.

| Type       | Literals / construction           | Notes                                  |
|------------|------------------------------------|-----------------------------------------|
| `int`      | `0`, `42`, `-7`                | 64-bit signed integer                  |
| `float`    | `3.14`, `0.5`                  | double-precision                       |
| `string`   | `"hello"`                      | concatenate with `+`                   |
| `bool`     | `true`, `false`                | produced by comparisons                |
| `[]T`      | `[]int{}`, `[]int{1, 2, 3}`    | grow with `append`, index with `xs[i]`; see [Slices](#slices) |
| `map[K]V`  | `map[string]int{}`            | keyed lookup with `m[k]`; see [Maps](#maps) |
| `chan T`   | `make(chan int)`               | typed channel for goroutine communication; see [Concurrency](#concurrency) |
| `func`     | `func(x) { return x + 1 }`     | function values / closures; see [Functions as values](#functions-as-values-closures) |
| `struct`   | `type Point struct { x int; y int }` | named record type; see [Structs](#structs) |
| `bytes`    | `bytes("hi")`, `from_hex("ff00")` | NUL-safe binary buffer; `len(b)` counts raw bytes; `println(b)` prints hex; strings truncate at NUL, bytes do not |

Each value's type is determined by how it is used; mixing incompatible types is
a **compile-time error**, not a runtime surprise.

> **`nil` is reserved but not usable.** It is a keyword and parses as a literal
> expression, but it is rejected with a type-check error wherever it appears —
> no value type accepts it yet. Don't reach for it as an empty/optional value —
> use a type's zero value instead (see the zero-value column of each section
> below, e.g. `[]int{}` for an empty slice, `make(map[K]V)` for an empty map).
> See `SPEC.md` §16.

---

## Functions

```go
func add(a, b) { return a + b }

func main() { println(add(2, 3)) }
```

- Parameters are untyped in the surface syntax; their types are inferred from
  use at call sites.
- The last parameter may be **variadic** (`name...`): it collects the trailing
  arguments into a slice. Call it with extra args (`sum(1, 2, 3)`) or spread a
  slice (`sum(xs...)`). See `examples/complex/variadic.mfl`.
- `main` is the program entry point.
- A function returning a value uses `return expr`; a function used only for its
  side effects may omit `return`.

---

## Variables

```go
x := 10      // declare + infer type
var y = 5    // same: declare + infer type
x = x + 1    // reassign (type must match)
```

- `:=` declares a new variable and infers its type from the initializer.
- `var name = expr` is equivalent to `:=` — it also declares a new variable
  and infers its type from the initializer. See `SPEC.md` §5.3 and
  `examples/basic/variables.mfl`.
- `=` reassigns an existing variable.

---

## Generics

There is no generic syntax — functions are **implicitly generic**. Because types
are inferred, a function places no constraint on its parameters beyond how it
uses them, so the same source function works at many types:

```go
func id(x) { return x }
func third(xs) { return xs[2] }

func main() {
    println(id(42), id("hello"), id(3.14))          // int, string, float
    println(third([]int{1, 2, 3}), third([]string{"a", "b", "c"}))
}
```

Each call is compiled by **monomorphization**: the compiler stamps out one
specialized C function per concrete call-site signature (deduplicated), so there
is no boxing and no runtime cost — `id` above becomes three native functions.
Recursion is monomorphic (a function is one concrete type within a single
instantiation).

---

## Functions as values (closures)

Functions are values. A `func(params) { ... }` literal is an expression you can
store, pass, return, and call. A literal **captures** variables from the
enclosing scope (by reference — mutable captured state, Go semantics):

```go
func adder(n) {
    return func(x) { return x + n }   // captures n
}

func map_slice(xs, f) {               // higher-order function
    out := []int{}
    for _, v := range xs {
        out = append(out, f(v))
    }
    return out
}

func main() {
    inc := adder(1)
    println(inc(5))                                   // 6
    doubled := map_slice([]int{1, 2, 3}, func(x) { return x * 2 })
    sum := func(a, b) { return a + b }(2, 3)          // call a literal directly
}
```

- Function values are compiled by closure conversion (lambda-lifting): each
  literal becomes a top-level function plus a captured environment.
- Capture is **by reference** — a closure shares the captured variables with
  the enclosing scope; later changes to them (by either side) are visible to
  the closure. See `examples/complex/counter.mfl` for a closure that mutates
  a captured counter across calls.
- A function value holds a single return value (or none).
- A top-level function's name is a value too: `map_slice(xs, double)` is short
  for `map_slice(xs, func(a) { return double(a) })`. A variable of the same name
  wins. Builtins, externs, variadic and multi-return functions, and global
  initializers still need the literal.

---

## Multiple return values

A function may return more than one value, and a call destructures across names:

```go
func divmod(a, b) { return a / b, a % b }

func lookup(m, k) { return m[k], has(m, k) }   // Go-style (value, ok)

func main() {
    q, r := divmod(17, 5)        // 3, 2
    v, ok := lookup(m, "x")      // comma-ok
    _, rem := divmod(20, 6)      // _ ignores a value
    a, b = b, a                  // parallel assignment (swap)
}
```

- The number of returned values is fixed per function (from its `return`s).
- A multi-value call may only appear as the sole right-hand side of a
  multi-assignment — not nested in another expression.
- `a, b = e1, e2` evaluates both right-hand sides before assigning. Use `_` to
  discard a value.

Return values may also be **named** in the signature. Named returns are
zero-initialized locals; a bare `return` (or falling off the end) yields them:

```go
func divmod(a, b) (q, r) {
    q = a / b
    r = a % b
    return
}
```

See `examples/complex/multi_return.mfl` and `examples/complex/named_returns.mfl`.

---

## Control flow

```go
if n % 15 == 0 { println("FizzBuzz") } else if n % 3 == 0 { println("Fizz") } else { println(n) }

while i <= n { acc = acc * i  i = i + 1 }

for i < len(xs) { total = total + xs[i]  i = i + 1 }

for i, v := range xs { total = total + v }       // index + value
for _, v := range xs { total = total + v }       // value only
for k, v := range m  { ... }                     // map key + value
for i, c := range s  { ... }                     // string index + character

for { if done { break }  step() }                // bare infinite loop
for i < n { if skip(i) { continue }  use(i)  i = i + 1 }
```

- `if` / `else if` / `else` — conditions are `bool` expressions.
- `while cond { ... }` — loops while `cond` holds.
- `for cond { ... }` — equivalent condition-only loop (Go-style `for`).
- `for { ... }` — bare `for` with no condition loops forever; exit with
  `break`.
- `for k, v := range x { ... }` — iterate a slice (index, element), map (key,
  value), or string (index, 1-char). The first variable is the index/key; the
  second (optional) is the value. Use `_` to ignore either. Map iteration order
  is unspecified.
- `break` — exits the innermost `while`/`for` loop immediately.
- `continue` — skips to the next iteration of the innermost `while`/`for` loop.

---

## Operators

| Category    | Operators                          |
|-------------|------------------------------------|
| Arithmetic  | `+`  `-`  `*`  `/`  `%`             |
| Comparison  | `==`  `!=`  `<`  `<=`  `>`  `>=`    |
| Logical     | `&&`  `\|\|`  `!` (short-circuit; `!` is unary) |
| String      | `+` (concatenation)                |

`%` is integer-only. `/` on `int` is integer division. Comparisons and logical
operators yield `bool`.

---

## Slices

```go
xs := []int{}          // empty
ys := make([]int, 3)   // 3 ZEROED elements
zs := make([]int, 0, 100) // empty, room for 100 — append never reallocates
xs = append(xs, 42)    // grow
v := xs[0]             // index (0-based)
xs[1] = 7              // assign element
sub := xs[1:3]         // slice-range: always a fresh copy, bounds panic
n := len(xs)           // length
ys := sort(xs)         // ascending; returns a NEW slice
zs := sort_by(xs, func(a, b) { return a > b })   // your own ordering
```

`len` also returns the length of a `string`.

`make([]T, n)` gives n zeroed elements — not n slots of garbage — so you can index
straight into it. `make([]T, len, cap)` reserves capacity as well, which is worth
reaching for whenever you know roughly how many elements you are about to append:
the loop then never reallocates at all. (Growing an unaliased slice is already
done in place where it can be — see [#578] — but not growing is cheaper still.)

A capacity below the length is raised to the length rather than trusted: a slice
whose `len` exceeds its allocation turns the next index into a heap overrun.
Negative sizes clamp to 0.

[#578]: https://github.com/javimosch/machin/issues/578

`sort` works on `[]int`, `[]float` and `[]string`; any other element type is
refused at compile time and points you at `sort_by`, where you say how to
compare. Both are **stable** — elements that compare equal keep their input
order, so sorting by one key and then another composes the way you expect.

Both return a **new** slice rather than reordering in place. Slices share
backing storage (`b := a` makes an alias, and so does passing one to a
function), so an in-place sort would silently reorder every alias; copying
matches slice-range, which also always returns a fresh copy.

```go
// order map keys by their value, then alphabetically — the comparator is an
// ordinary closure and may capture
ks := sort_by(keys(counts), func(a, b) {
    if counts[a] != counts[b] { return counts[a] > counts[b] }
    return a < b
})
```

### copy

That sharing is the right default — it is what makes passing a large structure
cheap — but it needs an opt-out, and until [#639] there was none: a deep copy
had to be written by hand, one line per slice field, and went stale the moment
a field was added.

```go
type Skel struct { x []float  y []float }

shared := a          // shares a.x and a.y
mine   := copy(a)    // shares nothing
```

`copy(v)` returns a value with no backing storage in common with `v`. Slices,
maps and structs are rebuilt **recursively**, so a slice inside a struct inside
a slice is detached all the way down, and a self-referential type
(`type Node struct { kids []Node }`) terminates rather than expanding.

Scalars and strings are returned as they are — a string is immutable, so a
shared pointer is indistinguishable from a private one, and copying every string
in a large structure would make `copy` too expensive to reach for. A **channel**
or a **function value** is refused at compile time: a channel is a rendezvous,
and a closure captures its environment by reference, so "a copy" of either would
be the alias you already had.

The copy's capacity is exactly its length. Carrying the original's spare
capacity over would hand the copy a buffer that `append` could grow into while
the original still pointed at it.

[#639]: https://github.com/javimosch/machin/issues/639

---

### freeze

`copy` is the opt-out for *private* values. `freeze(v)` is the other direction
([#873]): a value that many goroutines may *read* but none may write. `go`
arguments deep-copy heap data across the arena boundary — the right default —
but it means N workers each reading the same large scene pay N copies. Measured
in diavolo: ~15× slowdown and 6.5 GB peak for one scene shared by one
thread-per-view.

```go
shared := freeze(scene)     // payload copied ONCE into the main arena
go render(shared, eye1)     // every worker shares that one copy
go render(shared, eye2)
```

`freeze` is the identity at the type level — `shared` has `scene`'s type — and
the compiler tracks which names hold frozen values (aliases keep the mark,
rebinding drops it). For a frozen `go` argument it emits the argument struct
field directly instead of the marshal blob, so the spawned function reads the
same immortal payload. Read-only sharing cannot race, and `--race-safe` still
applies.

The contract is compile-enforced where the analysis can see it: `s[i] = v`,
`s.f = v`, `append(s, x)`, `delete(s, k)`, and passing `s` to any function
that writes through the parameter are all errors. `freeze` **always** copies —
even when `v` already lives in the main arena (a global, a main-goroutine
channel receive) — because "already immortal" is not "immutable": the copy is
what keeps the frozen payload distinct from every writable alias.

Scope: `go` arguments and frozen captures inside closure arguments only.
Channel sends still deep-copy — a received value loses the mark, and a
receiver's write must stay private. Scalars pass through unchanged; a function
value is a compile error (its captures live behind env boxes `freeze` cannot
see). A frozen value passed to a function value or to a callee that forwards
it to one is rejected too — the callee is unknown and may write. The
mark does not survive laundering — `v := <-ch`, `return shared`, or a fresh
aggregate written through — so keep frozen values read-only by discipline
anywhere the analysis cannot prove it, like `arena_reset()`'s contract.

[#873]: https://github.com/javimosch/machin/issues/873

---

## Maps

A hash map from comparable keys (`int` or `string`) to any value type:

```go
freq := make(map[string]int)
freq["go"] = freq["go"] + 1   // a missing key reads as the zero value (0, "", …)
n := freq["go"]               // index read
println(len(freq))            // number of entries
if has(freq, "go") { ... }    // membership test
delete(freq, "go")            // remove a key

ks := keys(freq)              // iterate via keys(m) -> []K
i := 0
for i < len(ks) {
    println(ks[i], freq[ks[i]])
    i = i + 1
}
```

- `make(map[K]V)` constructs a map. Keys are `int` or `string`; values are any type.
- `m[k]` reads (returning the value type's zero value if absent) and `m[k] = v` writes.
- `len(m)`, `has(m, k)`, `delete(m, k)`, and `keys(m)` (a `[]K` slice) round out the API.
- `keys(m)` has no defined order. To iterate deterministically, sort it:
  `for _, k := range sort(keys(m))`, or `sort_by(keys(m), ...)` to order by value.
- Iteration order is unspecified.

---

## Strings

Strings concatenate with `+` and have a `len`. A set of builtins covers the
common text operations — enough to parse an HTTP request line and route on it:

```go
line := "GET /users/42 HTTP/1.1"
f := split(line, " ")          // ["GET", "/users/42", "HTTP/1.1"]
method := f[0]                 // "GET"
seg := split(f[1], "/")        // ["", "users", "42"]
if has_prefix(f[1], "/users/") {
    id := substr(f[1], 7, len(f[1]))
}
```

`s[i:j]` (and `s[i:]`, `s[:j]`) works too — it is `substr` with the same
bounds-clamped, fresh-copy semantics, so `s[0:1] == "@"` is a cheap prefix check.

See `examples/complex/strings.mfl` and the HTTP router `examples/complex/router_api.mfl`.

---

## Structs

A struct type is its own top-level declaration — on disk, its own line:

```go
type User struct {
    name   string
    age    int
    active bool
}
```

Construct with keyed or positional literals, read and assign fields with `.`,
and use them like any other value (passed by value, stored in slices):

```go
u := User{name: "Ada", age: 36, active: true}   // keyed
v := User{"Linus", 54, false}                    // positional
u.age = u.age + 1                                // field assignment
println(u.name, u.age)                           // field access

users := []User{}                                // slice of structs
users = append(users, u)
first := users[0]                                // value copy
```

- Field types are explicit in the declaration (`name string`); everything else
  stays inferred.
- Structs have **value semantics** — assigning or passing one copies it.
- A field can be a scalar, `string`, another struct, or a slice.

---

## Builtins

| Builtin                     | Purpose                                      |
|-----------------------------|----------------------------------------------|
| `print(...)`                | print arguments without a trailing newline   |
| `println(...)`              | print arguments followed by a newline        |
| `input()`                   | read one line from stdin; newline stripped, `""` at EOF |
| `read_stdin()`              | read all of stdin verbatim until EOF (exact bytes, no line splitting) |
| `flush()`                   | flush buffered stdout (prompt output through a pipe) |
| `read_file(path)`           | read a whole file → `string` (`""` on error)  |
| `read_file_bytes(path)`     | read a whole file's raw bytes, NUL-safe (empty on error) — for binary assets |
| `read_file_at(path, off, n)` | read `n` bytes at a byte **offset** → `bytes` (short at EOF; empty on error). The positional **read**, mirroring `write_file_at`: take ONE range out of a large file without copying the whole thing. Reading N ranges of a file with `read_file_bytes` + a slice is quadratic in its size — verifying a 264 MB torrent piece by piece read 279 GB |
| `write_file(path, s)`       | write a text file → `int` (`-1` on error)    |
| `write_file_bytes(path, b)` | write raw `bytes` to a file, NUL-safe (`-1` on error) — for binary uploads/assets |
| `write_file_at(path, off, b)` | write `bytes` at a byte **offset**, creating the file if absent and extending it (with a hole) past the end → bytes written (`-1` on error). The only random-access write — `mmap_file` is read-only — so this is how a file gets filled out of order without buffering it all in RAM |
| `remove(path)`              | delete a file (`0` ok; `-1` error)           |
| `rename(from, to)`          | move a file, atomic on one filesystem, replaces `to` (`0` ok; `-1` error) |
| `list_dir(path)`            | directory entries → `[]string` (excludes `.` / `..`) |
| `mkdir(path)`               | create a directory (`0` ok; `-1` error)      |
| `args()`                    | command-line args → `[]string` (`args()[0]` is the program path) |
| `env(name)`                 | environment variable value (`""` if unset)   |
| `exit(code)`                | terminate the process with a status code     |
| `system(cmd)`               | run a shell command, return its exit code (`-1` if unlaunchable) |
| `exec(cmd)`                 | run a shell command and capture output → `(exit_code int, stdout string, stderr string)` — **multi-assign only** |
| `proc_spawn(cmd)` / `proc_write(h, b)` / `proc_close_stdin(h)` / `proc_read_line(h)` / `proc_kill(h)` / `proc_wait(h)` | streaming subprocess: `proc_spawn` starts a shell command with piped stdin/stdout (stderr inherited) and returns a handle (`-1` on failure); `proc_read_line` keeps the trailing newline so `""` is EOF; `proc_wait` reaps it and returns the exit code. POSIX only |
| `now()`                     | wall-clock Unix seconds                      |
| `now_ms()`                  | wall-clock milliseconds                      |
| `mono_ns()`                 | monotonic nanoseconds, for durations         |
| `time_fields(ts)`           | decompose a unix timestamp (local) → `[year,month,day,hour,min,sec,weekday(0=Sun),yearday]` |
| `time_format(ts, fmt)`      | format a unix timestamp (local) with a strftime pattern |
| `time_format_utc(ts, fmt)`  | like `time_format` but in UTC (gmtime)       |
| `time_make(y, mo, d, h, mi, s)` | build a unix timestamp from local calendar fields; inverse of `time_fields` |
| `len(x)`                    | length of a slice or string                  |
| `append(xs, v)`             | return `xs` with `v` appended                |
| `has(m, k)`                 | whether map `m` contains key `k`             |
| `delete(m, k)`              | remove key `k` from map `m`                  |
| `keys(m)`                   | a slice of map `m`'s keys                    |
| `copy(v)`                   | a value sharing no backing storage with `v` — slices, maps and structs rebuilt recursively |
| `freeze(v)`                 | mark `v` read-only-shared: `go` args share one main-arena copy instead of deep-copying per worker; writes through it are compile errors |
| `sort(xs)`                  | ascending sort of an `[]int`/`[]float`/`[]string` → a **new** slice; stable |
| `sort_by(xs, less)`         | sort by your own `less(a, b) bool` → a **new** slice; stable; the comparator may capture |
| `json(x)`                   | serialize any value to a JSON string         |
| `parse(s, T{})`             | parse a JSON string into a value of `T`'s type |
| `json_valid(s)`             | strict RFC 8259 check of the whole string → `bool` (nesting ≤ 512); syntax only |
| `json_get(json, path)`      | value at a jq-style path → `(value, err)`; `err` is `""`/`"notfound"`/`"path"`/`"parse"` — **multi-assign only** |
| `http_body(req)`            | the body of an HTTP message (after the blank line) |
| `substr(s, i, j)`           | the substring `s[i:j]` (bounds-clamped)      |
| `index(s, sub)`             | first index of `sub` in `s`, or `-1`         |
| `contains/has_prefix/has_suffix(s, x)` | substring / prefix / suffix tests |
| `charat(s, i)`              | the 1-character string at index `i`          |
| `to_upper(s)` / `to_lower(s)` | case conversion                            |
| `trim(s)`                   | strip leading/trailing whitespace            |
| `replace(s, old, new)`      | replace all occurrences                      |
| `split(s, sep)`             | split into a `[]string`                      |
| `join(xs, sep)`             | join a `[]string` with `sep`                 |
| `str(n)`                    | convert an `int` or `float` to its `string`  |
| `int(n)`                    | convert a numeric value to `int` (truncates) |
| `parse_int(s)` / `parse_float(s)` | parse a `string` to `int` / `float`      |
| `f64_bits(f)` / `f64_from_bits(i)` | reinterpret a `float`'s IEEE-754 bits as an `int` and back (for byte serialization) |
| `ult(a, b)`, `udiv(a, b)`, `urem(a, b)` | unsigned `<`, `/`, `%`; a zero divisor behaves as for `/` (`--safe` panics) |
| `umulh(a, b)`               | high 64 bits of the unsigned 128-bit product |
| `ushr(x, n)`                | logical (zero-filling) right shift; `>>` is arithmetic. A count outside 0..63 gives 0. For `<<` and `>>` such a count (negative included) gives 0 and the sign fill |
| `url_encode(s)`             | percent-encode a string for URLs (RFC 3986: keeps `A-Za-z0-9-._~`, encodes everything else, space → `%20`) |
| `url_decode(s)`             | percent-decode a URL component (lenient: `+` → space, malformed `%XX` passes through unchanged) |
| `base64_encode(s)`          | base64-encode a string → standard padded output (`A-Za-z0-9+/=`) |
| `base64_decode(s)`          | base64-decode a string → string; **lenient**: accepts standard *and* URL-safe alphabets, ignores missing padding |
| `base64_encode_bytes(b)`    | base64-encode raw `bytes` → string (binary-safe; use instead of `base64_encode` for non-text payloads) |
| `base64_decode_bytes(s)`    | base64-decode → raw `bytes` (lenient; binary-safe; e.g. SCRAM salt or binary token) |
| `sha256(s)`                 | SHA-256 of string `s` → lowercase hex string (byte-exact against `sha256sum`) |
| `hmac_sha256(key, msg)`     | HMAC-SHA256(key, msg) → lowercase hex string (RFC 2104; use for webhook signature verification) |
| `regex_match(s, pattern)`   | whether POSIX extended regex `pattern` matches anywhere in `s` → `bool` (a bad pattern fails safe: `false`) |
| `regex_find(s, pattern)`    | the first match of `pattern` in `s`, or `""` if none / on a bad pattern |
| `regex_groups(s, pattern)`  | the first match's capture groups → `[]string` (index `0` is the whole match, `1..n` the subgroups; `""` for an unmatched optional group; empty slice if no match) |
| `regex_replace(s, pattern, repl)` | replace all matches of `pattern` in `s` with `repl` (a bad pattern returns `s` unchanged) |
| `sleep(ms)`                 | suspend the current goroutine (milliseconds) |
| `listen(port)`              | open a TCP listening socket                  |
| `listen_on(host, port)` | bind a listening TCP socket to a **specific** address → fd (`-1` on error). `listen` hardcodes `INADDR_ANY`, so a server told to serve `127.0.0.1` is still reachable from the whole network; use this wherever the bind address is a security boundary. `""`/`"0.0.0.0"` = every interface |
| `fd, why := listen_on_err(host, port)` | `listen_on` that prints nothing to stderr: `(fd, "")` or `(-1, reason)` with the OS text (`Address already in use`, ...). Multi-assign only |
| `accept(fd)`                | accept a connection, return its socket fd (accepted sockets get `TCP_NODELAY`) |
| `dial(host, port)`          | open an outbound TCP connection, return its socket fd |
| `dial_timeout(host, port, ms)` | connect within `ms` milliseconds → `(fd, "")`, or `-1` with `"refused"`, `"timeout"`, `"unreachable"`, `"dns"` or `"error"`. Bounds the connect, not name resolution. Multi-assign only |
| `sock_read(fd)`             | one read → `(data, "")`, or empty data with `"eof"`, `"timeout"`, `"reset"` or `"error"` (on Windows `"timeout"` can also mean a dropped connection). Multi-assign only. In a long-lived goroutine wrap each read in `arena { }` |
| `sock_reset(fd)`            | abort a TCP connection so the peer sees a reset, not a clean end → `0` ok, `-1` not done. Linux only; still `close` the fd. |
| `sock_shutdown(fd, how)`    | shut down `"read"`, `"write"` or `"both"` → `0` ok, `-1` error. On Linux, shutting down reading wakes a blocked read; on Windows `"read"` did not |
| `peer_addr(fd)`             | the remote address of a connected socket `fd` |
| `socket_timeout(fd, ms)`    | set a read/write timeout (milliseconds) on socket `fd` |
| `udp_socket(port)`          | bind a UDP socket (`0` = an ephemeral port) → fd (`-1` on failure) |
| `udp_sendto(fd, host, port, b)` | send one datagram → bytes sent (`-1` on error) |
| `udp_recvfrom(fd)`          | receive one datagram → `(payload, sender ip, sender port)`; port `0` means timeout/error. Multi-assign only |
| `read(fd)` / `write(fd, s)` | read from / write to a socket — **one `read(2)` of up to 65535 bytes, not a whole message** (see note below) |
| `read_bytes(fd)` / `write_bytes(fd, b)` | NUL-safe binary read/write on a socket `fd` — for binary protocols / HTTP bodies. Concurrent `write`/`write_bytes` calls on one fd run one at a time, so their bytes never interleave |
| `close(fd)`                 | close a socket                               |
| `https_get(url)`            | GET over TLS (or plain http://) → body string (`""` on error) |
| `https_post(url, body)`     | POST with string body over TLS (or plain http://) → body string |
| `http_get(url)`             | GET → `(status int, body string, err string)` — **multi-assign only** |
| `http_request(method, url, headers, body)` | authenticated HTTP(S): headers are `[]string` of `"Key: Value"` lines; caller owns `Content-Type` → `(status int, body string, err string)`; a header holding CR/LF is refused (`err == "header"`, nothing sent) — **multi-assign only** |
| `wss_open(url[, headers])`  | open a `wss://` WebSocket → handle (`0` on fail); optional `[]string` of `"Key: Value"` lines sent on the upgrade request (e.g. `"Authorization: Bearer …"`) — a line containing CR/LF is refused |
| `wss_send(h, msg)` / `wss_recv(h)` | send/receive a text message (`wss_recv` blocks; `""` on close; auto ping/pong). A handle is goroutine-safe: one goroutine may block in `wss_recv` while another `wss_send`s — concurrent sends never interleave frames (one reader per handle) |
| `wss_send_bin(h, b)` / `wss_recv_bin(h)` | send/receive a binary message, NUL-safe |
| `wss_close(h)`              | send close and tear down a WebSocket handle  |
| `ws_open(url[, headers])`   | open a `ws://` WebSocket (cleartext — the `wss_*` sibling) → handle (`0` on fail); same optional `"Key: Value"` header lines + CR/LF refusal as `wss_open` |
| `ws_send(h, msg)` / `ws_recv(h)` | send/receive a text message on a `ws://` connection (`ws_recv` blocks; `""` on close; auto ping/pong) |
| `ws_send_bin(h, b)` / `ws_recv_bin(h)` | send/receive a binary message on a `ws://` connection, NUL-safe |
| `ws_close(h)`               | send close and tear down a `ws://` handle  |
| `tls_server_ctx(cert, key)` | load a cert+key (PEM files) → a server TLS context handle (`0` on fail) — for terminating HTTPS/TLS yourself |
| `tls_accept(ctx, fd)`       | complete a server-side TLS handshake on an accepted `fd` → a tls handle (`0` on fail) |
| `tls_client_fd_ca(fd, hostname, ca_pem)` | like `tls_client_fd`, but trust only the supplied PEM CA(s) — LAN devices with a private CA |
| `tls_client_fd_pin(fd, sha256_hex)` | accept only the leaf cert whose DER SHA-256 matches — pinning for LAN devices |
| `tls_session_get(tls)` / `tls_client_fd_resume(fd, host, ca_pem, session)` / `tls_session_reused(tls)` | export a client TLS session (hex) and resume it on another fd (FTPS data connections); `ca_pem` "" = public bundle |
| `tls_client_fd(fd, hostname)` | upgrade an already-connected, plaintext fd to a verified TLS handle in place (STARTTLS) |
| `tls_read(h)` / `tls_write(h, s)` | read from / write to a tls handle — mirror `read`/`write` |
| `tls_read_bytes(h)` / `tls_write_bytes(h, b)` | NUL-safe binary read/write on a tls handle |
| `tls_close(h)`              | shut down a tls handle and close its underlying fd |
| `bytes(s)`                  | make a `bytes` value from a string's raw bytes |
| `bytes_str(b)`              | `bytes` → `string` (NUL-terminated; truncates at embedded `0`) |
| `to_hex(b)`                 | lowercase hex of a `bytes` value             |
| `from_hex(s)`               | parse hex string → `bytes` (skips non-hex chars) |
| `byte_at(b, i)`             | byte value 0–255 at index `i` (−1 if out of range) |
| `bytes_sub(b, start, end)`  | sub-range `[start, end)` of a `bytes` value  |
| `bytes_concat(a, b)`        | concatenate two `bytes` values               |
| `bytes_xor(data, key)`      | XOR with a repeating key                     |
| `read_bytes_exact(fd, n)`   | exactly `n` bytes; empty on EOF/error/timeout |
| `zlib_compress(b, level)`   | zlib-compress raw `bytes` (`level` 0–9, −1 for default 6) → `bytes`; links `-lz` only when used |
| `zlib_decompress(b)`        | zlib-decompress a raw zlib stream → `bytes`; empty on an invalid stream |
| `deflate_compress(b, level)` | raw-deflate compress (zip method 8 — no zlib header/Adler) → `bytes`; the payload a zip entry stores |
| `deflate_decompress(b[, max])` | raw-deflate decompress (zip/xlsx/ods/docx entries) → `bytes`; the optional `max` bounds the output size — pass the uncompressed size from the zip directory for untrusted archives; empty on error or if a given bound is exceeded (unbounded without it — trusted input only) |
| `crc32(b)`                  | CRC-32 (IEEE — the zip/gzip entry checksum) of `bytes` → `int` in 0–4294967295 |
| `image_decode(b)`           | decode an encoded image (PNG/JPEG/TGA/BMP/GIF/…) → image handle (`0` on failure); pixels stay in the file's channel count — `image_channels` says which |
| `image_free(h)`             | release an image handle |
| `image_width(h)` / `image_height(h)` / `image_channels(h)` | image geometry (`0` on a bad handle) |
| `image_pixels(h)`           | raw interleaved samples → `bytes` (`w*h*channels`, row-major) |
| `image_resize(h, w, hh)`    | scale → new image handle (`0` on failure) |
| `image_encode(h, fmt, q)`   | encode → `bytes` as `"png"`, `"jpg"`/`"jpeg"`, `"bmp"` or `"tga"`; `q` is JPEG quality (ignored by lossless formats) |
| `image_diff(a, b)`          | mean absolute per-sample difference of two same-size images → `int` 0–255 (`-1` on bad handle/size mismatch) — the screen-frame change gate |
| `bytes_index(b, needle, from)` | find `needle` in `b` at/after index `from`, NUL-safe (`-1` if absent); for binary protocols / multipart boundaries |
| `alloc(n)` / `free(p)`      | allocate/free `n` zeroed raw bytes on the heap → pointer (an `int`); for building C buffers/structs to pass over FFI |
| `poke_f32(p, off, v)` / `poke_f64(p, off, v)` / `peek_f32(p, off)` / `peek_f64(p, off)` | write/read a 4-byte / 8-byte float at byte offset `off` from pointer `p` |
| `poke_i8`/`poke_i16`/`poke_i32`/`poke_i64`/`poke_u8`/`poke_u16`/`poke_u32`/`poke_u64` and `peek_i8`/`peek_i16`/`peek_i32`/`peek_i64`/`peek_u8`/`peek_u16`/`peek_u32`/`peek_u64` `(p, off[, v])` | write/read a signed or unsigned int of the named width at byte offset `off` (`i` sign-extends on read, `u` zero-extends) |
| `poke_ptr(p, off, v)` / `peek_ptr(p, off)` | write/read a pointer-sized value at byte offset `off` from pointer `p` |
| `poke_bytes(p, off, b)`     | copy a `bytes` value into raw memory at `p + off` in one step (NULs included); the caller guarantees `len(b)` writable bytes |
| `ptr_str(p)`                | read a NUL-terminated C string at pointer `p` → `string` |
| `ptr_bytes(p, n)`           | copy `n` bytes of raw memory at `p` → `bytes`, NULs included (`flush()` before `write_bytes` if earlier `print` output must come first) |
| `raw_mode(on)`              | toggle terminal raw mode (`1` enable, `2` also signal keys off, `0` restore) for uncooked keyboard input; restored on exit and on SIGINT/SIGTERM/SIGHUP/SIGQUIT |
| `read_key()`                | read one keypress from stdin (requires `raw_mode(1)`) |
| `noise2(x, y)` / `noise3(x, y, z)` | 2D/3D Perlin noise, returns `float` in `[-1, 1]` |
| `sin(x)` / `cos(x)` / `tan(x)` / `asin(x)` / `acos(x)` / `atan(x)` / `exp(x)` / `log(x)` / `log2(x)` / `log10(x)` / `sqrt(x)` / `cbrt(x)` / `floor(x)` / `ceil(x)` / `round(x)` / `trunc(x)` / `abs(x)` | native single-argument math builtins — numeric in, `float` out (backed by libm; `-lm` linked only when one is used) |
| `pow(x, y)` / `atan2(y, x)` / `fmod(x, y)` / `hypot(x, y)` | native two-argument math builtins — numeric in, `float` out |
| `pi()`                      | the constant π as a `float`                  |

### Raw sockets (`listen` / `accept` / `read` / `write`)

**`listen(port)` returns `-1` when the port cannot be bound** — taken by another
process, or privileged and you are not root. It prints the reason to stderr and
returns, like `dial` does; it does not kill the process, so the caller decides
whether to report, retry on another port, or fall back:

```mfl
srv := listen(port)
if srv < 0 { println("port " + str(port) + " is busy")  return }
```

Skipping that check is not silently tolerated: `accept` on a negative fd cannot
succeed and retrying it would only spin, so it reports and exits rather than
burn a core in your accept loop. (Before v0.93.0 `listen` itself exited on bind
failure, which made the guard above dead code — see
[issue #643](https://github.com/javimosch/machin/issues/643).)

**`read(fd)` is one `read(2)` syscall, returning whatever is currently in the
socket's buffer (up to 65535 bytes) — not a whole message.** TCP is a byte
stream: a request larger than ~64KB, or one whose bytes simply haven't all
arrived yet (common under load, or for any non-trivial POST body), is
silently truncated. A single `read(conn)` is only safe when you know the
peer sends one small, complete message per read (e.g. a line-based
protocol) — never assume it returns a full HTTP request.

To read a complete HTTP request, loop `read_bytes(fd)` (the NUL-safe,
`bytes`-returning sibling of `read`) until you've seen the `\r\n\r\n`
header/body separator, then keep looping until you have `Content-Length`
bytes of body — this is exactly what `framework/machweb.src`'s
`read_request_bytes` does; read that function before writing your own raw
socket server. See also [issue #91](https://github.com/javimosch/machin/issues/91).

### SQLite

These builtins require `libsqlite3`; the linker flag (`-lsqlite3`) is added
automatically when any `sqlite_*` builtin is used (the library must be installed
on the build/runtime host, e.g. `apt install libsqlite3-dev` on Debian/Ubuntu).

| Builtin                          | Purpose                                                                 |
|----------------------------------|-------------------------------------------------------------------------|
| `sqlite_open(path) -> int`       | open or create a SQLite database file → handle (`0` on failure); `":memory:"` opens a transient in-memory db |
| `sqlite_exec(h, sql[, []string]) -> int` | run result-less SQL (CREATE/INSERT/UPDATE/DELETE); optional `[]string` binds `?` params (injection-safe); returns the sqlite3 result code — `0` on success, **nonzero on failure** (e.g. `5` BUSY, `19` CONSTRAINT), so a lost write is detectable; handles open with a 5s `busy_timeout` so lock races wait instead of vanishing |
| `sqlite_query(h, sql[, []string]) -> string` | run a SELECT → **JSON array-of-row-objects** string; optional `[]string` binds `?` params; returns `""` on failure — `"[]"` is a valid empty result, so check for `""` and call `sqlite_errmsg(h)` for the reason; decode with `parse(rows, []T{})` for a typed slice, or `json_get` for a single field |
| `sqlite_errmsg(h) -> string`    | the db handle's most recent error message (`""` for a bad handle); pair with `sqlite_query` `""` results and nonzero `sqlite_exec` codes |
| `sqlite_close(h) -> int`         | close the database handle                                               |

See `examples/complex/sqlite_crud.mfl` for a working CRUD example using an
in-memory database.

### Crypto (over `bytes`)

These builtins require OpenSSL libcrypto; the linker flag is added automatically
when any crypto builtin is used. On macOS install `brew install openssl@3` —
machin adds the keg-only prefix's include/lib dirs itself.

> **Safety rules:**
> - `aes_gcm_encrypt` returns `ct||tag` (ciphertext concatenated with a 16-byte
>   auth tag); `aes_gcm_decrypt` expects that exact layout.
> - `aes_gcm_decrypt` and `aes_cbc_decrypt` return **empty `bytes` on
>   authentication / padding failure** — not an error.  Always check
>   `len(result) > 0` before using the plaintext.
> - AES-GCM IVs must be **12 bytes** and must **never be reused** with the same
>   key (use `rand_bytes(12)` per encryption).
> - X25519 private keys and Ed25519 seeds are **32 bytes**.

| Builtin                                        | Purpose                                                         |
|------------------------------------------------|-----------------------------------------------------------------|
| `rand_bytes(n)`                                | `n` cryptographically-random bytes (CSPRNG)                     |
| `sha256_bytes(b)`                              | SHA-256 of `b` → 32-byte digest (binary-safe)                   |
| `sha1_bytes(b)`                                | SHA-1 of `b` → 20-byte digest (legacy auth only)                |
| `md5_bytes(b)`                                 | MD5 of `b` → 16 bytes (legacy digest checking only)             |
| `sha256_file(p)` / `sha1_file(p)` / `md5_file(p)` | digest of a file, streamed in constant memory → lowercase hex (`""` if unreadable) |
| `hmac_sha256_bytes(key, msg)`                  | HMAC-SHA256(key, msg) → 32 bytes                                |
| `hkdf_sha256(ikm, salt, info, length)`         | HKDF-SHA256 key derivation → `length` bytes                     |
| `pbkdf2_sha256(pass, salt, iters, dklen)`      | PBKDF2-HMAC-SHA256 → derived key of `dklen` bytes (password hashing) |
| `argon2d/i/id(pw, salt, iters, memKiB, lanes, outLen)` | Argon2 KDF (RFC 9106) → `outLen`-byte key; `memKiB` capped at 4 GiB; `argon2id` is the KeePassXC/KDBX4 default |
| `x25519_pub(priv32)`                           | X25519 public key from a 32-byte private key                    |
| `x25519_shared(priv32, pub32)`                 | X25519 ECDH shared secret → 32 bytes                            |
| `ed25519_pub(seed32)`                          | Ed25519 public key from a 32-byte seed                          |
| `ed25519_sign(seed32, msg)`                    | Ed25519 sign → 64-byte signature                                |
| `ed25519_verify(pub32, msg, sig64)`            | Ed25519 verify → `bool`                                         |
| `aes_gcm_encrypt(key, iv12, pt, aad)`          | AES-GCM encrypt → `ct\|\|tag` (key 16 or 32 bytes; iv 12 bytes; **never reuse iv+key pair**) |
| `aes_gcm_decrypt(key, iv12, ct_tag, aad)`      | AES-GCM decrypt → plaintext (**empty `bytes` on auth failure**) |
| `aes_cbc_encrypt(key, iv, pt)`                 | AES-CBC encrypt, PKCS#7 padded (key 16 or 32 bytes)             |
| `aes_cbc_decrypt(key, iv, ct)`                 | AES-CBC decrypt → plaintext (**empty `bytes` on bad padding**)  |
| `keccak256(b)`                                 | Keccak-256 (pre-SHA3, the Ethereum variant) of `b` → 32-byte digest |
| `secp256k1_pubkey(priv32)`                     | secp256k1 public key from a 32-byte private key → 65-byte uncompressed point (empty on invalid input) |
| `secp256k1_sign_recoverable(priv32, hash32)`   | secp256k1 ECDSA sign (low-S) → 65 bytes: `r\|\|s\|\|v` (`v` is 27 or 28) |
| `secp256k1_recover(hash32, sig65)`             | recover the 65-byte uncompressed public key from a `secp256k1_sign_recoverable` signature (empty on invalid input) |
| `xeddsa_sign(priv32, msg, random64)`           | XEdDSA sign over a Curve25519 key (the Signal Protocol scheme) → 64-byte signature |
| `xeddsa_verify(pub32, msg, sig64)`             | XEdDSA verify → `bool`                                          |

XEdDSA additionally requires libsodium (`-lsodium`, alongside libcrypto); the
linker flag is added automatically when `xeddsa_sign`/`xeddsa_verify` is used.

---

## Concurrency

```go
go handle(conn)   // run handle(conn) in a goroutine
```

`go` launches a function call concurrently. `sleep(ms)` suspends the current
goroutine for the given number of milliseconds. Combined with the networking
builtins, these enable the concurrent HTTP server in
`examples/complex/http_server.mfl`.

### JSON

`json(x)` serializes any value — scalar, `string` (escaped), slice, struct, or
map — to a JSON string. Combined with the networking builtins, this is how an
MFL server returns JSON:

```go
type Todo struct { id int  title string  done bool }

func main() {
    list := []Todo{}
    list = append(list, Todo{id: 1, title: "ship", done: false})
    println(json(list))   // [{"id":1,"title":"ship","done":false}]
}
```

Maps serialize as JSON objects (int keys are stringified). See
`examples/complex/json.mfl` and the JSON API server `examples/complex/json_api.mfl`.

`parse(s, witness)` goes the other way: it parses a JSON string into a value of
the **witness's type**. The witness is only used for its type — pass a zero
value like `Todo{}`, `[]int{}`, or `make(map[string]int)`:

```go
t := parse(s, Todo{})                 // JSON object  -> struct
xs := parse("[1,2,3]", []int{})       // JSON array   -> []int
m := parse(s, make(map[string]int))   // JSON object  -> map
n := parse("42", 0)                   // JSON number  -> int
```

Struct parsing tolerates field reordering, ignores unknown fields, and
zero-fills missing ones. `http_body(req)` returns the body of an HTTP message
(the bytes after the blank line) — so a server can `parse(http_body(req), T{})`.
See `examples/complex/json_parse.mfl` and the echo server
`examples/complex/json_echo_api.mfl`.

`json_get(json, path)` digs a single value out of a JSON string by a
jq-style path (`.field`, `[index]`, chained) without parsing the whole
document into a struct — handy when you only need one field, or the shape
isn't known ahead of time. It's **multi-assign only**, returning
`(value, err)`: `value` is the raw JSON text at that path, and `err` is
`""` on success, `"notfound"` if the path doesn't resolve, `"path"` if the
path string itself is malformed, or `"parse"` if the JSON at that location
can't be read:

```go
s := json(Todo{id: 1, title: "ship it", done: false})
title, err := json_get(s, ".title")   // title == `"ship it"`, err == ""
_, err = json_get(s, ".nope")         // err == "notfound"
```

`parse` never reports an error, and `json_get` only scans as far as its path, so
malformed or truncated input can look valid. Check untrusted input first:
`if !json_valid(body) { /* answer 400 */ }`. It checks syntax only, not
whether fields exist or have the right types.

See `examples/complex/json_get.mfl`, and `sqlite_query`'s use of it for
single-field access on query rows.

### Channels

Channels let goroutines communicate and synchronize without `sleep`:

```go
ch := make(chan int)   // a channel carrying int
go produce(ch)         // a goroutine that sends on ch
v := <-ch              // receive (blocks until a value is available)

func produce(c) {
    c <- 42            // send
}
```

- `make(chan T)` creates a channel of element type `T` (scalar, string, struct, …).
- `ch <- v` sends; `<-ch` receives. A receive blocks until a value arrives.
- The element type is inferred from sends/receives, so `make(chan int)` and a
  later `c <- "x"` would be a compile error.

See `examples/complex/channels.mfl` for a fan-in worker pool.

`close(ch)` closes a channel — no more sends are allowed, but receives keep
draining any values already buffered before reporting closed. `v, ok := <-ch`
is the comma-ok receive: `ok` is `false` once the channel is closed and
drained (and `v` is the zero value in that case), so it's how a reader
detects the end of a stream:

```go
close(ch)
v, ok := <-ch   // ok == false once ch is closed and drained
```

`for v := range ch { ... }` ranges over a channel, receiving values until it
is closed and drained — a shorthand for looping on the comma-ok receive.

Channels are malloc'd and are **not** reclaimed by `close` — a program that
keeps making channels outside an arena grows without bound (~160 bytes each, #740).
A channel made inside an `arena { }` block is the exception: the block's exit
reclaims it automatically (queued messages included), because the arena escape
analysis proves it cannot leave the block. `chan_free(ch)` remains the
explicit hand-back everywhere else, including messages still queued in it.
The channel must not be used afterwards, and no other goroutine may hold a
reference to it. Misuse is checked where a pointer-keyed runtime can see it
(#740): a double `chan_free` panics; freeing while a goroutine is blocked in a
plain receive **or** spinning in a `select` that names the channel panics; and
while the freed header is still quarantined — the last ~1024 `chan_free` calls
keep it allocated but marked dead, so its address cannot be recycled — a stale
second `chan_free` or any later send/recv/close/select on it panics too. Past
that window the address can be reused and the checks are blind again, exactly
like `free()` on a raw pointer; a `--safe` build keeps every `chan_free`'d
header (about 150 bytes per call, queued messages still reclaimed) so the
checks never expire — channels reclaimed by an arena block exit still use the
bounded ring in every build. Freeing after you
have received a goroutine's final send is fine. It fits a channel created
and consumed inside one iteration of a long-running loop:

```go
while i < n {
    c := make(chan int)
    // ... use c locally ...
    chan_free(c)
    i = i + 1
}
```

`select { ... }` waits on multiple channel operations at once and runs the
first case that's ready (a `default` case runs immediately if none are):

```go
select {
case v := <-ch1:
    println("from ch1:", v)
case v, ok := <-ch2:       // comma-ok also works in a select case
    if !ok { println("ch2 closed") }
case ch3 <- 1:             // send case
    println("sent to ch3")
default:
    println("nothing ready")
}
```

### HTTP client

A non-empty `err` always comes with status 0 and an empty body, so a truncated
or unreadable response never looks like success. Redirects to another origin do
not carry credential headers. Timeouts and the redirect limit are set with
`MFL_HTTP_TIMEOUT_MS` and `MFL_HTTP_MAX_REDIRECTS`; see §8.1 of
[`SPEC.md`](../SPEC.md) for the full list of `err` values and rules.

`https_get` and `https_post` return the response body as a string (empty on
error) and are suitable for quick one-liners.  `http_get` and `http_request`
return `(status, body, err)` — they are **multi-assign only** (using them as a
single value is a compile error) and expose the status code and a descriptive
error string:

```go
// Simple GET — branches on err
status, body, err := http_get("https://example.com/")
if len(err) > 0 { println("error: " + err)  exit(1) }
println(str(status) + " " + str(len(body)) + " bytes")

// Authenticated request — headers are "Key: Value" strings; caller owns Content-Type
status2, body2, err2 := http_request(
    "GET",
    "https://api.example.com/data",
    []string{"Authorization: Bearer my-token", "Accept: application/json"},
    "")
```

See `examples/complex/http_client_api.mfl` for the full runnable example.

---

## Memory / arenas

Each goroutine allocates from its own per-goroutine arena, which is garbage
collected automatically — there is no manual `free`. Within a goroutine, a
scoped `arena { }` block bump-allocates everything created inside it and
reclaims that memory as soon as the block exits, which avoids GC pressure in
hot loops:

```go
func render(i) {
    row := "row-" + str(i)
    return len(row)
}

func main() {
    checksum := 0
    n := 0
    while n < 100000 {
        arena {
            checksum = checksum + render(n)
        }
        n = n + 1
    }
    println("checksum:", checksum)
}
```

Values that need to outlive the block (like `checksum` above) must be
assigned to a variable declared outside it. See
`examples/complex/arena.mfl` for the full runnable example.

Values stored into package-global `var`s are promoted automatically: a
string, slice, map, struct, or `bytes` assigned to a global — directly, via
multi-assign, or as an element/field of a global container — is copied into
the main arena first, so it stays valid after the assigning goroutine or
`arena { }` block ends.

---

## Android libraries

`machin build lib.mfl --target android-lib --java-package com.example.app` builds
the `export func`s as a library with a generated Java class. See
[ANDROID.md](ANDROID.md).

## Safety checks (`--safe`)

Passing `--safe` to `machin build` or `machin run` inserts runtime checks for:

- **bounds** — slice/array/string indexing out of range
- **div-zero** — integer division or modulo by zero
- **overflow** — integer arithmetic overflow
- **stack overflow** — runaway recursion prints `panic: stack overflow` and keeps
  earlier output (depth limit 1,000,000; override with `MFL_MAX_DEPTH`)

```
machin build app.mfl --safe
machin run   app.mfl --safe
```

These checks add overhead, so they are opt-in rather than always on; a
separate `--race-safe` flag (not related to `--safe`) refuses to build if a
data race is inferred in `go`/channel usage or across machweb request
handlers (`serve`, `serve_on`, `serve_on_quiet`, `serve_tls`, and `route`
handlers under `serve_router` — each runs on its own per-request goroutine).

---

## C FFI (extern)

MFL can call C functions directly. An `extern` block declares the library, its
header, link flags, and the functions (or C structs) to expose:

```go
extern "m" { header "math.h" link "m" fn sqrt(float) float fn pow(float, float) float }

func main() {
    println("sqrt(2) =", sqrt(2.0))
    println("2^10  =", pow(2.0, 10.0))
}
```

- `"m"` — an informational name for the library.
- `header "h.h"` — emits `#include <h.h>` so the real C prototype is in scope.
  Omit it and machin synthesizes a prototype from the declared signature.
- `link "l"` — passes `-l<l>` to the compiler. Repeat for multiple libraries
  (`link "raylib" link "GL" link "m"`); they are emitted in order.
- `cflags "..."` — passes extra flags (`-I`/`-L` paths, etc.) to the C compiler.
- `fn Name(t, …) ret` — a foreign function. A missing return type means `void`.
  A parameter type of `cb(t,…)ret` declares a C **callback**: the MFL argument
  must be a captureless function literal, passed to C as a raw function
  pointer (see [Callbacks](#callbacks-into-mfl-cb-parameters) below).
- A block must declare at least one `fn` or `cstruct`; `header`/`link`/`cflags`
  alone are modifiers. A **types-only** block (cstructs, no fns) is allowed —
  it shares C layouts across modules, or declares types whose functions are
  bound through a C shim header.

See `examples/complex/ffi_math.mfl` for the runnable version.

### FFI scalar types

| MFL type | C type        | Notes                                       |
|----------|---------------|---------------------------------------------|
| `int`    | `int64_t`     |                                             |
| `i32`    | `int32_t`     | use for 32-bit C params (e.g. raylib)       |
| `i16`    | `int16_t`     |                                             |
| `i8`     | `int8_t`      |                                             |
| `u64`…`u8` | `uint64_t`…`uint8_t` |                                  |
| `float` / `f64` | `double` |                                        |
| `f32`    | `float`       |                                             |
| `bool`   | `int`         |                                             |
| `string` | `const char*` | result is copied (see below)              |
| `ptr`    | `void*`       | opaque handle, held as `int` in MFL (see below) |

A `string` **result** is copied into managed memory at the call, so the C
function may return a borrowed pointer (a `static`/reused buffer) and strings
you already hold don't change on the next call; `NULL` reads as `""`. A C
function that returns `malloc`'d memory leaks it (there is no ownership
transfer) — free on the C side, or return `ptr` and manage it yourself.

### `cstruct` — by-value C structs

`cstruct Name { field ctype … }` declares a C struct. machin synthesizes a
matching MFL struct and marshals it at the boundary:

```go
extern "c" {
    header "stdlib.h"
    cstruct div_t { quot i32  rem i32 }
    fn div(i32, i32) div_t
}

func main() {
    r := div(17, 5)
    println("17 / 5 =", r.quot, "remainder", r.rem)
}
```

A field may be another `cstruct` (declare the inner one first), enabling nested
by-value aggregates like raylib's `Camera3D`.

See `examples/complex/ffi_struct.mfl`.

### Opaque handles (`ptr` and opaque `cstruct`)

Use **`ptr`** for a single opaque C pointer (held as an `int`):

```go
extern "c" {
    header "stdio.h"
    fn fopen(string, string) ptr
    fn fputs(string, ptr) i32
    fn fclose(ptr) i32
}

func main() {
    f := fopen("/tmp/out.txt", "w")
    if f == 0 { println("error") } else {
        fputs("hello from MFL\n", f)
        fclose(f)
    }
}
```

Use **`cstruct Name {}`** (empty body) for a by-value C type whose fields you
don't need in MFL (e.g. raylib's `Sound`/`Music`/`Font`). machin holds the full
C struct and passes it back to functions — you can store it in a variable or
slice, but cannot construct or field-access it.

See `examples/complex/ffi_ptr.mfl`.

### Multi-`link` and `cflags`

```go
extern "raylib" {
    cflags "-I/usr/local/include"
    link "raylib"  link "GL"  link "m"
    header "raylib.h"
    fn InitWindow(i32, i32, string)
    fn WindowShouldClose() bool
    fn CloseWindow()
}
```

Libraries are linked in declaration order; `cflags` entries are passed directly
to the C compiler. See `examples/gui/` for a working raylib desktop application.

### Callbacks into MFL (`cb` parameters)

An extern `fn` parameter of type `cb(t,…)ret` is a C function pointer. The MFL
side passes a **captureless function literal**; machin emits a small C
trampoline with exactly the declared signature and hands that to the foreign
function:

```go
extern "c" {
    header "cb.h"
    fn invoke_cb(cb(int)int, int) int
}

func main() {
    r := invoke_cb(func(n) { return n * 21 }, 2)
    println("result", r)   // 42
}
```

- The literal **cannot capture** — a raw C fn pointer has no slot for a
  closure environment, so `func(n){ println(x, n) }` over a local `x` is a
  compile error ("only captureless functions can be passed as a C callback").
- Params and return are FFI scalar types only (`cb(int)`, `cb(ptr)int`, …); a
  missing return type means `void`.
- The callback runs **wherever C calls it** — see the thread rules below.

### Libraries without a C ABI: the shim recipe (macOS frameworks)

Objective-C frameworks — ScreenCaptureKit, AVFoundation, the Accessibility
API — expose Objective-C classes and delegate protocols, not C symbols, so
they cannot be `extern`'d directly. The recipe is a thin **C-ABI shim**: a
small C or Objective-C file that wraps the framework in plain C functions,
compiled into the same binary as the generated C.

```sh
# shim.m — compiled by clang as Objective-C because of the .m extension
#import <ScreenCaptureKit/ScreenCaptureKit.h>
int64_t sc_display_count(void) { /* ... */ }
```

```go
extern "sck" {
    cflags "-I. -framework ScreenCaptureKit"
    header "shim.h"
    fn sc_display_count() int
}
```

Two mechanics make this work with no new machinery:

- `cflags` entries are passed **verbatim** to `cc` before the generated C
  file, so they can carry `-framework Name` (the `link` directive only emits
  `-l<name>`), `-I`/`-L` paths, and even extra **source files** — a `.m` path
  in `cflags` is compiled by clang as Objective-C and linked in. On the
  command line the same flags go through `machin build --cflags "..."`.
- `header "shim.h"` still supplies the C prototypes; keep the shim's public
  surface pure C (`int64_t`, pointers-as-`ptr`, `cb(...)` callbacks) so the
  `.m` side and the MFL side agree on the ABI.

For callbacks the other direction — the framework calling *into* MFL (a
`SCStreamOutput` delegate, an `AVCaptureVideoDataOutputSampleBufferDelegate`)
— declare the parameter as `cb(...)`, pass a captureless MFL function, and let
the shim adapt it: wrap the raw fn pointer in an ObjC block or a delegate
object that forwards to it.

**Thread rules for foreign-thread callbacks.** Frameworks deliver events on
their own queues — threads machin did not create (verified by
`TestFFICallbackForeignThread` and `examples/complex/ffi_foreign_cb.mfl`).
Inside such a callback:

- It must still be **captureless** — the trampoline is a bare C fn pointer.
- Keep it **allocation-free and non-blocking**. `_Thread_local` runtime state
  is fresh on a foreign thread, so the first `mfl_alloc` there falls back to
  the **shared, unsynchronized main arena** — concurrent allocation with the
  main goroutine is a data race. Scalar work, `fprintf`-style `println` of
  scalars, and sends on a `chan` of scalars (malloc + mutex, no arena) are
  safe; string building, slices, and maps are not.
- A **panic on a foreign thread has no MFL trap to land in** — it prints
  `panic: …` and exits the process. Validate on the C side or bounce work back
  to an MFL goroutine before touching MFL state.
- The robust pattern for real work: the callback only records scalars or
  sends on a channel; an MFL goroutine does the allocating.

---

## See also

- `machin guide` (`--text` for prose) — the complete, version-exact catalog of
  every keyword and builtin, generated from the compiler's own source of truth
- [`../README.md`](../README.md) — project overview and the toolchain
- [`../examples/`](../examples/) — runnable programs (`machin run <file>.mfl`)
- `machin build <file>.mfl --emit-c` — inspect the C the compiler emits
- `machin encode file.src... > file.mfl` — author readable `.src` text and
  compile it to canonical `.mfl` (see [Authoring](#authoring-machin-encode)
  above); [`../framework/`](../framework/) is a worked example
