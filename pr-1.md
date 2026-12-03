## Description

Adds benchmarks for the dynamic connection pool that the gRPC and HTTP/2 transports share, so that changes to how the pool grows, picks and evicts connections can be measured against what it does today. **This PR changes no production code.**

The benchmarks use only APIs that exist on `main` (the transports' public API and their dial hooks), so the same files build and run unchanged against any revision. That is how the rest of this stack is measured: every "before" in the later PRs is this PR's code, run with the same harness on the same machine.

### Stack

This is part 1 of 5. The PRs are stacked as commits on a chain of branches, so until the earlier ones land the diff of a later PR also shows theirs: review only the last commit of each (`7ef08549` for this one).

| # | PR | Branch | Change |
|---|---|---|---|
| **1** | **_(to be opened)_** | `saurabhnegi/pool-1-benchmarks` (`7ef08549`) | **Benchmarks for the pool (no production change)** |
| 2 | _(to be opened)_ | `saurabhnegi/pool-2-scale-up` (`21510eff`) | Scale up in parallel; back off from failed dials |
| 3 | _(to be opened)_ | `saurabhnegi/pool-3-grpc-ready` (`e776b980`) | gRPC: send requests to connections that are ready |
| 4 | _(to be opened)_ | `saurabhnegi/pool-4-h2-first-dial` (`41ac0379`) | HTTP/2: share the first dial; honor request deadlines while it runs |
| 5 | _(to be opened)_ | `saurabhnegi/pool-5-h2-conn-lifecycle` (`180405c0`) | HTTP/2: let a closing connection finish its requests; probe a silent one |

What the later PRs fix, in the order of the table: a pool that ramps up one connection at a time, publishes gRPC connections before they can carry requests, and dials a destination that refuses connections as fast as the dials fail (2); gRPC sending requests to connections that cannot serve (3); HTTP/2 requests overrunning their deadline behind the first dial (4); and, for HTTP/2, a GOAWAY aborting requests the server will still answer, and a connection that has died or never served being used until the transport's idle check closes it (5).

### What is benchmarked

`transport/internal/connpool`, with fake connections and no network:

| Benchmark | Measures |
|---|---|
| `PickConn`, `TryScaleUpIdle`, `TryScaleUpSaturated` | what every request pays to pick a connection and ask whether the pool must grow, for 1, 4, 16 and 50 connections (`TryScaleUpIdle`: 4, 16 and 50, see below) |
| `ScaleUpRamp` | time for the pool to grow under load for several connect times, and how many dials it makes |
| `ScaleUpFailingDials` | how often the pool dials while every dial fails |

`TryScaleUpIdle` has no single-connection case. With every goroutine on that one connection's counter, the same test binary measured about 30 ns an operation in some runs and about 45 ns in others, with no change to the code (a binary run three times on each of eight 4-core blocks: the swing followed the process, not the cores it ran on), which a comparison of two builds would read as a change.

`transport/grpc` and `transport/http`, with a real client and server on loopback:

| Scenario (`BenchmarkPool…` / `BenchmarkH2Pool…`) | gRPC | HTTP/2 | Measures |
|---|:-:|:-:|---|
| `SteadyState` | yes | yes | the cost of a call on a warm pool, with 1, 32 and 256 callers |
| `ColdStart` | yes | yes | a burst of calls on a peer with no usable connection yet, with slow connects or a slow handshake |
| `ColdStartDeadline` | | yes | the same burst when the calls' deadline is shorter than the connect time: do they return at their deadline? |
| `Ramp` | yes | yes | how fast the pool grows under a steady load that needs several connections, with slow connects |
| `Spike` | yes | yes | a warm pool of one connection hit by a load that needs several |
| `SpikeRefusedDials` | yes | yes | the same spike while every new dial is refused |
| `HungListener` | | yes | the same spike while new connections reach a server that accepts them and never answers |
| `ServerStreamLimit` | | yes | a burst larger than the stream limit the server advertises on its one connection |
| `GracefulGoAway` | | yes | the server sends a graceful GOAWAY while requests are in flight |
| `HalfOpen` | | yes | the only connection stops answering without closing |
| `BrokenConnection` | yes | | one of several connections breaks and cannot reconnect |

Each scenario builds a new client per iteration, because what is measured is how a pool behaves from a given starting point. Besides `ns/op`, `B/op` and `allocs/op` they report what matters for the scenario (`burst-ms`, `ramp-ms`, `spike-ms`, `overshoot-ms`, `recover-ms`, `inflight-failed`, `err/op`, `conns`, `dials`, `extra-dials`); the file headers define each one.

### Running them

The per-request benchmarks and the steady-state ones run with the default invocation, which is what CI repeats for every changed package. The scenarios take wall-clock time per iteration, so they run only when `POOL_SCENARIOS` is set and are skipped otherwise.

```
# default invocation: per-request and steady-state benchmarks
go test ./transport/internal/connpool ./transport/grpc ./transport/http -run '^$' -bench . -benchmem

# everything, scenarios included
POOL_SCENARIOS=1 go test ./transport/internal/connpool -run '^$' -bench .            -benchmem -count 10
POOL_SCENARIOS=1 go test ./transport/grpc              -run '^$' -bench BenchmarkPool   -benchmem -count 10
POOL_SCENARIOS=1 go test ./transport/http              -run '^$' -bench BenchmarkH2Pool -benchmem -count 10

# compare two revisions
benchstat before.txt after.txt
```

### What `main` does today

Medians of 10 runs on this PR's code (the same as `main` plus these files), on one machine with 96 CPUs. Treat them as a yardstick for comparing revisions, not as absolute numbers.

<details><summary>All results: `transport/internal/connpool`</summary>

| Benchmark | Metric | Median | Min – max |
|---|---|---|---|
| `ScaleUpFailingDials` | B/op | 61.4 KiB | 61.2 KiB – 68.9 KiB |
| `ScaleUpFailingDials` | allocs/op | 894 | 893 – 1,004 |
| `ScaleUpRamp/connect=0s` | ramp-ms | 5.59 | 5.43 – 5.64 |
| `ScaleUpRamp/connect=0s` | dials | 9 | 9 – 9 |
| `ScaleUpRamp/connect=0s` | B/op | 94.2 KiB | 93.7 KiB – 104 KiB |
| `ScaleUpRamp/connect=0s` | allocs/op | 1,345 | 1,343 – 1,365 |
| `ScaleUpRamp/connect=25ms` | ramp-ms | 216 | 215 – 218 |
| `ScaleUpRamp/connect=25ms` | dials | 9 | 9 – 9 |
| `ScaleUpRamp/connect=25ms` | B/op | 95.6 KiB | 95.3 KiB – 99.2 KiB |
| `ScaleUpRamp/connect=25ms` | allocs/op | 1366 | 1,364 – 1,372 |
| `ScaleUpRamp/connect=5ms` | ramp-ms | 49.8 | 48.8 – 51.9 |
| `ScaleUpRamp/connect=5ms` | dials | 9 | 9 – 9 |
| `ScaleUpRamp/connect=5ms` | B/op | 95.6 KiB | 95.4 KiB – 96.8 KiB |
| `ScaleUpRamp/connect=5ms` | allocs/op | 1,368 | 1,366 – 1,370 |

</details>

<details><summary>All results: `transport/grpc`</summary>

| Benchmark | Metric | Median | Min – max |
|---|---|---|---|
| `PoolBrokenConnection` | err/op | 0.887 | 0.885 – 0.89 |
| `PoolBrokenConnection` | B/op | 1.85 MiB | 1.85 MiB – 1.86 MiB |
| `PoolBrokenConnection` | allocs/op | 22688 | 22,615 – 22,751 |
| `PoolColdStart/handshake=0s/burst=1` | burst-ms | 0.215 | 0.21 – 0.221 |
| `PoolColdStart/handshake=0s/burst=1` | err/op | 0 | 0 – 0 |
| `PoolColdStart/handshake=0s/burst=1` | B/op | 202 KiB | 202 KiB – 203 KiB |
| `PoolColdStart/handshake=0s/burst=1` | allocs/op | 1,091 | 1,091 – 1,091 |
| `PoolColdStart/handshake=0s/burst=64` | burst-ms | 1.54 | 1.5 – 1.64 |
| `PoolColdStart/handshake=0s/burst=64` | err/op | 0 | 0 – 0 |
| `PoolColdStart/handshake=0s/burst=64` | B/op | 1.22 MiB | 1.21 MiB – 1.22 MiB |
| `PoolColdStart/handshake=0s/burst=64` | allocs/op | 15,796 | 15,795 – 15,799 |
| `PoolColdStart/handshake=20ms/burst=1` | burst-ms | 20.5 | 20.5 – 20.6 |
| `PoolColdStart/handshake=20ms/burst=1` | err/op | 0 | 0 – 0 |
| `PoolColdStart/handshake=20ms/burst=1` | B/op | 203 KiB | 202 KiB – 205 KiB |
| `PoolColdStart/handshake=20ms/burst=1` | allocs/op | 1,091 | 1,089 – 1,091 |
| `PoolColdStart/handshake=20ms/burst=64` | burst-ms | 21.7 | 21.5 – 22 |
| `PoolColdStart/handshake=20ms/burst=64` | err/op | 0 | 0 – 0 |
| `PoolColdStart/handshake=20ms/burst=64` | B/op | 1.21 MiB | 1.19 MiB – 1.22 MiB |
| `PoolColdStart/handshake=20ms/burst=64` | allocs/op | 15,796 | 15,787 – 15,804 |
| `PoolRamp/handshake=0s` | ramp-ms | 25.8 | 24.7 – 26.9 |
| `PoolRamp/handshake=0s` | dials | 8 | 8 – 8 |
| `PoolRamp/handshake=0s` | B/op | 26.5 MiB | 25.8 MiB – 27 MiB |
| `PoolRamp/handshake=0s` | allocs/op | 394394 | 383,851 – 402,505 |
| `PoolRamp/handshake=20ms` | ramp-ms | 59.6 | 57.8 – 60.2 |
| `PoolRamp/handshake=20ms` | dials | 8 | 8 – 8 |
| `PoolRamp/handshake=20ms` | B/op | 41.8 MiB | 40.5 MiB – 43.4 MiB |
| `PoolRamp/handshake=20ms` | allocs/op | 637,087 | 616,302 – 662,921 |
| `PoolSpike/handshake=0s` | spike-ms | 137 | 134 – 140 |
| `PoolSpike/handshake=0s` | err/op | 0 | 0 – 0 |
| `PoolSpike/handshake=0s` | conns | 6 | 6 – 6 |
| `PoolSpike/handshake=0s` | extra-dials | 5 | 5 – 5 |
| `PoolSpike/handshake=0s` | B/op | 31.1 MiB | 31 MiB – 31.2 MiB |
| `PoolSpike/handshake=0s` | allocs/op | 477994 | 477,495 – 478,576 |
| `PoolSpike/handshake=20ms` | spike-ms | 151 | 149 – 154 |
| `PoolSpike/handshake=20ms` | err/op | 0 | 0 – 0 |
| `PoolSpike/handshake=20ms` | conns | 6 | 6 – 6 |
| `PoolSpike/handshake=20ms` | extra-dials | 5 | 5 – 5 |
| `PoolSpike/handshake=20ms` | B/op | 31.2 MiB | 31.1 MiB – 31.4 MiB |
| `PoolSpike/handshake=20ms` | allocs/op | 477,533 | 477,053 – 477,824 |
| `PoolSpikeRefusedDials` | spike-ms | 64 | 57.8 – 70.7 |
| `PoolSpikeRefusedDials` | err/op | 0.877 | 0.861 – 0.897 |
| `PoolSpikeRefusedDials` | conns | 2.71 | 2.53 – 2.95 |
| `PoolSpikeRefusedDials` | extra-dials | 1.71 | 1.53 – 1.95 |
| `PoolSpikeRefusedDials` | B/op | 13 MiB | 12.6 MiB – 13.3 MiB |
| `PoolSpikeRefusedDials` | allocs/op | 206,035 | 200,260 – 211,019 |
| `PoolSteadyState/callers=1` | err/op | 0 | 0 – 0 |
| `PoolSteadyState/callers=1` | conns | 1 | 1 – 1 |
| `PoolSteadyState/callers=1` | B/op | 15.1 KiB | 15.1 KiB – 15.2 KiB |
| `PoolSteadyState/callers=1` | allocs/op | 250 | 250 – 250 |
| `PoolSteadyState/callers=256` | err/op | 0 | 0 – 0 |
| `PoolSteadyState/callers=256` | conns | 4 | 4 – 4 |
| `PoolSteadyState/callers=256` | B/op | 15.1 KiB | 15 KiB – 15.1 KiB |
| `PoolSteadyState/callers=256` | allocs/op | 230 | 230 – 230 |
| `PoolSteadyState/callers=32` | err/op | 0 | 0 – 0 |
| `PoolSteadyState/callers=32` | conns | 1 | 1 – 1 |
| `PoolSteadyState/callers=32` | B/op | 15.5 KiB | 15.4 KiB – 15.7 KiB |
| `PoolSteadyState/callers=32` | allocs/op | 231 | 231 – 231 |

</details>

<details><summary>All results: `transport/http`</summary>

| Benchmark | Metric | Median | Min – max |
|---|---|---|---|
| `H2PoolColdStart/connect=20ms/burst=64` | burst-ms | 21.7 | 21.5 – 21.8 |
| `H2PoolColdStart/connect=20ms/burst=64` | err/op | 0 | 0 – 0 |
| `H2PoolColdStart/connect=20ms/burst=64` | B/op | 764 KiB | 746 KiB – 765 KiB |
| `H2PoolColdStart/connect=20ms/burst=64` | allocs/op | 8,548 | 8,278 – 8,565 |
| `H2PoolColdStart/handshake=20ms/burst=64` | burst-ms | 20.9 | 20.8 – 21 |
| `H2PoolColdStart/handshake=20ms/burst=64` | err/op | 0 | 0 – 0 |
| `H2PoolColdStart/handshake=20ms/burst=64` | B/op | 773 KiB | 770 KiB – 779 KiB |
| `H2PoolColdStart/handshake=20ms/burst=64` | allocs/op | 8,304 | 8,295 – 8,553 |
| `H2PoolColdStart/instant/burst=64` | burst-ms | 1.17 | 1.1 – 1.37 |
| `H2PoolColdStart/instant/burst=64` | err/op | 0 | 0 – 0 |
| `H2PoolColdStart/instant/burst=64` | B/op | 742 KiB | 739 KiB – 778 KiB |
| `H2PoolColdStart/instant/burst=64` | allocs/op | 8266 | 8,262 – 8,297 |
| `H2PoolColdStartDeadline` | overshoot-ms | 71.1 | 71 – 71.2 |
| `H2PoolColdStartDeadline` | err/op | 1 | 1 – 1 |
| `H2PoolColdStartDeadline` | B/op | 339 KiB | 337 KiB – 340 KiB |
| `H2PoolColdStartDeadline` | allocs/op | 4,088 | 4,083 – 4,094 |
| `H2PoolGracefulGoAway` | inflight-failed | 16 | 16 – 16 |
| `H2PoolGracefulGoAway` | B/op | 303 KiB | 286 KiB – 311 KiB |
| `H2PoolGracefulGoAway` | allocs/op | 2,198 | 2,130 – 2,278 |
| `H2PoolHalfOpen` | recover-ms | 6040 | 6,038 – 6,041 |
| `H2PoolHalfOpen` | B/op | 404 KiB | 389 KiB – 421 KiB |
| `H2PoolHalfOpen` | allocs/op | 4618 | 4,526 – 4,832 |
| `H2PoolHungListener` | spike-ms | 644 | 634 – 677 |
| `H2PoolHungListener` | err/op | 0.341 | 0.334 – 0.348 |
| `H2PoolHungListener` | conns | 6 | 6 – 6 |
| `H2PoolHungListener` | extra-dials | 5 | 5 – 5 |
| `H2PoolHungListener` | B/op | 18.9 MiB | 18.4 MiB – 19.4 MiB |
| `H2PoolHungListener` | allocs/op | 215,150 | 213,589 – 216,167 |
| `H2PoolRamp/connect=0s` | ramp-ms | 15.7 | 14.4 – 16.8 |
| `H2PoolRamp/connect=0s` | dials | 8 | 8 – 8 |
| `H2PoolRamp/connect=0s` | B/op | 16.2 MiB | 15.7 MiB – 16.6 MiB |
| `H2PoolRamp/connect=0s` | allocs/op | 182418 | 176,054 – 185,654 |
| `H2PoolRamp/connect=20ms` | ramp-ms | 175 | 173 – 176 |
| `H2PoolRamp/connect=20ms` | dials | 8 | 8 – 8 |
| `H2PoolRamp/connect=20ms` | B/op | 139 MiB | 138 MiB – 141 MiB |
| `H2PoolRamp/connect=20ms` | allocs/op | 1612342 | 1,584,553 – 1,629,220 |
| `H2PoolServerStreamLimit` | spike-ms | 1126 | 1,124 – 1,141 |
| `H2PoolServerStreamLimit` | err/op | 0 | 0 – 0 |
| `H2PoolServerStreamLimit` | conns | 4 | 4 – 4 |
| `H2PoolServerStreamLimit` | extra-dials | 3 | 3 – 3 |
| `H2PoolServerStreamLimit` | B/op | 23.6 MiB | 23.1 MiB – 24.8 MiB |
| `H2PoolServerStreamLimit` | allocs/op | 260858 | 260,185 – 266,672 |
| `H2PoolSpike/connect=20ms` | spike-ms | 148 | 147 – 151 |
| `H2PoolSpike/connect=20ms` | err/op | 0 | 0 – 0 |
| `H2PoolSpike/connect=20ms` | conns | 6 | 6 – 6 |
| `H2PoolSpike/connect=20ms` | extra-dials | 5 | 5 – 5 |
| `H2PoolSpike/connect=20ms` | B/op | 23 MiB | 22.8 MiB – 23.1 MiB |
| `H2PoolSpike/connect=20ms` | allocs/op | 256466 | 256,160 – 256,699 |
| `H2PoolSpike/handshake=20ms` | spike-ms | 186 | 130 – 1,105 |
| `H2PoolSpike/handshake=20ms` | err/op | 0 | 0 – 0 |
| `H2PoolSpike/handshake=20ms` | conns | 6 | 6 – 6 |
| `H2PoolSpike/handshake=20ms` | extra-dials | 5 | 5 – 5 |
| `H2PoolSpike/handshake=20ms` | B/op | 23.1 MiB | 22.9 MiB – 23.8 MiB |
| `H2PoolSpike/handshake=20ms` | allocs/op | 256680 | 256,362 – 259,061 |
| `H2PoolSpike/instant` | spike-ms | 129 | 127 – 137 |
| `H2PoolSpike/instant` | err/op | 0 | 0 – 0 |
| `H2PoolSpike/instant` | conns | 6 | 6 – 6 |
| `H2PoolSpike/instant` | extra-dials | 5 | 5 – 5 |
| `H2PoolSpike/instant` | B/op | 23.2 MiB | 23 MiB – 23.5 MiB |
| `H2PoolSpike/instant` | allocs/op | 256462 | 255,938 – 256,840 |
| `H2PoolSpikeRefusedDials` | spike-ms | 414 | 413 – 417 |
| `H2PoolSpikeRefusedDials` | err/op | 0 | 0 – 0 |
| `H2PoolSpikeRefusedDials` | conns | 1 | 1 – 1 |
| `H2PoolSpikeRefusedDials` | extra-dials | 667 | 608 – 731 |
| `H2PoolSpikeRefusedDials` | B/op | 23.2 MiB | 22.6 MiB – 23.5 MiB |
| `H2PoolSpikeRefusedDials` | allocs/op | 257092 | 256,085 – 257,821 |
| `H2PoolSteadyState/callers=1` | err/op | 0 | 0 – 0 |
| `H2PoolSteadyState/callers=1` | conns | 1 | 1 – 1 |
| `H2PoolSteadyState/callers=1` | B/op | 11.1 KiB | 11.1 KiB – 11.3 KiB |
| `H2PoolSteadyState/callers=1` | allocs/op | 122 | 122 – 122 |
| `H2PoolSteadyState/callers=256` | err/op | 0 | 0 – 0 |
| `H2PoolSteadyState/callers=256` | conns | 4 | 4 – 4 |
| `H2PoolSteadyState/callers=256` | B/op | 11.5 KiB | 11.5 KiB – 11.7 KiB |
| `H2PoolSteadyState/callers=256` | allocs/op | 123 | 122 – 123 |
| `H2PoolSteadyState/callers=32` | err/op | 0 | 0 – 0 |
| `H2PoolSteadyState/callers=32` | conns | 1 | 1 – 1 |
| `H2PoolSteadyState/callers=32` | B/op | 11.6 KiB | 11.6 KiB – 11.7 KiB |
| `H2PoolSteadyState/callers=32` | allocs/op | 122 | 122 – 122 |

</details>

The numbers that the later PRs move:

- **Ramp (PR 2).** `ScaleUpRamp` takes 216 ms to reach 9 connections when connecting takes 25 ms (one connect time per connection, 9 dials). With real servers, `PoolRamp` (gRPC) takes 26 ms and 60 ms (0 and 20 ms handshake) and `H2PoolRamp` 16 ms and 175 ms (0 and 20 ms connect time), with 8 dials each.
- **Dial storms (PR 2).** `ScaleUpFailingDials`: 77 dial attempts in 400 ms while every dial fails. `H2PoolSpikeRefusedDials`: 667 extra dials during a 400 ms spike against a listener that refuses connections. `PoolSpikeRefusedDials` (gRPC): 88% of the calls fail at once, on connections that never connected (`err/op` 0.877).
- **A broken gRPC connection (PR 3).** `PoolBrokenConnection`: 89% of the calls fail (`err/op` 0.887), because the connection that cannot connect has no requests in flight and so looks the least loaded.
- **The first HTTP/2 dial (PR 4).** `H2PoolColdStartDeadline`: the slowest call returns 71 ms after its deadline.
- **GOAWAY and connections that stop answering (PR 5).** `H2PoolGracefulGoAway`: 16 requests in flight at the GOAWAY fail. `H2PoolHalfOpen`: the pool does not recover within the benchmark's 6 s window (60 timeouts). `H2PoolHungListener`: 34% of the calls fail (`err/op` 0.341) while new connections reach a server that never answers.
- **Steady states that must not move.** At 256 callers the pool settles at 4 connections (`PoolSteadyState`, `H2PoolSteadyState`), and a spike of 400 callers leaves 6 (`PoolSpike`, `H2PoolSpike`).

## Test Plan

- Every package builds (`internal/cover` excepted: it does not compile with the Go 1.26 toolchain used here, on `main` as well, because of its pinned `golang.org/x/tools`), `go vet ./transport/...` is clean (its `stdversion` check confirms nothing newer than Go 1.23 is used), and the three packages pass `gofmt -s`, `goimports`, `golint`, `staticcheck` and `errcheck -ignoretests` with the filters `make lint` uses.
- The benchmarks were run on this PR's code with and without `POOL_SCENARIOS`; every scenario completes, reports its metrics and exits cleanly. The packages' `TestMain` leak checks (goleak) run after the benchmarks, so a scenario that leaked a goroutine or a connection would fail the run.
- The same files were run on every later commit of this stack, unchanged, to produce the before/after tables in the later PRs.
- What CI's `benchcompare` sees: the benchmark set it runs for a PR touching these packages (`-bench=. -count=6 -benchtime=1s`, scenarios skipped), replayed on a 4-CPU slice of the machine for `main` and this PR:

**CI regression rule: no row flagged.** (289 rows compared, 24 changed significantly)

<details><summary>CI benchmark replay, main vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `AddApplicationHeaders` | sec/op | 423.6n | 323.4n | -23.65% (p=0.002 n=6) |
| `ConfigResolverGet/ProviderChangingEveryCall` | sec/op | 77.10n | 74.29n | -3.65% (p=0.002 n=6) |
| `ConfigResolverGet/ProviderUnchanged` | sec/op | 18.52n | 18.48n | -0.19% (p=0.030 n=6) |
| `CreateRequest/no_headers` | sec/op | 358.8n | 349.9n | -2.45% (p=0.004 n=6) |
| `DrainingBodyClose/end_not_yet_read` | sec/op | 342.0n | 330.9n | -3.23% (p=0.024 n=6) |
| `FromHTTPHeadersCapacity/header-heavy/default/unfiltered` | sec/op | 6.212µ | 6.663µ | +7.25% (p=0.002 n=6) |
| `FromHTTPHeadersCapacity/small/default/scan` | sec/op | 663.1n | 635.9n | -4.10% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/small/default/zero` | sec/op | 548.3n | 568.3n | +3.65% (p=0.026 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | B/op | 7.564Ki | 7.569Ki | +0.06% (p=0.030 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | sec/op | 18.61µ | 17.02µ | -8.53% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/s | 52.48Mi | 57.38Mi | +9.34% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | sec/op | 59.39µ | 55.66µ | -6.28% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | B/s | 526.2Mi | 561.4Mi | +6.70% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | sec/op | 46.02µ | 43.87µ | -4.68% (p=0.026 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | B/s | 679.1Mi | 712.4Mi | +4.91% (p=0.026 n=6) |
| `H2ConnectionContention/conns=1` | sec/op | 8.497µ | 7.852µ | -7.59% (p=0.002 n=6) |
| `HTTP2GoAway/happy_path:_no-op_middleware,_no_GOAWAY,_valid_Request.Body` | sec/op | 49.24µ | 52.02µ | +5.65% (p=0.026 n=6) |
| `HTTP2GoAway/sad_path:_custom_middleware,_one_GOAWAY,_valid_Request.Body_becomes_invalid` | sec/op | 102.8µ | 102.6µ | -0.25% (p=0.009 n=6) |
| `IsReserved/rpc-service` | sec/op | 6.835n | 6.553n | -4.12% (p=0.024 n=6) |
| `OutboundResponseHeaderCapacity/header-heavy/zero` | sec/op | 4.550µ | 4.731µ | +3.98% (p=0.041 n=6) |
| `OutboundResponseHeaderCapacity/small/zero` | sec/op | 463.1n | 439.2n | -5.17% (p=0.026 n=6) |
| `RetainPeerIsolated` | sec/op | 73.55n | 72.18n | -1.86% (p=0.026 n=6) |
| `TransportRequestToMetadata/dense_sixteen` | sec/op | 1.687µ | 1.305µ | -22.64% (p=0.002 n=6) |
| `TransportRequestToMetadata/eight` | sec/op | 1066.0n | 884.2n | -17.05% (p=0.002 n=6) |

</details>

The replay puts every tree on its own cores of a shared machine, so it has a noise floor: this PR's production code is `main`'s, yet rows that this PR does not touch (the header and request-building benchmarks, for instance) move by up to about 25%, in both directions. Read the replays in the later PRs with that in mind; the interleaved runs there are the precise comparison.

## Risk

[x]Low
[ ]Medium
[ ]High

### Reason:
Test-only change: three new `_test.go` files, no production code, no public API. The only cost is CI time: the default benchmark invocation now also runs the per-request and steady-state benchmarks (the scenarios stay skipped), which adds about 2¼ minutes (on the 4-CPU slice used here, a run goes from 12½ to 14¾ minutes) to the benchcompare phase for these packages.

RELEASE NOTES:
N/a
