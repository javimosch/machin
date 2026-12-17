# vendor/miniaudio

[miniaudio](https://github.com/mackron/miniaudio) v0.11.26 — public domain or
MIT-0 (see the license statements at the end of `miniaudio.h`). Single-header
audio playback + capture library.

- `miniaudio.h` — upstream header, unmodified.
- `machin_audio.h` — machin's wrapper layer (issue #855): a `ma_engine` +
  `ma_sound` slot pool for playback (incl. a procedural `mfl_ma_tone` sine via
  `ma_audio_buffer_ref`), and a `ma_device` capture feeding an SPSC ring of
  interleaved f32 frames. Included by `framework/audio.src`'s extern block;
  it defines `MINIAUDIO_IMPLEMENTATION` so the library compiles into the one
  generated C file.

Use: point the C compiler at this directory (`--cflags "-I<dir>"`) and compose
`framework/audio.src` ahead of your app. See `framework/audio.src`'s header
comment for the full API and platform link notes.
