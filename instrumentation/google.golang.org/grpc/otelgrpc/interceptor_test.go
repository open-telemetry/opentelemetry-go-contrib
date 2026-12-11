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
	h := newClientHandler()
	want := dialTarget{
		owner: h,
		attrs: []attribute.KeyValue{semconv.ServerAddress("myservice.example"), semconv.ServerPort(443)},
	}

	t.Run("unary", func(t *testing.T) {
		var got any
		invoker := func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
			got = ctx.Value(dialTargetContextKey{})
			return nil
		}
		err := newUnaryClientInterceptor(h)(t.Context(), "/pkg.Svc/Method", nil, nil, cc, invoker)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("stream", func(t *testing.T) {
		var got any
		streamer := func(ctx context.Context, _ *grpc.StreamDesc, _ *grpc.ClientConn, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
			got = ctx.Value(dialTargetContextKey{})
			return nil, nil
		}
		_, err := newStreamClientInterceptor(h)(t.Context(), &grpc.StreamDesc{}, cc, "/pkg.Svc/Method", streamer)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
}

// TestServerAddrAttrsFromTarget covers the parser with explicit target and
// canonical pairs. TestNewClientOptionsServerAddressFromTarget covers the same
// rules end to end with the canonical targets gRPC produces.
func TestServerAddrAttrsFromTarget(t *testing.T) {
	addr := semconv.ServerAddress
	port := semconv.ServerPort
	tests := []struct {
		name      string
		target    string
		canonical string
		want      []attribute.KeyValue
	}{
		// dns and passthrough: host[:port] from the canonical endpoint.
		{"dns", "dns:///example.com:443", "dns:///example.com:443", []attribute.KeyValue{addr("example.com"), port(443)}},
		{"dns default scheme", "example.com:443", "dns:///example.com:443", []attribute.KeyValue{addr("example.com"), port(443)}},
		{"dns with authority", "dns://ns.example.com/example.com:443", "dns://ns.example.com/example.com:443", []attribute.KeyValue{addr("example.com"), port(443)}},
		{"dns portless", "example.com", "dns:///example.com", []attribute.KeyValue{addr("example.com")}},
		{"dns named port", "svc:https", "dns:///svc:https", []attribute.KeyValue{addr("svc")}},
		// server.port is recorded only for ports 1-65535; gRPC accepts other
		// values and fails at dial time.
		{"dns port 65535", "dns:///example.com:65535", "dns:///example.com:65535", []attribute.KeyValue{addr("example.com"), port(65535)}},
		{"dns port 0", "dns:///example.com:0", "dns:///example.com:0", []attribute.KeyValue{addr("example.com")}},
		{"dns negative port", "dns:///example.com:-1", "dns:///example.com:-1", []attribute.KeyValue{addr("example.com")}},
		{"dns port above range", "dns:///example.com:65536", "dns:///example.com:65536", []attribute.KeyValue{addr("example.com")}},
		{"dns ipv6", "[::1]:8080", "dns:///[::1]:8080", []attribute.KeyValue{addr("::1"), port(8080)}},
		{"dns bare ipv6", "::1", "dns:///::1", []attribute.KeyValue{addr("::1")}},
		{"dns bracketed ipv6 portless", "dns:///[::1]", "dns:///[::1]", []attribute.KeyValue{addr("::1")}},
		{"dns ipv6 zone", "dns:///fe80::1%25lo", "dns:///fe80::1%lo", []attribute.KeyValue{addr("fe80::1%lo")}},
		{"dns bracketed ipv6 zone portless", "dns:///[fe80::1%25lo]", "dns:///[fe80::1%lo]", []attribute.KeyValue{addr("fe80::1%lo")}},
		{"dns bracketed ipv6 zone with port", "dns:///[fe80::1%25lo]:8080", "dns:///[fe80::1%lo]:8080", []attribute.KeyValue{addr("fe80::1%lo"), port(8080)}},
		{"passthrough", "passthrough:///127.0.0.1:7777", "passthrough:///127.0.0.1:7777", []attribute.KeyValue{addr("127.0.0.1"), port(7777)}},
		{"passthrough non-address endpoint", "passthrough:///bufnet", "passthrough:///bufnet", []attribute.KeyValue{addr("bufnet")}},
		{"passthrough ipv6", "passthrough:///[::1]:8080", "passthrough:///[::1]:8080", []attribute.KeyValue{addr("::1"), port(8080)}},

		// dns and passthrough endpoints without a usable host: full target.
		{"dns empty host", "dns:///:443", "dns:///:443", []attribute.KeyValue{addr("dns:///:443")}},
		{"passthrough empty host", "passthrough:///:443", "passthrough:///:443", []attribute.KeyValue{addr("passthrough:///:443")}},
		{"bare empty host", ":443", "dns:///:443", []attribute.KeyValue{addr(":443")}},
		// A port separator without a port: gRPC's DNS resolver rejects it.
		{"dns trailing colon", "dns:///127.0.0.1:", "dns:///127.0.0.1:", []attribute.KeyValue{addr("dns:///127.0.0.1:")}},
		{"dns bracketed trailing colon", "dns:///[::1]:", "dns:///[::1]:", []attribute.KeyValue{addr("dns:///[::1]:")}},
		{"dns default scheme trailing colon", "127.0.0.1:", "dns:///127.0.0.1:", []attribute.KeyValue{addr("127.0.0.1:")}},
		{"passthrough trailing colon", "passthrough:///127.0.0.1:", "passthrough:///127.0.0.1:", []attribute.KeyValue{addr("passthrough:///127.0.0.1:")}},
		{"unregistered scheme with path", "xds:///svc", "dns:///xds:///svc", []attribute.KeyValue{addr("xds:///svc")}},
		{"unregistered address list", "ipv4:198.51.100.123:50051,198.51.100.124:50051", "dns:///ipv4:198.51.100.123:50051,198.51.100.124:50051", []attribute.KeyValue{addr("ipv4:198.51.100.123:50051,198.51.100.124:50051")}},

		// unix and unix-abstract: socket name from the configured target, no port.
		{"unix absolute", "unix:///tmp/grpc.sock", "unix:///tmp/grpc.sock", []attribute.KeyValue{addr("/tmp/grpc.sock")}},
		{"unix colon in path", "unix:///tmp/grpc:123", "unix:///tmp/grpc:123", []attribute.KeyValue{addr("/tmp/grpc:123")}},
		{"unix relative", "unix:grpc.sock", "unix:///grpc.sock", []attribute.KeyValue{addr("grpc.sock")}},
		{"unix escaped hash", "unix:///tmp/grpc%23socket", "unix:///tmp/grpc#socket", []attribute.KeyValue{addr("/tmp/grpc#socket")}},
		{"unix escaped question mark", "unix:///tmp/grpc%3Fsocket", "unix:///tmp/grpc?socket", []attribute.KeyValue{addr("/tmp/grpc?socket")}},
		{"unix-abstract opaque", "unix-abstract:grpc.sock", "unix-abstract:///grpc.sock", []attribute.KeyValue{addr("@grpc.sock")}},
		{"unix-abstract hierarchical", "unix-abstract:///grpc.sock", "unix-abstract:///grpc.sock", []attribute.KeyValue{addr("@/grpc.sock")}},
		{"unix absolute without authority", "unix:/tmp/grpc.sock", "unix:///tmp/grpc.sock", []attribute.KeyValue{addr("/tmp/grpc.sock")}},
		// A non-empty authority, which gRPC's Unix resolvers reject.
		{"unix with authority", "unix://tmp/grpc.sock", "unix://tmp/grpc.sock", []attribute.KeyValue{addr("unix://tmp/grpc.sock")}},
		{"unix with authority and port", "unix://host:123/run/x.sock", "unix://host:123/run/x.sock", []attribute.KeyValue{addr("unix://host:123/run/x.sock")}},
		{"unix-abstract with authority", "unix-abstract://authority/a/b", "unix-abstract://authority/a/b", []attribute.KeyValue{addr("unix-abstract://authority/a/b")}},
		// unix as the default scheme: gRPC dials the path of the URL it builds as
		// "unix:///" + target, so the socket name gains a leading "/" and is
		// unescaped. Not covered end to end: resolver.SetDefaultScheme also sets
		// a process-wide flag gRPC never clears, which would change the default
		// scheme of every later grpc.NewClient in this test binary.
		{"unix default scheme absolute", "/tmp/grpc.sock", "unix:////tmp/grpc.sock", []attribute.KeyValue{addr("//tmp/grpc.sock")}},
		{"unix default scheme relative", "relative.sock", "unix:///relative.sock", []attribute.KeyValue{addr("/relative.sock")}},
		{"unix default scheme relative dir", "dir/relative.sock", "unix:///dir/relative.sock", []attribute.KeyValue{addr("/dir/relative.sock")}},
		{"unix default scheme escaped", "my%20sock", "unix:///my sock", []attribute.KeyValue{addr("/my sock")}},
		{"unix-abstract default scheme", "grpc.sock", "unix-abstract:///grpc.sock", []attribute.KeyValue{addr("@/grpc.sock")}},

		// Any other scheme: full target, no port.
		{"xds", "xds:///my-service:50051", "xds:///my-service:50051", []attribute.KeyValue{addr("xds:///my-service:50051")}},
		{"xds with authority", "xds://authority.example/my-service", "xds://authority.example/my-service", []attribute.KeyValue{addr("xds://authority.example/my-service")}},
		{"zk", "zk://zookeeper:2181/my-server", "zk://zookeeper:2181/my-server", []attribute.KeyValue{addr("zk://zookeeper:2181/my-server")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, serverAddrAttrsFromTarget(tt.target, tt.canonical))
		})
	}
}
