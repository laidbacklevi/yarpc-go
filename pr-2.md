## Description

A scale-up adds one connection per trigger, and three things follow from that:

- **Slow ramp.** For HTTP/2, each dial also holds the scale-up slot until it finishes, so a pool that is far under capacity needs one connect time per connection to catch up.
- **gRPC connections that cannot serve yet.** A connection is added as soon as `grpc.Dial` returns, while it is still connecting, so the next requests can be routed to a connection that cannot carry them yet, or never will.
- **Dial storms.** When a dial fails, the next request over the scale-up threshold starts another one, for as long as the load lasts. A destination that refuses connections is dialed as fast as the dials fail: **679 extra dials in a 410 ms spike from one HTTP/2 pool** (`H2PoolSpikeRefusedDials`, added in PR 1).

### What changes

- **Sizing.** A scale-up is sized from the requests in flight: enough connections that the least loaded one ends up below the scale-up threshold, which is the size the pool reaches today by adding one connection per trigger, so **the pool a given load settles at does not change**; it gets there in one step instead of many. With the default configuration that is 69 streams per connection (a connection asks for another at 70 of 100). A load that is just over the threshold still adds exactly one connection, as before.
- **Parallel dials.** Idle connections are reused first; the rest are dialed in parallel, at most 8 at a time and never beyond `MaxConnections`. The scale-up slot is held until the whole batch has finished, so scale-ups still do not overlap.
- **Publish when ready.** `Pool.Ready` is an optional hook that waits until a dialed connection can carry requests. `Pool.AddReadyConn` publishes a connection only once `Ready` has succeeded; otherwise it closes the connection and counts a failed dial. The scaler and the min-connections fill use it. `AddConn` is unchanged and publishes at once, and `Pool.Start` still uses it, so startup does not block. `Ready` gets 5 s.
- **gRPC `Ready`.** `waitForConnReady` waits for the channel to be connected, and gives up on a connection whose attempt failed (`TRANSIENT_FAILURE`) rather than leaving it in the pool to grpc-go's own retries: the pool dials again, after its backoff.
- **HTTP/2 sets no `Ready` hook**: its connections are published as soon as they are dialed, as today, with no extra round trip before first use. It gets the sizing and the parallel dials.
- **Backoff.** After a failed round of dials, `TryScaleUp` stays away from dialing. The backoff is 1 s after the first failed round, then 2, 4, 8, 16 and 30 s for each further one, every value spread by ±25% so pools that failed together do not retry together (the longest, 30 s, comes out between 22.5 and 37.5 s). It ends with the first dial that succeeds, and is measured on the monotonic clock, so a change of the system time can neither extend it nor cut it short. Failures within one round (the min-fill and the scale-up dial of a single `TryScaleUp`, or the dials of one parallel batch) count once, and a round in which at least one dial succeeded is not a failure.
- **Only dialing is paused.** A round that starts during a backoff still reactivates an idle or draining connection if there is one, which dials nothing and keeps working when the destination refuses new connections but still serves the ones the pool has. The monitor's own min-fill is not held back: it runs once per monitor interval already.
- **Cost while nothing fails is unchanged:** the backoff gate is checked after the existing "does the pool need to grow" test and costs one atomic load.
- **No separate connection count.** The pool kept a `connCount`, set from the length of the connection list after every change. With connections now added from several goroutines at once, two stores can land in the opposite order to the changes and leave it behind the list. The scaler reads the length of the list itself instead, which cannot disagree with it.
- **Metrics.** `<prefix>_scale_up_backoffs_total` counts the backoffs that start or lengthen. `<prefix>_dial_failures_total` now also counts a connection that was dialed but did not become ready in time (gRPC), since that is a failed attempt to get a usable connection; such a connection is not counted in `<prefix>_dials_total`.
- **The idle-reactivation counter** is incremented as each connection is reactivated, not after the whole batch has been logged. `TestConnectionPoolIdleReactivation` reads it as soon as the connection is active again, and that gap is wide enough for it to fail now and then under CPU contention: with 24 copies of the test running at once on two CPUs it failed in 7 and 6 of 1,440 runs on `main` (two sets of runs), and in none of 1,440 runs in each of two sets with this PR, or with the whole stack.

### Stack

This is part 2 of 5. The PRs are stacked as commits on a chain of branches, so until the earlier one lands the diff also shows its commit: review only the last commit (`b711e86d`); the first is the benchmarks PR.

| # | PR | Branch | Change |
|---|---|---|---|
| 1 | #2623 | `saurabhnegi/pool-1-benchmarks` (`7ef08549`) | Benchmarks for the pool (no production change) |
| **2** | **#2624** | `saurabhnegi/pool-2-scale-up` (`b711e86d`) | **Scale up in parallel; back off from failed dials** |
| 3 | #2625 | `saurabhnegi/pool-3-grpc-ready` (`10afa28f`) | gRPC: send requests to connections that are ready |
| 4 | #2626 | `saurabhnegi/pool-4-h2-first-dial` (`196fca89`) | HTTP/2: share the first dial; honor request deadlines while it runs |
| 5 | #2627 | `saurabhnegi/pool-5-h2-conn-lifecycle` (`d23b5abe`) | HTTP/2: let a closing connection finish its requests; probe a silent one |

Suggested reading order: `connpool/scaler.go` (`TryScaleUp`, `connsNeeded`, `dialConns`), `connpool/backoff.go`, `connpool/pool.go` (`AddReadyConn`, `publish`), then `grpc/peer.go` (`waitForConnReady`).

### Behavior changes

- A scale-up can add several connections at once (at most 8 per round) when the load calls for them, instead of one per trigger. They are dialed together, so a destination sees up to 8 new connections at the same moment, only while the load is that far over capacity.
- After a failed round of dials, request-triggered scale-up does not dial again for 0.75–1.25 s; after two failed rounds in a row it waits 1.5–2.5 s, then 3–5 s, 6–10 s, 12–20 s, and from the sixth round on 22.5–37.5 s, for as long as dials keep failing. The one trade-off is that a destination that recovers is re-dialed only when the backoff in force ends, which is at most 37.5 s after the last failed round, instead of at once; a pool below its minimum still refills on the monitor's normal interval.
- The min-connections fill still dials one connection at a time, and for gRPC it now waits for each to be ready where it used to publish the connection as soon as `grpc.Dial` returned. It runs when a pool is below `MinConnections`, which for gRPC means after `MinConnections` has been raised at runtime (a gRPC connection that breaks stays in the pool and reconnects by itself), and it costs one handshake per missing connection: raising `MinConnections` from 1 to 10 at runtime, with each new connection taking 50 ms to become ready, refills the pool in 460 ms where `main` takes 52 ms (this PR waits for each of the nine new connections in turn, `main` lets them all connect at once); with 100 ms handshakes, 10 connections take 909 ms instead of 103 ms and 20 connections 1.92 s instead of 104 ms (a scratch test with real gRPC connections that is not part of this PR; three runs of each tree). Scale-ups under load, which is what a spike needs, dial in parallel. I left the fill serial so that its failure handling stays simple: the first failure ends it and starts the backoff.
- gRPC: a connection the scaler adds is not visible to requests until it is connected, so requests stay on the connections that can serve them while new ones connect. One that has not connected within 5 s, or whose attempt fails, is closed and counted as a failed dial. A gRPC scale-up can therefore now fail, and the backoff applies to it too.
- The cost of that: a burst that arrives within the time a new connection takes to connect is served by the connections that exist, where `main` queued part of it on the connecting one. With connects that are nearly instant (loopback) that makes the burst take longer (about +7% for 400 callers, see Benchmarks); with a 20 ms handshake the scenario does not differ.
- Nothing else changes while dials succeed.

Existing tests: with `connCount` gone, the two assertions in `pool_test.go` that compared it with the length of the connection list and the two lines in `scaler_test.go` that kept it in step by hand are deleted. `TestInFlightMetrics_NilSafe` and `TestInFlightMetrics_RegisteredWithTags` also cover the new counter. One comment in a gRPC test helper changed (it mirrors `newPeer`'s wiring and now says it leaves `Ready` unset). No other assertion changed.

### Benchmarks

Before = PR 1 (`main` plus the benchmarks), after = this PR; same harness, same machine, 10 runs each, medians; `benchstat` prints the change only where the difference is significant (p ≤ 0.05) and `~` where it is not.

**Pool growing under load, fake connections (`ScaleUpRamp`: a pool of one connection hit by 600 callers; ramp-ms = time to have 9 connections)**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ScaleUpRamp/connect=0s` | ramp-ms | 5.593 | 3.913 | -30.04% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | dials | 9.000 | 9.000 | ~ (p=1.000 n=10) |
| `ScaleUpRamp/connect=0s` | sec/op | 10.899m | 8.945m | -17.93% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | allocs/op | 1.345k | 1.351k | +0.45% (p=0.001 n=10) |
| `ScaleUpRamp/connect=25ms` | ramp-ms | 217.20 | 53.99 | -75.14% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | dials | 9.000 | 9.000 | ~ (p=1.000 n=10) |
| `ScaleUpRamp/connect=25ms` | sec/op | 219.78m | 57.24m | -73.96% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | allocs/op | 1.367k | 1.365k | ~ (p=0.386 n=10) |
| `ScaleUpRamp/connect=5ms` | ramp-ms | 49.22 | 12.72 | -74.15% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | dials | 9.000 | 9.000 | ~ (p=1.000 n=10) |
| `ScaleUpRamp/connect=5ms` | sec/op | 54.01m | 17.60m | -67.41% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | allocs/op | 1.367k | 1.366k | -0.07% (p=0.013 n=10) |

**`ScaleUpFailingDials`: every dial fails under load for 400 ms (fake connections)**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ScaleUpFailingDials` | dial-attempts | 77.000 | 1.167 | -98.49% (p=0.000 n=10) |
| `ScaleUpFailingDials` | sec/op | 403.5m | 403.1m | ~ (p=0.052 n=10) |
| `ScaleUpFailingDials` | B/op | 61.70Ki | 30.68Ki | -50.28% (p=0.000 n=10) |
| `ScaleUpFailingDials` | allocs/op | 897.0 | 439.0 | -51.06% (p=0.000 n=10) |

**gRPC, real server**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolColdStart/handshake=20ms/burst=1` | burst-ms | 20.42 | 20.42 | ~ (p=0.845 n=10) |
| `PoolColdStart/handshake=20ms/burst=1` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `PoolColdStart/handshake=20ms/burst=64` | burst-ms | 21.54 | 21.48 | ~ (p=0.288 n=10) |
| `PoolColdStart/handshake=20ms/burst=64` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `PoolRamp/handshake=0s` | ramp-ms | 26.00 | 17.11 | -34.19% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | dials | 8.000 | 8.000 | ~ (p=1.000 n=10) |
| `PoolRamp/handshake=20ms` | ramp-ms | 59.02 | 50.70 | -14.10% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | dials | 8.000 | 8.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=0s` | spike-ms | 136.3 | 146.0 | +7.08% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=0s` | extra-dials | 5.000 | 5.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=0s` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=20ms` | spike-ms | 151.4 | 151.6 | ~ (p=0.565 n=10) |
| `PoolSpike/handshake=20ms` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=20ms` | extra-dials | 5.000 | 5.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=20ms` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `PoolSpikeRefusedDials` | spike-ms | 64.74 | 423.85 | +554.70% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | conns | 2.667 | 1.000 | -62.50% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | extra-dials | 1.667 | 1.000 | -40.01% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | err/op | 875.8m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolSteadyState/callers=256` | conns | 4.000 | 4.000 | ~ (p=1.000 n=10) |
| `PoolSteadyState/callers=256` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |

**HTTP/2, real server**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolRamp/connect=0s` | ramp-ms | 15.060 | 7.732 | -48.66% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | dials | 8.000 | 8.000 | ~ (p=1.000 n=10) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 174.60 | 46.81 | -73.19% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | dials | 8.000 | 8.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/connect=20ms` | spike-ms | 148.4 | 146.8 | -1.08% (p=0.000 n=10) |
| `H2PoolSpike/connect=20ms` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/connect=20ms` | extra-dials | 5.000 | 5.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/connect=20ms` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/handshake=20ms` | spike-ms | 130.6 | 131.6 | ~ (p=0.839 n=10) |
| `H2PoolSpike/handshake=20ms` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/handshake=20ms` | extra-dials | 5.000 | 5.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/handshake=20ms` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/instant` | spike-ms | 129.8 | 131.7 | ~ (p=0.224 n=10) |
| `H2PoolSpike/instant` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/instant` | extra-dials | 5.000 | 5.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/instant` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSpikeRefusedDials` | spike-ms | 413.5 | 414.1 | ~ (p=0.078 n=10) |
| `H2PoolSpikeRefusedDials` | conns | 1.000 | 1.000 | ~ (p=1.000 n=10) |
| `H2PoolSpikeRefusedDials` | extra-dials | 679.300 | 1.667 | -99.75% (p=0.000 n=10) |
| `H2PoolSpikeRefusedDials` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=256` | conns | 4.000 | 4.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=256` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |

The scenario rows that differ, repeated with every tree of the stack run in rotating order, 8 rounds on the whole machine (before = PR 1, which has `main`'s production code):

**gRPC, interleaved runs**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolRamp/handshake=0s` | ramp-ms | 26.59 | 19.02 | -28.50% (p=0.000 n=8) |
| `PoolRamp/handshake=0s` | sec/op | 34.59m | 43.45m | +25.61% (p=0.000 n=8) |
| `PoolRamp/handshake=20ms` | ramp-ms | 59.72 | 51.33 | -14.05% (p=0.000 n=8) |
| `PoolRamp/handshake=20ms` | sec/op | 67.39m | 66.22m | -1.74% (p=0.007 n=8) |
| `PoolSpike/handshake=0s` | spike-ms | 140.6 | 149.4 | +6.29% (p=0.001 n=8) |
| `PoolSpike/handshake=0s` | sec/op | 141.2m | 150.4m | +6.52% (p=0.001 n=8) |
| `PoolSpike/handshake=20ms` | spike-ms | 153.4 | 154.2 | ~ (p=0.314 n=8) |
| `PoolSpike/handshake=20ms` | sec/op | 154.0m | 155.0m | ~ (p=0.279 n=8) |

**HTTP/2, interleaved runs**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolRamp/connect=0s` | ramp-ms | 15.475 | 8.732 | -43.58% (p=0.000 n=8) |
| `H2PoolRamp/connect=0s` | sec/op | 22.31m | 19.22m | -13.85% (p=0.000 n=8) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 174.25 | 47.34 | -72.83% (p=0.000 n=8) |
| `H2PoolRamp/connect=20ms` | sec/op | 180.60m | 59.85m | -66.86% (p=0.000 n=8) |
| `H2PoolSpike/connect=20ms` | spike-ms | 146.5 | 146.4 | ~ (p=0.587 n=8) |
| `H2PoolSpike/connect=20ms` | sec/op | 146.8m | 146.8m | ~ (p=0.645 n=8) |
| `H2PoolSpike/handshake=20ms` | spike-ms | 127.5 | 128.1 | ~ (p=0.780 n=8) |
| `H2PoolSpike/handshake=20ms` | sec/op | 127.9m | 128.5m | ~ (p=0.798 n=8) |
| `H2PoolSpike/instant` | spike-ms | 127.3 | 128.3 | ~ (p=0.523 n=8) |
| `H2PoolSpike/instant` | sec/op | 127.8m | 128.7m | ~ (p=0.574 n=8) |

What the tables show:

- **Where a pool settles does not move.** `conns` is 4 at 256 callers and 6 after a 400-caller spike, with 5 extra dials, for both transports, as on `main`.
- **HTTP/2 catches up faster.** `H2PoolRamp` has 9 connections in 47 ms instead of 175 ms with 20 ms connects (−73%), and in 8 ms instead of 15 ms with instant connects. With fake connections, `ScaleUpRamp` takes 54 ms instead of 217 ms at 25 ms connect time, with the same 9 dials.
- **gRPC gains less on the ramp** (`PoolRamp` `ramp-ms`: −34% with an instant handshake, −14% with 20 ms), because its dials never held the scale-up slot: what is left to gain there is the sizing. For gRPC the point of this PR is the next item.
- **Dial storms stop.** While every dial fails, `ScaleUpFailingDials` makes 1.2 dial attempts in 400 ms instead of 77, and `H2PoolSpikeRefusedDials` 1.7 extra dials instead of 679 (every call still succeeds).
- **gRPC against a destination that refuses new connections** (`PoolSpikeRefusedDials`): no call fails any more (`err/op` 0.88 → 0). `sec/op` goes from 65 ms to 424 ms, and `B/op` and `allocs/op` rise by 128%, because the calls that used to fail at once, on connections that had never connected, now wait for the one connection that serves and carries the whole spike, and are served. That is the change working, not a slowdown.
- **Warm pools.** The collapsed lists below show gRPC `PoolSteadyState/callers=1` 5.6% slower for this PR in the sequential runs, and `H2PoolSteadyState/callers=1` and `256` 4.7% and 5.8% faster. This PR does not change what a request does on a warm pool, the same code run twice in sequence moves those rows by up to 5%, and in the interleaved runs, which alternate the builds, no gRPC or HTTP/2 row changes significantly (see the interleaved lists under the Test Plan).
- **A tail that is gone.** On `main`, 5 of 28 runs of `H2PoolSpike/handshake=20ms` (three separate sets of runs) took between 232 ms and 1.1 s instead of the usual 125–138 ms; none of the 72 runs of this PR and the ones after it took more than 133 ms. Most runs of `main` are not slow, so the median of this row, which `benchstat` compares, does not move.

**Two gRPC rows with an instant handshake take longer, and both come from the same change.** A connection the scaler adds is no longer used until it is connected, where `main` used it from the moment it was dialed: calls that arrive while it connects now queue on the connections that exist, instead of on the new one.

- `PoolSpike/handshake=0s` (400 callers calling within a few milliseconds): **+7% in the sequential run above, +6.5% interleaved** (141 → 150 ms, p = 0.001). Sampling the pool every millisecond (a scratch patch to the benchmark that is not part of this PR; 109 iterations on `main`, 96 here) shows why. By the time the first calls of all 400 callers are in flight (a median 4.2 ms after the start), `main` has sent a median 10% of them (mean 21%, over 30% in a third of the iterations) to a connection other than the warm one: its second connection is visible to requests after a median 3.5 ms, before it is connected (it is ready after a median 5.0 ms), so those calls queue on it while it connects. This PR publishes a connection once it is ready (a median 4.8 ms in), so by then it has sent a median 0% (mean 4.6%) to other connections, and the rest wait on the warm connection, which serves 100 calls at a time in rounds of the 20 ms hold. The effect is about as large as the time a connection takes to become ready: with a 20 ms handshake the same scenario does not differ significantly, in the sequential run or interleaved.
- `PoolRamp/handshake=0s`: `ramp-ms` (time to 9 connected connections) is 34% lower (28% interleaved) but `sec/op`, which also includes stopping the 600 callers and waiting for the calls they have in flight, is 19% higher (33.1 → 39.5 ms; 26% interleaved, 34.6 → 43.5 ms). Timing the phases of an iteration (a scratch patch that is not in this PR; 10 runs each): the ramp takes 27.1 → 18.1 ms and the wait for the calls in flight 7.4 → 26.0 ms. When the ninth connection is ready (a median 27 ms in), `main` has the 600 calls spread over its connections, because it sent calls to each connection as it was dialed: sorted from the busiest, the median counts of 39 iterations are 75, 73, 67, 67, 66, 65, 64, 64, 62. Here, when the ninth is ready (a median 19 ms in; 27 iterations), a median 497 calls are still queued behind the 100-stream limit of the warm connection and 98 are on the second, and the other seven carry 2 or fewer each (medians), since the calls had all been sent before those were connected. With a 20 ms handshake `sec/op` is 2% lower.

So `ramp-ms` for gRPC counts connected connections, and `main` had load on its connections earlier than it had them connected. The cost is what keeps calls off connections that fail (88% of calls failed in `PoolSpikeRefusedDials`) or hang, and it is largest when connecting takes about as long as the burst takes to arrive, which is not the case with real connects.

<details><summary>Changed rows, before = PR 1 (`main`): `transport/internal/connpool` (13 changed, 6 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ScaleUpFailingDials` | dial-attempts | 77.000 | 1.167 | -98.49% (p=0.000 n=10) |
| `ScaleUpFailingDials` | B/op | 61.70Ki | 30.68Ki | -50.28% (p=0.000 n=10) |
| `ScaleUpFailingDials` | allocs/op | 897.0 | 439.0 | -51.06% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | sec/op | 10.899m | 8.945m | -17.93% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | ramp-ms | 5.593 | 3.913 | -30.04% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | allocs/op | 1.345k | 1.351k | +0.45% (p=0.001 n=10) |
| `ScaleUpRamp/connect=25ms` | sec/op | 219.78m | 57.24m | -73.96% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | ramp-ms | 217.20 | 53.99 | -75.14% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | B/op | 95.47Ki | 94.57Ki | -0.95% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | sec/op | 54.01m | 17.60m | -67.41% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | ramp-ms | 49.22 | 12.72 | -74.15% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | B/op | 96.02Ki | 94.72Ki | -1.36% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | allocs/op | 1.367k | 1.366k | -0.07% (p=0.013 n=10) |

</details>

<details><summary>Changed rows, before = PR 1 (`main`): `transport/grpc` (27 changed, 43 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolBrokenConnection` | sec/op | 3.708m | 3.636m | -1.94% (p=0.000 n=10) |
| `PoolBrokenConnection` | err/op | 885.7m | 887.2m | +0.17% (p=0.014 n=10) |
| `PoolBrokenConnection` | B/op | 1.855Mi | 1.860Mi | +0.22% (p=0.004 n=10) |
| `PoolBrokenConnection` | allocs/op | 22.74k | 22.70k | -0.18% (p=0.023 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | sec/op | 327.0µ | 316.0µ | -3.38% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | burst-ms | 218.1m | 209.7m | -3.87% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | sec/op | 33.11m | 39.45m | +19.17% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | ramp-ms | 26.00 | 17.11 | -34.19% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | B/op | 26.38Mi | 15.31Mi | -41.98% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | allocs/op | 390.8k | 220.3k | -43.62% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | sec/op | 66.91m | 65.52m | -2.09% (p=0.011 n=10) |
| `PoolRamp/handshake=20ms` | ramp-ms | 59.02 | 50.70 | -14.10% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | B/op | 41.70Mi | 27.09Mi | -35.03% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | allocs/op | 634.2k | 409.2k | -35.48% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | sec/op | 136.9m | 146.7m | +7.13% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | spike-ms | 136.3 | 146.0 | +7.08% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | B/op | 31.16Mi | 31.27Mi | +0.36% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | allocs/op | 478.2k | 480.4k | +0.44% (p=0.000 n=10) |
| `PoolSpike/handshake=20ms` | allocs/op | 477.8k | 480.5k | +0.56% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | sec/op | 65.29m | 424.51m | +550.19% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | conns | 2.667 | 1.000 | -62.50% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | err/op | 875.8m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | extra-dials | 1.667 | 1.000 | -40.01% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | spike-ms | 64.74 | 423.85 | +554.70% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | B/op | 13.00Mi | 29.64Mi | +128.02% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | allocs/op | 206.4k | 471.9k | +128.62% (p=0.000 n=10) |
| `PoolSteadyState/callers=1` | sec/op | 41.98µ | 44.35µ | +5.64% (p=0.003 n=10) |

</details>

<details><summary>Changed rows, before = PR 1 (`main`): `transport/http` scenarios (20 changed, 76 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/handshake=20ms/burst=64` | B/op | 774.1Ki | 771.6Ki | -0.33% (p=0.009 n=10) |
| `H2PoolColdStart/instant/burst=64` | sec/op | 1.255m | 1.151m | -8.33% (p=0.009 n=10) |
| `H2PoolColdStart/instant/burst=64` | burst-ms | 1.218 | 1.116 | -8.34% (p=0.009 n=10) |
| `H2PoolHungListener` | err/op | 338.4m | 341.1m | +0.81% (p=0.037 n=10) |
| `H2PoolRamp/connect=0s` | sec/op | 21.74m | 18.55m | -14.66% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | ramp-ms | 15.060 | 7.732 | -48.66% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | B/op | 15.90Mi | 11.01Mi | -30.75% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | allocs/op | 179.2k | 123.4k | -31.11% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | sec/op | 180.38m | 59.06m | -67.26% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 174.60 | 46.81 | -73.19% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | B/op | 139.71Mi | 21.51Mi | -84.61% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | allocs/op | 1612.6k | 245.7k | -84.76% (p=0.000 n=10) |
| `H2PoolServerStreamLimit` | allocs/op | 261.0k | 262.4k | +0.57% (p=0.015 n=10) |
| `H2PoolSpike/connect=20ms` | sec/op | 148.7m | 147.1m | -1.08% (p=0.000 n=10) |
| `H2PoolSpike/connect=20ms` | spike-ms | 148.4 | 146.8 | -1.08% (p=0.000 n=10) |
| `H2PoolSpike/handshake=20ms` | allocs/op | 256.7k | 256.5k | -0.08% (p=0.005 n=10) |
| `H2PoolSpikeRefusedDials` | extra-dials | 679.300 | 1.667 | -99.75% (p=0.000 n=10) |
| `H2PoolSpikeRefusedDials` | allocs/op | 257.1k | 254.2k | -1.16% (p=0.000 n=10) |
| `H2PoolSteadyState/callers=1` | sec/op | 39.81µ | 37.96µ | -4.65% (p=0.043 n=10) |
| `H2PoolSteadyState/callers=256` | sec/op | 9.615µ | 9.062µ | -5.75% (p=0.000 n=10) |

</details>

<details><summary>Interleaved scenario runs, rows that changed, before = PR 1 (`main`): `transport/grpc` (17 changed, 27 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolColdStart/handshake=0s/burst=64` | B/op | 1.282Mi | 1.279Mi | -0.22% (p=0.028 n=8) |
| `PoolColdStart/handshake=20ms/burst=64` | B/op | 1.274Mi | 1.264Mi | -0.83% (p=0.028 n=8) |
| `PoolColdStart/handshake=20ms/burst=64` | allocs/op | 15.82k | 15.82k | -0.03% (p=0.016 n=8) |
| `PoolRamp/handshake=0s` | sec/op | 34.59m | 43.45m | +25.61% (p=0.000 n=8) |
| `PoolRamp/handshake=0s` | ramp-ms | 26.59 | 19.02 | -28.50% (p=0.000 n=8) |
| `PoolRamp/handshake=0s` | B/op | 27.41Mi | 15.30Mi | -44.19% (p=0.000 n=8) |
| `PoolRamp/handshake=0s` | allocs/op | 402.0k | 218.2k | -45.72% (p=0.000 n=8) |
| `PoolRamp/handshake=20ms` | sec/op | 67.39m | 66.22m | -1.74% (p=0.007 n=8) |
| `PoolRamp/handshake=20ms` | ramp-ms | 59.72 | 51.33 | -14.05% (p=0.000 n=8) |
| `PoolRamp/handshake=20ms` | B/op | 40.83Mi | 27.19Mi | -33.39% (p=0.000 n=8) |
| `PoolRamp/handshake=20ms` | allocs/op | 613.3k | 407.7k | -33.52% (p=0.000 n=8) |
| `PoolSpike/handshake=0s` | sec/op | 141.2m | 150.4m | +6.52% (p=0.001 n=8) |
| `PoolSpike/handshake=0s` | spike-ms | 140.6 | 149.4 | +6.29% (p=0.001 n=8) |
| `PoolSpike/handshake=0s` | B/op | 31.39Mi | 31.69Mi | +0.95% (p=0.000 n=8) |
| `PoolSpike/handshake=0s` | allocs/op | 478.3k | 481.3k | +0.63% (p=0.000 n=8) |
| `PoolSpike/handshake=20ms` | B/op | 31.45Mi | 31.62Mi | +0.53% (p=0.005 n=8) |
| `PoolSpike/handshake=20ms` | allocs/op | 477.7k | 480.9k | +0.67% (p=0.000 n=8) |

</details>

<details><summary>Interleaved scenario runs, rows that changed, before = PR 1 (`main`): `transport/http` scenarios (9 changed, 37 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolRamp/connect=0s` | sec/op | 22.31m | 19.22m | -13.85% (p=0.000 n=8) |
| `H2PoolRamp/connect=0s` | ramp-ms | 15.475 | 8.732 | -43.58% (p=0.000 n=8) |
| `H2PoolRamp/connect=0s` | B/op | 16.36Mi | 11.56Mi | -29.37% (p=0.000 n=8) |
| `H2PoolRamp/connect=0s` | allocs/op | 182.6k | 128.2k | -29.80% (p=0.000 n=8) |
| `H2PoolRamp/connect=20ms` | sec/op | 180.60m | 59.85m | -66.86% (p=0.000 n=8) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 174.25 | 47.34 | -72.83% (p=0.000 n=8) |
| `H2PoolRamp/connect=20ms` | B/op | 136.54Mi | 22.17Mi | -83.76% (p=0.000 n=8) |
| `H2PoolRamp/connect=20ms` | allocs/op | 1558.7k | 251.3k | -83.88% (p=0.000 n=8) |
| `H2PoolSpike/connect=20ms` | allocs/op | 255.6k | 255.4k | -0.09% (p=0.003 n=8) |

</details>

CI's `benchcompare` rule (a row at least 50% worse at p ≤ 0.01) applied to the scenario runs above (CI itself does not run the scenarios: they are skipped unless `POOL_SCENARIOS` is set): `transport/grpc`:
```
sec/op: PoolSpikeRefusedDials +550.19% (p=0.000)
B/op: PoolSpikeRefusedDials +128.02% (p=0.000)
allocs/op: PoolSpikeRefusedDials +128.62% (p=0.000)
spike-ms: PoolSpikeRefusedDials +554.70% (p=0.000)
```

## Test Plan

Added in this PR:

- `transport/internal/connpool/backoff_test.go`
  - The schedule: `TestScaleUpBackoff` (1 s doubling to 30 s, jitter bounds) and `TestScaleUpBackoffNeverShrinksAsFailuresGrow`.
  - The bookkeeping: `TestNoteDialFailureStartsBackoff`, `TestNoteDialFailureInsideBackoffDoesNotLengthenIt`, `TestNoteDialFailureAfterBackoffLengthensIt`, `TestNoteDialSuccessEndsBackoff`, `TestNoteDialSuccessWithoutBackoffChangesNothing`.
  - The gate in the scaler: `TestScaler_TryScaleUpBacksOffAfterFailedDial`, `TestScaler_TryScaleUpDialsAgainOnceBackoffEnds`, `TestScaler_TryScaleUpGateAppliesToMinConnectionFill`, `TestScaler_MonitorFillIsNotGatedByBackoff`, `TestScaler_FillFailureStartsBackoff`.
  - Reuse still works while backing off: `TestHasReactivatableConn`, `TestScaler_BackoffStillReactivatesConnections`, `TestScaler_BackoffMinFillStillReactivates`, `TestScaler_BackoffWithNothingToReactivateStartsNoRound`, `TestScaler_ReactivateWhileBackingOffReportsMetrics`, `TestScaler_ReactivateWhileBackingOffWithNothingToReactivate`.
  - The regression: `TestScaler_TryScaleUpDialStormDuringOutage` (32 goroutines keep asking for a scale-up for 200 ms while every dial fails after a millisecond; exactly one failed dial is allowed, and `main` dials again after every failure).
  - A failed fill does not go on to dial for the load: `TestScaler_FailedFillDoesNotDialForTheLoad`; a round started during a backoff never dials for the load or for the minimum: `TestScaler_RoundStartedDuringBackoffNeverDialsForTheLoad`, `TestScaler_RoundDuringBackoffDoesNotDialToFillTheMinimum`.
  - The clock and the counter: `TestNoteDialFailureCountsFromPoolCreation` (a backoff is a point on the pool's own monotonic clock), `TestNoteDialFailureCountsEachBackoffOnce`.
- `transport/internal/connpool/engine_test.go`
  - `AddReadyConn`: publishes only once ready; a failed `Ready` closes the connection and does not publish it; a failed dial skips `Ready`; without a hook it is `AddConn`; `AddConn` and `Start` never call `Ready`; `Ready` gets a context bounded by the ready timeout and gives up when it takes too long; stopping the pool ends the wait, including when `Ready` returns successfully as the pool stops.
  - `TestConnsNeeded` (sizing, including cases that tell 69 streams per connection from 70 and from 60, and the rounding at exact multiples of 69).
  - What a round reports is what it did: `TestScaler_TryScaleUpLogsOnlyWhatHappened`, and `TestScaler_TryScaleUpReactivationAtMaxConnectionsIsNotBlocked` (a pool at `MaxConnections` that gets what it needs by reactivating a connection is not counted or logged as blocked).
  - The scaler: dials in parallel sized by the load; the dial count; reactivates before dialing and never more than needed; a partial failure counts as progress and a total failure backs off once; only ready connections are published; a failed `Ready` is a failed dial; min-fill waits for ready and gives up on a connection that never becomes ready; stopping during a parallel round waits for every dial; connections dialed after stop are closed; and `TestScaler_ParallelScaleUpNeverExceedsMaxConnections`, which hammers `TryScaleUp` from many goroutines while dials take time, with room for a few connections only.
- `transport/grpc/peer_ready_test.go`, with a real gRPC server: `TestWaitForConnReady`, `TestNewPeerWaitsForNewConnectionsToBeReady`, and end to end: the dials of one scale-up run at once; a connection the scaler adds is not in the pool until connected; under a real load every request is served by a ready connection while others connect; a destination that refuses new connections while old ones keep working costs no requests and is not redialed in a loop; stopping while connections are connecting does not wait for them.
- `transport/http/h2_scale_up_test.go`, with real h2c servers: `TestH2ScaleUpDialsInParallelSizedByLoad` and, against a listener that refuses connections, `TestH2ScaleUpBacksOffFromRefusedConnections` (one round of refused dials, then a backoff, every request still served, and the pool growing once dials work again). Both drive the pool's load with `pumpStreams`, which sets the number of requests in flight directly, so they do not depend on how many requests a wall-clock load keeps in flight.

How they were checked:

- On this commit on its own: every package builds (`internal/cover` excepted: it does not compile with the Go 1.26 toolchain used here, on `main` as well, because of its pinned `golang.org/x/tools`), `go vet ./transport/...` is clean (its `stdversion` check confirms nothing newer than Go 1.23 is used), and `go test ./transport/internal/connpool/... ./transport/grpc/... ./transport/http/...` passes. On the head of the stack, `go test ./transport/...` and a `-race` run of the three packages pass.
- The new tests were run 20 times under `-race` on the whole machine, and 10 times on two CPUs only (so goroutines wait for each other): all 59 tests passed 20 times in a row (grpc 7, http 2, connpool 50).
- Mutation check: with the scale-up backoff left permanently off, 17 of the 59 tests added here fail (`TestH2ScaleUpBacksOffFromRefusedConnections`, `TestNoteDialFailureStartsBackoff`, `TestNoteDialSuccessEndsBackoff`, `TestScaleUpRefusedConnectionsNeverReachRequests`, `TestScaler_BackoffStillReactivatesConnections`, `TestScaler_BackoffWithNothingToReactivateStartsNoRound`, `TestScaler_FailedFillDoesNotDialForTheLoad`, `TestScaler_FillFailureStartsBackoff`, `TestScaler_FillGivesUpWhenAConnectionNeverBecomesReady`, `TestScaler_MonitorFillIsNotGatedByBackoff`, `TestScaler_RoundDuringBackoffDoesNotDialToFillTheMinimum`, `TestScaler_RoundStartedDuringBackoffNeverDialsForTheLoad`, …).
- Mutation check: with scale-up reverted to one connection per trigger, published as soon as it is dialed, 21 of the 59 tests added here fail (`TestAddReadyConn_GivesUpWhenReadyTakesTooLong`, `TestAddReadyConn_PoolStopCancelsTheWait`, `TestAddReadyConn_PoolStoppedWhileReadyReturnsSuccessfully`, `TestAddReadyConn_PublishesOnlyOnceReady`, `TestAddReadyConn_ReadyContext`, `TestAddReadyConn_ReadyFailureClosesAndDoesNotPublish`, `TestConnsNeeded`, `TestH2ScaleUpBacksOffFromRefusedConnections`, `TestH2ScaleUpDialsInParallelSizedByLoad`, `TestScaleUpDialsConnectionsInParallel`, `TestScaleUpPublishesOnlyConnectedConnections`, `TestScaleUpRefusedConnectionsNeverReachRequests`, …).
- Mutation check: with a scale-up sized for 70 streams a connection instead of 69, 2 of the 59 tests added here fail (`TestConnsNeeded`, `TestScaler_TryScaleUpDialCount`).
- Mutation check: with a scale-up sized for the scale-down threshold (60 streams), 4 of the 59 tests added here fail (`TestConnsNeeded`, `TestScaler_TryScaleUpDialCount`, `TestScaler_TryScaleUpPublishesOnlyReadyConnections`, `TestScaler_TryScaleUpReactivatesBeforeDialing`).
- Mutation check: with no cap on the number of parallel dials, 7 of the 59 tests added here fail (`TestScaler_ConnectionsDialedAfterStopAreClosed`, `TestScaler_StopDuringAParallelRoundWaitsForEveryDial`, `TestScaler_TryScaleUpDialCount`, `TestScaler_TryScaleUpDialsInParallelSizedByLoad`, `TestScaler_TryScaleUpLogsOnlyWhatHappened`, `TestScaler_TryScaleUpPartialFailureCountsAsProgress`, `TestScaler_TryScaleUpTotalFailureBacksOffOnce`).
- Mutation check: with the backoff measured on the wall clock, 2 of the 59 tests added here fail (`TestNoteDialFailureCountsFromPoolCreation`, `TestNoteDialFailureStartsBackoff`).
- Mutation check: with a round whose min-fill dial failed going on to dial for the load, 1 of the 59 tests added here fail (`TestScaler_FailedFillDoesNotDialForTheLoad`).
- Mutation check: with a round that starts during a backoff going on to fill the minimum by dialing, 1 of the 59 tests added here fail (`TestScaler_RoundDuringBackoffDoesNotDialToFillTheMinimum`).
- Mutation check: with backoffs not counted, 1 of the 59 tests added here fail (`TestNoteDialFailureCountsEachBackoffOnce`).
- **Mutation sweep.** Each statement this commit adds to production code was changed mechanically, one change at a time (a comparison or boolean operator flipped, an `if` condition forced true or false, a call, an assignment, an increment or a bare `return` deleted, a returned `true` or `false` flipped; log calls left alone), and the tests of the file's package (for `connpool`, also those of the gRPC and HTTP transports) were run on each change. That is 151 changes; 11 do not compile, and the tests fail on 133 of the other 140. As a control, 8 unchanged copies went through the same runs, and all of them passed. 7 survive, and they make no difference to what the code does:
  - `internal/connpool/backoff.go:45`: `<` changed to `<=` in `d < maxScaleUpBackoff`. The doubled delay is 1, 2, 4, 8, 16, 32 s and never exactly the 30 s cap.
  - `internal/connpool/backoff.go:61`: `<` changed to `<=` in `p.backoffNow() < retryAfter`. Differs only when the clock reads exactly the retry time, to the nanosecond.
  - `internal/connpool/backoff.go:75`: `>` changed to `>=` in `retryAfter > now`. Differs only when the clock reads exactly the retry time, to the nanosecond.
  - `internal/connpool/backoff.go:88`: the condition `p.retryAfterNano.Load() == 0` forced to `false`. A fast path: the two stores it skips write zero over zero.
  - `internal/connpool/backoff.go:89`: `return` deleted. A fast path: the two stores it skips write zero over zero.
  - `internal/connpool/scaler.go:227`: `>` changed to `>=` in `cfg.MaxConnections > 0`. A line that was already there: it differs only for MaxConnections of 0, which config validation rejects.
  - `internal/connpool/scaler.go:570`: the condition `n == 1` forced to `false`. A single dial runs on the caller's goroutine instead of one more goroutine, with the same result.
- Lint: `gofmt -s`, `goimports`, `go vet`, `golint`, `staticcheck` and `errcheck -ignoretests` report nothing in the three packages.
- CI's benchmark run replayed on 4-CPU slices (the trees rotated over six slices, as in PR 1), `main` vs this PR, and PR 1 vs this PR (as CI will see it once PR 1 has landed):

**CI regression rule: no row flagged.** (289 rows compared, 17 changed significantly)

<details><summary>CI benchmark replay, main vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `CreateRequest/no_headers` | sec/op | 369.0n | 339.1n | -8.12% (p=0.004 n=6) |
| `FromHTTPHeadersCapacity/small/default/scan` | sec/op | 687.8n | 660.4n | -3.98% (p=0.041 n=6) |
| `FromHTTPHeadersCapacity/typical/case-mapping/before-system-pop` | sec/op | 3.026µ | 3.162µ | +4.50% (p=0.041 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | sec/op | 34.36µ | 32.44µ | -5.58% (p=0.015 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | B/s | 28.42Mi | 30.10Mi | +5.91% (p=0.015 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | B/op | 8.007Ki | 7.587Ki | -5.24% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | allocs/op | 96.00 | 90.00 | -6.25% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=true` | sec/op | 33.18µ | 30.93µ | -6.78% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=true` | B/s | 29.44Mi | 31.57Mi | +7.26% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=true` | B/op | 7.768Ki | 7.582Ki | -2.39% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=true` | allocs/op | 93.00 | 90.00 | -3.23% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/op | 7.592Ki | 7.598Ki | +0.08% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=true` | B/op | 7.602Ki | 7.598Ki | -0.05% (p=0.013 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | server-reads/op | 4.913 | 4.769 | -2.93% (p=0.041 n=6) |
| `H2ConnectionContention/conns=1` | mutex-wait-sec/op | 47.61µ | 51.34µ | +7.85% (p=0.041 n=6) |
| `HandlerCreateSpan/noop-pointer` | sec/op | 28.35n | 26.55n | -6.35% (p=0.026 n=6) |
| `HandlerCreateSpan/recording` | sec/op | 1.064µ | 1.015µ | -4.56% (p=0.026 n=6) |

</details>

(The noise floor is in PR 1: `main` against PR 1, which has the same production code, changes 15 of 289 rows at p ≤ 0.05, none by more than 8.0%.)

**CI regression rule: no row flagged.** (352 rows compared, 9 changed significantly)

<details><summary>CI benchmark replay, PR 1 vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `CreateRequest/no_headers` | sec/op | 368.3n | 339.1n | -7.94% (p=0.002 n=6) |
| `H2ConnectionContention/conns=8` | sec/op | 5.052µ | 4.759µ | -5.80% (p=0.015 n=6) |
| `H2PoolSteadyState/callers=256` | sec/op | 8.174µ | 8.101µ | -0.90% (p=0.037 n=6) |
| `PickConn/conns=16` | sec/op | 56.00n | 57.37n | +2.46% (p=0.009 n=6) |
| `PoolSteadyState/callers=256` | B/op | 14.30Ki | 14.30Ki | +0.01% (p=0.045 n=6) |
| `RetainPeerParallel` | sec/op | 95.63n | 97.99n | +2.47% (p=0.041 n=6) |
| `TryScaleUpSaturated/conns=1` | sec/op | 96.94n | 87.79n | -9.44% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=16` | sec/op | 97.64n | 93.21n | -4.54% (p=0.006 n=6) |
| `TryScaleUpSaturated/conns=50` | sec/op | 85.73n | 79.04n | -7.80% (p=0.002 n=6) |

</details>

- Contended micro-benchmarks and steady-state calls, 6 interleaved rounds of every tree of the stack on the whole machine (before = PR 1, after = this PR):

**Cost per request, fake connections**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PickConn/conns=1` | sec/op | 64.61n | 64.03n | ~ (p=0.699 n=6) |
| `PickConn/conns=16` | sec/op | 137.9n | 140.6n | ~ (p=0.240 n=6) |
| `PickConn/conns=4` | sec/op | 116.6n | 121.8n | ~ (p=0.240 n=6) |
| `PickConn/conns=50` | sec/op | 126.5n | 129.5n | ~ (p=0.394 n=6) |
| `TryScaleUpIdle/conns=16` | sec/op | 192.8n | 187.1n | -2.98% (p=0.026 n=6) |
| `TryScaleUpIdle/conns=4` | sec/op | 162.8n | 162.8n | ~ (p=1.000 n=6) |
| `TryScaleUpIdle/conns=50` | sec/op | 192.4n | 196.5n | ~ (p=0.132 n=6) |
| `TryScaleUpSaturated/conns=1` | sec/op | 189.6n | 189.3n | ~ (p=0.818 n=6) |
| `TryScaleUpSaturated/conns=16` | sec/op | 214.8n | 195.8n | -8.89% (p=0.041 n=6) |
| `TryScaleUpSaturated/conns=4` | sec/op | 186.6n | 170.1n | ~ (p=0.132 n=6) |
| `TryScaleUpSaturated/conns=50` | sec/op | 205.5n | 203.8n | ~ (p=0.818 n=6) |

<details><summary>Interleaved runs, rows that changed: `transport/internal/connpool` (2 changed, 31 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `TryScaleUpIdle/conns=16` | sec/op | 192.8n | 187.1n | -2.98% (p=0.026 n=6) |
| `TryScaleUpSaturated/conns=16` | sec/op | 214.8n | 195.8n | -8.89% (p=0.041 n=6) |

</details>

<details><summary>Interleaved runs, rows that changed: `transport/grpc` (0 changed, 15 unchanged)</summary>

_No row changed significantly._

</details>

<details><summary>Interleaved runs, rows that changed: `transport/http` scenarios (1 changed, 14 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolSteadyState/callers=256` | B/op | 11.80Ki | 11.83Ki | +0.19% (p=0.017 n=6) |

</details>

<details><summary>Interleaved runs, rows that changed: `transport/http` existing benchmarks (8 changed, 92 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=false` | sec/op | 59.91µ | 61.09µ | +1.97% (p=0.009 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=false` | B/s | 521.6Mi | 511.5Mi | -1.93% (p=0.009 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=false` | server-writes/op | 5.084 | 5.090 | +0.11% (p=0.048 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | B/op | 8.713Ki | 8.749Ki | +0.40% (p=0.041 n=6) |
| `H2ConnectionContention/conns=1` | sec/op | 1.676µ | 1.584µ | -5.46% (p=0.004 n=6) |
| `H2ConnectionContention/conns=2` | sec/op | 1.630µ | 1.551µ | -4.85% (p=0.002 n=6) |
| `H2ConnectionContention/conns=2` | mutex-wait-sec/op | 93.73µ | 73.27µ | -21.82% (p=0.004 n=6) |
| `H2ConnectionContention/conns=8` | sec/op | 1.702µ | 1.644µ | -3.41% (p=0.024 n=6) |

</details>

No row is slower with statistical significance, with one exception that has nothing to do with the pool: `H2CConnectionReads/bytes=32768/parallel=false/buffered=false` reads 2.0% slower (p=0.009), while the other seven rows of that benchmark do not move. `TryScaleUpIdle/conns=16` is 3% lower and `TryScaleUpSaturated/conns=16` 9% lower, and `H2ConnectionContention` 3–5% lower at three of its four sizes; I do not read any of that as a gain. With 96 goroutines contending on the pool's counters and its scale-up flag, the micro-benchmark rows depend on how a build happens to lay out its memory, and `TryScaleUpSaturated/conns=1`, which runs the same code, is the same on both (189.6 ns on `main`, 189.3 ns here). One run of the six of this PR reads 136 ns on that row where every other run of every tree reads 168–201 ns, so a single run of it would mislead.

## Risk

[ ]Low
[x]Medium
[ ]High

### Reason:
This changes the core scaling path of both transports: how many connections a scale-up adds, and, for gRPC, when a new connection becomes visible to requests. It is bounded: at most 8 connections per round, never beyond `MaxConnections`, one round at a time, and the number of connections a given load settles at is the one it settles at today. When dials fail the pool dials less, never more, and keeps serving from the connections it has (including reactivating idle or draining ones). Startup (`Pool.Start`), the first connection and the HTTP/2 publishing of new connections are unchanged. The trade-offs are called out above: several connections can be dialed at once, a gRPC connection that does not connect within 5 s is dropped and redialed instead of being kept while it connects, a burst that arrives while a gRPC connection connects is served by the existing connections only, and a destination that recovers is re-dialed only when the backoff ends, up to 37.5 s after the last failed round.

RELEASE NOTES:
Connection pools (gRPC and HTTP/2) now size a scale-up from the load and dial the connections in parallel (at most 8 at a time), so an HTTP/2 pool that is far under capacity catches up in a few connect times instead of one per connection, and back off from dialing (1 s doubling to 30 s, with jitter) after failed dials instead of redialing on every request while a destination refuses connections. gRPC connections added by a scale-up are used only once they are connected. New metric `<prefix>_scale_up_backoffs_total`; `<prefix>_dial_failures_total` now also counts a gRPC connection that was dialed but did not become ready in time.
