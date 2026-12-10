# Benchmark: HTTP server throughput

A hello-world server: machweb before and after keep-alive (#830), Go `net/http`
and Node `http`, driven by `wrk` (2 threads, best of 3 runs of 4 s).

## Results (2026-12-10)

6-core Linux container on a heavily loaded host (load average 21-28), load
generator on the same cores. Treat differences under about 30% as noise.

| connections | mode | before | after | Go 1.22 | Node 18 |
|--:|---|--:|--:|--:|--:|
| 8 | keep-alive | 9,269 | 53,519 | 55,590 | 35,141 |
| 64 | keep-alive | 10,392 | 54,760 | 86,222 | 34,914 |
| 256 | keep-alive | 11,163 | 60,006 | 79,955 | 30,457 |
| 8 | close | 9,391 | 9,236 | 17,097 | 6,213 |
| 64 | close | 9,785 | 10,540 | 22,696 | 6,080 |
| 256 | close | 10,728 | 13,799 | 24,213 | 6,437 |

Requests per second. "before" never reused a connection, so its two modes match.
At 256 connections the p99 latency in `close` mode went from 1.37 s to 32 ms,
which is the larger listen backlog.

One thread per connection still costs: with `Connection: close`, Go is about
twice as fast.

## Reproduce

```bash
./run.sh        # needs go, node, wrk and a C compiler; BASE=<git ref> sets "before"
```
