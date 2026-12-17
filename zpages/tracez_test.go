// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package zpages

import (
	"context"
	"html"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

func TestNewTracezHandler(t *testing.T) {
	sp := NewSpanProcessor()
	handler := NewTracezHandler(sp)
	require.NotNil(t, handler, "NewTracezHandler returned nil")
}

func TestTracezHandler_ServeHTTP(t *testing.T) {
	// Setup common test infrastructure
	sp := NewSpanProcessor()
	defer func() {
		require.NoError(t, sp.Shutdown(t.Context()))
	}()

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(sp),
	)
	defer func() {
		require.NoError(t, tp.Shutdown(t.Context()))
	}()

	tracer := tp.Tracer("test-tracer")
	ctx := t.Context()

	_, completedSpan := tracer.Start(ctx, "completed-span")
	completedSpan.End()

	_, errorSpan := tracer.Start(ctx, "error-span")
	errorSpan.SetStatus(codes.Error, context.DeadlineExceeded.Error())
	errorSpan.End()

	_, querySpan := tracer.Start(ctx, "query-span")
	querySpan.End()

	for range 5 {
		_, span := tracer.Start(ctx, "multi-span")
		span.End()
	}

	handler := NewTracezHandler(sp)

	tests := []struct {
		name           string
		url            string
		wantStatus     int
		wantContains   []string
		wantNotContain []string
	}{
		{
			name:         "basic response with no query params",
			url:          "/tracez",
			wantStatus:   http.StatusOK,
			wantContains: []string{"completed-span", "error-span", "query-span", "multi-span"},
		},
		{
			name:         "query for existing span",
			url:          "/tracez?zspanname=query-span",
			wantStatus:   http.StatusOK,
			wantContains: []string{"query-span"},
		},
		{
			name:       "query for non-existing span",
			url:        "/tracez?zspanname=non-existing",
			wantStatus: http.StatusOK,
			// Note: The handler displays the queried span name in the response
			// (e.g., "Span Name: non-existing") even when no matching spans exist.
			// This verifies the query parameter was processed, but doesn't verify
			// that the span was actually found (which it shouldn't be).
			wantContains: []string{"non-existing"},
		},
		{
			name:         "latency spans (type=1)",
			url:          "/tracez?zspanname=completed-span&ztype=1",
			wantStatus:   http.StatusOK,
			wantContains: []string{},
		},
		{
			name:         "error spans (type=2)",
			url:          "/tracez?zspanname=error-span&ztype=2",
			wantStatus:   http.StatusOK,
			wantContains: []string{"1 Requests", context.DeadlineExceeded.Error()},
		},
		{
			name:       "with latency bucket",
			url:        "/tracez?zspanname=completed-span&ztype=1&zlatencybucket=0",
			wantStatus: http.StatusOK,
		},
		{
			name:         "all parameters",
			url:          "/tracez?zspanname=completed-span&ztype=1&zlatencybucket=2",
			wantStatus:   http.StatusOK,
			wantContains: []string{},
		},
		{
			name:       "type only",
			url:        "/tracez?ztype=1",
			wantStatus: http.StatusOK,
		},
		{
			name:       "latency bucket only",
			url:        "/tracez?zlatencybucket=3",
			wantStatus: http.StatusOK,
		},
		{
			name:       "invalid type value",
			url:        "/tracez?ztype=invalid",
			wantStatus: http.StatusOK,
		},
		{
			name:       "negative latency bucket",
			url:        "/tracez?zlatencybucket=-1",
			wantStatus: http.StatusOK,
		},
		{
			name:         "multiple spans with same name",
			url:          "/tracez?zspanname=multi-span&ztype=1",
			wantStatus:   http.StatusOK,
			wantContains: []string{"multi-span"},
		},
		{
			name:       "invalid form encoding",
			url:        "/tracez?%zzz",
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.url, http.NoBody)
			w := httptest.NewRecorder()

			handler.ServeHTTP(w, req)

			resp := w.Result()
			defer resp.Body.Close()

			assert.Equal(t, tt.wantStatus, resp.StatusCode)

			// Verify content type for successful responses
			if resp.StatusCode == http.StatusOK && tt.url == "/tracez" {
				assert.Equal(t, "text/html; charset=utf-8", resp.Header.Get("Content-Type"))
			}

			body := w.Body.String()

			// Only check body content for successful responses
			if resp.StatusCode == http.StatusOK {
				assert.NotEmpty(t, body, "expected non-empty response body")

				for _, want := range tt.wantContains {
					assert.Contains(t, body, want)
				}
				for _, notWant := range tt.wantNotContain {
					assert.NotContains(t, body, notWant)
				}
			}
		})
	}
}

func TestTracezHandler_FormatsAttributesUsingSpecString(t *testing.T) {
	// attribute.Value.Emit is deprecated in favor of attribute.Value.String,
	// which follows the OpenTelemetry AnyValue representation for non-OTLP
	// protocols. The two representations disagree for:
	//   - FLOAT64SLICE containing NaN or Inf: Emit produces invalid output
	//     (e.g. "invalid: [NaN 1.5]") while String produces a valid JSON
	//     array (e.g. ["NaN",1.5]).
	//   - FLOAT64 containing +/-Inf: Emit renders "+Inf"/"-Inf" while String
	//     renders the spec's "Infinity"/"-Infinity".
	//   - BOOLSLICE: Emit space-separates elements (Go's %v on a slice)
	//     while String comma-separates them as a JSON array.
	testCases := []struct {
		name  string
		key   string
		value attribute.Value
		want  string
	}{
		{
			name:  "float64 slice with NaN",
			key:   "nums",
			value: attribute.Float64SliceValue([]float64{math.NaN(), 1.5}),
			want:  `nums=[&#34;NaN&#34;,1.5]`,
		},
		{
			name:  "float64 slice with +Inf",
			key:   "nums",
			value: attribute.Float64SliceValue([]float64{1.5, math.Inf(1)}),
			want:  `nums=[1.5,&#34;Infinity&#34;]`,
		},
		{
			name:  "float64 +Inf",
			key:   "num",
			value: attribute.Float64Value(math.Inf(1)),
			want:  `num=Infinity`,
		},
		{
			name:  "float64 -Inf",
			key:   "num",
			value: attribute.Float64Value(math.Inf(-1)),
			want:  `num=-Infinity`,
		},
		{
			name:  "bool slice",
			key:   "flags",
			value: attribute.BoolSliceValue([]bool{true, false}),
			want:  `flags=[true,false]`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sp := NewSpanProcessor()
			defer func() {
				require.NoError(t, sp.Shutdown(t.Context()))
			}()

			tp := sdktrace.NewTracerProvider(
				sdktrace.WithSpanProcessor(sp),
			)
			defer func() {
				require.NoError(t, tp.Shutdown(t.Context()))
			}()

			tracer := tp.Tracer("test-tracer")
			ctx := t.Context()

			// Use an error span rather than a latency-bucketed one: which
			// latency bucket a near-instant span lands in is
			// timing-dependent and flaky across environments, whereas
			// error spans aren't bucketed.
			_, span := tracer.Start(ctx, "attribute-span")
			span.SetAttributes(attribute.KeyValue{Key: attribute.Key(tc.key), Value: tc.value})
			span.SetStatus(codes.Error, "boom")
			span.End()

			handler := NewTracezHandler(sp)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/tracez?zspanname=attribute-span&ztype=2", http.NoBody)
			w := httptest.NewRecorder()

			handler.ServeHTTP(w, req)

			resp := w.Result()
			defer resp.Body.Close()

			require.Equal(t, http.StatusOK, resp.StatusCode)

			body := w.Body.String()
			assert.Contains(t, body, tc.want)
			assert.NotContains(t, body, "invalid:")
		})
	}
}

func TestTracezHandler_ConcurrentSafe(t *testing.T) {
	sp := NewSpanProcessor()
	defer func() {
		require.NoError(t, sp.Shutdown(t.Context()))
	}()

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(sp),
	)
	defer func() {
		require.NoError(t, tp.Shutdown(t.Context()))
	}()

	tracer := tp.Tracer("test-tracer")
	ctx := t.Context()

	for range 10 {
		_, span := tracer.Start(ctx, "concurrent-span")
		span.End()
	}

	handler := NewTracezHandler(sp)

	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/tracez", http.NoBody)
			w := httptest.NewRecorder()

			handler.ServeHTTP(w, req)

			resp := w.Result()
			_ = resp.Body.Close()

			assert.Equal(t, http.StatusOK, resp.StatusCode)
		})
	}

	wg.Wait()
}

func TestTracezHandler_ActiveOnlySpan(t *testing.T) {
	sp := NewSpanProcessor()
	defer func() {
		require.NoError(t, sp.Shutdown(t.Context()))
	}()

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(sp),
	)
	defer func() {
		require.NoError(t, tp.Shutdown(t.Context()))
	}()

	tracer := tp.Tracer("test-tracer")
	ctx := t.Context()

	_, activeSpan := tracer.Start(ctx, "active-only-span")
	defer activeSpan.End()

	handler := NewTracezHandler(sp)

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/tracez", http.NoBody)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	resp := w.Result()
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	body := w.Body.String()

	// Verify the active span is shown with active count = 1.
	assert.Contains(t, body, `<a href="?zspanname=active-only-span&ztype=0">1</a>`)

	// Verify all 9 latency buckets are rendered as cells with 0 count.
	for i := range defaultBoundaries.numBuckets() {
		expectedCell := `<a href="?zspanname=active-only-span&ztype=1&zlatencybucket=` + strconv.Itoa(i) + `">0</a>`
		assert.Contains(t, body, expectedCell)
	}

	// Verify error cell renders with closing </a> tag.
	assert.Contains(t, body, `<a href="?zspanname=active-only-span&ztype=2&zlatencybucket=0">0</a></td>`)
}

func TestTracezHandler_CustomMountPaths(t *testing.T) {
	sp := NewSpanProcessor()
	defer func() {
		require.NoError(t, sp.Shutdown(t.Context()))
	}()

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(sp),
	)
	defer func() {
		require.NoError(t, tp.Shutdown(t.Context()))
	}()

	tracer := tp.Tracer("test-tracer")
	ctx := t.Context()

	_, activeSpan := tracer.Start(ctx, "active-span")
	defer activeSpan.End()

	t0 := time.Unix(1000, 0)
	latencyDuration := 2 * time.Second
	latencyBucket := defaultBoundaries.getBucketIndex(latencyDuration)
	_, latencySpan := tracer.Start(ctx, "latency-span", trace.WithTimestamp(t0))
	latencySpan.SetAttributes(attribute.String("mount.case", "latency"))
	latencySpan.End(trace.WithTimestamp(t0.Add(latencyDuration)))

	specialSpanName := `GET /items?a=1&b=2+3"<>`
	_, errorSpan := tracer.Start(ctx, specialSpanName)
	errorSpan.SetStatus(codes.Error, "custom mount error")
	errorSpan.End()

	handler := NewTracezHandler(sp)
	anchorHrefRe := regexp.MustCompile(`<a href="([^"]+)">`)

	tests := []struct {
		name         string
		mountPattern string
		handler      http.Handler
		requestURL   string
		wantPath     string
	}{
		{
			name:         "custom path without trailing slash",
			mountPattern: "/debug/custom",
			handler:      handler,
			requestURL:   "http://example.com/debug/custom",
			wantPath:     "/debug/custom",
		},
		{
			name:         "custom path with trailing slash",
			mountPattern: "/debug/custom/",
			handler:      handler,
			requestURL:   "http://example.com/debug/custom/",
			wantPath:     "/debug/custom/",
		},
		{
			name:         "root mount path",
			mountPattern: "/",
			handler:      handler,
			requestURL:   "http://example.com/",
			wantPath:     "/",
		},
		{
			name:         "custom path with existing query params",
			mountPattern: "/debug/custom",
			handler:      handler,
			requestURL:   "http://example.com/debug/custom?zspanname=other&ztype=1&zlatencybucket=0",
			wantPath:     "/debug/custom",
		},
		{
			name:         "custom path behind StripPrefix",
			mountPattern: "/admin/v1/custom",
			handler:      http.StripPrefix("/admin/v1", handler),
			requestURL:   "http://example.com/admin/v1/custom",
			wantPath:     "/admin/v1/custom",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.Handle(tt.mountPattern, tt.handler)

			req := httptest.NewRequestWithContext(ctx, http.MethodGet, tt.requestURL, http.NoBody)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)

			resp := w.Result()
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)

			body := w.Body.String()
			assert.NotContains(t, body, `href="tracez?`)

			matches := anchorHrefRe.FindAllStringSubmatch(body, -1)
			require.NotEmpty(t, matches)

			baseURL, err := url.Parse(tt.requestURL)
			require.NoError(t, err)

			var activeHref, latencyHref, errorHref string
			for _, m := range matches {
				rawHref := html.UnescapeString(m[1])
				assert.True(t, strings.HasPrefix(rawHref, "?"), "expected relative query href, got %q", rawHref)

				parsed, err := url.Parse(rawHref)
				require.NoError(t, err)
				q := parsed.Query()
				switch {
				case q.Get(spanNameQueryField) == "active-span" && q.Get(spanTypeQueryField) == "0":
					activeHref = rawHref
				case q.Get(spanNameQueryField) == "latency-span" &&
					q.Get(spanTypeQueryField) == "1" &&
					q.Get(spanLatencyBucketQueryField) == strconv.Itoa(latencyBucket):
					latencyHref = rawHref
				case q.Get(spanNameQueryField) == specialSpanName && q.Get(spanTypeQueryField) == "2":
					errorHref = rawHref
				}
			}

			linkChecks := []struct {
				name        string
				href        string
				wantContain []string
			}{
				{
					name:        "active span link",
					href:        activeHref,
					wantContain: []string{"Span Name: active-span", "1 Requests"},
				},
				{
					name:        "latency span link",
					href:        latencyHref,
					wantContain: []string{"Span Name: latency-span", "1 Requests", "mount.case=latency"},
				},
				{
					name:        "error span link with special characters",
					href:        errorHref,
					wantContain: []string{`Span Name: GET /items?a=1&amp;b=2&#43;3&#34;&lt;&gt;`, "1 Requests", "custom mount error"},
				},
			}

			for _, lc := range linkChecks {
				t.Run(lc.name, func(t *testing.T) {
					require.NotEmpty(t, lc.href, "missing link for %s", lc.name)

					refURL, err := url.Parse(lc.href)
					require.NoError(t, err)
					resolved := baseURL.ResolveReference(refURL)
					assert.Equal(t, tt.wantPath, resolved.Path)

					followReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, resolved.String(), http.NoBody)
					followW := httptest.NewRecorder()
					mux.ServeHTTP(followW, followReq)

					followResp := followW.Result()
					defer followResp.Body.Close()
					require.Equal(t, http.StatusOK, followResp.StatusCode)

					followBody := followW.Body.String()
					for _, want := range lc.wantContain {
						assert.Contains(t, followBody, want)
					}
				})
			}
		})
	}
}

func TestTracezHandler_AfterTracerProviderShutdown(t *testing.T) {
	sp := NewSpanProcessor()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(sp),
	)

	tracer := tp.Tracer("test-tracer")
	ctx := t.Context()

	_, errSpan := tracer.Start(ctx, "error-span")
	errSpan.SetStatus(codes.Error, "recorded before shutdown")
	errSpan.End()

	_, activeSpan := tracer.Start(ctx, "active-span")
	require.NoError(t, tp.Shutdown(ctx))
	activeSpan.End()

	handler := NewTracezHandler(sp)
	getBody := func(target string) string {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		resp := w.Result()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, resp.Body.Close())
		return w.Body.String()
	}

	summary := getBody("/tracez")
	assert.NotContains(t, summary, "active-span")
	assert.NotContains(t, summary, "error-span")

	assert.Contains(t, getBody("/tracez?zspanname=active-span&ztype=0"), "0 Requests")

	errDetail := getBody("/tracez?zspanname=error-span&ztype=2")
	assert.Contains(t, errDetail, "0 Requests")
	assert.NotContains(t, errDetail, "recorded before shutdown")
}

func TestSpanRows_DoesNotMutateSpan(t *testing.T) {
	sp := NewSpanProcessor()
	defer func() {
		require.NoError(t, sp.Shutdown(t.Context()))
	}()

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(sp),
	)
	defer func() {
		require.NoError(t, tp.Shutdown(t.Context()))
	}()

	tracer := tp.Tracer("test-tracer")
	ctx := t.Context()

	origAttrs := []attribute.KeyValue{
		attribute.String("z-key", "z-val"),
		attribute.String("a-key", "a-val"),
		attribute.String("m-key", "m-val"),
	}

	eventAttrs := []attribute.KeyValue{
		attribute.String("y-key", "y-val"),
		attribute.String("b-key", "b-val"),
	}

	t0 := time.Unix(1000, 0)
	_, span := tracer.Start(ctx, "mutation-test-span", trace.WithTimestamp(t0))
	span.SetAttributes(origAttrs...)
	// Add events with timestamps out of chronological order to ensure
	// sorting events in spanRows does not mutate the span's events slice in-place.
	span.AddEvent("second-event", trace.WithTimestamp(t0.Add(time.Second)), trace.WithAttributes(eventAttrs...))
	span.AddEvent("first-event", trace.WithTimestamp(t0))
	span.End(trace.WithTimestamp(t0.Add(2 * time.Second)))

	spans := sp.spansByLatency("mutation-test-span", 0)
	// If it ended up in another latency bucket, find it
	if len(spans) == 0 {
		for i := range defaultBoundaries.numBuckets() {
			spans = sp.spansByLatency("mutation-test-span", i)
			if len(spans) > 0 {
				break
			}
		}
	}
	require.NotEmpty(t, spans)
	roSpan := spans[0]

	// Copy the attributes slice to compare order before and after
	attrsBefore := append([]attribute.KeyValue(nil), roSpan.Attributes()...)
	eventsBefore := append([]sdktrace.Event(nil), roSpan.Events()...)
	eventAttrsBefore := append([]attribute.KeyValue(nil), roSpan.Events()[0].Attributes...)

	rows := spanRows(roSpan)
	require.NotEmpty(t, rows)

	// Verify the original span's attributes and event attributes were not sorted in-place
	assert.Equal(t, attrsBefore, roSpan.Attributes(), "span.Attributes() was mutated in-place")
	assert.Equal(t, eventsBefore, roSpan.Events(), "span.Events() was mutated in-place")
	assert.Equal(t, eventAttrsBefore, roSpan.Events()[0].Attributes, "event.Attributes was mutated in-place")
}

func TestTracezHandler_ReportsRetentionLimits(t *testing.T) {
	sp := NewSpanProcessor(WithMaxSpanNames(1))
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sp))
	defer func() {
		require.NoError(t, tp.Shutdown(t.Context()))
	}()
	tracer := tp.Tracer("test-tracer")
	handler := NewTracezHandler(sp)

	body := func() string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/tracez", http.NoBody)
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		return rec.Body.String()
	}

	assert.NotContains(t, body(), "distinct span names")

	_, admitted := tracer.Start(t.Context(), "admitted-span")
	admitted.End()

	page := body()
	assert.Contains(t, page, "retained for at most 1 distinct span names")
	assert.Contains(t, page, "Ended spans with other names will not be sampled.")

	for range 3 {
		_, dropped := tracer.Start(t.Context(), "dropped-span")
		dropped.End()
	}

	page = body()
	assert.Contains(t, page, "3 ended span(s) with other names were not sampled.")
	assert.NotContains(t, page, "active span(s) have been dropped")

	// Overflow one shard of the active span store so the page reports the
	// evicted active spans as well.
	for i := range maxActiveSpansPerShard + 2 {
		var tid [16]byte
		tid[1] = byte(i >> 8)
		tid[2] = byte(i)
		tid[15] = 1
		var sid [8]byte
		sid[1] = byte(i >> 8)
		sid[2] = byte(i)
		sid[7] = 1
		sp.OnStart(t.Context(), &testSpan{
			spanContext: trace.NewSpanContext(trace.SpanContextConfig{
				TraceID:    tid,
				SpanID:     sid,
				TraceFlags: 1,
			}),
			name:      "leaked-span",
			startTime: time.Unix(10, 0),
			endTime:   time.Unix(11, 0),
		})
	}

	assert.Contains(t, body(), "2 active span(s) have been dropped to make room for newer ones")
}
