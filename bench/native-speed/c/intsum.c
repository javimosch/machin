#include <stdint.h>
#include <stdio.h>

int main(void) {
    int64_t n = 1000000000, md = 1000000007, s = 0, i = 1;
    while (i <= n) {
        s = (s + i * i) % md;
        i++;
    }
    printf("%lld\n", (long long)s);
}
