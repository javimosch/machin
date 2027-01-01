package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// peek_*/poke_* take a byte offset, so a multi-byte access may land on any
// address. A plain `*(int64_t*)p` is undefined behaviour there; UBSan's
// alignment check turns it into a failure.

// ubsanCC is a cc wrapper that traps misaligned accesses.
func ubsanCC(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cc := filepath.Join(dir, "cc-ubsan")
	if err := os.WriteFile(cc, []byte("#!/bin/sh\nexec cc -fsanitize=alignment -fno-sanitize-recover=all \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(dir, "probe.c")
	if err := os.WriteFile(probe, []byte("int main(void){return 0;}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(cc, probe, "-o", filepath.Join(dir, "probe")).CombinedOutput(); err != nil {
		t.Skipf("UBSan unavailable on this toolchain: %v\n%s", err, out)
	}
	return cc
}

func TestUnalignedPeekPokeUnderUBSan(t *testing.T) {
	cc := ubsanCC(t)

	// One case per builtin pair, each at an odd offset, so a failure names it.
	cases := []struct{ name, poke, peek, val, want string }{
		{"i16", "poke_i16", "peek_i16", "0 - 12345", "-12345"},
		{"u16", "poke_u16", "peek_u16", "54321", "54321"},
		{"i32", "poke_i32", "peek_i32", "0 - 123456789", "-123456789"},
		{"u32", "poke_u32", "peek_u32", "4000000000", "4000000000"},
		{"i64", "poke_i64", "peek_i64", "0 - 1234567890123", "-1234567890123"},
		{"u64", "poke_u64", "peek_u64", "1234567890123", "1234567890123"},
		{"ptr", "poke_ptr", "peek_ptr", "1234567890123", "1234567890123"},
		{"f32", "poke_f32", "peek_f32", "1.5", "1.5"},
		{"f64", "poke_f64", "peek_f64", "0.1", "0.1"},
	}

	for _, tc := range cases {
		for _, safe := range []bool{false, true} {
			name := tc.name
			if safe {
				name += "_safe"
			}
			t.Run(name, func(t *testing.T) {
				src := `func main() {
    p := alloc(32)
    ` + tc.poke + `(p, 1, ` + tc.val + `)
    println(str(` + tc.peek + `(p, 1)))
    free(p)
}`
				bin := filepath.Join(t.TempDir(), "p")
				t.Setenv("CC", cc)
				if err := BuildBinary(progFromSrc(t, src), bin, safe); err != nil {
					t.Fatalf("build: %v", err)
				}
				out, err := exec.Command(bin).CombinedOutput()
				if err != nil {
					t.Fatalf("run: %v\n%s", err, out)
				}
				if got := strings.TrimSpace(string(out)); got != tc.want {
					t.Fatalf("got %q, want %q", got, tc.want)
				}
			})
		}
	}
}

// The freestanding prelude is lifted from the same runtime lines, so it has to
// stay correct and alignment-clean on its own, without <string.h>.
func TestUnalignedFreestandingPreludeUnderUBSan(t *testing.T) {
	cc := ubsanCC(t)
	src := freestandingPrelude() + `
static unsigned char buf[32];
int main(void) {
    int64_t p = (int64_t)(intptr_t)buf;
    mfl_poke_i16(p, 1, -2); if (mfl_peek_i16(p, 1) != -2) return 1;
    mfl_poke_u16(p, 1, 65534); if (mfl_peek_u16(p, 1) != 65534) return 2;
    mfl_poke_i32(p, 1, -3); if (mfl_peek_i32(p, 1) != -3) return 3;
    mfl_poke_u32(p, 1, 4000000000); if (mfl_peek_u32(p, 1) != 4000000000) return 4;
    mfl_poke_i64(p, 1, -5); if (mfl_peek_i64(p, 1) != -5) return 5;
    mfl_poke_u64(p, 1, 6); if (mfl_peek_u64(p, 1) != 6) return 6;
    mfl_poke_ptr(p, 1, 7); if (mfl_peek_ptr(p, 1) != 7) return 7;
    mfl_poke_f32(p, 1, 1.5); if (mfl_peek_f32(p, 1) != 1.5) return 8;
    mfl_poke_f64(p, 1, 0.1); if (mfl_peek_f64(p, 1) != 0.1) return 9;
    return 0;
}
`
	dir := t.TempDir()
	c := filepath.Join(dir, "p.c")
	bin := filepath.Join(dir, "p")
	if err := os.WriteFile(c, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(cc, "-O2", "-std=c11", c, "-o", bin).CombinedOutput(); err != nil {
		t.Fatalf("cc: %v\n%s", err, out)
	}
	if out, err := exec.Command(bin).CombinedOutput(); err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
}
