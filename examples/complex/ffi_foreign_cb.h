/* C-ABI shim for examples/complex/ffi_foreign_cb.mfl (#853).
 *
 * This header stands in for the shim you would write around an Objective-C
 * framework (ScreenCaptureKit, AVFoundation, Accessibility): the framework
 * has no C symbols to `extern`, so a small C/ObjC layer exposes plain C
 * functions, and framework delegate callbacks are adapted onto MFL's
 * captureless `cb(...)` function pointers.
 *
 * `invoke_cb_foreign` mimics how those frameworks deliver events: the callback
 * runs on a thread the caller did not create (a dispatch queue / capture
 * queue), not on a machin goroutine. It blocks until that thread finishes so
 * the example's output is deterministic. */
#include <pthread.h>
#include <stdint.h>

typedef struct {
    int64_t (*cb)(int64_t);
    int64_t n;
    int64_t out;
} mfl_cb_job;

static void* mfl_cb_foreign_main(void* p) {
    mfl_cb_job* j = (mfl_cb_job*)p;
    j->out = j->cb(j->n);
    return NULL;
}

static int64_t invoke_cb_foreign(int64_t (*cb)(int64_t), int64_t n) {
    mfl_cb_job j;
    j.cb = cb;
    j.n = n;
    j.out = -1;
    pthread_t t;
    if (pthread_create(&t, NULL, mfl_cb_foreign_main, &j) != 0) {
        return -1;
    }
    pthread_join(t, NULL);
    return j.out;
}
