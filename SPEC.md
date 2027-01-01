# The MFL Language Specification

Version 0.154.1

MFL (Machine-First Language) is a statically-typed, Go-flavored backend language
**shaped for machine authoring**: minimal syntax, no type annotations, one
canonical function per line. Its on-disk form is plain canonical text; it is
compiled to native code through C. This document specifies the language as
implemented by the `machin` toolchain.

> This is a reference specification. For a gentler tour see
> [`docs/LANGUAGE.md`](docs/LANGUAGE.md); for runnable programs see
> [`examples/`](examples/).

---

## 1. Overview

- **Machine-first.** The language is shaped for agents to write and edit
  cheaply: terse, type-inferred, and laid out one normalized declaration per
  line (a blank line between declarations). The source is plain canonical text —
  greppable and diffable — not a form humans would enjoy authoring, but one they
  state intent toward and let agents produce. A dense base64 "packed" form is
  available via `machin pack` for distribution; `machin run` reads either.
- **Statically typed, no annotations.** Every value has a type known at compile
  time, inferred by unification. There is no type syntax except struct field
  types and the element types in `make`/composite literals.
- **Compiled, native.** Programs are translated to C99 and compiled with
  `cc -O2`. Values are unboxed; performance matches hand-written C.

---

## 2. Program structure

A `.mfl` file is a sequence of **declarations**, one normalized declaration per
non-blank line, a blank line between them. The canonical form is *tightened*:
whitespace adjacent to an operator or punctuation token is dropped (it only
remains where the lexer needs it, between two word tokens), which lowers the
token cost of writing and editing without changing meaning:

```
func fib(n){if n<2{return n}return fib(n-1)+fib(n-2)}

func main(){println(fib(10))}
```

Each line is exactly one top-level declaration: a **function** (`func ...`) or a
**struct type** (`type ...`), in the grammar described in the rest of this
document. Whitespace within a declaration is insignificant except as a token
separator, so spaced-out input is accepted and `encode` produces the tight
canonical form. A line that contains no whitespace is treated as a
base64-**packed** declaration and decoded first, so `machin pack` output also
loads. (The grammar examples below are shown spaced for readability; both forms
parse identically.)

A program must define a function named `main` with no parameters and no return
value; it is the entry point.

The toolchain commands:

| Command | Effect |
|---------|--------|
| `machin run <file.mfl>` | compile to native and execute |
| `machin build <file.mfl> [-o out]` | compile to a native binary |
| `machin build <file.mfl> --emit-c` | print the generated C |
| `machin encode <src>` | encode loose declaration text into canonical `.mfl` |
| `machin pack <file.mfl>` | emit the dense base64 form (distribution) |
| `machin guide [--text]` | print the full feature catalog (JSON by default) — keywords, builtins, idioms, gotchas — for agents to load in one call |

`machin encode <src...>` is the authoring path: it accepts one or more `.src`
files of loose, Go-like declaration text (any whitespace, comments allowed),
concatenates them in the order given, splits the combined text into
per-function blocks, strips comments, and normalizes each block to one
canonical line. The result is parsed and type-checked before being printed, so
`encode` fails on a type error instead of emitting a broken `.mfl`.
`--no-check` canonicalizes only (no parse, no typecheck), so one file of a larger
program — with no `main`, and calls or types defined elsewhere — encodes alone;
syntax errors then surface only when the whole program is built. Passing
multiple files lets a shared module (e.g. a framework) precede an
app-specific file — see [`docs/LANGUAGE.md`](docs/LANGUAGE.md#authoring-machin-encode)
and [`framework/`](framework/) for a worked example.

---

## 3. Lexical elements

The decoded text of a declaration is tokenized as follows.

- **Comments.** `// ...` to end of line. (Stripped during encoding; not present
  in the canonical single-line form.)
- **Identifiers.** `[A-Za-z_][A-Za-z0-9_]*`. `_` is the blank identifier.
- **Integer literals.** decimal (`42`), hex (`0xff`), binary (`0b1010`), or octal
  (`0o17`); underscores allowed as digit-group separators in any base
  (`1_000_000`, `0xff_00`). Underscores may only sit between digits — a leading,
  trailing, or doubled `_` is a parse error.
- **Float literals.** digits with a `.`, e.g. `3.14`, `0.5`, or with a decimal
  exponent (`e`/`E`, optionally signed), e.g. `1e3`, `1.5e-9`, `6.022e23` — a
  literal carrying an exponent is a float even without a `.` (`1e3`). Underscores
  are likewise allowed as separators between digits in either the mantissa or the
  exponent (`3_000.5`, `1_000e1_0`).
- **String literals.** `"..."` with escapes `\n \t \r \" \\`. Any other escape
  (`\x41`, `\0`, ...) is a lex error. No `\uXXXX`
  escape form — embed non-ASCII as raw UTF-8 bytes in the source file instead
  (a tool generating `.src`/`.mfl` text should emit real UTF-8, not escape it —
  e.g. Python's `json.dumps(..., ensure_ascii=False)`).
- **Keywords.** `func return if else while for range true false nil var go type
  struct chan make map arena extern export break continue select`.
- **Operators and punctuation.** `+ - * / % & | ^ << >> == != < <= > >= && || ! = := <- .
  : , ; ( ) { } [ ]`.

---

## 4. Types

| Type | Description | C representation |
|------|-------------|------------------|
| `int` | 64-bit signed integer | `int64_t` |
| `float` | IEEE-754 double | `double` |
| `bool` | boolean | `int` (0/1) |
| `string` | immutable text; zero value `""` | `char*` |
| `bytes` | NUL-safe binary buffer (pointer + length) | `mfl_bytes` |
| `[]T` | slice of `T` (header + backing array) | `mfl_slice` |
| `map[K]V` | hash map, `K` is `int` or `string` | `mfl_map*` |
| `chan T` | channel of `T` | `mfl_chan*` |
| `func(...) R` | function value / closure | `mfl_closure` |
| named `struct` | record of typed fields | generated `struct` |

Types are **inferred**: a binding's type is determined by how it is used.
Mixing incompatible types is a compile-time error. An integer literal has a
flexible numeric type that resolves to `int` unless unified with a `float`.

### 4.1 Zero values

`int`/`bool` → `0`, `float` → `0.0`, `string` → `""`, slice/map/chan/func → an
empty/null value. A map read of an absent key yields the value type's zero value.

### 4.2 What assignment shares

A slice is a header — pointer, length, capacity — so `b := a` copies the header
and **shares the elements**. So does passing a slice to a function, returning
one, and assigning a struct that contains one:

```
a := []int{1, 2}
b := a
b[0] = 9        // a[0] is now 9

type Box struct { v []int }
p := Box{}
p.v = a
q := p          // q.v and p.v are the same elements
```

Maps and channels are references and behave the same way. Scalars and strings
are values (a string is immutable, so sharing its bytes is unobservable), and a
struct of only scalars is copied entire.

This is Go's semantics and the same defaults, and it is what makes passing a
large structure cheap. When you need a value that cannot be written through
from elsewhere, `copy(v)` (§8) returns one.

---

## 5. Declarations

### 5.1 Struct types

```go
type User struct {
    name   string
    age    int
    tags   []string
}
```

A field type is `int`, `float`, `bool`, `string`, `bytes`, `[]T`, `map[K]V`,
`func` (a function value), or another struct name. Structs have **value semantics**:
assigning or passing one copies it.

The `func` type denotes a function value whose signature is inferred from use —
it lets closures be stored in slices, maps (`make(map[string]func)`), and struct
fields, which is how a router keeps a table of handlers.

### 5.2 Functions

```go
func add(a, b) { return a + b }
```

Parameters are untyped in the syntax; their types are inferred. A function may
return zero, one, or several values (§9). Functions are **implicitly generic**
(§11).

The last parameter may be **variadic**, written `name...`. It collects the
trailing call arguments into a slice:

```go
func sum(nums...) {            // nums is a slice
    t := 0
    for _, n := range nums { t = t + n }
    return t
}

sum(1, 2, 3)                   // collect: nums = []int{1, 2, 3}
sum(xs...)                     // spread: nums = xs
```

### 5.3 Variables

```go
x := expr      // declare, type inferred from expr
var x = expr   // same (inside a function)
x = expr       // assign (x must exist; types must match)
```

Variables have **function scope** (a name denotes one binding, of one type,
throughout the function body).

A `var name = expr` written at **top level** (not inside a function) is a
**package global**: a single mutable binding shared by every function, its type
inferred from the initializer and uses. Unlike a local it persists for the life
of the program (and, under the wasm target, across exported-function calls — so a
component can own its state). `=` to its name assigns the global; `:=` inside a
function introduces a local that may shadow it. Globals are in scope inside
closures too (referenced directly, not captured). Their initializers run once at
startup (before `main`; at `_initialize` for a wasm reactor).

---

## 6. Expressions

- **Literals:** integer, float, string, `true`, `false`. `nil` is a reserved
  keyword and parses as a literal expression, but it is **not yet implemented**:
  it is rejected with a type-check error wherever it appears, since no value
  type accepts it yet (no slice/map/chan/func-optional support). See §16.
- **Composite literals:** `[]T{...}`, `T{f: v, ...}` / `T{v, ...}`.
- **Construction:** `make(map[K]V)`, `make(chan T)`, `func(params){...}`.
- `make([]T, n)` / `make([]T, len, cap)` — a preallocated slice; elements zeroed, capacity clamped to at least the length.
- **Operators**, by increasing precedence:
  `||` · `&&` · `== != < <= > >=` · `+ - | ^` · `* / % << >> &` · unary `- ! ^ <-`.
- **Bitwise** `& | ^ << >>` (and unary `^`, complement) are **`int`-only** —
  Go semantics and precedence (`<< >> &` bind like `* / %`; `| ^` like `+ -`).
  A shift count outside 0..63 is defined: `<<` gives 0 and `>>` gives the sign
  fill (0 or -1). A negative count counts as out of range (Go panics instead).
- **Arithmetic** `+ - * / %`: numeric operands. `/` of two `int` is integer
  division; `%` is `int`-only. A flexible numeric **literal** promotes to `float`
  on contact (`3.0 + 2`), but a **concrete** `int` — a function return, `byte_at`,
  `len`, a typed parameter, an `int`-slice element — does **not**; mixing it with
  a `float` is an `int vs float` error. Convert it with `float(x)` (and `int(x)`
  the other way). The same applies to `f32`/`f64` fields of FFI `cstruct`s.
- **`+`** on two `string`s concatenates.
- **Comparisons** yield `bool`; `&&`/`||` short-circuit.
- **Indexing** `x[i]`: slice (by `int`) or map (by key); also map/slice
  assignment `x[i] = v`.
- **Slice-range** `x[lo:hi]` (also `x[lo:]`, `x[:hi]`; `lo` defaults 0, `hi`
  defaults `len(x)`): on a slice it always returns a fresh copy and panics on
  out-of-range bounds; on a `string`/`bytes` it behaves like
  `substr`/`bytes_sub` — bounds-clamped, fresh copy.
- **Field access** `x.f` and assignment `x.f = v`.
- **Calls** `f(args)`; a function value may also be called: `g()(x)`, `fs[i](x)`.
- **Receive** `<-ch`.
- **Evaluation order** is **left-to-right** (as in Go): the operands of a binary
  operator, the arguments of a call, the elements of a slice/struct literal, and
  the values of a multi-return `return` are evaluated in source order, so their
  side effects are sequenced predictably.

---

## 7. Statements

- Expression statement, assignment (`=`, `:=`, `var`).
- Multiple/parallel assignment: `a, b := f()` / `a, b = e1, e2` (§9).
- `if cond { ... } else if cond { ... } else { ... }` — conditions are `bool`.
- Loops:
  - `while cond { ... }`
  - `for cond { ... }` and `for { ... }` (infinite)
  - `for k, v := range x { ... }` over a slice (index, element), map (key,
    value), or string (index, 1-char). Either variable may be `_`.
  - `for v := range ch { ... }` over a channel: receives each value until the
    channel is closed and drained, then ends. One variable (the element).
  - `v, ok := <-ch` (comma-ok receive): `ok` is `false` once the channel is
    closed and drained (`v` is then the zero value). Works standalone and as a
    `select` case (`case v, ok := <-ch:`); a closed channel makes its select case
    ready, firing with `ok == false`.
  - `break` exits the innermost loop; `continue` skips to its next iteration.
- `return`, `return e`, `return e1, e2`.
- `x[i] = v`, `x.f = v`.
- `ch <- v` (send).
- `go f(args)` (§10).
- `select { case v := <-ch: ... case ch <- x: ... default: ... }` — waits on
  multiple channel ops; the first ready case runs (receives are tried before
  sends, in source order), `default` runs if none is ready, and with no default
  and nothing ready it blocks. `break`/`continue` inside a case affect the
  enclosing loop (not the select); use a flag to leave a `for`+`select`.

---

## 8. Builtins

| Builtin | Signature | Purpose |
|---------|-----------|---------|
| `print`, `println` | `(...) -> ` | write arguments (no / trailing newline) |
| `input` | `() -> string` | read one line from stdin (newline stripped; `""` at EOF) |
| `read_stdin` | `() -> string` | read all of stdin verbatim until EOF (exact bytes; no line splitting) |
| `args` | `() -> []string` | command-line arguments (`args()[0]` is the program path) |
| `env` | `(string) -> string` | environment variable (`""` if unset) |
| `now` | `() -> int` | wall-clock time in Unix seconds |
| `now_ms` | `() -> int` | wall-clock time in milliseconds (for latency) |
| `mono_ns` | `() -> int` | monotonic nanoseconds for measuring durations (unspecified zero point; resolution depends on the OS) |
| `time_fields` | `(int) -> []int` | decompose a Unix timestamp (local time) → `[year, month(1-12), day, hour, minute, second, weekday(0=Sun), yearday]` |
| `time_format` | `(int, string) -> string` | format a Unix timestamp (local time) with a `strftime(3)` pattern (`%Y %m %d %H %M %S %A %B %z %Z %F %T` …) |
| `time_format_utc` | `(int, string) -> string` | like `time_format` but in UTC (`gmtime`) — the form iCalendar / RFC-3339 timestamps want |
| `time_make` | `(int, int, int, int, int, int) -> int` | build a Unix timestamp from local calendar fields `(year, month, day, hour, minute, second)` — inverse of `time_fields`; `mktime(3)` normalizes out-of-range fields |
| `parse_int` | `(string) -> int` | parse an integer (0 if not numeric) |
| `parse_float` | `(string) -> float` | parse a float (0 if not numeric) |
| `f64_bits` | `(float) -> int` | reinterpret a `float`'s IEEE-754 bits as an `int` (for byte serialization) |
| `f64_from_bits` | `(int) -> float` | the inverse: an `int` bit pattern → `float` |
| `ult` | `(int, int) -> bool` | unsigned `a < b` |
| `udiv`, `urem` | `(int, int) -> int` | unsigned `/` and `%`; a zero divisor behaves as for `/` and `%` (`--safe` panics) |
| `umulh` | `(int, int) -> int` | high 64 bits of the unsigned 128-bit product |
| `ushr` | `(int, int) -> int` | logical (zero-filling) right shift (`>>` is arithmetic); a count outside 0..63 gives 0 |
| `exit` | `(int) -> ` | terminate the process with a status code |
| `flush` | `() -> ` | flush buffered stdout (for prompt output through a pipe) |
| `arena_reset` | `() -> int` | free the current goroutine's value-arena in place (keeps a long-running single-actor server's RSS flat); unchecked — caller asserts no arena value is still reachable (§13) |
| `raw_mode` | `(int) -> int` | put the terminal in cbreak/no-echo mode (`1`), the same with signal keys off so Ctrl-C arrives as a byte (`2`), or restore it (`0`); also restored on exit and on SIGINT/SIGTERM/SIGHUP/SIGQUIT, not on SIGKILL (TUIs/games) |
| `read_key` | `() -> string` | non-blocking single-key read: a 1-char string, or `""` if no key is waiting (needs `raw_mode` for live input) |
| `read_file` | `(string) -> string` | read a whole file ("" on error) |
| `write_file` | `(string, string) -> int` | write a file (bytes written; -1 on error) |
| `list_dir` | `(string) -> []string` | directory entries (excludes `.`/`..`) |
| `mkdir` | `(string) -> int` | create a directory (0 ok; -1 on error) |
| `len` | `(string\|slice\|map) -> int` | length |
| `str` | `(int\|float\|bool\|string) -> string` | format a value: a number, a bool (`"true"`/`"false"`), or a string (identity) |
| `int` | `(number) -> int` | truncate to int |
| `float` | `(number) -> float` | `int` → `float` (identity on `float`); there is no implicit `int`→`float`, so a concrete `int` needs this to enter float arithmetic |
| math | `(number[, number]) -> float` | native libm (linked `-lm` only when used): `sin` `cos` `tan` `asin` `acos` `atan` `atan2` `sqrt` `cbrt` `pow` `exp` `log` `log2` `log10` `floor` `ceil` `round` `trunc` `abs` `fmod` `hypot`, and `pi()`. Numeric in, `float` out. An `extern` of the same name shadows the builtin. |
| `noise2`/`noise3` | `(number, ...) -> float` | Perlin gradient noise (2D / 3D), deterministic, ~`[-1,1]`, smooth. Layer it (fbm) for procedural terrain. Links `-lm`; emitted only when used. |
| `append` | `([]T, T) -> []T` | grow a slice |
| `has`, `delete` | `(map, K) -> bool` / `-> ` | membership / removal |
| `keys` | `(map[K]V) -> []K` | a map's keys |
| `copy` | `(T) -> T` | a value sharing no backing storage with its argument. Slices, maps and structs are rebuilt recursively; scalars and strings are returned as they are (strings are immutable, so a shared pointer is indistinguishable from a private one). A channel or a function value is refused, because a copy of either would be an alias. **The opt-out from §4.2.** |
| `freeze` | `(T) -> T` | mark a value read-only-shared for `go` arguments (§10): its arena-backed payload is copied once into the main arena, and every goroutine it is passed to shares that one copy instead of deep-copying per worker. Identity at the type level; the compiler tracks which names hold frozen values and skips the argument marshaling for them. Writes through a frozen value — `s[i] = v`, `s.f = v`, `append(s, x)`, `delete(s, k)`, or handing it to a function that writes through the parameter — are compile errors; rebinding the name ends the mark. `freeze` always copies, even from the main arena, so the frozen payload is distinct from every writable alias. Channel sends still copy (§12). |
| `json` | `(any) -> string` | serialize to JSON; a float is written with the fewest digits that read back as the same value (`str` keeps 6 significant digits) |
| `parse` | `(string, T{}) -> T` | parse JSON into `T`'s type (witness) |
| `json_valid` | `(string) -> bool` | strict RFC 8259 check of the whole string: one value, no trailing data, valid UTF-8, nesting ≤ 512. `parse` never fails and `json_get` only scans as far as its path, so check untrusted input with this first. Syntax only, not field types. |
| `json_get` | `(string, string) -> (string, string)` | value at a jq-style path → `(value, err)`; `value` is raw JSON text, `err` is `""`/`"notfound"`/`"path"`/`"parse"`. Multi-assign only. |
| `http_body` | `(string) -> string` | body of an HTTP message |
| `substr` | `(string, int, int) -> string` | substring |
| `index` | `(string, string) -> int` | first index, or `-1` |
| `contains`, `has_prefix`, `has_suffix` | `(string, string) -> bool` | text tests |
| `charat` | `(string, int) -> string` | 1-character string |
| `to_upper`, `to_lower`, `trim` | `(string) -> string` | case / whitespace |
| `replace` | `(string, string, string) -> string` | replace all |
| `split` | `(string, string) -> []string` | split |
| `join` | `([]string, string) -> string` | join |
| `base64_encode` | `(string) -> string` | base64-encode text (standard, padded) |
| `base64_decode` | `(string) -> string` | base64-decode (lenient: standard + url-safe; ignores padding) |
| `bytes` | `(string) -> bytes` | a `bytes` value from a string's raw bytes |
| `bytes_str` | `(bytes) -> string` | `bytes` → string (NUL-terminated; truncates at an embedded `0`) |
| `to_hex` | `(bytes) -> string` | lowercase hex of a `bytes` value |
| `from_hex` | `(string) -> bytes` | parse hex → `bytes` (skips non-hex chars) |
| `byte_at` | `(bytes, int) -> int` | byte value 0–255 at an index (`-1` if out of range) |
| `bytes_sub` | `(bytes, int, int) -> bytes` | sub-range `[start, end)` |
| `bytes_concat` | `(bytes, bytes) -> bytes` | concatenate two `bytes` values |
| `bytes_xor` | `(bytes, bytes) -> bytes` | XOR with a repeating key (empty key: a copy) |
| `read_bytes_exact` | `(int, int) -> bytes` | exactly n bytes from an fd; empty if it ends, errors or times out first |
| `zlib_compress` | `(bytes, int) -> bytes` | zlib-compress raw bytes at the given level (`0`-`9`, `-1` for default `6`); links `-lz` only when used |
| `zlib_decompress` | `(bytes) -> bytes` | zlib-decompress a raw zlib stream back to raw bytes; empty `bytes` on an invalid stream |
| `deflate_compress` | `(bytes, int) -> bytes` | raw-deflate compress (zip method 8 — no zlib header/Adler trailer) at the given level; the payload a zip entry stores |
| `deflate_decompress` | `(bytes[, int]) -> bytes` | raw-deflate decompress (zip/xlsx/ods/docx entries); the optional second arg bounds the output size in bytes — pass the uncompressed size from the zip directory for untrusted archives; empty `bytes` on an invalid stream or if a given bound is exceeded (unbounded without it — trusted input only) |
| `crc32` | `(bytes) -> int` | CRC-32 (IEEE — the zip/gzip entry checksum) of `bytes` as an `int` in `0`–`4294967295` |
| `image_decode` | `(bytes) -> int` | decode an encoded image (PNG/JPEG/TGA/BMP/GIF/…) to an image handle (`0` on failure) |
| `image_free` | `(int)` | release an image handle's pixels |
| `image_width` / `image_height` / `image_channels` | `(int) -> int` | image geometry; channels is the sample layout `image_pixels` returns (1 gray, 2 gray+alpha, 3 RGB, 4 RGBA) |
| `image_pixels` | `(int) -> bytes` | raw interleaved samples, `w*h*channels` bytes row-major |
| `image_resize` | `(int, int, int) -> int` | scale an image to `w`×`h` → new handle (`0` on failure) |
| `image_encode` | `(int, string, int) -> bytes` | encode an image as `"png"`, `"jpg"`/`"jpeg"`, `"bmp"` or `"tga"` bytes; the int is JPEG quality (ignored by lossless formats) |
| `image_diff` | `(int, int) -> int` | mean absolute per-sample difference of two same-size images, `0`–`255` (`-1` on bad handle or size mismatch) — the change-gate metric |
| `rand_bytes` | `(int) -> bytes` | `n` cryptographically-random bytes (CSPRNG) |
| `sha256_bytes` | `(bytes) -> bytes` | SHA-256 of binary → 32-byte digest (binary-safe) |
| `hmac_sha256_bytes` | `(bytes, bytes) -> bytes` | HMAC-SHA256(key, msg) → 32 bytes |
| `hkdf_sha256` | `(bytes, bytes, bytes, int) -> bytes` | HKDF-SHA256(ikm, salt, info, length) |
| `pbkdf2_sha256` | `(bytes, bytes, int, int) -> bytes` | PBKDF2-HMAC-SHA256(password, salt, iterations, dklen) |
| `argon2d` / `argon2i` / `argon2id` | `(bytes, bytes, int, int, int, int) -> bytes` | Argon2 password KDF (RFC 9106) — (password, salt, iterations, memoryKiB, parallelism, outLen) -> outLen-byte key; memoryKiB capped at 4 GiB; empty bytes on bad params/alloc |
| `x25519_pub` | `(bytes) -> bytes` | X25519 public key from a 32-byte private key |
| `x25519_shared` | `(bytes, bytes) -> bytes` | X25519 ECDH shared secret (my private, their public) |
| `ed25519_pub` | `(bytes) -> bytes` | Ed25519 public key from a 32-byte seed |
| `ed25519_sign` | `(bytes, bytes) -> bytes` | Ed25519 signature (seed, msg) → 64 bytes |
| `ed25519_verify` | `(bytes, bytes, bytes) -> bool` | Ed25519 verify (pub, msg, sig) |
| `aes_gcm_encrypt` | `(bytes, bytes, bytes, bytes) -> bytes` | AES-GCM (key, iv, plaintext, aad) → ciphertext‖16-byte tag |
| `aes_gcm_decrypt` | `(bytes, bytes, bytes, bytes) -> bytes` | AES-GCM decrypt → plaintext (empty `bytes` on auth failure) |
| `aes_cbc_encrypt` | `(bytes, bytes, bytes) -> bytes` | AES-CBC (key, iv, plaintext), PKCS#7 padded |
| `aes_cbc_decrypt` | `(bytes, bytes, bytes) -> bytes` | AES-CBC decrypt → plaintext (empty on bad padding) |
| `xeddsa_sign` | `(bytes, bytes, bytes) -> bytes` | XEdDSA signature over Curve25519 `(priv32, msg, random64)` → 64 bytes (Signal/WhatsApp identity signatures); links libsodium |
| `xeddsa_verify` | `(bytes, bytes, bytes) -> bool` | XEdDSA verify `(curve25519 pub32, msg, sig64)`; links libsodium |
| `keccak256` | `(bytes) -> bytes` | Keccak-256 (Ethereum's hash — NOT NIST SHA3-256, different padding) → 32-byte digest |
| `secp256k1_pubkey` | `(bytes) -> bytes` | secp256k1 public key from a 32-byte private key → 65-byte uncompressed point (`0x04‖X‖Y`) |
| `secp256k1_sign_recoverable` | `(bytes, bytes) -> bytes` | secp256k1 ECDSA sign `(priv32, hash32)` → 65-byte `r‖s‖v` (EIP-2 canonical low-S; `v` is 27/28) |
| `secp256k1_recover` | `(bytes, bytes) -> bytes` | secp256k1 ECDSA recover `(hash32, sig65)` → the 65-byte uncompressed pubkey (empty `bytes` if invalid); same math as Solidity's `ecrecover` |
| `url_encode` | `(string) -> string` | percent-encode for URLs (RFC 3986: keeps `A-Za-z0-9-._~`, encodes the rest, space → `%20`) |
| `url_decode` | `(string) -> string` | percent-decode a URL component (lenient: `+` → space, malformed `%XX` passes through) |
| `sha256` | `(string) -> string` | SHA-256 of text, lowercase hex |
| `hmac_sha256` | `(string, string) -> string` | HMAC-SHA256(key, message), lowercase hex |
| `sqlite_open` | `(string) -> int` | open/create a SQLite db file → handle (0 on fail); `:memory:` for in-memory |
| `sqlite_exec` | `(int, string[, []string]) -> int` | run SQL with no result; an optional `[]string` binds the `?` placeholders (injection-safe); returns the sqlite3 result code — `0` on success, nonzero on failure (e.g. `5` BUSY, `19` CONSTRAINT); handles open with a 5s `busy_timeout` so lock races wait rather than silently drop the write |
| `sqlite_query` | `(int, string[, []string]) -> string` | run a SELECT → JSON array of row objects; an optional `[]string` binds the `?` placeholders; `""` on failure (`"[]"` is a valid empty result), `sqlite_errmsg` says why; composes with `json_get` |
| `sqlite_errmsg` | `(int) -> string` | the db handle's most recent error message (`""` for a bad handle) |
| `sqlite_close` | `(int) -> int` | close the database |
| `regex_match` | `(string, string) -> bool` | does a POSIX ERE pattern match anywhere in s |
| `regex_find` | `(string, string) -> string` | first ERE match in s (`""` if none) |
| `regex_groups` | `(string, string) -> []string` | first match's groups: `[0]` whole, `[1..]` captures (`[]` if none) |
| `regex_replace` | `(string, string, string) -> string` | replace all ERE matches in s with repl; `repl` is inserted literally — no `\1`/`$1` backreferences |

An invalid ERE pattern (a `regcomp` failure) is not an error — there's no error channel, so each `regex_*` builtin silently falls back to its benign default: `regex_match`→`false`, `regex_find`→`""`, `regex_groups`→`[]`, `regex_replace`→`s` unchanged. See `examples/complex/grep.mfl`.
| `sleep` | `(int) -> ` | pause (milliseconds) |
| `dial` | `(string, int) -> int` | connect to host:port; an fd, or -1 on failure |
| `peer_addr` | `(int) -> string` | the remote address of a connected socket fd |
| `sock_read` | `(int) -> (bytes, string)` | one read of up to 64 KiB: the data with `""`, or empty with `"eof"` (orderly close, or reading was shut down), `"timeout"` (`socket_timeout` expired; Windows reports a dropped connection with the same code, so there it does not prove the connection is alive), `"reset"` (connection reset by peer) or `"error"`. `read_bytes` returns empty for all of these. Multi-assign only. In a long-lived goroutine wrap each read in `arena { }`: each read keeps its 64 KiB buffer until the goroutine ends |
| `sock_reset` | `(int) -> int` | abort a connected TCP socket so the peer sees a reset; wakes a blocked read; `0` ok, `-1` not done. Linux only (elsewhere always `-1`). The descriptor still needs `close` |
| `sock_shutdown` | `(int, string) -> int` | shut down `"read"`, `"write"` or `"both"` directions of a socket; `0` ok, `-1` error (including any other value). `"write"` gives the peer end of stream while reading still works. On Linux, shutting down reading also wakes a read blocked in another goroutine; on Windows `"read"` did not, so set `socket_timeout` there. The fd still needs `close` |
| `dial_timeout` | `(string, int, int) -> (int, string)` | `dial` with a limit in milliseconds: `(fd, "")`, or `-1` with `"refused"`, `"timeout"`, `"unreachable"`, `"dns"` or `"error"`. One budget covers all resolved addresses; it bounds the connect, not name resolution; `ms <= 0` adds no limit. The fd is blocking. Multi-assign only |
| `socket_timeout` | `(int, int) -> int` | set a read/write timeout (milliseconds) on a socket fd |
| `udp_socket` | `(int) -> int` | bind a UDP socket to a port (`0` = an ephemeral port); an fd, or -1 on failure. Shares `close`/`socket_timeout` with a TCP fd, but not `read`/`write` — a datagram socket has no fixed peer to answer |
| `udp_sendto` | `(int, string, int, bytes) -> int` | send one datagram to host:port; bytes sent, or -1. All-or-nothing — no partial-send loop, unlike `write_bytes` |
| `udp_recvfrom` | `(int) -> (bytes, string, int)` | receive one datagram as `(payload, sender ip, sender port)`. A timeout or error gives an empty payload with port `0`, so `port != 0` distinguishes it from a datagram that genuinely carried no payload. Multi-assign only. |
| `listen`, `accept` | `(int) -> int` | open / accept on a TCP socket; `listen` returns `-1` if the port cannot be bound; accepted sockets get `TCP_NODELAY` |
| `listen_on` | `(string, int) -> int` | `listen` bound to a specific address (`""`/`"0.0.0.0"` = every interface); `-1` on failure, with a `perror` line on stderr |
| `listen_on_err` | `(string, int) -> (int, string)` | silent `listen_on`: `fd, why := listen_on_err(host, port)` gives `(fd, "")` or `(-1, reason)` and prints nothing. Multi-assign only |
| `proc_spawn`, `proc_write`, `proc_close_stdin`, `proc_read_line`, `proc_kill`, `proc_wait` | `(string) -> int`, `(int, bytes) -> int`, `(int) -> int`, `(int) -> string`, `(int) -> int`, `(int) -> int` | streaming subprocess pipes: `proc_spawn(cmd)` runs a shell command with stdin/stdout piped (stderr inherited) and returns a handle (`-1` on failure); `proc_write` feeds stdin, `proc_read_line` returns one stdout line including its newline (`""` = EOF), `proc_kill` sends SIGTERM, `proc_wait` closes stdin, reaps and frees the handle, returning the exit code (128+signal if killed). POSIX only; Windows `proc_spawn` returns `-1` |
| `read`, `write` | `(int[, string]) -> string\|int` | socket/fd I/O — concurrent `write`/`write_bytes` calls on one fd run one at a time, so their bytes never interleave; `read` is one `read(2)` of up to 65535 bytes, not a whole message; loop `read_bytes` (NUL-safe) to reassemble a complete request (see `framework/machweb.src`'s `read_request_bytes`, and issue #91) |
| `close` | `(int\|chan) -> ` | close a socket/fd, or a channel (dispatched by argument) |
| `chan_free` | `(chan T) -> ` | free a channel and any messages still queued in it; the channel must not be used afterwards, and no other goroutine may hold it. A channel made inside an `arena { }` block is reclaimed automatically at block exit and needs no `chan_free`. Double free panics; freeing under a blocked plain receive or a spinning `select` panics; and while the freed header is quarantined (~1024 later frees) a stale second free or any later use panics too. Past that window the checks are blind (like `free`). A `--safe` build keeps every `chan_free`'d header and never expires the checks (arena-reclaimed channels still use the bounded ring) |
| `https_get` | `(string) -> string` | HTTPS GET over TLS; response body ("" on error) |
| `https_post` | `(string, string) -> string` | HTTPS POST (JSON body) over TLS; response body |
| `http_get` | `(string) -> (int, string, string)` | GET (plain `http://` or `https://`) returning `(status, body, err)`; `err==""` ⇒ a complete response, else status 0, body "" and a reason (§8.1). Multi-assign only. |
| `http_request` | `(string, string, []string, string) -> (int, string, string)` | authenticated HTTP(S): `(method, url, header lines, body)` → `(status, body, err)`. Each header is a `"Key: Value"` line (e.g. `"Authorization: Bearer …"`); the caller owns `Content-Type`. A header line holding CR or LF is refused (`err == "header"`). See §8.1. Multi-assign only. |
| `wss_open` | `(string[, []string]) -> int` | open a `wss://` WebSocket; a connection handle, or 0 on failure. The optional second argument is `"Key: Value"` header lines added to the HTTP/1.1 upgrade request (e.g. `"Authorization: Bearer …"` for a server that authenticates the handshake); a line containing CR or LF is refused, returning 0 without dialling |
| `wss_send` | `(int, string) -> int` | send a text message on a WebSocket |
| `wss_recv` | `(int) -> string` | next message (blocks); `""` on close (auto ping/pong) |
| `wss_send_bin` | `(int, bytes) -> int` | send a binary message (opcode `0x2`) — NUL-safe |
| `wss_recv_bin` | `(int) -> bytes` | next message as `bytes` (blocks); empty `bytes` on close |
| `wss_close` | `(int) -> int` | send close and tear down the connection |
| `ws_open` | `(string[, []string]) -> int` | open a `ws://` WebSocket (cleartext — the `wss_*` sibling, no TLS); a connection handle, or 0 on failure. Same optional `"Key: Value"` header lines and CR/LF refusal as `wss_open` |
| `ws_send` | `(int, string) -> int` | send a text message on a `ws://` connection |
| `ws_recv` | `(int) -> string` | next message (blocks); `""` on close (auto ping/pong) |
| `ws_send_bin` | `(int, bytes) -> int` | send a binary message (opcode `0x2`) — NUL-safe |
| `ws_recv_bin` | `(int) -> bytes` | next message as `bytes` (blocks); empty `bytes` on close |
| `ws_close` | `(int) -> int` | send close and tear down the connection |
| `tls_server_ctx` | `(string, string) -> int` | load a cert+key (PEM files) → a server TLS context handle (0 on fail); for terminating HTTPS/TLS yourself, see `serve_tls` |
| `tls_accept` | `(int, int) -> int` | `(ctx, fd)` — complete a server-side TLS handshake on an `accept()`'d fd → a tls handle (0 on fail) |
| `tls_client_fd_ca` | `(int, string, string) -> int` | `(fd, hostname, ca_pem)` — like `tls_client_fd`, but verifies against only the given PEM CA(s) (private-CA LAN devices); never skips verification (0 on fail) |
| `tls_client_fd_pin` | `(int, string) -> int` | `(fd, sha256_hex)` — accept exactly the leaf certificate whose DER SHA-256 matches; for devices with an unpublished CA (0 on fail) |
| `tls_session_get` / `tls_client_fd_resume` / `tls_session_reused` | `(int) -> string` / `(int, string, string, string) -> int` / `(int) -> int` | export a client TLS session (hex) and resume it on another fd (FTPS data connections); `ca_pem` "" = public bundle |
| `tls_client_fd` | `(int, string) -> int` | `(fd, hostname)` — the STARTTLS primitive: upgrade an already-connected, plaintext-negotiated fd to a verified TLS handle in place (0 on fail) |
| `tls_read` | `(int) -> string` | read one chunk from a tls handle (blocks; `""` at EOF/error) |
| `tls_read_bytes` | `(int) -> bytes` | read one chunk from a tls handle as raw bytes, NUL-safe |
| `tls_write` | `(int, string) -> int` | write to a tls handle |
| `tls_write_bytes` | `(int, bytes) -> int` | write raw bytes to a tls handle, NUL-safe |
| `tls_close` | `(int) -> int` | shut down a tls handle and close its underlying fd |

### 8.1 HTTP client

**HTTP client** (`http_get`, `http_request`, `https_get`, `https_post`).
`err` is `""` only for a complete response; otherwise status is 0, the body is
`""`, and `err` is one of `dns`, `connect`, `tls`, `timeout`, `url`, `scheme`,
`method`, `header`, `empty` (closed without a reply), `truncated` (closed before
the headers, `Content-Length` or last chunk were complete), `response` (not
HTTP), `read` (the connection broke) or `nul` (the body has a zero byte, which a
string cannot hold). A body delimited only by the connection closing cannot be
checked for truncation. `https_get`/`https_post` return `""` for all of these.

The method must be an HTTP token. A URL with a control character, `user@`
part or invalid port is refused; spaces in the path or query are sent as `%20`.
Redirects are followed (relative `Location` included). A redirect that changes
scheme, host or port forwards only these caller headers: `Accept`,
`Accept-Charset`, `Accept-Encoding`, `Accept-Language`, `Cache-Control`,
`Content-Encoding`, `Content-Language`, `Content-Type`, `Pragma`, `Range`,
`User-Agent` and the `If-*` conditionals. A 307/308 re-sends the body, also to
another host, except from `https` to `http`, where the 3xx is returned instead.

| environment variable | default | meaning |
|---|---|---|
| `MFL_HTTP_TIMEOUT_MS` | 300000 | longest wait on one socket step (connect, TLS handshake, each send or receive); not a total deadline, and DNS is not covered (nor is connect on Windows). 0 disables |
| `MFL_HTTP_MAX_REDIRECTS` | 5 | redirects followed; 0 returns the 3xx |
| `MFL_WS_MAX_MESSAGE` | 67108864 | largest message `ws_recv`/`wss_recv` (and `_bin`) accept; a larger one closes the connection (1009) and reads as closed |

`ws_open`/`wss_open` return 0 for a URL with spaces or control characters, or
one of 2048 bytes or more.

A `wss_*` handle is safe to share across goroutines: `wss_send`/`wss_send_bin`
may run on one goroutine while another blocks in `wss_recv`/`wss_recv_bin` —
concurrent sends are serialized so frames never interleave. `ws_*` handles have
the same guarantee. Use one reader per handle.

---

## 9. Multiple return values

A function may return several values; a call destructures them:

```go
func divmod(a, b) { return a / b, a % b }
q, r := divmod(17, 5)
v, ok := lookup(m, k)     // (value, ok) idiom
a, b = b, a              // parallel assignment, RHS evaluated first
```

A multi-value call may appear only as the sole right-hand side of a
multi-assignment. `_` discards a value. A function returning ≥2 values compiles
to a generated result struct.

`_` is also accepted as the sole destination of a single-value assignment —
`_ = f()` and `_ := f()` both discard the result, identically to `_` inside a
multi-assign. `_` is write-only in every position: it is never allocated, never
counts as a use, and reading it back (`x := _`) is a compile-time error.

**Named returns.** A function may name its return values in the signature; they
become zero-initialized locals, and a bare `return` (or falling off the end)
yields their current values:

```go
func divmod(a, b) (q, r) {
    q = a / b
    r = a % b
    return            // returns q, r
}
```

---

## 10. Concurrency

- `go f(args)` runs a function call in a new goroutine (a POSIX thread).
- **Channels:** `make(chan T)` creates a channel; `ch <- v` sends; `<-ch`
  receives, blocking until a value is available. The element type is inferred.
- `sleep(ms)` suspends the current goroutine.

Channels are an unbounded FIFO: sends do not block; a receive blocks until a
value arrives.

`go` arguments deep-copy heap data across the arena boundary (§12), which is
the right default for race freedom — but it leaves no way to let several
goroutines *read* one large immutable value without one copy per worker. For
that, `freeze(v)` (§8) marks `v` read-only-shared: its payload is promoted into
the immortal main arena once, and each `go` call that receives it — directly,
through an alias (`b := a` keeps the mark), a place inside it (`s.field`,
`s[i]` read), or a frozen capture inside a closure argument — passes the
pointer instead of marshaling a copy. Read-only sharing cannot race. The
contract is enforced at compile time: any write the analysis can see through a
frozen value is an error, and `machin build --race-safe` still applies. A
closure that writes a captured variable is incompatible with the mark in both
directions: freezing a name any closure writes through a capture is an error,
and creating such a closure while the name is frozen drops the mark — every
later hand-off falls back to copying, so the write hits a private copy. The
mark does not survive being laundered — a channel receive, a `return`, or a
fresh aggregate built around it — so a frozen value must stay read-only by
discipline anywhere the analysis cannot prove it.

---

## 11. Functions, closures, and generics

### 11.1 Function values and closures

A `func(params) { ... }` literal is a value that can be stored, passed, and
returned. It **captures** free variables from the enclosing scope **by
reference** (as in Go): a captured variable lives in a shared heap cell, so
assignments made through the closure are visible to the enclosing scope and to
any other closure over the same variable, and vice versa. This makes the
mutable-state idiom work — e.g. a `counter()` that returns a closure
incrementing a captured local on each call. Function values hold a single return
value (or none). Compilation is by closure conversion (lambda-lifting): a
literal becomes a top-level function plus an environment of pointers to the
captured cells.

A **top-level function's name** is also a value: `apply(double, 4)` means
`apply(func(a) { return double(a) }, 4)`, and works wherever a literal does,
including as an FFI callback. A local, parameter, or global of the same name
takes precedence (locals are function-scoped, so one declared anywhere in a
function hides the name throughout it). Builtins, externs, variadic functions,
multi-return functions, and names in a global initializer are not values; the
diagnostic says to write the literal.

### 11.2 Generics

Functions are **implicitly generic**: because parameter types are inferred, a
function imposes no constraint beyond its use, so the same source function works
at many types. Each call is compiled by **monomorphization** — the compiler
emits one specialized native function per concrete call-site signature
(deduplicated). There is no boxing. Recursion is monomorphic (one concrete type
per instantiation).

```go
func id(x) { return x }
id(42); id("hi"); id(3.14)   // → three native functions
```

---

## 12. Execution and memory

- A program runs by calling `main`. The process exits 0 on normal completion.
- **Memory** is managed by a per-goroutine **arena**: value buffers (strings,
  slice backings, closure environments) are allocated from the running
  goroutine's arena and reclaimed in bulk when that goroutine finishes. The main
  goroutine's arena lives for the whole program. This bounds the memory of a
  long-running concurrent server — each request handler runs in its own
  goroutine and frees everything it allocated on return.
  - **Channels and `go` call arguments deep-copy heap data across this
    boundary:** a value sent over a channel, or passed as an argument to a `go`
    call — a `string`, a slice, a map, or a struct containing any of these,
    nested arbitrarily — is copied out of the source arena and rebuilt in the
    destination goroutine's arena, so it stays valid even after the source
    goroutine finishes. (Strings take a fast offset-copy path; values containing
    a slice or map go through a JSON round-trip.) Fixed in v0.104.0 for `go`
    arguments — see #310; the argument, not just a later channel send of it, is
    now safe. **Exception:** a `go` argument the compiler can prove holds a
    `freeze()`d (§8, §10) value skips this copy entirely — its payload already
    lives in the immortal main arena, so every worker shares the one copy.
    Channel sends always copy: the frozen mark cannot survive a receive, and a
    receiver's write must stay private.
  - **Package-global stores are promoted too:** assigning a `string`, slice,
    map, struct, or `bytes` value to a `var` global — directly, through
    multi-assign, or as an element/field of a global container — copies its
    arena-backed payload into the main arena first, so the global stays valid
    after the assigning goroutine (or `arena { }` block) ends. Scalars and
    channels need no copy.
  - *Caveat:* a value allocated in one goroutine and shared with another by other
    means (stored in a map or closure environment outliving the sender, rather
    than a global, channel, or `go` argument) may be reclaimed while still
    referenced. Keep such values in the receiver's scope.
  - **Sharing one large read-only value (#873):** since `go` arguments and
    sends copy, passing a big immutable value (a scene, a table) to N workers
    makes N copies. `freeze(v)` (§10) is the answer: the payload is promoted
    into the main arena once and every worker shares that copy. The older
    workaround still works — store it in a package `var` global, assign it
    once before the `go` statements, and only read it from the workers: a
    global lives in the main arena for the whole program, is not copied per
    goroutine, and a write-before-spawn / read-only pattern is race-free
    under `--race-safe`.
- A **scoped arena** block, `arena { ... }`, installs a fresh arena for the
  duration of the block and frees everything allocated inside it when the block
  ends. This bounds the memory of a *single* long-lived goroutine that allocates
  per iteration (the one case the per-goroutine arena alone does not cover):
  wrap the loop body in `arena { ... }` and peak memory stays flat instead of
  growing without limit. Blocks nest. The contract is that **nothing allocated
  inside the block escapes it** — a value computed inside and read after the
  block (assigned to an outer variable, returned, sent on a channel) dangles, as
  with a stack frame. Scalars (ints, floats, bools) are not heap-allocated, so
  accumulating them across the block is always safe. A `make(chan)` inside the
  block is reclaimed automatically at block exit (queued messages included) —
  the escape analysis treats handing a channel to `go`, a channel send, a
  `select` send, or an outer variable as an ARENA001 escape, since a chan
  crosses those boundaries as a bare pointer rather than a deep copy.
- The **`arena_reset()`** builtin frees the current goroutine's value-arena chain
  in place, without ending the goroutine. It is the escape hatch for a
  long-running *single-actor* server that cannot run each request in its own
  goroutine (a non-thread-safe store): the main goroutine's arena would otherwise
  grow monotonically, so call `arena_reset()` at a quiescent point to keep RSS
  flat. Unlike an `arena { }` block, it is **unchecked** — the caller asserts
  that no arena-allocated value is still reachable at the reset point; any
  survivor dangles. Keep cross-reset state in malloc-backed maps/channels or on
  disk. Prefer `arena { }` when the lifetime is a lexical scope. On glibc it also
  runs `malloc_trim(0)`, returning the freed pages to the OS so RSS actually drops
  (plain `free` keeps them on the C heap's free-list); it is a no-op on
  musl/macOS, whose allocators already release freed spans.
- **Persistence across `arena_reset()`** — which values stay valid after a reset
  is not obvious. **ARENA003 diagnoses it** (advisory, like the other arena
  findings); the rule it encodes:

  | held across `arena_reset()` | result |
  |---|---|
  | string literal | survives |
  | `env("X")` value | survives |
  | `args()` value | survives |
  | **computed string** (concatenation, etc.) | **silently corrupted** |

  Literals, `env()`, and `args()` are re-derivation sources whose backing memory
  is not on the arena chain, so they survive a reset. A computed string (built
  with `+` at startup and kept in a global) is arena-allocated; after the reset
  its backing pages are freed and may be reused, so the global silently reads as
  garbage — no crash, no diagnostic, exit 0. The failure only appears once the
  freed pages are reused (e.g. after allocation churn), which makes casual testing
  actively misleading. This bit `grange`: one computed global (`bytes("\n")`-style
  separator) was corrupted after a reset, so every line-walk searched for garbage
  and the integrity checker reported "malformed page records" on files that were
  fine. The consumer-side workaround is to re-derive any computed global from
  `args()`/`env()`/literals directly after each reset (grange re-parses argv and
  re-initialises its separator inside its own reset wrapper), or keep cross-reset
  state in malloc-backed maps/channels or on disk as noted above.
- By default, integer overflow wraps (two's complement) and division by zero /
  out-of-bounds slice access are undefined (they follow the generated C).
- Building with **`--safe`** inserts runtime checks: a slice index out of range,
  integer division/modulo by zero, or integer `+`/`-`/`*` overflow prints a
  `panic:` message to stderr and exits non-zero. `--safe` is opt-in; the default
  build has zero check overhead.
- `--safe` also stops runaway recursion with `panic: stack overflow`, keeping
  output already printed. It fires when a thread is nearly out of stack, or at a
  call depth of 1,000,000 (override with the `MFL_MAX_DEPTH` environment
  variable). The count also covers recursion the C compiler would otherwise turn
  into an endless loop, so a legitimate tail recursion deeper than that needs the
  override. Call-heavy code runs measurably slower. Under `--target wasm` the
  runtime's own stack trap normally fires first. The self-hosted compiler has no
  safe mode.

---

## 13. Compilation model

```
.mfl (canonical text) ──▶ parse ──▶ lambda-lift ──▶ infer + monomorphize ──▶ emit C ──▶ cc -O2 ──▶ native binary
                                                                                   └──▶ zig cc (wasm32-wasi) ──▶ .wasm
```

- **Inference** is unification over a union-find; deferred resolution handles
  `x[i]`, `x.f`, and `range` once the base type is known.
- **Monomorphization** instantiates the reachable call graph from `main` and from
  every `export func` root, specializing each function per concrete type and
  deduplicating identical instances.
- **Codegen** emits one C function per instance with unboxed value types, plus a
  small C runtime (slices, maps, channels, closures, sockets, JSON, strings).
  `https_get`/`https_post` and `wss_open`/`wss_send`/`wss_recv`/`wss_close`
  additionally emit a TLS runtime (HTTPS and/or RFC 6455 WebSocket framing over a
  shared TLS core) and link OpenSSL (`-lssl -lcrypto`) — but only when used, so
  programs that touch neither stay libc-only. The cleartext `ws_*` WebSocket
  builtins emit their own framing runtime over a plain `dial()` fd — no
  OpenSSL — likewise only when used. macOS ships no OpenSSL, and Homebrew's
  `openssl@3`/`libsodium` are keg-only (outside `cc`'s default search), so a
  TLS/crypto/XEdDSA build on darwin adds `-I`/`-L`/`-Wl,-rpath` for each
  installed keg prefix automatically; `--cflags`/`--ldflags` remain the
  override for non-Homebrew installs. `--static` is rejected on macOS: the
  platform has no static libSystem to link.
- **Targets.** The default target is a native binary via `cc -O2` (the C compiler
  defaults to `cc`; set `CC` to override it, e.g. `CC=clang machin build app.mfl
  -o app`). `machin build
  --target wasm` instead emits a WebAssembly module (`wasm32-wasi`, reactor model)
  via `zig cc` — zig bundles clang + a wasi-libc, so it is a single-binary C→wasm
  toolchain (override with `ZIG=`). For the wasm target: each `export func`
  becomes a wasm export (under its source name, via an `export_name` attribute)
  and a reachability root, so a module needs no `main`. An export is ONE
  host-callable symbol: when the function is also called internally, the
  export reuses that call site's instantiation (so the host sees the same
  signature internal callers get), and an export used at more than one set of
  types is rejected — constrain the parameter types or split the function.
  A headerless `extern
  "<mod>"` becomes a wasm import the host supplies (`import_module`/`import_name`);
  and the POSIX socket/tty runtime is emitted only when used (so a frontend module
  references no `socket()`/`termios`). machin ints are i64 (`BigInt` across the JS
  boundary); strings are pointers into the exported `memory`. An `export func`
  the program already calls exports that call's instance signature; one used at
  more than one set of types is rejected (the host could not pick a signature),
  and one never called internally gets a root instantiation whose unconstrained
  parameters default to int like any other slot.
  `machin build --target windows` cross-compiles to a Windows x86-64 `.exe` via
  `zig cc -target x86_64-windows-gnu` (also single-binary; `ZIG=` overrides). The
  Windows port (issue #517) covers the POSIX-independent core under mingw-w64 —
  stdio, strings/maps/slices, `json()`, arena blocks + `arena_reset()`,
  goroutines/channels (winpthreads), math, file I/O — plus TCP sockets
  (`dial`/`listen`/`accept`/`read`/`write`/`close`) via winsock2, plus HTTPS/TLS
  (`https_*`/`wss_*`/`ws_*`) and the OpenSSL crypto builtins. Portability is handled by
  `#ifdef _WIN32` guards in the emitted runtime (so the same C still builds native
  and wasm). TLS/crypto link a mingw OpenSSL the caller supplies via
  `MACHIN_WIN_OPENSSL=/path` (a dir with `include/` and `lib/` — e.g. msys2's
  ucrt64 `mingw-w64-ucrt-x86_64-openssl`; zig's windows-gnu target is UCRT, so
  msvcrt mingw64 builds fail to link); the CA root
  bundle is compiled in so certificates verify with no external files. Terminal
  raw mode works via the console API — `raw_mode` clears
  `ENABLE_LINE_INPUT|ENABLE_ECHO_INPUT` with `SetConsoleMode`, `read_key` uses
  `_kbhit`/`_getch` and peeks a redirected stdin so it never blocks. Off a tty the
  two targets agree exactly: `raw_mode` returns `-1` and `read_key` returns at
  once. XEdDSA (`xeddsa_sign`/`xeddsa_verify`) is supported: the runtime declares
  the libsodium symbols itself, so it links a mingw libsodium's `libsodium.a`
  supplied via `MACHIN_WIN_SODIUM=/path` (e.g. msys2's ucrt64
  `mingw-w64-ucrt-x86_64-libsodium`) plus the same OpenSSL (it hashes with EVP
  SHA-512). POSIX regex is supported by compiling the vendored TRE
  (`vendor/tre`, BSD-2) — mingw-w64 ships no `<regex.h>`; byte-oriented ERE
  matching the C-locale semantics the native build's `regexec` gives.
  `machin build --target macos-arm64` / `--target macos-x86_64` cross-compiles
  to a macOS Mach-O via `zig cc -target aarch64-macos` / `x86_64-macos` (issue
  #858; `zig` and `ZIG=` work as for wasm/windows). zig ships a macOS SDK
  sysroot (`libSystem.tbd` + the Libc headers), so no Apple
  SDK or Xcode is needed. The emitted C is the native target's — the prelude's
  `__APPLE__` branches do the platform work under the C compiler — covering
  stdio, strings/maps/slices, `json()`, arena + `arena_reset()`,
  goroutines/channels/select (libSystem pthreads), math (libSystem), file/dir
  I/O, TCP sockets and terminal raw mode (plain BSD). SQLite and zlib are
  compiled in from the same vendored sources as the windows target (the
  sysroot has no `libsqlite3`/`libz` tbd); regex uses the sysroot's own
  `<regex.h>` (BSD regex, the same POSIX ERE surface). TLS/crypto/XEdDSA link
  OpenSSL/libsodium built for macOS that the caller supplies via
  `MACHIN_MACOS_OPENSSL=/path` / `MACHIN_MACOS_SODIUM=/path` (dirs with
  `include/` and `lib/` — e.g. Homebrew's keg-only
  `/opt/homebrew/opt/openssl@3` on arm64 or `/usr/local/opt/openssl@3` on
  Intel), with `-Wl,-rpath` added so a keg-only dylib resolves on the target
  Mac; the CA root bundle is compiled in for TLS. `--static` is rejected
  (ld64 cannot statically link libSystem) and `--static-link` stays
  native-only.

---

## 14. Grammar (informal)

```
Program     = { Decl } .
Decl        = FuncDecl | TypeDecl .
TypeDecl    = "type" ident "struct" "{" { ident TypeName } "}" .
FuncDecl    = "func" ident "(" [ identList [ "..." ] ] ")" [ "(" identList ")" ] Block .
TypeName    = "int" | "float" | "bool" | "string" | ident
            | "[]" TypeName | "map" "[" TypeName "]" TypeName | "chan" TypeName .
Block       = "{" { Stmt } "}" .
Stmt        = Decl? | Assign | If | Loop | Return | Send | Go | Select | Arena | ExprStmt
            | "break" | "continue" .
Assign      = identList ( ":=" | "=" ) exprList .
If          = "if" Expr Block [ "else" ( If | Block ) ] .
Loop        = ( "while" | "for" ) [ Expr ] Block
            | "for" ident [ "," ident ] ":=" "range" Expr Block .
Return      = "return" [ exprList ] .
Send        = Expr "<-" Expr .
Go          = "go" Call .
Arena       = "arena" Block .
Select      = "select" "{" { "case" Comm ":" { Stmt } } [ "default" ":" { Stmt } ] "}" .
Comm        = ident [ "," ident ] ":=" "<-" Expr | "<-" Expr | Expr "<-" Expr .
Expr        = ... operators, calls, indexing, field access, literals,
              FuncLit, make, "<-" Expr ... .
FuncLit     = "func" "(" [ identList ] ")" Block .
```

---

## 15. Foreign functions (C FFI)

An `extern` declaration names foreign C functions and how to compile and link
against them. It is a single top-level declaration (one line, like any other):

```
extern "m" { header "math.h" link "m" fn sqrt(float) float fn pow(float, float) float }
```

- `"m"` — an informational library name.
- `header "h.h"` — emits `#include <h.h>` so the real C prototype is in scope.
  If omitted, machin emits a prototype from the declared signature instead.
- `link "l"` — passes `-l<l>` to the C compiler. May be repeated; the libraries
  are emitted in declaration order (e.g. `link "raylib" link "GL" link "m"` for a
  library with transitive dependencies). `link ":libname.a"` forces a static
  archive over a shared `.so`.
- `cflags "..."` — passes extra flags (e.g. `-I`/`-L` paths) to the C compiler.
  Machine-specific paths belong on the command line instead, so the source stays
  portable: `machin build --cflags "-I<dir>" --ldflags "-L<dir>"` (repeatable;
  values split on spaces; `CFLAGS`/`LDFLAGS` environment variables are not read).
  A glibc `--static` binary resolves hostnames itself, without NSS (`/etc/hosts`,
  then A/AAAA over UDP to the `resolv.conf` servers, honouring `search` and
  `ndots`), since glibc's static `getaddrinfo` loads the host's libraries and can
  crash on another glibc version. It has no mDNS, `nsswitch.conf` or TCP fallback
  for truncated answers. Extern code that calls NSS functions is still affected.
  `--static-link <name>` links `lib<name>.a` in place of `-l<name>` for a library
  the program links, searching the `-L` directories and then the compiler's own
  path, and fails if no archive is found. `--cflags`/`--ldflags` reach the C
  toolchain on every binary target (native, windows, android-lib;
  wasm-freestanding takes `--cflags` only); `--static-link` is native-only.
- A block must declare at least one `fn` or `cstruct` — `header`/`link`/`cflags`
  are modifiers, not declarations. A **types-only** block (cstructs, no fns) is
  allowed: it shares C layouts across modules or declares types whose functions
  are bound through a C shim header.
- `cstruct Name { field ctype ... }` — declares a C struct's layout (Phase 2).
  machin synthesizes a matching MFL struct `Name` (so MFL can construct and
  field-access it) and marshals between the MFL value and the C struct by value
  at the boundary. Field types are sized C scalars (below) **or another declared
  `cstruct`** — nested by-value structs marshal recursively, so e.g. raylib's
  `Camera3D` (three `Vector3`s + scalars) is expressible and constructible
  (`Camera3D{Vector3{...}, ...}`).
- `cstruct Name {}` — an **opaque handle** (Phase 3): an empty body declares a
  by-value C type (from the `header`) that machin holds and passes back **without
  naming its fields**. This is for by-value structs that contain pointers and so
  can't be a numeric `cstruct` — e.g. raylib's `Sound`/`Music`/`Font`. MFL can
  receive one from a `fn`, store it (in a variable or `[]Name`), and pass it to
  another `fn`; it cannot construct or field-access it. (Distinct from `ptr`,
  which is a single pointer held as an `int`; an opaque `cstruct` is the whole
  by-value aggregate.)
- `fn Name(t, ...) ret` — a foreign function. Parameter and return types are FFI
  scalar types, a `cb(...)` callback type (below), or the name of a declared
  `cstruct` (numeric or opaque); a missing return type means `void`. Two pointer
  param forms: **`*T`** (`T` a C type from the header) — the MFL argument is a
  pointer (an `int`) and the call
  **dereferences it, passing the pointed-to `T` by value** (`fn LoadModelFromMesh(*Mesh)`);
  and **`T*`** (`T` a declared `cstruct`) — **inout**: the MFL argument is a
  cstruct *variable*, marshaled to a C temporary, passed **by pointer**, and the
  modified struct **written back** after the call (`fn UploadMesh(Mesh*, bool)`).
  (To pass a raw pointer itself, use `ptr`.)
- `cb(t1, t2)ret` — a **callback parameter**: a C function pointer
  `ret (*)(t1, t2)` (empty params mean `void`, missing `ret` means `void`).
  The argument must be a **captureless** function literal or a top-level
  function name — a raw C fn pointer has no slot for a captured environment,
  so capturing a local is a compile error; shared state goes through package
  globals. The C side may invoke it on **any thread**, including threads
  machin did not create (e.g. a macOS framework's dispatch queue): allocations
  inside the callback land in the shared main arena (`mfl_arena_cur` is
  `_Thread_local` and unset on foreign threads), channel send/recv are
  pthread-mutex protected so `ch <- v` is safe **provided sender and receiver
  are different threads** — a callback invoked synchronously on the calling
  thread that sends and is later received on that same thread deadlocks (a
  receiver refuses its own nodes, §concurrency/#673), so synchronous delegates
  should return values or write globals instead. A `string` param is valid for
  the call's duration, and a panic on a foreign thread has no MFL trap — it
  prints and `exit(1)`s. See `docs/FFI-SHIM.md` for the C-shim recipe used to
  reach Objective-C/Swift frameworks (ScreenCaptureKit, Accessibility,
  AVFoundation).
- A `cstruct` **field** may also be **`ptr`** — a pointer, held as an `int` in MFL
  and cast through `void*` at the boundary (which C converts to the real field
  type, `float*` etc.). This lets MFL declare a struct like raylib's `Mesh`
  (pointer fields to GPU buffers) and let the C compiler lay it out, instead of
  poking raw bytes at hard-coded offsets.

**Raw memory** (pointers are `int`s, like `ptr`) lets MFL build C buffers and
structs to hand to a foreign function: `alloc(n) -> int` (n **zeroed** bytes),
`free(p)`, `poke_f32`/`poke_f64`/`poke_i8`/`poke_i16`/`poke_i32`/`poke_i64`/
`poke_u8`/`poke_u16`/`poke_u32`/`poke_u64`/`poke_ptr(p, byteOffset, v)`,
`peek_f32`/`peek_f64`/`peek_i8`/`peek_i16`/`peek_i32`/`peek_i64`/
`peek_u8`/`peek_u16`/`peek_u32`/`peek_u64`/`peek_ptr(p, byteOffset)`, `poke_bytes(p, byteOffset, b)` (copy a `bytes` value in), and `ptr_bytes(p, n) -> bytes` (copy `n` bytes, NULs included), `ptr_str(p) -> string` (read a
NUL-terminated C string at `p`). The pattern for a GPU mesh: `poke` the
vertex/colour arrays and a `Mesh` struct into `alloc`'d memory, `UploadMesh(p, ...)`
(a `ptr` param — `void*` converts to `Mesh*`, and the call writes the VAO/VBO ids
back), then `LoadModelFromMesh(p)` (a `*Mesh` param). Struct offsets are
layout-specific — pin the C library version.

**FFI scalar types** → C: `int`/`i64`→`int64_t`, `i32`→`int32_t`, `i16`→`int16_t`,
`i8`→`int8_t`, `u64`→`uint64_t` … `u8`→`uint8_t`, `float`/`f64`→`double`,
`f32`→`float`, `bool`→`int`, `string`→`const char*`, `ptr`→`void*`. The sized
types matter for ABI correctness (e.g. raylib takes 32-bit `float`/`int`). In
MFL, every integer width is `int`, `f32`/`f64` are `float`, and **`ptr` is an
opaque handle held as an `int`** (the pointer value, round-tripped through
`intptr_t`) that MFL passes back to C but never dereferences — for `FILE*`,
window/texture handles, etc. `ptr` and `string` may not be `cstruct` fields
(only numeric scalars).

A `string` **result** is copied into machin-managed memory at the call site, so
the C side may return a borrowed pointer — a string literal, a `static` buffer,
or a buffer the callee reuses on its next call — and strings MFL already holds
stay stable (MFL strings are immutable values). A `NULL` return reads as `""`.
The cost: a C function that returns `malloc`'d memory has no way to hand
ownership to MFL — the copy leaks the original buffer — so bridges that
allocate should free on the C side (or return a `ptr` and manage it by hand).

A call to a declared name compiles to a **direct C call**: scalar arguments are
cast to their C type, `ptr` arguments to `void*`, and struct arguments are
marshaled into the C layout (struct returns are converted back, `string`
results copied, `ptr` returns held as an `int`). The call
is type-checked against the declared arity/types like any other.

Phases 1–4 (scalars, **by-value structs**, **opaque handles/pointers**,
**callbacks**) are implemented. The FFI boundary is unchecked C: a value an MFL
string passes to C
is arena-allocated, so a C function that retains the pointer past the arena's
lifetime would dangle — pass copies or keep it in scope.

---

## 16. Status and non-goals

Implemented: the entire surface above, including arena memory management with
scoped `arena { }` blocks (§12), named return values (§9), variadic parameters
(§5.2), by-reference closure capture (§11.1), opt-in bounds/overflow checks
(`--safe`), and C FFI scalars + by-value structs + opaque handles + callbacks
(§15). Not yet implemented: polymorphic recursion and an automatic tracing GC.
`nil` is reserved and parses as a
literal (§6) but is **not implemented**: it is rejected at type-check, reserved
for future slice/map/chan/func-optional support. These are refinements, not
core gaps.
