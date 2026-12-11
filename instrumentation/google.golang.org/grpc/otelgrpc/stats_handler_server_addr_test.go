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
	metricnoop "go.opentelemetry.io/otel/metric/noop"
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

// TestClientHandlerUsesDialTargetWhenPresent verifies that when dialTargetContextKey
// is seeded (as NewClientOptions interceptors will do), server.address is taken
// from the dial target hostname on both success and failure paths.
func TestClientHandlerUsesDialTargetWhenPresent(t *testing.T) {
	remoteAddr := &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 9090}

	tests := []struct {
		name        string
		dialTarget  string
		wantAddress string
		wantPort    int
	}{
		{
			name:        "dns canonical",
			dialTarget:  "dns:///myservice:443",
			wantAddress: "myservice",
			wantPort:    443,
		},
		{
			name:        "passthrough canonical",
			dialTarget:  "passthrough:///myservice:443",
			wantAddress: "myservice",
			wantPort:    443,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name+"/failure/OutHeader absent", func(t *testing.T) {
			h, sr := newClientHandlerForAddrTest(t)
			ctx := context.WithValue(t.Context(), dialTargetContextKey{}, tt.dialTarget)

			runRPC(ctx, t, h, nil)

			spans := sr.Ended()
			require.Len(t, spans, 1)
			attrs := spans[0].Attributes()
			assert.Contains(t, attrs, semconv.ServerAddress(tt.wantAddress))
			assert.Contains(t, attrs, semconv.ServerPort(tt.wantPort))
		})

		t.Run(tt.name+"/success/OutHeader fires but hostname wins", func(t *testing.T) {
			h, sr := newClientHandlerForAddrTest(t)
			ctx := context.WithValue(t.Context(), dialTargetContextKey{}, tt.dialTarget)

			runRPC(ctx, t, h, remoteAddr)

			spans := sr.Ended()
			require.Len(t, spans, 1)
			attrs := spans[0].Attributes()
			assert.Contains(t, attrs, semconv.ServerAddress(tt.wantAddress))
			assert.Contains(t, attrs, semconv.ServerPort(tt.wantPort))
			assert.NotContains(t, attrs, semconv.ServerAddress("192.0.2.1"))
		})
	}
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
		noopMeter      bool
		extraOpts      []Option
		wantMetricAttr []attribute.KeyValue
		wantSpanAddr   []attribute.KeyValue
	}{
		{
			name:           "unset defaults off on metrics while span records authority",
			unsetEnv:       true,
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: baseAttrs,
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example"), semconv.ServerPort(443)},
		},
		{
			name:           "empty env defaults off on metrics while span records authority",
			envVal:         "",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: baseAttrs,
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example"), semconv.ServerPort(443)},
		},
		{
			name:           "unknown opt-in value defaults off on metrics while span records authority",
			envVal:         "unknown.attribute",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: baseAttrs,
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example"), semconv.ServerPort(443)},
		},
		{
			name:           "server.address only from authority differing from LocalAddr",
			envVal:         "server.address",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example"), semconv.ServerPort(443)},
		},
		{
			name:           "server.port only from authority differing from LocalAddr",
			envVal:         "server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: withBase(semconv.ServerPort(443)),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example"), semconv.ServerPort(443)},
		},
		{
			name:           "server.address and server.port from authority differing from LocalAddr",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example"), semconv.ServerPort(443)),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example"), semconv.ServerPort(443)},
		},
		{
			name:           "whitespace around opt-in values",
			envVal:         " server.address , server.port ",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example"), semconv.ServerPort(443)),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example"), semconv.ServerPort(443)},
		},
		{
			name:           "authority without port emits server.address only",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example")},
		},
		{
			name:           "authority without port with server.port only emits neither on metrics",
			envVal:         "server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example"),
			wantMetricAttr: baseAttrs,
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example")},
		},
		{
			name:           "bracketed ipv6 authority with port",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "[::1]:443"),
			wantMetricAttr: withBase(semconv.ServerAddress("::1"), semconv.ServerPort(443)),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("::1"), semconv.ServerPort(443)},
		},
		{
			name:           "bracketed ipv6 authority without port",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "[::1]"),
			wantMetricAttr: withBase(semconv.ServerAddress("::1")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("::1")},
		},
		{
			name:           "empty bracketed ipv6 authority omits both",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "[]"),
			wantMetricAttr: baseAttrs,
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
			name:           "empty port omits server.port",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example")},
		},
		{
			name:           "zero port omits server.port",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:0"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example")},
		},
		{
			name:           "negative port omits server.port",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:-1"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example")},
		},
		{
			name:           "out-of-range port omits server.port",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:65536"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example")},
		},
		{
			name:           "non-numeric port omits server.port",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:https"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example")},
		},
		{
			name:           "empty host with valid port emits server.port only on metrics and omits both on span",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", ":50051"),
			wantMetricAttr: withBase(semconv.ServerPort(50051)),
		},
		{
			name:           "empty bracketed host with valid port emits server.port only on metrics and omits both on span",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "[]:50051"),
			wantMetricAttr: withBase(semconv.ServerPort(50051)),
		},
		{
			name:           "empty authority omits both",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", ""),
			wantMetricAttr: baseAttrs,
		},
		{
			name:           "missing authority header omits both without falling back to LocalAddr",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs("x-other", "value"),
			wantMetricAttr: baseAttrs,
		},
		{
			name:           "nil header omits both without falling back to LocalAddr",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         nil,
			wantMetricAttr: baseAttrs,
		},
		{
			name:           "nil LocalAddr still records span and metric attributes from authority",
			envVal:         "server.address,server.port",
			localAddr:      nil,
			header:         metadata.Pairs(":authority", "api.example:443"),
			wantMetricAttr: withBase(semconv.ServerAddress("api.example"), semconv.ServerPort(443)),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example"), semconv.ServerPort(443)},
		},
		{
			name:           "unix socket LocalAddr uses authority on both span and metrics",
			envVal:         "server.address,server.port",
			localAddr:      unixAddr,
			header:         metadata.Pairs(":authority", "localhost"),
			wantMetricAttr: withBase(semconv.ServerAddress("localhost")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("localhost")},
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
			name:         "records span when meter is noop",
			envVal:       "server.address,server.port",
			localAddr:    tcpIPv4,
			header:       metadata.Pairs(":authority", "api.example:443"),
			noopMeter:    true,
			wantSpanAddr: []attribute.KeyValue{semconv.ServerAddress("api.example"), semconv.ServerPort(443)},
		},
		{
			name:           "preserves WithMetricAttributes and WithMetricAttributesFn when opted in",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			extraOpts:      customMetricOpts,
			wantMetricAttr: withBase(staticAttr, dynamicAttr, semconv.ServerAddress("api.example"), semconv.ServerPort(443)),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example"), semconv.ServerPort(443)},
		},
		{
			name:           "preserves WithMetricAttributes and WithMetricAttributesFn when opted out",
			envVal:         "",
			localAddr:      tcpIPv4,
			header:         metadata.Pairs(":authority", "api.example:443"),
			extraOpts:      customMetricOpts,
			wantMetricAttr: withBase(staticAttr, dynamicAttr),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("api.example"), semconv.ServerPort(443)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(optInEnvKey, tt.envVal)
			if tt.unsetEnv {
				require.NoError(t, os.Unsetenv(optInEnvKey))
			}

			opts := []Option{
				WithPropagators(propagation.TraceContext{}),
			}
			var reader *sdkmetric.ManualReader
			if tt.noopMeter {
				opts = append(opts, WithMeterProvider(metricnoop.NewMeterProvider()))
			} else {
				reader = sdkmetric.NewManualReader()
				mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
				t.Cleanup(func() { assert.NoError(t, mp.Shutdown(context.WithoutCancel(t.Context()))) })
				opts = append(opts, WithMeterProvider(mp))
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

			if reader != nil {
				gotAttrs := collectServerDurationAttrs(t, reader)
				assert.Equal(t, attribute.NewSet(tt.wantMetricAttr...), gotAttrs)
			}

			if sr != nil {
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

func TestServerHandlerSpanAuthorityWithoutTagRPC(t *testing.T) {
	t.Setenv("OTEL_GO_X_RPC_METRICS_OPTIN", "server.address,server.port")

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	t.Cleanup(func() { assert.NoError(t, tp.Shutdown(context.WithoutCancel(t.Context()))) })

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { assert.NoError(t, mp.Shutdown(context.WithoutCancel(t.Context()))) })

	h := NewServerHandler(
		WithTracerProvider(tp),
		WithMeterProvider(mp),
	)

	ctx, span := tp.Tracer("test").Start(t.Context(), "manual")
	h.HandleRPC(ctx, &stats.InHeader{
		LocalAddr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 50051},
		Header:    metadata.Pairs(":authority", "api.example:443"),
	})
	span.End()

	spans := sr.Ended()
	require.Len(t, spans, 1)
	assert.ElementsMatch(t, []attribute.KeyValue{
		semconv.ServerAddress("api.example"),
		semconv.ServerPort(443),
	}, spans[0].Attributes())
}
