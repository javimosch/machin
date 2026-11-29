package main

import (
	"strings"
	"testing"
)

// A struct parser reads a short, escape-free key into a stack buffer and sends
// anything else through the string decoder; skipped values are not decoded.
// Both paths must match fields, and move the cursor, exactly alike.
func TestParseStructKeyAndSkipPaths(t *testing.T) {
	k63 := strings.Repeat("k", 63) // the longest key that fits the buffer
	k64 := strings.Repeat("j", 64) // the shortest one that does not
	lit := func(s string) string {
		return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
	}
	cases := []struct{ in, want string }{
		{`{"id":1,"name":"a"}`, "1 a 0 0"},
		{`{"id":2,"name":"b"}`, "2 b 0 0"},
		{`{"id\u0000zz":3}`, "3  0 0"}, // keys compare as C strings
		{`{"` + k63 + `":4,"` + k64 + `":5}`, "0  4 5"},
		{`{"` + k63 + `x":4,"` + k64 + `x":5,"` + k63[1:] + `":6}`, "0  0 0"},
		{`{"id":1,"id":9,"name":null}`, "9  0 0"},
		{`{null:1,"":2,"id":7}`, "7  0 0"},
		{`{"skip":"a\"},\\","deep":{"a\"":["]",{"b":"}"}]},"id":8}`, "8  0 0"},
		{`{"skip":"A😀\q","id":6}`, "6  0 0"},
	}
	var calls, want strings.Builder
	for _, c := range cases {
		calls.WriteString("    one(" + lit(c.in) + ")\n")
		want.WriteString(c.want + "\n")
	}
	got := runProg(t,
		`type K struct { id int  name string  `+k63+` int  `+k64+` int }`,
		`func one(s) { v := parse(s, K{})  println(str(v.id) + " " + v.name + " " + str(v.`+k63+`) + " " + str(v.`+k64+`)) }`,
		"func main() {\n"+calls.String()+"}")
	if got != want.String() {
		t.Fatalf("got %q want %q", got, want.String())
	}
}
