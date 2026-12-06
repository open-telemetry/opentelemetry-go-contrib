// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelgrpc_test

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	pb "google.golang.org/grpc/interop/grpc_testing"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/resolver/manual"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/test/bufconn"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc/internal/test"
)

// dialTarget is a hostname that never resolves. The context dialer below routes
// it to an in-memory listener, so any server.address equal to its host can only
// have come from the dial target, never from the peer address ("bufconn").
const (
	dialTarget  = "passthrough:///myservice.example:443"
	wantAddress = "myservice.example"
	wantPort    = 443
	bufconnAddr = "bufconn"
)

// newBufconnClient starts an uninstrumented test server on an in-memory
// listener and returns a client dialed to dialTarget with cOpts.
func newBufconnClient(t *testing.T, cOpts []grpc.DialOption) pb.TestServiceClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	pb.RegisterTestServiceServer(srv, test.NewTestServer())
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		assert.NoError(t, <-errCh)
	})

	dial := func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }
	return newClient(t, dial, cOpts)
}

func newClient(t *testing.T, dial func(context.Context, string) (net.Conn, error), cOpts []grpc.DialOption) pb.TestServiceClient {
	t.Helper()
	cOpts = append(cOpts,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(dial),
	)
	conn, err := grpc.NewClient(dialTarget, cOpts...)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close()) })
	return pb.NewTestServiceClient(conn)
}

func newRecorder() (*tracetest.SpanRecorder, *sdktrace.TracerProvider) {
	sr := tracetest.NewSpanRecorder()
	return sr, sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
}

func clientSpans(sr *tracetest.SpanRecorder) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range sr.Ended() {
		if s.SpanKind() == trace.SpanKindClient {
			out = append(out, s)
		}
	}
	return out
}

func assertDialTargetAddr(t *testing.T, spans []sdktrace.ReadOnlySpan) {
	t.Helper()
	require.NotEmpty(t, spans)
	for _, s := range spans {
		attrs := s.Attributes()
		assert.Contains(t, attrs, semconv.ServerAddress(wantAddress), s.Name())
		assert.Contains(t, attrs, semconv.ServerPort(wantPort), s.Name())
		assert.NotContains(t, attrs, semconv.ServerAddress(bufconnAddr), s.Name())
	}
}

// assertMetricDialTargetAddr asserts every rpc.client.call.duration data point
// carries the dial target's address and port.
func assertMetricDialTargetAddr(t *testing.T, reader sdkmetric.Reader) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	var dps []metricdata.HistogramDataPoint[float64]
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "rpc.client.call.duration" {
				continue
			}
			hist, ok := m.Data.(metricdata.Histogram[float64])
			require.True(t, ok, "unexpected data type %T", m.Data)
			dps = append(dps, hist.DataPoints...)
		}
	}
	require.NotEmpty(t, dps, "no rpc.client.call.duration data points")
	for _, dp := range dps {
		addr, ok := dp.Attributes.Value(semconv.ServerAddressKey)
		assert.True(t, ok, "server.address missing")
		assert.Equal(t, wantAddress, addr.AsString())
		port, ok := dp.Attributes.Value(semconv.ServerPortKey)
		assert.True(t, ok, "server.port missing")
		assert.Equal(t, int64(wantPort), port.AsInt64())
	}
}

func TestNewClientOptionsDialTarget(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		sr, tp := newRecorder()
		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		client := newBufconnClient(t, otelgrpc.NewClientOptions(
			otelgrpc.WithTracerProvider(tp),
			otelgrpc.WithMeterProvider(mp),
		))

		test.DoEmptyUnaryCall(t.Context(), client)
		test.DoServerStreaming(t.Context(), client)

		spans := clientSpans(sr)
		require.Len(t, spans, 2)
		assertDialTargetAddr(t, spans)
		assertMetricDialTargetAddr(t, reader)
	})

	t.Run("connection failure", func(t *testing.T) {
		sr, tp := newRecorder()
		refuse := func(context.Context, string) (net.Conn, error) {
			return nil, errors.New("connection refused")
		}
		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		client := newClient(t, refuse, otelgrpc.NewClientOptions(
			otelgrpc.WithTracerProvider(tp),
			otelgrpc.WithMeterProvider(mp),
		))

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err := client.EmptyCall(ctx, &pb.Empty{})
		require.Error(t, err)

		assertDialTargetAddr(t, clientSpans(sr))
		assertMetricDialTargetAddr(t, reader)
	})

	t.Run("resolver error", func(t *testing.T) {
		sr, tp := newRecorder()
		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

		// The resolver fails on its first resolution, so no address is ever
		// produced and no connection is attempted.
		r := manual.NewBuilderWithScheme("otelgrpc-test")
		r.BuildCallback = func(_ resolver.Target, cc resolver.ClientConn, _ resolver.BuildOptions) {
			cc.ReportError(errors.New("resolution failed"))
		}

		opts := append(otelgrpc.NewClientOptions(
			otelgrpc.WithTracerProvider(tp),
			otelgrpc.WithMeterProvider(mp),
		),
			grpc.WithResolvers(r),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
		)
		conn, err := grpc.NewClient("otelgrpc-test:///myservice.example:443", opts...)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, conn.Close()) })

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err = pb.NewTestServiceClient(conn).EmptyCall(ctx, &pb.Empty{})
		require.ErrorContains(t, err, "resolution failed")

		spans := clientSpans(sr)
		require.Len(t, spans, 1)
		assertDialTargetAddr(t, spans)
		assertMetricDialTargetAddr(t, reader)
	})
}

// countingHandler is a non-otelgrpc stats handler standing in for a user's own.
type countingHandler struct{ begin, end atomic.Int32 }

func (*countingHandler) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}

func (h *countingHandler) HandleRPC(_ context.Context, rs stats.RPCStats) {
	switch rs.(type) {
	case *stats.Begin:
		h.begin.Add(1)
	case *stats.End:
		h.end.Add(1)
	}
}

func (*countingHandler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

func (*countingHandler) HandleConn(context.Context, stats.ConnStats) {}

// userInterceptors counts calls through a user's own interceptors.
type userInterceptors struct{ unary, stream atomic.Int32 }

func (u *userInterceptors) unaryFn(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	u.unary.Add(1)
	return invoker(ctx, method, req, reply, cc, opts...)
}

func (u *userInterceptors) streamFn(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	u.stream.Add(1)
	return streamer(ctx, desc, cc, method, opts...)
}

func TestNewClientOptionsWithUserOptions(t *testing.T) {
	type userSetup struct {
		ui *userInterceptors
		sh *countingHandler
	}
	singleSlot := func(u userSetup) []grpc.DialOption {
		return []grpc.DialOption{
			grpc.WithUnaryInterceptor(u.ui.unaryFn),
			grpc.WithStreamInterceptor(u.ui.streamFn),
		}
	}
	chained := func(u userSetup) []grpc.DialOption {
		return []grpc.DialOption{
			grpc.WithChainUnaryInterceptor(u.ui.unaryFn),
			grpc.WithChainStreamInterceptor(u.ui.streamFn),
		}
	}
	handler := func(u userSetup) []grpc.DialOption {
		return []grpc.DialOption{grpc.WithStatsHandler(u.sh)}
	}

	tests := []struct {
		name            string
		extra           func(userSetup) []grpc.DialOption
		wantInterceptor bool
		wantHandler     bool
	}{
		{name: "single-slot interceptors", extra: singleSlot, wantInterceptor: true},
		{name: "chained interceptors", extra: chained, wantInterceptor: true},
		{name: "foreign stats handler", extra: handler, wantHandler: true},
		{
			name: "all of the above",
			extra: func(u userSetup) []grpc.DialOption {
				return append(append(singleSlot(u), chained(u)...), handler(u)...)
			},
			wantInterceptor: true,
			wantHandler:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sr, tp := newRecorder()
			u := userSetup{ui: &userInterceptors{}, sh: &countingHandler{}}

			opts := append(otelgrpc.NewClientOptions(otelgrpc.WithTracerProvider(tp)), tt.extra(u)...)
			client := newBufconnClient(t, opts)

			test.DoEmptyUnaryCall(t.Context(), client)
			test.DoServerStreaming(t.Context(), client)

			spans := clientSpans(sr)
			require.Len(t, spans, 2)
			assertDialTargetAddr(t, spans)

			if tt.wantInterceptor {
				assert.Positive(t, u.ui.unary.Load(), "user unary interceptor did not run")
				assert.Positive(t, u.ui.stream.Load(), "user stream interceptor did not run")
			}
			if tt.wantHandler {
				assert.Equal(t, int32(2), u.sh.begin.Load(), "user stats handler Begin")
				assert.Equal(t, int32(2), u.sh.end.Load(), "user stats handler End")
			}
		})
	}

	// Baseline: the stats handler alone has no access to the dial target and
	// records the peer address instead.
	t.Run("NewClientHandler only", func(t *testing.T) {
		sr, tp := newRecorder()
		client := newBufconnClient(t, []grpc.DialOption{
			grpc.WithStatsHandler(otelgrpc.NewClientHandler(otelgrpc.WithTracerProvider(tp))),
		})

		test.DoEmptyUnaryCall(t.Context(), client)

		spans := clientSpans(sr)
		require.Len(t, spans, 1)
		attrs := spans[0].Attributes()
		assert.Contains(t, attrs, semconv.ServerAddress(bufconnAddr))
		assert.NotContains(t, attrs, semconv.ServerAddress(wantAddress))
	})
}
