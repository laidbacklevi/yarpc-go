## Description

A scale-up adds one connection per trigger, and three things follow from that:

- **Slow ramp.** For HTTP/2, each dial also holds the scale-up slot until it finishes, so a pool that is far under capacity needs one connect time per connection to catch up.
- **gRPC connections that cannot serve yet.** A connection is added as soon as `grpc.Dial` returns, while it is still connecting, so the next requests can be routed to a connection that cannot carry them yet, or never will.
- **Dial storms.** When a dial fails, the next request over the scale-up threshold starts another one, for as long as the load lasts. A destination that refuses connections is dialed as fast as the dials fail: **426 dials in 400 ms from one pool** in the regression test added here.

### What changes

- **Sizing.** A scale-up is sized from the requests in flight: enough connections that the least loaded one ends up below the scale-up threshold, which is the size the pool reaches today by adding one connection per trigger, so **the pool a given load settles at does not change**; it gets there in one step instead of many. With the default configuration that is 69 streams per connection (a connection asks for another at 70 of 100). A load that is just over the threshold still adds exactly one connection, as before.
- **Parallel dials.** Idle connections are reused first; the rest are dialed in parallel, at most 8 at a time and never beyond `MaxConnections`. The scale-up slot is held until the whole batch has finished, so scale-ups still do not overlap.
- **Publish when ready.** `Pool.Ready` is an optional hook that waits until a dialed connection can carry requests. `Pool.AddReadyConn` publishes a connection only once `Ready` has succeeded; otherwise it closes the connection and counts a failed dial. The scaler and the min-connections fill use it. `AddConn` is unchanged and publishes at once, and `Pool.Start` still uses it, so startup does not block. `Ready` gets 5 s.
- **gRPC `Ready`.** `waitForConnReady` waits for the channel to be connected, and gives up on a connection whose attempt failed (`TRANSIENT_FAILURE`) rather than leaving it in the pool to grpc-go's own retries: the pool dials again, after its backoff.
- **HTTP/2 sets no `Ready` hook**: its connections are published as soon as they are dialed, as today, with no extra round trip before first use. It gets the sizing and the parallel dials.
- **Backoff.** After a failed round of dials, `TryScaleUp` stays away from dialing. The backoff starts at 1 s, doubles with every further failed round up to 30 s, is spread by ±25% so pools that failed together do not retry together, and ends with the first dial that succeeds. Failures within one round (the min-fill and the scale-up dial of a single `TryScaleUp`, or the dials of one parallel batch) count once, and a round in which at least one dial succeeded is not a failure.
- **Only dialing is paused.** A round that starts during a backoff still reactivates an idle or draining connection if there is one, which dials nothing and keeps working when the destination refuses new connections but still serves the ones the pool has. The monitor's own min-fill is not held back: it runs once per monitor interval already.
- **Cost while nothing fails is unchanged:** the backoff gate is checked after the existing "does the pool need to grow" test and costs one atomic load.
- `connCount` is now adjusted by one per connection added or removed instead of being set from the slice length, because connections are now added concurrently.

### Stack

This is part 2 of 5. The PRs are stacked as commits on a chain of branches, so until the earlier one lands the diff also shows its commit: review only the last commit (`21510eff`); the first is the benchmarks PR.

| # | PR | Branch | Change |
|---|---|---|---|
| 1 | _(to be opened)_ | `saurabhnegi/pool-1-benchmarks` (`7ef08549`) | Benchmarks for the pool (no production change) |
| **2** | **_(to be opened)_** | `saurabhnegi/pool-2-scale-up` (`21510eff`) | **Scale up in parallel; back off from failed dials** |
| 3 | _(to be opened)_ | `saurabhnegi/pool-3-grpc-ready` (`e776b980`) | gRPC: send requests to connections that are ready |
| 4 | _(to be opened)_ | `saurabhnegi/pool-4-h2-first-dial` (`41ac0379`) | HTTP/2: share the first dial; honor request deadlines while it runs |
| 5 | _(to be opened)_ | `saurabhnegi/pool-5-h2-conn-lifecycle` (`180405c0`) | HTTP/2: let a closing connection finish its requests; probe a silent one |

Suggested reading order: `connpool/scaler.go` (`TryScaleUp`, `connsNeeded`, `dialConns`), `connpool/backoff.go`, `connpool/pool.go` (`AddReadyConn`, `publish`), then `grpc/peer.go` (`waitForConnReady`).

### Behavior changes

- A scale-up can add several connections at once (at most 8 per round) when the load calls for them, instead of one per trigger. They are dialed together, so a destination sees up to 8 new connections at the same moment, only while the load is that far over capacity.
- After a failed round of dials, request-triggered scale-up does not dial again for about 1 s (0.75–1.25 s), then 2 s, 4 s, … up to about 30 s while dials keep failing. The one trade-off is that a destination that recovers is re-dialed after up to about 30 s of backoff instead of at once; a pool below its minimum still refills on the monitor's normal interval.
- gRPC: a connection the scaler adds is not visible to requests until it is connected, so requests stay on the connections that can serve them while new ones connect. One that has not connected within 5 s, or whose attempt fails, is closed and counted as a failed dial. A gRPC scale-up can therefore now fail, and the backoff applies to it too.
- The cost of that: a burst that arrives within the time a new connection takes to connect is served by the connections that exist, where `main` queued part of it on the connecting one. With connects that are nearly instant (loopback) that makes the burst take longer (+6% to +9% for 400 callers, see Benchmarks); with a 20 ms handshake the scenario does not differ.
- Nothing else changes while dials succeed.

Existing tests: one comment in a gRPC test helper changed (it mirrors `newPeer`'s wiring and now says it leaves `Ready` unset). No assertion changed.

### Benchmarks

Before = PR 1 (`main` plus the benchmarks), after = this PR; same harness, same machine, 10 runs each, medians; `benchstat` prints the change only where the difference is significant (p ≤ 0.05) and `~` where it is not.

**Pool growing under load, fake connections (`ScaleUpRamp`: a pool of one connection hit by 600 callers; ramp-ms = time to have 9 connections)**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ScaleUpRamp/connect=0s` | ramp-ms | 5.588 | 3.920 | -29.84% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | dials | 9.000 | 9.000 | ~ (p=1.000 n=10) |
| `ScaleUpRamp/connect=0s` | sec/op | 10.859m | 8.912m | -17.94% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | allocs/op | 1.345k | 1.351k | +0.45% (p=0.001 n=10) |
| `ScaleUpRamp/connect=25ms` | ramp-ms | 216.35 | 53.96 | -75.06% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | dials | 9.000 | 9.000 | ~ (p=1.000 n=10) |
| `ScaleUpRamp/connect=25ms` | sec/op | 220.60m | 58.31m | -73.57% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | allocs/op | 1.365k | 1.367k | ~ (p=0.540 n=10) |
| `ScaleUpRamp/connect=5ms` | ramp-ms | 49.80 | 12.48 | -74.93% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | dials | 9.000 | 9.000 | ~ (p=1.000 n=10) |
| `ScaleUpRamp/connect=5ms` | sec/op | 54.70m | 17.30m | -68.38% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | allocs/op | 1.368k | 1.367k | -0.11% (p=0.012 n=10) |

**`ScaleUpFailingDials`: every dial fails under load for 400 ms (fake connections)**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ScaleUpFailingDials` | dial-attempts | 77.000 | 1.333 | -98.27% (p=0.000 n=10) |
| `ScaleUpFailingDials` | sec/op | 403.1m | 403.8m | ~ (p=0.218 n=10) |
| `ScaleUpFailingDials` | B/op | 61.42Ki | 30.72Ki | -49.99% (p=0.000 n=10) |
| `ScaleUpFailingDials` | allocs/op | 894.5 | 440.0 | -50.81% (p=0.000 n=10) |

**gRPC, real server**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolColdStart/handshake=20ms/burst=1` | burst-ms | 20.53 | 20.54 | ~ (p=0.613 n=10) |
| `PoolColdStart/handshake=20ms/burst=1` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `PoolColdStart/handshake=20ms/burst=64` | burst-ms | 21.71 | 21.62 | ~ (p=0.197 n=10) |
| `PoolColdStart/handshake=20ms/burst=64` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `PoolRamp/handshake=0s` | ramp-ms | 25.83 | 18.42 | -28.67% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | dials | 8.000 | 8.000 | ~ (p=1.000 n=10) |
| `PoolRamp/handshake=20ms` | ramp-ms | 59.58 | 50.51 | -15.22% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | dials | 8.000 | 8.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=0s` | spike-ms | 137.0 | 145.1 | +5.91% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=0s` | extra-dials | 5.000 | 5.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=0s` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=20ms` | spike-ms | 150.9 | 152.6 | +1.06% (p=0.045 n=10) |
| `PoolSpike/handshake=20ms` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=20ms` | extra-dials | 5.000 | 5.000 | ~ (p=1.000 n=10) |
| `PoolSpike/handshake=20ms` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `PoolSpikeRefusedDials` | spike-ms | 63.98 | 423.45 | +561.90% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | conns | 2.711 | 1.000 | -63.11% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | extra-dials | 1.711 | 1.000 | -41.55% (p=0.004 n=10) |
| `PoolSpikeRefusedDials` | err/op | 877.2m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolSteadyState/callers=256` | conns | 4.000 | 4.000 | ~ (p=1.000 n=10) |
| `PoolSteadyState/callers=256` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |

**HTTP/2, real server**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolRamp/connect=0s` | ramp-ms | 15.695 | 9.055 | -42.31% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | dials | 8.000 | 8.000 | ~ (p=1.000 n=10) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 174.55 | 46.86 | -73.15% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | dials | 8.000 | 8.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/connect=20ms` | spike-ms | 148.4 | 147.4 | -0.74% (p=0.003 n=10) |
| `H2PoolSpike/connect=20ms` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/connect=20ms` | extra-dials | 5.000 | 5.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/connect=20ms` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/handshake=20ms` | spike-ms | 185.8 | 128.8 | -30.71% (p=0.005 n=10) |
| `H2PoolSpike/handshake=20ms` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/handshake=20ms` | extra-dials | 5.000 | 5.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/handshake=20ms` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/instant` | spike-ms | 129.3 | 131.4 | +1.66% (p=0.041 n=10) |
| `H2PoolSpike/instant` | conns | 6.000 | 6.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/instant` | extra-dials | 5.000 | 5.000 | ~ (p=1.000 n=10) |
| `H2PoolSpike/instant` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSpikeRefusedDials` | spike-ms | 413.9 | 413.2 | ~ (p=0.210 n=10) |
| `H2PoolSpikeRefusedDials` | conns | 1.000 | 1.000 | ~ (p=1.000 n=10) |
| `H2PoolSpikeRefusedDials` | extra-dials | 667.350 | 1.667 | -99.75% (p=0.000 n=10) |
| `H2PoolSpikeRefusedDials` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=256` | conns | 4.000 | 4.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=256` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |

The scenario rows that differ, repeated with every tree of the stack run in rotating order, 8 rounds on the whole machine (before = PR 1, which has `main`'s production code):

**gRPC, interleaved runs**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolRamp/handshake=0s` | ramp-ms | 28.21 | 20.04 | -28.97% (p=0.000 n=8) |
| `PoolRamp/handshake=0s` | sec/op | 36.68m | 45.63m | +24.39% (p=0.000 n=8) |
| `PoolRamp/handshake=20ms` | ramp-ms | 60.88 | 50.51 | -17.04% (p=0.000 n=8) |
| `PoolRamp/handshake=20ms` | sec/op | 69.26m | 66.27m | -4.32% (p=0.002 n=8) |
| `PoolSpike/handshake=0s` | spike-ms | 137.7 | 150.8 | +9.52% (p=0.000 n=8) |
| `PoolSpike/handshake=0s` | sec/op | 138.4m | 151.4m | +9.42% (p=0.000 n=8) |
| `PoolSpike/handshake=20ms` | spike-ms | 153.6 | 155.5 | ~ (p=0.123 n=8) |
| `PoolSpike/handshake=20ms` | sec/op | 154.3m | 156.5m | ~ (p=0.105 n=8) |

**HTTP/2, interleaved runs**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolRamp/connect=0s` | ramp-ms | 15.730 | 8.088 | -48.58% (p=0.000 n=8) |
| `H2PoolRamp/connect=0s` | sec/op | 22.59m | 19.19m | -15.07% (p=0.000 n=8) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 175.45 | 47.09 | -73.16% (p=0.000 n=8) |
| `H2PoolRamp/connect=20ms` | sec/op | 182.62m | 59.82m | -67.24% (p=0.000 n=8) |
| `H2PoolSpike/connect=20ms` | spike-ms | 146.9 | 146.2 | -0.44% (p=0.006 n=8) |
| `H2PoolSpike/connect=20ms` | sec/op | 147.4m | 146.8m | -0.40% (p=0.007 n=8) |
| `H2PoolSpike/handshake=20ms` | spike-ms | 131.0 | 128.3 | ~ (p=0.099 n=8) |
| `H2PoolSpike/handshake=20ms` | sec/op | 131.5m | 128.8m | ~ (p=0.105 n=8) |
| `H2PoolSpike/instant` | spike-ms | 127.8 | 128.4 | ~ (p=1.000 n=8) |
| `H2PoolSpike/instant` | sec/op | 128.3m | 128.8m | ~ (p=1.000 n=8) |

What the tables show:

- **Where a pool settles does not move.** `conns` is 4 at 256 callers and 6 after a 400-caller spike, with 5 extra dials, for both transports, as on `main`.
- **HTTP/2 catches up faster.** `H2PoolRamp` has 9 connections in 47 ms instead of 175 ms with 20 ms connects (−73%), and in 8 ms instead of 16 ms with instant connects. With fake connections, `ScaleUpRamp` takes 54 ms instead of 216 ms at 25 ms connect time, with the same 9 dials.
- **gRPC gains less on the ramp** (`PoolRamp` `ramp-ms`: −29% with an instant handshake, −17% with 20 ms), because its dials never held the scale-up slot: what is left to gain there is the sizing. For gRPC the point of this PR is the next item.
- **Dial storms stop.** While every dial fails, `ScaleUpFailingDials` makes 1.3 dial attempts in 400 ms instead of 77, and `H2PoolSpikeRefusedDials` 1.7 extra dials instead of 667 (every call still succeeds).
- **gRPC against a destination that refuses new connections** (`PoolSpikeRefusedDials`): no call fails any more (`err/op` 0.88 → 0). `sec/op` goes from 65 ms to 424 ms because the calls that used to fail at once, on connections that had never connected, now wait for the one connection that serves and carries the whole spike. That is the change working, not a slowdown.
- **Warm pools.** The collapsed lists below show the steady-state rows 2–9% slower for this PR in the sequential runs (`PoolSteadyState/callers=1` and `256`, `H2PoolSteadyState/callers=1` and `32`). This PR does not change what a request does on a warm pool, the same code run twice in sequence moves those rows by up to ±5%, and in the interleaved runs, which alternate the builds, no gRPC or HTTP/2 row changes significantly (see the interleaved lists under the Test Plan).
- **A tail that is gone.** On `main`, 13 of 28 runs of `H2PoolSpike/handshake=20ms` (three separate sets of runs) took between 235 ms and 1.1 s instead of the usual 130 ms; none of the 72 runs of this PR and the ones after it took more than 136 ms. That is why the median of this row, which `benchstat` compares, is 31% lower in the table above.

**Two gRPC rows with an instant handshake take longer, and both come from the same change.** A connection the scaler adds is no longer used until it is connected, where `main` used it from the moment it was dialed: calls that arrive while it connects now queue on the connections that exist, instead of on the new one.

- `PoolSpike/handshake=0s` (400 callers calling within a few milliseconds): **+6% in the sequential run above, +9% interleaved** (138 → 151 ms, p < 0.001). Sampling the pool every millisecond during one run shows why. On `main` the second connection is published after 5 ms, while the callers are still arriving, and about 150 of the first 400 calls queue on it as it connects (streams per connection `[252 148 0]` at 7 ms). Here it is published after 8 ms, when all 400 calls have already been sent to the one warm connection (`[400 0]`), which serves them in four rounds of the 20 ms hold. The effect is about as large as the time a connection takes to become ready: with a 20 ms handshake the same scenario is +1% in the sequential run and not significantly different interleaved.
- `PoolRamp/handshake=0s`: `ramp-ms` (time to 9 connected connections) is 29% lower but `sec/op`, which also includes stopping the 600 callers and waiting for the calls they have in flight, is 24% higher (36.7 → 45.6 ms). Timing the phases of an iteration (a scratch patch that is not in this PR; 10 runs each): the ramp takes 27.8 → 19.1 ms and the wait for the calls in flight 7.5 → 26.8 ms. When the ninth connection is ready, `main` has the 600 calls spread over its connections (mostly 60–80 streams each), because it sent calls to each connection as it was dialed. Here 500 are still queued behind the 100-stream limit of the warm connection, 100 are on the second, and the other seven have none, since the calls had all been sent before those were connected. With a 20 ms handshake `sec/op` is 4% lower.

So `ramp-ms` for gRPC counts connected connections, and `main` had load on its connections earlier than it had them connected. The cost is what keeps calls off connections that fail (88% of calls failed in `PoolSpikeRefusedDials`) or hang, and it is largest when connecting takes about as long as the burst takes to arrive, which is not the case with real connects.

<details><summary>Changed rows, before = PR 1 (`main`): `transport/internal/connpool` (13 changed, 6 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ScaleUpFailingDials` | dial-attempts | 77.000 | 1.333 | -98.27% (p=0.000 n=10) |
| `ScaleUpFailingDials` | B/op | 61.42Ki | 30.72Ki | -49.99% (p=0.000 n=10) |
| `ScaleUpFailingDials` | allocs/op | 894.5 | 440.0 | -50.81% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | sec/op | 10.859m | 8.912m | -17.94% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | ramp-ms | 5.588 | 3.920 | -29.84% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | allocs/op | 1.345k | 1.351k | +0.45% (p=0.001 n=10) |
| `ScaleUpRamp/connect=25ms` | sec/op | 220.60m | 58.31m | -73.57% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | ramp-ms | 216.35 | 53.96 | -75.06% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | B/op | 95.55Ki | 94.70Ki | -0.89% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | sec/op | 54.70m | 17.30m | -68.38% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | ramp-ms | 49.80 | 12.48 | -74.93% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | B/op | 95.58Ki | 94.62Ki | -1.00% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | allocs/op | 1.368k | 1.367k | -0.11% (p=0.012 n=10) |

</details>

<details><summary>Changed rows, before = PR 1 (`main`): `transport/grpc` (31 changed, 39 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolBrokenConnection` | sec/op | 3.761m | 3.832m | +1.88% (p=0.000 n=10) |
| `PoolBrokenConnection` | B/op | 1.852Mi | 1.857Mi | +0.27% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | sec/op | 322.8µ | 331.2µ | +2.59% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | burst-ms | 214.6m | 220.3m | +2.70% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | B/op | 202.4Ki | 202.2Ki | -0.07% (p=0.005 n=10) |
| `PoolColdStart/handshake=0s/burst=64` | sec/op | 1.768m | 1.816m | +2.70% (p=0.029 n=10) |
| `PoolColdStart/handshake=0s/burst=64` | burst-ms | 1.543 | 1.587 | +2.88% (p=0.023 n=10) |
| `PoolRamp/handshake=0s` | sec/op | 33.22m | 40.08m | +20.64% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | ramp-ms | 25.83 | 18.42 | -28.67% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | B/op | 26.50Mi | 15.97Mi | -39.72% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | allocs/op | 394.4k | 230.9k | -41.45% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | ramp-ms | 59.58 | 50.51 | -15.22% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | B/op | 41.82Mi | 26.42Mi | -36.82% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | allocs/op | 637.1k | 398.6k | -37.43% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | sec/op | 137.7m | 146.0m | +6.01% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | spike-ms | 137.0 | 145.1 | +5.91% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | B/op | 31.13Mi | 31.35Mi | +0.71% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | allocs/op | 478.0k | 480.6k | +0.55% (p=0.000 n=10) |
| `PoolSpike/handshake=20ms` | sec/op | 151.8m | 153.8m | +1.30% (p=0.029 n=10) |
| `PoolSpike/handshake=20ms` | spike-ms | 150.9 | 152.6 | +1.06% (p=0.045 n=10) |
| `PoolSpike/handshake=20ms` | B/op | 31.19Mi | 31.38Mi | +0.60% (p=0.005 n=10) |
| `PoolSpike/handshake=20ms` | allocs/op | 477.5k | 480.3k | +0.59% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | sec/op | 64.61m | 424.26m | +556.64% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | conns | 2.711 | 1.000 | -63.11% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | err/op | 877.2m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | extra-dials | 1.711 | 1.000 | -41.55% (p=0.004 n=10) |
| `PoolSpikeRefusedDials` | spike-ms | 63.98 | 423.45 | +561.90% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | B/op | 12.97Mi | 29.67Mi | +128.70% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | allocs/op | 206.0k | 471.8k | +128.99% (p=0.000 n=10) |
| `PoolSteadyState/callers=1` | sec/op | 41.69µ | 42.63µ | +2.27% (p=0.009 n=10) |
| `PoolSteadyState/callers=256` | sec/op | 7.909µ | 8.360µ | +5.70% (p=0.000 n=10) |

</details>

<details><summary>Changed rows, before = PR 1 (`main`): `transport/http` scenarios (32 changed, 64 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/connect=20ms/burst=64` | sec/op | 21.77m | 22.18m | +1.88% (p=0.000 n=10) |
| `H2PoolColdStart/connect=20ms/burst=64` | burst-ms | 21.73 | 22.12 | +1.79% (p=0.000 n=10) |
| `H2PoolColdStart/instant/burst=64` | sec/op | 1.214m | 1.341m | +10.51% (p=0.001 n=10) |
| `H2PoolColdStart/instant/burst=64` | burst-ms | 1.174 | 1.298 | +10.56% (p=0.001 n=10) |
| `H2PoolColdStartDeadline` | sec/op | 101.3m | 101.5m | +0.22% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | overshoot-ms | 71.07 | 71.27 | +0.27% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | B/op | 338.5Ki | 337.4Ki | -0.32% (p=0.029 n=10) |
| `H2PoolHalfOpen` | sec/op | 6.040 | 6.042 | +0.05% (p=0.000 n=10) |
| `H2PoolHalfOpen` | recover-ms | 6.040k | 6.042k | +0.04% (p=0.001 n=10) |
| `H2PoolHungListener` | sec/op | 644.7m | 646.6m | +0.30% (p=0.011 n=10) |
| `H2PoolHungListener` | spike-ms | 644.1 | 645.8 | +0.26% (p=0.011 n=10) |
| `H2PoolRamp/connect=0s` | sec/op | 22.18m | 19.18m | -13.51% (p=0.002 n=10) |
| `H2PoolRamp/connect=0s` | ramp-ms | 15.695 | 9.055 | -42.31% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | B/op | 16.24Mi | 11.64Mi | -28.30% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | allocs/op | 182.4k | 130.6k | -28.42% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | sec/op | 180.54m | 59.29m | -67.16% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 174.55 | 46.86 | -73.15% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | B/op | 139.41Mi | 21.01Mi | -84.93% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | allocs/op | 1612.3k | 239.9k | -85.12% (p=0.000 n=10) |
| `H2PoolServerStreamLimit` | allocs/op | 260.9k | 262.1k | +0.49% (p=0.011 n=10) |
| `H2PoolSpike/connect=20ms` | sec/op | 148.9m | 147.8m | -0.69% (p=0.005 n=10) |
| `H2PoolSpike/connect=20ms` | spike-ms | 148.4 | 147.4 | -0.74% (p=0.003 n=10) |
| `H2PoolSpike/connect=20ms` | B/op | 22.99Mi | 22.92Mi | -0.29% (p=0.043 n=10) |
| `H2PoolSpike/handshake=20ms` | sec/op | 186.2m | 129.3m | -30.60% (p=0.005 n=10) |
| `H2PoolSpike/handshake=20ms` | spike-ms | 185.8 | 128.8 | -30.71% (p=0.005 n=10) |
| `H2PoolSpike/instant` | sec/op | 129.7m | 131.9m | +1.69% (p=0.043 n=10) |
| `H2PoolSpike/instant` | spike-ms | 129.3 | 131.4 | +1.66% (p=0.041 n=10) |
| `H2PoolSpikeRefusedDials` | extra-dials | 667.350 | 1.667 | -99.75% (p=0.000 n=10) |
| `H2PoolSpikeRefusedDials` | B/op | 23.15Mi | 22.75Mi | -1.72% (p=0.029 n=10) |
| `H2PoolSpikeRefusedDials` | allocs/op | 257.1k | 254.1k | -1.15% (p=0.000 n=10) |
| `H2PoolSteadyState/callers=1` | sec/op | 39.32µ | 42.74µ | +8.69% (p=0.000 n=10) |
| `H2PoolSteadyState/callers=32` | sec/op | 20.31µ | 21.34µ | +5.05% (p=0.001 n=10) |

</details>

<details><summary>Interleaved scenario runs, rows that changed, before = PR 1 (`main`): `transport/grpc` (17 changed, 27 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolColdStart/handshake=0s/burst=64` | allocs/op | 15.82k | 15.82k | -0.01% (p=0.019 n=8) |
| `PoolColdStart/handshake=20ms/burst=64` | B/op | 1.266Mi | 1.259Mi | -0.60% (p=0.015 n=8) |
| `PoolColdStart/handshake=20ms/burst=64` | allocs/op | 15.82k | 15.81k | -0.02% (p=0.040 n=8) |
| `PoolRamp/handshake=0s` | sec/op | 36.68m | 45.63m | +24.39% (p=0.000 n=8) |
| `PoolRamp/handshake=0s` | ramp-ms | 28.21 | 20.04 | -28.97% (p=0.000 n=8) |
| `PoolRamp/handshake=0s` | B/op | 28.18Mi | 14.71Mi | -47.80% (p=0.000 n=8) |
| `PoolRamp/handshake=0s` | allocs/op | 414.9k | 209.6k | -49.48% (p=0.000 n=8) |
| `PoolRamp/handshake=20ms` | sec/op | 69.26m | 66.27m | -4.32% (p=0.002 n=8) |
| `PoolRamp/handshake=20ms` | ramp-ms | 60.88 | 50.51 | -17.04% (p=0.000 n=8) |
| `PoolRamp/handshake=20ms` | B/op | 39.77Mi | 25.93Mi | -34.80% (p=0.000 n=8) |
| `PoolRamp/handshake=20ms` | allocs/op | 597.7k | 388.2k | -35.06% (p=0.000 n=8) |
| `PoolSpike/handshake=0s` | sec/op | 138.4m | 151.4m | +9.42% (p=0.000 n=8) |
| `PoolSpike/handshake=0s` | spike-ms | 137.7 | 150.8 | +9.52% (p=0.000 n=8) |
| `PoolSpike/handshake=0s` | B/op | 31.35Mi | 31.72Mi | +1.18% (p=0.000 n=8) |
| `PoolSpike/handshake=0s` | allocs/op | 478.4k | 481.2k | +0.57% (p=0.000 n=8) |
| `PoolSpike/handshake=20ms` | B/op | 31.41Mi | 31.61Mi | +0.62% (p=0.001 n=8) |
| `PoolSpike/handshake=20ms` | allocs/op | 477.4k | 480.7k | +0.68% (p=0.000 n=8) |

</details>

<details><summary>Interleaved scenario runs, rows that changed, before = PR 1 (`main`): `transport/http` scenarios (16 changed, 30 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/instant/burst=64` | B/op | 761.5Ki | 762.2Ki | +0.08% (p=0.028 n=8) |
| `H2PoolRamp/connect=0s` | sec/op | 22.59m | 19.19m | -15.07% (p=0.000 n=8) |
| `H2PoolRamp/connect=0s` | ramp-ms | 15.730 | 8.088 | -48.58% (p=0.000 n=8) |
| `H2PoolRamp/connect=0s` | B/op | 16.04Mi | 10.78Mi | -32.79% (p=0.000 n=8) |
| `H2PoolRamp/connect=0s` | allocs/op | 179.7k | 119.9k | -33.28% (p=0.000 n=8) |
| `H2PoolRamp/connect=20ms` | sec/op | 182.62m | 59.82m | -67.24% (p=0.000 n=8) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 175.45 | 47.09 | -73.16% (p=0.000 n=8) |
| `H2PoolRamp/connect=20ms` | B/op | 137.87Mi | 21.46Mi | -84.43% (p=0.000 n=8) |
| `H2PoolRamp/connect=20ms` | allocs/op | 1575.8k | 243.3k | -84.56% (p=0.000 n=8) |
| `H2PoolSpike/connect=20ms` | sec/op | 147.4m | 146.8m | -0.40% (p=0.007 n=8) |
| `H2PoolSpike/connect=20ms` | spike-ms | 146.9 | 146.2 | -0.44% (p=0.006 n=8) |
| `H2PoolSpike/connect=20ms` | B/op | 22.43Mi | 22.33Mi | -0.47% (p=0.003 n=8) |
| `H2PoolSpike/connect=20ms` | allocs/op | 255.6k | 255.3k | -0.12% (p=0.000 n=8) |
| `H2PoolSpike/handshake=20ms` | allocs/op | 255.9k | 255.7k | -0.09% (p=0.050 n=8) |
| `H2PoolSpike/instant` | B/op | 22.45Mi | 22.35Mi | -0.44% (p=0.002 n=8) |
| `H2PoolSpike/instant` | allocs/op | 255.4k | 255.2k | -0.11% (p=0.001 n=8) |

</details>

CI's `benchcompare` rule (a row at least 50% worse at p ≤ 0.01) applied to the scenario runs above (CI itself does not run the scenarios: they are skipped unless `POOL_SCENARIOS` is set): `transport/grpc`:
```
sec/op: PoolSpikeRefusedDials +556.64% (p=0.000)
B/op: PoolSpikeRefusedDials +128.70% (p=0.000)
allocs/op: PoolSpikeRefusedDials +128.99% (p=0.000)
spike-ms: PoolSpikeRefusedDials +561.90% (p=0.000)
```

## Test Plan

Added in this PR:

- `transport/internal/connpool/backoff_test.go`
  - The schedule: `TestScaleUpBackoff` (1 s doubling to 30 s, jitter bounds) and `TestScaleUpBackoffNeverShrinksAsFailuresGrow`.
  - The bookkeeping: `TestNoteDialFailureStartsBackoff`, `TestNoteDialFailureInsideBackoffDoesNotLengthenIt`, `TestNoteDialFailureAfterBackoffLengthensIt`, `TestNoteDialSuccessEndsBackoff`, `TestNoteDialSuccessWithoutBackoffChangesNothing`.
  - The gate in the scaler: `TestScaler_TryScaleUpBacksOffAfterFailedDial`, `TestScaler_TryScaleUpDialsAgainOnceBackoffEnds`, `TestScaler_TryScaleUpGateAppliesToMinConnectionFill`, `TestScaler_MonitorFillIsNotGatedByBackoff`, `TestScaler_FillFailureStartsBackoff`.
  - Reuse still works while backing off: `TestHasReactivatableConn`, `TestScaler_BackoffStillReactivatesConnections`, `TestScaler_BackoffMinFillStillReactivates`, `TestScaler_BackoffWithNothingToReactivateStartsNoRound`, `TestScaler_ReactivateWhileBackingOffReportsMetrics`, `TestScaler_ReactivateWhileBackingOffWithNothingToReactivate`.
  - The regression: `TestScaler_TryScaleUpDialStormDuringOutage` (the 426-dials-in-400-ms storm).
- `transport/internal/connpool/engine_test.go`
  - `AddReadyConn`: publishes only once ready; a failed `Ready` closes the connection and does not publish it; a failed dial skips `Ready`; without a hook it is `AddConn`; `AddConn` and `Start` never call `Ready`; `Ready` gets a context bounded by the ready timeout and gives up when it takes too long; stopping the pool ends the wait, including when `Ready` returns successfully as the pool stops.
  - `TestPool_ConnCountSurvivesConcurrentAddAndRemove` (the `connCount` accounting) and `TestConnsNeeded` (sizing, including cases that tell 69 streams per connection from 70 and from 60).
  - The scaler: dials in parallel sized by the load; the dial count; reactivates before dialing and never more than needed; a partial failure counts as progress and a total failure backs off once; only ready connections are published; a failed `Ready` is a failed dial; min-fill waits for ready and gives up on a connection that never becomes ready; stopping during a parallel round waits for every dial; connections dialed after stop are closed; and `TestScaler_ParallelScaleUpNeverExceedsMaxConnections`, which hammers `TryScaleUp` from many goroutines while dials take time, with room for a few connections only.
- `transport/grpc/peer_ready_test.go`, with a real gRPC server: `TestWaitForConnReady`, `TestNewPeerWaitsForNewConnectionsToBeReady`, and end to end: the dials of one scale-up run at once; a connection the scaler adds is not in the pool until connected; under a real load every request is served by a ready connection while others connect; a destination that refuses new connections while old ones keep working costs no requests and is not redialed in a loop; stopping while connections are connecting does not wait for them.
- `transport/http/h2_scale_up_test.go`, with real h2c servers: `TestH2ScaleUpDialsInParallelSizedByLoad` and, against a listener that refuses connections, `TestH2ScaleUpBacksOffFromRefusedConnections` (one round of refused dials, then a backoff, every request still served, and the pool growing once dials work again). Both drive the pool's load with `pumpStreams`, which sets the number of requests in flight directly, so they do not depend on how many requests a wall-clock load keeps in flight.

How they were checked:

- On this commit on its own: every package builds (`internal/cover` excepted: it does not compile with the Go 1.26 toolchain used here, on `main` as well, because of its pinned `golang.org/x/tools`), `go vet ./transport/...` is clean (its `stdversion` check confirms nothing newer than Go 1.23 is used), and `go test ./transport/internal/connpool/... ./transport/grpc/... ./transport/http/...` passes. On the head of the stack, `go test ./transport/...` and a `-race` run of the three packages pass.
- The new tests were run 20 times under `-race` on the whole machine, and 10 times on two CPUs only (so goroutines wait for each other): all 53 tests passed 20 times in a row (grpc 7, http 2, connpool 44).
- Mutation check: with the scale-up backoff left permanently off, 14 of the 53 tests added here fail (`TestH2ScaleUpBacksOffFromRefusedConnections`, `TestNoteDialFailureStartsBackoff`, `TestNoteDialSuccessEndsBackoff`, `TestScaleUpRefusedConnectionsNeverReachRequests`, `TestScaler_BackoffStillReactivatesConnections`, `TestScaler_BackoffWithNothingToReactivateStartsNoRound`, `TestScaler_FillFailureStartsBackoff`, `TestScaler_FillGivesUpWhenAConnectionNeverBecomesReady`, `TestScaler_MonitorFillIsNotGatedByBackoff`, `TestScaler_TryScaleUpBacksOffAfterFailedDial`, `TestScaler_TryScaleUpDialStormDuringOutage`, `TestScaler_TryScaleUpGateAppliesToMinConnectionFill`, …).
- Mutation check: with scale-up reverted to one connection per trigger, published as soon as it is dialed, 21 of the 53 tests added here fail (`TestAddReadyConn_GivesUpWhenReadyTakesTooLong`, `TestAddReadyConn_PoolStopCancelsTheWait`, `TestAddReadyConn_PoolStoppedWhileReadyReturnsSuccessfully`, `TestAddReadyConn_PublishesOnlyOnceReady`, `TestAddReadyConn_ReadyContext`, `TestAddReadyConn_ReadyFailureClosesAndDoesNotPublish`, `TestConnsNeeded`, `TestH2ScaleUpBacksOffFromRefusedConnections`, `TestH2ScaleUpDialsInParallelSizedByLoad`, `TestScaleUpDialsConnectionsInParallel`, `TestScaleUpPublishesOnlyConnectedConnections`, `TestScaleUpRefusedConnectionsNeverReachRequests`, …).
- Mutation check: with a scale-up sized for 70 streams a connection instead of 69, 2 of the 53 tests added here fail (`TestConnsNeeded`, `TestScaler_TryScaleUpDialCount`).
- Mutation check: with a scale-up sized for the scale-down threshold (60 streams), as the first version did, 4 of the 53 tests added here fail (`TestConnsNeeded`, `TestScaler_TryScaleUpDialCount`, `TestScaler_TryScaleUpPublishesOnlyReadyConnections`, `TestScaler_TryScaleUpReactivatesBeforeDialing`).
- Mutation check: with no cap on the number of parallel dials, 6 of the 53 tests added here fail (`TestScaler_ConnectionsDialedAfterStopAreClosed`, `TestScaler_StopDuringAParallelRoundWaitsForEveryDial`, `TestScaler_TryScaleUpDialCount`, `TestScaler_TryScaleUpDialsInParallelSizedByLoad`, `TestScaler_TryScaleUpPartialFailureCountsAsProgress`, `TestScaler_TryScaleUpTotalFailureBacksOffOnce`).
- Lint: `gofmt -s`, `goimports`, `go vet`, `golint`, `staticcheck` and `errcheck -ignoretests` report nothing in the three packages.
- CI's benchmark run replayed on a 4-CPU slice (every tree on its own cores), `main` vs this PR, and PR 1 vs this PR (as CI will see it once PR 1 has landed):

**CI regression rule: no row flagged.** (289 rows compared, 22 changed significantly)

<details><summary>CI benchmark replay, main vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `AddApplicationHeaders` | sec/op | 423.6n | 335.1n | -20.91% (p=0.002 n=6) |
| `CreateRequest/no_headers` | sec/op | 358.8n | 350.8n | -2.20% (p=0.041 n=6) |
| `DrainingBodyClose/end_already_read` | sec/op | 70.15n | 68.28n | -2.66% (p=0.026 n=6) |
| `DrainingBodyClose/end_not_yet_read` | sec/op | 342.0n | 330.2n | -3.45% (p=0.015 n=6) |
| `FromHTTPHeadersCapacity/header-heavy/default/scan` | sec/op | 7.966µ | 8.206µ | +3.02% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/header-heavy/default/unfiltered` | sec/op | 6.212µ | 6.829µ | +9.93% (p=0.002 n=6) |
| `FromHTTPHeadersCapacity/header-heavy/default/zero` | sec/op | 9.060µ | 9.631µ | +6.30% (p=0.004 n=6) |
| `FromHTTPHeadersCapacity/proxy-and-grabbed/default/scan` | sec/op | 2.624µ | 2.701µ | +2.93% (p=0.041 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=false/buffered=false` | B/op | 7.564Ki | 7.569Ki | +0.06% (p=0.026 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | sec/op | 18.61µ | 17.25µ | -7.31% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/s | 52.48Mi | 56.62Mi | +7.90% (p=0.002 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | server-writes/op | 999.8m | 990.8m | -0.91% (p=0.026 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/op | 7.588Ki | 7.587Ki | -0.02% (p=0.050 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | sec/op | 59.39µ | 55.69µ | -6.24% (p=0.009 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | B/s | 526.2Mi | 561.2Mi | +6.65% (p=0.009 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | server-writes/op | 5.056 | 5.050 | -0.10% (p=0.022 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | sec/op | 46.02µ | 44.09µ | -4.20% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | B/s | 679.1Mi | 708.8Mi | +4.38% (p=0.004 n=6) |
| `H2ConnectionContention/conns=1` | sec/op | 8.497µ | 8.138µ | -4.23% (p=0.009 n=6) |
| `IsReserved/rpc-caller` | sec/op | 6.502n | 6.968n | +7.16% (p=0.002 n=6) |
| `TransportRequestToMetadata/dense_sixteen` | sec/op | 1.687µ | 1.339µ | -20.66% (p=0.002 n=6) |
| `TransportRequestToMetadata/eight` | sec/op | 1066.0n | 885.5n | -16.93% (p=0.002 n=6) |

</details>

(`main` and PR 1 run the same production code, and the replay of PR 1 against `main` moves rows by up to about 25% in both directions: that is its noise floor, from running every tree on different cores.)

**CI regression rule: no row flagged.** (352 rows compared, 14 changed significantly)

<details><summary>CI benchmark replay, PR 1 vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ConfigResolverGet/ProviderChangingEveryCall` | sec/op | 74.29n | 78.01n | +5.00% (p=0.026 n=6) |
| `FromHTTPHeadersCapacity/header-heavy/default/zero` | sec/op | 9.222µ | 9.631µ | +4.44% (p=0.041 n=6) |
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/op | 7.588Ki | 7.587Ki | -0.01% (p=0.045 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=true/buffered=false` | server-writes/op | 4.359 | 4.378 | +0.46% (p=0.048 n=6) |
| `H2ConnectionContention/conns=4` | mutex-wait-sec/op | 3.893µ | 4.727µ | +21.42% (p=0.041 n=6) |
| `PickConn/conns=1` | sec/op | 24.25n | 24.64n | +1.61% (p=0.006 n=6) |
| `PickConn/conns=16` | sec/op | 56.59n | 57.69n | +1.93% (p=0.026 n=6) |
| `PoolSteadyState/callers=256` | B/op | 14.30Ki | 14.30Ki | +0.01% (p=0.028 n=6) |
| `TryScaleUpIdle/conns=16` | sec/op | 78.64n | 80.05n | +1.79% (p=0.002 n=6) |
| `TryScaleUpIdle/conns=4` | sec/op | 80.11n | 85.67n | +6.95% (p=0.041 n=6) |
| `TryScaleUpIdle/conns=50` | sec/op | 72.96n | 73.29n | +0.45% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=1` | sec/op | 95.21n | 86.38n | -9.27% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=16` | sec/op | 100.30n | 94.74n | -5.54% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=50` | sec/op | 86.32n | 79.97n | -7.35% (p=0.002 n=6) |

</details>

- Contended micro-benchmarks and steady-state calls, 6 interleaved rounds of every tree of the stack on the whole machine (before = PR 1, after = this PR):

**Cost per request, fake connections**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PickConn/conns=1` | sec/op | 65.82n | 68.80n | ~ (p=0.310 n=6) |
| `PickConn/conns=16` | sec/op | 143.0n | 142.8n | ~ (p=0.699 n=6) |
| `PickConn/conns=4` | sec/op | 124.2n | 119.7n | ~ (p=0.065 n=6) |
| `PickConn/conns=50` | sec/op | 128.6n | 135.0n | ~ (p=0.058 n=6) |
| `TryScaleUpIdle/conns=16` | sec/op | 193.3n | 195.9n | ~ (p=0.937 n=6) |
| `TryScaleUpIdle/conns=4` | sec/op | 166.3n | 164.0n | ~ (p=0.485 n=6) |
| `TryScaleUpIdle/conns=50` | sec/op | 195.1n | 204.4n | ~ (p=0.058 n=6) |
| `TryScaleUpSaturated/conns=1` | sec/op | 194.5n | 143.5n | -26.22% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=16` | sec/op | 213.8n | 195.7n | -8.42% (p=0.004 n=6) |
| `TryScaleUpSaturated/conns=4` | sec/op | 189.0n | 175.0n | -7.43% (p=0.009 n=6) |
| `TryScaleUpSaturated/conns=50` | sec/op | 210.8n | 211.8n | ~ (p=0.589 n=6) |

<details><summary>Interleaved runs, rows that changed: `transport/internal/connpool` (3 changed, 30 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `TryScaleUpSaturated/conns=1` | sec/op | 194.5n | 143.5n | -26.22% (p=0.002 n=6) |
| `TryScaleUpSaturated/conns=16` | sec/op | 213.8n | 195.7n | -8.42% (p=0.004 n=6) |
| `TryScaleUpSaturated/conns=4` | sec/op | 189.0n | 175.0n | -7.43% (p=0.009 n=6) |

</details>

<details><summary>Interleaved runs, rows that changed: `transport/grpc` (0 changed, 15 unchanged)</summary>

_No row changed significantly._

</details>

<details><summary>Interleaved runs, rows that changed: `transport/http` scenarios (0 changed, 15 unchanged)</summary>

_No row changed significantly._

</details>

<details><summary>Interleaved runs, rows that changed: `transport/http` existing benchmarks (5 changed, 95 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/op | 7.712Ki | 7.739Ki | +0.35% (p=0.004 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | sec/op | 60.64µ | 63.53µ | +4.77% (p=0.041 n=6) |
| `H2CConnectionReads/bytes=32768/parallel=false/buffered=true` | B/s | 515.4Mi | 491.9Mi | -4.55% (p=0.041 n=6) |
| `H2ConnectionContention/conns=2` | B/op | 5.129Ki | 5.131Ki | +0.04% (p=0.050 n=6) |
| `H2ConnectionContention/conns=4` | B/op | 5.136Ki | 5.146Ki | +0.20% (p=0.004 n=6) |

</details>

No row is slower with statistical significance. `TryScaleUpSaturated`, where every connection is over the threshold and the pool is at its maximum, so that every request asks for a scale-up that cannot happen, is lower: by 26% with one connection and 7–8% with four and sixteen. I do not read that as a gain. With one connection this row sits at about 145 ns or about 195 ns depending on the build (`main` 194.5, this PR 143.5, PR 3 202.2, PR 4 195.1, PR 5 186.8 ns; six interleaved runs each), which I attribute to 96 goroutines contending on one connection's counter and on the pool's scale-up flag, and to which cache lines those happen to share in a given build.

## Risk

[ ]Low
[x]Medium
[ ]High

### Reason:
This changes the core scaling path of both transports: how many connections a scale-up adds, and, for gRPC, when a new connection becomes visible to requests. It is bounded: at most 8 connections per round, never beyond `MaxConnections`, one round at a time, and the number of connections a given load settles at is the one it settles at today. When dials fail the pool dials less, never more, and keeps serving from the connections it has (including reactivating idle or draining ones). Startup (`Pool.Start`), the first connection and the HTTP/2 publishing of new connections are unchanged. The trade-offs are called out above: several connections can be dialed at once, a gRPC connection that does not connect within 5 s is dropped and redialed instead of being kept while it connects, a burst that arrives while a gRPC connection connects is served by the existing connections only, and a destination that recovers is re-dialed after up to about 30 s of backoff.

RELEASE NOTES:
Connection pools (gRPC and HTTP/2) now size a scale-up from the load and dial the connections in parallel (at most 8 at a time), so an HTTP/2 pool that is far under capacity catches up in a few connect times instead of one per connection, and back off from dialing (1 s doubling to 30 s, with jitter) after failed dials instead of redialing on every request while a destination refuses connections. gRPC connections added by a scale-up are used only once they are connected.
