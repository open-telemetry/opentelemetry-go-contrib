// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelhttp

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/felixge/httpsnoop"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp/internal/request"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp/internal/semconv"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp/internal/x"
)

// middleware is an http middleware which wraps the next handler in a span.
type middleware struct {
	operation string
	server    string

	tracer            trace.Tracer
	propagators       propagation.TextMapPropagator
	spanStartOptions  []trace.SpanStartOption
	readEvent         bool
	writeEvent        bool
	routeTracking     bool
	filters           []Filter
	spanNameFormatter func(string, *http.Request) string
	publicEndpointFn  func(*http.Request) bool

	semconv semconv.HTTPServer
}

// NewHandler wraps the passed handler in a span named after the operation and
// enriches it with metrics.
func NewHandler(handler http.Handler, operation string, opts ...Option) http.Handler {
	return NewMiddleware(operation, opts...)(handler)
}

// NewMiddleware returns a tracing and metrics instrumentation middleware.
// The handler returned by the middleware wraps a handler
// in a span named after the operation and enriches it with metrics.
func NewMiddleware(operation string, opts ...Option) func(http.Handler) http.Handler {
	h := middleware{
		operation: operation,
	}

	defaultOpts := []Option{
		WithSpanOptions(trace.WithSpanKind(trace.SpanKindServer)),
	}

	c := newConfig(append(defaultOpts, opts...)...)
	h.configure(c)

	if h.spanNameFormatter == nil {
		h.spanNameFormatter = func(_ string, r *http.Request) string {
			return h.semconv.SpanName(r)
		}
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.serveHTTP(w, r, next)
		})
	}
}

func (h *middleware) configure(c *config) {
	h.tracer = c.Tracer
	h.propagators = c.Propagators
	h.spanStartOptions = c.SpanStartOptions
	h.readEvent = c.ReadEvent
	h.writeEvent = c.WriteEvent
	h.routeTracking = c.RouteTracking
	h.filters = c.Filters
	h.spanNameFormatter = c.SpanNameFormatter
	h.publicEndpointFn = c.PublicEndpointFn
	h.server = c.ServerName
	h.semconv = semconv.NewHTTPServer(c.Meter, semconv.HTTPServerOptions{
		RecordRequestBodySize:  x.OptInMetrics.Enabled("http.server.request.body.size"),
		RecordResponseBodySize: x.OptInMetrics.Enabled("http.server.response.body.size"),
	})
}

// serveHTTP sets up tracing and calls the given next http.Handler with the span
// context injected into the request context.
func (h *middleware) serveHTTP(w http.ResponseWriter, r *http.Request, next http.Handler) {
	requestStartTime := time.Now()
	for _, f := range h.filters {
		if !f(r) {
			// Simply pass through to the handler if a filter rejects the request
			next.ServeHTTP(w, r)
			return
		}
	}

	ctx := h.propagators.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	// Pre-allocate with enough capacity to prevent slices.Grow allocations
	// 1 (Attributes) + len(spanStartOptions) + 3 (possible NewRoot, Links, Timestamp)
	opts := make([]trace.SpanStartOption, 0, len(h.spanStartOptions)+4)
	opts = append(opts, trace.WithAttributes(h.semconv.RequestTraceAttrs(h.server, r, semconv.RequestTraceAttrsOpts{})...))
	opts = append(opts, h.spanStartOptions...)
	if h.publicEndpointFn != nil && h.publicEndpointFn(r.WithContext(ctx)) {
		opts = append(opts, trace.WithNewRoot())
		// Linking incoming span context if any for public endpoint.
		if s := trace.SpanContextFromContext(ctx); s.IsValid() && s.IsRemote() {
			opts = append(opts, trace.WithLinks(trace.Link{SpanContext: s}))
		}
	}

	tracer := h.tracer

	if tracer == nil {
		if span := trace.SpanFromContext(r.Context()); span.SpanContext().IsValid() {
			tracer = newTracer(span.TracerProvider())
		} else {
			tracer = newTracer(otel.GetTracerProvider())
		}
	}

	if startTime := StartTimeFromContext(ctx); !startTime.IsZero() {
		opts = append(opts, trace.WithTimestamp(startTime))
		requestStartTime = startTime
	}

	ctx, span := tracer.Start(ctx, h.spanNameFormatter(h.operation, r), opts...)
	defer span.End()

	// Track request body reads for the http.request.body.size span attribute
	// and optional read events. This is independent of request body size
	// metric opt-in.
	// if request body is nil or NoBody, we don't want to mutate the body as it
	// will affect the identity of it in an unforeseeable way because we assert
	// ReadCloser fulfills a certain interface and it is indeed nil or NoBody.
	var bw *request.BodyWrapper

	if r.Body != nil && r.Body != http.NoBody {
		readRecordFunc := func(int64) {}
		if h.readEvent {
			readRecordFunc = func(int64) {
				span.AddEvent("read")
			}
		}

		bw = request.NewBodyWrapper(r.Body, readRecordFunc)

		origReq := r
		prevBody := r.Body
		r.Body = bw

		// Restore the original body after the request is processed to avoid issues
		// with extra wrapper since `http/server.go` later checks type of `r.Body`.
		defer func() { origReq.Body = prevBody }()
	}

	writeRecordFunc := func(int64) {}
	if h.writeEvent {
		writeRecordFunc = func(int64) {
			span.AddEvent("write")
		}
	}

	rww := request.NewRespWriterWrapper(w, writeRecordFunc)

	// Wrap w to use our ResponseWriter methods while also exposing
	// other interfaces that w may implement (http.CloseNotifier,
	// http.Flusher, http.Hijacker, http.Pusher, io.ReaderFrom).

	w = httpsnoop.Wrap(w, httpsnoop.Hooks{
		Header: func(httpsnoop.HeaderFunc) httpsnoop.HeaderFunc {
			return rww.Header
		},
		Write: func(httpsnoop.WriteFunc) httpsnoop.WriteFunc {
			return rww.Write
		},
		ReadFrom: func(httpsnoop.ReadFromFunc) httpsnoop.ReadFromFunc {
			return rww.ReadFrom
		},
		WriteHeader: func(httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
			return rww.WriteHeader
		},
		Flush: func(httpsnoop.FlushFunc) httpsnoop.FlushFunc {
			return rww.Flush
		},
		FlushError: func(flush httpsnoop.FlushErrorFunc) httpsnoop.FlushErrorFunc {
			return func() error {
				return rww.FlushWithError(flush)
			}
		},
	})

	labeler, found := LabelerFromContext(ctx)
	if !found {
		ctx = ContextWithLabeler(ctx, labeler)
	}

	var route *routeContext
	if h.routeTracking {
		route = &routeContext{middleware: h, span: span}
		ctx = context.WithValue(ctx, routeContextKey{}, route)
	} else if inherited, _ := ctx.Value(routeContextKey{}).(*routeContext); inherited != nil {
		// A nested instrumented handler controls its own route tracking, rather
		// than letting a helper update an enclosing handler's server span.
		ctx = context.WithValue(ctx, routeContextKey{}, disabledRoute)
	}

	rCtx := r.WithContext(ctx)
	var routeUpdated bool
	defer func() {
		// Copy MultipartForm back to the original request so net/http can
		// find and remove any temp files ParseMultipartForm created on the
		// copy. Deferred so the copy-back also runs during panic unwinding,
		// letting net/http cleanup paths that still run (HTTP/2 handler
		// recovery, outer recovery middleware) find the form.
		if rCtx.MultipartForm != nil {
			r.MultipartForm = rCtx.MultipartForm
		}
		if !routeUpdated {
			h.updateSpanRouteOnUnwind(span, route, r, rCtx)
		}
	}()
	next.ServeHTTP(w, rCtx)

	routeUpdated = true
	capturedRoute := h.updateSpanRoute(span, route, r, rCtx)

	statusCode := rww.StatusCode()
	bytesWritten := rww.BytesWritten()
	var bytesRead int64
	var readErr error
	if bw != nil {
		bytesRead = bw.BytesRead()
		readErr = bw.Error()
	}

	spanCode, spanMsg := h.semconv.Status(statusCode)

	writeErr := rww.Error()
	cause := serverCause(writeErr, readErr, ctx.Err())

	if cause != nil {
		spanCode = codes.Error
	}
	span.SetStatus(spanCode, spanMsg)

	errorType, hasErrorType := h.semconv.ErrorType(statusCode, cause)

	attrs := h.semconv.ResponseTraceAttrs(semconv.ResponseTelemetry{
		StatusCode: statusCode,
		ReadBytes:  bytesRead,
		ReadError:  readErr,
		WriteBytes: bytesWritten,
		WriteError: writeErr,
	})
	if hasErrorType {
		attrs = append(attrs, errorType)
	}
	span.SetAttributes(attrs...)

	additionalAttributes := labeler.Get()
	if hasErrorType {
		additionalAttributes = append([]attribute.KeyValue{errorType}, additionalAttributes...)
	}

	h.semconv.RecordMetrics(ctx, semconv.ServerMetricData{
		ServerName:   h.server,
		ResponseSize: bytesWritten,
		MetricAttributes: semconv.MetricAttributes{
			Req:                  rCtx,
			StatusCode:           statusCode,
			Route:                capturedRoute,
			AdditionalAttributes: additionalAttributes,
		},
		MetricData: semconv.MetricData{
			RequestSize:     bytesRead,
			RequestDuration: time.Since(requestStartTime),
		},
	})
}

type spanNameUpdate struct {
	name string
	set  bool
}

func (h *middleware) formatSpanNameSafe(r *http.Request) (update spanNameUpdate) {
	defer func() {
		_ = recover()
	}()
	return spanNameUpdate{name: h.spanNameFormatter(h.operation, r), set: true}
}

func capturedRoute(route *routeContext) string {
	if route == nil {
		return ""
	}
	route.RLock()
	captured := route.route
	route.RUnlock()
	return captured
}

func (h *middleware) updateSpanRouteOnUnwind(span trace.Span, route *routeContext, origReq, rCtx *http.Request) {
	if capturedRoute(route) != "" || rCtx.Pattern == "" {
		return
	}
	// Format outside route.Lock so a slow spanNameFormatter cannot block
	// a concurrent RouteMiddleware, and recover any formatter panic so it
	// does not replace the handler's original panic (e.g. http.ErrAbortHandler).
	nameUpdate := h.formatSpanNameSafe(rCtx)
	h.applySpanRoute(span, route, origReq, rCtx, nameUpdate)
}

func (h *middleware) updateSpanRoute(span trace.Span, route *routeContext, origReq, rCtx *http.Request) string {
	if captured := capturedRoute(route); captured != "" || rCtx.Pattern == "" {
		return captured
	}
	// Format outside route.Lock so a slow spanNameFormatter cannot block
	// a concurrent RouteMiddleware.
	nameUpdate := spanNameUpdate{name: h.spanNameFormatter(h.operation, rCtx), set: true}
	return h.applySpanRoute(span, route, origReq, rCtx, nameUpdate)
}

func (h *middleware) applySpanRoute(span trace.Span, route *routeContext, origReq, rCtx *http.Request, nameUpdate spanNameUpdate) string {
	var routeStr string
	// RequestTraceAttrs already set http.route from origReq.Pattern before
	// spanStartOptions; only update it when the normalized route changed during ServeHTTP.
	if !isConnectRedirectPattern(rCtx) {
		if candidate := semconv.HTTPRoute(rCtx.Pattern); candidate != "" && candidate != semconv.HTTPRoute(origReq.Pattern) {
			routeStr = candidate
		}
	}

	if route != nil {
		route.Lock()
		defer route.Unlock()
		if route.route != "" {
			// An inner RouteMiddleware recorded a route while we were formatting
			// the outer pattern; preserve the inner route.
			return route.route
		}
		if routeStr != "" {
			route.route = routeStr
		}
	}

	if nameUpdate.set {
		span.SetName(nameUpdate.name)
	}
	if routeStr != "" && span.IsRecording() {
		span.SetAttributes(h.semconv.Route(routeStr))
	}
	return routeStr
}

// isConnectRedirectPattern reports whether r.Pattern is the concrete redirect
// destination path that http.ServeMux sets for an automatic CONNECT
// trailing-slash redirect rather than a registered route template.
func isConnectRedirectPattern(r *http.Request) bool {
	if r.Method != http.MethodConnect || r.URL == nil {
		return false
	}
	escaped := r.URL.EscapedPath()
	if escaped == "" || strings.HasSuffix(escaped, "/") {
		return false
	}
	// Go 1.27 and later use the unescaped request path with a trailing slash.
	redirectPath, err := url.PathUnescape(escaped + "/")
	if err != nil {
		redirectPath = escaped + "/"
	}
	if r.Pattern == redirectPath {
		return true
	}
	// Go 1.26 and earlier clean the request path (removing dot segments and
	// repeated slashes) before appending the trailing slash. This also matches
	// a method-less literal subtree pattern (such as "/a/b/") serving a
	// non-canonical path (such as "/a/b/."); omitting http.route for that
	// request is preferred over exporting a concrete path.
	cleaned := path.Clean("/" + r.URL.Path)
	// path.Clean removes the trailing slash except for root; put it back.
	if strings.HasSuffix(r.URL.Path, "/") && cleaned != "/" {
		cleaned += "/"
	}
	return r.Pattern == cleaned+"/"
}

// serverCause selects the failure cause in priority order: an observed response
// write error, a request-body read error other than literal io.EOF, or the
// request context's error (e.g. client disconnect).
func serverCause(writeErr, readErr, ctxErr error) error {
	if writeErr != nil {
		return writeErr
	}
	//nolint:errorlint // io.ReadAll treats only literal io.EOF as clean completion; wrapped or joined EOF can carry failures.
	if readErr != nil && readErr != io.EOF {
		return readErr
	}
	return ctxErr
}
