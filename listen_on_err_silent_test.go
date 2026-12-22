package main

import (
	"strings"
	"testing"
)

// A failing listen_on_err returns -1 with a reason and prints nothing of its
// own (no perror line), unlike listen_on (#807).
func TestListenOnErrFailureIsSilent(t *testing.T) {
	out, err := RunCaptured(progFromSrc(t, `
func main() {
    fd, why := listen_on_err("203.0.113.77", 8123)
    println("fd=" + str(fd) + " has_reason=" + str(len(why) > 0))
}`))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if strings.TrimSpace(out) != "fd=-1 has_reason=true" {
		t.Fatalf("expected only the program's own line; got:\n%s", out)
	}
}
