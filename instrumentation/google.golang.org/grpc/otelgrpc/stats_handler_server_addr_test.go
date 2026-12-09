// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelgrpc

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/semconv/v1.45.0/rpcconv"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc/metadata"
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

func collectServerDurationAttrs(t *testing.T, reader *sdkmetric.ManualReader) attribute.Set {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 1)
	m := rm.ScopeMetrics[0].Metrics[0]
	require.Equal(t, (rpcconv.ServerCallDuration{}).Name(), m.Name)
	hist, ok := m.Data.(metricdata.Histogram[float64])
	require.True(t, ok)
	require.Len(t, hist.DataPoints, 1)
	return hist.DataPoints[0].Attributes
}

func TestServerHandlerMetricServerAddrOptIn(t *testing.T) {
	const optInEnvKey = "OTEL_GO_X_RPC_METRICS_OPTIN"
	tcpIPv4 := &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 50051}
	unixAddr := &net.UnixAddr{Name: "/tmp/grpc.sock", Net: "unix"}
	unixColonAddr := &net.UnixAddr{Name: "/tmp/grpc:50051", Net: "unix"}

	staticAttr := attribute.String("static.key", "static-val")
	dynamicAttr := attribute.String("dynamic.key", "dynamic-val")
	customMetricOpts := []Option{
		WithMetricAttributes(staticAttr),
		WithMetricAttributesFn(func(context.Context) []attribute.KeyValue {
			return []attribute.KeyValue{dynamicAttr}
		}),
	}

	baseAttrs := []attribute.KeyValue{
		semconv.RPCMethod("pkg.Service/Method"),
		semconv.RPCSystemNameGRPC,
		semconv.RPCStatusCode("OK"),
	}
	withBase := func(extra ...attribute.KeyValue) []attribute.KeyValue {
		return append(append([]attribute.KeyValue{}, baseAttrs...), extra...)
	}

	tests := []struct {
		name           string
		unsetEnv       bool
		envVal         string
		localAddr      net.Addr
		header         metadata.MD
		noopTracer     bool
		extraOpts      []Option
		wantMetricAttr []attribute.KeyValue
		wantSpanAddr   []attribute.KeyValue
	}{
		{
			name:           "unset defaults off while span still records LocalAddr",
			unsetEnv:       true,
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: baseAttrs,
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "empty env defaults off",
			envVal:         "",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: baseAttrs,
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "unknown opt-in value defaults off",
			envVal:         "unknown.attribute",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: baseAttrs,
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "server.address only from authority differing from LocalAddr",
			envVal:         "server.address",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "server.port only from authority differing from LocalAddr",
			envVal:         "server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: withBase(semconv.ServerPort(443)),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "server.address and server.port from authority differing from LocalAddr",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example"), semconv.ServerPort(443)),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "whitespace around opt-in values",
			envVal:         " server.address , server.port ",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example"), semconv.ServerPort(443)),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "authority without port emits server.address only",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "authority without port with server.port only emits neither",
			envVal:         "server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example"),
			wantMetricAttr: baseAttrs,
		},
		{
			name:           "bracketed ipv6 authority with port",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "[::1]:443"),
			wantMetricAttr: withBase(semconv.ServerAddress("::1"), semconv.ServerPort(443)),
		},
		{
			name:           "bracketed ipv6 authority without port",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "[::1]"),
			wantMetricAttr: withBase(semconv.ServerAddress("::1")),
		},
		{
			name:           "unclosed bracket ipv6 authority omits both",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "[::1"),
			wantMetricAttr: baseAttrs,
		},
		{
			name:           "nested bracket ipv6 authority omits both",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "[[::1]"),
			wantMetricAttr: baseAttrs,
		},
		{
			name:           "unbracketed ipv6 authority omits both",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "::1"),
			wantMetricAttr: baseAttrs,
		},
		{
			name:           "trailing garbage after ipv6 bracket omits both",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "[::1]extra"),
			wantMetricAttr: baseAttrs,
		},
		{
			name:           "empty port omits server.port on metrics",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example")),
		},
		{
			name:           "zero port omits server.port on metrics",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:0"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example")),
		},
		{
			name:           "negative port omits server.port on metrics",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:-1"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example")),
		},
		{
			name:           "out-of-range port omits server.port on metrics",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:65536"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example")),
		},
		{
			name:           "non-numeric port omits server.port on metrics",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:https"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example")),
		},
		{
			name:           "empty host with valid port emits server.port only on metrics",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", ":50051"),
			wantMetricAttr: withBase(semconv.ServerPort(50051)),
		},
		{
			name:           "empty authority omits both on metrics",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", ""),
			wantMetricAttr: baseAttrs,
		},
		{
			name:           "nil header omits both on metrics while span still records LocalAddr",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         nil,
			wantMetricAttr: baseAttrs,
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "nil LocalAddr still records metric attributes from authority",
			envVal:         "server.address,server.port",
			localAddr:      nil,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example"), semconv.ServerPort(443)),
		},
		{
			name:           "unix socket LocalAddr preserves span path while metrics use authority",
			envVal:         "server.address,server.port",
			localAddr:      unixAddr,
			header:         metadata.Pairs(":authority", "localhost"),
			wantMetricAttr: withBase(semconv.ServerAddress("localhost")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("/tmp/grpc.sock")},
		},
		{
			name:           "unix socket containing colon preserves full path on span and uses authority on metrics",
			envVal:         "server.address,server.port",
			localAddr:      unixColonAddr,
			header:         metadata.Pairs(":authority", "localhost"),
			wantMetricAttr: withBase(semconv.ServerAddress("localhost")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("/tmp/grpc:50051")},
		},
		{
			name:           "records metrics when tracer is noop",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			noopTracer:     true,
			wantMetricAttr: withBase(semconv.ServerAddress("api.example"), semconv.ServerPort(443)),
		},
		{
			name:           "preserves WithMetricAttributes and WithMetricAttributesFn when opted in",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			extraOpts:      customMetricOpts,
			wantMetricAttr: withBase(staticAttr, dynamicAttr, semconv.ServerAddress("api.example"), semconv.ServerPort(443)),
		},
		{
			name:           "preserves WithMetricAttributes and WithMetricAttributesFn when opted out",
			envVal:         "",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			extraOpts:      customMetricOpts,
			wantMetricAttr: withBase(staticAttr, dynamicAttr),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(optInEnvKey, tt.envVal)
			if tt.unsetEnv {
				require.NoError(t, os.Unsetenv(optInEnvKey))
			}

			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { assert.NoError(t, mp.Shutdown(context.WithoutCancel(t.Context()))) })

			opts := []Option{
				WithMeterProvider(mp),
				WithPropagators(propagation.TraceContext{}),
			}
			var sr *tracetest.SpanRecorder
			if tt.noopTracer {
				opts = append(opts, WithTracerProvider(tracenoop.NewTracerProvider()))
			} else {
				sr = tracetest.NewSpanRecorder()
				tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
				t.Cleanup(func() { assert.NoError(t, tp.Shutdown(context.WithoutCancel(t.Context()))) })
				opts = append(opts, WithTracerProvider(tp))
			}
			opts = append(opts, tt.extraOpts...)

			h := NewServerHandler(opts...)
			ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/pkg.Service/Method"})
			h.HandleRPC(ctx, &stats.InHeader{LocalAddr: tt.localAddr, Header: tt.header})
			now := time.Now()
			h.HandleRPC(ctx, &stats.End{BeginTime: now, EndTime: now.Add(time.Millisecond)})

			gotAttrs := collectServerDurationAttrs(t, reader)
			assert.Equal(t, attribute.NewSet(tt.wantMetricAttr...), gotAttrs)

			if sr != nil && len(tt.wantSpanAddr) > 0 {
				spans := sr.Ended()
				require.Len(t, spans, 1)
				assert.ElementsMatch(t, withBase(tt.wantSpanAddr...), spans[0].Attributes())
			}
		})
	}
}

func TestServerHandlerMetricServerAddrOptInSnapshotAtConstruction(t *testing.T) {
	const optInEnvKey = "OTEL_GO_X_RPC_METRICS_OPTIN"
	header := metadata.Pairs(":authority", "api.example:443")

	t.Run("disabled at construction ignores later opt-in", func(t *testing.T) {
		t.Setenv(optInEnvKey, "")

		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		t.Cleanup(func() { assert.NoError(t, mp.Shutdown(context.WithoutCancel(t.Context()))) })

		h := NewServerHandler(
			WithMeterProvider(mp),
			WithTracerProvider(tracenoop.NewTracerProvider()),
		)

		t.Setenv(optInEnvKey, "server.address,server.port")

		ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/pkg.Service/Method"})
		h.HandleRPC(ctx, &stats.InHeader{Header: header})
		now := time.Now()
		h.HandleRPC(ctx, &stats.End{BeginTime: now, EndTime: now.Add(time.Millisecond)})

		gotAttrs := collectServerDurationAttrs(t, reader)
		assert.False(t, gotAttrs.HasValue(semconv.ServerAddressKey))
		assert.False(t, gotAttrs.HasValue(semconv.ServerPortKey))
	})

	t.Run("enabled at construction ignores later opt-out", func(t *testing.T) {
		t.Setenv(optInEnvKey, "server.address,server.port")

		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		t.Cleanup(func() { assert.NoError(t, mp.Shutdown(context.WithoutCancel(t.Context()))) })

		h := NewServerHandler(
			WithMeterProvider(mp),
			WithTracerProvider(tracenoop.NewTracerProvider()),
		)

		t.Setenv(optInEnvKey, "")

		ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/pkg.Service/Method"})
		h.HandleRPC(ctx, &stats.InHeader{Header: header})
		now := time.Now()
		h.HandleRPC(ctx, &stats.End{BeginTime: now, EndTime: now.Add(time.Millisecond)})

		gotAttrs := collectServerDurationAttrs(t, reader)
		addrVal, ok := gotAttrs.Value(semconv.ServerAddressKey)
		require.True(t, ok)
		assert.Equal(t, "api.example", addrVal.AsString())
		portVal, ok := gotAttrs.Value(semconv.ServerPortKey)
		require.True(t, ok)
		assert.Equal(t, int64(443), portVal.AsInt64())
	})
}
