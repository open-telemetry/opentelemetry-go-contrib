// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelgrpc

// gRPC tracing middleware
// https://opentelemetry.io/docs/specs/semconv/rpc/
import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"google.golang.org/grpc"
	grpc_codes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// NewClientOptions returns the dial options that instrument a gRPC client.
// Pass them to [grpc.NewClient]:
//
//	conn, err := grpc.NewClient(target, otelgrpc.NewClientOptions()...)
//
// Compared with using [NewClientHandler] alone, server.address and
// server.port are taken from the dial target rather than the resolved peer
// address, and are recorded even when a call fails before a connection is
// established. Following the gRPC semantic conventions, how the target is
// read depends on the scheme of the resolver gRPC selects for it:
//
//   - dns and passthrough: the endpoint's host and, if numeric, its port
//     ("dns:///example.com:443" records example.com and 443).
//   - unix and unix-abstract: the socket name, without a port
//     ("unix:///tmp/grpc.sock" records /tmp/grpc.sock). Abstract socket
//     names are prefixed with "@", as gRPC dials them.
//   - any other scheme (for example xds), or an endpoint without a usable
//     host: the full target as configured, without a port.
//
// The returned options are not configuration surface: their number, order,
// and kind may change. Combine them with other dial options using append, and
// do not also register [NewClientHandler] on the same client.
func NewClientOptions(opts ...Option) []grpc.DialOption {
	h := newClientHandler(opts...)
	return []grpc.DialOption{
		grpc.WithStatsHandler(h),
		// Chained so user-registered interceptors are appended, not overwritten.
		grpc.WithChainUnaryInterceptor(newUnaryClientInterceptor(h)),
		grpc.WithChainStreamInterceptor(newStreamClientInterceptor(h)),
	}
}

// newDialTarget returns the server address attributes of cc's dial target,
// owned by h so that no other handler records them.
func newDialTarget(h *clientHandler, cc *grpc.ClientConn) dialTarget {
	return dialTarget{owner: h, attrs: serverAddrAttrsFromTarget(cc.Target(), cc.CanonicalTarget())}
}

// newUnaryClientInterceptor seeds the server address attributes derived from
// the dial target into the context so the client stats handler h can record
// them. The stats API does not expose the target.
func newUnaryClientInterceptor(h *clientHandler) grpc.UnaryClientInterceptor {
	return func(
		ctx context.Context,
		method string,
		req, reply any,
		cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		callOpts ...grpc.CallOption,
	) error {
		ctx = context.WithValue(ctx, dialTargetContextKey{}, newDialTarget(h, cc))
		return invoker(ctx, method, req, reply, cc, callOpts...)
	}
}

// newStreamClientInterceptor is the streaming counterpart of
// newUnaryClientInterceptor.
func newStreamClientInterceptor(h *clientHandler) grpc.StreamClientInterceptor {
	return func(
		ctx context.Context,
		desc *grpc.StreamDesc,
		cc *grpc.ClientConn,
		method string,
		streamer grpc.Streamer,
		callOpts ...grpc.CallOption,
	) (grpc.ClientStream, error) {
		ctx = context.WithValue(ctx, dialTargetContextKey{}, newDialTarget(h, cc))
		return streamer(ctx, desc, cc, method, callOpts...)
	}
}

// serverAddrAttrsFromTarget returns the server address attributes for a client
// dialed with target, following the gRPC semantic conventions.
//
// canonical is [grpc.ClientConn.CanonicalTarget]. Its scheme names the
// resolver gRPC selected, which cannot be derived from target alone: it
// depends on registered resolvers and the default scheme. target is
// [grpc.ClientConn.Target], the target as configured. It keeps what
// canonicalization drops, such as relative Unix socket paths, and is what the
// conventions mean by "the entire target string".
func serverAddrAttrsFromTarget(target, canonical string) []attribute.KeyValue {
	if scheme, rest, ok := strings.Cut(canonical, "://"); ok {
		switch scheme {
		case "dns", "passthrough":
			// Canonical endpoints are already unescaped, so split on the fixed
			// "authority/" prefix rather than re-parsing as a URL.
			if _, ep, ok := strings.Cut(rest, "/"); ok {
				if attrs := hostPortAttrs(ep); attrs != nil {
					return attrs
				}
			}
		case "unix", "unix-abstract":
			if name := unixSocketName(scheme, target); name != "" {
				return []attribute.KeyValue{semconv.ServerAddress(name)}
			}
		}
	}
	// Any other resolver gives the endpoint its own meaning, e.g. a service
	// registry path or an xDS listener name, so record the target in full.
	return []attribute.KeyValue{semconv.ServerAddress(target)}
}

// hostPortAttrs returns the server address attributes for a dns or
// passthrough endpoint, parsed in the same order as gRPC's DNS resolver, or
// nil if ep has no usable host. Unlike gRPC, it does not fill in a default
// port or "localhost" for an empty host: neither is part of the target.
func hostPortAttrs(ep string) []attribute.KeyValue {
	if ep == "" || strings.Contains(ep, "/") {
		return nil
	}
	// A bare IPv4 or IPv6 address, including one with an IPv6 zone.
	if _, err := netip.ParseAddr(ep); err == nil {
		return []attribute.KeyValue{semconv.ServerAddress(ep)}
	}
	if h, pStr, err := net.SplitHostPort(ep); err == nil {
		// gRPC rejects a separator without a port ("host:"), and an empty
		// host names no server.
		if h == "" || pStr == "" {
			return nil
		}
		// Only ports 1-65535 are server ports, as in parseAuthority. gRPC
		// accepts other values ("-1", "65536", "0") and fails at dial time;
		// named ports such as "https" are not a server.port value either.
		if p, err := strconv.ParseUint(pStr, 10, 16); err == nil && p > 0 {
			return []attribute.KeyValue{semconv.ServerAddress(h), semconv.ServerPort(int(p))}
		}
		return []attribute.KeyValue{semconv.ServerAddress(h)}
	}
	// No port: a host name or a bracketed IPv6 address ("[::1]").
	if h, _, err := net.SplitHostPort(ep + ":0"); err == nil && h != "" {
		return []attribute.KeyValue{semconv.ServerAddress(h)}
	}
	return nil
}

// unixSocketName returns the socket name gRPC's Unix resolvers dial for
// target, or "" if there is none.
func unixSocketName(scheme, target string) string {
	u, err := url.Parse(target)
	if err != nil || u.Scheme != scheme {
		// The scheme came from the default scheme. gRPC then parses
		// scheme + ":///" + target, so the name gains a leading "/".
		if u, err = url.Parse(scheme + ":///" + target); err != nil {
			return ""
		}
	}
	// gRPC's Unix resolvers reject a non-empty authority
	// ("unix://tmp/grpc.sock"), so there is no socket name to record.
	if u.Host != "" {
		return ""
	}
	// Same reading as gRPC's Unix resolver: the URL path, else the opaque
	// part ("unix:relative.sock").
	name := u.Path
	if name == "" {
		name = u.Opaque
	}
	if name != "" && scheme == "unix-abstract" {
		return "@" + name
	}
	return name
}

// parseServerAddr splits hostport into server address and numeric port.
// When hostport has no valid host:port pair or a non-numeric port, hasPort is
// false and addr holds the best-effort address string.
func parseServerAddr(hostport string) (addr string, port int, hasPort bool) {
	h, pStr, err := net.SplitHostPort(hostport)
	if err != nil {
		return hostport, 0, false
	}
	p, err := strconv.Atoi(pStr)
	if err != nil {
		return h, 0, false
	}
	return h, p, true
}

// serverAddrAttrs returns the server address attributes for the hostport.
func serverAddrAttrs(hostport string) []attribute.KeyValue {
	addr, port, hasPort := parseServerAddr(hostport)
	if !hasPort {
		return []attribute.KeyValue{semconv.ServerAddress(addr)}
	}
	return []attribute.KeyValue{
		semconv.ServerAddress(addr),
		semconv.ServerPort(port),
	}
}

// serverStatus returns a span status code and message for a given gRPC
// status code. It maps specific gRPC status codes to a corresponding span
// status code and message. This function is intended for use on the server
// side of a gRPC connection.
//
// If the gRPC status code is Unknown, DeadlineExceeded, Unimplemented,
// Internal, Unavailable, or DataLoss, it returns a span status code of Error
// and the message from the gRPC status. Otherwise, it returns a span status
// code of Unset and an empty message.
func serverStatus(grpcStatus *status.Status) (codes.Code, string) {
	switch grpcStatus.Code() {
	case grpc_codes.Unknown,
		grpc_codes.DeadlineExceeded,
		grpc_codes.Unimplemented,
		grpc_codes.Internal,
		grpc_codes.Unavailable,
		grpc_codes.DataLoss:
		return codes.Error, grpcStatus.Message()
	default:
		return codes.Unset, ""
	}
}
