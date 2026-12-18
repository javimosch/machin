package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// On a bare install (binary only, no repo checkout) `machin encode
// framework/machweb.src app.src` must still work — the framework module resolves
// from the embedded copy. This is the quickstart's first build command; before the
// embed it failed with "no such file: framework/machweb.src".
func TestEncodeResolvesEmbeddedFramework(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(cwd)

	dir := t.TempDir()
	app := `func main() { serve(8080, func(req) { return ok_text("hi") }) }`
	if err := os.WriteFile(filepath.Join(dir, "app.src"), []byte(app), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil { // a dir with NO local framework/
		t.Fatal(err)
	}

	// cmdEncode prints the result to stdout; silence it for a clean test log.
	old := os.Stdout
	devnull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	os.Stdout = devnull
	err = cmdEncode([]string{"framework/machweb.src", "app.src"})
	os.Stdout = old
	if devnull != nil {
		devnull.Close()
	}
	if err != nil {
		t.Fatalf("encode should resolve the embedded framework on a bare box, got: %v", err)
	}
}

// A local framework copy must win over the embedded one (vendoring is respected).
func TestReadModulePrefersLocal(t *testing.T) {
	dir := t.TempDir()
	fwdir := filepath.Join(dir, "framework")
	if err := os.MkdirAll(fwdir, 0o755); err != nil {
		t.Fatal(err)
	}
	local := []byte("// a local override\n")
	if err := os.WriteFile(filepath.Join(fwdir, "machweb.src"), local, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readModule(filepath.Join(fwdir, "machweb.src"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, local) {
		t.Fatalf("local module should win; got %q", got)
	}
}

// A path that isn't a real file and doesn't match the embedded tree by full
// path (e.g. a nested alias) still resolves via the module's base name.
func TestReadModuleBaseNameFallback(t *testing.T) {
	got, err := readModule(filepath.Join("some", "other", "dir", "machweb.src"))
	if err != nil {
		t.Fatalf("expected base-name fallback to resolve, got: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("expected non-empty embedded module contents")
	}
}

// A path with no matching real file, embedded full path, or embedded base
// name surfaces the original os.ReadFile not-exist error.
func TestReadModuleNotFound(t *testing.T) {
	_, err := readModule(filepath.Join("some", "other", "dir", "does-not-exist.src"))
	if err == nil || !os.IsNotExist(err) {
		t.Fatalf("expected a not-exist error, got: %v", err)
	}
}

// The embedded set covers the real modules an app composes against.
func TestFrameworkModulesEmbedded(t *testing.T) {
	mods := frameworkModules()
	for _, want := range []string{"machweb.src", "postgres.src", "smtp.src", "ws.src"} {
		found := false
		for _, m := range mods {
			if m == want {
				found = true
			}
		}
		if !found {
			t.Errorf("embedded framework missing %s (have %v)", want, mods)
		}
	}
}

// cmdFramework list prints embedded module names.
func TestCmdFrameworkList(t *testing.T) {
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	if err := cmdFramework([]string{"list"}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	os.Stdout = old

	buf := make([]byte, 4096)
	n, _ := r.Read(buf)
	out := string(buf[:n])
	if !bytes.Contains([]byte(out), []byte("machweb.src")) {
		t.Fatalf("list output missing machweb.src, got: %s", out)
	}
}

// cmdFramework <module> prints an embedded module.
func TestCmdFrameworkPrint(t *testing.T) {
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	if err := cmdFramework([]string{"machweb"}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	os.Stdout = old

	buf := make([]byte, 8192)
	n, _ := r.Read(buf)
	if n == 0 {
		t.Fatal("expected module output")
	}
}

// cmdFramework machweb.src also works (with explicit .src suffix).
func TestCmdFrameworkPrintWithSuffix(t *testing.T) {
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	if err := cmdFramework([]string{"machweb.src"}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	os.Stdout = old

	buf := make([]byte, 8192)
	n, _ := r.Read(buf)
	if n == 0 {
		t.Fatal("expected module output")
	}
}

// cmdFramework <unknown> returns an error.
func TestCmdFrameworkNotFound(t *testing.T) {
	if err := cmdFramework([]string{"nonexistent"}); err == nil {
		t.Fatal("expected error for unknown module")
	}
}

// cmdFramework --vendor writes embedded modules to a directory.
func TestCmdFrameworkVendor(t *testing.T) {
	dir := t.TempDir()
	old := os.Stderr
	devnull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	os.Stderr = devnull

	if err := cmdFramework([]string{"--vendor", dir}); err != nil {
		t.Fatal(err)
	}
	os.Stderr = old
	devnull.Close()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("--vendor should create framework files")
	}
	found := false
	for _, e := range entries {
		if e.Name() == "machweb.src" {
			found = true
		}
	}
	if !found {
		t.Fatal("--vendor should write machweb.src")
	}
}

// The miniaudio wrapper module (issue #855) must compose and typecheck ahead
// of an app that exercises its whole surface. The C side is not compiled here —
// that needs vendor/miniaudio on the include path (see examples/audio/).
func TestAudioFrameworkComposes(t *testing.T) {
	app := `func main() {
		if au_init() {
			h := au_load("beep.wav")
			if h >= 0 { au_volume(h, 0.5) au_play(h) au_stop(h) au_unload(h) }
			t := au_tone(440.0, 200, 0.7)
			if t >= 0 { au_play(t) println(au_playing(t)) au_unload(t) }
			au_shutdown()
		}
		if au_mic_start(0, 1) {
			p := alloc(au_mic_channels() * 512 * 4)
			n := au_mic_read(p, 512)
			println(au_mic_frames(), au_mic_rate(), au_mic_channels(), n, peek_f32(p, 0))
			free(p)
			au_mic_stop()
		}
	}`
	dir := t.TempDir()
	appPath := filepath.Join(dir, "app.src")
	if err := os.WriteFile(appPath, []byte(app), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := composeSources([]string{"framework/audio.src", appPath}); err != nil {
		t.Fatalf("audio.src + app should typecheck, got: %v", err)
	}
}

// The Keychain wrapper (issue #859) must compose and typecheck with an app.
// `security` only exists on macOS, so nothing is executed here.
func TestKeychainFrameworkComposes(t *testing.T) {
	app := `func main() {
		if kc_set("svc", "it's me", "p'w") { println(kc_get("svc", "it's me"), kc_has("svc", "x")) }
		println(kc_delete("svc", "it's me"))
	}`
	appPath := filepath.Join(t.TempDir(), "app.src")
	if err := os.WriteFile(appPath, []byte(app), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := composeSources([]string{"framework/keychain.src", appPath}); err != nil {
		t.Fatalf("keychain.src + app should typecheck, got: %v", err)
	}
}
