## Description

The pool picks the connection with the fewest requests in flight. A gRPC connection that is reconnecting, or cannot reconnect, has none in flight, since calls on it fail at once, so it looks the least loaded and attracts a share of every request that no healthy connection gets.

### What changes

- A connection has a **ready flag** (`Wrapper.IsReady` / `SetReady`), true when it joins the pool and kept current by its transport. gRPC sets it from the channel's connectivity state, both when the connection joins, through the new `Pool.ReadyNow` hook, and as the state changes (`monitorConnWrapper`). The flag is recorded before the connection becomes visible to `PickConn`.
- `PickConn` takes the least loaded **ready** connection, and falls back to the least loaded of all active ones only when none is ready, so a pool whose destination is unreachable behaves exactly as before: calls fail fast and succeed again once connections come back.
- The scaler counts only ready connections as capacity. `MaybeScaleDown` works out what the remaining connections can absorb from the ready ones, and keeps at least the floor's worth of them, so it no longer drains the only working connection because a broken one looks like spare capacity. `connsNeeded` likewise, so a load that the ready connections cannot carry asks for replacements for the ones that cannot serve.
- `PickConn` now reads each connection's stream count once per call. The old loop re-read the count of the current best on every iteration, which is a second atomic load on a counter other goroutines are writing; this is why `PickConn` gets cheaper with 4 or more connections in the benchmarks below.
- A pool of **one connection**, which is the common case, is answered without reading its stream count or its readiness at all, as before this PR.

Transports that never mark a connection not ready, which includes HTTP/2 until PR 5, are unaffected: for them every connection is ready, and `PickConn` returns what it returned before.

### Stack

This is part 3 of 5. Review only the last commit (`e776b980`); the earlier ones are PRs 1 and 2.

| # | PR | Branch | Change |
|---|---|---|---|
| 1 | _(to be opened)_ | `saurabhnegi/pool-1-benchmarks` (`7ef08549`) | Benchmarks for the pool (no production change) |
| 2 | _(to be opened)_ | `saurabhnegi/pool-2-scale-up` (`21510eff`) | Scale up in parallel; back off from failed dials |
| **3** | **_(to be opened)_** | `saurabhnegi/pool-3-grpc-ready` (`e776b980`) | **gRPC: send requests to connections that are ready** |
| 4 | _(to be opened)_ | `saurabhnegi/pool-4-h2-first-dial` (`41ac0379`) | HTTP/2: share the first dial; honor request deadlines while it runs |
| 5 | _(to be opened)_ | `saurabhnegi/pool-5-h2-conn-lifecycle` (`180405c0`) | HTTP/2: let a closing connection finish its requests; probe a silent one |

### Behavior changes

- gRPC: requests are no longer routed to a connection that is connecting, reconnecting or failed while a ready one exists. Scale-down and scale-up size the pool from the ready connections.
- With no ready connection, nothing changes (the fallback).

Existing tests: `TestConnectionPoolScaleDown` (gRPC integration test) now waits for the connections it adds to be ready before it checks the scale-down decision, because scale-down counts ready connections; the gRPC test helper that mirrors `newPeer` also sets `ReadyNow`. No assertion changed.

### Benchmarks

Before = PR 2, after = this PR; same harness, same machine, 10 runs each, medians; `benchstat` prints the change only where the difference is significant (p ≤ 0.05) and `~` where it is not. `PoolBrokenConnection` is the scenario this PR is for: one of several gRPC connections breaks and cannot reconnect.

**gRPC, one of several connections breaks**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolBrokenConnection` | err/op | 888.2m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolBrokenConnection` | sec/op | 3.832m | 6.440m | +68.05% (p=0.000 n=10) |
| `PoolBrokenConnection` | B/op | 1.857Mi | 3.598Mi | +93.76% (p=0.000 n=10) |
| `PoolBrokenConnection` | allocs/op | 22.67k | 49.91k | +120.17% (p=0.000 n=10) |

**Per-request cost, fake connections (interleaved rounds on the whole machine, before = PR 2)**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PickConn/conns=1` | sec/op | 68.80n | 67.36n | ~ (p=0.394 n=6) |
| `PickConn/conns=16` | sec/op | 142.75n | 95.35n | -33.20% (p=0.002 n=6) |
| `PickConn/conns=4` | sec/op | 119.7n | 105.8n | -11.61% (p=0.002 n=6) |
| `PickConn/conns=50` | sec/op | 134.95n | 87.28n | -35.32% (p=0.002 n=6) |
| `TryScaleUpIdle/conns=16` | sec/op | 195.9n | 141.4n | -27.80% (p=0.002 n=6) |
| `TryScaleUpIdle/conns=4` | sec/op | 164.0n | 144.0n | -12.20% (p=0.015 n=6) |
| `TryScaleUpIdle/conns=50` | sec/op | 204.4n | 116.5n | -43.02% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=1` | sec/op | 143.5n | 202.2n | +40.91% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=16` | sec/op | 195.7n | 160.4n | -18.08% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=4` | sec/op | 175.0n | 169.5n | ~ (p=0.132 n=6) |
| `TryScaleUpSaturated/conns=50` | sec/op | 211.8n | 142.1n | -32.91% (p=0.002 n=6) |

What the tables show:

- **`PoolBrokenConnection`: no call fails any more** (`err/op` 0.89 → 0). `sec/op`, `B/op` and `allocs/op` rise (+68%, +94%, +120%) for the same reason: an iteration used to fail 89% of its calls at once, which costs almost nothing, and now serves all of them, which costs a call each.
- **Picking is cheaper with several connections** (second table): `PickConn` is 12% faster with 4 connections, 33% with 16 and 35% with 50 (one load of each connection's count instead of two per comparison), and `TryScaleUpIdle` and `TryScaleUpSaturated`, which call it, follow.
- **Nothing else in the scenarios moves** in the interleaved runs (8 rounds of every tree for the cold-start, ramp and spike rows, 6 for the steady-state rows): none of the gRPC and HTTP/2 rows differs significantly from PR 2. The sequential runs read `PoolColdStart/handshake=0s` and `PoolSteadyState` up to 11% slower than `main` here, and slightly faster again in PR 5. The same code run twice in sequence moves those rows by up to ±5% (`PoolSteadyState/callers=256`: +5.4% between two runs of `main`), and the interleaved runs do not reproduce the rest, so I read it as the same noise.

<details><summary>Changed rows, before = PR 1 (`main`): `transport/internal/connpool` (12 changed, 7 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ScaleUpFailingDials` | dial-attempts | 77.000 | 1.333 | -98.27% (p=0.000 n=10) |
| `ScaleUpFailingDials` | B/op | 61.42Ki | 30.73Ki | -49.97% (p=0.000 n=10) |
| `ScaleUpFailingDials` | allocs/op | 894.5 | 440.0 | -50.81% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | sec/op | 10.859m | 9.114m | -16.07% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | ramp-ms | 5.588 | 4.066 | -27.23% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | allocs/op | 1.345k | 1.352k | +0.52% (p=0.001 n=10) |
| `ScaleUpRamp/connect=25ms` | sec/op | 220.60m | 56.71m | -74.29% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | ramp-ms | 216.35 | 53.95 | -75.07% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | B/op | 95.55Ki | 94.69Ki | -0.90% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | sec/op | 54.70m | 17.43m | -68.14% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | ramp-ms | 49.80 | 12.43 | -75.04% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | B/op | 95.58Ki | 94.78Ki | -0.83% (p=0.000 n=10) |

</details>

<details><summary>Changed rows, before = PR 1 (`main`): `transport/grpc` (35 changed, 35 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolBrokenConnection` | sec/op | 3.761m | 6.440m | +71.22% (p=0.000 n=10) |
| `PoolBrokenConnection` | err/op | 887.4m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolBrokenConnection` | B/op | 1.852Mi | 3.598Mi | +94.29% (p=0.000 n=10) |
| `PoolBrokenConnection` | allocs/op | 22.69k | 49.91k | +119.98% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | sec/op | 322.8µ | 347.2µ | +7.57% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | burst-ms | 214.6m | 230.0m | +7.22% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=64` | sec/op | 1.768m | 1.972m | +11.51% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=64` | burst-ms | 1.543 | 1.708 | +10.69% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=64` | allocs/op | 15.80k | 15.80k | +0.01% (p=0.038 n=10) |
| `PoolColdStart/handshake=20ms/burst=1` | sec/op | 20.71m | 20.78m | +0.34% (p=0.001 n=10) |
| `PoolColdStart/handshake=20ms/burst=1` | burst-ms | 20.53 | 20.58 | +0.24% (p=0.002 n=10) |
| `PoolRamp/handshake=0s` | sec/op | 33.22m | 40.32m | +21.36% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | ramp-ms | 25.83 | 17.49 | -32.27% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | B/op | 26.50Mi | 15.15Mi | -42.83% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | allocs/op | 394.4k | 217.2k | -44.93% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | ramp-ms | 59.58 | 51.25 | -13.97% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | B/op | 41.82Mi | 26.55Mi | -36.52% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | allocs/op | 637.1k | 400.1k | -37.20% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | sec/op | 137.7m | 146.3m | +6.22% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | spike-ms | 137.0 | 145.4 | +6.17% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | B/op | 31.13Mi | 31.32Mi | +0.59% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | allocs/op | 478.0k | 480.6k | +0.55% (p=0.000 n=10) |
| `PoolSpike/handshake=20ms` | B/op | 31.19Mi | 31.33Mi | +0.46% (p=0.015 n=10) |
| `PoolSpike/handshake=20ms` | allocs/op | 477.5k | 479.9k | +0.50% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | sec/op | 64.61m | 424.69m | +557.30% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | conns | 2.711 | 1.000 | -63.11% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | err/op | 877.2m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | extra-dials | 1.711 | 1.333 | -22.09% (p=0.005 n=10) |
| `PoolSpikeRefusedDials` | spike-ms | 63.98 | 423.95 | +562.68% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | B/op | 12.97Mi | 29.65Mi | +128.53% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | allocs/op | 206.0k | 472.0k | +129.10% (p=0.000 n=10) |
| `PoolSteadyState/callers=1` | sec/op | 41.69µ | 44.05µ | +5.66% (p=0.000 n=10) |
| `PoolSteadyState/callers=256` | sec/op | 7.909µ | 8.777µ | +10.98% (p=0.000 n=10) |
| `PoolSteadyState/callers=256` | B/op | 15.10Ki | 15.14Ki | +0.32% (p=0.000 n=10) |
| `PoolSteadyState/callers=32` | sec/op | 14.98µ | 15.38µ | +2.64% (p=0.002 n=10) |

</details>

<details><summary>Changed rows, before = PR 1 (`main`): `transport/http` scenarios (24 changed, 72 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/connect=20ms/burst=64` | sec/op | 21.77m | 21.95m | +0.80% (p=0.001 n=10) |
| `H2PoolColdStart/connect=20ms/burst=64` | burst-ms | 21.73 | 21.90 | +0.76% (p=0.001 n=10) |
| `H2PoolColdStart/instant/burst=64` | sec/op | 1.214m | 1.304m | +7.45% (p=0.015 n=10) |
| `H2PoolColdStart/instant/burst=64` | burst-ms | 1.174 | 1.263 | +7.58% (p=0.014 n=10) |
| `H2PoolColdStartDeadline` | sec/op | 101.3m | 101.3m | +0.08% (p=0.035 n=10) |
| `H2PoolColdStartDeadline` | overshoot-ms | 71.07 | 71.15 | +0.11% (p=0.049 n=10) |
| `H2PoolHalfOpen` | sec/op | 6.040 | 6.042 | +0.04% (p=0.005 n=10) |
| `H2PoolHalfOpen` | recover-ms | 6.040k | 6.042k | +0.03% (p=0.006 n=10) |
| `H2PoolRamp/connect=0s` | sec/op | 22.18m | 19.02m | -14.24% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | ramp-ms | 15.695 | 8.666 | -44.78% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | B/op | 16.24Mi | 11.17Mi | -31.19% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | allocs/op | 182.4k | 125.0k | -31.50% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | sec/op | 180.54m | 59.44m | -67.08% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 174.55 | 46.83 | -73.17% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | B/op | 139.41Mi | 21.13Mi | -84.84% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | allocs/op | 1612.3k | 241.5k | -85.02% (p=0.000 n=10) |
| `H2PoolServerStreamLimit` | allocs/op | 260.9k | 262.2k | +0.52% (p=0.011 n=10) |
| `H2PoolSpike/handshake=20ms` | sec/op | 186.2m | 129.2m | -30.61% (p=0.003 n=10) |
| `H2PoolSpike/handshake=20ms` | spike-ms | 185.8 | 128.7 | -30.73% (p=0.002 n=10) |
| `H2PoolSpike/handshake=20ms` | B/op | 23.07Mi | 22.93Mi | -0.57% (p=0.043 n=10) |
| `H2PoolSpikeRefusedDials` | extra-dials | 667.350 | 1.167 | -99.83% (p=0.000 n=10) |
| `H2PoolSpikeRefusedDials` | allocs/op | 257.1k | 254.6k | -0.98% (p=0.000 n=10) |
| `H2PoolSteadyState/callers=1` | sec/op | 39.32µ | 40.75µ | +3.63% (p=0.011 n=10) |
| `H2PoolSteadyState/callers=32` | sec/op | 20.31µ | 21.14µ | +4.08% (p=0.019 n=10) |

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 2: `transport/internal/connpool` (9 changed, 24 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PickConn/conns=16` | sec/op | 142.75n | 95.35n | -33.20% (p=0.002 n=6) |
| `PickConn/conns=4` | sec/op | 119.7n | 105.8n | -11.61% (p=0.002 n=6) |
| `PickConn/conns=50` | sec/op | 134.95n | 87.28n | -35.32% (p=0.002 n=6) |
| `TryScaleUpIdle/conns=16` | sec/op | 195.9n | 141.4n | -27.80% (p=0.002 n=6) |
| `TryScaleUpIdle/conns=4` | sec/op | 164.0n | 144.0n | -12.20% (p=0.015 n=6) |
| `TryScaleUpIdle/conns=50` | sec/op | 204.4n | 116.5n | -43.02% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=1` | sec/op | 143.5n | 202.2n | +40.91% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=16` | sec/op | 195.7n | 160.4n | -18.08% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=50` | sec/op | 211.8n | 142.1n | -32.91% (p=0.002 n=6) |

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 2: `transport/grpc` (2 changed, 13 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolSteadyState/callers=256` | B/op | 15.43Ki | 15.49Ki | +0.33% (p=0.041 n=6) |
| `PoolSteadyState/callers=32` | B/op | 15.68Ki | 15.69Ki | +0.10% (p=0.041 n=6) |

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 2: `transport/http` scenarios (0 changed, 15 unchanged)</summary>

_No row changed significantly._

</details>

<details><summary>Interleaved runs, rows that changed, before = PR 2: `transport/http` existing benchmarks (6 changed, 94 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=true` | B/op | 7.668Ki | 7.660Ki | -0.11% (p=0.039 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | sec/op | 63.53µ | 60.11µ | -5.38% (p=0.041 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | B/s | 491.9Mi | 519.9Mi | +5.69% (p=0.041 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=true` | server-reads/op | 4.468 | 4.576 | +2.43% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=true` | server-writes/op | 4.231 | 4.253 | +0.54% (p=0.026 n=6) |
| `HTTP2GoAway/saddest_path:_no-op_middleware,_always_GOAWAY,_invalid_Request.Body` | sec/op | 1.002 | 1.003 | +0.15% (p=0.041 n=6) |

</details>

<details><summary>Interleaved scenario runs (8 rounds), rows that changed, before = PR 2: `transport/grpc` (1 changed, 43 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolColdStart/handshake=0s/burst=64` | allocs/op | 15.82k | 15.82k | +0.01% (p=0.039 n=8) |

</details>

<details><summary>Interleaved scenario runs (8 rounds), rows that changed, before = PR 2: `transport/http` scenarios (2 changed, 44 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolRamp/connect=0s` | ramp-ms | 8.088 | 8.535 | +5.53% (p=0.038 n=8) |
| `H2PoolSpike/connect=20ms` | B/op | 22.33Mi | 22.40Mi | +0.34% (p=0.002 n=8) |

</details>

`TryScaleUpSaturated/conns=1` reads 41% slower than PR 2 and about the same as `main`: 143.5 ns in PR 2, 202.2 ns here, 194.5 ns on `main` (six interleaved runs each). With 96 goroutines on one connection's counter and the pool's scale-up flag, this row sits at about 145 ns or about 195 ns depending on the build, as the note under PR 2's Test Plan describes, and I read it as that variation and not as an effect of this change. Every other row of the table is faster or unchanged.

CI's `benchcompare` rule (a row at least 50% worse at p ≤ 0.01) applied to the scenario runs above (CI itself does not run the scenarios: they are skipped unless `POOL_SCENARIOS` is set): `transport/grpc`:
```
sec/op: PoolSpikeRefusedDials +557.30% (p=0.000)
sec/op: PoolBrokenConnection +71.22% (p=0.000)
B/op: PoolSpikeRefusedDials +128.53% (p=0.000)
B/op: PoolBrokenConnection +94.29% (p=0.000)
allocs/op: PoolSpikeRefusedDials +129.10% (p=0.000)
allocs/op: PoolBrokenConnection +119.98% (p=0.000)
spike-ms: PoolSpikeRefusedDials +562.68% (p=0.000)
```

## Test Plan

Added in this PR:

- `transport/internal/connpool/ready_test.go`
  - The flag: `TestWrapper_Ready`, `TestWrapper_ReadyIsIndependentOfLifecycleState`, `TestWrapper_ReadyConcurrentUse`.
  - Picking: prefers ready connections; follows readiness as it changes; always finds a connection while one is active, including while connections come and go and change readiness concurrently; with nothing ready it behaves as before (`TestPool_NothingReadyBehavesAsBefore`); a pool of one connection returns it if it is active and nothing otherwise (`TestPool_PickConnWithOneConnection`).
  - Scaling: `connsNeeded` counts only ready connections; scale-down ignores connections that are not ready; scale-up sees the overload of the ready connections only, and sizes against ready capacity.
  - `ReadyNow`: sets the initial readiness; is asked about the connection dialed; overrides a `Ready` hook that has passed; is not asked about connections that do not join; readiness is recorded before the connection is visible.
- `transport/grpc/peer_pick_test.go`, with real gRPC connections: `TestConnIsReady`, `TestNewPeerRecordsReadinessWhenConnectionsJoin`, `TestMonitorConnWrapperMarksUnconnectedConnNotReady`, `TestMonitorConnWrapperTracksConnectionReadiness`, `TestRequestsAvoidBrokenConnection` (one of several connections breaks and cannot reconnect) and `TestRequestsFailFastAndRecoverWhenNoConnectionIsReady` (the fallback: calls fail quickly rather than hang, and succeed again when the connections come back).

How they were checked:

- On this commit on its own: every package builds (`internal/cover` excepted: it does not compile with the Go 1.26 toolchain used here, on `main` as well, because of its pinned `golang.org/x/tools`), `go vet ./transport/...` is clean (its `stdversion` check confirms nothing newer than Go 1.23 is used), and `go test ./transport/internal/connpool/... ./transport/grpc/... ./transport/http/...` passes. On the head of the stack, `go test ./transport/...` and a `-race` run of the three packages pass.
- The new tests were run 20 times under `-race` on the whole machine, and 10 times on two CPUs only (so goroutines wait for each other): all 24 tests passed 20 times in a row (grpc 7, connpool 17).
- Mutation check: with every connection treated as ready, 16 of the 24 tests added here fail (`TestConnsNeeded_CountsOnlyReadyConnectionsAsCapacity`, `TestMonitorConnWrapperMarksUnconnectedConnNotReady`, `TestMonitorConnWrapperTracksConnectionReadiness`, `TestNewPeerRecordsReadinessWhenConnectionsJoin`, `TestPool_PickConnFollowsReadiness`, `TestPool_PickConnPrefersReadyConnections`, `TestPool_ReadinessIsRecordedBeforeAConnectionIsVisible`, `TestPool_ReadyNowOverridesAReadyHookThatHasPassed`, `TestPool_ReadyNowSetsInitialReadiness`, `TestRequestsAvoidBrokenConnection`, `TestRequestsFailFastAndRecoverWhenNoConnectionIsReady`, `TestScaler_MaybeScaleDownIgnoresConnectionsThatAreNotReady`, …).
- Mutation check: with a pool of one connection returning it whether or not it is active, 1 of the 24 tests added here fail (`TestPool_PickConnWithOneConnection`).
- Lint: `gofmt -s`, `goimports`, `go vet`, `golint`, `staticcheck` and `errcheck -ignoretests` report nothing in the three packages.
- CI's benchmark run replayed on a 4-CPU slice (every tree on its own cores), `main` vs this PR (cumulative) and PR 2 vs this PR (as CI will see it once PR 2 has landed):

**CI regression rule: no row flagged.** (289 rows compared, 23 changed significantly)

<details><summary>CI benchmark replay, main vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `AddApplicationHeaders` | sec/op | 423.6n | 334.6n | -21.03% (p=0.002 n=6) |
| `ConfigResolverGet/NoProvider` | sec/op | 6.516n | 6.466n | -0.76% (p=0.002 n=6) |
| `ConfigResolverGet/ProviderChangingEveryCall` | sec/op | 77.10n | 74.97n | -2.78% (p=0.041 n=6) |
| `DrainingBodyClose/end_already_read` | sec/op | 70.15n | 68.80n | -1.92% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/header-heavy/default/unfiltered` | sec/op | 6.212µ | 6.636µ | +6.83% (p=0.002 n=6) |
| `FromHTTPHeadersCapacity/proxy-and-grabbed/default/scan` | sec/op | 2.624µ | 2.823µ | +7.58% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/typical/case-mapping/zero` | sec/op | 3.771µ | 3.704µ | -1.78% (p=0.041 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | B/op | 7.564Ki | 7.570Ki | +0.08% (p=0.011 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | sec/op | 18.61µ | 17.09µ | -8.18% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/s | 52.48Mi | 57.16Mi | +8.91% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | server-writes/op | 999.8m | 994.8m | -0.51% (p=0.015 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/op | 7.588Ki | 7.586Ki | -0.03% (p=0.022 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=true` | server-writes/op | 984.8m | 979.3m | -0.55% (p=0.041 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | sec/op | 59.39µ | 55.80µ | -6.04% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | B/s | 526.2Mi | 560.0Mi | +6.43% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | server-writes/op | 5.056 | 5.051 | -0.09% (p=0.011 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | sec/op | 46.02µ | 43.78µ | -4.88% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | B/s | 679.1Mi | 713.9Mi | +5.13% (p=0.002 n=6) |
| `H2ConnectionContention/conns=1` | sec/op | 8.497µ | 8.010µ | -5.73% (p=0.015 n=6) |
| `OutboundResponseHeaderCapacity/small/zero` | sec/op | 463.1n | 440.1n | -4.98% (p=0.015 n=6) |
| `RetainPeerShared` | sec/op | 74.42n | 73.94n | -0.64% (p=0.041 n=6) |
| `TransportRequestToMetadata/dense_sixteen` | sec/op | 1.687µ | 1.356µ | -19.62% (p=0.002 n=6) |
| `TransportRequestToMetadata/eight` | sec/op | 1066.0n | 893.9n | -16.14% (p=0.002 n=6) |

</details>

(`main` and PR 1 run the same production code, and the replay of PR 1 against `main` moves rows by up to about 25% in both directions: that is its noise floor, from running every tree on different cores.)

**CI regression rule: no row flagged.** (352 rows compared, 13 changed significantly)

<details><summary>CI benchmark replay, PR 2 vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ConfigResolverGet/NoProvider` | sec/op | 6.527n | 6.466n | -0.92% (p=0.002 n=6) |
| `FromHTTPHeadersCapacity/header-heavy/default/scan` | sec/op | 8.206µ | 7.900µ | -3.73% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/header-heavy/default/zero` | sec/op | 9.631µ | 9.237µ | -4.09% (p=0.041 n=6) |
| `FromHTTPHeadersCapacity/proxy-and-grabbed/default/before-system-pop` | sec/op | 2.105µ | 2.041µ | -3.04% (p=0.009 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | server-writes/op | 4.378 | 4.361 | -0.41% (p=0.015 n=6) |
| `H2ConnectionContention/conns=4` | sec/op | 4.619µ | 4.521µ | -2.11% (p=0.011 n=6) |
| `IsReserved/rpc-caller` | sec/op | 6.968n | 6.488n | -6.89% (p=0.024 n=6) |
| `PickConn/conns=16` | sec/op | 57.69n | 45.77n | -20.65% (p=0.002 n=6) |
| `PickConn/conns=50` | sec/op | 52.78n | 20.66n | -60.86% (p=0.002 n=6) |
| `TryScaleUpIdle/conns=16` | sec/op | 80.05n | 71.59n | -10.56% (p=0.002 n=6) |
| `TryScaleUpIdle/conns=50` | sec/op | 73.29n | 66.04n | -9.89% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=1` | sec/op | 86.38n | 93.79n | +8.58% (p=0.009 n=6) |
| `TryScaleUpSaturated/conns=16` | sec/op | 94.74n | 90.76n | -4.20% (p=0.009 n=6) |

</details>

## Risk

[ ]Low
[x]Medium
[ ]High

### Reason:
This changes which connection a gRPC request is sent to, and what scale-down and scale-up count as capacity. It is bounded by the fallback: when no connection is ready (which is what the pool sees while its destination is unreachable) picking and scaling behave exactly as before, and for a transport that never marks a connection not ready (HTTP/2 at this point in the stack) nothing changes except that `PickConn` reads each count once, and answers a pool of one connection without reading anything. The new state is one atomic flag per connection, set by the transport that already watches the connection.

RELEASE NOTES:
gRPC: requests are no longer sent to a connection that is reconnecting or has failed while another connection is ready, and scale-down no longer counts such a connection as spare capacity.
