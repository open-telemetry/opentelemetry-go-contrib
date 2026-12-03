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

type staticAddr string

func (staticAddr) Network() string  { return "custom" }
func (a staticAddr) String() string { return string(a) }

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
	tcpIPv6 := &net.TCPAddr{IP: net.IPv6loopback, Port: 50051}
	tcpPortZero := &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 0}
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

	tests := []struct {
		name           string
		unsetEnv       bool
		envVal         string
		localAddr      net.Addr
		noopTracer     bool
		extraOpts      []Option
		wantMetricAttr []attribute.KeyValue
		wantSpanAddr   []attribute.KeyValue
	}{
		{
			name:           "unset defaults off while span still records address and port",
			unsetEnv:       true,
			localAddr:      tcpIPv4,
			wantMetricAttr: baseAttrs,
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "empty env defaults off",
			envVal:         "",
			localAddr:      tcpIPv4,
			wantMetricAttr: baseAttrs,
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "unknown opt-in value defaults off",
			envVal:         "unknown.attribute",
			localAddr:      tcpIPv4,
			wantMetricAttr: baseAttrs,
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "server.address only",
			envVal:         "server.address",
			localAddr:      tcpIPv4,
			wantMetricAttr: append(append([]attribute.KeyValue{}, baseAttrs...), semconv.ServerAddress("192.0.2.10")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "server.port only",
			envVal:         "server.port",
			localAddr:      tcpIPv4,
			wantMetricAttr: append(append([]attribute.KeyValue{}, baseAttrs...), semconv.ServerPort(50051)),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "server.address and server.port",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			wantMetricAttr: append(append([]attribute.KeyValue{}, baseAttrs...), semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "whitespace around values",
			envVal:         " server.address , server.port ",
			localAddr:      tcpIPv4,
			wantMetricAttr: append(append([]attribute.KeyValue{}, baseAttrs...), semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)},
		},
		{
			name:           "ipv6 address and port",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv6,
			wantMetricAttr: append(append([]attribute.KeyValue{}, baseAttrs...), semconv.ServerAddress("::1"), semconv.ServerPort(50051)),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("::1"), semconv.ServerPort(50051)},
		},
		{
			name:           "unix socket omits server.port",
			envVal:         "server.address,server.port",
			localAddr:      unixAddr,
			wantMetricAttr: append(append([]attribute.KeyValue{}, baseAttrs...), semconv.ServerAddress("/tmp/grpc.sock")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("/tmp/grpc.sock")},
		},
		{
			name:           "unix socket with server.port only emits neither",
			envVal:         "server.port",
			localAddr:      unixAddr,
			wantMetricAttr: baseAttrs,
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("/tmp/grpc.sock")},
		},
		{
			name:           "unix socket containing colon preserves full path and omits server.port",
			envVal:         "server.address,server.port",
			localAddr:      unixColonAddr,
			wantMetricAttr: append(append([]attribute.KeyValue{}, baseAttrs...), semconv.ServerAddress("/tmp/grpc:50051")),
			wantSpanAddr:   []attribute.KeyValue{semconv.ServerAddress("/tmp/grpc:50051")},
		},
		{
			name:           "zero port omits server.port on metrics",
			envVal:         "server.address,server.port",
			localAddr:      tcpPortZero,
			wantMetricAttr: append(append([]attribute.KeyValue{}, baseAttrs...), semconv.ServerAddress("192.0.2.10")),
		},
		{
			name:           "negative port omits server.port on metrics",
			envVal:         "server.address,server.port",
			localAddr:      staticAddr("192.0.2.10:-1"),
			wantMetricAttr: append(append([]attribute.KeyValue{}, baseAttrs...), semconv.ServerAddress("192.0.2.10")),
		},
		{
			name:           "empty host with valid port emits server.port only on metrics",
			envVal:         "server.address,server.port",
			localAddr:      staticAddr(":50051"),
			wantMetricAttr: append(append([]attribute.KeyValue{}, baseAttrs...), semconv.ServerPort(50051)),
		},
		{
			name:           "empty local address string omits both on metrics",
			envVal:         "server.address,server.port",
			localAddr:      staticAddr(""),
			wantMetricAttr: baseAttrs,
		},
		{
			name:           "nil LocalAddr omits both",
			envVal:         "server.address,server.port",
			localAddr:      nil,
			wantMetricAttr: baseAttrs,
		},
		{
			name:           "records metrics when tracer is noop",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			noopTracer:     true,
			wantMetricAttr: append(append([]attribute.KeyValue{}, baseAttrs...), semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)),
		},
		{
			name:           "preserves WithMetricAttributes and WithMetricAttributesFn when opted in",
			envVal:         "server.address,server.port",
			localAddr:      tcpIPv4,
			extraOpts:      customMetricOpts,
			wantMetricAttr: append(append([]attribute.KeyValue{}, baseAttrs...), staticAttr, dynamicAttr, semconv.ServerAddress("192.0.2.10"), semconv.ServerPort(50051)),
		},
		{
			name:           "preserves WithMetricAttributes and WithMetricAttributesFn when opted out",
			envVal:         "",
			localAddr:      tcpIPv4,
			extraOpts:      customMetricOpts,
			wantMetricAttr: append(append([]attribute.KeyValue{}, baseAttrs...), staticAttr, dynamicAttr),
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
			h.HandleRPC(ctx, &stats.InHeader{LocalAddr: tt.localAddr})
			now := time.Now()
			h.HandleRPC(ctx, &stats.End{BeginTime: now, EndTime: now.Add(time.Millisecond)})

			gotAttrs := collectServerDurationAttrs(t, reader)
			assert.Equal(t, attribute.NewSet(tt.wantMetricAttr...), gotAttrs)

			if sr != nil && len(tt.wantSpanAddr) > 0 {
				spans := sr.Ended()
				require.Len(t, spans, 1)
				wantSpanAttrs := append(append([]attribute.KeyValue{}, baseAttrs...), tt.wantSpanAddr...)
				assert.ElementsMatch(t, wantSpanAttrs, spans[0].Attributes())
			}
		})
	}
}

func TestServerHandlerMetricServerAddrOptInSnapshotAtConstruction(t *testing.T) {
	const optInEnvKey = "OTEL_GO_X_RPC_METRICS_OPTIN"
	localAddr := &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 50051}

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
		h.HandleRPC(ctx, &stats.InHeader{LocalAddr: localAddr})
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
		h.HandleRPC(ctx, &stats.InHeader{LocalAddr: localAddr})
		now := time.Now()
		h.HandleRPC(ctx, &stats.End{BeginTime: now, EndTime: now.Add(time.Millisecond)})

		gotAttrs := collectServerDurationAttrs(t, reader)
		addrVal, ok := gotAttrs.Value(semconv.ServerAddressKey)
		require.True(t, ok)
		assert.Equal(t, "192.0.2.10", addrVal.AsString())
		portVal, ok := gotAttrs.Value(semconv.ServerPortKey)
		require.True(t, ok)
		assert.Equal(t, int64(50051), portVal.AsInt64())
	})
}
