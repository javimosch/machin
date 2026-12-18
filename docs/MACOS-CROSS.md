# Cross-compiling to macOS with zig

machin has no `--target darwin`, but `CC` accepts any C compiler, and
`zig cc` ships clang plus macOS libc headers/stubs. A one-line wrapper is
enough for programs that use the stdio/compute core (no TLS/crypto/SQLite):

```sh
cat > zcc <<'EOF'
#!/bin/sh
exec zig cc -target aarch64-macos "$@"
EOF
chmod +x zcc
machin encode app.src > app.mfl
CC=$PWD/zcc machin build app.mfl -o app-macos   # Mach-O arm64 executable
```

Use `-target x86_64-macos` for Intel. `CC` must be a single executable path,
so `CC="zig cc -target ..."` does not work; use the wrapper.

## Limits

- Anything linking a system library (OpenSSL for TLS/crypto, libsodium,
  Cocoa/other frameworks via `--ldflags`) needs a macOS SDK sysroot, which
  zig does not bundle. Extract one from Xcode's command line tools and pass
  `--cflags "-isysroot /path/MacOSX.sdk"` and `--ldflags "-L/path/MacOSX.sdk/usr/lib"`
  (mind the SDK license terms).
- The result is not run-tested off macOS; try it on a Mac or in the macOS CI job.
