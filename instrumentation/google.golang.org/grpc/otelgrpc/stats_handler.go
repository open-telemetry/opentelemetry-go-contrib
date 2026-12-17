// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelgrpc

import (
	"context"
	"net"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/semconv/v1.45.0/rpcconv"
	"go.opentelemetry.io/otel/trace"

	grpc_codes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc/internal"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc/internal/x"
)

type gRPCContextKey struct{}

// dialTargetContextKey carries the dialTarget seeded by the client
// interceptors of NewClientOptions.
type dialTargetContextKey struct{}

// dialTarget holds the server address attributes derived from a client's dial
// target, stamped with the handler they were seeded for. The context carries
// it into every RPC derived from the call, including nested RPCs on other
// connections, so only the owning handler may use it.
type dialTarget struct {
	owner *clientHandler
	attrs []attribute.KeyValue
}

type gRPCContext struct {
	metricAttrs []attribute.KeyValue
	record      bool
	// dialTarget reports that the handler applied dial target attributes it
	// owns, so the resolved peer address must not be recorded.
	dialTarget bool
}

type serverHandler struct {
	*config

	tracer trace.Tracer

	duration rpcconv.ServerCallDuration
}

// NewServerHandler creates a stats.Handler for a gRPC server.
//
// The following opt-in attributes are recorded on the rpc.server.call.duration
// metric when listed, comma-separated, in the OTEL_GO_X_RPC_METRICS_OPTIN
// environment variable when NewServerHandler is called:
//
//	server.address  Server address from the HTTP/2 :authority header.
//	server.port     Server port from the HTTP/2 :authority header.
//
// Because these values come from client-supplied request headers, untrusted
// clients can increase metric cardinality when enabled.
//
// This feature is experimental and may change.
func NewServerHandler(opts ...Option) stats.Handler {
	c := newConfig(opts)
	if c.SpanKind == trace.SpanKindUnspecified {
		c.SpanKind = trace.SpanKindServer
	}
	c.recordServerAddress = x.OptInMetrics.Enabled(string(semconv.ServerAddressKey))
	c.recordServerPort = x.OptInMetrics.Enabled(string(semconv.ServerPortKey))

	h := &serverHandler{config: c}

	h.tracer = c.TracerProvider.Tracer(
		ScopeName,
		trace.WithInstrumentationVersion(Version),
	)

	meter := c.MeterProvider.Meter(
		ScopeName,
		metric.WithInstrumentationVersion(Version),
		metric.WithSchemaURL(semconv.SchemaURL),
	)

	var err error

	h.duration, err = rpcconv.NewServerCallDuration(
		meter,
		metric.WithExplicitBucketBoundaries(
			0, 0.00001, 0.00005, 0.0001, 0.0003, 0.0006, 0.0008,
			0.001, 0.002, 0.003, 0.004, 0.005, 0.006, 0.008, 0.01,
			0.013, 0.016, 0.02, 0.025, 0.03, 0.04, 0.05, 0.065,
			0.08, 0.1, 0.13, 0.16, 0.2, 0.25, 0.3, 0.4, 0.5,
			0.65, 0.8, 1, 2, 5, 10, 20, 50, 100,
		),
	)
	if err != nil {
		otel.Handle(err)
	}

	return h
}

// TagConn can attach some information to the given context.
func (*serverHandler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

// HandleConn processes the Conn stats.
func (*serverHandler) HandleConn(context.Context, stats.ConnStats) {
}

// TagRPC can attach some information to the given context.
func (h *serverHandler) TagRPC(ctx context.Context, info *stats.RPCTagInfo) context.Context {
	ctx = extract(ctx, h.Propagators)

	var name string
	var attrs []attribute.KeyValue

	name, attrs = internal.ParseFullMethod(info.FullMethodName)
	attrs = append(attrs, semconv.RPCSystemNameGRPC)

	record := true
	if h.Filter != nil {
		record = h.Filter(info)
	}

	if record {
		spanAttributes := attrs
		if len(h.SpanAttributes) > 0 {
			spanAttributes = make([]attribute.KeyValue, 0, len(attrs)+len(h.SpanAttributes))
			spanAttributes = append(append(spanAttributes, attrs...), h.SpanAttributes...)
		}
		opts := []trace.SpanStartOption{
			trace.WithSpanKind(h.SpanKind),
			trace.WithAttributes(spanAttributes...),
		}
		if h.PublicEndpoint || (h.PublicEndpointFn != nil && h.PublicEndpointFn(ctx, info)) {
			opts = append(opts, trace.WithNewRoot())
			// Linking incoming span context if any for public endpoint.
			if s := trace.SpanContextFromContext(ctx); s.IsValid() && s.IsRemote() {
				opts = append(opts, trace.WithLinks(trace.Link{SpanContext: s}))
			}
		}
		ctx, _ = h.tracer.Start(
			trace.ContextWithRemoteSpanContext(ctx, trace.SpanContextFromContext(ctx)),
			name,
			opts...,
		)
	}

	var metricAttrs []attribute.KeyValue
	if len(h.MetricAttributes) == 0 {
		metricAttrs = attrs
	} else {
		metricAttrs = make([]attribute.KeyValue, 0, len(attrs)+len(h.MetricAttributes))
		metricAttrs = append(append(metricAttrs, attrs...), h.MetricAttributes...)
	}

	gctx := gRPCContext{
		metricAttrs: metricAttrs,
		record:      record,
	}

	if h.MetricAttributesFn != nil {
		extraAttrs := h.MetricAttributesFn(ctx)
		gctx.metricAttrs = append(gctx.metricAttrs, extraAttrs...)
	}

	return context.WithValue(ctx, gRPCContextKey{}, &gctx)
}

// HandleRPC processes the RPC stats.
func (h *serverHandler) HandleRPC(ctx context.Context, rs stats.RPCStats) {
	h.handleRPC(ctx, rs, h.duration.Inst(), serverStatus)
}

type clientHandler struct {
	*config

	tracer trace.Tracer

	duration rpcconv.ClientCallDuration
}

// NewClientHandler creates a stats.Handler for a gRPC client.
func NewClientHandler(opts ...Option) stats.Handler {
	return newClientHandler(opts...)
}

func newClientHandler(opts ...Option) *clientHandler {
	c := newConfig(opts)
	if c.SpanKind == trace.SpanKindUnspecified {
		c.SpanKind = trace.SpanKindClient
	}

	h := &clientHandler{config: c}

	h.tracer = c.TracerProvider.Tracer(
		ScopeName,
		trace.WithInstrumentationVersion(Version),
	)

	meter := c.MeterProvider.Meter(
		ScopeName,
		metric.WithInstrumentationVersion(Version),
		metric.WithSchemaURL(semconv.SchemaURL),
	)

	var err error

	h.duration, err = rpcconv.NewClientCallDuration(
		meter,
		metric.WithExplicitBucketBoundaries(
			0, 0.00001, 0.00005, 0.0001, 0.0003, 0.0006, 0.0008,
			0.001, 0.002, 0.003, 0.004, 0.005, 0.006, 0.008, 0.01,
			0.013, 0.016, 0.02, 0.025, 0.03, 0.04, 0.05, 0.065,
			0.08, 0.1, 0.13, 0.16, 0.2, 0.25, 0.3, 0.4, 0.5,
			0.65, 0.8, 1, 2, 5, 10, 20, 50, 100,
		),
	)
	if err != nil {
		otel.Handle(err)
	}

	return h
}

// TagRPC can attach some information to the given context.
func (h *clientHandler) TagRPC(ctx context.Context, info *stats.RPCTagInfo) context.Context {
	var name string
	var attrs []attribute.KeyValue

	name, attrs = internal.ParseFullMethod(info.FullMethodName)
	attrs = append(attrs, semconv.RPCSystemNameGRPC)

	record := true
	if h.Filter != nil {
		record = h.Filter(info)
	}

	// Dial target attributes seeded by this handler's NewClientOptions
	// interceptors. Seeds owned by other handlers reach here through nested
	// RPCs made with a context derived from their call.
	var dialAttrs []attribute.KeyValue
	if dt, ok := ctx.Value(dialTargetContextKey{}).(dialTarget); ok && dt.owner == h {
		dialAttrs = dt.attrs
	}

	if record {
		spanAttributes := attrs
		if len(h.SpanAttributes) > 0 || len(dialAttrs) > 0 {
			spanAttributes = make([]attribute.KeyValue, 0, len(attrs)+len(h.SpanAttributes)+len(dialAttrs))
			spanAttributes = append(append(append(spanAttributes, attrs...), h.SpanAttributes...), dialAttrs...)
		}
		ctx, _ = h.tracer.Start(
			ctx,
			name,
			trace.WithSpanKind(h.SpanKind),
			trace.WithAttributes(spanAttributes...),
		)
	}

	var metricAttrs []attribute.KeyValue
	if len(h.MetricAttributes) == 0 && len(dialAttrs) == 0 {
		metricAttrs = attrs
	} else {
		metricAttrs = make([]attribute.KeyValue, 0, len(attrs)+len(h.MetricAttributes)+len(dialAttrs))
		metricAttrs = append(append(append(metricAttrs, attrs...), h.MetricAttributes...), dialAttrs...)
	}

	gctx := gRPCContext{
		metricAttrs: metricAttrs,
		record:      record,
		dialTarget:  len(dialAttrs) > 0,
	}

	if h.MetricAttributesFn != nil {
		extraAttrs := h.MetricAttributesFn(ctx)
		gctx.metricAttrs = append(gctx.metricAttrs, extraAttrs...)
	}

	return inject(context.WithValue(ctx, gRPCContextKey{}, &gctx), h.Propagators)
}

// HandleRPC processes the RPC stats.
func (h *clientHandler) HandleRPC(ctx context.Context, rs stats.RPCStats) {
	h.handleRPC(
		ctx,
		rs,
		h.duration.Inst(),
		func(s *status.Status) (codes.Code, string) {
			return codes.Error, s.Message()
		},
	)
}

// TagConn can attach some information to the given context.
func (*clientHandler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

// HandleConn processes the Conn stats.
func (*clientHandler) HandleConn(context.Context, stats.ConnStats) {
	// no-op
}

func (c *config) handleRPC(
	ctx context.Context,
	rs stats.RPCStats,
	duration metric.Float64Histogram,
	recordStatus func(*status.Status) (codes.Code, string),
) {
	gctx, _ := ctx.Value(gRPCContextKey{}).(*gRPCContext)
	if gctx != nil && !gctx.record {
		return
	}

	span := trace.SpanFromContext(ctx)

	switch rs := rs.(type) {
	case *stats.Begin:
	case *stats.InPayload:
	case *stats.InHeader:
		if !rs.Client {
			if rs.LocalAddr != nil && span.IsRecording() {
				addr, port, hasPort := parseServerNetAddr(rs.LocalAddr)
				attrs := make([]attribute.KeyValue, 1, 2)
				attrs[0] = semconv.ServerAddress(addr)
				if hasPort {
					attrs = append(attrs, semconv.ServerPort(port))
				}
				span.SetAttributes(attrs...)
			}
			if gctx != nil && (c.recordServerAddress || c.recordServerPort) && duration != nil && duration.Enabled(ctx) {
				if authorities := rs.Header.Get(":authority"); len(authorities) > 0 && authorities[0] != "" {
					addr, port, hasPort := parseAuthority(authorities[0])
					if c.recordServerAddress && addr != "" {
						gctx.metricAttrs = append(gctx.metricAttrs, semconv.ServerAddress(addr))
					}
					if c.recordServerPort && hasPort {
						gctx.metricAttrs = append(gctx.metricAttrs, semconv.ServerPort(port))
					}
				}
			}
		}
	case *stats.OutPayload:
	case *stats.OutTrailer:
	case *stats.OutHeader:
		// Only use the resolved peer address when no dial target was seeded for
		// this handler.
		if rs.Client && rs.RemoteAddr != nil && (span.IsRecording() || gctx != nil) {
			if gctx == nil || !gctx.dialTarget {
				attrs := serverAddrAttrs(rs.RemoteAddr.String())
				if span.IsRecording() {
					span.SetAttributes(attrs...)
				}
				if gctx != nil {
					gctx.metricAttrs = append(gctx.metricAttrs, attrs...)
				}
			}
		}
	case *stats.End:
		var rpcStatusAttr attribute.KeyValue

		var s *status.Status
		if rs.Error != nil {
			s, _ = status.FromError(rs.Error)
			rpcStatusAttr = semconv.RPCStatusCode(canonicalString(s.Code()))
		} else {
			rpcStatusAttr = semconv.RPCStatusCode(canonicalString(grpc_codes.OK))
		}

		if span.IsRecording() {
			if s != nil {
				// Suppress only the default status assignment for configured
				// codes so any status set by the application is preserved.
				if _, ok := c.NonErrorCodes[s.Code()]; !ok {
					span.SetStatus(recordStatus(s))
				}
			}
			span.SetAttributes(rpcStatusAttr)
			span.End()
		}

		if duration != nil && duration.Enabled(ctx) {
			var metricAttrs []attribute.KeyValue
			if gctx != nil {
				// Avoid creating a new attribute set for each Record call.
				metricAttrs = make([]attribute.KeyValue, 0, len(gctx.metricAttrs)+2)
				metricAttrs = append(metricAttrs, gctx.metricAttrs...)
			}
			metricAttrs = append(metricAttrs, rpcStatusAttr)

			// error.type is conditionally required when an RPC fails.
			// Use recordStatus to apply the role-specific client/server rules.
			if s != nil {
				if c, _ := recordStatus(s); c == codes.Error {
					metricAttrs = append(metricAttrs, semconv.ErrorTypeKey.String(canonicalString(s.Code())))
				}
			}

			// Use floating-point division for higher precision.
			elapsedTime := float64(rs.EndTime.Sub(rs.BeginTime)) / float64(time.Second)

			duration.Record(
				ctx,
				elapsedTime,
				metric.WithAttributeSet(attribute.NewSet(metricAttrs...)),
			)
		}

	default:
		return
	}
}

// parseAuthority extracts host and port from an HTTP/2 :authority header value
// of the form "host", "[ipv6]", "host:port", "[ipv6]:port", or ":port".
func parseAuthority(authority string) (host string, port int, hasPort bool) {
	if strings.HasPrefix(authority, "[") {
		addrEnd := strings.IndexByte(authority, ']')
		if addrEnd < 0 {
			return "", 0, false
		}
		if addrEnd == len(authority)-1 {
			h := authority[1:addrEnd]
			if strings.Contains(h, "[") {
				return "", 0, false
			}
			return h, 0, false
		}
	} else if !strings.Contains(authority, ":") {
		return authority, 0, false
	}

	h, pStr, err := net.SplitHostPort(authority)
	if err != nil {
		return "", 0, false
	}
	if pStr == "" {
		return h, 0, false
	}
	p, err := strconv.ParseUint(pStr, 10, 16)
	if err != nil || p == 0 {
		return h, 0, false
	}
	return h, int(p), true
}

// parseServerNetAddr extracts server address and numeric port from a net.Addr.
// Unix domain socket addresses are returned verbatim without a port so socket
// paths containing colons are not split as host:port pairs.
func parseServerNetAddr(a net.Addr) (addr string, port int, hasPort bool) {
	switch a.Network() {
	case "unix", "unixgram", "unixpacket":
		return a.String(), 0, false
	default:
		return parseServerAddr(a.String())
	}
}

func canonicalString(code grpc_codes.Code) string {
	switch code {
	case grpc_codes.OK:
		return "OK"
	case grpc_codes.Canceled:
		return "CANCELLED"
	case grpc_codes.Unknown:
		return "UNKNOWN"
	case grpc_codes.InvalidArgument:
		return "INVALID_ARGUMENT"
	case grpc_codes.DeadlineExceeded:
		return "DEADLINE_EXCEEDED"
	case grpc_codes.NotFound:
		return "NOT_FOUND"
	case grpc_codes.AlreadyExists:
		return "ALREADY_EXISTS"
	case grpc_codes.PermissionDenied:
		return "PERMISSION_DENIED"
	case grpc_codes.ResourceExhausted:
		return "RESOURCE_EXHAUSTED"
	case grpc_codes.FailedPrecondition:
		return "FAILED_PRECONDITION"
	case grpc_codes.Aborted:
		return "ABORTED"
	case grpc_codes.OutOfRange:
		return "OUT_OF_RANGE"
	case grpc_codes.Unimplemented:
		return "UNIMPLEMENTED"
	case grpc_codes.Internal:
		return "INTERNAL"
	case grpc_codes.Unavailable:
		return "UNAVAILABLE"
	case grpc_codes.DataLoss:
		return "DATA_LOSS"
	case grpc_codes.Unauthenticated:
		return "UNAUTHENTICATED"
	default:
		return "CODE(" + strconv.FormatInt(int64(code), 10) + ")"
	}
}
