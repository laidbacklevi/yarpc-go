## Description

Adds benchmarks for the dynamic connection pool that the gRPC and HTTP/2 transports share, so that changes to how the pool grows, picks and evicts connections can be measured against what it does today. **This PR changes no production code.**

The benchmarks use only APIs that exist on `main` (the transports' public API and their dial hooks), so the same files build and run unchanged against any revision. That is how the rest of this stack is measured: every "before" in the later PRs is this PR's code, run with the same harness on the same machine.

### Stack

This is part 1 of 5. The PRs are stacked as commits on a chain of branches, so until the earlier ones land the diff of a later PR also shows theirs: review only the last commit of each (`7ef08549` for this one).

| # | PR | Branch | Change |
|---|---|---|---|
| **1** | **#2623** | `saurabhnegi/pool-1-benchmarks` (`7ef08549`) | **Benchmarks for the pool (no production change)** |
| 2 | #2624 | `saurabhnegi/pool-2-scale-up` (`b711e86d`) | Scale up in parallel; back off from failed dials |
| 3 | #2625 | `saurabhnegi/pool-3-grpc-ready` (`10afa28f`) | gRPC: send requests to connections that are ready |
| 4 | #2626 | `saurabhnegi/pool-4-h2-first-dial` (`196fca89`) | HTTP/2: share the first dial; honor request deadlines while it runs |
| 5 | #2627 | `saurabhnegi/pool-5-h2-conn-lifecycle` (`d23b5abe`) | HTTP/2: let a closing connection finish its requests; probe a silent one |

What the later PRs fix, in the order of the table: a pool that ramps up one connection at a time, publishes gRPC connections before they can carry requests, and dials a destination that refuses connections as fast as the dials fail (2); gRPC sending requests to connections that cannot serve (3); HTTP/2 requests overrunning their deadline behind the first dial (4); and, for HTTP/2, a GOAWAY aborting requests the server will still answer, and a connection that has died or never served being used until the transport's idle check closes it (5).

### What is benchmarked

`transport/internal/connpool`, with fake connections and no network:

| Benchmark | Measures |
|---|---|
| `PickConn`, `TryScaleUpIdle`, `TryScaleUpSaturated` | what every request pays to pick a connection and ask whether the pool must grow, for 1, 4, 16 and 50 connections (`TryScaleUpIdle`: 4, 16 and 50, see below) |
| `ScaleUpRamp` | time for the pool to grow under load for several connect times, and how many dials it makes |
| `ScaleUpFailingDials` | how often the pool dials while every dial fails |

`TryScaleUpIdle` has no single-connection case. With every goroutine on that one connection's counter, the same test binary measured about 26 ns an operation in some runs and about 42 ns in others, with no change to the code (one binary run three times on each of eight 4-core blocks: four blocks gave about 42 ns every time (once with one sample of six at 27 ns), three gave about 26 ns every time, and one gave 26, 42 and 27 ns in its three runs), which a comparison of two builds would read as a change.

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
| `ScaleUpFailingDials` | B/op | 61.7 KiB | 61.3 KiB – 69.2 KiB |
| `ScaleUpFailingDials` | allocs/op | 897 | 893 – 1,011 |
| `ScaleUpRamp/connect=0s` | ramp-ms | 5.59 | 5.2 – 5.88 |
| `ScaleUpRamp/connect=0s` | dials | 9 | 9 – 9 |
| `ScaleUpRamp/connect=0s` | B/op | 94.6 KiB | 93.6 KiB – 102 KiB |
| `ScaleUpRamp/connect=0s` | allocs/op | 1,345 | 1,343 – 1,360 |
| `ScaleUpRamp/connect=25ms` | ramp-ms | 217 | 215 – 218 |
| `ScaleUpRamp/connect=25ms` | dials | 9 | 9 – 9 |
| `ScaleUpRamp/connect=25ms` | B/op | 95.5 KiB | 95.3 KiB – 95.7 KiB |
| `ScaleUpRamp/connect=25ms` | allocs/op | 1,366 | 1,363 – 1,371 |
| `ScaleUpRamp/connect=5ms` | ramp-ms | 49.2 | 47.7 – 51.5 |
| `ScaleUpRamp/connect=5ms` | dials | 9 | 9 – 9 |
| `ScaleUpRamp/connect=5ms` | B/op | 96 KiB | 95.4 KiB – 96.6 KiB |
| `ScaleUpRamp/connect=5ms` | allocs/op | 1,367 | 1,366 – 1,371 |

</details>

<details><summary>All results: `transport/grpc`</summary>

| Benchmark | Metric | Median | Min – max |
|---|---|---|---|
| `PoolBrokenConnection` | err/op | 0.886 | 0.884 – 0.889 |
| `PoolBrokenConnection` | B/op | 1.86 MiB | 1.85 MiB – 1.86 MiB |
| `PoolBrokenConnection` | allocs/op | 22,744 | 22,646 – 22,778 |
| `PoolColdStart/handshake=0s/burst=1` | burst-ms | 0.218 | 0.214 – 0.23 |
| `PoolColdStart/handshake=0s/burst=1` | err/op | 0 | 0 – 0 |
| `PoolColdStart/handshake=0s/burst=1` | B/op | 202 KiB | 202 KiB – 203 KiB |
| `PoolColdStart/handshake=0s/burst=1` | allocs/op | 1,091 | 1,091 – 1,091 |
| `PoolColdStart/handshake=0s/burst=64` | burst-ms | 1.54 | 1.49 – 1.6 |
| `PoolColdStart/handshake=0s/burst=64` | err/op | 0 | 0 – 0 |
| `PoolColdStart/handshake=0s/burst=64` | B/op | 1.21 MiB | 1.21 MiB – 1.22 MiB |
| `PoolColdStart/handshake=0s/burst=64` | allocs/op | 15,796 | 15,795 – 15,797 |
| `PoolColdStart/handshake=20ms/burst=1` | burst-ms | 20.4 | 20.4 – 20.5 |
| `PoolColdStart/handshake=20ms/burst=1` | err/op | 0 | 0 – 0 |
| `PoolColdStart/handshake=20ms/burst=1` | B/op | 203 KiB | 202 KiB – 205 KiB |
| `PoolColdStart/handshake=20ms/burst=1` | allocs/op | 1,089 | 1,089 – 1,091 |
| `PoolColdStart/handshake=20ms/burst=64` | burst-ms | 21.5 | 21.3 – 21.7 |
| `PoolColdStart/handshake=20ms/burst=64` | err/op | 0 | 0 – 0 |
| `PoolColdStart/handshake=20ms/burst=64` | B/op | 1.21 MiB | 1.19 MiB – 1.22 MiB |
| `PoolColdStart/handshake=20ms/burst=64` | allocs/op | 15,794 | 15,788 – 15,798 |
| `PoolRamp/handshake=0s` | ramp-ms | 26 | 24.4 – 28.1 |
| `PoolRamp/handshake=0s` | dials | 8 | 8 – 8 |
| `PoolRamp/handshake=0s` | B/op | 26.4 MiB | 25.2 MiB – 27.5 MiB |
| `PoolRamp/handshake=0s` | allocs/op | 390,803 | 373,528 – 408,853 |
| `PoolRamp/handshake=20ms` | ramp-ms | 59 | 58.4 – 61.1 |
| `PoolRamp/handshake=20ms` | dials | 8 | 8 – 8 |
| `PoolRamp/handshake=20ms` | B/op | 41.7 MiB | 40.9 MiB – 42.7 MiB |
| `PoolRamp/handshake=20ms` | allocs/op | 634,222 | 623,363 – 649,626 |
| `PoolSpike/handshake=0s` | spike-ms | 136 | 132 – 143 |
| `PoolSpike/handshake=0s` | err/op | 0 | 0 – 0 |
| `PoolSpike/handshake=0s` | conns | 6 | 6 – 6 |
| `PoolSpike/handshake=0s` | extra-dials | 5 | 5 – 5 |
| `PoolSpike/handshake=0s` | B/op | 31.2 MiB | 31.1 MiB – 31.2 MiB |
| `PoolSpike/handshake=0s` | allocs/op | 478,249 | 477,853 – 478,703 |
| `PoolSpike/handshake=20ms` | spike-ms | 151 | 150 – 153 |
| `PoolSpike/handshake=20ms` | err/op | 0 | 0 – 0 |
| `PoolSpike/handshake=20ms` | conns | 6 | 6 – 6 |
| `PoolSpike/handshake=20ms` | extra-dials | 5 | 5 – 5 |
| `PoolSpike/handshake=20ms` | B/op | 31.3 MiB | 31.1 MiB – 31.5 MiB |
| `PoolSpike/handshake=20ms` | allocs/op | 477,796 | 477,213 – 478,315 |
| `PoolSpikeRefusedDials` | spike-ms | 64.7 | 59.6 – 69.9 |
| `PoolSpikeRefusedDials` | err/op | 0.876 | 0.862 – 0.889 |
| `PoolSpikeRefusedDials` | conns | 2.67 | 2.6 – 2.79 |
| `PoolSpikeRefusedDials` | extra-dials | 1.67 | 1.6 – 1.79 |
| `PoolSpikeRefusedDials` | B/op | 13 MiB | 12.8 MiB – 13.3 MiB |
| `PoolSpikeRefusedDials` | allocs/op | 206,408 | 202,601 – 210,624 |
| `PoolSteadyState/callers=1` | err/op | 0 | 0 – 0 |
| `PoolSteadyState/callers=1` | conns | 1 | 1 – 1 |
| `PoolSteadyState/callers=1` | B/op | 15.1 KiB | 15.1 KiB – 15.2 KiB |
| `PoolSteadyState/callers=1` | allocs/op | 250 | 250 – 250 |
| `PoolSteadyState/callers=256` | err/op | 0 | 0 – 0 |
| `PoolSteadyState/callers=256` | conns | 4 | 4 – 4 |
| `PoolSteadyState/callers=256` | B/op | 15.1 KiB | 15.1 KiB – 15.1 KiB |
| `PoolSteadyState/callers=256` | allocs/op | 230 | 230 – 230 |
| `PoolSteadyState/callers=32` | err/op | 0 | 0 – 0 |
| `PoolSteadyState/callers=32` | conns | 1 | 1 – 1 |
| `PoolSteadyState/callers=32` | B/op | 15.5 KiB | 15.4 KiB – 15.7 KiB |
| `PoolSteadyState/callers=32` | allocs/op | 231 | 231 – 231 |

</details>

<details><summary>All results: `transport/http`</summary>

| Benchmark | Metric | Median | Min – max |
|---|---|---|---|
| `H2PoolColdStart/connect=20ms/burst=64` | burst-ms | 21.7 | 21.4 – 21.9 |
| `H2PoolColdStart/connect=20ms/burst=64` | err/op | 0 | 0 – 0 |
| `H2PoolColdStart/connect=20ms/burst=64` | B/op | 763 KiB | 745 KiB – 766 KiB |
| `H2PoolColdStart/connect=20ms/burst=64` | allocs/op | 8,538 | 8,282 – 8,556 |
| `H2PoolColdStart/handshake=20ms/burst=64` | burst-ms | 20.9 | 20.8 – 21 |
| `H2PoolColdStart/handshake=20ms/burst=64` | err/op | 0 | 0 – 0 |
| `H2PoolColdStart/handshake=20ms/burst=64` | B/op | 774 KiB | 772 KiB – 779 KiB |
| `H2PoolColdStart/handshake=20ms/burst=64` | allocs/op | 8,306 | 8,298 – 8,554 |
| `H2PoolColdStart/instant/burst=64` | burst-ms | 1.22 | 1.12 – 1.39 |
| `H2PoolColdStart/instant/burst=64` | err/op | 0 | 0 – 0 |
| `H2PoolColdStart/instant/burst=64` | B/op | 742 KiB | 739 KiB – 778 KiB |
| `H2PoolColdStart/instant/burst=64` | allocs/op | 8,268 | 8,263 – 8,298 |
| `H2PoolColdStartDeadline` | overshoot-ms | 70.9 | 70.8 – 71.1 |
| `H2PoolColdStartDeadline` | err/op | 1 | 1 – 1 |
| `H2PoolColdStartDeadline` | B/op | 338 KiB | 335 KiB – 340 KiB |
| `H2PoolColdStartDeadline` | allocs/op | 4,088 | 4,080 – 4,091 |
| `H2PoolGracefulGoAway` | inflight-failed | 16 | 16 – 16 |
| `H2PoolGracefulGoAway` | B/op | 301 KiB | 292 KiB – 308 KiB |
| `H2PoolGracefulGoAway` | allocs/op | 2,182 | 2,114 – 2,270 |
| `H2PoolHalfOpen` | recover-ms | 6,020 | 6,016 – 6,022 |
| `H2PoolHalfOpen` | B/op | 412 KiB | 380 KiB – 426 KiB |
| `H2PoolHalfOpen` | allocs/op | 4,616 | 4,514 – 4,831 |
| `H2PoolHungListener` | spike-ms | 653 | 643 – 685 |
| `H2PoolHungListener` | err/op | 0.338 | 0.331 – 0.344 |
| `H2PoolHungListener` | conns | 6 | 6 – 6 |
| `H2PoolHungListener` | extra-dials | 5 | 5 – 5 |
| `H2PoolHungListener` | B/op | 19.1 MiB | 18.6 MiB – 20.1 MiB |
| `H2PoolHungListener` | allocs/op | 215,512 | 214,797 – 216,664 |
| `H2PoolRamp/connect=0s` | ramp-ms | 15.1 | 14.3 – 16.4 |
| `H2PoolRamp/connect=0s` | dials | 8 | 8 – 8 |
| `H2PoolRamp/connect=0s` | B/op | 15.9 MiB | 15.6 MiB – 16.4 MiB |
| `H2PoolRamp/connect=0s` | allocs/op | 179,182 | 175,729 – 186,887 |
| `H2PoolRamp/connect=20ms` | ramp-ms | 175 | 174 – 176 |
| `H2PoolRamp/connect=20ms` | dials | 8 | 8 – 8 |
| `H2PoolRamp/connect=20ms` | B/op | 140 MiB | 136 MiB – 141 MiB |
| `H2PoolRamp/connect=20ms` | allocs/op | 1,612,609 | 1,557,656 – 1,630,873 |
| `H2PoolServerStreamLimit` | spike-ms | 1,125 | 1,124 – 1,126 |
| `H2PoolServerStreamLimit` | err/op | 0 | 0 – 0 |
| `H2PoolServerStreamLimit` | conns | 4 | 4 – 4 |
| `H2PoolServerStreamLimit` | extra-dials | 3 | 3 – 3 |
| `H2PoolServerStreamLimit` | B/op | 23.7 MiB | 23.2 MiB – 24.6 MiB |
| `H2PoolServerStreamLimit` | allocs/op | 260,956 | 260,274 – 266,172 |
| `H2PoolSpike/connect=20ms` | spike-ms | 148 | 148 – 150 |
| `H2PoolSpike/connect=20ms` | err/op | 0 | 0 – 0 |
| `H2PoolSpike/connect=20ms` | conns | 6 | 6 – 6 |
| `H2PoolSpike/connect=20ms` | extra-dials | 5 | 5 – 5 |
| `H2PoolSpike/connect=20ms` | B/op | 23 MiB | 22.9 MiB – 23.1 MiB |
| `H2PoolSpike/connect=20ms` | allocs/op | 256,392 | 256,233 – 256,527 |
| `H2PoolSpike/handshake=20ms` | spike-ms | 131 | 126 – 1,105 |
| `H2PoolSpike/handshake=20ms` | err/op | 0 | 0 – 0 |
| `H2PoolSpike/handshake=20ms` | conns | 6 | 6 – 6 |
| `H2PoolSpike/handshake=20ms` | extra-dials | 5 | 5 – 5 |
| `H2PoolSpike/handshake=20ms` | B/op | 23.1 MiB | 22.9 MiB – 24.3 MiB |
| `H2PoolSpike/handshake=20ms` | allocs/op | 256,688 | 256,490 – 259,133 |
| `H2PoolSpike/instant` | spike-ms | 130 | 128 – 131 |
| `H2PoolSpike/instant` | err/op | 0 | 0 – 0 |
| `H2PoolSpike/instant` | conns | 6 | 6 – 6 |
| `H2PoolSpike/instant` | extra-dials | 5 | 5 – 5 |
| `H2PoolSpike/instant` | B/op | 23.3 MiB | 23 MiB – 23.4 MiB |
| `H2PoolSpike/instant` | allocs/op | 256,284 | 255,930 – 256,665 |
| `H2PoolSpikeRefusedDials` | spike-ms | 414 | 411 – 415 |
| `H2PoolSpikeRefusedDials` | err/op | 0 | 0 – 0 |
| `H2PoolSpikeRefusedDials` | conns | 1 | 1 – 1 |
| `H2PoolSpikeRefusedDials` | extra-dials | 679 | 655 – 745 |
| `H2PoolSpikeRefusedDials` | B/op | 22.9 MiB | 22.5 MiB – 23.6 MiB |
| `H2PoolSpikeRefusedDials` | allocs/op | 257,126 | 256,396 – 258,042 |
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

- **Ramp (PR 2).** `ScaleUpRamp` takes 217 ms to reach 9 connections when connecting takes 25 ms (one connect time per connection, 9 dials). With real servers, `PoolRamp` (gRPC) takes 26 ms and 59 ms (0 and 20 ms handshake) and `H2PoolRamp` 15 ms and 175 ms (0 and 20 ms connect time), with 8 dials each.
- **Dial storms (PR 2).** `ScaleUpFailingDials`: 77 dial attempts in 400 ms while every dial fails. `H2PoolSpikeRefusedDials`: 679 extra dials during a spike of about 410 ms against a destination that refuses every new connection. `PoolSpikeRefusedDials` (gRPC): 88% of the calls fail at once, on connections that never connected (`err/op` 0.876).
- **A broken gRPC connection (PR 3).** `PoolBrokenConnection`: 89% of the calls fail (`err/op` 0.886), because the connection that cannot connect has no requests in flight and so looks the least loaded.
- **The first HTTP/2 dial (PR 4).** `H2PoolColdStartDeadline`: the slowest call returns 71 ms after its deadline.
- **GOAWAY and connections that stop answering (PR 5).** `H2PoolGracefulGoAway`: 16 requests in flight at the GOAWAY fail. `H2PoolHalfOpen`: the pool does not recover within the benchmark's 6 s window (60 timeouts). `H2PoolHungListener`: 34% of the calls fail (`err/op` 0.338) while new connections reach a server that never answers.
- **Steady states that must not move.** At 256 callers the pool settles at 4 connections (`PoolSteadyState`, `H2PoolSteadyState`), and a spike of 400 callers leaves 6 (`PoolSpike`, `H2PoolSpike`).

## Test Plan

- Every package builds (`internal/cover` excepted: it does not compile with the Go 1.26 toolchain used here, on `main` as well, because of its pinned `golang.org/x/tools`), `go vet ./transport/...` is clean (its `stdversion` check confirms nothing newer than Go 1.23 is used), and the three packages pass `gofmt -s`, `goimports`, `golint`, `staticcheck` and `errcheck -ignoretests` with the filters `make lint` uses.
- The benchmarks were run on this PR's code with and without `POOL_SCENARIOS`; every scenario completes, reports its metrics and exits cleanly. The packages' `TestMain` leak checks (goleak) run after the benchmarks, so a scenario that leaked a goroutine or a connection would fail the run.
- The same files were run on every later commit of this stack, unchanged, to produce the before/after tables in the later PRs.
- What CI's `benchcompare` sees: the benchmark set it runs for a PR touching these packages (`-bench=. -count=6 -benchtime=1s`, scenarios skipped), replayed on 4-CPU slices of a shared machine for `main` and this PR. The slices are not equally fast: the same code on the fastest and the slowest of them differs by 7% for the median benchmark and by 25% for the largest (of 83 benchmarks). So the replay is run as six repetitions of `-count=1` with the trees rotated over six slices, every tree meeting every slice once, and the six runs of a tree are put together as one `-count=6` run:

**CI regression rule: no row flagged.** (289 rows compared, 15 changed significantly)

<details><summary>CI benchmark replay, main vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | sec/op | 34.36µ | 32.87µ | -4.33% (p=0.015 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | B/s | 28.42Mi | 29.71Mi | +4.51% (p=0.015 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | B/op | 8.007Ki | 7.590Ki | -5.21% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | allocs/op | 96.00 | 90.00 | -6.25% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=true` | sec/op | 33.18µ | 30.71µ | -7.43% (p=0.009 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=true` | B/s | 29.44Mi | 31.80Mi | +8.02% (p=0.009 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=true` | B/op | 7.768Ki | 7.581Ki | -2.41% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=true` | allocs/op | 93.00 | 90.00 | -3.23% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/op | 7.592Ki | 7.598Ki | +0.08% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=true` | B/op | 7.602Ki | 7.599Ki | -0.04% (p=0.013 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | sec/op | 44.56µ | 45.37µ | +1.82% (p=0.015 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | B/s | 701.3Mi | 688.8Mi | -1.79% (p=0.015 n=6) |
| `HandlerCreateSpan/noop` | sec/op | 27.68n | 26.52n | -4.21% (p=0.041 n=6) |
| `RequestGetBody/sad_path:_one_Body_read,_one_GetBody_calls,_valid_Request.Body` | sec/op | 173.4n | 183.3n | +5.74% (p=0.026 n=6) |
| `RequestGetBody/saddest_path:_one_Body_read,_multiple_GetBody_calls,_valid_Request.Body` | sec/op | 529.9n | 558.6n | +5.42% (p=0.041 n=6) |

</details>

This PR's production code is `main`'s, so this comparison is the replay's noise floor: of its 289 rows, 15 differ at p ≤ 0.05 (about what 289 comparisons give by chance), none by more than 8.0%, and the CI rule flags nothing. The replays in the later PRs are the same experiment, so they can be read against this floor.

## Risk

[x]Low
[ ]Medium
[ ]High

### Reason:
Test-only change: three new `_test.go` files, no production code, no public API. The only cost is CI time: the default benchmark invocation now also runs the per-request and steady-state benchmarks (the scenarios stay skipped), which adds about 2¼ minutes (on the 4-CPU slice used here, a run goes from 12½ to 14¾ minutes) to the benchcompare phase for these packages.

RELEASE NOTES:
N/a
