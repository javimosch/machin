#include <cstddef>
#include <cstdint>
#include <cstdio>
#include <vector>

int main() {
    std::size_t n = 10000000;
    std::vector<std::int64_t> sieve;
    for (std::size_t i = 0; i <= n; i++) sieve.push_back(1);
    sieve[0] = 0;
    sieve[1] = 0;
    for (std::size_t p = 2; p * p <= n; p++) {
        if (sieve[p] == 1) {
            for (std::size_t m = p * p; m <= n; m += p) sieve[m] = 0;
        }
    }
    std::int64_t count = 0;
    for (std::size_t k = 0; k <= n; k++) count += sieve[k];
    std::printf("%lld\n", (long long)count);
}
