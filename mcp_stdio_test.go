package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// mcp_serve is the stdin/stdout loop framework/mcp.src's mcp_test.src cannot
// reach — `machin test` gives the program no stdin, so input() hits EOF at
// once. This composes the real modules with a tiny app and drives the binary
// the way an MCP host does: JSON-RPC lines in, response lines out.
func TestMCPStdioServer(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles and runs an MFL binary")
	}
	app := `func handle(name, args) {
    return "echo:" + name + ":" + args
}

func main() {
    mcp_tool("echo", "echo a tool", "")
    mcp_serve("e2e", "0.1", handle)
}
`
	dir := t.TempDir()
	appPath := filepath.Join(dir, "app.src")
	if err := os.WriteFile(appPath, []byte(app), 0o644); err != nil {
		t.Fatal(err)
	}
	prog, _, err := composeSources([]string{"framework/json.src", "framework/mcp.src", appPath})
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "mcpapp")
	if err := BuildBinary(prog, bin, false); err != nil {
		t.Fatal(err)
	}

	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo","arguments":{"x":1}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"bogus/method"}`,
	}, "\n") + "\n"
	cmd := exec.Command(bin)
	cmd.Stdin = strings.NewReader(in)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	// 5 requests in, 4 responses out — the notification gets none.
	if len(lines) != 4 {
		t.Fatalf("want 4 response lines, got %d:\n%s", len(lines), out)
	}
	want := []string{
		`"protocolVersion":"2025-06-18"`,
		`"name":"echo"`,
		`"text":"echo:echo:{\"x\":1}"`,
		`"code":-32601`,
	}
	for i, w := range want {
		if !strings.Contains(lines[i], w) {
			t.Errorf("line %d: want substring %s, got %s", i, w, lines[i])
		}
	}
}
