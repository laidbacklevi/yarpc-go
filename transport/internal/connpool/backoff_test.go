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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withDialBackoff sets the backoff schedule for the length of a test, so that
// tests of a pool that backs off do not wait for the real one.
func withDialBackoff(t *testing.T, base, max time.Duration) {
	t.Helper()
	oldBase, oldMax := dialBackoffBase, dialBackoffMax
	dialBackoffBase, dialBackoffMax = base, max
	t.Cleanup(func() { dialBackoffBase, dialBackoffMax = oldBase, oldMax })
}

func TestBackoffDelay(t *testing.T) {
	tests := []struct {
		failures int
		want     time.Duration
	}{
		{failures: 1, want: 200 * time.Millisecond},
		{failures: 2, want: 400 * time.Millisecond},
		{failures: 3, want: 800 * time.Millisecond},
		{failures: 4, want: 1600 * time.Millisecond},
		{failures: 8, want: 25600 * time.Millisecond},
		{failures: 9, want: 30 * time.Second},
		{failures: 20, want: 30 * time.Second},
		{failures: 31, want: 30 * time.Second},
		{failures: 32, want: 30 * time.Second},
		{failures: 1 << 20, want: 30 * time.Second},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("failures=%d", tt.failures), func(t *testing.T) {
			// Every delay is the schedule's value spread by up to 20% either way.
			for range 50 {
				got := backoffDelay(tt.failures)
				assert.GreaterOrEqual(t, got, time.Duration(float64(tt.want)*0.8))
				assert.LessOrEqual(t, got, time.Duration(float64(tt.want)*1.2))
			}
		})
	}
}

func TestBackoffDelaySpreadsRetries(t *testing.T) {
	seen := make(map[time.Duration]struct{})
	for range 100 {
		seen[backoffDelay(3)] = struct{}{}
	}
	assert.Greater(t, len(seen), 10, "clients of a destination that comes back must not all return at once")
}

func TestBackoffDelayFollowsTheConfiguredSchedule(t *testing.T) {
	withDialBackoff(t, 10*time.Millisecond, 50*time.Millisecond)

	assert.LessOrEqual(t, backoffDelay(1), 12*time.Millisecond)
	assert.LessOrEqual(t, backoffDelay(2), 24*time.Millisecond)
	assert.LessOrEqual(t, backoffDelay(10), 60*time.Millisecond)
	assert.GreaterOrEqual(t, backoffDelay(10), 40*time.Millisecond)
}

func TestDialBackoff(t *testing.T) {
	t.Run("a new backoff allows dialing", func(t *testing.T) {
		var b dialBackoff
		d, err := b.remaining(time.Now())
		assert.Zero(t, d)
		assert.NoError(t, err)
	})

	t.Run("a failure suspends dialing, with the error that did it", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		boom := errors.New("boom")

		b.fail(now, boom)

		d, err := b.remaining(now)
		assert.Greater(t, d, time.Duration(0))
		assert.Equal(t, boom, err)
	})

	t.Run("dialing is allowed again once the delay has passed", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		b.fail(now, errors.New("boom"))

		d, err := b.remaining(now.Add(time.Minute))

		assert.Zero(t, d)
		assert.NoError(t, err)
	})

	t.Run("failures that arrive together do not lengthen it", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		b.fail(now, errors.New("first"))
		first, _ := b.remaining(now)

		for range 10 {
			b.fail(now, errors.New("same batch"))
		}

		after, err := b.remaining(now)
		assert.Equal(t, first, after, "the dials of one batch fail together, and are one failure")
		assert.EqualError(t, err, "same batch", "the latest error is the one reported")
		assert.Equal(t, 1, b.failures)
	})

	t.Run("a failure after the delay has passed doubles the next", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		b.fail(now, errors.New("one"))
		later := now.Add(time.Minute)

		b.fail(later, errors.New("two"))

		assert.Equal(t, 2, b.failures)
		d, _ := b.remaining(later)
		assert.GreaterOrEqual(t, d, time.Duration(float64(400*time.Millisecond)*0.8))
		assert.LessOrEqual(t, d, time.Duration(float64(400*time.Millisecond)*1.2))
	})

	t.Run("a success ends it", func(t *testing.T) {
		var b dialBackoff
		now := time.Now()
		b.fail(now, errors.New("one"))
		b.fail(now.Add(time.Minute), errors.New("two"))

		b.succeed()

		d, err := b.remaining(now)
		assert.Zero(t, d)
		assert.NoError(t, err)
		b.fail(now, errors.New("again"))
		assert.Equal(t, 1, b.failures, "the schedule starts over")
	})
}

func TestDialBackoffIsSafeForConcurrentUse(t *testing.T) {
	var b dialBackoff
	done := make(chan struct{})
	for range 8 {
		go func() {
			defer func() { done <- struct{}{} }()
			for range 200 {
				now := time.Now()
				b.fail(now, errors.New("boom"))
				_, _ = b.remaining(now)
				b.succeed()
			}
		}()
	}
	for range 8 {
		require.Eventually(t, func() bool {
			select {
			case <-done:
				return true
			default:
				return false
			}
		}, 5*time.Second, time.Millisecond)
	}
}
