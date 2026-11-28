package main

import "testing"

// Issue #786: a string literal whose text is punctuation (`";"`, `"}"`, ...)
// must not be mistaken for that punctuation by the parser's lookahead checks.
// `return ";"` used to parse as a bare `return`, failing the type check with
// "bare return in a function that returns 1 values".

func TestReturnStringLiteralNotBare(t *testing.T) {
	got := runProg(t,
		`func f(x) { if x > 0 { return ";" } return "," }`,
		`func main() { println(f(1)) println(f(0)) }`)
	if got != ";\n,\n" {
		t.Fatalf("got %q", got)
	}
}

func TestReturnBraceStringLiteral(t *testing.T) {
	got := runProg(t,
		`func f(x) { if x > 0 { return "}" } return "x" }`,
		`func main() { println(f(1), f(0)) }`)
	if got != "} x\n" {
		t.Fatalf("got %q", got)
	}
}

// A bare string-literal statement is a valid expression statement; its text
// must not terminate the enclosing block or be eaten as a separator.
func TestPunctTextStringStatements(t *testing.T) {
	got := runProg(t, `func main() {
		"}"
		";"
		","
		println("ok")
	}`)
	if got != "ok\n" {
		t.Fatalf("got %q", got)
	}
}

// After an expression statement, a string literal starting with `,`, `<-` or
// `=` must start a new statement, not extend the previous one.
func TestPunctTextStringAfterExprStmt(t *testing.T) {
	got := runProg(t,
		`func g() { println("g") }`,
		`func main() {
			g()
			","
			"<-"
			"="
			println("done")
		}`)
	if got != "g\ndone\n" {
		t.Fatalf("got %q", got)
	}
}

// Inside a select case body, `";"`/`"}"`/`"case"`/`"default"` string
// statements must not end the body early.
func TestPunctTextStringInSelectBody(t *testing.T) {
	got := runProg(t,
		`func send5(c) { c <- 5 }`,
		`func main() { ch := make(chan int) go send5(ch) sleep(50) select { case v := <-ch: println(v) ";" default: println("d") } }`)
	if got != "5\n" {
		t.Fatalf("got %q", got)
	}
}
