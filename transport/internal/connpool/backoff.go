// Copyright (c) 2026 Uber Technologies, Inc.
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.

package connpool

import (
	"math/rand/v2"
	"sync"
	"time"
)

// The pool backs off from dialing after a failed dial or a MarkFailed
// connection, so an unreachable destination is not redialed by every call.
// Variables so tests can shorten them.
var (
	dialBackoffBase = 200 * time.Millisecond
	dialBackoffMax  = 30 * time.Second
)

// dialBackoff tracks consecutive connect failures. It is off the request hot
// path, so a mutex is enough.
type dialBackoff struct {
	mu       sync.Mutex
	failures int
	next     time.Time
	lastErr  error
}

// fail records a failure at now. Failures during a running backoff (e.g. the
// rest of a parallel dial batch) do not lengthen it.
func (b *dialBackoff) fail(now time.Time, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastErr = err
	if now.Before(b.next) {
		return
	}
	b.failures++
	b.next = now.Add(backoffDelay(b.failures))
}

// succeed ends the backoff: a connection became usable.
func (b *dialBackoff) succeed() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures = 0
	b.next = time.Time{}
	b.lastErr = nil
}

// remaining returns how long dialing is suspended at now, and the error that
// suspended it. Both are zero when dialing is allowed.
func (b *dialBackoff) remaining(now time.Time) (time.Duration, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !now.Before(b.next) {
		return 0, nil
	}
	return b.next.Sub(now), b.lastErr
}

// backoffDelay is dialBackoffBase doubled per consecutive failure, capped at
// dialBackoffMax, with ±20% jitter so clients do not reconnect in lockstep.
func backoffDelay(failures int) time.Duration {
	d := dialBackoffMax
	if failures >= 1 && failures < 32 {
		if x := dialBackoffBase << (failures - 1); x > 0 && x < d {
			d = x
		}
	}
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}
