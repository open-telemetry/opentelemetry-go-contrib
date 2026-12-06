// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelgrpc

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// newLazyConn returns a ClientConn for target. grpc.NewClient does not dial
// until the first RPC, so no network is touched.
func newLazyConn(t *testing.T, target string) *grpc.ClientConn {
	t.Helper()
	cc, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cc.Close()) })
	return cc
}

func TestClientInterceptorsSeedDialTarget(t *testing.T) {
	cc := newLazyConn(t, "myservice.example:443")
	want := cc.CanonicalTarget()
	require.Equal(t, "dns:///myservice.example:443", want)

	t.Run("unary", func(t *testing.T) {
		var got any
		invoker := func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
			got = ctx.Value(dialTargetContextKey{})
			return nil
		}
		err := newUnaryClientInterceptor()(t.Context(), "/pkg.Svc/Method", nil, nil, cc, invoker)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("stream", func(t *testing.T) {
		var got any
		streamer := func(ctx context.Context, _ *grpc.StreamDesc, _ *grpc.ClientConn, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
			got = ctx.Value(dialTargetContextKey{})
			return nil, nil
		}
		_, err := newStreamClientInterceptor()(t.Context(), &grpc.StreamDesc{}, cc, "/pkg.Svc/Method", streamer)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
}

func TestServerAddrAttrsFromCanonicalTarget(t *testing.T) {
	tests := []struct {
		name            string
		canonicalTarget string
		want            []attribute.KeyValue
	}{
		// passthrough scheme.
		{
			name:            "passthrough",
			canonicalTarget: "passthrough:///127.0.0.1:7777",
			want:            []attribute.KeyValue{semconv.ServerAddress("127.0.0.1"), semconv.ServerPort(7777)},
		},
		// dns scheme: empty authority.
		{
			name:            "dns empty authority",
			canonicalTarget: "dns:///example.com:443",
			want:            []attribute.KeyValue{semconv.ServerAddress("example.com"), semconv.ServerPort(443)},
		},
		// dns scheme: with authority.
		{
			name:            "dns with authority",
			canonicalTarget: "dns://ns.example.com/example.com:443",
			want:            []attribute.KeyValue{semconv.ServerAddress("example.com"), semconv.ServerPort(443)},
		},
		// dns scheme: plain host:port normalized by gRPC (e.g. "myservice:443" → "dns:///myservice:443").
		{
			name:            "dns normalized host:port",
			canonicalTarget: "dns:///myservice:443",
			want:            []attribute.KeyValue{semconv.ServerAddress("myservice"), semconv.ServerPort(443)},
		},
		// dns scheme: named port, non-numeric port omitted from attributes.
		{
			name:            "dns named port",
			canonicalTarget: "dns:///svc:https",
			want:            []attribute.KeyValue{semconv.ServerAddress("svc")},
		},
		// xds scheme: requires google.golang.org/grpc/xds to be imported in the
		// client binary; without it grpc.NewClient produces "dns:///xds:///..." instead.
		{
			name:            "xds",
			canonicalTarget: "xds:///my-service:50051",
			want:            []attribute.KeyValue{semconv.ServerAddress("my-service"), semconv.ServerPort(50051)},
		},
		// Unix socket: absolute path, leading slash preserved.
		{
			name:            "unix absolute path",
			canonicalTarget: "unix:///tmp/grpc.sock",
			want:            []attribute.KeyValue{semconv.ServerAddress("/tmp/grpc.sock")},
		},
		// unix-abstract scheme.
		{
			name:            "unix-abstract",
			canonicalTarget: "unix-abstract:///grpc.sock",
			want:            []attribute.KeyValue{semconv.ServerAddress("/grpc.sock")},
		},
		// passthrough bufconn: non-address endpoint, best-effort.
		{
			name:            "passthrough bufconn",
			canonicalTarget: "passthrough:///bufnet",
			want:            []attribute.KeyValue{semconv.ServerAddress("bufnet")},
		},
		// IPv6: dns scheme.
		{
			name:            "ipv6 dns",
			canonicalTarget: "dns:///[::1]:8080",
			want:            []attribute.KeyValue{semconv.ServerAddress("::1"), semconv.ServerPort(8080)},
		},
		// IPv6: passthrough scheme.
		{
			name:            "ipv6 passthrough",
			canonicalTarget: "passthrough:///[::1]:8080",
			want:            []attribute.KeyValue{semconv.ServerAddress("::1"), semconv.ServerPort(8080)},
		},
		// url.Parse error path: invalid percent-encoding makes url.Parse fail;
		// too many colons cause SplitHostPort to fail first, so we reach url.Parse.
		{
			name:            "invalid url escape",
			canonicalTarget: "dns:///example%zz.com:443",
			want:            []attribute.KeyValue{semconv.ServerAddress("dns:///example%zz.com:443")},
		},
		// Fast path: bare host:port with no scheme — SplitHostPort succeeds directly.
		{
			name:            "bare host:port",
			canonicalTarget: "127.0.0.1:7777",
			want:            []attribute.KeyValue{semconv.ServerAddress("127.0.0.1"), semconv.ServerPort(7777)},
		},
		// Fast path: bare IPv6 address with numeric port.
		{
			name:            "bare ipv6:port",
			canonicalTarget: "[::1]:8080",
			want:            []attribute.KeyValue{semconv.ServerAddress("::1"), semconv.ServerPort(8080)},
		},
		// Empty host: no usable server address can be determined, so the
		// semantic conventions require the full target and no port.
		{
			name:            "dns empty host",
			canonicalTarget: "dns:///:443",
			want:            []attribute.KeyValue{semconv.ServerAddress("dns:///:443")},
		},
		{
			name:            "passthrough empty host",
			canonicalTarget: "passthrough:///:443",
			want:            []attribute.KeyValue{semconv.ServerAddress("passthrough:///:443")},
		},
		{
			name:            "bare empty host",
			canonicalTarget: ":443",
			want:            []attribute.KeyValue{semconv.ServerAddress(":443")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := serverAddrAttrsFromCanonicalTarget(tt.canonicalTarget)
			assert.Equal(t, tt.want, got)
		})
	}
}
