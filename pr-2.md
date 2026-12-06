## Description

The pool picks the connection with the fewest requests in flight. A gRPC connection that is reconnecting, or cannot reconnect, has none in flight, since calls on it fail at once, so it looks the least loaded and attracts a share of every request that no healthy connection gets.

### What changes

- A connection has a **ready flag** (`Wrapper.IsReady` / `SetReady`), true when it joins the pool and kept current by its transport. gRPC sets it from the channel's connectivity state, both when the connection joins, through the new `Pool.ReadyNow` hook, and as the state changes (`monitorConnWrapper`). The flag is recorded before the connection becomes visible to `PickConn`.
- `PickConn` takes the least loaded **ready** connection, and falls back to the least loaded of all active ones only when none is ready, so a pool whose destination is unreachable behaves exactly as before: calls fail fast and succeed again once connections come back.
- The scaler counts only ready connections as capacity. `MaybeScaleDown` works out what the remaining connections can absorb from the ready ones, and keeps at least the floor's worth of them, so it no longer drains the only working connection because a broken one looks like spare capacity. `connsNeeded` likewise, so a load that the ready connections cannot carry asks for replacements for the ones that cannot serve.
- `PickConn` now reads each connection's stream count once per call. The old loop re-read the count of the current best on every iteration, which is a second atomic load on a counter other goroutines are writing; this is why `PickConn` gets cheaper with 4 or more connections in the benchmarks below.
- A pool of **one connection**, which is the common case, is answered without reading its stream count or its readiness at all, as before this PR.
- The minimum-connections fill is unchanged: it counts every active connection toward `MinConnections`, ready or not. A connection that is reconnecting is the transport's to repair; if the load needs capacity that the ready connections cannot give, the load-driven scale-up asks for replacements (`connsNeeded`, above).

Transports that never mark a connection not ready, which includes HTTP/2 until part 4, are unaffected: for them every connection is ready, and `PickConn` returns what it returned before.

### Stack

This is part 2 of 4. Review only the last commit (`6646f6c7`); the earlier one is part 1.

| # | PR | Branch | Change |
|---|---|---|---|
| 1 | #2624 | `saurabhnegi/pool-2-scale-up` (`20589ffd`) | Scale up in parallel; back off from failed dials |
| **2** | **#2625** | `saurabhnegi/pool-3-grpc-ready` (`6646f6c7`) | **gRPC: send requests to connections that are ready** |
| 3 | #2626 | `saurabhnegi/pool-4-h2-first-dial` (`9166cac5`) | HTTP/2: share the first dial; honor request deadlines while it runs |
| 4 | #2627 | `saurabhnegi/pool-5-h2-conn-lifecycle` (`5668491b`) | HTTP/2: let a closing connection finish its requests; probe a silent one |

### Behavior changes

- gRPC: requests are no longer routed to a connection that is connecting, reconnecting or failed while a ready one exists, from the moment the pool has seen the connection's state change (a call that picks a connection in the instant before that can still fail on it: see the benchmark notes below). Scale-down and scale-up size the pool from the ready connections.
- With no ready connection, nothing changes (the fallback).

Existing tests: `TestConnectionPoolScaleDown` (gRPC integration test) now waits for the connections it adds to be ready before it checks the scale-down decision, because scale-down counts ready connections; the gRPC test helper that mirrors `newPeer` also sets `ReadyNow`. No assertion changed.

### Benchmarks

Before = part 1, after = this PR; same harness (see part 1; it is not part of this series), same machine, 10 runs each, medians; `benchstat` prints the change only where the difference is significant (p ≤ 0.05) and `~` where it is not. `PoolBrokenConnection` is the scenario this PR is for: one of several gRPC connections breaks and cannot reconnect.

**gRPC, one of several connections breaks**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolBrokenConnection` | err/op | 887.2m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolBrokenConnection` | sec/op | 3.636m | 6.101m | +67.80% (p=0.000 n=10) |
| `PoolBrokenConnection` | B/op | 1.860Mi | 3.595Mi | +93.32% (p=0.000 n=10) |
| `PoolBrokenConnection` | allocs/op | 22.70k | 49.89k | +119.76% (p=0.000 n=10) |

**Per-request cost, fake connections (interleaved rounds on the whole machine, before = part 1)**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PickConn/conns=1` | sec/op | 64.03n | 63.32n | ~ (p=0.818 n=6) |
| `PickConn/conns=16` | sec/op | 140.60n | 93.84n | -33.25% (p=0.002 n=6) |
| `PickConn/conns=4` | sec/op | 121.8n | 101.6n | -16.54% (p=0.002 n=6) |
| `PickConn/conns=50` | sec/op | 129.55n | 85.05n | -34.35% (p=0.002 n=6) |
| `TryScaleUpIdle/conns=16` | sec/op | 187.1n | 139.6n | -25.39% (p=0.002 n=6) |
| `TryScaleUpIdle/conns=4` | sec/op | 162.8n | 135.8n | -16.56% (p=0.002 n=6) |
| `TryScaleUpIdle/conns=50` | sec/op | 196.5n | 115.0n | -41.48% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=1` | sec/op | 189.3n | 191.5n | ~ (p=0.485 n=6) |
| `TryScaleUpSaturated/conns=16` | sec/op | 195.8n | 161.3n | -17.57% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=4` | sec/op | 170.1n | 167.6n | ~ (p=0.589 n=6) |
| `TryScaleUpSaturated/conns=50` | sec/op | 203.8n | 144.8n | -28.97% (p=0.002 n=6) |

What the tables show:

- **`PoolBrokenConnection`: calls stop failing** (`err/op` 0.886 → 0 in the median of ten runs; the worst of the ten runs of this PR has 5 failed calls in 100,000). `sec/op`, `B/op` and `allocs/op` rise (+68%, +93%, +120%) for the same reason: an iteration used to fail 89% of its calls at once, which costs almost nothing, and now serves nearly all of them, which costs a call each.
  - **The few that still fail** are calls that pick the broken connection in the moment between the connection failing and the pool noticing: a watcher goroutine follows each channel's state and clears the connection's ready flag when it wakes up, so for a moment the flag still says ready. The benchmark starts its calls as soon as the channel's state shows the failure, which is inside that moment (it can only look at the channel, since it has to build against `main`). In a separate run of the same scenario with 120,000 calls per run (a scratch test, not in this PR), 5, 15 and 19 calls failed per run on this commit when the test waited on the channel's state as the benchmark does (all `connection refused`), and none of 360,000 when it waited on the pool's own flag instead.
- **Picking is cheaper with several connections** (second table): `PickConn` is 17% faster with 4 connections, 33% with 16 and 34% with 50 (one load of each connection's count instead of two per comparison), and `TryScaleUpIdle` and `TryScaleUpSaturated`, which call it, follow.
- **Nothing else in the scenarios moves** in the interleaved runs (8 rounds of every tree for the cold-start, ramp and spike rows, 6 for the steady-state rows): no gRPC or HTTP/2 scenario row differs from part 1 by more than 2% (the two that are significant are `PoolColdStart/handshake=20ms/burst=64`, −0.3%, and `H2PoolSteadyState/callers=256`, −1.6%). The sequential runs read a few of these rows up to 7.5% off `main`, in both directions (`PoolSteadyState/callers=256` +2.7%, `PoolColdStart/handshake=0s/burst=1` −5.1%, `H2PoolColdStart/instant/burst=64` −7.5%). The same code run twice in sequence moves such rows by up to 5% (`H2PoolSteadyState/callers=1`: −4.7% between two runs of `main`), and the interleaved runs do not reproduce any of it, so I read it as the same noise.

<details><summary>Changed rows, before = `main`: `transport/internal/connpool` (13 changed, 6 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ScaleUpFailingDials` | dial-attempts | 77.000 | 1.000 | -98.70% (p=0.000 n=10) |
| `ScaleUpFailingDials` | B/op | 61.70Ki | 30.61Ki | -50.39% (p=0.000 n=10) |
| `ScaleUpFailingDials` | allocs/op | 897.0 | 438.0 | -51.17% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | sec/op | 10.899m | 8.950m | -17.88% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | ramp-ms | 5.593 | 3.889 | -30.47% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | allocs/op | 1.345k | 1.351k | +0.41% (p=0.002 n=10) |
| `ScaleUpRamp/connect=25ms` | sec/op | 219.78m | 55.82m | -74.60% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | ramp-ms | 217.20 | 53.89 | -75.19% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | B/op | 95.47Ki | 94.63Ki | -0.88% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | sec/op | 54.01m | 17.58m | -67.46% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | ramp-ms | 49.22 | 12.65 | -74.30% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | B/op | 96.02Ki | 94.69Ki | -1.39% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | allocs/op | 1.367k | 1.365k | -0.11% (p=0.006 n=10) |

</details>

<details><summary>Changed rows, before = `main`: `transport/grpc` (29 changed, 41 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolBrokenConnection` | sec/op | 3.708m | 6.101m | +64.55% (p=0.000 n=10) |
| `PoolBrokenConnection` | err/op | 885.7m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolBrokenConnection` | B/op | 1.855Mi | 3.595Mi | +93.75% (p=0.000 n=10) |
| `PoolBrokenConnection` | allocs/op | 22.74k | 49.89k | +119.38% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | sec/op | 327.0µ | 310.2µ | -5.14% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | burst-ms | 218.1m | 205.9m | -5.57% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=64` | B/op | 1.214Mi | 1.217Mi | +0.23% (p=0.009 n=10) |
| `PoolRamp/handshake=0s` | sec/op | 33.11m | 39.31m | +18.75% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | ramp-ms | 26.00 | 16.73 | -35.67% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | B/op | 26.38Mi | 15.61Mi | -40.81% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | allocs/op | 390.8k | 224.8k | -42.47% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | ramp-ms | 59.02 | 50.77 | -13.99% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | B/op | 41.70Mi | 27.16Mi | -34.87% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | allocs/op | 634.2k | 410.5k | -35.28% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | sec/op | 136.9m | 145.0m | +5.86% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | spike-ms | 136.3 | 144.1 | +5.72% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | B/op | 31.16Mi | 31.36Mi | +0.64% (p=0.005 n=10) |
| `PoolSpike/handshake=0s` | allocs/op | 478.2k | 480.3k | +0.44% (p=0.000 n=10) |
| `PoolSpike/handshake=20ms` | allocs/op | 477.8k | 480.1k | +0.49% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | sec/op | 65.29m | 425.07m | +551.05% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | conns | 2.667 | 1.000 | -62.50% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | err/op | 875.8m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | extra-dials | 1.667 | 1.000 | -40.01% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | spike-ms | 64.74 | 424.35 | +555.47% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | B/op | 13.00Mi | 29.68Mi | +128.38% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | allocs/op | 206.4k | 471.7k | +128.55% (p=0.000 n=10) |
| `PoolSteadyState/callers=1` | sec/op | 41.98µ | 40.29µ | -4.02% (p=0.002 n=10) |
| `PoolSteadyState/callers=256` | sec/op | 7.932µ | 8.147µ | +2.72% (p=0.011 n=10) |
| `PoolSteadyState/callers=256` | B/op | 15.08Ki | 15.13Ki | +0.30% (p=0.000 n=10) |

</details>

<details><summary>Changed rows, before = `main`: `transport/http` scenarios (27 changed, 69 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/connect=20ms/burst=64` | allocs/op | 8.539k | 8.565k | +0.31% (p=0.034 n=10) |
| `H2PoolColdStart/handshake=20ms/burst=64` | sec/op | 20.94m | 20.85m | -0.44% (p=0.001 n=10) |
| `H2PoolColdStart/handshake=20ms/burst=64` | burst-ms | 20.88 | 20.80 | -0.43% (p=0.001 n=10) |
| `H2PoolColdStart/handshake=20ms/burst=64` | B/op | 774.1Ki | 770.7Ki | -0.44% (p=0.007 n=10) |
| `H2PoolColdStart/instant/burst=64` | sec/op | 1.255m | 1.162m | -7.45% (p=0.009 n=10) |
| `H2PoolColdStart/instant/burst=64` | burst-ms | 1.218 | 1.127 | -7.47% (p=0.009 n=10) |
| `H2PoolColdStartDeadline` | sec/op | 101.1m | 101.0m | -0.14% (p=0.023 n=10) |
| `H2PoolColdStartDeadline` | overshoot-ms | 70.93 | 70.81 | -0.18% (p=0.016 n=10) |
| `H2PoolHalfOpen` | sec/op | 6.020 | 6.018 | -0.03% (p=0.029 n=10) |
| `H2PoolHalfOpen` | recover-ms | 6.019k | 6.018k | -0.02% (p=0.023 n=10) |
| `H2PoolHalfOpen` | B/op | 412.2Ki | 399.8Ki | -3.00% (p=0.005 n=10) |
| `H2PoolRamp/connect=0s` | sec/op | 21.74m | 18.82m | -13.46% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | ramp-ms | 15.060 | 8.444 | -43.93% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | B/op | 15.90Mi | 11.28Mi | -29.07% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | allocs/op | 179.2k | 127.2k | -29.00% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | sec/op | 180.38m | 59.10m | -67.24% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 174.60 | 46.27 | -73.50% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | B/op | 139.71Mi | 20.81Mi | -85.11% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | allocs/op | 1612.6k | 237.5k | -85.28% (p=0.000 n=10) |
| `H2PoolServerStreamLimit` | allocs/op | 261.0k | 262.5k | +0.59% (p=0.009 n=10) |
| `H2PoolSpike/connect=20ms` | sec/op | 148.7m | 147.6m | -0.79% (p=0.000 n=10) |
| `H2PoolSpike/connect=20ms` | spike-ms | 148.4 | 147.1 | -0.81% (p=0.000 n=10) |
| `H2PoolSpike/handshake=20ms` | B/op | 23.07Mi | 22.98Mi | -0.39% (p=0.035 n=10) |
| `H2PoolSpike/handshake=20ms` | allocs/op | 256.7k | 256.5k | -0.06% (p=0.009 n=10) |
| `H2PoolSpikeRefusedDials` | extra-dials | 679.300 | 2.000 | -99.71% (p=0.000 n=10) |
| `H2PoolSpikeRefusedDials` | allocs/op | 257.1k | 254.2k | -1.14% (p=0.000 n=10) |
| `H2PoolSteadyState/callers=256` | sec/op | 9.615µ | 9.115µ | -5.21% (p=0.001 n=10) |

</details>

<details><summary>Interleaved runs, rows that changed, before = part 1: `transport/internal/connpool` (8 changed, 25 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PickConn/conns=16` | sec/op | 140.60n | 93.84n | -33.25% (p=0.002 n=6) |
| `PickConn/conns=4` | sec/op | 121.8n | 101.6n | -16.54% (p=0.002 n=6) |
| `PickConn/conns=50` | sec/op | 129.55n | 85.05n | -34.35% (p=0.002 n=6) |
| `TryScaleUpIdle/conns=16` | sec/op | 187.1n | 139.6n | -25.39% (p=0.002 n=6) |
| `TryScaleUpIdle/conns=4` | sec/op | 162.8n | 135.8n | -16.56% (p=0.002 n=6) |
| `TryScaleUpIdle/conns=50` | sec/op | 196.5n | 115.0n | -41.48% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=16` | sec/op | 195.8n | 161.3n | -17.57% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=50` | sec/op | 203.8n | 144.8n | -28.97% (p=0.002 n=6) |

</details>

<details><summary>Interleaved runs, rows that changed, before = part 1: `transport/grpc` (1 changed, 14 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolSteadyState/callers=1` | B/op | 15.19Ki | 15.17Ki | -0.15% (p=0.035 n=6) |

</details>

<details><summary>Interleaved runs, rows that changed, before = part 1: `transport/http` scenarios (2 changed, 13 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolSteadyState/callers=256` | sec/op | 10.38µ | 10.22µ | -1.58% (p=0.026 n=6) |
| `H2PoolSteadyState/callers=256` | B/op | 11.83Ki | 11.81Ki | -0.16% (p=0.004 n=6) |

</details>

<details><summary>Interleaved runs, rows that changed, before = part 1: `transport/http` existing benchmarks (2 changed, 98 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2ConnectionContention/conns=2` | sec/op | 1.551µ | 1.585µ | +2.19% (p=0.043 n=6) |
| `H2ConnectionContention/conns=4` | mutex-wait-sec/op | 80.88µ | 72.52µ | -10.35% (p=0.041 n=6) |

</details>

<details><summary>Interleaved scenario runs (8 rounds), rows that changed, before = part 1: `transport/grpc` (2 changed, 42 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolColdStart/handshake=20ms/burst=64` | sec/op | 22.10m | 22.02m | -0.33% (p=0.003 n=8) |
| `PoolColdStart/handshake=20ms/burst=64` | burst-ms | 21.79 | 21.75 | -0.18% (p=0.034 n=8) |

</details>

<details><summary>Interleaved scenario runs (8 rounds), rows that changed, before = part 1: `transport/http` scenarios (2 changed, 44 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolSpike/handshake=20ms` | B/op | 22.44Mi | 22.38Mi | -0.27% (p=0.050 n=8) |
| `H2PoolSpike/instant` | allocs/op | 255.2k | 255.1k | -0.03% (p=0.026 n=8) |

</details>

Every row of the table is faster than in part 1 or unchanged. Of the existing benchmarks, one row reads slower than in part 1: `H2ConnectionContention/conns=2` (+2.2%, p=0.04), which is 2.8% faster than on `main`.

CI's `benchcompare` rule (a row at least 50% worse at p ≤ 0.01) applied to the scenario runs above (CI does not run them: the harness is not part of this series): `transport/grpc`:
```
sec/op: PoolSpikeRefusedDials +551.05% (p=0.000)
sec/op: PoolBrokenConnection +64.55% (p=0.000)
B/op: PoolSpikeRefusedDials +128.38% (p=0.000)
B/op: PoolBrokenConnection +93.75% (p=0.000)
allocs/op: PoolSpikeRefusedDials +128.55% (p=0.000)
allocs/op: PoolBrokenConnection +119.38% (p=0.000)
spike-ms: PoolSpikeRefusedDials +555.47% (p=0.000)
```

## Test Plan

Added in this PR:

- `transport/internal/connpool/ready_test.go`
  - The flag: `TestWrapper_Ready`, `TestWrapper_ReadyIsIndependentOfLifecycleState`, `TestWrapper_ReadyConcurrentUse`.
  - Picking: prefers ready connections; follows readiness as it changes; always finds a connection while one is active, including while connections come and go and change readiness concurrently; with nothing ready it behaves as before (`TestPool_NothingReadyBehavesAsBefore`); a pool of one connection returns it if it is active and nothing otherwise (`TestPool_PickConnWithOneConnection`).
  - Scaling: `connsNeeded` counts only ready connections; scale-down ignores connections that are not ready, and its log line says how many it left out (`TestScaler_MaybeScaleDownLogsHowManyConnectionsAreNotReady`); scale-up sees the overload of the ready connections only, and sizes against ready capacity.
  - `ReadyNow`: sets the initial readiness; is asked about the connection dialed; overrides a `Ready` hook that has passed; is not asked about connections that do not join; readiness is recorded before the connection is visible.
- `transport/grpc/peer_pick_test.go`, with real gRPC connections: `TestConnIsReady`, `TestNewPeerRecordsReadinessWhenConnectionsJoin`, `TestPoolRecordsAReadyConnectionAsReadyWhenItJoins` (a connection that `AddReadyConn` waited for is ready when it joins), `TestMonitorConnWrapperMarksUnconnectedConnNotReady`, `TestMonitorConnWrapperTracksConnectionReadiness`, `TestRequestsAvoidBrokenConnection` (one of several connections breaks and cannot reconnect) and `TestRequestsFailFastAndRecoverWhenNoConnectionIsReady` (the fallback: calls fail quickly rather than hang, and succeed again when the connections come back). The file also holds the helpers they use: `loopbackDialer` (a dialer that can refuse dials and close the connections it made, as a network failure would), `newLoopbackClient` and `runCallers`.

How they were checked:

- On this commit on its own: every package builds (`internal/cover` excepted: it does not compile with the Go 1.26 toolchain used here, on `main` as well, because of its pinned `golang.org/x/tools`), `go vet ./transport/...` is clean (its `stdversion` check confirms nothing newer than Go 1.23 is used), and `go test ./transport/internal/connpool/... ./transport/grpc/... ./transport/http/...` passes. On the head of the stack, `go test ./transport/...` and a `-race` run of the three packages pass.
- The new tests were run 20 times under `-race` on 64 CPUs, and 10 times on two CPUs only (so goroutines wait for each other): all 25 tests passed 20 times in a row (grpc 7, connpool 18).
- Mutation check: with every connection treated as ready, 17 of the 25 tests added here fail (`TestConnsNeeded_CountsOnlyReadyConnectionsAsCapacity`, `TestMonitorConnWrapperMarksUnconnectedConnNotReady`, `TestMonitorConnWrapperTracksConnectionReadiness`, `TestNewPeerRecordsReadinessWhenConnectionsJoin`, `TestPool_PickConnFollowsReadiness`, `TestPool_PickConnPrefersReadyConnections`, `TestPool_ReadinessIsRecordedBeforeAConnectionIsVisible`, `TestPool_ReadyNowOverridesAReadyHookThatHasPassed`, `TestPool_ReadyNowSetsInitialReadiness`, `TestRequestsAvoidBrokenConnection`, `TestRequestsFailFastAndRecoverWhenNoConnectionIsReady`, `TestScaler_MaybeScaleDownIgnoresConnectionsThatAreNotReady`, …).
- Mutation check: with a pool of one connection returning it whether or not it is active, 1 of the 25 tests added here fail (`TestPool_PickConnWithOneConnection`).
- **Mutation sweep.** Each statement this commit adds to production code was changed mechanically, one change at a time (a comparison or boolean operator flipped, an `if` condition forced true or false, a call, an assignment, an increment or a bare `return` deleted, a returned `true` or `false` flipped; log calls left alone), and the tests of the file's package (for `connpool`, also those of the gRPC and HTTP transports) were run on each change, 8 changes at a time, each run in a network namespace of its own because some existing tests listen on fixed ports (`127.0.0.1:8888`, for one). That is 40 changes; 4 do not compile, and the tests fail on 35 of the other 36. As a control, 8 unchanged copies went through the same runs, and all of them passed. 1 survives, and it makes no difference to what the code does:
  - `internal/connpool/pool.go:417`: the condition `len(conns) == 1` forced to `false`. A fast path: the general loop returns the same connection for a pool of one.
- Lint: `gofmt -s`, `goimports`, `go vet`, `golint`, `staticcheck` and `errcheck -ignoretests` report nothing in the three packages.
- CI's benchmark run replayed on 4-CPU slices (the trees rotated over six slices, as described in part 1), `main` vs this PR (cumulative) and part 1 vs this PR (as CI will see it once part 1 has landed):

**CI regression rule: no row flagged.** (289 rows compared, 2 changed significantly)

<details><summary>CI benchmark replay, main vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ConfigResolverGet/ProviderUnchanged` | sec/op | 40.24n | 39.83n | -1.02% (p=0.002 n=6) |
| `ConfigResolverGet/ProviderUnchangedParallel` | sec/op | 6.857n | 7.290n | +6.31% (p=0.002 n=6) |

</details>

Two rows differ, both `ConfigResolverGet` (−1.0% and +6.3%, p = 0.002; the code is not touched by this series, see part 1), and none comes near the 50% of the rule.

(Noise floor: two copies of `main` put through the same replay differ at p ≤ 0.05 in 0 of the 289 rows.)

**CI regression rule: no row flagged.** (289 rows compared, 4 changed significantly)

<details><summary>CI benchmark replay, part 1 vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ConfigResolverGet/NoProvider` | sec/op | 12.00n | 12.21n | +1.79% (p=0.002 n=6) |
| `ConfigResolverGet/ProviderUnchanged` | sec/op | 39.18n | 39.83n | +1.66% (p=0.002 n=6) |
| `ConfigResolverGet/ProviderUnchangedParallel` | sec/op | 7.054n | 7.290n | +3.35% (p=0.002 n=6) |
| `H2ConnectionContention/conns=4` | mutex-wait-sec/op | 9.405µ | 8.122µ | -13.65% (p=0.026 n=6) |

</details>

Four rows differ from part 1: three `ConfigResolverGet` rows (+1.8%, +1.7% and +3.4%) and the `mutex-wait-sec/op` of `H2ConnectionContention/conns=4`, 13.7% lower (p = 0.026). That metric varies by a factor of 1.1 to 1.5 between the six runs of one tree, and the `sec/op`, `B/op` and `allocs/op` of the benchmark do not change significantly.

## Risk

[ ]Low
[x]Medium
[ ]High

### Reason:
This changes which connection a gRPC request is sent to, and what scale-down and scale-up count as capacity. It is bounded by the fallback: when no connection is ready (which is what the pool sees while its destination is unreachable) picking and scaling behave exactly as before, and for a transport that never marks a connection not ready (HTTP/2 at this point in the stack) nothing changes except that `PickConn` reads each count once, and answers a pool of one connection without reading anything. The new state is one atomic flag per connection, set by the transport that already watches the connection.

RELEASE NOTES:
gRPC: requests are no longer sent to a connection that is reconnecting or has failed while another connection is ready, and scale-down no longer counts such a connection as spare capacity.
