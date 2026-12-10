#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>

int main(void) {
    size_t n = 10000000, len = 0, cap = 0;
    int64_t *sieve = NULL;
    /* Grown by doubling, like append / push in the other languages. */
    for (size_t i = 0; i <= n; i++) {
        if (len == cap) {
            cap = cap ? cap * 2 : 8;
            sieve = realloc(sieve, cap * sizeof *sieve);
            if (!sieve) return 1;
        }
        sieve[len++] = 1;
    }
    sieve[0] = 0;
    sieve[1] = 0;
    for (size_t p = 2; p * p <= n; p++) {
        if (sieve[p] == 1) {
            for (size_t m = p * p; m <= n; m += p) sieve[m] = 0;
        }
    }
    int64_t count = 0;
    for (size_t k = 0; k <= n; k++) count += sieve[k];
    printf("%lld\n", (long long)count);
    free(sieve);
}
