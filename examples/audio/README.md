# examples/audio — miniaudio playback + microphone capture

`demo.src` exercises the `framework/audio.src` wrappers (issue #855): a
procedural tone through `ma_engine`/`ma_sound`, optional file playback, and
microphone capture into a ring buffer read as raw f32.

Not run by `examples/run.sh` — it needs an audio device **and** the vendored
headers on the C include path:

```sh
go run . encode framework/audio.src examples/audio/demo.src > /tmp/demo.mfl
go run . build /tmp/demo.mfl --cflags "-I$PWD/vendor/miniaudio" -o /tmp/audio_demo
/tmp/audio_demo [sound-file]
```

On a host with no audio device every step prints a failure and exits 0.
