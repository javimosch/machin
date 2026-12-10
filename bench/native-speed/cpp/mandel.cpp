#include <cstdint>
#include <cstdio>

int main() {
    std::int64_t w = 1000, h = 1000, maxit = 1000, total = 0;
    for (std::int64_t py = 0; py < h; py++) {
        for (std::int64_t px = 0; px < w; px++) {
            double x0 = ((double)px / (double)w) * 3.5 - 2.5;
            double y0 = ((double)py / (double)h) * 2.0 - 1.0;
            double x = 0.0, y = 0.0;
            std::int64_t it = 0;
            while (it < maxit) {
                double x2 = x * x, y2 = y * y;
                if (x2 + y2 > 4.0) break;
                y = 2.0 * x * y + y0;
                x = x2 - y2 + x0;
                it++;
            }
            total += it;
        }
    }
    std::printf("%lld\n", (long long)total);
}
