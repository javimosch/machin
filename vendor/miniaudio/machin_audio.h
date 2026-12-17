/*
 * machin_audio.h — miniaudio wrappers for MFL (issue #855).
 *
 * This header compiles the miniaudio implementation into the including
 * translation unit (the generated C is a single .c file, so MINIAUDIO_IMPLEMENTATION
 * here is exactly-once). It is meant to be pulled in by an extern block:
 *
 *   extern "miniaudio" {
 *       header "machin_audio.h"
 *       link "dl"  link "pthread"  link "m"
 *       fn mfl_ma_init() i32
 *       ...
 *   }
 *
 * Build with the directory containing this file (and miniaudio.h) on the
 * include path, e.g. `machin build app.mfl --cflags "-I<dir>"`. See
 * framework/audio.src for the ready-made MFL wrappers.
 *
 * All functions are static: they exist only for the generated C that includes
 * this header. Return conventions: 0 (or a slot index >= 0) on success,
 * -1/0 on failure, matching what the MFL wrappers expect.
 */
#ifndef MACHIN_AUDIO_H
#define MACHIN_AUDIO_H

#define MINIAUDIO_IMPLEMENTATION
#include "miniaudio.h"

#include <math.h>
#include <stdlib.h>
#include <string.h>

static void mfl_ma_mic_stop(void);   /* defined in the capture section below */

#define MFL_MA_MAX_SOUNDS 16
/* Mic ring capacity in frames. Stereo f32 @ 48 kHz: ~5.5 s of audio. */
#define MFL_MA_MIC_CAP    (1u << 18)
#define MFL_MA_TONE_RATE  44100
#define MFL_MA_TONE_MAX_MS 30000

/* ------------------------------------------------------------------ *
 * Playback: one ma_engine + a fixed pool of ma_sound slots.
 * A slot either holds a file-backed sound or a procedural tone
 * (ma_audio_buffer_ref over a generated f32 buffer — the pcm and ref
 * must outlive the sound, so both live in the slot until unload).
 * ------------------------------------------------------------------ */

typedef struct {
    ma_sound snd;
    int used;
    int is_ref;                  /* 1 = tone: pcm/ref own a data source */
    void* pcm;                   /* generated f32 samples (tones only) */
    ma_audio_buffer_ref ref;     /* data source over pcm (tones only) */
} mfl_ma_slot;

static ma_engine mfl_ma_engine;
static int mfl_ma_engine_up;
static mfl_ma_slot mfl_ma_slots[MFL_MA_MAX_SOUNDS];

static int mfl_ma_init(void) {
    if (mfl_ma_engine_up) {
        return 0;
    }
    if (ma_engine_init(NULL, &mfl_ma_engine) != MA_SUCCESS) {
        return -1;
    }
    mfl_ma_engine_up = 1;
    return 0;
}

static int mfl_ma_free_slot(void) {
    int i;
    for (i = 0; i < MFL_MA_MAX_SOUNDS; i++) {
        if (!mfl_ma_slots[i].used) {
            return i;
        }
    }
    return -1;
}

static int mfl_ma_load(const char* path) {
    int i;
    if (path == NULL || mfl_ma_init() != 0) {
        return -1;
    }
    i = mfl_ma_free_slot();
    if (i < 0) {
        return -1;
    }
    memset(&mfl_ma_slots[i], 0, sizeof(mfl_ma_slots[i]));
    if (ma_sound_init_from_file(&mfl_ma_engine, path, 0, NULL, NULL, &mfl_ma_slots[i].snd) != MA_SUCCESS) {
        return -1;
    }
    mfl_ma_slots[i].used = 1;
    return i;
}

static int mfl_ma_play(int h) {
    if (h < 0 || h >= MFL_MA_MAX_SOUNDS || !mfl_ma_slots[h].used) {
        return -1;
    }
    /* restart from the top: ma_sound_start alone resumes where it stopped */
    ma_sound_seek_to_pcm_frame(&mfl_ma_slots[h].snd, 0);
    return ma_sound_start(&mfl_ma_slots[h].snd) == MA_SUCCESS ? 0 : -1;
}

static int mfl_ma_stop(int h) {
    if (h < 0 || h >= MFL_MA_MAX_SOUNDS || !mfl_ma_slots[h].used) {
        return -1;
    }
    return ma_sound_stop(&mfl_ma_slots[h].snd) == MA_SUCCESS ? 0 : -1;
}

static int mfl_ma_playing(int h) {
    if (h < 0 || h >= MFL_MA_MAX_SOUNDS || !mfl_ma_slots[h].used) {
        return 0;
    }
    return ma_sound_is_playing(&mfl_ma_slots[h].snd) ? 1 : 0;
}

static int mfl_ma_volume(int h, double v) {
    if (h < 0 || h >= MFL_MA_MAX_SOUNDS || !mfl_ma_slots[h].used) {
        return -1;
    }
    ma_sound_set_volume(&mfl_ma_slots[h].snd, (float)v);
    return 0;
}

static int mfl_ma_unload(int h) {
    mfl_ma_slot* s;
    if (h < 0 || h >= MFL_MA_MAX_SOUNDS || !mfl_ma_slots[h].used) {
        return -1;
    }
    s = &mfl_ma_slots[h];
    ma_sound_stop(&s->snd);
    ma_sound_uninit(&s->snd);
    if (s->is_ref) {
        ma_audio_buffer_ref_uninit(&s->ref);
        free(s->pcm);
    }
    memset(s, 0, sizeof(*s));
    return 0;
}

/* A sine wave at `freq` Hz for `ms` milliseconds at `vol` (0..1), played once.
 * Generates 44.1 kHz mono f32 with 5 ms edge fades (no click), wraps it in a
 * ma_audio_buffer_ref data source and loads it as a normal sound slot. */
static int mfl_ma_tone(double freq, int ms, double vol) {
    ma_uint64 frames, i;
    float* pcm;
    double fade;
    int slot;

    if (freq <= 0.0 || ms <= 0 || vol <= 0.0) {
        return -1;
    }
    if (ms > MFL_MA_TONE_MAX_MS) {
        ms = MFL_MA_TONE_MAX_MS;
    }
    if (mfl_ma_init() != 0) {
        return -1;
    }
    frames = (ma_uint64)(((ma_uint64)MFL_MA_TONE_RATE * (ma_uint64)ms) / 1000u);
    if (frames == 0) {
        frames = 1;
    }
    pcm = (float*)malloc((size_t)frames * sizeof(float));
    if (pcm == NULL) {
        return -1;
    }
    fade = 0.005 * (double)MFL_MA_TONE_RATE;   /* 5 ms */
    for (i = 0; i < frames; i++) {
        double t = (double)i / (double)MFL_MA_TONE_RATE;
        double env = 1.0;
        double e;
        if ((double)i < fade) {
            env = (double)i / fade;
        }
        e = (double)(frames - 1 - i) / fade;
        if (e < env) {
            env = e;
        }
        if (env < 0.0) {
            env = 0.0;
        }
        pcm[i] = (float)(vol * env * sin(2.0 * 3.14159265358979323846 * freq * t));
    }
    slot = mfl_ma_free_slot();
    if (slot < 0) {
        free(pcm);
        return -1;
    }
    memset(&mfl_ma_slots[slot], 0, sizeof(mfl_ma_slots[slot]));
    if (ma_audio_buffer_ref_init(ma_format_f32, 1, pcm, frames, &mfl_ma_slots[slot].ref) != MA_SUCCESS ||
        ma_sound_init_from_data_source(&mfl_ma_engine, (ma_data_source*)&mfl_ma_slots[slot].ref, 0, NULL, &mfl_ma_slots[slot].snd) != MA_SUCCESS) {
        ma_audio_buffer_ref_uninit(&mfl_ma_slots[slot].ref);
        free(pcm);
        return -1;
    }
    mfl_ma_slots[slot].ref.sampleRate = MFL_MA_TONE_RATE;
    mfl_ma_slots[slot].used = 1;
    mfl_ma_slots[slot].is_ref = 1;
    mfl_ma_slots[slot].pcm = pcm;
    return slot;
}

static void mfl_ma_shutdown(void) {
    int i;
    mfl_ma_mic_stop();
    if (!mfl_ma_engine_up) {
        return;
    }
    for (i = 0; i < MFL_MA_MAX_SOUNDS; i++) {
        if (mfl_ma_slots[i].used) {
            mfl_ma_unload(i);
        }
    }
    ma_engine_uninit(&mfl_ma_engine);
    mfl_ma_engine_up = 0;
}

/* ------------------------------------------------------------------ *
 * Capture: one ma_device feeding a single-producer/single-consumer
 * ring of interleaved f32 frames. The audio callback drops the OLDEST
 * frames on overflow so mic_read always sees the most recent audio.
 * ------------------------------------------------------------------ */

static ma_device mfl_ma_mic_dev;
static ma_mutex mfl_ma_mic_lock;
static int mfl_ma_mic_lock_ready;
static int mfl_ma_mic_up;
static int mfl_ma_mic_ch;
static float* mfl_ma_mic_buf;
static ma_uint64 mfl_ma_mic_head;   /* frames written (monotonic) */
static ma_uint64 mfl_ma_mic_tail;   /* frames consumed (monotonic) */

static void mfl_ma_mic_data(ma_device* pDevice, void* pOutput, const void* pInput, ma_uint32 frameCount) {
    const float* in = (const float*)pInput;
    int ch = mfl_ma_mic_ch;
    ma_uint64 head, tail, space, n, pos, first;
    const float* src;
    (void)pDevice;
    (void)pOutput;
    if (in == NULL || frameCount == 0 || ch <= 0 || mfl_ma_mic_buf == NULL) {
        return;
    }
    ma_mutex_lock(&mfl_ma_mic_lock);
    head = mfl_ma_mic_head;
    tail = mfl_ma_mic_tail;
    if (head - tail + frameCount > MFL_MA_MIC_CAP) {
        /* overflow: drop the oldest frames so the reader sees fresh audio */
        tail += head - tail + frameCount - MFL_MA_MIC_CAP;
    }
    space = MFL_MA_MIC_CAP - (head - tail);
    n = frameCount < space ? (ma_uint64)frameCount : space;
    if (n > 0) {
        /* if the input block alone overflows the ring, keep its NEWEST n frames */
        src = in + (ma_uint64)(frameCount - (ma_uint32)n) * (ma_uint64)ch;
        pos = head % MFL_MA_MIC_CAP;
        first = MFL_MA_MIC_CAP - pos;
        if (first > n) {
            first = n;
        }
        memcpy(mfl_ma_mic_buf + pos * (ma_uint64)ch, src, (size_t)first * (size_t)ch * sizeof(float));
        if (n > first) {
            memcpy(mfl_ma_mic_buf, src + first * (ma_uint64)ch, (size_t)(n - first) * (size_t)ch * sizeof(float));
        }
        mfl_ma_mic_head = head + n;
    }
    mfl_ma_mic_tail = tail;
    ma_mutex_unlock(&mfl_ma_mic_lock);
}

static int mfl_ma_mic_start(int rate, int channels) {
    ma_device_config cfg;
    if (channels <= 0) {
        channels = 1;
    }
    if (channels > MA_MAX_CHANNELS) {
        channels = MA_MAX_CHANNELS;
    }
    if (!mfl_ma_mic_lock_ready) {
        if (ma_mutex_init(&mfl_ma_mic_lock) != MA_SUCCESS) {
            return 0;
        }
        mfl_ma_mic_lock_ready = 1;
    }
    mfl_ma_mic_stop();   /* clean restart if already running */
    cfg = ma_device_config_init(ma_device_type_capture);
    cfg.capture.format = ma_format_f32;
    cfg.capture.channels = (ma_uint32)channels;
    cfg.sampleRate = rate > 0 ? (ma_uint32)rate : 0;   /* 0 = device default */
    cfg.dataCallback = mfl_ma_mic_data;
    if (ma_device_init(NULL, &cfg, &mfl_ma_mic_dev) != MA_SUCCESS) {
        return 0;
    }
    /* the device may grant different channels than requested; size the ring
       stride from what it actually delivers */
    mfl_ma_mic_ch = (int)mfl_ma_mic_dev.capture.channels;
    if (mfl_ma_mic_ch <= 0) {
        mfl_ma_mic_ch = 0;
        ma_device_uninit(&mfl_ma_mic_dev);
        return 0;
    }
    mfl_ma_mic_buf = (float*)malloc((size_t)MFL_MA_MIC_CAP * (size_t)mfl_ma_mic_ch * sizeof(float));
    if (mfl_ma_mic_buf == NULL) {
        mfl_ma_mic_ch = 0;
        ma_device_uninit(&mfl_ma_mic_dev);
        return 0;
    }
    mfl_ma_mic_head = 0;
    mfl_ma_mic_tail = 0;
    if (ma_device_start(&mfl_ma_mic_dev) != MA_SUCCESS) {
        ma_device_uninit(&mfl_ma_mic_dev);
        free(mfl_ma_mic_buf);
        mfl_ma_mic_buf = NULL;
        mfl_ma_mic_ch = 0;
        return 0;
    }
    mfl_ma_mic_up = 1;
    return 1;
}

static void mfl_ma_mic_stop(void) {
    if (!mfl_ma_mic_up) {
        return;
    }
    ma_device_stop(&mfl_ma_mic_dev);
    ma_device_uninit(&mfl_ma_mic_dev);
    mfl_ma_mic_up = 0;
    mfl_ma_mic_ch = 0;
    mfl_ma_mic_head = 0;
    mfl_ma_mic_tail = 0;
    free(mfl_ma_mic_buf);
    mfl_ma_mic_buf = NULL;
}

static int mfl_ma_mic_frames(void) {
    ma_uint64 n;
    if (!mfl_ma_mic_up) {
        return 0;
    }
    ma_mutex_lock(&mfl_ma_mic_lock);
    n = mfl_ma_mic_head - mfl_ma_mic_tail;
    ma_mutex_unlock(&mfl_ma_mic_lock);
    return n > 2147483647ULL ? 2147483647 : (int)n;
}

/* Copy up to max_frames interleaved f32 frames into dst (max_frames*channels
 * floats must be writable). Returns frames copied. */
static int mfl_ma_mic_read(void* dst, int max_frames) {
    float* out = (float*)dst;
    int ch, n;
    ma_uint64 tail, avail, pos, first;
    if (!mfl_ma_mic_up || out == NULL || max_frames <= 0) {
        return 0;
    }
    ch = mfl_ma_mic_ch;
    ma_mutex_lock(&mfl_ma_mic_lock);
    avail = mfl_ma_mic_head - mfl_ma_mic_tail;
    n = max_frames < (int)avail ? max_frames : (int)avail;
    if (n > 0) {
        tail = mfl_ma_mic_tail;
        pos = tail % MFL_MA_MIC_CAP;
        first = MFL_MA_MIC_CAP - pos;
        if (first > (ma_uint64)n) {
            first = (ma_uint64)n;
        }
        memcpy(out, mfl_ma_mic_buf + pos * (ma_uint64)ch, (size_t)first * (size_t)ch * sizeof(float));
        if ((ma_uint64)n > first) {
            memcpy(out + first * (ma_uint64)ch, mfl_ma_mic_buf, (size_t)((ma_uint64)n - first) * (size_t)ch * sizeof(float));
        }
        mfl_ma_mic_tail = tail + (ma_uint64)n;
    }
    ma_mutex_unlock(&mfl_ma_mic_lock);
    return n;
}

static int mfl_ma_mic_channels(void) {
    return mfl_ma_mic_ch;
}

static int mfl_ma_mic_rate(void) {
    return mfl_ma_mic_up ? (int)mfl_ma_mic_dev.sampleRate : 0;
}

#endif /* MACHIN_AUDIO_H */
