# Vendored stb single-header libraries

`stb_image.h.gz`, `stb_image_write.h.gz`, `stb_image_resize.h.gz` — the public-domain
[stb](https://github.com/nothings/stb) image headers, pinned to `master` commit
`21866938dc8288aec83f31bb02e655a0d3847cd7`:

- `stb_image.h` — v2.34 image **decoder** (PNG, JPEG, TGA, BMP, PSD, GIF, HDR, PIC, PNM)
- `stb_image_write.h` — v1.19 image **encoder** (PNG, BMP, TGA, JPEG, HDR) to a callback
- `stb_image_resize.h` — v0.97 image **resizer** (`stbir_resize_uint8`, Mitchell/cubic)
  from `deprecated/` — the file moved there upstream; it is stable and widely used.

All three are **public domain** (see each header's license block).

## Why vendored

They back the `image_*` builtins (decode/encode/resize/diff, issue #854) and are
emitted inline into the generated C only when a program calls `image_*` — the same
conditional-runtime pattern as `zlibRuntime`. stb is header-only portable C with no
external dependencies (its PNG codec carries its own inflate), so no `-l` flags and
no system packages are needed on any target — which is also what makes it work on
the windows and wasm targets where there is no system image library.
