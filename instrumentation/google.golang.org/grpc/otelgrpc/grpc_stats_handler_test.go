// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelgrpc_test

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/metric/metricdata/metricdatatest"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/semconv/v1.45.0/rpcconv"
	oteltrace "go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	testpb "google.golang.org/grpc/interop/grpc_testing"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc/filters"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc/internal/test"
)

var (
	testSpanAttr   = attribute.String("test_span", "OK")
	testMetricAttr = attribute.String("test_metric", "OK")
)

func TestStatsHandler(t *testing.T) {
	tests := []struct {
		name           string
		filterSvcName  string
		expectRecorded bool
	}{
		{
			name:           "Recorded",
			filterSvcName:  "grpc.testing.TestService",
			expectRecorded: true,
		},
		{
			name:           "Dropped",
			filterSvcName:  "grpc.testing.OtherService",
			expectRecorded: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "always_off")
			t.Setenv("OTEL_GO_X_RPC_METRICS_OPTIN", "")
			clientSR := tracetest.NewSpanRecorder()
			clientTP := trace.NewTracerProvider(trace.WithSpanProcessor(clientSR))
			clientMetricReader := metric.NewManualReader()
			clientMP := metric.NewMeterProvider(metric.WithReader(clientMetricReader))

			serverSR := tracetest.NewSpanRecorder()
			serverTP := trace.NewTracerProvider(trace.WithSpanProcessor(serverSR))
			serverMetricReader := metric.NewManualReader()
			serverMP := metric.NewMeterProvider(metric.WithReader(serverMetricReader))

			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err, "failed to open port")
			client := newGrpcTest(
				t, listener,
				[]grpc.DialOption{
					grpc.WithStatsHandler(
						otelgrpc.NewClientHandler(
							otelgrpc.WithTracerProvider(clientTP),
							otelgrpc.WithMeterProvider(clientMP),
							otelgrpc.WithMessageEvents(otelgrpc.ReceivedEvents, otelgrpc.SentEvents),
							otelgrpc.WithFilter(filters.ServiceName(tt.filterSvcName)),
							otelgrpc.WithSpanAttributes(testSpanAttr),
							otelgrpc.WithMetricAttributes(testMetricAttr),
						),
					),
				},
				[]grpc.ServerOption{
					grpc.StatsHandler(
						otelgrpc.NewServerHandler(
							otelgrpc.WithTracerProvider(serverTP),
							otelgrpc.WithMeterProvider(serverMP),
							otelgrpc.WithMessageEvents(otelgrpc.ReceivedEvents, otelgrpc.SentEvents),
							otelgrpc.WithFilter(filters.ServiceName(tt.filterSvcName)),
							otelgrpc.WithSpanAttributes(testSpanAttr),
							otelgrpc.WithMetricAttributes(testMetricAttr),
						),
					),
				},
			)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			doCalls(ctx, client)

			if tt.expectRecorded {
				t.Run("ClientSpans", func(t *testing.T) {
					checkClientSpans(t, clientSR.Ended(), listener.Addr().String())
				})

				t.Run("ClientMetrics", func(t *testing.T) {
					checkClientMetrics(t, clientMetricReader, listener.Addr().String())
				})

				t.Run("ServerSpans", func(t *testing.T) {
					checkServerSpans(t, serverSR, listener.Addr().String())
				})

				t.Run("ServerMetrics", func(t *testing.T) {
					checkServerMetrics(t, serverMetricReader)
				})
			} else {
				t.Run("ClientSpans", func(t *testing.T) {
					require.Empty(t, clientSR.Ended())
				})

				t.Run("ClientMetrics", func(t *testing.T) {
					rm := metricdata.ResourceMetrics{}
					err := clientMetricReader.Collect(t.Context(), &rm)
					assert.NoError(t, err)
					require.Empty(t, rm.ScopeMetrics)
				})

				t.Run("ServerSpans", func(t *testing.T) {
					require.Empty(t, serverSR.Ended())
				})

				t.Run("ServerMetrics", func(t *testing.T) {
					rm := metricdata.ResourceMetrics{}
					err := serverMetricReader.Collect(t.Context(), &rm)
					assert.NoError(t, err)
					require.Empty(t, rm.ScopeMetrics)
				})
			}
		})
	}
}

func checkClientSpans(t *testing.T, spans []trace.ReadOnlySpan, addr string) {
	require.Len(t, spans, 5)

	host, p, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(p)
	require.NoError(t, err)

	emptySpan := spans[0]
	assert.False(t, emptySpan.EndTime().IsZero())
	assert.Equal(t, "grpc.testing.TestService/EmptyCall", emptySpan.Name())
	assert.Empty(t, emptySpan.Events())
	assert.ElementsMatch(t, []attribute.KeyValue{
		semconv.RPCMethodKey.String("grpc.testing.TestService/EmptyCall"),
		semconv.RPCSystemNameGRPC,
		semconv.RPCStatusCode(codes.OK.String()),
		semconv.ServerAddress(host),
		semconv.ServerPort(port),
		testSpanAttr,
	}, emptySpan.Attributes())

	largeSpan := spans[1]
	assert.False(t, largeSpan.EndTime().IsZero())
	assert.Equal(t, "grpc.testing.TestService/UnaryCall", largeSpan.Name())
	assert.Empty(t, largeSpan.Events())
	assert.ElementsMatch(t, []attribute.KeyValue{
		semconv.RPCMethodKey.String("grpc.testing.TestService/UnaryCall"),
		semconv.RPCSystemNameGRPC,
		semconv.RPCStatusCode(codes.OK.String()),
		semconv.ServerAddress(host),
		semconv.ServerPort(port),
		testSpanAttr,
	}, largeSpan.Attributes())

	streamInput := spans[2]
	assert.False(t, streamInput.EndTime().IsZero())
	assert.Equal(t, "grpc.testing.TestService/StreamingInputCall", streamInput.Name())
	assert.Empty(t, streamInput.Events())
	assert.ElementsMatch(t, []attribute.KeyValue{
		semconv.RPCMethodKey.String("grpc.testing.TestService/StreamingInputCall"),
		semconv.RPCSystemNameGRPC,
		semconv.RPCStatusCode(codes.OK.String()),
		semconv.ServerAddress(host),
		semconv.ServerPort(port),
		testSpanAttr,
	}, streamInput.Attributes())

	streamOutput := spans[3]
	assert.False(t, streamOutput.EndTime().IsZero())
	assert.Equal(t, "grpc.testing.TestService/StreamingOutputCall", streamOutput.Name())
	assert.Empty(t, streamOutput.Events())
	assert.ElementsMatch(t, []attribute.KeyValue{
		semconv.RPCMethodKey.String("grpc.testing.TestService/StreamingOutputCall"),
		semconv.RPCSystemNameGRPC,
		semconv.RPCStatusCode(codes.OK.String()),
		semconv.ServerAddress(host),
		semconv.ServerPort(port),
		testSpanAttr,
	}, streamOutput.Attributes())

	pingPong := spans[4]
	assert.False(t, pingPong.EndTime().IsZero())
	assert.Equal(t, "grpc.testing.TestService/FullDuplexCall", pingPong.Name())
	assert.Empty(t, pingPong.Events())
	assert.ElementsMatch(t, []attribute.KeyValue{
		semconv.RPCMethodKey.String("grpc.testing.TestService/FullDuplexCall"),
		semconv.RPCSystemNameGRPC,
		semconv.RPCStatusCode(codes.OK.String()),
		semconv.ServerAddress(host),
		semconv.ServerPort(port),
		testSpanAttr,
	}, pingPong.Attributes())
}

func checkServerSpans(t *testing.T, sr *tracetest.SpanRecorder, addr string) {
	host, p, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(p)
	require.NoError(t, err)

	var spans []trace.ReadOnlySpan
	require.Eventually(t, func() bool {
		spans = sr.Ended()
		return len(spans) == 5
	}, 1*time.Second, 10*time.Millisecond)

	spansByName := make(map[string]trace.ReadOnlySpan, len(spans))
	for _, s := range spans {
		spansByName[s.Name()] = s
	}

	for _, tc := range []struct {
		name string
	}{
		{"grpc.testing.TestService/EmptyCall"},
		{"grpc.testing.TestService/UnaryCall"},
		{"grpc.testing.TestService/StreamingInputCall"},
		{"grpc.testing.TestService/StreamingOutputCall"},
		{"grpc.testing.TestService/FullDuplexCall"},
	} {
		s, ok := spansByName[tc.name]
		if !assert.True(t, ok, "missing span %s", tc.name) {
			continue
		}
		assert.False(t, s.EndTime().IsZero())
		assert.Equal(t, tc.name, s.Name())
		assert.Empty(t, s.Events())
		assert.ElementsMatch(t, []attribute.KeyValue{
			semconv.RPCMethodKey.String(tc.name),
			semconv.RPCSystemNameGRPC,
			semconv.RPCStatusCode(codes.OK.String()),
			semconv.ServerAddress(host),
			semconv.ServerPort(port),
			testSpanAttr,
		}, s.Attributes())
	}
}

// doFailingUnaryCall performs a unary RPC that returns a non-OK status
// (codes.Internal) and returns the resulting error.
func doFailingUnaryCall(ctx context.Context, tc testpb.TestServiceClient, args ...grpc.CallOption) error {
	req := &testpb.SimpleRequest{
		ResponseStatus: &testpb.EchoStatus{
			Code:    int32(codes.Internal),
			Message: "forced failure",
		},
	}
	_, err := tc.UnaryCall(ctx, req, args...)
	return err
}

// TestStatsHandlerErrorType verifies that error.type is recorded on the
// rpc.client.call.duration and rpc.server.call.duration metrics when the RPC
// fails with a non-OK status, and is absent on successful calls.
func TestStatsHandlerErrorType(t *testing.T) {
	t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "always_off")

	clientMetricReader := metric.NewManualReader()
	clientMP := metric.NewMeterProvider(metric.WithReader(clientMetricReader))
	serverMetricReader := metric.NewManualReader()
	serverMP := metric.NewMeterProvider(metric.WithReader(serverMetricReader))

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err, "failed to open port")

	client := newGrpcTest(t, listener,
		[]grpc.DialOption{
			grpc.WithStatsHandler(otelgrpc.NewClientHandler(
				otelgrpc.WithMeterProvider(clientMP),
			)),
		},
		[]grpc.ServerOption{
			grpc.StatsHandler(otelgrpc.NewServerHandler(
				otelgrpc.WithMeterProvider(serverMP),
			)),
		},
	)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// One successful and one failing call to the same method.
	_, err = client.UnaryCall(ctx, &testpb.SimpleRequest{})
	require.NoError(t, err)
	require.Error(t, doFailingUnaryCall(ctx, client))

	checkDurationErrorType(
		t,
		clientMetricReader,
		rpcconv.ClientCallDuration{}.Name(),
	)
	checkDurationErrorType(
		t,
		serverMetricReader,
		rpcconv.ServerCallDuration{}.Name(),
	)
}

// checkDurationErrorType finds the data points for the failing and successful
// UnaryCall in the given duration metric and asserts error.type is only
// present on the failed one.
func checkDurationErrorType(t *testing.T, reader metric.Reader, metricName string) {
	t.Helper()
	const method = "grpc.testing.TestService/UnaryCall"

	var rm metricdata.ResourceMetrics
	var okDP, errDP *metricdata.HistogramDataPoint[float64]
	require.Eventually(t, func() bool {
		rm = metricdata.ResourceMetrics{}
		if err := reader.Collect(t.Context(), &rm); err != nil {
			return false
		}
		okDP, errDP = nil, nil
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name != metricName {
					continue
				}
				hist, ok := m.Data.(metricdata.Histogram[float64])
				if !ok {
					continue
				}
				for i := range hist.DataPoints {
					dp := &hist.DataPoints[i]
					if v, ok := dp.Attributes.Value(attribute.Key("rpc.method")); !ok || v.AsString() != method {
						continue
					}
					if statusCode, ok := dp.Attributes.Value(attribute.Key("rpc.status_code")); ok && statusCode.AsString() == "INTERNAL" {
						errDP = dp
					} else {
						okDP = dp
					}
				}
			}
		}
		return okDP != nil && errDP != nil
	}, 3*time.Second, 10*time.Millisecond)

	require.NotNil(t, errDP, "%s: expected a failed-call data point with status_code=INTERNAL", metricName)
	require.NotNil(t, okDP, "%s: expected a successful-call data point", metricName)
	errorType, ok := errDP.Attributes.Value(attribute.Key("error.type"))
	require.True(t, ok, "%s: failed-call data point must carry error.type", metricName)
	assert.Equal(t, "INTERNAL", errorType.AsString())
	_, hasErrType := okDP.Attributes.Value(attribute.Key("error.type"))
	assert.False(t, hasErrType, "%s: successful call data point must not contain error.type", metricName)
	statusCode, ok := errDP.Attributes.Value(attribute.Key("rpc.status_code"))
	require.True(t, ok)
	assert.Equal(t, "INTERNAL", statusCode.AsString())
}

func checkClientMetrics(t *testing.T, reader metric.Reader, addr string) {
	t.Helper()

	rm := metricdata.ResourceMetrics{}
	err := reader.Collect(t.Context(), &rm)
	assert.NoError(t, err)
	require.Len(t, rm.ScopeMetrics, 1)

	host, p, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(p)
	require.NoError(t, err)

	expectedMetrics := []metricdata.Metrics{{
		Name:        rpcconv.ClientCallDuration{}.Name(),
		Description: rpcconv.ClientCallDuration{}.Description(),
		Unit:        rpcconv.ClientCallDuration{}.Unit(),
		Data: metricdata.Histogram[float64]{
			Temporality: metricdata.CumulativeTemporality,
			DataPoints: []metricdata.HistogramDataPoint[float64]{
				{Attributes: attribute.NewSet(semconv.RPCStatusCode(codes.OK.String()), semconv.RPCMethod("grpc.testing.TestService/EmptyCall"), semconv.RPCSystemNameGRPC, semconv.ServerAddress(host), semconv.ServerPort(port), testMetricAttr)},
				{Attributes: attribute.NewSet(semconv.RPCStatusCode(codes.OK.String()), semconv.RPCMethod("grpc.testing.TestService/UnaryCall"), semconv.RPCSystemNameGRPC, semconv.ServerAddress(host), semconv.ServerPort(port), testMetricAttr)},
				{Attributes: attribute.NewSet(semconv.RPCStatusCode(codes.OK.String()), semconv.RPCMethod("grpc.testing.TestService/StreamingInputCall"), semconv.RPCSystemNameGRPC, semconv.ServerAddress(host), semconv.ServerPort(port), testMetricAttr)},
				{Attributes: attribute.NewSet(semconv.RPCStatusCode(codes.OK.String()), semconv.RPCMethod("grpc.testing.TestService/StreamingOutputCall"), semconv.RPCSystemNameGRPC, semconv.ServerAddress(host), semconv.ServerPort(port), testMetricAttr)},
				{Attributes: attribute.NewSet(semconv.RPCStatusCode(codes.OK.String()), semconv.RPCMethod("grpc.testing.TestService/FullDuplexCall"), semconv.RPCSystemNameGRPC, semconv.ServerAddress(host), semconv.ServerPort(port), testMetricAttr)},
			},
		},
	}}

	expectedScopeMetric := metricdata.ScopeMetrics{
		Scope: instrumentation.Scope{
			Name:      "go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc",
			Version:   otelgrpc.Version,
			SchemaURL: semconv.SchemaURL,
		},
		Metrics: expectedMetrics,
	}

	metricdatatest.AssertEqual(
		t,
		expectedScopeMetric,
		rm.ScopeMetrics[0],
		metricdatatest.IgnoreTimestamp(),
		metricdatatest.IgnoreValue(),
		metricdatatest.IgnoreExemplars(),
	)
}

// serverMetricsDataPoints is the number of distinct RPC methods exercised by
// the interop test suite, and so the number of expected data points per metric.
const serverMetricsDataPoints = 5

func checkServerMetrics(t *testing.T, reader metric.Reader) {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.Eventually(t, func() bool {
		rm = metricdata.ResourceMetrics{}
		if err := reader.Collect(t.Context(), &rm); err != nil {
			return false
		}

		if len(rm.ScopeMetrics) != 1 {
			return false
		}

		expectedCount := 1
		if len(rm.ScopeMetrics[0].Metrics) != expectedCount {
			return false
		}

		for _, m := range rm.ScopeMetrics[0].Metrics {
			if m.Name != (rpcconv.ServerCallDuration{}).Name() {
				return false
			}

			h, ok := m.Data.(metricdata.Histogram[float64])
			if !ok || len(h.DataPoints) != serverMetricsDataPoints {
				return false
			}
		}

		return true
	}, time.Second, 10*time.Millisecond)

	require.Len(t, rm.ScopeMetrics, 1)

	expectedMetrics := []metricdata.Metrics{{
		Name:        rpcconv.ServerCallDuration{}.Name(),
		Description: rpcconv.ServerCallDuration{}.Description(),
		Unit:        rpcconv.ServerCallDuration{}.Unit(),
		Data: metricdata.Histogram[float64]{
			Temporality: metricdata.CumulativeTemporality,
			DataPoints: []metricdata.HistogramDataPoint[float64]{
				{Attributes: attribute.NewSet(semconv.RPCStatusCode(codes.OK.String()), semconv.RPCMethod("grpc.testing.TestService/EmptyCall"), semconv.RPCSystemNameGRPC, testMetricAttr)},
				{Attributes: attribute.NewSet(semconv.RPCStatusCode(codes.OK.String()), semconv.RPCMethod("grpc.testing.TestService/UnaryCall"), semconv.RPCSystemNameGRPC, testMetricAttr)},
				{Attributes: attribute.NewSet(semconv.RPCStatusCode(codes.OK.String()), semconv.RPCMethod("grpc.testing.TestService/StreamingInputCall"), semconv.RPCSystemNameGRPC, testMetricAttr)},
				{Attributes: attribute.NewSet(semconv.RPCStatusCode(codes.OK.String()), semconv.RPCMethod("grpc.testing.TestService/StreamingOutputCall"), semconv.RPCSystemNameGRPC, testMetricAttr)},
				{Attributes: attribute.NewSet(semconv.RPCStatusCode(codes.OK.String()), semconv.RPCMethod("grpc.testing.TestService/FullDuplexCall"), semconv.RPCSystemNameGRPC, testMetricAttr)},
			},
		},
	}}

	expectedScopeMetric := metricdata.ScopeMetrics{
		Scope: instrumentation.Scope{
			Name:      "go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc",
			Version:   otelgrpc.Version,
			SchemaURL: semconv.SchemaURL,
		},
		Metrics: expectedMetrics,
	}

	metricdatatest.AssertEqual(
		t,
		expectedScopeMetric,
		rm.ScopeMetrics[0],
		metricdatatest.IgnoreTimestamp(),
		metricdatatest.IgnoreValue(),
		metricdatatest.IgnoreExemplars(),
	)
}

func TestStatsHandlerServerMetricsOptInServerAddr(t *testing.T) {
	dynamicAttr := attribute.String("custom.dynamic", "val")

	tests := []struct {
		name          string
		authority     string
		wantAttrs     func(host string, port int) []attribute.KeyValue
		wantSpanAttrs func(host string, port int) []attribute.KeyValue
	}{
		{
			name: "default authority matches listener",
			wantAttrs: func(host string, port int) []attribute.KeyValue {
				return []attribute.KeyValue{
					semconv.RPCStatusCode(codes.OK.String()),
					semconv.RPCMethod("grpc.testing.TestService/EmptyCall"),
					semconv.RPCSystemNameGRPC,
					semconv.ServerAddress(host),
					semconv.ServerPort(port),
					testMetricAttr,
					dynamicAttr,
				}
			},
			wantSpanAttrs: func(host string, port int) []attribute.KeyValue {
				return []attribute.KeyValue{
					semconv.RPCStatusCode(codes.OK.String()),
					semconv.RPCMethod("grpc.testing.TestService/EmptyCall"),
					semconv.RPCSystemNameGRPC,
					semconv.ServerAddress(host),
					semconv.ServerPort(port),
					testSpanAttr,
				}
			},
		},
		{
			name:      "custom authority differs from listener",
			authority: "api.example:443",
			wantAttrs: func(string, int) []attribute.KeyValue {
				return []attribute.KeyValue{
					semconv.RPCStatusCode(codes.OK.String()),
					semconv.RPCMethod("grpc.testing.TestService/EmptyCall"),
					semconv.RPCSystemNameGRPC,
					semconv.ServerAddress("api.example"),
					semconv.ServerPort(443),
					testMetricAttr,
					dynamicAttr,
				}
			},
			wantSpanAttrs: func(string, int) []attribute.KeyValue {
				return []attribute.KeyValue{
					semconv.RPCStatusCode(codes.OK.String()),
					semconv.RPCMethod("grpc.testing.TestService/EmptyCall"),
					semconv.RPCSystemNameGRPC,
					semconv.ServerAddress("api.example"),
					semconv.ServerPort(443),
					testSpanAttr,
				}
			},
		},
		{
			name:      "custom authority without port omits server.port",
			authority: "api.example",
			wantAttrs: func(string, int) []attribute.KeyValue {
				return []attribute.KeyValue{
					semconv.RPCStatusCode(codes.OK.String()),
					semconv.RPCMethod("grpc.testing.TestService/EmptyCall"),
					semconv.RPCSystemNameGRPC,
					semconv.ServerAddress("api.example"),
					testMetricAttr,
					dynamicAttr,
				}
			},
			wantSpanAttrs: func(string, int) []attribute.KeyValue {
				return []attribute.KeyValue{
					semconv.RPCStatusCode(codes.OK.String()),
					semconv.RPCMethod("grpc.testing.TestService/EmptyCall"),
					semconv.RPCSystemNameGRPC,
					semconv.ServerAddress("api.example"),
					testSpanAttr,
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "always_off")
			t.Setenv("OTEL_GO_X_RPC_METRICS_OPTIN", "server.address,server.port")

			serverSR := tracetest.NewSpanRecorder()
			serverTP := trace.NewTracerProvider(trace.WithSpanProcessor(serverSR))
			t.Cleanup(func() { assert.NoError(t, serverTP.Shutdown(context.WithoutCancel(t.Context()))) })

			serverMetricReader := metric.NewManualReader()
			serverMP := metric.NewMeterProvider(metric.WithReader(serverMetricReader))
			t.Cleanup(func() { assert.NoError(t, serverMP.Shutdown(context.WithoutCancel(t.Context()))) })

			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err, "failed to open port")

			host, p, err := net.SplitHostPort(listener.Addr().String())
			require.NoError(t, err)
			port, err := strconv.Atoi(p)
			require.NoError(t, err)

			var dialOpts []grpc.DialOption
			if tt.authority != "" {
				dialOpts = append(dialOpts, grpc.WithAuthority(tt.authority))
			}

			client := newGrpcTest(
				t, listener,
				dialOpts,
				[]grpc.ServerOption{
					grpc.StatsHandler(
						otelgrpc.NewServerHandler(
							otelgrpc.WithTracerProvider(serverTP),
							otelgrpc.WithSpanAttributes(testSpanAttr),
							otelgrpc.WithMeterProvider(serverMP),
							otelgrpc.WithMetricAttributes(testMetricAttr),
							otelgrpc.WithMetricAttributesFn(func(context.Context) []attribute.KeyValue {
								return []attribute.KeyValue{dynamicAttr}
							}),
						),
					),
				},
			)

			_, err = client.EmptyCall(t.Context(), &testpb.Empty{})
			require.NoError(t, err)

			var spans []trace.ReadOnlySpan
			require.Eventually(t, func() bool {
				spans = serverSR.Ended()
				return len(spans) == 1
			}, time.Second, 10*time.Millisecond)
			assert.ElementsMatch(t, tt.wantSpanAttrs(host, port), spans[0].Attributes())

			var rm metricdata.ResourceMetrics
			require.Eventually(t, func() bool {
				rm = metricdata.ResourceMetrics{}
				if err := serverMetricReader.Collect(t.Context(), &rm); err != nil {
					return false
				}
				if len(rm.ScopeMetrics) != 1 || len(rm.ScopeMetrics[0].Metrics) != 1 {
					return false
				}
				h, ok := rm.ScopeMetrics[0].Metrics[0].Data.(metricdata.Histogram[float64])
				return ok && len(h.DataPoints) == 1
			}, time.Second, 10*time.Millisecond)

			expectedScopeMetric := metricdata.ScopeMetrics{
				Scope: instrumentation.Scope{
					Name:      "go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc",
					Version:   otelgrpc.Version,
					SchemaURL: semconv.SchemaURL,
				},
				Metrics: []metricdata.Metrics{{
					Name:        rpcconv.ServerCallDuration{}.Name(),
					Description: rpcconv.ServerCallDuration{}.Description(),
					Unit:        rpcconv.ServerCallDuration{}.Unit(),
					Data: metricdata.Histogram[float64]{
						Temporality: metricdata.CumulativeTemporality,
						DataPoints: []metricdata.HistogramDataPoint[float64]{
							{
								Attributes: attribute.NewSet(tt.wantAttrs(host, port)...),
							},
						},
					},
				}},
			}

			metricdatatest.AssertEqual(
				t,
				expectedScopeMetric,
				rm.ScopeMetrics[0],
				metricdatatest.IgnoreTimestamp(),
				metricdatatest.IgnoreValue(),
				metricdatatest.IgnoreExemplars(),
			)
		})
	}
}

func TestStatsHandlerServerSpanAuthority(t *testing.T) {
	tests := []struct {
		name          string
		authority     string
		wantSpanAttrs func(host string, port int) []attribute.KeyValue
	}{
		{
			name: "default authority matches listener",
			wantSpanAttrs: func(host string, port int) []attribute.KeyValue {
				return []attribute.KeyValue{
					semconv.RPCStatusCode(codes.OK.String()),
					semconv.RPCMethod("grpc.testing.TestService/EmptyCall"),
					semconv.RPCSystemNameGRPC,
					semconv.ServerAddress(host),
					semconv.ServerPort(port),
					testSpanAttr,
				}
			},
		},
		{
			name:      "custom authority differs from listener",
			authority: "api.example:443",
			wantSpanAttrs: func(string, int) []attribute.KeyValue {
				return []attribute.KeyValue{
					semconv.RPCStatusCode(codes.OK.String()),
					semconv.RPCMethod("grpc.testing.TestService/EmptyCall"),
					semconv.RPCSystemNameGRPC,
					semconv.ServerAddress("api.example"),
					semconv.ServerPort(443),
					testSpanAttr,
				}
			},
		},
		{
			name:      "custom authority without port omits server.port",
			authority: "api.example",
			wantSpanAttrs: func(string, int) []attribute.KeyValue {
				return []attribute.KeyValue{
					semconv.RPCStatusCode(codes.OK.String()),
					semconv.RPCMethod("grpc.testing.TestService/EmptyCall"),
					semconv.RPCSystemNameGRPC,
					semconv.ServerAddress("api.example"),
					testSpanAttr,
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_GO_X_RPC_METRICS_OPTIN", "")

			serverSR := tracetest.NewSpanRecorder()
			serverTP := trace.NewTracerProvider(trace.WithSpanProcessor(serverSR))
			t.Cleanup(func() { assert.NoError(t, serverTP.Shutdown(context.WithoutCancel(t.Context()))) })

			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err, "failed to open port")

			host, p, err := net.SplitHostPort(listener.Addr().String())
			require.NoError(t, err)
			port, err := strconv.Atoi(p)
			require.NoError(t, err)

			var dialOpts []grpc.DialOption
			if tt.authority != "" {
				dialOpts = append(dialOpts, grpc.WithAuthority(tt.authority))
			}

			client := newGrpcTest(
				t, listener,
				dialOpts,
				[]grpc.ServerOption{
					grpc.StatsHandler(
						otelgrpc.NewServerHandler(
							otelgrpc.WithTracerProvider(serverTP),
							otelgrpc.WithSpanAttributes(testSpanAttr),
						),
					),
				},
			)

			_, err = client.EmptyCall(t.Context(), &testpb.Empty{})
			require.NoError(t, err)

			var spans []trace.ReadOnlySpan
			require.Eventually(t, func() bool {
				spans = serverSR.Ended()
				return len(spans) == 1
			}, time.Second, 10*time.Millisecond)
			assert.ElementsMatch(t, tt.wantSpanAttrs(host, port), spans[0].Attributes())
		})
	}
}

// Ensure there is no data race for the following scenario:
// Bidirectional streaming + client cancels context in the middle of streaming.
func TestStatsHandlerConcurrentSafeContextCancellation(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err, "failed to open port")
	client := newGrpcTest(
		t, listener,
		[]grpc.DialOption{
			grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
		},
		[]grpc.ServerOption{
			grpc.StatsHandler(otelgrpc.NewServerHandler()),
		},
	)

	const n = 10
	for range n {
		ctx, cancel := context.WithCancel(t.Context())
		stream, err := client.FullDuplexCall(ctx)
		require.NoError(t, err)

		const messageCount = 10
		var wg sync.WaitGroup

		wg.Go(func() {
			for range messageCount {
				const reqSize = 1
				pl := test.ClientNewPayload(testpb.PayloadType_COMPRESSABLE, reqSize)
				respParam := []*testpb.ResponseParameters{
					{
						Size: reqSize,
					},
				}
				req := &testpb.StreamingOutputCallRequest{
					ResponseType:       testpb.PayloadType_COMPRESSABLE,
					ResponseParameters: respParam,
					Payload:            pl,
				}
				err := stream.Send(req)
				if errors.Is(err, io.EOF) || status.Code(err) == codes.Canceled { // possible due to context cancellation
					assert.ErrorIs(t, ctx.Err(), context.Canceled)
				} else {
					assert.NoError(t, err)
				}
			}
			assert.NoError(t, stream.CloseSend())
		})

		wg.Go(func() {
			for i := range messageCount {
				_, err := stream.Recv()
				if i > messageCount/2 {
					cancel()
				}
				// must continue to receive messages until server acknowledges the cancellation, to ensure no data race happens there too
				if status.Code(err) == codes.Canceled {
					return
				}
				assert.NoError(t, err)
			}
		})

		wg.Wait()
	}
}

func TestServerHandlerTagRPC(t *testing.T) {
	tests := []struct {
		name   string
		server stats.Handler
		ctx    context.Context
		info   *stats.RPCTagInfo
		exp    bool
	}{
		{
			name:   "start a span without filters",
			server: otelgrpc.NewServerHandler(otelgrpc.WithTracerProvider(trace.NewTracerProvider())),
			ctx:    t.Context(),
			info: &stats.RPCTagInfo{
				FullMethodName: "/grpc.health.v1.Health/Check",
			},
			exp: true,
		},
		{
			name: "don't start a span with filter and match",
			server: otelgrpc.NewServerHandler(otelgrpc.WithTracerProvider(trace.NewTracerProvider()), otelgrpc.WithFilter(func(ri *stats.RPCTagInfo) bool {
				return ri.FullMethodName != "/grpc.health.v1.Health/Check"
			})),
			ctx: t.Context(),
			info: &stats.RPCTagInfo{
				FullMethodName: "/grpc.health.v1.Health/Check",
			},
			exp: false,
		},
		{
			name: "start a span with filter and no match",
			server: otelgrpc.NewServerHandler(otelgrpc.WithTracerProvider(trace.NewTracerProvider()), otelgrpc.WithFilter(func(ri *stats.RPCTagInfo) bool {
				return ri.FullMethodName != "/grpc.health.v1.Health/Check"
			})),
			ctx: t.Context(),
			info: &stats.RPCTagInfo{
				FullMethodName: "/app.v1.Service/Get",
			},
			exp: true,
		},
	}

	for _, tt := range tests {
		t.Run(t.Name(), func(t *testing.T) {
			ctx := tt.server.TagRPC(tt.ctx, tt.info)

			got := oteltrace.SpanFromContext(ctx).IsRecording()

			if tt.exp != got {
				t.Errorf("expected %t, got %t", tt.exp, got)
			}
		})
	}
}

func TestClientHandlerTagRPC(t *testing.T) {
	tests := []struct {
		name   string
		client stats.Handler
		ctx    context.Context
		info   *stats.RPCTagInfo
		exp    bool
	}{
		{
			name:   "start a span without filters",
			client: otelgrpc.NewClientHandler(otelgrpc.WithTracerProvider(trace.NewTracerProvider())),
			ctx:    t.Context(),
			info: &stats.RPCTagInfo{
				FullMethodName: "/grpc.health.v1.Health/Check",
			},
			exp: true,
		},
		{
			name: "don't start a span with filter and match",
			client: otelgrpc.NewClientHandler(otelgrpc.WithTracerProvider(trace.NewTracerProvider()), otelgrpc.WithFilter(func(ri *stats.RPCTagInfo) bool {
				return ri.FullMethodName != "/grpc.health.v1.Health/Check"
			})),
			ctx: t.Context(),
			info: &stats.RPCTagInfo{
				FullMethodName: "/grpc.health.v1.Health/Check",
			},
			exp: false,
		},
		{
			name: "start a span with filter and no match",
			client: otelgrpc.NewClientHandler(otelgrpc.WithTracerProvider(trace.NewTracerProvider()), otelgrpc.WithFilter(func(ri *stats.RPCTagInfo) bool {
				return ri.FullMethodName != "/grpc.health.v1.Health/Check"
			})),
			ctx: t.Context(),
			info: &stats.RPCTagInfo{
				FullMethodName: "/app.v1.Service/Get",
			},
			exp: true,
		},
	}

	for _, tt := range tests {
		t.Run(t.Name(), func(t *testing.T) {
			ctx := tt.client.TagRPC(tt.ctx, tt.info)

			got := oteltrace.SpanFromContext(ctx).IsRecording()

			if tt.exp != got {
				t.Errorf("expected %t, got %t", tt.exp, got)
			}
		})
	}
}

func TestNonErrorCodes(t *testing.T) {
	end := func(err error) *stats.End {
		now := time.Now()
		return &stats.End{Error: err, BeginTime: now, EndTime: now}
	}

	t.Run("server: NotFound stays as Unset (server default)", func(t *testing.T) {
		sr := tracetest.NewSpanRecorder()
		tp := trace.NewTracerProvider(trace.WithSpanProcessor(sr))

		h := otelgrpc.NewServerHandler(
			otelgrpc.WithTracerProvider(tp),
			otelgrpc.WithNonErrorCodes(codes.NotFound),
		)

		ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/pkg.Svc/Find"})
		h.HandleRPC(ctx, end(status.Error(codes.NotFound, "item not found")))

		spans := sr.Ended()
		require.Len(t, spans, 1)
		assert.Equal(t, otelcodes.Unset, spans[0].Status().Code)
		assert.Empty(t, spans[0].Status().Description)
	})

	t.Run("server: promotes Internal to Unset (overrides default error)", func(t *testing.T) {
		sr := tracetest.NewSpanRecorder()
		tp := trace.NewTracerProvider(trace.WithSpanProcessor(sr))

		h := otelgrpc.NewServerHandler(
			otelgrpc.WithTracerProvider(tp),
			otelgrpc.WithNonErrorCodes(codes.Internal),
		)

		ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/pkg.Svc/Find"})
		h.HandleRPC(ctx, end(status.Error(codes.Internal, "internal error")))

		spans := sr.Ended()
		require.Len(t, spans, 1)
		assert.Equal(t, otelcodes.Unset, spans[0].Status().Code)
		assert.Empty(t, spans[0].Status().Description)
	})

	t.Run("server: no mapping → default mapping for NotFound", func(t *testing.T) {
		sr := tracetest.NewSpanRecorder()
		tp := trace.NewTracerProvider(trace.WithSpanProcessor(sr))

		h := otelgrpc.NewServerHandler(otelgrpc.WithTracerProvider(tp))

		ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/pkg.Svc/Get"})
		h.HandleRPC(ctx, end(status.Error(codes.NotFound, "not found")))

		spans := sr.Ended()
		require.Len(t, spans, 1)
		assert.Equal(t, otelcodes.Unset, spans[0].Status().Code)
		assert.Empty(t, spans[0].Status().Description)
	})

	t.Run("server: no mapping → default mapping for Internal", func(t *testing.T) {
		sr := tracetest.NewSpanRecorder()
		tp := trace.NewTracerProvider(trace.WithSpanProcessor(sr))

		h := otelgrpc.NewServerHandler(otelgrpc.WithTracerProvider(tp))

		ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/pkg.Svc/Get"})
		h.HandleRPC(ctx, end(status.Error(codes.Internal, "internal error")))

		spans := sr.Ended()
		require.Len(t, spans, 1)
		assert.Equal(t, otelcodes.Error, spans[0].Status().Code)
		assert.Equal(t, "internal error", spans[0].Status().Description)
	})

	t.Run("server: does nothing if application has set Ok", func(t *testing.T) {
		sr := tracetest.NewSpanRecorder()
		tp := trace.NewTracerProvider(trace.WithSpanProcessor(sr))

		h := otelgrpc.NewServerHandler(
			otelgrpc.WithTracerProvider(tp),
			otelgrpc.WithNonErrorCodes(codes.Internal),
		)

		ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/pkg.Svc/Get"})

		span := oteltrace.SpanFromContext(ctx)
		span.SetStatus(otelcodes.Ok, "")

		h.HandleRPC(ctx, end(status.Error(codes.Internal, "internal error")))

		spans := sr.Ended()
		require.Len(t, spans, 1)
		assert.Equal(t, otelcodes.Ok, spans[0].Status().Code)
		assert.Empty(t, spans[0].Status().Description)
	})

	t.Run("server: does nothing if application has set Error", func(t *testing.T) {
		sr := tracetest.NewSpanRecorder()
		tp := trace.NewTracerProvider(trace.WithSpanProcessor(sr))

		h := otelgrpc.NewServerHandler(
			otelgrpc.WithTracerProvider(tp),
			otelgrpc.WithNonErrorCodes(codes.Internal),
		)

		ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/pkg.Svc/Get"})

		span := oteltrace.SpanFromContext(ctx)
		span.SetStatus(otelcodes.Error, "manually set by application")

		h.HandleRPC(ctx, end(status.Error(codes.Internal, "internal error")))

		spans := sr.Ended()
		require.Len(t, spans, 1)
		assert.Equal(t, otelcodes.Error, spans[0].Status().Code)
		assert.Equal(t, "manually set by application", spans[0].Status().Description)
	})

	t.Run("client: promotes NotFound to Unset (overrides default error)", func(t *testing.T) {
		sr := tracetest.NewSpanRecorder()
		tp := trace.NewTracerProvider(trace.WithSpanProcessor(sr))

		h := otelgrpc.NewClientHandler(
			otelgrpc.WithTracerProvider(tp),
			otelgrpc.WithNonErrorCodes(codes.NotFound),
		)

		ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/pkg.Svc/Get"})
		h.HandleRPC(ctx, end(status.Error(codes.NotFound, "not found")))

		spans := sr.Ended()
		require.Len(t, spans, 1)
		assert.Equal(t, otelcodes.Unset, spans[0].Status().Code)
		assert.Empty(t, spans[0].Status().Description)
	})

	t.Run("client: no mapping → default mapping", func(t *testing.T) {
		sr := tracetest.NewSpanRecorder()
		tp := trace.NewTracerProvider(trace.WithSpanProcessor(sr))

		h := otelgrpc.NewClientHandler(otelgrpc.WithTracerProvider(tp))

		ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/pkg.Svc/Get"})
		h.HandleRPC(ctx, end(status.Error(codes.NotFound, "not found")))

		spans := sr.Ended()
		require.Len(t, spans, 1)
		assert.Equal(t, otelcodes.Error, spans[0].Status().Code)
		assert.Equal(t, "not found", spans[0].Status().Description)
	})

	t.Run("client: does nothing if application has set Ok", func(t *testing.T) {
		sr := tracetest.NewSpanRecorder()
		tp := trace.NewTracerProvider(trace.WithSpanProcessor(sr))

		h := otelgrpc.NewClientHandler(
			otelgrpc.WithTracerProvider(tp),
			otelgrpc.WithNonErrorCodes(codes.Internal),
		)

		ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/pkg.Svc/Get"})

		span := oteltrace.SpanFromContext(ctx)
		span.SetStatus(otelcodes.Ok, "")

		h.HandleRPC(ctx, end(status.Error(codes.Internal, "internal error")))

		spans := sr.Ended()
		require.Len(t, spans, 1)
		assert.Equal(t, otelcodes.Ok, spans[0].Status().Code)
		assert.Empty(t, spans[0].Status().Description)
	})

	t.Run("client: does nothing if application has set Error", func(t *testing.T) {
		sr := tracetest.NewSpanRecorder()
		tp := trace.NewTracerProvider(trace.WithSpanProcessor(sr))

		h := otelgrpc.NewClientHandler(
			otelgrpc.WithTracerProvider(tp),
			otelgrpc.WithNonErrorCodes(codes.Internal),
		)

		ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/pkg.Svc/Get"})

		span := oteltrace.SpanFromContext(ctx)
		span.SetStatus(otelcodes.Error, "manually set by application")

		h.HandleRPC(ctx, end(status.Error(codes.Internal, "internal error")))

		spans := sr.Ended()
		require.Len(t, spans, 1)
		assert.Equal(t, otelcodes.Error, spans[0].Status().Code)
		assert.Equal(t, "manually set by application", spans[0].Status().Description)
	})
}

// TestNonErrorCodesPerMethodWrapper verifies the stats.Handler wrapper from
// ExampleWithNonErrorCodes_perMethod: an explicit Error status set before
// forwarding stats.End is preserved, while other methods keep NotFound
// suppressed.
func TestNonErrorCodesPerMethodWrapper(t *testing.T) {
	for _, tc := range []struct {
		method   string
		wantCode otelcodes.Code
		wantDesc string
	}{
		{method: "/pkg.Svc/MustExist", wantCode: otelcodes.Error, wantDesc: "missing"},
		{method: "/pkg.Svc/Lookup", wantCode: otelcodes.Unset},
	} {
		t.Run(tc.method, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			h := &strictNotFoundHandler{
				Handler: otelgrpc.NewClientHandler(
					otelgrpc.WithTracerProvider(trace.NewTracerProvider(trace.WithSpanProcessor(sr))),
					otelgrpc.WithNonErrorCodes(codes.NotFound),
				),
				strict: map[string]struct{}{"/pkg.Svc/MustExist": {}},
			}

			ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: tc.method})
			now := time.Now()
			h.HandleRPC(ctx, &stats.End{Error: status.Error(codes.NotFound, "missing"), BeginTime: now, EndTime: now})

			spans := sr.Ended()
			require.Len(t, spans, 1)
			assert.Equal(t, tc.wantCode, spans[0].Status().Code)
			assert.Equal(t, tc.wantDesc, spans[0].Status().Description)
			assert.Contains(t, spans[0].Attributes(), semconv.RPCStatusCode("NOT_FOUND"))
		})
	}
}

// TestNonErrorCodesOnlyAffectSpanStatus verifies that WithNonErrorCodes
// changes only the span status classification: the recorded gRPC status code
// on spans and RPC metrics still reports the actual code.
func TestNonErrorCodesOnlyAffectSpanStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		newHandler func(...otelgrpc.Option) stats.Handler
		metricName string
		code       codes.Code
		// wantErrorType is the error.type expected on the duration metric,
		// which follows the default classification regardless of the option.
		wantErrorType string
	}{
		{
			name:          "client",
			newHandler:    otelgrpc.NewClientHandler,
			metricName:    rpcconv.ClientCallDuration{}.Name(),
			code:          codes.NotFound,
			wantErrorType: "NOT_FOUND",
		},
		{
			name:          "server",
			newHandler:    otelgrpc.NewServerHandler,
			metricName:    rpcconv.ServerCallDuration{}.Name(),
			code:          codes.Internal,
			wantErrorType: "INTERNAL",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			reader := metric.NewManualReader()
			h := tc.newHandler(
				otelgrpc.WithTracerProvider(trace.NewTracerProvider(trace.WithSpanProcessor(sr))),
				otelgrpc.WithMeterProvider(metric.NewMeterProvider(metric.WithReader(reader))),
				otelgrpc.WithNonErrorCodes(tc.code),
			)

			ctx := h.TagRPC(t.Context(), &stats.RPCTagInfo{FullMethodName: "/pkg.Svc/Get"})
			now := time.Now()
			h.HandleRPC(ctx, &stats.End{Error: status.Error(tc.code, "msg"), BeginTime: now, EndTime: now})

			wantStatus := semconv.RPCStatusCode(tc.wantErrorType)

			spans := sr.Ended()
			require.Len(t, spans, 1)
			assert.Equal(t, otelcodes.Unset, spans[0].Status().Code)
			assert.Contains(t, spans[0].Attributes(), wantStatus)

			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(t.Context(), &rm))
			var found bool
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					if m.Name != tc.metricName {
						continue
					}
					hist, ok := m.Data.(metricdata.Histogram[float64])
					require.True(t, ok)
					require.Len(t, hist.DataPoints, 1)
					attrs := hist.DataPoints[0].Attributes
					got, ok := attrs.Value(wantStatus.Key)
					require.True(t, ok)
					assert.Equal(t, wantStatus.Value, got)
					errType, ok := attrs.Value(semconv.ErrorTypeKey)
					require.True(t, ok)
					assert.Equal(t, tc.wantErrorType, errType.AsString())
					found = true
				}
			}
			assert.True(t, found, "metric %s not recorded", tc.metricName)
		})
	}
}

// TestStatsHandlerPropagatesTraceContext checks that trace context and baggage
// cross a real RPC between the client and server handlers.
func TestStatsHandlerPropagatesTraceContext(t *testing.T) {
	prop := propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})

	for _, tt := range []struct {
		name string
		md   []string // Outgoing metadata set by the caller.
	}{
		{name: "no outgoing metadata"},
		{name: "outgoing metadata", md: []string{"x-request-id", "abc123"}},
		{name: "existing traceparent", md: []string{"traceparent", "00-ffffffffffffffffffffffffffffffff-ffffffffffffffff-01"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			tp := trace.NewTracerProvider(trace.WithSpanProcessor(sr))

			gotBaggage := make(chan baggage.Baggage, 1)
			client := newGrpcTest(t, bufconn.Listen(1<<20),
				[]grpc.DialOption{
					grpc.WithStatsHandler(otelgrpc.NewClientHandler(
						otelgrpc.WithTracerProvider(tp),
						otelgrpc.WithPropagators(prop),
					)),
				},
				[]grpc.ServerOption{
					grpc.StatsHandler(otelgrpc.NewServerHandler(
						otelgrpc.WithTracerProvider(tp),
						otelgrpc.WithPropagators(prop),
					)),
					grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
						gotBaggage <- baggage.FromContext(ctx)
						return handler(ctx, req)
					}),
				},
			)

			member, err := baggage.NewMember("k", "v")
			require.NoError(t, err)
			bag, err := baggage.New(member)
			require.NoError(t, err)

			ctx := baggage.ContextWithBaggage(t.Context(), bag)
			ctx, parent := tp.Tracer("test").Start(ctx, "parent")
			if tt.md != nil {
				ctx = metadata.AppendToOutgoingContext(ctx, tt.md...)
			}
			_, err = client.EmptyCall(ctx, &testpb.Empty{})
			require.NoError(t, err)
			parent.End()

			assert.Equal(t, bag.String(), (<-gotBaggage).String())

			var clientSpan, serverSpan trace.ReadOnlySpan
			require.Eventually(t, func() bool {
				clientSpan, serverSpan = nil, nil
				for _, s := range sr.Ended() {
					switch s.SpanKind() {
					case oteltrace.SpanKindClient:
						clientSpan = s
					case oteltrace.SpanKindServer:
						serverSpan = s
					}
				}
				return clientSpan != nil && serverSpan != nil
			}, time.Second, 10*time.Millisecond)

			assert.Equal(t, parent.SpanContext().SpanID(), clientSpan.Parent().SpanID())
			assert.Equal(t, clientSpan.SpanContext().TraceID(), serverSpan.SpanContext().TraceID())
			assert.Equal(t, clientSpan.SpanContext().SpanID(), serverSpan.Parent().SpanID())
			assert.True(t, serverSpan.Parent().IsRemote())
		})
	}
}
