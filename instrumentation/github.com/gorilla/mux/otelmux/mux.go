// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelmux

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/felixge/httpsnoop"
	"github.com/gorilla/mux"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	otelsemconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"

	"go.opentelemetry.io/contrib/instrumentation/github.com/gorilla/mux/otelmux/internal/request"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gorilla/mux/otelmux/internal/semconv"
)

const (
	// ScopeName is the instrumentation scope name.
	ScopeName = "go.opentelemetry.io/contrib/instrumentation/github.com/gorilla/mux/otelmux"
)

// Middleware sets up a handler to start tracing the incoming
// requests.  The service parameter should describe the name of the
// (virtual) server handling the request.
func Middleware(service string, opts ...Option) mux.MiddlewareFunc {
	cfg := config{}
	for _, opt := range opts {
		opt.apply(&cfg)
	}
	if cfg.TracerProvider == nil {
		cfg.TracerProvider = otel.GetTracerProvider()
	}
	tracer := cfg.TracerProvider.Tracer(
		ScopeName,
		trace.WithInstrumentationVersion(Version),
	)
	if cfg.Propagators == nil {
		cfg.Propagators = otel.GetTextMapPropagator()
	}
	if cfg.spanNameFormatter == nil {
		cfg.spanNameFormatter = defaultSpanNameFunc
	}
	if cfg.MeterProvider == nil {
		cfg.MeterProvider = otel.GetMeterProvider()
	}
	meter := cfg.MeterProvider.Meter(
		ScopeName,
		metric.WithInstrumentationVersion(Version),
	)
	return func(handler http.Handler) http.Handler {
		return traceware{
			service:           service,
			tracer:            tracer,
			propagators:       cfg.Propagators,
			handler:           handler,
			spanNameFormatter: cfg.spanNameFormatter,
			publicEndpoint:    cfg.PublicEndpoint,
			publicEndpointFn:  cfg.PublicEndpointFn,
			filters:           cfg.Filters,
			meter:             meter,
			semconv: semconv.NewHTTPServer(meter, semconv.HTTPServerOptions{
				RecordRequestBodySize:  true,
				RecordResponseBodySize: true,
			}),
			metricAttributesFn: cfg.MetricAttributesFn,
		}
	}
}

type traceware struct {
	service            string
	tracer             trace.Tracer
	propagators        propagation.TextMapPropagator
	handler            http.Handler
	spanNameFormatter  func(string, *http.Request) string
	publicEndpoint     bool
	publicEndpointFn   func(*http.Request) bool
	filters            []Filter
	meter              metric.Meter
	semconv            semconv.HTTPServer
	metricAttributesFn func(*http.Request) []attribute.KeyValue
}

// validMethods are all the OTel recognized HTTP methods.
var validMethods = map[string]struct{}{
	http.MethodGet:     {},
	http.MethodHead:    {},
	http.MethodPost:    {},
	http.MethodPut:     {},
	http.MethodPatch:   {},
	http.MethodDelete:  {},
	http.MethodConnect: {},
	http.MethodOptions: {},
	http.MethodTrace:   {},
}

// defaultSpanNameFunc returns the semconv based default span name.
func defaultSpanNameFunc(routeName string, r *http.Request) string {
	return normalizeMethod(r.Method, "HTTP") + " " + routeName
}

// normalizeMethod returns the upper-cased m if it is a known HTTP method,
// otherwise fallback. Upper-casing matches how http.request.method is recorded.
func normalizeMethod(m, fallback string) string {
	m = strings.ToUpper(m)
	if _, ok := validMethods[m]; !ok {
		return fallback
	}
	return m
}

// ServeHTTP implements the http.Handler interface. It does the actual
// tracing of the request.
func (tw traceware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	requestStartTime := time.Now()
	for _, f := range tw.filters {
		if !f(r) {
			// Simply pass through to the handler if a filter rejects the request
			tw.handler.ServeHTTP(w, r)
			return
		}
	}

	ctx := tw.propagators.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	opts := []trace.SpanStartOption{
		trace.WithAttributes(tw.semconv.RequestTraceAttrs(tw.service, r, semconv.RequestTraceAttrsOpts{})...),
		trace.WithSpanKind(trace.SpanKindServer),
	}

	if tw.publicEndpoint || (tw.publicEndpointFn != nil && tw.publicEndpointFn(r.WithContext(ctx))) {
		opts = append(opts, trace.WithNewRoot())
		// Linking incoming span context if any for public endpoint.
		if s := trace.SpanContextFromContext(ctx); s.IsValid() && s.IsRemote() {
			opts = append(opts, trace.WithLinks(trace.Link{SpanContext: s}))
		}
	}

	routeStr := extractRoute(r)

	if routeStr == "" {
		// routeStr is recorded as http.route on metrics, so it must not
		// carry the raw, client-controlled method.
		method := normalizeMethod(r.Method, "_OTHER")
		routeStr = fmt.Sprintf("HTTP %s route not found", method)
	} else {
		rAttr := tw.semconv.Route(routeStr)
		opts = append(opts, trace.WithAttributes(rAttr))
	}
	ctx, span := tw.tracer.Start(ctx, tw.spanNameFormatter(routeStr, r), opts...)
	defer span.End()

	readRecordFunc := func(int64) {}
	// if request body is nil or NoBody, we don't want to mutate the body as it
	// will affect the identity of it in an unforeseeable way because we assert
	// ReadCloser fulfills a certain interface and it is indeed nil or NoBody.
	bw := request.NewBodyWrapper(r.Body, readRecordFunc)
	if r.Body != nil && r.Body != http.NoBody {
		prevBody := r.Body
		r.Body = bw

		// Restore the original body after the request is processed to avoid issues
		// with extra wrapper since `http/server.go` later checks type of `r.Body`.
		defer func() { r.Body = prevBody }()
	}

	writeRecordFunc := func(int64) {}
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

	rCtx := r.WithContext(ctx)
	tw.handler.ServeHTTP(w, rCtx)
	// Copy MultipartForm back to the original request so net/http's
	// finishRequest can find and remove any temp files ParseMultipartForm
	// created on the context-derived request copy.
	// See https://github.com/open-telemetry/opentelemetry-go-contrib/issues/9070
	if rCtx.MultipartForm != nil {
		r.MultipartForm = rCtx.MultipartForm
	}
	statusCode := rww.StatusCode()
	spanCode, spanMsg := tw.semconv.Status(statusCode)
	var errorType attribute.KeyValue
	writeErr := rww.Error()
	readErr := bw.Error()
	cause := writeErr
	// A fully read body leaves io.EOF as the last read error.
	if cause == nil && readErr != nil && readErr != io.EOF { //nolint:errorlint // io.ReadAll treats only literal io.EOF as clean completion. errors.Is matches wrapped io.EOF as well.
		cause = readErr
	}
	if cause == nil {
		// Use ctx, not rCtx.Context(): downstream middleware may replace and cancel the request context.
		cause = ctx.Err()
	}
	if cause != nil {
		spanCode, spanMsg = codes.Error, cause.Error()
		errorType = otelsemconv.ErrorType(cause)
	} else if spanCode == codes.Error {
		errorType = otelsemconv.ErrorTypeKey.String(strconv.Itoa(statusCode))
	}
	span.SetStatus(spanCode, spanMsg)
	span.SetAttributes(tw.semconv.ResponseTraceAttrs(semconv.ResponseTelemetry{
		StatusCode: statusCode,
		ReadBytes:  bw.BytesRead(),
		ReadError:  readErr,
		WriteBytes: rww.BytesWritten(),
		WriteError: writeErr,
	})...)
	if errorType.Valid() {
		span.SetAttributes(errorType)
	}

	additionalAttributes := tw.metricAttributesFromRequest(r)
	if errorType.Valid() {
		// Prepend so an error.type from metricAttributesFn takes precedence.
		additionalAttributes = append([]attribute.KeyValue{errorType}, additionalAttributes...)
	}
	metricAttributes := semconv.MetricAttributes{
		Req:                  r,
		StatusCode:           statusCode,
		Route:                routeStr,
		AdditionalAttributes: additionalAttributes,
	}

	tw.semconv.RecordMetrics(ctx, semconv.ServerMetricData{
		ServerName:       tw.service,
		ResponseSize:     rww.BytesWritten(),
		MetricAttributes: metricAttributes,
		MetricData: semconv.MetricData{
			RequestSize:     bw.BytesRead(),
			RequestDuration: time.Since(requestStartTime),
		},
	})
}

func (tw traceware) metricAttributesFromRequest(r *http.Request) []attribute.KeyValue {
	var attributeForRequest []attribute.KeyValue
	if tw.metricAttributesFn != nil {
		attributeForRequest = tw.metricAttributesFn(r)
	}
	return attributeForRequest
}

func extractRoute(r *http.Request) string {
	routeStr := r.Pattern

	if routeStr == "" {
		route := mux.CurrentRoute(r)
		if route != nil {
			routeStr, _ = route.GetPathTemplate()
		}
	}
	return routeStr
}
