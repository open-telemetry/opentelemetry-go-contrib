// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelhttp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/metric/metricdata/metricdatatest"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	otelsemconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp/internal/request"
)

func TestHandler(t *testing.T) {
	testCases := []struct {
		name               string
		handler            func(*testing.T) http.Handler
		requestBody        io.Reader
		expectedStatusCode int
	}{
		{
			name: "implements flusher",
			handler: func(t *testing.T) http.Handler {
				return NewHandler(
					http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						assert.Implements(t, (*http.Flusher)(nil), w)

						w.(http.Flusher).Flush()
						_, _ = io.WriteString(w, "Hello, world!\n")
					}), "test_handler",
				)
			},
			expectedStatusCode: http.StatusOK,
		},
		{
			name: "succeeds",
			handler: func(t *testing.T) http.Handler {
				return NewHandler(
					http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
						assert.NotNil(t, r.Body)

						b, err := io.ReadAll(r.Body)
						assert.NoError(t, err)
						assert.Equal(t, "hello world", string(b))
					}), "test_handler",
				)
			},
			requestBody:        strings.NewReader("hello world"),
			expectedStatusCode: http.StatusOK,
		},
		{
			name: "succeeds with a nil body",
			handler: func(t *testing.T) http.Handler {
				return NewHandler(
					http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
						assert.Nil(t, r.Body)
					}), "test_handler",
				)
			},
			expectedStatusCode: http.StatusOK,
		},
		{
			name: "succeeds with an http.NoBody",
			handler: func(t *testing.T) http.Handler {
				return NewHandler(
					http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
						assert.Equal(t, http.NoBody, r.Body)
					}), "test_handler",
				)
			},
			requestBody:        http.NoBody,
			expectedStatusCode: http.StatusOK,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/", tc.requestBody)
			require.NoError(t, err)

			rr := httptest.NewRecorder()
			tc.handler(t).ServeHTTP(rr, r)
			assert.Equal(t, tc.expectedStatusCode, rr.Result().StatusCode)
			_, ok := r.Body.(*request.BodyWrapper)
			assert.Falsef(t, ok, "body should not be wrapped after request is processed")
		})
	}
}

func TestHandlerResponseControllerFlushError(t *testing.T) {
	flushErr := errors.New("flush failed")
	rw := &flushErrorResponseWriter{flushErr: flushErr}
	h := NewHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.ErrorIs(t, http.NewResponseController(w).Flush(), flushErr)
	}), "test_handler")

	h.ServeHTTP(rw, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/", http.NoBody))

	assert.Equal(t, 1, rw.flushErrorCalls)
	assert.Zero(t, rw.flushCalls)
}

func TestHandlerResponseControllerFlushErrorOnly(t *testing.T) {
	flushErr := errors.New("flush failed")
	rw := &flushErrorOnlyResponseWriter{
		responseRecorder: httptest.NewRecorder(),
		flushErr:         flushErr,
	}
	h := NewHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.ErrorIs(t, http.NewResponseController(w).Flush(), flushErr)
	}), "test_handler")

	h.ServeHTTP(rw, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/", http.NoBody))

	assert.Equal(t, 1, rw.flushErrorCalls)
	assert.Equal(t, 1, rw.writeHeaderCalls)
	assert.Equal(t, http.StatusOK, rw.responseRecorder.Code)
}

func TestHandlerBasics(t *testing.T) {
	enableBodySizeMetrics(t)
	t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "always_off")
	rr := httptest.NewRecorder()

	spanRecorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))

	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	h := NewHandler(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			l, _ := LabelerFromContext(r.Context())
			l.Add(attribute.String("test", "attribute"))

			if _, err := io.WriteString(w, "hello world"); err != nil {
				t.Fatal(err)
			}
		}), "test_handler",
		WithTracerProvider(provider),
		WithMeterProvider(meterProvider),
		WithPropagators(propagation.TraceContext{}),
	)

	// set a custom start time 10 minutes in the past.
	startTime := time.Now().Add(-10 * time.Minute)
	ctx := ContextWithStartTime(t.Context(), startTime)

	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/test", strings.NewReader("foo"))
	r.Pattern = "/test"
	h.ServeHTTP(rr, r)

	rm := metricdata.ResourceMetrics{}
	err := reader.Collect(t.Context(), &rm)
	require.NoError(t, err)
	require.Len(t, rm.ScopeMetrics, 1)
	attrs := attribute.NewSet(
		attribute.String("http.request.method", "GET"),
		attribute.String("http.route", "/test"),
		attribute.Int64("http.response.status_code", 200),

		attribute.String("network.protocol.version", fmt.Sprintf("1.%d", r.ProtoMinor)),
		attribute.String("url.scheme", "http"),
		attribute.String("test", "attribute"),
	)
	assertScopeMetrics(t, rm.ScopeMetrics[0], attrs)

	if got, expected := rr.Result().StatusCode, http.StatusOK; got != expected {
		t.Fatalf("got %d, expected %d", got, expected)
	}

	spans := spanRecorder.Ended()
	if got, expected := len(spans), 1; got != expected {
		t.Fatalf("got %d spans, expected %d", got, expected)
	}
	if !spans[0].SpanContext().IsValid() {
		t.Fatalf("invalid span created: %#v", spans[0].SpanContext())
	}

	d, err := io.ReadAll(rr.Result().Body)
	if err != nil {
		t.Fatal(err)
	}
	if got, expected := string(d), "hello world"; got != expected {
		t.Fatalf("got %q, expected %q", got, expected)
	}
	assert.Equal(t, startTime, spans[0].StartTime())
}

type readerFromResponseRecorder struct{ *httptest.ResponseRecorder }

func (w readerFromResponseRecorder) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(w.ResponseRecorder, r)
}

func TestHandlerResponseBodySizeReadFrom(t *testing.T) {
	enableBodySizeMetrics(t)
	body := "test"
	bodysize := int64(len(body))

	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	h := NewHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// NewHandler passes a httpsnoop-wrapped writer here.
		// Without the ReadFrom hook, this call bypasses byte accounting.
		_, err := w.(io.ReaderFrom).ReadFrom(strings.NewReader(body))
		assert.NoError(t, err)
	}), "test_handler", WithMeterProvider(provider))
	// Expose ReadFrom so httpsnoop preserves it on the wrapped writer.
	w := readerFromResponseRecorder{httptest.NewRecorder()}
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))

	var metrics metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &metrics))
	for _, metric := range metrics.ScopeMetrics[0].Metrics {
		if metric.Name == "http.server.response.body.size" {
			histogram := metric.Data.(metricdata.Histogram[int64])
			assert.Equal(t, bodysize, histogram.DataPoints[0].Sum)
			return
		}
	}
	t.Fatal("response body size metric missing")
}

func assertScopeMetrics(t *testing.T, sm metricdata.ScopeMetrics, attrs attribute.Set) {
	assert.Equal(t, instrumentation.Scope{
		Name:    "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp",
		Version: Version,
	}, sm.Scope)

	require.Len(t, sm.Metrics, 3)

	want := metricdata.ScopeMetrics{
		Scope: instrumentation.Scope{
			Name:    ScopeName,
			Version: Version,
		},
		Metrics: []metricdata.Metrics{
			{
				Name:        "http.server.request.body.size",
				Description: "Size of HTTP server request bodies.",
				Unit:        "By",
				Data: metricdata.Histogram[int64]{
					Temporality: metricdata.CumulativeTemporality,
					DataPoints: []metricdata.HistogramDataPoint[int64]{
						{
							Attributes: attrs,
						},
					},
				},
			},
			{
				Name:        "http.server.response.body.size",
				Description: "Size of HTTP server response bodies.",
				Unit:        "By",
				Data: metricdata.Histogram[int64]{
					Temporality: metricdata.CumulativeTemporality,
					DataPoints: []metricdata.HistogramDataPoint[int64]{
						{
							Attributes: attrs,
						},
					},
				},
			},
			{
				Name:        "http.server.request.duration",
				Description: "Duration of HTTP server requests.",
				Unit:        "s",
				Data: metricdata.Histogram[float64]{
					Temporality: metricdata.CumulativeTemporality,
					DataPoints: []metricdata.HistogramDataPoint[float64]{
						{
							Attributes: attrs,
						},
					},
				},
			},
		},
	}
	metricdatatest.AssertEqual(t, want, sm, metricdatatest.IgnoreTimestamp(), metricdatatest.IgnoreValue(), metricdatatest.IgnoreExemplars())

	// verify that the custom start time, which is 10 minutes in the past, is respected.
	assert.GreaterOrEqual(t, sm.Metrics[2].Data.(metricdata.Histogram[float64]).DataPoints[0].Sum, float64(10*time.Minute/time.Second))
}

func TestHandlerEmittedAttributes(t *testing.T) {
	testCases := []struct {
		name       string
		handler    func(http.ResponseWriter, *http.Request)
		attributes []attribute.KeyValue
	}{
		{
			name: "With a success handler",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			},
			attributes: []attribute.KeyValue{
				attribute.Int("http.response.status_code", http.StatusOK),
			},
		},
		{
			name: "With a failing handler",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
			},
			attributes: []attribute.KeyValue{
				attribute.Int("http.response.status_code", http.StatusBadRequest),
			},
		},
		{
			name: "With an empty handler",
			handler: func(http.ResponseWriter, *http.Request) {
			},
			attributes: []attribute.KeyValue{
				attribute.Int("http.response.status_code", http.StatusOK),
			},
		},
		{
			name: "With persisting initial failing status in handler with multiple WriteHeader calls",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				w.WriteHeader(http.StatusOK)
			},
			attributes: []attribute.KeyValue{
				attribute.Int("http.response.status_code", http.StatusInternalServerError),
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider()
			provider.RegisterSpanProcessor(sr)
			h := NewHandler(
				http.HandlerFunc(tc.handler), "test_handler",
				WithTracerProvider(provider),
			)

			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))

			require.Len(t, sr.Ended(), 1, "should emit a span")
			attrs := sr.Ended()[0].Attributes()

			for _, a := range tc.attributes {
				assert.Contains(t, attrs, a)
			}
		})
	}
}

type respWriteHeaderCounter struct {
	http.ResponseWriter

	headersWritten []int
}

type flushErrorResponseWriter struct {
	flushErr        error
	flushCalls      int
	flushErrorCalls int
}

type flushErrorOnlyResponseWriter struct {
	responseRecorder *httptest.ResponseRecorder
	flushErr         error
	flushErrorCalls  int
	writeHeaderCalls int
}

func (rw *flushErrorOnlyResponseWriter) Header() http.Header {
	return rw.responseRecorder.Header()
}

func (rw *flushErrorOnlyResponseWriter) WriteHeader(statusCode int) {
	rw.writeHeaderCalls++
	rw.responseRecorder.WriteHeader(statusCode)
}

func (rw *flushErrorOnlyResponseWriter) Write(p []byte) (int, error) {
	return rw.responseRecorder.Write(p)
}

func (rw *flushErrorOnlyResponseWriter) FlushError() error {
	rw.flushErrorCalls++
	return rw.flushErr
}

func (*flushErrorResponseWriter) Header() http.Header { return make(http.Header) }

func (*flushErrorResponseWriter) WriteHeader(int) {}

func (*flushErrorResponseWriter) Write(p []byte) (int, error) { return len(p), nil }

func (rw *flushErrorResponseWriter) Flush() { rw.flushCalls++ }

func (rw *flushErrorResponseWriter) FlushError() error {
	rw.flushErrorCalls++
	return rw.flushErr
}

func (rw *respWriteHeaderCounter) WriteHeader(statusCode int) {
	rw.headersWritten = append(rw.headersWritten, statusCode)
	rw.ResponseWriter.WriteHeader(statusCode)
}

func (rw *respWriteHeaderCounter) Flush() {
	if f, ok := rw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func TestHandlerPropagateWriteHeaderCalls(t *testing.T) {
	testCases := []struct {
		name                 string
		handler              func(http.ResponseWriter, *http.Request)
		expectHeadersWritten []int
	}{
		{
			name: "With a success handler",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			},
			expectHeadersWritten: []int{http.StatusOK},
		},
		{
			name: "With a failing handler",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
			},
			expectHeadersWritten: []int{http.StatusBadRequest},
		},
		{
			name: "With an empty handler",
			handler: func(http.ResponseWriter, *http.Request) {
			},

			expectHeadersWritten: nil,
		},
		{
			name: "With calling WriteHeader twice",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				w.WriteHeader(http.StatusOK)
			},
			expectHeadersWritten: []int{http.StatusInternalServerError, http.StatusOK},
		},
		{
			name: "When writing the header indirectly through body write",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("hello"))
			},
			expectHeadersWritten: []int{http.StatusOK},
		},
		{
			name: "With a header already written when writing the body",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte("hello"))
			},
			expectHeadersWritten: []int{http.StatusBadRequest},
		},
		{
			name: "When writing the header indirectly through flush",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				f := w.(http.Flusher)
				f.Flush()
			},
			expectHeadersWritten: []int{http.StatusOK},
		},
		{
			name: "With a header already written when flushing",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				f := w.(http.Flusher)
				f.Flush()
			},
			expectHeadersWritten: []int{http.StatusBadRequest},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider()
			provider.RegisterSpanProcessor(sr)
			h := NewHandler(
				http.HandlerFunc(tc.handler), "test_handler",
				WithTracerProvider(provider),
			)

			recorder := httptest.NewRecorder()
			rw := &respWriteHeaderCounter{ResponseWriter: recorder}
			h.ServeHTTP(rw, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
			require.Equal(t, tc.expectHeadersWritten, rw.headersWritten, "should propagate all WriteHeader calls to underlying ResponseWriter")
		})
	}
}

func TestHandlerRequestWithTraceContext(t *testing.T) {
	rr := httptest.NewRecorder()

	h := NewHandler(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, err := w.Write([]byte("hello world"))
			assert.NoError(t, err)
		}), "test_handler",
	)

	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/", http.NoBody)
	require.NoError(t, err)

	spanRecorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(spanRecorder),
	)
	tracer := provider.Tracer("")
	ctx, span := tracer.Start(t.Context(), "test_request")
	r = r.WithContext(ctx)

	h.ServeHTTP(rr, r)
	assert.Equal(t, http.StatusOK, rr.Result().StatusCode)

	span.End()

	spans := spanRecorder.Ended()
	require.Len(t, spans, 2)

	assert.Equal(t, "GET", spans[0].Name())
	assert.Equal(t, "test_request", spans[1].Name())
	assert.NotEmpty(t, spans[0].Parent().SpanID())
	assert.Equal(t, spans[1].SpanContext().SpanID(), spans[0].Parent().SpanID())
}

func TestWithSpanNameFormatter(t *testing.T) {
	for _, tt := range []struct {
		name string

		formatter    func(operation string, r *http.Request) string
		wantSpanName string
	}{
		{
			name:         "with the default span name formatter",
			wantSpanName: "GET /foo/{id}",
		},
		{
			name: "with a custom span name formatter",
			formatter: func(_ string, r *http.Request) string {
				return fmt.Sprintf("%s %s", r.Method, r.URL.Path)
			},
			wantSpanName: "GET /foo/123",
		},
		{
			name: "with a custom span name formatter using the pattern",
			formatter: func(_ string, r *http.Request) string {
				return fmt.Sprintf("%s %s", r.Method, r.Pattern)
			},
			wantSpanName: "GET /foo/{id}",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spanRecorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(
				sdktrace.WithSpanProcessor(spanRecorder),
			)

			opts := []Option{
				WithTracerProvider(provider),
			}
			if tt.formatter != nil {
				opts = append(opts, WithSpanNameFormatter(tt.formatter))
			}

			mux := http.NewServeMux()
			mux.Handle("/foo/{id}", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				// Nothing to do here
			}))
			h := NewHandler(mux, "test_handler", opts...)

			r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/foo/123", http.NoBody)
			require.NoError(t, err)

			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, r)
			assert.Equal(t, http.StatusOK, rr.Result().StatusCode)

			assert.NoError(t, spanRecorder.ForceFlush(t.Context()))
			spans := spanRecorder.Ended()
			assert.Len(t, spans, 1)
			assert.Equal(t, tt.wantSpanName, spans[0].Name())
		})
	}
}

func TestDefaultSpanNameFormatter(t *testing.T) {
	for _, tt := range []struct {
		name         string
		method       string
		pattern      string
		wantSpanName string
	}{
		{
			name:         "standard method, no pattern",
			method:       http.MethodGet,
			wantSpanName: "GET",
		},
		{
			name:         "standard method, path-only pattern",
			method:       http.MethodGet,
			pattern:      "/foo/{id}",
			wantSpanName: "GET /foo/{id}",
		},
		{
			name:         "standard method, pattern with method prefix",
			method:       http.MethodGet,
			pattern:      "GET /foo/{id}",
			wantSpanName: "GET /foo/{id}",
		},
		{
			name:         "standard method, pattern with host prefix",
			method:       http.MethodGet,
			pattern:      "example.com/foo/{id}",
			wantSpanName: "GET /foo/{id}",
		},
		{
			name:         "nonstandard method, no pattern",
			method:       "CUSTOM",
			wantSpanName: "HTTP",
		},
		{
			name:         "nonstandard method, with pattern",
			method:       "CUSTOM",
			pattern:      "/foo/{id}",
			wantSpanName: "HTTP /foo/{id}",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spanRecorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))

			h := NewHandler(
				http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
				"test_handler",
				WithTracerProvider(provider),
			)

			r, err := http.NewRequestWithContext(t.Context(), tt.method, "http://localhost/foo/123", http.NoBody)
			require.NoError(t, err)
			r.Pattern = tt.pattern

			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, r)

			assert.NoError(t, spanRecorder.ForceFlush(t.Context()))
			spans := spanRecorder.Ended()
			require.Len(t, spans, 1)
			assert.Equal(t, tt.wantSpanName, spans[0].Name())
		})
	}
}

func TestWithPublicEndpointFn(t *testing.T) {
	remoteSpan := trace.SpanContextConfig{
		TraceID:    trace.TraceID{0x01},
		SpanID:     trace.SpanID{0x01},
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	}
	prop := propagation.TraceContext{}

	for _, tt := range []struct {
		name          string
		fn            func(*http.Request) bool
		handlerAssert func(*testing.T, trace.SpanContext)
		spansAssert   func(*testing.T, trace.SpanContext, []sdktrace.ReadOnlySpan)
	}{
		{
			name: "with the method returning true",
			fn: func(*http.Request) bool {
				return true
			},
			handlerAssert: func(t *testing.T, sc trace.SpanContext) {
				// Should be with new root trace.
				assert.True(t, sc.IsValid())
				assert.False(t, sc.IsRemote())
				assert.NotEqual(t, remoteSpan.TraceID, sc.TraceID())
			},
			spansAssert: func(t *testing.T, sc trace.SpanContext, spans []sdktrace.ReadOnlySpan) {
				require.Len(t, spans, 1)
				require.Len(t, spans[0].Links(), 1, "should contain link")
				require.True(t, sc.Equal(spans[0].Links()[0].SpanContext), "should link incoming span context")
			},
		},
		{
			name: "with the method returning false",
			fn: func(*http.Request) bool {
				return false
			},
			handlerAssert: func(t *testing.T, sc trace.SpanContext) {
				// Should have remote span as parent
				assert.True(t, sc.IsValid())
				assert.False(t, sc.IsRemote())
				assert.Equal(t, remoteSpan.TraceID, sc.TraceID())
			},
			spansAssert: func(t *testing.T, _ trace.SpanContext, spans []sdktrace.ReadOnlySpan) {
				require.Len(t, spans, 1)
				require.Empty(t, spans[0].Links(), "should not contain link")
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spanRecorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(
				sdktrace.WithSpanProcessor(spanRecorder),
			)

			h := NewHandler(
				http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					s := trace.SpanFromContext(r.Context())
					tt.handlerAssert(t, s.SpanContext())
				}), "test_handler",
				WithPublicEndpointFn(tt.fn),
				WithPropagators(prop),
				WithTracerProvider(provider),
			)

			r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/", http.NoBody)
			require.NoError(t, err)

			sc := trace.NewSpanContext(remoteSpan)
			ctx := trace.ContextWithSpanContext(t.Context(), sc)
			prop.Inject(ctx, propagation.HeaderCarrier(r.Header))

			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, r)
			assert.Equal(t, http.StatusOK, rr.Result().StatusCode)

			// Recorded span should be linked with an incoming span context.
			assert.NoError(t, spanRecorder.ForceFlush(ctx))
			spans := spanRecorder.Ended()
			tt.spansAssert(t, sc, spans)
		})
	}
}

func TestSpanStatus(t *testing.T) {
	testCases := []struct {
		httpStatusCode int
		wantSpanStatus codes.Code
	}{
		{http.StatusOK, codes.Unset},
		{http.StatusBadRequest, codes.Unset},
		{http.StatusInternalServerError, codes.Error},
	}
	for _, tc := range testCases {
		t.Run(strconv.Itoa(tc.httpStatusCode), func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider()
			provider.RegisterSpanProcessor(sr)
			h := NewHandler(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.httpStatusCode)
				}), "test_handler",
				WithTracerProvider(provider),
			)

			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))

			require.Len(t, sr.Ended(), 1, "should emit a span")
			assert.Equal(t, tc.wantSpanStatus, sr.Ended()[0].Status().Code, "should only set Error status for HTTP statuses >= 500")
		})
	}
}

func TestHandlerWithLabeler(t *testing.T) {
	enableBodySizeMetrics(t)
	const (
		serverRequestSize  = "http.server.request.body.size"
		serverResponseSize = "http.server.response.body.size"
		serverDuration     = "http.server.request.duration"
	)

	additionalAttributes := []attribute.KeyValue{
		attribute.String("fooKey", "fooValue"),
		attribute.String("barKey", "barValue"),
	}
	labeler := new(Labeler)
	labeler.Add(additionalAttributes...)

	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	h := NewHandler(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
		"test_handler",
		WithMeterProvider(meterProvider),
	)

	r, err := http.NewRequestWithContext(
		ContextWithLabeler(t.Context(), labeler),
		http.MethodGet,
		"http://localhost/",
		http.NoBody,
	)
	require.NoError(t, err)
	h.ServeHTTP(httptest.NewRecorder(), r)

	rm := metricdata.ResourceMetrics{}
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 3)

	for _, m := range rm.ScopeMetrics[0].Metrics {
		switch m.Name {
		case serverRequestSize, serverResponseSize:
			d, ok := m.Data.(metricdata.Histogram[int64])
			require.True(t, ok)
			require.Len(t, d.DataPoints, 1)
			containsAttributes(t, d.DataPoints[0].Attributes, additionalAttributes)
		case serverDuration:
			d, ok := m.Data.(metricdata.Histogram[float64])
			require.True(t, ok)
			require.Len(t, d.DataPoints, 1)
			containsAttributes(t, d.DataPoints[0].Attributes, additionalAttributes)
		default:
			t.Fatalf("unexpected metric: %s", m.Name)
		}
	}
}

func TestHandlerServeMuxRouteMetric(t *testing.T) {
	enableBodySizeMetrics(t)
	t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "always_off")

	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	spanRecorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))

	mux := http.NewServeMux()
	mux.Handle("/foo/{id}", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	h := NewHandler(
		mux,
		"test_handler",
		WithMeterProvider(meterProvider),
		WithTracerProvider(tracerProvider),
	)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/foo/123", http.NoBody)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)
	require.Equal(t, http.StatusOK, rr.Result().StatusCode)

	rm := metricdata.ResourceMetrics{}
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 3)

	wantRoute := attribute.String("http.route", "/foo/{id}")
	spans := spanRecorder.Ended()
	require.Len(t, spans, 1)
	assert.Equal(t, "GET /foo/{id}", spans[0].Name())
	assert.Contains(t, spans[0].Attributes(), wantRoute, "server span should carry http.route")

	for _, m := range rm.ScopeMetrics[0].Metrics {
		switch data := m.Data.(type) {
		case metricdata.Histogram[int64]:
			require.Len(t, data.DataPoints, 1)
			assert.Contains(t, data.DataPoints[0].Attributes.ToSlice(), wantRoute, "metric %s should carry http.route", m.Name)
		case metricdata.Histogram[float64]:
			require.Len(t, data.DataPoints, 1)
			assert.Contains(t, data.DataPoints[0].Attributes.ToSlice(), wantRoute, "metric %s should carry http.route", m.Name)
		default:
			t.Fatalf("unexpected metric data type %T for metric %s", m.Data, m.Name)
		}
	}
}

func TestHandlerServeMuxRouteSpanAttribute(t *testing.T) {
	testCases := []struct {
		name           string
		handler        func() http.Handler
		opts           []Option
		method         string
		target         string
		initialPattern string
		wantStatus     int
		wantSpanName   string
		wantRoute      string
		wantHasRoute   bool
	}{
		{
			name: "method-prefixed ServeMux pattern sets http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			method:       http.MethodGet,
			target:       "http://example.com/items/42",
			wantSpanName: "GET /items/{id}",
			wantRoute:    "/items/{id}",
			wantHasRoute: true,
		},
		{
			name: "host-prefixed ServeMux pattern strips host from http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("example.com/items/{id}", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			method:       http.MethodGet,
			target:       "http://example.com/items/42",
			wantSpanName: "GET /items/{id}",
			wantRoute:    "/items/{id}",
			wantHasRoute: true,
		},
		{
			name: "nested ServeMux updates http.route to matched inner pattern",
			handler: func() http.Handler {
				inner := http.NewServeMux()
				inner.HandleFunc("GET /api/users/{id}", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return inner
			},
			method:         http.MethodGet,
			target:         "http://example.com/api/users/99",
			initialPattern: "/api/",
			wantSpanName:   "GET /api/users/{id}",
			wantRoute:      "/api/users/{id}",
			wantHasRoute:   true,
		},
		{
			name: "unmatched ServeMux request omits http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			method:       http.MethodGet,
			target:       "http://example.com/unknown",
			wantSpanName: "GET",
			wantHasRoute: false,
		},
		{
			name: "pattern without slash omits empty http.route",
			handler: func() http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					r.Pattern = "example.com"
					w.WriteHeader(http.StatusOK)
				})
			},
			method:       http.MethodGet,
			target:       "http://example.com/items/42",
			wantSpanName: "GET",
			wantHasRoute: false,
		},
		{
			name: "unchanged pre-populated pattern preserves WithSpanOptions http.route",
			handler: func() http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
			},
			opts: []Option{
				WithSpanOptions(trace.WithAttributes(attribute.String("http.route", "/custom"))),
			},
			method:         http.MethodGet,
			target:         "http://example.com/items/42",
			initialPattern: "GET /items/{id}",
			wantSpanName:   "GET /items/{id}",
			wantRoute:      "/custom",
			wantHasRoute:   true,
		},
		{
			name: "equivalent normalized pattern preserves WithSpanOptions http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			opts: []Option{
				WithSpanOptions(trace.WithAttributes(attribute.String("http.route", "/custom"))),
			},
			method:         http.MethodGet,
			target:         "http://example.com/items/42",
			initialPattern: "/items/{id}",
			wantSpanName:   "GET /items/{id}",
			wantRoute:      "/custom",
			wantHasRoute:   true,
		},
		{
			name: "RouteMiddleware inner route takes precedence over outer ServeMux pattern",
			handler: func() http.Handler {
				inner := http.NewServeMux()
				inner.HandleFunc("GET /api/users/{id}", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				outer := http.NewServeMux()
				outer.Handle("/api/", copyRouteRequest(RouteMiddleware(inner)))
				return outer
			},
			opts: []Option{
				WithRouteTracking(),
			},
			method:       http.MethodGet,
			target:       "http://example.com/api/users/99",
			wantSpanName: "GET /api/users/{id}",
			wantRoute:    "/api/users/{id}",
			wantHasRoute: true,
		},
		{
			name: "CONNECT trailing-slash redirect omits concrete path from http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("CONNECT /rpc/{id}/", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			method:       http.MethodConnect,
			target:       "/rpc/1",
			wantStatus:   http.StatusTemporaryRedirect,
			wantSpanName: "CONNECT /rpc/1/",
			wantHasRoute: false,
		},
		{
			name: "CONNECT trailing-slash redirect with escaped path omits concrete path from http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("CONNECT /rpc/{id}/", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			method:       http.MethodConnect,
			target:       "/rpc/a%20b",
			wantStatus:   http.StatusTemporaryRedirect,
			wantSpanName: "CONNECT /rpc/a b/",
			wantHasRoute: false,
		},
		{
			name: "CONNECT trailing-slash redirect with escaped trailing slash omits concrete path from http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("CONNECT /rpc/{id}/", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			method:       http.MethodConnect,
			target:       "/rpc/a%2F",
			wantStatus:   http.StatusTemporaryRedirect,
			wantSpanName: "CONNECT /rpc/a//",
			wantHasRoute: false,
		},
		{
			// Go 1.26 and earlier clean the redirect destination stored in
			// Request.Pattern ("/rpc/1/"), while later versions preserve the
			// dot segment ("/rpc/./1/"). Use a fixed span name so the test
			// passes for both.
			name: "CONNECT trailing-slash redirect with dot segment omits concrete path from http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("CONNECT /rpc/{segment}/{id}/", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			opts: []Option{
				WithSpanNameFormatter(func(string, *http.Request) string {
					return "CONNECT redirect"
				}),
			},
			method:       http.MethodConnect,
			target:       "/rpc/./1",
			wantStatus:   http.StatusTemporaryRedirect,
			wantSpanName: "CONNECT redirect",
			wantHasRoute: false,
		},
		{
			name: "CONNECT trailing-slash redirect with escaped dot segment omits concrete path from http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("CONNECT /rpc/{segment}/{id}/", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			opts: []Option{
				WithSpanNameFormatter(func(string, *http.Request) string {
					return "CONNECT redirect"
				}),
			},
			method:       http.MethodConnect,
			target:       "/rpc/%2E/1",
			wantStatus:   http.StatusTemporaryRedirect,
			wantSpanName: "CONNECT redirect",
			wantHasRoute: false,
		},
		{
			name: "CONNECT trailing-slash redirect with dot segment and escaped trailing slash omits concrete path from http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("CONNECT /rpc/{segment}/{id}/", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			opts: []Option{
				WithSpanNameFormatter(func(string, *http.Request) string {
					return "CONNECT redirect"
				}),
			},
			method:       http.MethodConnect,
			target:       "/rpc/./a%2F",
			wantStatus:   http.StatusTemporaryRedirect,
			wantSpanName: "CONNECT redirect",
			wantHasRoute: false,
		},
		{
			name: "CONNECT trailing-slash redirect with repeated slash omits concrete path from http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("CONNECT /rpc/{segment}/{id}/", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			opts: []Option{
				WithSpanNameFormatter(func(string, *http.Request) string {
					return "CONNECT redirect"
				}),
			},
			method:       http.MethodConnect,
			target:       "/rpc//1",
			wantStatus:   http.StatusTemporaryRedirect,
			wantSpanName: "CONNECT redirect",
			wantHasRoute: false,
		},
		{
			name: "CONNECT trailing-slash match preserves route template in http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("CONNECT /rpc/{id}/", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			method:       http.MethodConnect,
			target:       "/rpc/1/",
			wantStatus:   http.StatusOK,
			wantSpanName: "CONNECT /rpc/{id}/",
			wantRoute:    "/rpc/{id}/",
			wantHasRoute: true,
		},
		{
			name: "CONNECT exact match preserves route template in http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("CONNECT /rpc/{id}", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			method:       http.MethodConnect,
			target:       "/rpc/1",
			wantStatus:   http.StatusOK,
			wantSpanName: "CONNECT /rpc/{id}",
			wantRoute:    "/rpc/{id}",
			wantHasRoute: true,
		},
		{
			name: "CONNECT exact match with escaped trailing slash preserves route template in http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("CONNECT /rpc/{id}", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			method:       http.MethodConnect,
			target:       "/rpc/a%2F",
			wantStatus:   http.StatusOK,
			wantSpanName: "CONNECT /rpc/{id}",
			wantRoute:    "/rpc/{id}",
			wantHasRoute: true,
		},
		{
			name: "CONNECT methodless match preserves route template in http.route",
			handler: func() http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("/rpc/{id}", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
				return mux
			},
			method:       http.MethodConnect,
			target:       "/rpc/1",
			wantStatus:   http.StatusOK,
			wantSpanName: "CONNECT /rpc/{id}",
			wantRoute:    "/rpc/{id}",
			wantHasRoute: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

			opts := append([]Option{WithTracerProvider(tp)}, tc.opts...)
			h := NewHandler(tc.handler(), "test_handler", opts...)

			r := httptest.NewRequestWithContext(t.Context(), tc.method, tc.target, http.NoBody)
			r.Pattern = tc.initialPattern
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, r)
			if tc.wantStatus != 0 {
				assert.Equal(t, tc.wantStatus, rr.Code)
			}

			spans := sr.Ended()
			require.Len(t, spans, 1)
			assert.Equal(t, tc.wantSpanName, spans[0].Name())

			attrSet := attribute.NewSet(spans[0].Attributes()...)
			gotRoute, ok := attrSet.Value("http.route")
			assert.Equal(t, tc.wantHasRoute, ok)
			if tc.wantHasRoute {
				assert.Equal(t, tc.wantRoute, gotRoute.AsString())
			}
		})
	}
}

func TestHandlerServeMuxRouteSpanAttribute_PanicPreservation(t *testing.T) {
	t.Run("default formatter preserves panic value and route", func(t *testing.T) {
		sr := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

		mux := http.NewServeMux()
		mux.HandleFunc("GET /panic/{id}", func(http.ResponseWriter, *http.Request) {
			panic("handler panic")
		})
		h := NewHandler(mux, "test_handler", WithTracerProvider(tp))

		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/panic/123", http.NoBody)
		var gotPanic any
		func() {
			defer func() { gotPanic = recover() }()
			h.ServeHTTP(httptest.NewRecorder(), r)
		}()

		assert.Equal(t, "handler panic", gotPanic)
		spans := sr.Ended()
		require.Len(t, spans, 1)
		assert.Equal(t, "GET /panic/{id}", spans[0].Name())
		assert.Contains(t, spans[0].Attributes(), attribute.String("http.route", "/panic/{id}"))
	})

	t.Run("panicking formatter does not replace http.ErrAbortHandler", func(t *testing.T) {
		sr := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

		mux := http.NewServeMux()
		mux.HandleFunc("GET /abort/{id}", func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		})
		h := NewHandler(
			mux,
			"test_handler",
			WithTracerProvider(tp),
			WithSpanNameFormatter(func(_ string, r *http.Request) string {
				if r.Pattern != "" {
					panic("formatter failed on aborted request")
				}
				return "initial"
			}),
		)

		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/abort/123", http.NoBody)
		var gotPanic any
		func() {
			defer func() { gotPanic = recover() }()
			h.ServeHTTP(httptest.NewRecorder(), r)
		}()

		assert.Same(t, http.ErrAbortHandler, gotPanic)
		spans := sr.Ended()
		require.Len(t, spans, 1)
		assert.Equal(t, "initial", spans[0].Name())
		assert.Contains(t, spans[0].Attributes(), attribute.String("http.route", "/abort/{id}"))
	})
}

func TestHandlerServeMuxRouteSpanAttribute_PreservesInnerRouteRecordedDuringFallbackFormat(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	releaseInner := make(chan struct{})
	innerDone := make(chan struct{})

	inner := http.NewServeMux()
	inner.HandleFunc("GET /api/users/{id}", func(w http.ResponseWriter, _ *http.Request) {
		<-releaseInner
		w.WriteHeader(http.StatusOK)
	})

	wrappedInner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(innerDone)
		RouteMiddleware(inner).ServeHTTP(w, r)
	})

	outer := http.NewServeMux()
	outer.Handle("/api/", http.TimeoutHandler(copyRouteRequest(wrappedInner), 10*time.Millisecond, "timed out"))

	h := NewHandler(
		outer,
		"test_handler",
		WithTracerProvider(tp),
		WithMeterProvider(mp),
		WithRouteTracking(),
		WithSpanNameFormatter(func(_ string, r *http.Request) string {
			if r.Pattern == "/api/" {
				// Fallback formatting must run outside route.Lock so RouteMiddleware
				// can finish recording the inner route concurrently.
				lockHeld := false
				if route, ok := r.Context().Value(routeContextKey{}).(*routeContext); ok && route != nil {
					if route.TryLock() {
						route.Unlock()
					} else {
						lockHeld = true
						t.Error("fallback spanNameFormatter must not run while holding route.Lock")
					}
				}
				close(releaseInner)
				if !lockHeld {
					select {
					case <-innerDone:
					case <-time.After(5 * time.Second):
						t.Error("timed out waiting for RouteMiddleware to finish")
					}
				}
				return "GET /api/"
			}
			if r.Pattern != "" {
				return r.Pattern
			}
			return "GET"
		}),
	)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/api/users/99", http.NoBody)
	h.ServeHTTP(httptest.NewRecorder(), r)

	select {
	case <-innerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for inner handler cleanup")
	}

	spans := sr.Ended()
	require.Len(t, spans, 1)
	assert.Equal(t, "GET /api/users/{id}", spans[0].Name())
	attrSet := attribute.NewSet(spans[0].Attributes()...)
	gotRoute, ok := attrSet.Value("http.route")
	require.True(t, ok)
	assert.Equal(t, "/api/users/{id}", gotRoute.AsString())

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	foundDuration := false
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if m.Name != "http.server.request.duration" {
			continue
		}
		foundDuration = true
		data, ok := m.Data.(metricdata.Histogram[float64])
		require.True(t, ok)
		require.Len(t, data.DataPoints, 1)
		v, ok := data.DataPoints[0].Attributes.Value("http.route")
		require.True(t, ok)
		assert.Equal(t, "/api/users/{id}", v.AsString())
	}
	assert.True(t, foundDuration)
}

type nonRecordingSpanSpy struct {
	noop.Span
	setAttrs []attribute.KeyValue
}

func (s *nonRecordingSpanSpy) SetAttributes(kv ...attribute.KeyValue) {
	s.setAttrs = append(s.setAttrs, kv...)
}

type nonRecordingTracerSpy struct {
	noop.Tracer
	span *nonRecordingSpanSpy
}

func (t *nonRecordingTracerSpy) Start(ctx context.Context, _ string, _ ...trace.SpanStartOption) (context.Context, trace.Span) {
	return trace.ContextWithSpan(ctx, t.span), t.span
}

type nonRecordingTracerProviderSpy struct {
	noop.TracerProvider
	tracer *nonRecordingTracerSpy
}

func (p *nonRecordingTracerProviderSpy) Tracer(_ string, _ ...trace.TracerOption) trace.Tracer {
	return p.tracer
}

func TestHandlerServeMuxRouteSpanAttribute_NonRecordingSpanSkipsLateAttrButRecordsMetric(t *testing.T) {
	spySpan := &nonRecordingSpanSpy{}
	tp := &nonRecordingTracerProviderSpy{tracer: &nonRecordingTracerSpy{span: spySpan}}
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := NewHandler(mux, "test_handler", WithTracerProvider(tp), WithMeterProvider(mp))

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/items/42", http.NoBody)
	h.ServeHTTP(httptest.NewRecorder(), r)

	for _, kv := range spySpan.setAttrs {
		assert.NotEqual(t, attribute.Key("http.route"), kv.Key, "non-recording span must skip late http.route SetAttributes call")
	}

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	foundDuration := false
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if m.Name != "http.server.request.duration" {
			continue
		}
		foundDuration = true
		data, ok := m.Data.(metricdata.Histogram[float64])
		require.True(t, ok)
		require.Len(t, data.DataPoints, 1)
		v, ok := data.DataPoints[0].Attributes.Value("http.route")
		require.True(t, ok)
		assert.Equal(t, "/items/{id}", v.AsString())
	}
	assert.True(t, foundDuration)
}

func TestHandlerMetricsIgnoreRequestHost(t *testing.T) {
	t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "always_off")

	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	h := NewHandler(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
		"test_handler",
		WithMeterProvider(meterProvider),
	)

	for _, host := range []string{"a.example", "b.example:8080", "c.example:9090"} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
		r.Host = host
		h.ServeHTTP(httptest.NewRecorder(), r)
	}

	rm := metricdata.ResourceMetrics{}
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)

	var found bool
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if m.Name != "http.server.request.duration" {
			continue
		}
		found = true
		data, ok := m.Data.(metricdata.Histogram[float64])
		require.True(t, ok)
		require.Len(t, data.DataPoints, 1, "distinct Host values must not create new series")
		assert.Equal(t, uint64(3), data.DataPoints[0].Count)
		_, ok = data.DataPoints[0].Attributes.Value("server.address")
		assert.False(t, ok)
		_, ok = data.DataPoints[0].Attributes.Value("server.port")
		assert.False(t, ok)
	}
	assert.True(t, found, "http.server.request.duration not recorded")
}

func TestHandlerReceivesRoutedRequest(t *testing.T) {
	t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "always_off")

	var gotPattern, gotID string
	var spanValid bool

	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	spanRecorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))

	mux := http.NewServeMux()
	mux.Handle("/foo/{id}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPattern = r.Pattern
		gotID = r.PathValue("id")
		spanValid = trace.SpanFromContext(r.Context()).SpanContext().IsValid()
		w.WriteHeader(http.StatusOK)
	}))

	h := NewHandler(
		mux,
		"test_handler",
		WithMeterProvider(meterProvider),
		WithTracerProvider(tracerProvider),
	)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/foo/123", http.NoBody)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)

	require.Equal(t, http.StatusOK, rr.Result().StatusCode)
	assert.Equal(t, "/foo/{id}", gotPattern, "handler should receive the routed pattern")
	assert.Equal(t, "123", gotID, "handler should receive the routed path value")
	assert.True(t, spanValid, "handler should receive a request carrying a valid span context")
}

func TestMessageEventAttributes(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(spanRecorder),
	)

	h := NewHandler(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if !assert.NoError(t, err) {
				return
			}

			_, err = w.Write(body)
			assert.NoError(t, err)
		}),
		"test_handler",
		WithTracerProvider(provider),
		WithMessageEvents(ReadEvents, WriteEvents),
	)

	const payload = "hello world"
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(payload))
	h.ServeHTTP(httptest.NewRecorder(), req)

	require.Len(t, spanRecorder.Ended(), 1)

	var readEvents, writeEvents int
	span := spanRecorder.Ended()[0]
	for _, event := range span.Events() {
		switch event.Name {
		case "read":
			readEvents++
			assert.Empty(t, event.Attributes)
		case "write":
			writeEvents++
			assert.Empty(t, event.Attributes)
		}
	}

	assert.Positive(t, readEvents)
	assert.Positive(t, writeEvents)
	assert.Contains(t, span.Attributes(), attribute.Int("http.request.body.size", len(payload)))
	assert.Contains(t, span.Attributes(), attribute.Int("http.response.body.size", len(payload)))
	for _, attr := range span.Attributes() {
		assert.NotEqual(t, attribute.Key("http.read_bytes"), attr.Key)
		assert.NotEqual(t, attribute.Key("http.read_error"), attr.Key)
		assert.NotEqual(t, attribute.Key("http.wrote_bytes"), attr.Key)
		assert.NotEqual(t, attribute.Key("http.write_error"), attr.Key)
	}
}

func BenchmarkHandlerServeHTTP(b *testing.B) {
	tp := sdktrace.NewTracerProvider()
	mp := sdkmetric.NewMeterProvider()
	payload := []byte("payload")

	for _, bb := range []struct {
		name    string
		handler http.Handler
		method  string
		body    []byte
	}{
		{
			name: "without the otelhttp handler",
			handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, "Hello World")
			}),
			method: http.MethodGet,
		},
		{
			name: "with the otelhttp handler",
			handler: NewHandler(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(w, "Hello World")
				}),
				"test_handler",
				WithTracerProvider(tp),
				WithMeterProvider(mp),
			),
			method: http.MethodGet,
		},
		{
			name: "no body default",
			handler: NewHandler(
				http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}),
				"test_handler",
				WithTracerProvider(tp),
				WithMeterProvider(mp),
			),
			method: http.MethodGet,
		},
		{
			name: "no body with read events",
			handler: NewHandler(
				http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}),
				"test_handler",
				WithTracerProvider(tp),
				WithMeterProvider(mp),
				WithMessageEvents(ReadEvents),
			),
			method: http.MethodGet,
		},
		{
			name: "with body and read events",
			handler: NewHandler(
				http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
				}),
				"test_handler",
				WithTracerProvider(tp),
				WithMeterProvider(mp),
				WithMessageEvents(ReadEvents),
			),
			method: http.MethodPost,
			body:   payload,
		},
	} {
		b.Run(bb.name, func(b *testing.B) {
			rr := httptest.NewRecorder()
			var reader *bytes.Reader
			var reqBody io.Reader = http.NoBody
			if bb.body != nil {
				reader = bytes.NewReader(bb.body)
				reqBody = reader
			}

			r, err := http.NewRequestWithContext(b.Context(), bb.method, "http://localhost/", reqBody)
			require.NoError(b, err)

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				rr.Body.Reset()
				if reader != nil {
					reader.Reset(bb.body)
				}
				bb.handler.ServeHTTP(rr, r)
			}
		})
	}
}

func TestHandlerBodySizeMetricsOptIn(t *testing.T) {
	tests := []struct {
		name             string
		option           string
		wantRequestSize  bool
		wantResponseSize bool
	}{
		{
			name: "disabled by default",
		},
		{
			name:            "request body size only",
			option:          "http.server.request.body.size",
			wantRequestSize: true,
		},
		{
			name:             "response body size only",
			option:           "http.server.response.body.size",
			wantResponseSize: true,
		},
		{
			name:             "both request and response body size",
			option:           "http.server.request.body.size,http.server.response.body.size",
			wantRequestSize:  true,
			wantResponseSize: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", tt.option)

			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

			handler := NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := io.Copy(io.Discard, r.Body)
				if err != nil {
					t.Errorf("failed to read request body: %v", err)
					return
				}

				_, err = io.WriteString(w, "response")
				if err != nil {
					t.Errorf("failed to write response: %v", err)
				}
			}), "test", WithMeterProvider(provider))

			req := httptest.NewRequestWithContext(
				t.Context(),
				http.MethodPost,
				"/",
				strings.NewReader("request"),
			)
			handler.ServeHTTP(httptest.NewRecorder(), req)

			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(t.Context(), &rm))

			assertMetricPresence(t, rm, "http.server.request.body.size", tt.wantRequestSize)
			assertMetricPresence(t, rm, "http.server.response.body.size", tt.wantResponseSize)
			assertMetricPresence(t, rm, "http.server.request.duration", true)
		})
	}
}

func assertMetricPresence(t *testing.T, rm metricdata.ResourceMetrics, name string, want bool) {
	t.Helper()

	found := slices.ContainsFunc(rm.ScopeMetrics, func(sm metricdata.ScopeMetrics) bool {
		return slices.ContainsFunc(sm.Metrics, func(m metricdata.Metrics) bool { return m.Name == name })
	})

	assert.Equal(t, want, found, "unexpected presence of metric %q", name)
}

func enableBodySizeMetrics(t testing.TB) {
	t.Helper()
	t.Setenv(
		"OTEL_GO_X_HTTP_METRICS_OPTIN",
		"http.server.request.body.size,http.server.response.body.size,http.client.request.body.size",
	)
}

// TestReadEvents_BodyPresent verifies that a read event and the request body
// size attribute are recorded when a Read() operation is executed on a valid body.
func TestReadEvents_BodyPresent(t *testing.T) {
	payload := []byte("payload")
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))

	handler := NewHandler(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			buf := make([]byte, 16)
			n, err := r.Body.Read(buf)
			assert.NoError(t, err)
			assert.Equal(t, len(payload), n)
			assert.Equal(t, payload, buf[:n])
			w.WriteHeader(http.StatusOK)
		}),
		"test_handler",
		WithTracerProvider(tp),
		WithMessageEvents(ReadEvents),
	)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", bytes.NewReader(payload))
	handler.ServeHTTP(httptest.NewRecorder(), req)

	spans := exp.GetSpans()
	require.Len(t, spans, 1)

	var readEvents int
	for _, event := range spans[0].Events {
		if event.Name == "read" {
			readEvents++
		}
	}
	assert.Equal(t, 1, readEvents, "expected exactly one read event for a single read call")
	assert.Contains(t, spans[0].Attributes, attribute.Int("http.request.body.size", len(payload)))
}

func TestReadEvents_NoBody(t *testing.T) {
	tests := []struct {
		name string
		body io.ReadCloser
	}{
		{name: "http.NoBody", body: http.NoBody},
		{name: "nil body", body: nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			exp := tracetest.NewInMemoryExporter()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))

			handler := NewHandler(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				}),
				"test_handler",
				WithTracerProvider(tp),
				WithMessageEvents(ReadEvents),
			)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
			req.Body = tc.body
			handler.ServeHTTP(httptest.NewRecorder(), req)

			spans := exp.GetSpans()
			require.Len(t, spans, 1)

			for _, event := range spans[0].Events {
				assert.NotEqual(t, "read", event.Name, "expected no read events for body-less request")
			}
		})
	}
}

// reproducing a real HTTP/1.1 client disconnect.
func TestServeHTTPClientDisconnect(t *testing.T) {
	enableBodySizeMetrics(t)
	sr := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	handlerStarted := make(chan struct{})
	h := NewHandler(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(handlerStarted)
			<-r.Context().Done()
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("cancelled"))
		}),
		"test_handler",
		WithTracerProvider(provider),
		WithMeterProvider(meterProvider),
	)

	srv := httptest.NewServer(h)
	defer srv.Close()

	reqCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, srv.URL, http.NoBody)
	require.NoError(t, err)

	const waitTimeout = 5 * time.Second

	requestDone := make(chan error, 1)
	go func() {
		resp, doErr := srv.Client().Do(req)
		if doErr == nil {
			_ = resp.Body.Close()
		}
		requestDone <- doErr
	}()

	select {
	case <-handlerStarted:
	case <-time.After(waitTimeout):
		t.Fatal("timed out waiting for handler to start")
	}
	cancel()
	select {
	case doErr := <-requestDone:
		if doErr != nil && !errors.Is(doErr, context.Canceled) {
			t.Errorf("client request returned unexpected error: %v", doErr)
		}
	case <-time.After(waitTimeout):
		t.Fatal("timed out waiting for client request to finish")
	}

	require.Eventually(t, func() bool {
		return len(sr.Ended()) == 1
	}, time.Second, 10*time.Millisecond, "handler should finish and end the span after the client disconnects")

	span := sr.Ended()[0]
	assert.Equal(t, codes.Error, span.Status().Code)
	assert.Contains(t, span.Attributes(), attribute.Int("http.response.status_code", http.StatusInternalServerError))

	var spanErrorTypeAttr attribute.KeyValue
	var foundSpanErrorType bool
	for _, attr := range span.Attributes() {
		if attr.Key == otelsemconv.ErrorTypeKey {
			spanErrorTypeAttr = attr
			foundSpanErrorType = true
			break
		}
	}
	require.True(t, foundSpanErrorType, "expected an error.type attribute on the span")
	assert.Equal(t, "context_canceled", spanErrorTypeAttr.Value.AsString())

	rm := metricdata.ResourceMetrics{}
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)

	var durationMetric *metricdata.Metrics
	for i, m := range rm.ScopeMetrics[0].Metrics {
		if m.Name == "http.server.request.duration" {
			durationMetric = &rm.ScopeMetrics[0].Metrics[i]
			break
		}
	}
	require.NotNil(t, durationMetric, "expected to find the http.server.request.duration metric")

	histogram, ok := durationMetric.Data.(metricdata.Histogram[float64])
	require.True(t, ok)
	require.Len(t, histogram.DataPoints, 1)
	metricErrorType, ok := histogram.DataPoints[0].Attributes.Value(otelsemconv.ErrorTypeKey)
	require.True(t, ok, "expected error.type attribute on the request duration metric")
	assert.Equal(t, spanErrorTypeAttr.Value.AsString(), metricErrorType.AsString())
}

func TestServeHTTPLabelerErrorTypeAttribute(t *testing.T) {
	enableBodySizeMetrics(t)
	sr := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	h := NewHandler(
		http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			labeler, _ := LabelerFromContext(r.Context())
			labeler.Add(otelsemconv.ErrorTypeKey.String("custom_error_type"))
		}),
		"test_handler",
		WithTracerProvider(provider),
		WithMeterProvider(meterProvider),
	)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/", http.NoBody))

	require.Len(t, sr.Ended(), 1)
	assert.Equal(t, codes.Error, sr.Ended()[0].Status().Code)

	rm := metricdata.ResourceMetrics{}
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)

	var found bool
	for _, m := range rm.ScopeMetrics[0].Metrics {
		histogram, ok := m.Data.(metricdata.Histogram[float64])
		if !ok {
			continue
		}
		require.Len(t, histogram.DataPoints, 1)
		errorType, ok := histogram.DataPoints[0].Attributes.Value(otelsemconv.ErrorTypeKey)
		require.True(t, ok, "expected error.type on the %s metric", m.Name)
		assert.Equal(t, "custom_error_type", errorType.AsString(), "caller-supplied error.type must take precedence")
		found = true
	}
	require.True(t, found, "expected the http.server.request.duration metric")
}

func TestServeHTTPServerErrorSetsErrorType(t *testing.T) {
	enableBodySizeMetrics(t)
	sr := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	h := NewHandler(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}),
		"test_handler",
		WithTracerProvider(tracerProvider),
		WithMeterProvider(meterProvider),
	)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))

	require.Len(t, sr.Ended(), 1)
	assert.Contains(t, sr.Ended()[0].Attributes(), otelsemconv.ErrorTypeKey.String(strconv.Itoa(http.StatusInternalServerError)))

	rm := metricdata.ResourceMetrics{}
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 3)
	for _, metric := range rm.ScopeMetrics[0].Metrics {
		var attrs attribute.Set
		switch data := metric.Data.(type) {
		case metricdata.Histogram[int64]:
			require.Len(t, data.DataPoints, 1)
			attrs = data.DataPoints[0].Attributes
		case metricdata.Histogram[float64]:
			require.Len(t, data.DataPoints, 1)
			attrs = data.DataPoints[0].Attributes
		default:
			t.Fatalf("unexpected metric data type %T", data)
		}
		value, ok := attrs.Value(otelsemconv.ErrorTypeKey)
		require.True(t, ok, metric.Name+" should include error.type")
		assert.Equal(t, strconv.Itoa(http.StatusInternalServerError), value.AsString(), metric.Name)
	}
}

func TestServeHTTPSuccessfulBodyReadNoErrorType(t *testing.T) {
	enableBodySizeMetrics(t)
	sr := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	h := NewHandler(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			w.WriteHeader(http.StatusOK)
		}),
		"test_handler",
		WithTracerProvider(tracerProvider),
		WithMeterProvider(meterProvider),
	)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("request body"))
	h.ServeHTTP(httptest.NewRecorder(), req)

	require.Len(t, sr.Ended(), 1)
	span := sr.Ended()[0]
	// Reading the request body to completion reports io.EOF, which must not be
	// treated as a failure: the span stays Unset and carries no error.type.
	assert.Equal(t, codes.Unset, span.Status().Code)
	for _, attr := range span.Attributes() {
		assert.NotEqual(t, otelsemconv.ErrorTypeKey, attr.Key, "successful request should not set error.type")
	}

	rm := metricdata.ResourceMetrics{}
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 3)
	for _, metric := range rm.ScopeMetrics[0].Metrics {
		var attrs attribute.Set
		switch data := metric.Data.(type) {
		case metricdata.Histogram[int64]:
			require.Len(t, data.DataPoints, 1)
			attrs = data.DataPoints[0].Attributes
		case metricdata.Histogram[float64]:
			require.Len(t, data.DataPoints, 1)
			attrs = data.DataPoints[0].Attributes
		default:
			t.Fatalf("unexpected metric data type %T", data)
		}
		_, ok := attrs.Value(otelsemconv.ErrorTypeKey)
		assert.False(t, ok, metric.Name+" should not include error.type")
	}
}

type writeFailError struct{}

func (writeFailError) Error() string { return "write failed" }

type readFailError struct{}

func (readFailError) Error() string { return "read failed" }

type errBody struct {
	err error
}

func (b errBody) Read([]byte) (int, error) { return 0, b.err }
func (errBody) Close() error               { return nil }

type errWriter struct {
	http.ResponseWriter
	err error
}

func (w errWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	return w.ResponseWriter.Write(p)
}

func TestServeHTTPErrorTypeCausePriority(t *testing.T) {
	enableBodySizeMetrics(t)
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	deadlineCtx, deadlineCancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	t.Cleanup(deadlineCancel)

	tests := []struct {
		name          string
		ctx           context.Context
		body          io.Reader
		writeErr      error
		wantErrorType string
	}{
		{
			name:          "write error",
			ctx:           t.Context(),
			body:          http.NoBody,
			writeErr:      writeFailError{},
			wantErrorType: "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp.writeFailError",
		},
		{
			name:          "non-EOF body read error",
			ctx:           t.Context(),
			body:          errBody{err: readFailError{}},
			wantErrorType: "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp.readFailError",
		},
		{
			name:          "wrapped EOF body read error",
			ctx:           t.Context(),
			body:          errBody{err: fmt.Errorf("read failed: %w", io.EOF)},
			wantErrorType: "fmt.wrapError",
		},
		{
			name:          "joined EOF body read error wins over context",
			ctx:           canceledCtx,
			body:          errBody{err: errors.Join(io.EOF, readFailError{})},
			wantErrorType: "errors.joinError",
		},
		{
			name:          "write error wins over read and context",
			ctx:           canceledCtx,
			body:          errBody{err: readFailError{}},
			writeErr:      writeFailError{},
			wantErrorType: "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp.writeFailError",
		},
		{
			name:          "read error wins over context",
			ctx:           canceledCtx,
			body:          errBody{err: readFailError{}},
			wantErrorType: "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp.readFailError",
		},
		{
			name:          "context canceled",
			ctx:           canceledCtx,
			body:          http.NoBody,
			wantErrorType: "context_canceled",
		},
		{
			name:          "context deadline exceeded",
			ctx:           deadlineCtx,
			body:          http.NoBody,
			wantErrorType: "context_deadline_exceeded",
		},
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody {
			_, _ = io.ReadAll(r.Body)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
			reader := sdkmetric.NewManualReader()
			meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

			h := NewHandler(
				handler,
				"test_handler",
				WithTracerProvider(tracerProvider),
				WithMeterProvider(meterProvider),
			)

			var w http.ResponseWriter = httptest.NewRecorder()
			if tt.writeErr != nil {
				w = errWriter{ResponseWriter: w, err: tt.writeErr}
			}
			req := httptest.NewRequestWithContext(tt.ctx, http.MethodPost, "/", tt.body)
			h.ServeHTTP(w, req)

			require.Len(t, sr.Ended(), 1)
			span := sr.Ended()[0]
			assert.Equal(t, codes.Error, span.Status().Code)

			var got string
			var found bool
			for _, attr := range span.Attributes() {
				if attr.Key == otelsemconv.ErrorTypeKey {
					got = attr.Value.AsString()
					found = true
					break
				}
			}
			require.True(t, found, "expected error.type on the span")
			assert.Equal(t, tt.wantErrorType, got)

			rm := metricdata.ResourceMetrics{}
			require.NoError(t, reader.Collect(t.Context(), &rm))
			require.Len(t, rm.ScopeMetrics, 1)
			require.Len(t, rm.ScopeMetrics[0].Metrics, 3)
			for _, metric := range rm.ScopeMetrics[0].Metrics {
				var attrs attribute.Set
				switch data := metric.Data.(type) {
				case metricdata.Histogram[int64]:
					require.Len(t, data.DataPoints, 1)
					attrs = data.DataPoints[0].Attributes
				case metricdata.Histogram[float64]:
					require.Len(t, data.DataPoints, 1)
					attrs = data.DataPoints[0].Attributes
				default:
					t.Fatalf("unexpected metric data type %T", data)
				}
				value, ok := attrs.Value(otelsemconv.ErrorTypeKey)
				require.True(t, ok, metric.Name+" should include error.type")
				assert.Equal(t, tt.wantErrorType, value.AsString(), metric.Name)
			}
		})
	}
}

type infiniteReader struct{}

func (infiniteReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

func TestServeHTTPCopyDisconnectPrefersWriteError(t *testing.T) {
	enableBodySizeMetrics(t)
	sr := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

	h := NewHandler(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.Copy(w, infiniteReader{})
		}),
		"test_handler",
		WithTracerProvider(provider),
	)

	srv := httptest.NewUnstartedServer(h)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.Start()
	t.Cleanup(srv.Close)

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	req := "GET / HTTP/1.1\r\nHost: foo\r\n\r\n"
	_, err = io.WriteString(conn, req)
	require.NoError(t, err)

	buf := make([]byte, 16)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = conn.Read(buf)
	require.NoError(t, err)
	if tc, ok := conn.(*net.TCPConn); ok {
		require.NoError(t, tc.SetLinger(0))
	}
	require.NoError(t, conn.Close())

	require.Eventually(t, func() bool {
		return len(sr.Ended()) == 1
	}, 5*time.Second, 10*time.Millisecond)

	span := sr.Ended()[0]
	assert.Equal(t, codes.Error, span.Status().Code)

	var errorType string
	var found bool
	for _, attr := range span.Attributes() {
		if attr.Key == otelsemconv.ErrorTypeKey {
			errorType = attr.Value.AsString()
			found = true
			break
		}
	}
	require.True(t, found, "expected error.type on the span")
	assert.Equal(t, "net.OpError", errorType)
}

func TestServeHTTPDownstreamCanceledContextNoErrorType(t *testing.T) {
	enableBodySizeMetrics(t)
	sr := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	h := NewHandler(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithCancel(r.Context())
			cancel()
			*r = *r.WithContext(ctx)
			w.WriteHeader(http.StatusOK)
		}),
		"test_handler",
		WithTracerProvider(provider),
		WithMeterProvider(meterProvider),
	)

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))

	require.Len(t, sr.Ended(), 1)
	span := sr.Ended()[0]
	assert.Equal(t, codes.Unset, span.Status().Code)
	for _, attr := range span.Attributes() {
		assert.NotEqual(t, otelsemconv.ErrorTypeKey, attr.Key)
	}

	rm := metricdata.ResourceMetrics{}
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 3)
	for _, metric := range rm.ScopeMetrics[0].Metrics {
		var attrs attribute.Set
		switch data := metric.Data.(type) {
		case metricdata.Histogram[int64]:
			require.Len(t, data.DataPoints, 1)
			attrs = data.DataPoints[0].Attributes
		case metricdata.Histogram[float64]:
			require.Len(t, data.DataPoints, 1)
			attrs = data.DataPoints[0].Attributes
		default:
			t.Fatalf("unexpected metric data type %T", data)
		}
		_, ok := attrs.Value(otelsemconv.ErrorTypeKey)
		assert.False(t, ok, metric.Name+" should not include error.type")
	}
}

func TestServerCause(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	ctxErr := canceledCtx.Err()

	writeErr := errors.New("write failed")
	readErr := errors.New("read failed")
	wrappedEOF := fmt.Errorf("read failed: %w", io.EOF)
	joinedEOF := errors.Join(io.EOF, readErr)

	assert.Equal(t, writeErr, serverCause(writeErr, readErr, ctxErr))
	assert.Equal(t, writeErr, serverCause(writeErr, nil, nil))
	assert.Equal(t, readErr, serverCause(nil, readErr, ctxErr))
	assert.Equal(t, ctxErr, serverCause(nil, nil, ctxErr))
	assert.Equal(t, ctxErr, serverCause(nil, io.EOF, ctxErr), "EOF is the success path and must be ignored")
	assert.Equal(t, wrappedEOF, serverCause(nil, wrappedEOF, ctxErr), "wrapped EOF is a read failure")
	assert.Equal(t, joinedEOF, serverCause(nil, joinedEOF, ctxErr), "joined EOF must not hide a read failure")
	assert.NoError(t, serverCause(nil, io.EOF, nil))
	assert.NoError(t, serverCause(nil, nil, nil))
}
