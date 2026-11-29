package main

import (
	"strings"
	"testing"
)

// #790: parse() must stay inside its input when it is cut off. Run under
// AddressSanitizer: without it the over-read is usually silent.
func TestParseTruncatedInputStaysInBoundsUnderASan(t *testing.T) {
	t.Setenv("CC", asanCC(t))
	t.Setenv("ASAN_OPTIONS", "detect_leaks=0")
	inputs := []string{
		`{"name":"abc\`, `{"zzz":"abc\`, `{"ok":t`, `{"ok":f`, `{"ok":tr`, `{"ok":fals`,
		`{"name\`, `{"name":"\`, `{"name":"a\u`, `{"name":"a\u12`, `{"name":"\ud83d\`,
		`{"m":{"a\`, `{"m":{"a":"b\`, `{"x":{"a\`, `{"x":["b\`, `{"kkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkk\`, `{"tags":["a\`, `{"flags":[t`,
	}
	var calls strings.Builder
	for _, in := range inputs {
		lit := strings.ReplaceAll(strings.ReplaceAll(in, `\`, `\\`), `"`, `\"`)
		// concatenation gives each input its own exactly sized allocation
		calls.WriteString("    one(\"" + lit + "\" + \"\")\n")
	}
	got := runProg(t,
		`type B struct { ok bool  name string  tags []string  flags []bool  m map[string]string }`,
		`func one(s) { v := parse(s, B{})  println(len(v.name) >= 0) }`,
		"func main() {\n"+calls.String()+"}")
	if want := strings.Repeat("true\n", len(inputs)); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

// #791: a map field the input does not supply is an empty map, at any depth and
// on every path that returns a struct.
func TestParseAbsentMapFieldIsEmptyMap(t *testing.T) {
	got := runProg(t,
		`type In struct { m map[int]string }`,
		`type W struct { id int  m map[string]int  in In }`,
		`func main() {
			w := parse("{\"id\":1}", W{})
			println(len(w.m) + len(w.in.m))
			println(json(w))
			w.m["a"] = 2
			println(json(w))
			println(json(parse("null", W{})))
			println(json(parse("", W{})))
			println(json(parse("{\"in\":null,\"m\":null}", W{})))
			println(json(parse("[{},{\"m\":{\"k\":5}}]", []W{})))
		}`)
	empty := `{"id":0,"m":{},"in":{"m":{}}}`
	want := "0\n" +
		`{"id":1,"m":{},"in":{"m":{}}}` + "\n" +
		`{"id":1,"m":{"a":2},"in":{"m":{}}}` + "\n" +
		empty + "\n" + empty + "\n" + empty + "\n" +
		"[" + empty + `,{"id":0,"m":{"k":5},"in":{"m":{}}}]` + "\n"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}
