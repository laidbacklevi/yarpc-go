## Description

A request on an HTTP/2 peer with no connection dialed the first one while holding the peer's mutex. Every other request for that peer blocked on the mutex, which cannot be interrupted, so while a destination was slow to accept a connection, requests overran their deadlines by however long the dial took. If the dial failed, the waiting requests then dialed in turn, one after another.

### What changes

- The first connection is dialed **once**, in a goroutine of its own, however many requests are waiting for it.
- Every request that needs a connection waits for that dial **with its own context**: a request whose deadline passes returns at once, and the dial it leaves behind goes on and serves the next request.
- If the dial fails, the requests that were waiting for it **fail together** with its error, and the next request to need a connection starts another dial. A failure is not remembered: the dials are bounded by sharing, not by time (see the trade-offs below).
- A dial that begins after another request has already added a connection does not add a second one.
- The mutex now only serializes creating the peer's pool (`createH2Pool`); `h2Sender` takes the request's context (it is unexported, so the signature change only touches tests).
- The first connection is still published as soon as it is dialed, with no extra round trip before it is used.

The pool creation, the transport-stopping and peer-released checks, and the publication order that `ReleasePeer` and `Stop` rely on are moved as they were, only out of the dial's critical section.

### Stack

This is part 3 of 4. Review only the last commit (`9166cac5`); the earlier ones are parts 1 and 2. This PR touches only `transport/http`.

| # | PR | Branch | Change |
|---|---|---|---|
| 1 | #2624 | `saurabhnegi/pool-2-scale-up` (`20589ffd`) | Scale up in parallel; back off from failed dials |
| 2 | #2625 | `saurabhnegi/pool-3-grpc-ready` (`6646f6c7`) | gRPC: send requests to connections that are ready |
| **3** | **#2626** | `saurabhnegi/pool-4-h2-first-dial` (`9166cac5`) | **HTTP/2: share the first dial; honor request deadlines while it runs** |
| 4 | #2627 | `saurabhnegi/pool-5-h2-conn-lifecycle` (`5668491b`) | HTTP/2: let a closing connection finish its requests; probe a silent one |

### Behavior changes

- A request waiting for the first connection returns at its own deadline instead of when the dial finishes. Through the Outbound it is reported as a client timeout, as before.
- Requests that arrive together before a peer's first connection exists (64 of them, with an instant connect) take about 25–65 µs longer in total, once per peer, and a single request that finds no connection takes about 2 µs longer, the cost of handing the dial to a goroutine (see Benchmarks).
- When the first dial fails, every request that was waiting fails with that dial's error at once, instead of each making its own dial in turn. The trade-off: a destination that comes back between two of those sequential attempts used to let the later waiters through; now they fail together and the next request retries. In exchange, N waiting requests no longer take N dial-timeouts to fail.
- **There is no backoff here.** The backoff of part 1 covers scale-ups; this path has none, because a request that finds no connection has nothing else to use, and a hold-off would make it fail for as long as the hold-off lasts after the destination is back. What bounds the dials is sharing: only one runs at a time, and every request that arrives while it runs waits for it instead of making its own. Against a destination that refuses connections, a pool under load therefore dials as fast as the dials fail, one at a time, where `main` made one dial per request: with 32 callers in a loop for 400 ms against a closed port, `main` and part 2 dial 29.6k times, once per request, while this PR dials 12.5k times for 228k requests (18 per dial); with a dialer that fails instantly, 304k dials on `main` and 162k here, for 320k requests (a scratch test that is not part of this PR; five runs of each tree in turn, medians). A short hold-off (about 100 ms) after a failed first dial would bound it in time; I did not add one, since it would also delay recovery by that long, and can add it if you want the bound.

Existing tests: `h2Sender()` became `h2Sender(context.Background())` in the tests and the contention benchmark that call it, and two comments that described the old two-step locking were updated. No assertion changed.

### Benchmarks

Before = part 2, after = this PR; same harness (see part 1; it is not part of this series), same machine, 10 runs each (medians; `benchstat` prints the change only where the difference is significant, p ≤ 0.05, and `~` where it is not). `H2PoolColdStartDeadline` is the scenario this PR is for: a burst of calls on a peer with no connection yet, each with a deadline shorter than the connect time. `overshoot-ms` is how long after its deadline the slowest call returned (`benchstat` prints metrics with SI prefixes, so `636.2m` of `overshoot-ms` is 0.64 ms).

**HTTP/2 cold start with a deadline shorter than the connect time**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStartDeadline` | overshoot-ms | 70805.0m | 636.2m | -99.10% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | sec/op | 100.99m | 30.72m | -69.58% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | err/op | 1.000 | 1.000 | ~ (p=1.000 n=10) |
| `H2PoolColdStartDeadline` | B/op | 337.6Ki | 248.3Ki | -26.46% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | allocs/op | 4.089k | 3.591k | -12.17% (p=0.000 n=10) |

**Cold start without a deadline, and a warm pool**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/connect=20ms/burst=64` | burst-ms | 21.70 | 21.68 | ~ (p=0.956 n=10) |
| `H2PoolColdStart/connect=20ms/burst=64` | sec/op | 21.73m | 21.72m | ~ (p=0.853 n=10) |
| `H2PoolColdStart/connect=20ms/burst=64` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolColdStart/handshake=20ms/burst=64` | burst-ms | 20.80 | 20.81 | ~ (p=0.240 n=10) |
| `H2PoolColdStart/handshake=20ms/burst=64` | sec/op | 20.85m | 20.87m | ~ (p=0.315 n=10) |
| `H2PoolColdStart/handshake=20ms/burst=64` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolColdStart/instant/burst=64` | burst-ms | 1.127 | 1.192 | +5.77% (p=0.005 n=10) |
| `H2PoolColdStart/instant/burst=64` | sec/op | 1.162m | 1.229m | +5.76% (p=0.005 n=10) |
| `H2PoolColdStart/instant/burst=64` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=1` | sec/op | 38.37µ | 37.89µ | ~ (p=0.089 n=10) |
| `H2PoolSteadyState/callers=1` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=256` | sec/op | 9.115µ | 9.075µ | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=256` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |
| `H2PoolSteadyState/callers=32` | sec/op | 19.36µ | 19.32µ | ~ (p=0.853 n=10) |
| `H2PoolSteadyState/callers=32` | err/op | 0.000 | 0.000 | ~ (p=1.000 n=10) |

**Cold start, instant connect: 20 interleaved runs, before = `main`**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/instant/burst=64` | sec/op | 1.276m | 1.319m | +3.35% (p=0.000 n=20) |
| `H2PoolColdStart/instant/burst=64` | B/op | 761.4Ki | 764.3Ki | +0.38% (p=0.000 n=20) |
| `H2PoolColdStart/instant/burst=64` | allocs/op | 8.283k | 8.289k | +0.07% (p=0.000 n=20) |

**Existing benchmark that drives `h2Sender` from 16 goroutines per connection (interleaved rounds on the whole machine, before = part 2)**

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2ConnectionContention/conns=1` | sec/op | 1.572µ | 1.618µ | ~ (p=0.180 n=6) |
| `H2ConnectionContention/conns=1` | allocs/op | 55.00 | 55.00 | ~ (p=1.000 n=6) |
| `H2ConnectionContention/conns=2` | sec/op | 1.585µ | 1.561µ | ~ (p=0.485 n=6) |
| `H2ConnectionContention/conns=2` | allocs/op | 55.00 | 55.00 | ~ (p=1.000 n=6) |
| `H2ConnectionContention/conns=4` | sec/op | 1.582µ | 1.573µ | ~ (p=1.000 n=6) |
| `H2ConnectionContention/conns=4` | allocs/op | 55.00 | 55.00 | ~ (p=1.000 n=6) |
| `H2ConnectionContention/conns=8` | sec/op | 1.629µ | 1.624µ | ~ (p=0.900 n=6) |
| `H2ConnectionContention/conns=8` | allocs/op | 55.00 | 55.00 | ~ (p=1.000 n=6) |

What the tables show:

- **A request no longer waits out the first dial.** In `H2PoolColdStartDeadline` (calls with a 30 ms deadline, a 100 ms connect) the slowest call returns 0.6 ms after its deadline instead of 71 ms, and an iteration takes 31 ms instead of 101 ms.
- **A cold peer with an instant connect pays about 25–65 µs.** `H2PoolColdStart/instant/burst=64`, 64 requests arriving together before the first connection exists, takes 1.276 → 1.319 ms with this PR (+3.4%, p < 0.001, 20 interleaved runs of every tree; a second set of 20 runs gives 1.296 → 1.320 ms, +1.8%, p = 0.03; the 8 interleaved rounds of the scenarios give 1.256 → 1.320 ms, +5.1%, p = 0.002). It is paid once per peer, by the requests that arrive while the first dial runs, and it does not appear with 20 ms connects or handshakes (the other two cold-start rows differ by less than 1%). I did not find which part of the new wait costs it: making the first dial on the first request's own goroutine, instead of a goroutine of its own, gives the same time (1.318 ms against 1.320 ms in the second set), so it is not the extra goroutine.
- The sequential runs read this row as +5.8% against part 2 but 2% below `main`, and `main`'s own two sequential runs differ by 4.7% (1.255 and 1.196 ms): this row moves by about ±5% between sequential runs, so those figures are not precise enough for it, and the interleaved runs are the ones to read.
- Warm pools do not change (`H2PoolSteadyState`, the spike and ramp rows). One existing benchmark, `HTTP2GoAway`, whose server closes every connection after one request, so that each iteration is a cold start, is 3–4% slower per call (about 2 µs; 5% as CI runs it): see below.

<details><summary>Changed rows, before = `main`: `transport/internal/connpool` (13 changed, 6 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ScaleUpFailingDials` | dial-attempts | 77.000 | 1.000 | -98.70% (p=0.000 n=10) |
| `ScaleUpFailingDials` | B/op | 61.70Ki | 30.61Ki | -50.39% (p=0.000 n=10) |
| `ScaleUpFailingDials` | allocs/op | 897.0 | 438.0 | -51.17% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | sec/op | 10.899m | 9.122m | -16.30% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | ramp-ms | 5.593 | 4.054 | -27.51% (p=0.000 n=10) |
| `ScaleUpRamp/connect=0s` | allocs/op | 1.345k | 1.351k | +0.41% (p=0.002 n=10) |
| `ScaleUpRamp/connect=25ms` | sec/op | 219.78m | 57.83m | -73.69% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | ramp-ms | 217.20 | 53.92 | -75.17% (p=0.000 n=10) |
| `ScaleUpRamp/connect=25ms` | B/op | 95.47Ki | 94.62Ki | -0.89% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | sec/op | 54.01m | 17.24m | -68.08% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | ramp-ms | 49.22 | 12.42 | -74.76% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | B/op | 96.02Ki | 94.59Ki | -1.49% (p=0.000 n=10) |
| `ScaleUpRamp/connect=5ms` | allocs/op | 1.367k | 1.365k | -0.15% (p=0.000 n=10) |

</details>

<details><summary>Changed rows, before = `main`: `transport/grpc` (33 changed, 37 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolBrokenConnection` | sec/op | 3.708m | 6.118m | +64.99% (p=0.000 n=10) |
| `PoolBrokenConnection` | err/op | 885.7m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolBrokenConnection` | B/op | 1.855Mi | 3.595Mi | +93.74% (p=0.000 n=10) |
| `PoolBrokenConnection` | allocs/op | 22.74k | 49.90k | +119.39% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | sec/op | 327.0µ | 317.0µ | -3.05% (p=0.001 n=10) |
| `PoolColdStart/handshake=0s/burst=1` | burst-ms | 218.1m | 210.1m | -3.67% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=64` | B/op | 1.214Mi | 1.219Mi | +0.44% (p=0.000 n=10) |
| `PoolColdStart/handshake=0s/burst=64` | allocs/op | 15.80k | 15.80k | +0.01% (p=0.007 n=10) |
| `PoolColdStart/handshake=20ms/burst=64` | B/op | 1.208Mi | 1.218Mi | +0.81% (p=0.019 n=10) |
| `PoolColdStart/handshake=20ms/burst=64` | allocs/op | 15.79k | 15.80k | +0.02% (p=0.009 n=10) |
| `PoolRamp/handshake=0s` | sec/op | 33.11m | 41.05m | +24.01% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | ramp-ms | 26.00 | 16.28 | -37.38% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | B/op | 26.38Mi | 14.54Mi | -44.90% (p=0.000 n=10) |
| `PoolRamp/handshake=0s` | allocs/op | 390.8k | 208.2k | -46.72% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | sec/op | 66.91m | 65.65m | -1.89% (p=0.009 n=10) |
| `PoolRamp/handshake=20ms` | ramp-ms | 59.02 | 50.58 | -14.32% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | B/op | 41.70Mi | 27.36Mi | -34.39% (p=0.000 n=10) |
| `PoolRamp/handshake=20ms` | allocs/op | 634.2k | 413.3k | -34.83% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | sec/op | 136.9m | 147.1m | +7.40% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | spike-ms | 136.3 | 146.3 | +7.33% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | B/op | 31.16Mi | 31.32Mi | +0.52% (p=0.000 n=10) |
| `PoolSpike/handshake=0s` | allocs/op | 478.2k | 480.4k | +0.45% (p=0.000 n=10) |
| `PoolSpike/handshake=20ms` | allocs/op | 477.8k | 480.0k | +0.47% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | sec/op | 65.29m | 424.78m | +550.61% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | conns | 2.667 | 1.000 | -62.50% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | err/op | 875.8m | 0.0m | -100.00% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | extra-dials | 1.667 | 1.000 | -40.01% (p=0.001 n=10) |
| `PoolSpikeRefusedDials` | spike-ms | 64.74 | 424.00 | +554.93% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | B/op | 13.00Mi | 29.69Mi | +128.45% (p=0.000 n=10) |
| `PoolSpikeRefusedDials` | allocs/op | 206.4k | 472.1k | +128.73% (p=0.000 n=10) |
| `PoolSteadyState/callers=1` | sec/op | 41.98µ | 41.19µ | -1.86% (p=0.023 n=10) |
| `PoolSteadyState/callers=256` | sec/op | 7.932µ | 8.468µ | +6.76% (p=0.003 n=10) |
| `PoolSteadyState/callers=256` | B/op | 15.08Ki | 15.12Ki | +0.28% (p=0.001 n=10) |

</details>

<details><summary>Changed rows, before = `main`: `transport/http` scenarios (27 changed, 69 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/handshake=20ms/burst=64` | sec/op | 20.94m | 20.87m | -0.35% (p=0.007 n=10) |
| `H2PoolColdStart/handshake=20ms/burst=64` | burst-ms | 20.88 | 20.81 | -0.34% (p=0.006 n=10) |
| `H2PoolColdStartDeadline` | sec/op | 101.13m | 30.72m | -69.62% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | overshoot-ms | 70930.0m | 636.2m | -99.10% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | B/op | 337.7Ki | 248.3Ki | -26.49% (p=0.000 n=10) |
| `H2PoolColdStartDeadline` | allocs/op | 4.088k | 3.591k | -12.13% (p=0.000 n=10) |
| `H2PoolHalfOpen` | sec/op | 6.020 | 6.018 | -0.04% (p=0.035 n=10) |
| `H2PoolHalfOpen` | recover-ms | 6.019k | 6.018k | -0.03% (p=0.026 n=10) |
| `H2PoolRamp/connect=0s` | sec/op | 21.74m | 18.69m | -14.05% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | ramp-ms | 15.060 | 7.832 | -47.99% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | B/op | 15.90Mi | 11.10Mi | -30.22% (p=0.000 n=10) |
| `H2PoolRamp/connect=0s` | allocs/op | 179.2k | 125.6k | -29.88% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | sec/op | 180.38m | 59.47m | -67.03% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | ramp-ms | 174.60 | 47.56 | -72.76% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | B/op | 139.71Mi | 22.10Mi | -84.19% (p=0.000 n=10) |
| `H2PoolRamp/connect=20ms` | allocs/op | 1612.6k | 252.6k | -84.33% (p=0.000 n=10) |
| `H2PoolServerStreamLimit` | allocs/op | 261.0k | 262.3k | +0.51% (p=0.015 n=10) |
| `H2PoolSpike/connect=20ms` | sec/op | 148.7m | 147.2m | -1.01% (p=0.000 n=10) |
| `H2PoolSpike/connect=20ms` | spike-ms | 148.4 | 146.8 | -1.04% (p=0.000 n=10) |
| `H2PoolSpike/handshake=20ms` | sec/op | 131.0m | 126.5m | -3.41% (p=0.011 n=10) |
| `H2PoolSpike/handshake=20ms` | spike-ms | 130.6 | 126.1 | -3.45% (p=0.017 n=10) |
| `H2PoolSpike/handshake=20ms` | B/op | 23.07Mi | 22.91Mi | -0.71% (p=0.000 n=10) |
| `H2PoolSpike/handshake=20ms` | allocs/op | 256.7k | 256.5k | -0.08% (p=0.002 n=10) |
| `H2PoolSpikeRefusedDials` | extra-dials | 679.300 | 1.667 | -99.75% (p=0.000 n=10) |
| `H2PoolSpikeRefusedDials` | allocs/op | 257.1k | 254.3k | -1.10% (p=0.000 n=10) |
| `H2PoolSteadyState/callers=1` | sec/op | 39.81µ | 37.89µ | -4.82% (p=0.029 n=10) |
| `H2PoolSteadyState/callers=256` | sec/op | 9.615µ | 9.075µ | -5.62% (p=0.003 n=10) |

</details>

<details><summary>Interleaved runs, rows that changed, before = part 2: `transport/internal/connpool` (0 changed, 33 unchanged)</summary>

_No row changed significantly._

</details>

<details><summary>Interleaved runs, rows that changed, before = part 2: `transport/grpc` (0 changed, 15 unchanged)</summary>

_No row changed significantly._

</details>

<details><summary>Interleaved runs, rows that changed, before = part 2: `transport/http` scenarios (0 changed, 15 unchanged)</summary>

_No row changed significantly._

</details>

<details><summary>Interleaved runs, rows that changed, before = part 2: `transport/http` existing benchmarks (5 changed, 95 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2CConnectionReads/bytes=1024/parallel=true/buffered=false` | B/op | 7.721Ki | 7.701Ki | -0.25% (p=0.035 n=6) |
| `H2ConnectionContention/conns=4` | mutex-wait-sec/op | 72.52µ | 90.86µ | +25.30% (p=0.004 n=6) |
| `HTTP2GoAway/happy_path:_no-op_middleware,_no_GOAWAY,_valid_Request.Body` | sec/op | 50.79µ | 55.55µ | +9.36% (p=0.002 n=6) |
| `HTTP2GoAway/sad_path:_no-op_middleware,_one_GOAWAY,_valid_Request.Body` | sec/op | 48.16µ | 53.83µ | +11.78% (p=0.026 n=6) |
| `HTTP2GoAway/saddest_path:_custom_middleware,_always_GOAWAY,_valid_Request.Body_becomes_invalid` | allocs/op | 423.5 | 436.5 | +3.07% (p=0.004 n=6) |

</details>

<details><summary>Interleaved scenario runs (8 rounds), rows that changed, before = part 2: `transport/grpc` (4 changed, 40 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `PoolColdStart/handshake=20ms/burst=1` | allocs/op | 1.093k | 1.095k | +0.18% (p=0.013 n=8) |
| `PoolColdStart/handshake=20ms/burst=64` | allocs/op | 15.81k | 15.82k | +0.01% (p=0.008 n=8) |
| `PoolSpike/handshake=0s` | B/op | 31.73Mi | 31.64Mi | -0.28% (p=0.050 n=8) |
| `PoolSpike/handshake=20ms` | allocs/op | 481.0k | 480.4k | -0.11% (p=0.021 n=8) |

</details>

<details><summary>Interleaved scenario runs (8 rounds), rows that changed, before = part 2: `transport/http` scenarios (7 changed, 39 unchanged)</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `H2PoolColdStart/connect=20ms/burst=64` | B/op | 753.4Ki | 754.3Ki | +0.12% (p=0.038 n=8) |
| `H2PoolColdStart/handshake=20ms/burst=64` | B/op | 757.3Ki | 759.1Ki | +0.23% (p=0.007 n=8) |
| `H2PoolColdStart/handshake=20ms/burst=64` | allocs/op | 8.275k | 8.280k | +0.06% (p=0.007 n=8) |
| `H2PoolColdStart/instant/burst=64` | sec/op | 1.259m | 1.320m | +4.86% (p=0.010 n=8) |
| `H2PoolColdStart/instant/burst=64` | burst-ms | 1.220 | 1.278 | +4.75% (p=0.015 n=8) |
| `H2PoolColdStart/instant/burst=64` | B/op | 761.3Ki | 764.3Ki | +0.40% (p=0.000 n=8) |
| `H2PoolColdStart/instant/burst=64` | allocs/op | 8.284k | 8.290k | +0.07% (p=0.000 n=8) |

</details>

One existing benchmark is slower here: `HTTP2GoAway`. Its test server answers one request on a connection and then closes it, so every iteration is a cold start (a new loopback connection, its handshake and one request), and each one goes through the shared first dial of this PR. In the interleaved runs above (6 rounds on the whole machine) the happy path reads 9.4% higher than in part 2 and the one-GOAWAY variant 11.8% higher, the latter with a ±36% spread. Interleaved runs pinned to four cores are tighter (1–2% spread); medians, with the change against `main` where it is significant (p < 0.001 for each) and `~` where it is not:

| `HTTP2GoAway` | `main` | part 2 | this PR | this PR, first dial on the request's own goroutine (scratch) |
|---|---|---|---|---|
| happy path, per call (24 runs) | 54.79 µs | 54.68 µs ~ | 57.13 µs, +4.3% | 54.49 µs ~ |
| one GOAWAY, per call (24 runs) | 55.52 µs | 55.40 µs ~ | 57.16 µs, +3.0% | 55.71 µs ~ |
| happy path, as CI runs it (30 runs) | 46.86 µs | 47.02 µs ~ | 49.28 µs, +5.2% | 47.13 µs ~ |
| one GOAWAY, as CI runs it (30 runs) | 45.50 µs | 45.81 µs ~ | 47.86 µs, +5.2% | 45.67 µs ~ |

The "per call" rows are from a scratch build of the benchmark whose context lasts 10 minutes. The benchmark's own context lasts 1 s, which is shorter than its timed loop at `-benchtime=1s`, so as CI runs it about one call in six (11–21% in six runs) fails at once on an expired context, and those calls are averaged into the figure CI sees (the last two rows). Per call, this PR costs about 2.3 µs on the happy path and 1.6 µs with the GOAWAY, and 3 more allocations (183 → 186) and 0.14 KiB (22.28 → 22.42 KiB). It is not work on the request path: the same call on a warm connection, `H2PoolSteadyState/callers=1`, reads 33.54 µs on `main`, 33.42 µs in part 2 and 33.88 µs in this PR (30 interleaved runs; p = 0.17 against `main`), and the other warm rows do not move. With the first dial made on the request's own goroutine instead of a goroutine of its own (a scratch variant, not part of this PR) the time is back to `main`'s, although the extra allocations are not all gone (185 and 184 against 183), so the time is the hand-off of the dial to its goroutine and the wait for it. I did not profile that further. (In the 64-request burst above the same variant does not change the time, so that cost is something else, which I did not find either.) The goroutine is what lets a request leave at its own deadline, which is the point of this PR, so I kept it. A peer goes through it when it has no connection, which for a peer whose connection lasts is once; this benchmark's server is what makes it every iteration.

The other rows of the interleaved list under the Benchmarks: the `B/op` of one `H2CConnectionReads` row is 0.25% lower; the `mutex-wait-sec/op` of `H2ConnectionContention/conns=4` is 25% higher (72.5 → 90.9 µs, p = 0.004), a metric whose spread in these runs is 9–960% and whose other three sizes read 70.4 → 70.8, 81.8 → 73.7 and 73.4 → 74.2 µs, while the `sec/op`, `B/op` and `allocs/op` of that benchmark do not move at any size; and the `allocs/op` of the custom-middleware always-GOAWAY path is 3% higher (423.5 → 436.5), a path that retries on a new connection each time, so each of its retries is a cold start too. Out of those 100 rows, five are expected to differ at p ≤ 0.05 by chance alone.

In the CI replay below (six runs on rotating 4-CPU slices; the six runs of this row spread over 16–44% within a tree) the happy path reads 178.4 µs on `main`, 198.4 µs on the second copy of `main`, and 191.2, 193.1, 185.5 and 196.1 µs in parts 1 to 4, none significantly different from `main` (this PR: p = 0.39; the two copies of `main` differ by 11%, p = 0.18), so `benchcompare` does not flag it. The figures of this replay are about four times those above: loopback connections and calls on this machine were that much slower when the replay was run than when the tables above were measured, for every tree alike, and the replay compares trees run together.

CI's `benchcompare` rule (a row at least 50% worse at p ≤ 0.01) applied to the scenario runs above (CI does not run them: the harness is not part of this series): `transport/grpc`:
```
sec/op: PoolSpikeRefusedDials +550.61% (p=0.000)
sec/op: PoolBrokenConnection +64.99% (p=0.000)
B/op: PoolSpikeRefusedDials +128.45% (p=0.000)
B/op: PoolBrokenConnection +93.74% (p=0.000)
allocs/op: PoolSpikeRefusedDials +128.73% (p=0.000)
allocs/op: PoolBrokenConnection +119.39% (p=0.000)
spike-ms: PoolSpikeRefusedDials +554.93% (p=0.000)
```

## Test Plan

Added in this PR (`transport/http/h2_first_dial_test.go`, with real h2c servers and dial hooks):

- Deadlines: `TestH2FirstDialWaitersHonourTheirOwnDeadline`, `TestH2FirstDialOutlivesTheRequestsThatStartedIt` (the dial that requests gave up on goes on and serves the next one), `TestH2FirstDialOutboundCallReturnsAtItsDeadline` (through the Outbound, a client timeout at the deadline).
- Sharing: `TestH2FirstDialIsSharedByConcurrentRequests`, `TestH2FirstDialCreatesOnePoolForConcurrentRequests`, `TestH2FirstDialSkipsTheDialWhenAConnectionAppeared`, `TestH2FirstDialReplacesAConnectionThatIsDraining` (when no connection is active but the pool has one that is draining, the next request dials, as before).
- Failure: `TestH2FirstDialFailureReachesEveryWaiterAndTheNextRequestRetries`, `TestH2FirstDialFailureIsNotRemembered`.
- The code that moved out of the dial's critical section, which the move must not have changed: `TestH2SenderOnAPeerWithAPoolNeverTakesThePoolCreationLock` (a request on a peer that has its pool does not wait for pool creation), `TestH2FirstDialCreatesAPoolWiredForHTTP2` (log prefix, `OnConnAdded`, `StreamState`), `TestH2FirstDialStartsTheScalingMonitor` (a pool with `MinConnections` of 3 fills to 3 as soon as the first connection exists), and `TestH2FirstDialPoolCreatedAsThePeerIsReleasedIsStopped` (a release that lands while the pool is being published must not leave a running pool behind: the window is a few microseconds wide, so the test runs the release against pool creation with a random delay until the pool has landed in it, up to 40,000 times; against a build without the stop it fails in every run (six of six, after between 4 and 1,450 tries), and with the stop it takes about 0.6 s).
- Shutdown: `TestH2FirstDialReleasedPeerFailsWaiters` (releasing the peer while the dial runs fails the waiters and ends the dial goroutine), `TestH2FirstDialStopWhileDialing` (stopping the outbound and transport ends the wait and leaves no goroutine behind: the package's leak check would fail the run).

The existing tests around peer release, transport stop and the pool-creation race (`TestConcurrentReleasePeerAndStop`, `TestH2SenderDoesNotCreatePoolAfterRelease`, `TestH2SenderDoesNotCreatePoolDuringTransportStop`, `TestH2SenderConcurrentFirstDial`, `TestH2SenderReusesExistingConnection`, …) pass unchanged apart from the signature.

How they were checked:

- On this commit on its own: every package builds (`internal/cover` excepted: it does not compile with the Go 1.26 toolchain used here, on `main` as well, because of its pinned `golang.org/x/tools`), `go vet ./transport/...` is clean (its `stdversion` check confirms nothing newer than Go 1.23 is used), and `go test ./transport/internal/connpool/... ./transport/grpc/... ./transport/http/...` passes. On the head of the stack, `go test ./transport/...` and a `-race` run of the three packages pass.
- The new tests were run 20 times under `-race` on 64 CPUs, and 10 times on two CPUs only (so goroutines wait for each other): all 15 tests passed 20 times in a row (http 15).
- Mutation check: with requests waiting for the first dial ignoring their own deadline, 3 of the 15 tests added here fail (`TestH2FirstDialOutboundCallReturnsAtItsDeadline`, `TestH2FirstDialOutlivesTheRequestsThatStartedIt`, `TestH2FirstDialWaitersHonourTheirOwnDeadline`).
- Mutation check: with a dial that starts after a connection appeared dialing a second one, 1 of the 15 tests added here fail (`TestH2FirstDialSkipsTheDialWhenAConnectionAppeared`).
- Mutation check: with the scaling monitor never started, 1 of the 15 tests added here fail (`TestH2FirstDialStartsTheScalingMonitor`).
- Mutation check: with every request taking the pool creation lock, 1 of the 15 tests added here fail (`TestH2SenderOnAPeerWithAPoolNeverTakesThePoolCreationLock`).
- **Mutation sweep.** Each statement this commit adds to production code was changed mechanically, one change at a time (a comparison or boolean operator flipped, an `if` condition forced true or false, a call, an assignment, an increment or a bare `return` deleted, a returned `true` or `false` flipped; log calls left alone), and the tests of the file's package (for `connpool`, also those of the gRPC and HTTP transports) were run on each change, 8 changes at a time, each run in a network namespace of its own because some existing tests listen on fixed ports (`127.0.0.1:8888`, for one). That is 32 changes; 0 do not compile, and the tests fail on 32 of the other 32. As a control, 8 unchanged copies went through the same runs, and all of them passed. None survives.
- Lint: `gofmt -s`, `goimports`, `go vet`, `golint`, `staticcheck` and `errcheck -ignoretests` report nothing in the three packages.
- CI's benchmark run replayed on 4-CPU slices (the trees rotated over six slices, as described in part 1), `main` vs this PR (cumulative) and part 2 vs this PR (as CI will see it once part 2 has landed):

**CI regression rule: no row flagged.** (289 rows compared, 2 changed significantly)

<details><summary>CI benchmark replay, main vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ConfigResolverGet/ProviderUnchanged` | sec/op | 40.24n | 40.36n | +0.30% (p=0.037 n=6) |
| `ConfigResolverGet/ProviderUnchangedParallel` | sec/op | 6.857n | 7.067n | +3.06% (p=0.002 n=6) |

</details>

Two rows differ, both `ConfigResolverGet` (+0.3% and +3.1%).

(Noise floor: two copies of `main` put through the same replay differ at p ≤ 0.05 in 0 of the 289 rows.)

**CI regression rule: no row flagged.** (289 rows compared, 2 changed significantly)

<details><summary>CI benchmark replay, part 2 vs this PR: rows that changed significantly</summary>

| Benchmark | Metric | Before | After | Change |
|---|---|---|---|---|
| `ConfigResolverGet/ProviderUnchanged` | sec/op | 39.83n | 40.36n | +1.33% (p=0.002 n=6) |
| `HTTP2GoAway/saddest_path:_no-op_middleware,_always_GOAWAY,_invalid_Request.Body` | B/op | 69.78Ki | 86.23Ki | +23.57% (p=0.002 n=6) |

</details>

Two rows differ from part 2: `ConfigResolverGet/ProviderUnchanged` (+1.3%) and the `B/op` of `HTTP2GoAway` on the path with a no-op middleware, an always-GOAWAY server and an invalid `Request.Body` (+23.6%, p = 0.002). Each iteration of that path is a single run of one second, so its `B/op` is the memory allocated by that one run, and in every tree, the two copies of `main` included, its six values lie on three levels about 16 KiB apart (about 55, 72 and 88 KB; the other always-GOAWAY paths show the same levels), so which level a run lands on decides the row. Its `allocs/op` does not change significantly, and the change is below the 50% of the rule.

## Risk

[ ]Low
[x]Medium
[ ]High

### Reason:
This rewrites the cold-start path that every HTTP/2 peer goes through once: the lock-free join of a shared dial replaces a mutex around the dial. The fast path for a peer that has a connection is unchanged (`PickConn`, then return). The pool-creation locking, and the checks `ReleasePeer` and `Stop` rely on, are the same code in a smaller critical section, and the tests for releasing a peer and stopping the transport while a dial is running cover them. The one observable trade-off is the fan-out of a failed first dial to every waiting request, described above.

RELEASE NOTES:
HTTP/2: the first connection to a peer is dialed once and shared by every request waiting for it, and a request waiting for it now returns at its own deadline instead of when the dial finishes.
