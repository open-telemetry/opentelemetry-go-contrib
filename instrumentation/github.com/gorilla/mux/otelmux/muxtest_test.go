// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelmux_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"

	"go.opentelemetry.io/contrib/instrumentation/github.com/gorilla/mux/otelmux"
)

func TestDefaultTrace(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	router := mux.NewRouter()
	router.Use(otelmux.Middleware("foobar", otelmux.WithTracerProvider(provider)))

	router.HandleFunc("/user/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/user/123", http.NoBody)
	w := httptest.NewRecorder()

	router.ServeHTTP(w, r)

	assert.Equal(t, http.StatusOK, w.Code, "unexpected status code")

	spans := sr.Ended()

	require.Len(t, sr.Ended(), 1)
	span := spans[0]
	attr := span.Attributes()
	assert.True(t, ensurePrefix(http.MethodGet, spans[0].Name()))
	assert.Equal(t, "GET /user/{id}", span.Name())
	assert.Equal(t, trace.SpanKindServer, span.SpanKind())
	assert.Contains(t, attr, attribute.Int("http.response.status_code", http.StatusOK))
	assert.Contains(t, attr, attribute.String("http.request.method", "GET"))
	assert.Contains(t, attr, attribute.String("http.route", "/user/{id}"))
	assert.Equal(t, codes.Unset, span.Status().Code)
	assert.Empty(t, span.Status().Description)
}

func TestCustomSpanNameFormatter(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()

	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))

	routeTpl := "/user/{id}"

	testdata := []struct {
		spanNameFormatter func(string, *http.Request) string
		want              string
	}{
		{nil, setDefaultName(http.MethodGet, routeTpl)},
		{
			func(string, *http.Request) string { return "custom" },
			"custom",
		},
		{
			func(name string, r *http.Request) string {
				return fmt.Sprintf("%s %s", r.Method, name)
			},
			"GET " + routeTpl,
		},
	}

	for i, d := range testdata {
		t.Run(fmt.Sprintf("%d_%s", i, d.want), func(t *testing.T) {
			router := mux.NewRouter()
			router.Use(otelmux.Middleware(
				"foobar",
				otelmux.WithTracerProvider(tp),
				otelmux.WithSpanNameFormatter(d.spanNameFormatter),
			))
			router.HandleFunc(routeTpl, func(http.ResponseWriter, *http.Request) {})

			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/user/123", http.NoBody)
			w := httptest.NewRecorder()

			router.ServeHTTP(w, r)

			spans := exporter.GetSpans()
			require.Len(t, spans, 1)
			assert.Equal(t, d.want, spans[0].Name)

			exporter.Reset()
		})
	}
}

func ok(http.ResponseWriter, *http.Request) {}
func notfound(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "not found", http.StatusNotFound)
}

func TestSDKIntegration(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider()
	provider.RegisterSpanProcessor(sr)

	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	router := mux.NewRouter()
	router.Use(otelmux.Middleware("foobar",
		otelmux.WithTracerProvider(provider),
		otelmux.WithMeterProvider(meterProvider)))

	router.HandleFunc("/user/{id:[0-9]+}", ok)
	router.HandleFunc("/book/{title}", ok)
	router.NewRoute().HandlerFunc(ok)

	tests := []struct {
		name         string
		method       string
		path         string
		reqFunc      func(r *http.Request)
		wantSpanName string
		wantMethod   string
		wantRoute    string
	}{
		{
			name:         "user route",
			method:       http.MethodGet,
			path:         "/user/123",
			reqFunc:      nil,
			wantSpanName: "GET /user/{id:[0-9]+}",
			wantMethod:   http.MethodGet,
			wantRoute:    "/user/{id:[0-9]+}",
		},
		{
			name:         "POST book route",
			method:       http.MethodPost,
			path:         "/book/foo",
			reqFunc:      nil,
			wantSpanName: "POST /book/{title}",
			wantMethod:   http.MethodPost,
			wantRoute:    "/book/{title}",
		},
		{
			name:         "book route with custom pattern",
			method:       http.MethodGet,
			path:         "/book/bar",
			reqFunc:      func(r *http.Request) { r.Pattern = "/book/{custom}" },
			wantSpanName: "GET /book/{custom}",
			wantMethod:   http.MethodGet,
			wantRoute:    "/book/{custom}",
		},
		{
			name:         "lowercase HTTP Method",
			method:       "post",
			path:         "/book/foo",
			reqFunc:      nil,
			wantSpanName: "POST /book/{title}",
			wantMethod:   http.MethodPost,
			wantRoute:    "/book/{title}",
		},
		{
			name:         "Invalid HTTP Method",
			method:       "INVALID",
			path:         "/book/bar",
			reqFunc:      func(r *http.Request) { r.Pattern = "/book/{custom}" },
			wantSpanName: "HTTP /book/{custom}",
			wantMethod:   "_OTHER",
			wantRoute:    "/book/{custom}",
		},
		{
			name:         "route without path template",
			method:       http.MethodGet,
			path:         "/missing",
			reqFunc:      nil,
			wantSpanName: "GET",
			wantMethod:   http.MethodGet,
			wantRoute:    "",
		},
		{
			name:         "route without path template and invalid HTTP method",
			method:       "INVALID",
			path:         "/missing",
			reqFunc:      nil,
			wantSpanName: "HTTP",
			wantMethod:   "_OTHER",
			wantRoute:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer sr.Reset()

			r := httptest.NewRequestWithContext(t.Context(), tt.method, tt.path, http.NoBody)
			if tt.reqFunc != nil {
				tt.reqFunc(r)
			}

			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			spans := sr.Ended()

			require.Len(t, spans, 1)
			wantAttrs := []attribute.KeyValue{
				attribute.String("server.address", "foobar"),
				attribute.Int("http.response.status_code", http.StatusOK),
				attribute.String("http.request.method", tt.wantMethod),
			}
			if tt.wantRoute != "" {
				wantAttrs = append(wantAttrs, attribute.String("http.route", tt.wantRoute))
			}
			assertSpan(
				t, sr.Ended()[0],
				tt.wantSpanName,
				trace.SpanKindServer,
				wantAttrs...,
			)
			if tt.wantRoute == "" {
				for _, a := range sr.Ended()[0].Attributes() {
					assert.NotEqual(t, attribute.Key("http.route"), a.Key)
				}
			}
		})
	}
}

func TestNotFoundIsNotError(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider()
	provider.RegisterSpanProcessor(sr)

	router := mux.NewRouter()
	router.Use(otelmux.Middleware("foobar", otelmux.WithTracerProvider(provider)))
	router.HandleFunc("/does/not/exist", notfound)

	r0 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/does/not/exist", http.NoBody)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r0)

	require.Len(t, sr.Ended(), 1)
	assertSpan(
		t, sr.Ended()[0],
		"GET /does/not/exist",
		trace.SpanKindServer,
		attribute.String("server.address", "foobar"),
		attribute.Int("http.response.status_code", http.StatusNotFound),
		attribute.String("http.request.method", "GET"),
		attribute.String("http.route", "/does/not/exist"),
	)
	assert.Equal(t, codes.Unset, sr.Ended()[0].Status().Code)
}

func assertSpan(t *testing.T, span sdktrace.ReadOnlySpan, name string, kind trace.SpanKind, attrs ...attribute.KeyValue) {
	t.Helper()

	assert.Equal(t, name, span.Name())
	assert.Equal(t, kind, span.SpanKind())

	got := make(map[attribute.Key]attribute.Value, len(span.Attributes()))
	for _, a := range span.Attributes() {
		got[a.Key] = a.Value
	}
	for _, want := range attrs {
		if !assert.Contains(t, got, want.Key) {
			continue
		}
		assert.Equal(t, want.Value, got[want.Key])
	}
}

func TestWithPublicEndpoint(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider()
	provider.RegisterSpanProcessor(sr)

	remoteSpan := trace.SpanContextConfig{
		TraceID: trace.TraceID{0x01},
		SpanID:  trace.SpanID{0x01},
		Remote:  true,
	}
	prop := propagation.TraceContext{}

	router := mux.NewRouter()
	router.Use(otelmux.Middleware(
		"foobar",
		otelmux.WithPublicEndpoint(),
		otelmux.WithPropagators(prop),
		otelmux.WithTracerProvider(provider),
	))
	router.HandleFunc("/with/public/endpoint", func(_ http.ResponseWriter, r *http.Request) {
		s := trace.SpanFromContext(r.Context())
		sc := s.SpanContext()

		// Should be with new root trace.
		assert.True(t, sc.IsValid())
		assert.False(t, sc.IsRemote())
		assert.NotEqual(t, remoteSpan.TraceID, sc.TraceID())
	})

	r0 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/with/public/endpoint", http.NoBody)
	w := httptest.NewRecorder()

	sc := trace.NewSpanContext(remoteSpan)
	ctx := trace.ContextWithSpanContext(t.Context(), sc)
	prop.Inject(ctx, propagation.HeaderCarrier(r0.Header))

	router.ServeHTTP(w, r0)
	assert.Equal(t, http.StatusOK, w.Result().StatusCode)

	// Recorded span should be linked with an incoming span context.
	assert.NoError(t, sr.ForceFlush(ctx))
	done := sr.Ended()
	require.Len(t, done, 1)
	require.Len(t, done[0].Links(), 1, "should contain link")
	require.True(t, sc.Equal(done[0].Links()[0].SpanContext), "should link incoming span context")
}

func TestWithPublicEndpointFn(t *testing.T) {
	remoteSpan := trace.SpanContextConfig{
		TraceID:    trace.TraceID{0x01},
		SpanID:     trace.SpanID{0x01},
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	}
	prop := propagation.TraceContext{}

	testdata := []struct {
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
	}

	for _, tt := range testdata {
		t.Run(tt.name, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider()
			provider.RegisterSpanProcessor(sr)

			router := mux.NewRouter()
			router.Use(otelmux.Middleware(
				"foobar",
				otelmux.WithPublicEndpointFn(tt.fn),
				otelmux.WithPropagators(prop),
				otelmux.WithTracerProvider(provider),
			))
			router.HandleFunc("/with/public/endpointfn", func(_ http.ResponseWriter, r *http.Request) {
				s := trace.SpanFromContext(r.Context())
				tt.handlerAssert(t, s.SpanContext())
			})

			r0 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/with/public/endpointfn", http.NoBody)
			w := httptest.NewRecorder()

			sc := trace.NewSpanContext(remoteSpan)
			ctx := trace.ContextWithSpanContext(t.Context(), sc)
			prop.Inject(ctx, propagation.HeaderCarrier(r0.Header))

			router.ServeHTTP(w, r0)
			assert.Equal(t, http.StatusOK, w.Result().StatusCode)

			// Recorded span should be linked with an incoming span context.
			assert.NoError(t, sr.ForceFlush(ctx))
			spans := sr.Ended()
			tt.spansAssert(t, sc, spans)
		})
	}
}

func TestDefaultMetricAttributes(t *testing.T) {
	testCases := []struct {
		name           string
		method         string
		url            string
		wantAttributes []attribute.KeyValue
		wantNoRoute    bool
	}{
		{
			name:   "matched route",
			method: http.MethodGet,
			url:    "http://localhost/user/123",
			wantAttributes: []attribute.KeyValue{
				attribute.String("http.route", "/user/{id:[0-9]+}"),
				attribute.String("http.request.method", "GET"),
				attribute.String("server.address", "foobar"),
			},
		},
		{
			name:   "route without path template and custom method",
			method: "CUSTOM_METHOD",
			url:    "http://localhost/missing",
			wantAttributes: []attribute.KeyValue{
				attribute.String("http.request.method", "_OTHER"),
				attribute.String("server.address", "foobar"),
			},
			wantNoRoute: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

			router := mux.NewRouter()
			router.Use(otelmux.Middleware(
				"foobar",
				otelmux.WithMeterProvider(meterProvider),
			))

			router.HandleFunc("/user/{id:[0-9]+}", ok)
			router.NewRoute().HandlerFunc(ok)
			r, err := http.NewRequestWithContext(t.Context(), tc.method, tc.url, http.NoBody)
			require.NoError(t, err)
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, r)

			rm := metricdata.ResourceMetrics{}
			err = reader.Collect(t.Context(), &rm)
			require.NoError(t, err)
			require.Len(t, rm.ScopeMetrics, 1)
			assert.Len(t, rm.ScopeMetrics[0].Metrics, 3)

			for _, m := range rm.ScopeMetrics[0].Metrics {
				var attrs attribute.Set
				switch d := m.Data.(type) {
				case metricdata.Histogram[int64]:
					require.Len(t, d.DataPoints, 1)
					attrs = d.DataPoints[0].Attributes
				case metricdata.Histogram[float64]:
					require.Len(t, d.DataPoints, 1)
					attrs = d.DataPoints[0].Attributes
				default:
					// Intentional failure to keep the test updated with changes in metrics
					t.Fatalf("Unexpected metric type")
				}
				containsAttributes(t, attrs, tc.wantAttributes)
				if tc.wantNoRoute {
					_, ok := attrs.Value("http.route")
					assert.False(t, ok, "http.route should not be set when route template is empty")
				}
			}
		})
	}
}

func TestRouteNotFoundMetricAttributesUseNormalizedMethod(t *testing.T) {
	tests := []struct {
		name       string
		methods    []string
		wantMethod string
		wantSpan   string
	}{
		{
			name:       "standard",
			methods:    []string{http.MethodGet},
			wantMethod: http.MethodGet,
			wantSpan:   "GET",
		},
		{
			name:       "lowercase",
			methods:    []string{"get"},
			wantMethod: http.MethodGet,
			wantSpan:   "GET",
		},
		{
			name: "non-standard",
			methods: func() []string {
				m := make([]string, 10)
				for i := range m {
					m[i] = fmt.Sprintf("CUSTOM%d", i)
				}
				return m
			}(),
			wantMethod: "_OTHER",
			wantSpan:   "HTTP",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
			reader := sdkmetric.NewManualReader()
			meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

			router := mux.NewRouter()
			router.Use(otelmux.Middleware(
				"foobar",
				otelmux.WithTracerProvider(tracerProvider),
				otelmux.WithMeterProvider(meterProvider),
			))
			// A route without a path template has no http.route.
			router.Host("localhost").HandlerFunc(ok)

			for _, method := range tt.methods {
				r, err := http.NewRequestWithContext(t.Context(), method, "http://localhost/", http.NoBody)
				require.NoError(t, err)
				router.ServeHTTP(httptest.NewRecorder(), r)
			}

			spans := sr.Ended()
			require.Len(t, spans, len(tt.methods))
			for _, s := range spans {
				assert.Equal(t, tt.wantSpan, s.Name())
				for _, a := range s.Attributes() {
					assert.NotEqual(t, attribute.Key("http.route"), a.Key)
				}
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
				d, ok := m.Data.(metricdata.Histogram[float64])
				require.True(t, ok)
				require.Len(t, d.DataPoints, 1)
				containsAttributes(t, d.DataPoints[0].Attributes, []attribute.KeyValue{
					attribute.String("http.request.method", tt.wantMethod),
				})
				_, hasRoute := d.DataPoints[0].Attributes.Value("http.route")
				assert.False(t, hasRoute, "http.route should not be set when route template is empty")
			}
			assert.True(t, found, "http.server.request.duration not recorded")
		})
	}
}

func TestHandlerWithMetricAttributesFn(t *testing.T) {
	const (
		serverRequestSize  = "http.server.request.body.size"
		serverResponseSize = "http.server.response.body.size"
		serverDuration     = "http.server.request.duration"
	)
	testCases := []struct {
		name                    string
		fn                      func(r *http.Request) []attribute.KeyValue
		wantAdditionalAttribute []attribute.KeyValue
	}{
		{
			name:                    "With a nil function",
			fn:                      nil,
			wantAdditionalAttribute: []attribute.KeyValue{},
		},
		{
			name: "With a function that returns an additional attribute",
			fn: func(*http.Request) []attribute.KeyValue {
				return []attribute.KeyValue{
					attribute.String("fooKey", "fooValue"),
					attribute.String("barKey", "barValue"),
				}
			},
			wantAdditionalAttribute: []attribute.KeyValue{
				attribute.String("fooKey", "fooValue"),
				attribute.String("barKey", "barValue"),
			},
		},
	}

	for _, tc := range testCases {
		reader := sdkmetric.NewManualReader()
		meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

		router := mux.NewRouter()
		router.Use(otelmux.Middleware(
			"foobar",
			otelmux.WithMeterProvider(meterProvider),
			otelmux.WithMetricAttributesFn(tc.fn),
		))

		router.HandleFunc("/user/{id:[0-9]+}", ok)
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/user/123", http.NoBody)
		require.NoError(t, err)
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, r)

		rm := metricdata.ResourceMetrics{}
		err = reader.Collect(t.Context(), &rm)
		require.NoError(t, err)
		require.Len(t, rm.ScopeMetrics, 1)
		assert.Len(t, rm.ScopeMetrics[0].Metrics, 3)

		// Verify that the additional attribute is present in the metrics.
		for _, m := range rm.ScopeMetrics[0].Metrics {
			switch m.Name {
			case serverRequestSize, serverResponseSize:
				d, ok := m.Data.(metricdata.Histogram[int64])
				assert.True(t, ok)
				assert.Len(t, d.DataPoints, 1)
				containsAttributes(t, d.DataPoints[0].Attributes, testCases[0].wantAdditionalAttribute)
			case serverDuration:
				d, ok := m.Data.(metricdata.Histogram[float64])
				assert.True(t, ok)
				assert.Len(t, d.DataPoints, 1)
				containsAttributes(t, d.DataPoints[0].Attributes, testCases[0].wantAdditionalAttribute)
			default:
				// Intentional failure to keep the test updated with changes in metrics
				t.Errorf("Unexpected metric name")
			}
		}
	}
}

func containsAttributes(t *testing.T, attrSet attribute.Set, expected []attribute.KeyValue) {
	for _, att := range expected {
		actualValue, ok := attrSet.Value(att.Key)
		assert.True(t, ok)
		assert.Equal(t, att.Value.AsString(), actualValue.AsString())
	}
}

func setDefaultName(method, path string) string {
	return method + " " + path
}

func ensurePrefix(prefix, s string) bool {
	return strings.HasPrefix(s, prefix)
}

// testError has a distinct ErrorType() to tell which cause was selected.
type testError string

func (e testError) Error() string     { return string(e) }
func (e testError) ErrorType() string { return string(e) }

// failingWriter is a ResponseWriter whose non-empty body writes fail.
type failingWriter struct {
	*httptest.ResponseRecorder
	err error
}

func (w failingWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return 0, w.err
}

// failingBody is a request body whose reads fail.
type failingBody struct{ err error }

func (b failingBody) Read([]byte) (int, error) { return 0, b.err }
func (failingBody) Close() error               { return nil }

func errorType(err error) string {
	return semconv.ErrorType(err).Value.AsString()
}

// newTestHandler serves h at /user/{id} behind the middleware and returns the
// recorded telemetry.
func newTestHandler(
	h http.HandlerFunc,
	opts ...otelmux.Option,
) (http.Handler, *tracetest.SpanRecorder, sdkmetric.Reader) {
	sr := tracetest.NewSpanRecorder()
	reader := sdkmetric.NewManualReader()
	router := mux.NewRouter()
	router.Use(otelmux.Middleware("foobar", append([]otelmux.Option{
		otelmux.WithTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))),
		otelmux.WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))),
	}, opts...)...))
	router.HandleFunc("/user/{id}", h)
	return router, sr, reader
}

// TestClientDisconnect verifies that a client disconnect is recorded as the
// cause, not the 500 the handler writes afterwards.
func TestClientDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	router, sr, reader := newTestHandler(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
		w.WriteHeader(http.StatusInternalServerError)
	})
	srv := httptest.NewServer(router)
	defer srv.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/user/123", http.NoBody)
	require.NoError(t, err)
	resp, err := srv.Client().Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, context.Canceled)
	// Close waits for the handler, so the span has ended.
	srv.Close()

	require.Len(t, sr.Ended(), 1)
	span := sr.Ended()[0]
	assert.Equal(t, codes.Error, span.Status().Code)
	assert.Equal(t, context.Canceled.Error(), span.Status().Description)
	assert.Contains(t, span.Attributes(), attribute.Int("http.response.status_code", http.StatusInternalServerError))
	assertErrorType(t, attribute.NewSet(span.Attributes()...), errorType(context.Canceled))
	assertMetricErrorType(t, reader, errorType(context.Canceled))
}

// TestErrorType verifies that a detected cause wins over the status code, in
// priority order: write error, read error, context error.
func TestErrorType(t *testing.T) {
	errWrite := testError("write_error")
	errRead := testError("read_error")
	wrappedEOF := fmt.Errorf("upload failed: %w", io.EOF)

	testCases := []struct {
		name          string
		status        int
		writeErr      error
		bodyErr       error
		body          io.Reader
		cancelCtx     bool
		wantErrorType string
	}{
		{name: "200", status: http.StatusOK},
		{name: "400", status: http.StatusBadRequest},
		{name: "500", status: http.StatusInternalServerError, wantErrorType: "500"},
		// Codes >= 600 are invalid and marked as errors by Status.
		{name: "600", status: 600, wantErrorType: "600"},
		{name: "write error", status: http.StatusOK, writeErr: errWrite, wantErrorType: "write_error"},
		{name: "read error", status: http.StatusOK, bodyErr: errRead, wantErrorType: "read_error"},
		{name: "wrapped EOF is read error", status: http.StatusOK, bodyErr: wrappedEOF, wantErrorType: errorType(wrappedEOF)},
		// A fully read body leaves io.EOF as the last read error.
		{name: "body fully read", status: http.StatusOK, body: strings.NewReader("hello")},
		{name: "context canceled", status: http.StatusOK, cancelCtx: true, wantErrorType: errorType(context.Canceled)},
		{name: "cause wins over 5xx", status: http.StatusInternalServerError, writeErr: errWrite, wantErrorType: "write_error"},
		{name: "write over read", status: http.StatusOK, writeErr: errWrite, bodyErr: errRead, wantErrorType: "write_error"},
		{name: "write over context", status: http.StatusOK, writeErr: errWrite, cancelCtx: true, wantErrorType: "write_error"},
		{name: "read over context", status: http.StatusOK, bodyErr: errRead, cancelCtx: true, wantErrorType: "read_error"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			router, sr, reader := newTestHandler(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte("payload"))
				// Succeeds after a failed write; must not clear that error.
				_, _ = w.Write(nil)
			})

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancelCtx {
				cancel()
			}
			var body io.Reader = http.NoBody
			switch {
			case tc.bodyErr != nil:
				body = failingBody{err: tc.bodyErr}
			case tc.body != nil:
				body = tc.body
			}
			var w http.ResponseWriter = httptest.NewRecorder()
			if tc.writeErr != nil {
				w = failingWriter{ResponseRecorder: httptest.NewRecorder(), err: tc.writeErr}
			}

			router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/user/123", body))

			require.Len(t, sr.Ended(), 1)
			span := sr.Ended()[0]
			wantSpanStatus := codes.Unset
			if tc.wantErrorType != "" {
				wantSpanStatus = codes.Error
			}
			assert.Equal(t, wantSpanStatus, span.Status().Code)
			assert.Contains(t, span.Attributes(), attribute.Int("http.response.status_code", tc.status))
			assertErrorType(t, attribute.NewSet(span.Attributes()...), tc.wantErrorType)
			assertMetricErrorType(t, reader, tc.wantErrorType)
		})
	}
}

// TestDownstreamContextCancelIsNotError verifies that a request context
// replaced and canceled by the handler is not recorded as an error.
func TestDownstreamContextCancelIsNotError(t *testing.T) {
	router, sr, reader := newTestHandler(func(_ http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		*r = *r.WithContext(ctx)
		cancel()
	})

	router.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/user/123", http.NoBody))

	require.Len(t, sr.Ended(), 1)
	assert.Equal(t, codes.Unset, sr.Ended()[0].Status().Code)
	assertErrorType(t, attribute.NewSet(sr.Ended()[0].Attributes()...), "")
	assertMetricErrorType(t, reader, "")
}

// TestMetricAttributesFnErrorTypeTakesPrecedence verifies that error.type from
// WithMetricAttributesFn overrides the detected one on metrics.
func TestMetricAttributesFnErrorTypeTakesPrecedence(t *testing.T) {
	router, sr, reader := newTestHandler(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}, otelmux.WithMetricAttributesFn(func(*http.Request) []attribute.KeyValue {
		return []attribute.KeyValue{semconv.ErrorTypeKey.String("custom")}
	}))

	router.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/user/123", http.NoBody))

	require.Len(t, sr.Ended(), 1)
	assert.Contains(t, sr.Ended()[0].Attributes(), semconv.ErrorTypeKey.String("500"), "span keeps the detected error.type")
	assertMetricErrorType(t, reader, "custom")
}

// readFromFailingWriter is a ResponseWriter whose ReadFrom fails while Write
// succeeds, so only ReadFrom can produce the error.
type readFromFailingWriter struct {
	*httptest.ResponseRecorder
	err error
}

func (w readFromFailingWriter) ReadFrom(io.Reader) (int64, error) { return 0, w.err }

// TestReadFromWriteError verifies that an io.ReaderFrom write error is
// recorded like a Write error.
func TestReadFromWriteError(t *testing.T) {
	errReadFrom := testError("read_from_error")
	router, sr, reader := newTestHandler(func(w http.ResponseWriter, _ *http.Request) {
		// Writing the header first skips the prefix the wrapper copies through
		// Write. Hiding strings.Reader's WriteTo makes io.Copy use ReadFrom.
		w.WriteHeader(http.StatusOK)
		_, err := io.Copy(w, struct{ io.Reader }{strings.NewReader("payload")})
		assert.ErrorIs(t, err, errReadFrom)
	})

	router.ServeHTTP(readFromFailingWriter{ResponseRecorder: httptest.NewRecorder(), err: errReadFrom},
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/user/123", http.NoBody))

	require.Len(t, sr.Ended(), 1)
	assert.Equal(t, codes.Error, sr.Ended()[0].Status().Code)
	assertErrorType(t, attribute.NewSet(sr.Ended()[0].Attributes()...), "read_from_error")
	assertMetricErrorType(t, reader, "read_from_error")
}

// assertErrorType asserts error.type is want, or absent when want is empty.
func assertErrorType(t *testing.T, attrs attribute.Set, want string) {
	t.Helper()

	got, ok := attrs.Value(semconv.ErrorTypeKey)
	assert.Equal(t, want != "", ok, "error.type presence")
	assert.Equal(t, want, got.AsString(), "error.type")
}

func assertMetricErrorType(t *testing.T, reader sdkmetric.Reader, want string) {
	t.Helper()

	rm := metricdata.ResourceMetrics{}
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 3)

	for _, m := range rm.ScopeMetrics[0].Metrics {
		switch d := m.Data.(type) {
		case metricdata.Histogram[int64]:
			require.Len(t, d.DataPoints, 1, m.Name)
			assertErrorType(t, d.DataPoints[0].Attributes, want)
		case metricdata.Histogram[float64]:
			require.Len(t, d.DataPoints, 1, m.Name)
			assertErrorType(t, d.DataPoints[0].Attributes, want)
		default:
			t.Fatalf("unexpected metric type for %s", m.Name)
		}
	}
}

func BenchmarkMiddleware(b *testing.B) {
	tp := sdktrace.NewTracerProvider()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewManualReader()))

	r, err := http.NewRequestWithContext(b.Context(), http.MethodGet, "/user/123", http.NoBody)
	require.NoError(b, err)

	for _, bb := range []struct {
		name   string
		status int
	}{
		{name: "ok", status: http.StatusOK},
		{name: "internal server error", status: http.StatusInternalServerError},
	} {
		b.Run(bb.name, func(b *testing.B) {
			router := mux.NewRouter()
			router.Use(otelmux.Middleware("foobar",
				otelmux.WithTracerProvider(tp),
				otelmux.WithMeterProvider(mp),
			))
			router.HandleFunc("/user/{id}", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(bb.status)
				_, _ = w.Write([]byte("Hello World"))
			})
			rr := httptest.NewRecorder()

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				rr.Body.Reset()
				router.ServeHTTP(rr, r)
			}
		})
	}
}

type readerFromResponseRecorder struct{ *httptest.ResponseRecorder }

func (w readerFromResponseRecorder) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(w.ResponseRecorder, r)
}

func TestResponseBodySizeReadFrom(t *testing.T) {
	const body = "test"

	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	router := mux.NewRouter()
	router.Use(otelmux.Middleware("foobar", otelmux.WithMeterProvider(meterProvider)))
	router.HandleFunc("/user/{id}", func(w http.ResponseWriter, _ *http.Request) {
		rf, ok := w.(io.ReaderFrom)
		assert.True(t, ok)
		_, err := rf.ReadFrom(strings.NewReader(body))
		assert.NoError(t, err)
	})

	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/user/123", http.NoBody)
	require.NoError(t, err)
	router.ServeHTTP(readerFromResponseRecorder{httptest.NewRecorder()}, r)

	rm := metricdata.ResourceMetrics{}
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if m.Name != "http.server.response.body.size" {
			continue
		}
		d, ok := m.Data.(metricdata.Histogram[int64])
		require.True(t, ok)
		require.Len(t, d.DataPoints, 1)
		assert.Equal(t, int64(len(body)), d.DataPoints[0].Sum)
		return
	}
	t.Fatal("http.server.response.body.size metric not recorded")
}

type recordingSampler struct {
	attrs [][]attribute.KeyValue
}

func (s *recordingSampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	s.attrs = append(s.attrs, slices.Clone(p.Attributes))
	return sdktrace.AlwaysSample().ShouldSample(p)
}

func (*recordingSampler) Description() string {
	return "recordingSampler"
}

func assertSamplerHTTPRoute(t *testing.T, sampler *recordingSampler, wantRoute string) {
	t.Helper()

	require.Len(t, sampler.attrs, 1)
	var routes []string
	for _, a := range sampler.attrs[0] {
		if a.Key == "http.route" {
			routes = append(routes, a.Value.AsString())
		}
	}
	if wantRoute == "" {
		assert.Empty(t, routes, "sampler should receive zero http.route attributes")
	} else {
		assert.Equal(t, []string{wantRoute}, routes, "sampler should receive http.route exactly once with normalized value")
	}
}

func assertServerSpan(t *testing.T, span sdktrace.ReadOnlySpan, wantName, wantMethod, wantRoute string) {
	t.Helper()

	assert.Equal(t, wantName, span.Name())
	assert.Equal(t, trace.SpanKindServer, span.SpanKind())

	attrs := attribute.NewSet(span.Attributes()...)
	gotMethod, hasMethod := attrs.Value("http.request.method")
	assert.True(t, hasMethod, "span missing http.request.method")
	assert.Equal(t, wantMethod, gotMethod.AsString(), "span http.request.method")

	gotRoute, hasRoute := attrs.Value("http.route")
	if wantRoute == "" {
		assert.False(t, hasRoute, "span should omit http.route")
	} else {
		assert.True(t, hasRoute, "span missing http.route")
		assert.Equal(t, wantRoute, gotRoute.AsString(), "span http.route")
	}
}

func assertMetricRoute(t *testing.T, reader sdkmetric.Reader, wantMethod, wantRoute string) {
	t.Helper()

	rm := metricdata.ResourceMetrics{}
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)

	var foundDuration bool
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if m.Name == "http.server.request.duration" {
			foundDuration = true
		}

		var attrs attribute.Set
		switch d := m.Data.(type) {
		case metricdata.Histogram[int64]:
			require.Len(t, d.DataPoints, 1, m.Name)
			attrs = d.DataPoints[0].Attributes
		case metricdata.Histogram[float64]:
			require.Len(t, d.DataPoints, 1, m.Name)
			attrs = d.DataPoints[0].Attributes
		default:
			t.Fatalf("unexpected metric type for %s", m.Name)
		}

		gotMethod, hasMethod := attrs.Value("http.request.method")
		assert.True(t, hasMethod, "metric %s missing http.request.method", m.Name)
		assert.Equal(t, wantMethod, gotMethod.AsString(), "metric %s http.request.method", m.Name)

		gotRoute, hasRoute := attrs.Value("http.route")
		if wantRoute == "" {
			assert.False(t, hasRoute, "metric %s should omit http.route", m.Name)
		} else {
			assert.True(t, hasRoute, "metric %s missing http.route", m.Name)
			assert.Equal(t, wantRoute, gotRoute.AsString(), "metric %s http.route", m.Name)
		}
	}
	assert.True(t, foundDuration, "http.server.request.duration not recorded")
}

func TestRoutePatternNormalization(t *testing.T) {
	tests := []struct {
		name             string
		method           string
		path             string
		pattern          string
		directMiddleware bool
		wantSpanName     string
		wantMethod       string
		wantRoute        string
	}{
		{
			name:         "empty pattern falls back to mux route",
			method:       http.MethodGet,
			path:         "/book/foo",
			pattern:      "",
			wantSpanName: "GET /book/{title}",
			wantMethod:   http.MethodGet,
			wantRoute:    "/book/{title}",
		},
		{
			name:         "empty pattern on template-less mux route omits route",
			method:       http.MethodGet,
			path:         "/missing",
			pattern:      "",
			wantSpanName: "GET",
			wantMethod:   http.MethodGet,
			wantRoute:    "",
		},
		{
			name:         "plain path pattern overrides mux route",
			method:       http.MethodGet,
			path:         "/book/foo",
			pattern:      "/book/{custom}",
			wantSpanName: "GET /book/{custom}",
			wantMethod:   http.MethodGet,
			wantRoute:    "/book/{custom}",
		},
		{
			name:         "method-prefixed pattern",
			method:       http.MethodGet,
			path:         "/book/foo",
			pattern:      "GET /book/{custom}",
			wantSpanName: "GET /book/{custom}",
			wantMethod:   http.MethodGet,
			wantRoute:    "/book/{custom}",
		},
		{
			name:         "host-prefixed pattern",
			method:       http.MethodGet,
			path:         "/book/foo",
			pattern:      "example.com/book/{custom}",
			wantSpanName: "GET /book/{custom}",
			wantMethod:   http.MethodGet,
			wantRoute:    "/book/{custom}",
		},
		{
			name:         "method-and-host-prefixed pattern",
			method:       http.MethodGet,
			path:         "/book/foo",
			pattern:      "GET example.com/book/{custom}",
			wantSpanName: "GET /book/{custom}",
			wantMethod:   http.MethodGet,
			wantRoute:    "/book/{custom}",
		},
		{
			name:         "root pattern with method prefix",
			method:       http.MethodGet,
			path:         "/book/foo",
			pattern:      "GET /",
			wantSpanName: "GET /",
			wantMethod:   http.MethodGet,
			wantRoute:    "/",
		},
		{
			name:         "root pattern with host prefix",
			method:       http.MethodGet,
			path:         "/book/foo",
			pattern:      "example.com/",
			wantSpanName: "GET /",
			wantMethod:   http.MethodGet,
			wantRoute:    "/",
		},
		{
			name:         "exact-match pattern with method prefix",
			method:       http.MethodGet,
			path:         "/book/foo",
			pattern:      "GET /book/{custom}/{$}",
			wantSpanName: "GET /book/{custom}/{$}",
			wantMethod:   http.MethodGet,
			wantRoute:    "/book/{custom}/{$}",
		},
		{
			name:         "non-standard method with method-and-host-prefixed pattern",
			method:       "INVALID",
			path:         "/book/foo",
			pattern:      "INVALID example.com/book/{custom}",
			wantSpanName: "HTTP /book/{custom}",
			wantMethod:   "_OTHER",
			wantRoute:    "/book/{custom}",
		},
		{
			name:         "lowercase standard method with method-prefixed pattern",
			method:       "post",
			path:         "/book/foo",
			pattern:      "POST /book/{custom}",
			wantSpanName: "POST /book/{custom}",
			wantMethod:   http.MethodPost,
			wantRoute:    "/book/{custom}",
		},
		{
			name:         "invalid slash-less pattern falls back to matched mux route",
			method:       http.MethodGet,
			path:         "/book/foo",
			pattern:      "invalid",
			wantSpanName: "GET /book/{title}",
			wantMethod:   http.MethodGet,
			wantRoute:    "/book/{title}",
		},
		{
			name:         "invalid slash-less pattern on template-less mux route omits route",
			method:       http.MethodGet,
			path:         "/missing",
			pattern:      "invalid",
			wantSpanName: "GET",
			wantMethod:   http.MethodGet,
			wantRoute:    "",
		},
		{
			name:         "invalid slash-less pattern with non-standard method on template-less mux route",
			method:       "INVALID",
			path:         "/missing",
			pattern:      "invalid",
			wantSpanName: "HTTP",
			wantMethod:   "_OTHER",
			wantRoute:    "",
		},
		{
			name:             "invalid slash-less pattern without mux router omits route",
			method:           http.MethodGet,
			path:             "/missing",
			pattern:          "invalid",
			directMiddleware: true,
			wantSpanName:     "GET",
			wantMethod:       http.MethodGet,
			wantRoute:        "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sampler := &recordingSampler{}
			sr := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(
				sdktrace.WithSampler(sampler),
				sdktrace.WithSpanProcessor(sr),
			)
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

			mw := otelmux.Middleware(
				"foobar",
				otelmux.WithTracerProvider(tp),
				otelmux.WithMeterProvider(mp),
			)
			var handler http.Handler
			if tt.directMiddleware {
				handler = mw(http.HandlerFunc(ok))
			} else {
				router := mux.NewRouter()
				router.Use(mw)
				router.HandleFunc("/book/{title}", ok)
				router.NewRoute().HandlerFunc(ok)
				handler = router
			}

			r := httptest.NewRequestWithContext(t.Context(), tt.method, tt.path, http.NoBody)
			r.Pattern = tt.pattern
			handler.ServeHTTP(httptest.NewRecorder(), r)

			assertSamplerHTTPRoute(t, sampler, tt.wantRoute)

			spans := sr.Ended()
			require.Len(t, spans, 1)
			assertServerSpan(t, spans[0], tt.wantSpanName, tt.wantMethod, tt.wantRoute)

			assertMetricRoute(t, reader, tt.wantMethod, tt.wantRoute)
		})
	}
}

func TestSpanNameFormatterNormalizedPattern(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		pattern   string
		wantRoute string
	}{
		{
			name:      "method-and-host-prefixed pattern",
			path:      "/book/foo",
			pattern:   "GET example.com/book/{custom}",
			wantRoute: "/book/{custom}",
		},
		{
			name:      "invalid slash-less pattern falls back to matched mux route",
			path:      "/book/foo",
			pattern:   "invalid",
			wantRoute: "/book/{title}",
		},
		{
			name:      "invalid slash-less pattern on template-less mux route passes empty route",
			path:      "/missing",
			pattern:   "invalid",
			wantRoute: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

			var gotRoute string
			router := mux.NewRouter()
			router.Use(otelmux.Middleware(
				"foobar",
				otelmux.WithTracerProvider(tp),
				otelmux.WithSpanNameFormatter(func(routeName string, _ *http.Request) string {
					gotRoute = routeName
					return "custom:" + routeName
				}),
			))
			router.HandleFunc("/book/{title}", ok)
			router.NewRoute().HandlerFunc(ok)

			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.path, http.NoBody)
			r.Pattern = tt.pattern
			router.ServeHTTP(httptest.NewRecorder(), r)

			assert.Equal(t, tt.wantRoute, gotRoute)
			spans := sr.Ended()
			require.Len(t, spans, 1)
			assert.Equal(t, "custom:"+tt.wantRoute, spans[0].Name())
		})
	}
}

func TestServeMuxRoutePatternNormalization(t *testing.T) {
	tests := []struct {
		name          string
		serveMuxRoute string
		target        string
		wantSpanName  string
		wantRoute     string
	}{
		{
			name:          "method-prefixed ServeMux route",
			serveMuxRoute: "GET /book/{custom}",
			target:        "http://example.com/book/foo",
			wantSpanName:  "GET /book/{custom}",
			wantRoute:     "/book/{custom}",
		},
		{
			name:          "method-and-host-prefixed ServeMux route",
			serveMuxRoute: "GET example.com/book/{custom}",
			target:        "http://example.com/book/foo",
			wantSpanName:  "GET /book/{custom}",
			wantRoute:     "/book/{custom}",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sampler := &recordingSampler{}
			sr := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(
				sdktrace.WithSampler(sampler),
				sdktrace.WithSpanProcessor(sr),
			)
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

			router := mux.NewRouter()
			router.Use(otelmux.Middleware(
				"foobar",
				otelmux.WithTracerProvider(tp),
				otelmux.WithMeterProvider(mp),
			))
			router.HandleFunc("/book/{title}", ok)

			serveMux := http.NewServeMux()
			serveMux.Handle(tt.serveMuxRoute, router)

			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.target, http.NoBody)
			serveMux.ServeHTTP(httptest.NewRecorder(), r)

			assertSamplerHTTPRoute(t, sampler, tt.wantRoute)

			spans := sr.Ended()
			require.Len(t, spans, 1)
			assertServerSpan(t, spans[0], tt.wantSpanName, http.MethodGet, tt.wantRoute)

			assertMetricRoute(t, reader, http.MethodGet, tt.wantRoute)
		})
	}
}
