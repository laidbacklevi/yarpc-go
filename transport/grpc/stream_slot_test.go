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

package grpc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/opentracing/opentracing-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/yarpc/api/transport"
)

// failingInjectTracer is a tracer that cannot inject a span's context into the
// headers of a request.
type failingInjectTracer struct{ opentracing.NoopTracer }

func (failingInjectTracer) Inject(opentracing.SpanContext, interface{}, interface{}) error {
	return errors.New("test: inject failed")
}

// peerOf returns the peer behind an outbound that has one.
func peerOf(t *testing.T, out *Outbound) *grpcPeer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, onFinish, err := out.Chooser().Choose(ctx, nil)
	require.NoError(t, err)
	onFinish(nil)
	return p.(*grpcPeer)
}

// streamsHeld is the number of streams the peer's connections are carrying, as
// the pool counts them.
func streamsHeld(p *grpcPeer) (n int32) {
	for _, w := range p.pool.LoadConns() {
		n += w.StreamCount()
	}
	return n
}

// startedSingleOutbound is an outbound to an address nothing listens on, which
// is enough for the calls that fail before they reach the network.
func startedSingleOutbound(t *testing.T, tr *Transport) *Outbound {
	t.Helper()
	require.NoError(t, tr.Start())
	t.Cleanup(func() { assert.NoError(t, tr.Stop()) })
	out := tr.NewSingleOutbound("127.0.0.1:1")
	require.NoError(t, out.Start())
	t.Cleanup(func() { assert.NoError(t, out.Stop()) })
	return out
}

func rawStreamRequest() *transport.StreamRequest {
	return &transport.StreamRequest{Meta: &transport.RequestMeta{
		Caller: "caller", Service: "service", Encoding: "raw", Procedure: "stream",
	}}
}

// A call claims a stream on a connection before it is made, and the claim is
// given back when the call is done, whether it succeeded or not: a claim that
// is never given back would keep a connection that is retiring open for good,
// and count against the connection's load.
func TestUnaryCallsGiveBackTheirStreamSlot(t *testing.T) {
	te := testEnvOptions{TransportOptions: []TransportOption{WithDynamicConnectionScaling(false)}}
	te.do(t, func(t *testing.T, e *testEnv) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		p := peerOf(t, e.Outbound)

		require.NoError(t, e.SetValueYARPC(ctx, "foo", "bar"))
		_, err := e.GetValueYARPC(ctx, "missing")
		require.Error(t, err)

		assert.Zero(t, streamsHeld(p), "the calls are done")
	})
}

func TestStreamThatCannotInjectItsTraceGivesBackItsStreamSlot(t *testing.T) {
	out := startedSingleOutbound(t, NewTransport(
		WithDynamicConnectionScaling(false),
		Tracer(failingInjectTracer{}),
	))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := out.CallStream(ctx, rawStreamRequest())

	require.Error(t, err)
	assert.Zero(t, streamsHeld(peerOf(t, out)))
}

// grpc-go ends the RPC itself, and so reports it finished, when a stream cannot
// be created because its channel is closed, and the stream's own release must
// not follow it: the slot is given back once.
func TestStreamOnAClosedChannelGivesBackItsStreamSlotOnce(t *testing.T) {
	out := startedSingleOutbound(t, NewTransport(WithDynamicConnectionScaling(false)))
	p := peerOf(t, out)
	conns := p.pool.LoadConns()
	require.Len(t, conns, 1)
	require.NoError(t, conns[0].Conn.Close())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := out.CallStream(ctx, rawStreamRequest())

	require.Error(t, err)
	assert.Zero(t, conns[0].StreamCount())
}
