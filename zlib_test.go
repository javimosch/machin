package main

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"io"
	"strings"
	"testing"
)

// TestZlibRoundTrip verifies that zlib_compress -> zlib_decompress is lossless
// and works at the level the issue calls out (6).
func TestZlibRoundTrip(t *testing.T) {
	src := `func main(){
		in := bytes("orderbook bids and asks")
		c := zlib_compress(in, 6)
		out := zlib_decompress(c)
		println(bytes_str(out))
	}`
	if got := runNative(t, src); got != "orderbook bids and asks\n" {
		t.Fatalf("round-trip: got %q", got)
	}
}

// TestZlibEmpty verifies that the empty input round-trips cleanly. zlib_compress
// of empty data produces a short, valid stream; zlib_decompress of it returns
// an empty bytes value.
func TestZlibEmpty(t *testing.T) {
	src := `func main(){
		c := zlib_compress(bytes(""), 6)
		out := zlib_decompress(c)
		println(len(c), len(out))
	}`
	got := runNative(t, src)
	parts := strings.Fields(strings.TrimSpace(got))
	if len(parts) != 2 {
		t.Fatalf("expected 2 fields, got %q", got)
	}
	if parts[0] == "0" || parts[1] != "0" {
		t.Fatalf("empty compress produced 0-length or empty did not round-trip: got %q", got)
	}
}

// TestZlibLevel0And9 verifies the level parameter is honored across the range.
func TestZlibLevels(t *testing.T) {
	for _, level := range []int{0, 1, 6, 9} {
		src := fmt.Sprintf(`func main(){
			in := bytes("level %d test payload")
			c := zlib_compress(in, %d)
			out := zlib_decompress(c)
			println(bytes_str(out))
		}`, level, level)
		want := fmt.Sprintf("level %d test payload\n", level)
		if got := runNative(t, src); got != want {
			t.Fatalf("level %d: got %q, want %q", level, got, want)
		}
	}
}

// TestZlibCompressGoDecompress verifies MFL's zlib_compress output can be
// decompressed by Go's compress/zlib (the exact cross-language round-trip the
// issue needs for the collector's existing blobs).
func TestZlibCompressGoDecompress(t *testing.T) {
	src := `func main(){
		in := bytes("MFL compress -> Go compress/zlib decompress")
		c := zlib_compress(in, 6)
		println(to_hex(c))
	}`
	got := strings.TrimSpace(runNative(t, src))
	b, err := hex.DecodeString(got)
	if err != nil {
		t.Fatalf("hex decode %q: %v", got, err)
	}
	r, err := zlib.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("zlib reader: %v", err)
	}
	defer r.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(out) != "MFL compress -> Go compress/zlib decompress" {
		t.Fatalf("got %q", out)
	}
}

// TestZlibDecompressGoCompress verifies MFL can decompress a stream produced by
// Go's compress/zlib at level 6 (the collector's existing on-disk format).
func TestZlibDecompressGoCompress(t *testing.T) {
	input := []byte("Go compress/zlib compress -> MFL decompress")
	var buf bytes.Buffer
	w, err := zlib.NewWriterLevel(&buf, 6)
	if err != nil {
		t.Fatalf("writer: %v", err)
	}
	if _, err := w.Write(input); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	src := fmt.Sprintf(`func main(){
		z := from_hex("%s")
		out := zlib_decompress(z)
		println(bytes_str(out))
	}`, hex.EncodeToString(buf.Bytes()))
	if got := runNative(t, src); got != string(input)+"\n" {
		t.Fatalf("MFL decompress of Go stream: got %q", got)
	}
}

// TestZlibInvalidInput verifies zlib_decompress returns empty bytes on an
// invalid stream instead of crashing.
func TestZlibInvalidInput(t *testing.T) {
	src := `func main(){
		out := zlib_decompress(bytes("not a zlib stream"))
		println(len(out))
	}`
	if got := runNative(t, src); got != "0\n" {
		t.Fatalf("invalid input: got %q", got)
	}
}

// TestDeflateRoundTrip verifies deflate_compress -> deflate_decompress is
// lossless (raw deflate, the zip method-8 payload, no zlib wrapper).
func TestDeflateRoundTrip(t *testing.T) {
	src := `func main(){
		in := bytes("<worksheet>raw deflate payload</worksheet>")
		c := deflate_compress(in, 6)
		out := deflate_decompress(c, len(in))
		println(bytes_str(out))
	}`
	if got := runNative(t, src); got != "<worksheet>raw deflate payload</worksheet>\n" {
		t.Fatalf("round-trip: got %q", got)
	}
}

// TestDeflateUnbounded verifies the 1-arg form: deflate_decompress with no
// bound decompresses a raw deflate stream of any size — for trusted input;
// the 2-arg form bounds the output for untrusted archives.
func TestDeflateUnbounded(t *testing.T) {
	src := `func main(){
		in := bytes("unbounded deflate decompress")
		c := deflate_compress(in, 6)
		println(bytes_str(deflate_decompress(c)))
		println(len(deflate_decompress(bytes("not deflate"))))
	}`
	if got := runNative(t, src); got != "unbounded deflate decompress\n0\n" {
		t.Fatalf("unbounded: got %q", got)
	}
}

// TestDeflateGoFlate verifies MFL's deflate_compress output is a valid RAW
// deflate stream Go's compress/flate can read — the exact bytes a zip
// method-8 entry stores.
func TestDeflateGoFlate(t *testing.T) {
	src := `func main(){
		in := bytes("MFL raw deflate -> Go compress/flate")
		c := deflate_compress(in, 6)
		println(to_hex(c))
	}`
	got := strings.TrimSpace(runNative(t, src))
	b, err := hex.DecodeString(got)
	if err != nil {
		t.Fatalf("hex decode %q: %v", got, err)
	}
	r := flate.NewReader(bytes.NewReader(b))
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("flate reader: %v", err)
	}
	if string(out) != "MFL raw deflate -> Go compress/flate" {
		t.Fatalf("got %q", out)
	}
}

// TestDeflateDecompressGoFlate verifies MFL's deflate_decompress reads a raw
// deflate stream produced by Go's compress/flate (what a real zip entry holds).
func TestDeflateDecompressGoFlate(t *testing.T) {
	input := []byte("Go compress/flate -> MFL deflate_decompress")
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, 6)
	if err != nil {
		t.Fatalf("flate writer: %v", err)
	}
	if _, err := w.Write(input); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	src := fmt.Sprintf(`func main(){
		d := from_hex("%s")
		out := deflate_decompress(d, %d)
		println(bytes_str(out))
	}`, hex.EncodeToString(buf.Bytes()), len(input))
	if got := runNative(t, src); got != string(input)+"\n" {
		t.Fatalf("MFL decompress of Go flate stream: got %q", got)
	}
}

// TestDeflateBound verifies the max_out bound: exact-size and larger bounds
// succeed, a smaller bound (or a non-positive one) yields empty bytes — the
// zip-bomb guard for untrusted archive input.
func TestDeflateBound(t *testing.T) {
	src := `func main(){
		in := bytes("bound me bound me bound me")
		c := deflate_compress(in, 6)
		println(len(deflate_decompress(c, len(in))))
		println(len(deflate_decompress(c, len(in) + 100)))
		println(len(deflate_decompress(c, len(in) - 1)))
		println(len(deflate_decompress(c, 0)))
		println(len(deflate_decompress(c, -5)))
	}`
	if got := runNative(t, src); got != "26\n26\n0\n0\n0\n" {
		t.Fatalf("bound semantics: got %q", got)
	}
}

// TestDeflateLargeBound exercises the output-buffer growth path: a small
// deflate stream expanding past the initial allocation, with the bound set
// exactly at the real output size (the zip-directory case).
func TestDeflateLargeBound(t *testing.T) {
	src := `func main(){
		in := bytes("")
		i := 0
		while i < 2500 {
			in = bytes_concat(in, bytes("the quick brown fox jumps over the lazy dog. "))
			i = i + 1
		}
		c := deflate_compress(in, 6)
		out := deflate_decompress(c, len(in))
		println(len(out), bytes_str(out) == bytes_str(in))
		println(len(deflate_decompress(c, len(in) - 1)))
	}`
	if got := runNative(t, src); got != "112500 true\n0\n" {
		t.Fatalf("large bound: got %q", got)
	}
}

// TestDeflateInvalidInput verifies deflate_decompress returns empty bytes on
// garbage and on a zlib-wrapped stream (wrong format for raw inflate).
func TestDeflateInvalidInput(t *testing.T) {
	src := `func main(){
		println(len(deflate_decompress(bytes("not deflate"), 100)))
		println(len(deflate_decompress(zlib_compress(bytes("wrapped"), 6), 100)))
	}`
	if got := runNative(t, src); got != "0\n0\n" {
		t.Fatalf("invalid input: got %q", got)
	}
}

// TestCrc32 verifies crc32 against the standard check value and crc32.ChecksumIEEE.
func TestCrc32(t *testing.T) {
	src := `func main(){
		println(crc32(bytes("123456789")))
		println(crc32(bytes("")))
	}`
	if got := runNative(t, src); got != "3421780262\n0\n" {
		t.Fatalf("crc32 vectors: got %q", got)
	}
	// Cross-check a longer payload against Go's crc32.ChecksumIEEE.
	payload := bytes.Repeat([]byte("machin zip entry "), 500)
	src = fmt.Sprintf(`func main(){
		println(crc32(from_hex("%s")))
	}`, hex.EncodeToString(payload))
	if got := runNative(t, src); strings.TrimSpace(got) != fmt.Sprint(crc32.ChecksumIEEE(payload)) {
		t.Fatalf("crc32 long payload: got %q, want %d", got, crc32.ChecksumIEEE(payload))
	}
}
