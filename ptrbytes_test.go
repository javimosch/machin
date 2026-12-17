package main

import "testing"

// ptr_bytes keeps NULs that bytes(string) and ptr_str would stop at (#759).
func TestPtrBytes(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    p := alloc(4)
    poke_u8(p, 0, 65)
    poke_u8(p, 2, 66)
    b := ptr_bytes(p, 4)
    poke_u8(p, 0, 90)
    free(p)
    println(to_hex(b))
    println(str(len(ptr_bytes(0, 4))) + str(len(ptr_bytes(p, -1))) + str(len(ptr_bytes(p, 0))))
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out != "41004200\n000\n" {
		t.Fatalf("got %q", out)
	}
}

// poke_bytes copies a whole bytes value in at an offset, NULs included, and
// leaves null pointers and empty values alone (#850).
func TestPokeBytes(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    p := alloc(8)
    poke_u8(p, 0, 9)
    poke_bytes(p, 2, from_hex("410042"))
    poke_bytes(p, 6, bytes(""))
    poke_bytes(0, 0, from_hex("01"))
    println(to_hex(ptr_bytes(p, 8)))
    free(p)
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out != "0900410042000000\n" {
		t.Fatalf("got %q", out)
	}
}
