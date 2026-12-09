// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelgrpc

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"google.golang.org/grpc/stats"
)

func newClientHandlerForAddrTest(t *testing.T) (*clientHandler, *tracetest.SpanRecorder) {
	t.Helper()
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	h := NewClientHandler(
		WithTracerProvider(tp),
		WithPropagators(propagation.TraceContext{}),
	).(*clientHandler)
	return h, sr
}

func runRPC(ctx context.Context, t *testing.T, h *clientHandler, remoteAddr net.Addr) {
	t.Helper()
	ctx = h.TagRPC(ctx, &stats.RPCTagInfo{FullMethodName: "pkg/Method"})
	h.HandleRPC(ctx, &stats.Begin{Client: true})
	if remoteAddr != nil {
		h.HandleRPC(ctx, &stats.OutHeader{Client: true, RemoteAddr: remoteAddr})
	}
	h.HandleRPC(ctx, &stats.End{Client: true, EndTime: time.Now()})
}

// TestClientHandlerFallsBackToRemoteAddr verifies that without a dial target in
// context (NewClientHandler callers), server.address is taken from the resolved
// RemoteAddr in OutHeader.
func TestClientHandlerFallsBackToRemoteAddr(t *testing.T) {
	h, sr := newClientHandlerForAddrTest(t)

	remoteAddr := &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 9090}
	runRPC(t.Context(), t, h, remoteAddr)

	spans := sr.Ended()
	require.Len(t, spans, 1)
	attrs := spans[0].Attributes()
	assert.Contains(t, attrs, semconv.ServerAddress("192.0.2.1"))
	assert.Contains(t, attrs, semconv.ServerPort(9090))
}

// TestClientHandlerUsesDialTargetWhenPresent verifies that when the client
// interceptors seed dial target attributes, the handler records them on both
// the success and failure paths and ignores the resolved RemoteAddr.
func TestClientHandlerUsesDialTargetWhenPresent(t *testing.T) {
	remoteAddr := &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 9090}
	seeded := []attribute.KeyValue{semconv.ServerAddress("myservice"), semconv.ServerPort(443)}

	for _, tt := range []struct {
		name       string
		remoteAddr net.Addr
	}{
		{name: "failure/OutHeader absent"},
		{name: "success/OutHeader fires but dial target wins", remoteAddr: remoteAddr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, sr := newClientHandlerForAddrTest(t)
			ctx := context.WithValue(t.Context(), dialTargetContextKey{}, dialTarget{owner: h, attrs: seeded})

			runRPC(ctx, t, h, tt.remoteAddr)

			spans := sr.Ended()
			require.Len(t, spans, 1)
			attrs := spans[0].Attributes()
			assert.Contains(t, attrs, semconv.ServerAddress("myservice"))
			assert.Contains(t, attrs, semconv.ServerPort(443))
			assert.NotContains(t, attrs, semconv.ServerAddress("192.0.2.1"))
		})
	}
}

// TestClientHandlerIgnoresForeignDialTarget verifies that a handler ignores
// dial target attributes seeded for another handler, as happens for a nested
// RPC made with a context derived from another client's call. It keeps its
// NewClientHandler behavior: the resolved peer address, if any.
func TestClientHandlerIgnoresForeignDialTarget(t *testing.T) {
	foreign := dialTarget{
		owner: newClientHandler(),
		attrs: []attribute.KeyValue{semconv.ServerAddress("myservice"), semconv.ServerPort(443)},
	}

	t.Run("failure/OutHeader absent", func(t *testing.T) {
		h, sr := newClientHandlerForAddrTest(t)
		runRPC(context.WithValue(t.Context(), dialTargetContextKey{}, foreign), t, h, nil)

		spans := sr.Ended()
		require.Len(t, spans, 1)
		attrs := attribute.NewSet(spans[0].Attributes()...)
		assert.False(t, attrs.HasValue(semconv.ServerAddressKey), "server.address must not be set")
		assert.False(t, attrs.HasValue(semconv.ServerPortKey), "server.port must not be set")
	})

	t.Run("success/OutHeader fires", func(t *testing.T) {
		h, sr := newClientHandlerForAddrTest(t)
		remoteAddr := &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 9090}
		runRPC(context.WithValue(t.Context(), dialTargetContextKey{}, foreign), t, h, remoteAddr)

		spans := sr.Ended()
		require.Len(t, spans, 1)
		attrs := spans[0].Attributes()
		assert.Contains(t, attrs, semconv.ServerAddress("192.0.2.1"))
		assert.Contains(t, attrs, semconv.ServerPort(9090))
		assert.NotContains(t, attrs, semconv.ServerAddress("myservice"))
	})
}
