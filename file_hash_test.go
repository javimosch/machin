package main

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #817: file digests are streamed (constant memory) and must equal the standard
// digests of the same bytes; an unreadable path or a directory gives "".
func TestFileHashes(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "f.bin")
	data := make([]byte, 200000) // spans several 64 KiB chunks, includes NULs
	for i := range data {
		data[i] = byte(i*7 + 3)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	s256 := sha256.Sum256(data)
	s1 := sha1.Sum(data)
	m5 := md5.Sum(data)
	abc := md5.Sum([]byte("abc"))
	src := `func main() {
    println("s256=" + sha256_file("` + p + `"))
    println("s1=" + sha1_file("` + p + `"))
    println("m5=" + md5_file("` + p + `"))
    println("mb=" + to_hex(md5_bytes(bytes("abc"))))
    println("missing=[" + sha256_file("` + d + `/nope") + "]")
    println("dir=[" + sha256_file("` + d + `") + "]")
}`
	out := runNative(t, src)
	for _, want := range []string{
		"s256=" + hex.EncodeToString(s256[:]),
		"s1=" + hex.EncodeToString(s1[:]),
		"m5=" + hex.EncodeToString(m5[:]),
		"mb=" + hex.EncodeToString(abc[:]),
		"missing=[]",
		"dir=[]",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("file hash output = %q, want it to contain %q", out, want)
		}
	}
}
