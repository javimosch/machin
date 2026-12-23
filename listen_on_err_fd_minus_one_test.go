package main

import (
	"strings"
	"testing"
)

// #807: a failing listen_on_err returns exactly -1 as the fd (the documented
// failure value, same as listen_on), not merely some negative number.
func TestListenOnErrFailureFdIsMinusOne(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    fd, why := listen_on_err("no-such-host.invalid", 0)
    println(str(fd) + " " + str(len(why) > 0))
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out, "-1 true") {
		t.Fatalf("want fd -1 with a reason; got:\n%s", out)
	}
}
