// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelhttp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
)

func TestTransportFormatter(t *testing.T) {
	httpMethods := []struct {
		name     string
		method   string
		expected string
	}{
		{"GET method", http.MethodGet, "GET"},
		{"HEAD method", http.MethodHead, "HEAD"},
		{"POST method", http.MethodPost, "POST"},
		{"PUT method", http.MethodPut, "PUT"},
		{"PATCH method", http.MethodPatch, "PATCH"},
		{"DELETE method", http.MethodDelete, "DELETE"},
		{"CONNECT method", http.MethodConnect, "CONNECT"},
		{"OPTIONS method", http.MethodOptions, "OPTIONS"},
		{"TRACE method", http.MethodTrace, "TRACE"},
		{"unknown method", "CUSTOM", "HTTP"},
		{"empty method", "", "HTTP"},
	}

	for _, tc := range httpMethods {
		t.Run(tc.name, func(t *testing.T) {
			spanRecorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))

			rt := NewTransport(
				roundTripperFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK}, nil
				}),
				WithTracerProvider(provider),
			)

			r, err := http.NewRequestWithContext(t.Context(), tc.method, "http://localhost/", http.NoBody)
			require.NoError(t, err)
			if tc.method == "" {
				r.Method = ""
			}

			resp, err := rt.RoundTrip(r)
			require.NoError(t, err)
			if resp != nil && resp.Body != nil {
				require.NoError(t, resp.Body.Close())
			}

			assert.NoError(t, spanRecorder.ForceFlush(t.Context()))
			spans := spanRecorder.Ended()
			require.Len(t, spans, 1)
			assert.Equal(t, tc.expected, spans[0].Name())
		})
	}
}

func TestTransportBasics(t *testing.T) {
	prop := propagation.TraceContext{}
	content := []byte("Hello, world!")

	ctx := t.Context()
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{0x01},
		SpanID:  trace.SpanID{0x01},
	})
	ctx = trace.ContextWithRemoteSpanContext(ctx, sc)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := prop.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		span := trace.SpanContextFromContext(ctx)
		if span.SpanID() != sc.SpanID() {
			t.Fatalf("testing remote SpanID: got %s, expected %s", span.SpanID(), sc.SpanID())
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}))
	defer ts.Close()

	r, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	tr := NewTransport(http.DefaultTransport, WithPropagators(prop))

	c := http.Client{Transport: tr}
	res, err := c.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := res.Body.Close(); err != nil {
			t.Errorf("close response body: %v", err)
		}
	}()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(body, content) {
		t.Fatalf("unexpected content: got %s, expected %s", body, content)
	}
}

func TestNilTransport(t *testing.T) {
	prop := propagation.TraceContext{}
	content := []byte("Hello, world!")

	ctx := t.Context()
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{0x01},
		SpanID:  trace.SpanID{0x01},
	})
	ctx = trace.ContextWithRemoteSpanContext(ctx, sc)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := prop.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		span := trace.SpanContextFromContext(ctx)
		if span.SpanID() != sc.SpanID() {
			t.Fatalf("testing remote SpanID: got %s, expected %s", span.SpanID(), sc.SpanID())
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}))
	defer ts.Close()

	r, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	tr := NewTransport(nil, WithPropagators(prop))

	c := http.Client{Transport: tr}
	res, err := c.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := res.Body.Close(); err != nil {
			t.Errorf("close response body: %v", err)
		}
	}()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(body, content) {
		t.Fatalf("unexpected content: got %s, expected %s", body, content)
	}
}

func TestTransportNilResponse(t *testing.T) {
	tr := NewTransport(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, nil
	}))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/", http.NoBody)
	require.NoError(t, err)

	res, err := tr.RoundTrip(req)
	if res != nil {
		defer func() {
			assert.NoError(t, res.Body.Close())
		}()
	}
	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "returned a nil *Response with a nil error")
}

func TestTransportNilResponseBody(t *testing.T) {
	tr := NewTransport(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK}, nil
	}))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/", http.NoBody)
	require.NoError(t, err)

	res, err := tr.RoundTrip(req)
	require.NoError(t, err)
	require.NotNil(t, res.Body)

	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	assert.Empty(t, body)
	assert.NoError(t, res.Body.Close())
}

func TestTransportNilResponseBodyWithContentLength(t *testing.T) {
	tr := NewTransport(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: 1,
		}, nil
	}))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/", http.NoBody)
	require.NoError(t, err)

	res, err := tr.RoundTrip(req)
	if res != nil {
		defer func() {
			assert.NoError(t, res.Body.Close())
		}()
	}
	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "returned a *Response with content length 1 but a nil Body")
}

func TestTransportNilResponseBodyWithHeadContentLength(t *testing.T) {
	tr := NewTransport(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: 1,
		}, nil
	}))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodHead, "http://localhost/", http.NoBody)
	require.NoError(t, err)

	res, err := tr.RoundTrip(req)
	require.NoError(t, err)
	require.NotNil(t, res.Body)
	assert.NoError(t, res.Body.Close())
}

const readSize = 42

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

type readCloser struct {
	readErr, closeErr error
}

func (rc readCloser) Read([]byte) (n int, err error) {
	return readSize, rc.readErr
}

func (rc readCloser) Close() error {
	return rc.closeErr
}

type span struct {
	trace.Span

	ended      bool
	endCalls   int
	attributes []attribute.KeyValue

	statusCode codes.Code
	statusDesc string
}

func (s *span) End(...trace.SpanEndOption) {
	s.ended = true
	s.endCalls++
}

func (s *span) SetAttributes(kv ...attribute.KeyValue) {
	s.attributes = append(s.attributes, kv...)
}

func (s *span) SetStatus(c codes.Code, d string) {
	s.statusCode, s.statusDesc = c, d
}

func (s *span) assert(t *testing.T, ended bool, err error, c codes.Code, d string) { //nolint:revive  // ended is not a control flag.
	if ended {
		assert.True(t, s.ended, "not ended")
	} else {
		assert.False(t, s.ended, "ended")
	}

	if err == nil {
		assert.Empty(t, s.attributes, "recorded an error")
	} else {
		assert.Contains(t, s.attributes, semconv.ErrorType(err), "error type attribute missing")
	}

	assert.Equal(t, c, s.statusCode, "status codes not equal")
	assert.Equal(t, d, s.statusDesc, "status description not equal")
}

type recordingSampler struct {
	attributes []attribute.KeyValue
}

func (s *recordingSampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	s.attributes = append([]attribute.KeyValue(nil), p.Attributes...)

	return sdktrace.SamplingResult{
		Decision: sdktrace.RecordAndSample,
	}
}

func (*recordingSampler) Description() string {
	return "recordingSampler"
}

func TestWrappedBodyRead(t *testing.T) {
	s := new(span)
	called := false
	record := func(int64) { called = true }
	wb := newWrappedBody(s, record, readCloser{})
	n, err := wb.Read([]byte{})
	assert.Equal(t, readSize, n, "wrappedBody returned wrong bytes")
	assert.NoError(t, err)
	s.assert(t, false, nil, codes.Unset, "")
	assert.False(t, called, "record should not have been called")
}

func TestWrappedBodyReadEOFError(t *testing.T) {
	s := new(span)
	called := false
	numRecorded := int64(0)
	record := func(numBytes int64) {
		called = true
		numRecorded = numBytes
	}
	wb := newWrappedBody(s, record, readCloser{readErr: io.EOF})
	n, err := wb.Read([]byte{})
	assert.Equal(t, readSize, n, "wrappedBody returned wrong bytes")
	assert.Equal(t, io.EOF, err)
	s.assert(t, true, nil, codes.Unset, "")
	assert.True(t, called, "record should have been called")
	assert.Equal(t, int64(readSize), numRecorded, "record recorded wrong number of bytes")
}

func TestWrappedBodyReadError(t *testing.T) {
	s := new(span)
	called := false
	record := func(int64) { called = true }
	expectedErr := errors.New("test")
	wb := newWrappedBody(s, record, readCloser{readErr: expectedErr})
	n, err := wb.Read([]byte{})
	assert.Equal(t, readSize, n, "wrappedBody returned wrong bytes")
	assert.Equal(t, expectedErr, err)
	s.assert(t, false, expectedErr, codes.Error, expectedErr.Error())
	assert.False(t, called, "record should not have been called")
}

func TestWrappedBodyClose(t *testing.T) {
	s := new(span)
	called := false
	record := func(int64) { called = true }
	wb := newWrappedBody(s, record, readCloser{})
	assert.NoError(t, wb.Close())
	s.assert(t, true, nil, codes.Unset, "")
	assert.True(t, called, "record should have been called")
}

func TestWrappedBodyClosePanic(t *testing.T) {
	s := new(span)
	var body io.ReadCloser
	wb := newWrappedBody(s, func(int64) {}, body)
	assert.NotPanics(t, func() { wb.Close() }, "nil body should not panic on close")
}

func TestWrappedBodyCloseError(t *testing.T) {
	s := new(span)
	called := false
	record := func(int64) { called = true }
	expectedErr := errors.New("test")
	wb := newWrappedBody(s, record, readCloser{closeErr: expectedErr})
	assert.Equal(t, expectedErr, wb.Close())
	s.assert(t, true, nil, codes.Unset, "")
	assert.True(t, called, "record should have been called")
}

type eofReadCloser struct {
	closeCalls int
}

func (*eofReadCloser) Read([]byte) (int, error) {
	return readSize, io.EOF
}

func (rc *eofReadCloser) Close() error {
	rc.closeCalls++
	return nil
}

func TestWrappedBodyReadEOFThenCloseRecordsOnce(t *testing.T) {
	s := new(span)
	body := &eofReadCloser{}
	recordCalls := 0
	recordedBytes := int64(0)
	wb := newWrappedBody(s, func(n int64) {
		recordCalls++
		recordedBytes = n
	}, body)

	n, err := wb.Read([]byte{})
	assert.Equal(t, readSize, n, "wrappedBody returned wrong bytes")
	assert.Equal(t, io.EOF, err)
	assert.NoError(t, wb.Close())

	s.assert(t, true, nil, codes.Unset, "")
	assert.Equal(t, 1, s.endCalls, "span should only end once")
	assert.Equal(t, 1, recordCalls, "record should only have been called once")
	assert.Equal(t, int64(readSize), recordedBytes, "record recorded wrong number of bytes")
	assert.Equal(t, 1, body.closeCalls, "body should only have been closed once")
}

type readWriteCloser struct {
	readCloser

	writeErr error
}

type eofReadWriteCloser struct {
	readWriteCloser

	closeCalls int
}

func (*eofReadWriteCloser) Read([]byte) (int, error) {
	return readSize, io.EOF
}

func (rwc *eofReadWriteCloser) Close() error {
	rwc.closeCalls++
	return rwc.readWriteCloser.Close()
}

type slowRequestBody struct {
	totalBytes int64
	chunkSize  int64
	delay      time.Duration

	bytesRead atomic.Int64
	closed    chan struct{}
}

func newSlowRequestBody(totalBytes int64, delay time.Duration) *slowRequestBody {
	return &slowRequestBody{
		totalBytes: totalBytes,
		chunkSize:  1024,
		delay:      delay,
		closed:     make(chan struct{}),
	}
}

func (b *slowRequestBody) Read(p []byte) (int, error) {
	time.Sleep(b.delay)

	read := b.bytesRead.Load()
	if read >= b.totalBytes {
		return 0, io.EOF
	}

	n := b.chunkSize
	if remaining := b.totalBytes - read; remaining < n {
		n = remaining
	}
	if int64(len(p)) < n {
		n = int64(len(p))
	}

	for i := range n {
		p[i] = 'a'
	}
	b.bytesRead.Add(n)

	return int(n), nil
}

func (b *slowRequestBody) Close() error {
	select {
	case <-b.closed:
	default:
		close(b.closed)
	}
	return nil
}

func requestBodySizeMetricValue(t *testing.T, rm metricdata.ResourceMetrics) int64 {
	t.Helper()

	for _, sm := range rm.ScopeMetrics {
		for _, metric := range sm.Metrics {
			if metric.Name != "http.client.request.body.size" {
				continue
			}

			data, ok := metric.Data.(metricdata.Histogram[int64])
			require.True(t, ok)
			require.Len(t, data.DataPoints, 1)
			return data.DataPoints[0].Sum
		}
	}

	t.Fatal("http.client.request.body.size metric not found")
	return 0
}

// requireEventuallyRequestBodySize waits for the request body size metric to
// report want, tolerating asynchronous recording from body Close callbacks.
func requireEventuallyRequestBodySize(t *testing.T, reader *sdkmetric.ManualReader, want int64) {
	t.Helper()

	require.Eventually(t, func() bool {
		var rm metricdata.ResourceMetrics
		if err := reader.Collect(t.Context(), &rm); err != nil {
			return false
		}
		for _, sm := range rm.ScopeMetrics {
			for _, metric := range sm.Metrics {
				if metric.Name != "http.client.request.body.size" {
					continue
				}
				data, ok := metric.Data.(metricdata.Histogram[int64])
				if !ok || len(data.DataPoints) != 1 {
					return false
				}
				return data.DataPoints[0].Sum == want
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "metric should report the final request body size")
}

const writeSize = 1

func (rwc readWriteCloser) Write([]byte) (int, error) {
	return writeSize, rwc.writeErr
}

func TestWrappedBodyReadEOFKeepsReadWriteCloserOpenUntilClose(t *testing.T) {
	s := new(span)
	body := &eofReadWriteCloser{}
	recordCalls := 0

	rwc := newWrappedBody(s, func(int64) { recordCalls++ }, body).(io.ReadWriteCloser)
	n, err := rwc.Read([]byte{})
	assert.Equal(t, readSize, n, "wrappedBody returned wrong bytes")
	assert.Equal(t, io.EOF, err)
	assert.Equal(t, 0, body.closeCalls, "EOF should not close the underlying body")

	written, writeErr := rwc.Write([]byte{})
	assert.Equal(t, writeSize, written, "wrappedBody returned wrong bytes")
	assert.NoError(t, writeErr)

	assert.NoError(t, rwc.Close())
	s.assert(t, true, nil, codes.Unset, "")
	assert.Equal(t, 1, recordCalls, "record should only have been called once")
	assert.Equal(t, 1, body.closeCalls, "explicit Close should close the underlying body once")
}

func TestNewWrappedBodyReadWriteCloserImplementation(t *testing.T) {
	wb := newWrappedBody(nil, func(int64) {}, readWriteCloser{})
	assert.Implements(t, (*io.ReadWriteCloser)(nil), wb)
}

func TestNewWrappedBodyReadCloserImplementation(t *testing.T) {
	wb := newWrappedBody(nil, func(int64) {}, readCloser{})
	assert.Implements(t, (*io.ReadCloser)(nil), wb)

	_, ok := wb.(io.ReadWriteCloser)
	assert.False(t, ok, "wrappedBody should not implement io.ReadWriteCloser")
}

func TestWrappedBodyWrite(t *testing.T) {
	s := new(span)
	var rwc io.ReadWriteCloser
	assert.NotPanics(t, func() {
		rwc = newWrappedBody(s, func(int64) {}, readWriteCloser{}).(io.ReadWriteCloser)
	})

	n, err := rwc.Write([]byte{})
	assert.Equal(t, writeSize, n, "wrappedBody returned wrong bytes")
	assert.NoError(t, err)
	s.assert(t, false, nil, codes.Unset, "")
}

func TestWrappedBodyWriteError(t *testing.T) {
	s := new(span)
	expectedErr := errors.New("test")
	var rwc io.ReadWriteCloser
	assert.NotPanics(t, func() {
		rwc = newWrappedBody(s,
			func(int64) {},
			readWriteCloser{
				writeErr: expectedErr,
			}).(io.ReadWriteCloser)
	})
	n, err := rwc.Write([]byte{})
	assert.Equal(t, writeSize, n, "wrappedBody returned wrong bytes")
	assert.ErrorIs(t, err, expectedErr)
	s.assert(t, false, expectedErr, codes.Error, expectedErr.Error())
}

func TestTransportProtocolSwitch(t *testing.T) {
	// This test validates the fix to #1329.

	// Simulate a "101 Switching Protocols" response from the test server.
	response := []byte(strings.Join([]string{
		"HTTP/1.1 101 Switching Protocols",
		"Upgrade: WebSocket",
		"Connection: Upgrade",
		"", "", // Needed for extra CRLF.
	}, "\r\n"))

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		assert.NoError(t, err)

		_, err = buf.Write(response)
		assert.NoError(t, err)
		assert.NoError(t, buf.Flush())
		assert.NoError(t, conn.Close())
	}))
	defer ts.Close()

	ctx := t.Context()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "WebSocket")

	c := http.Client{Transport: NewTransport(http.DefaultTransport)}
	res, err := c.Do(r)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, res.Body.Close()) })

	assert.Implements(t, (*io.ReadWriteCloser)(nil), res.Body, "invalid body returned for protocol switch")
}

func TestTransportOriginRequestNotModify(t *testing.T) {
	prop := propagation.TraceContext{}

	ctx := t.Context()
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{0x01},
		SpanID:  trace.SpanID{0x01},
	})
	ctx = trace.ContextWithRemoteSpanContext(ctx, sc)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	r, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)

	expectedRequest := r.Clone(r.Context())

	c := http.Client{Transport: NewTransport(http.DefaultTransport, WithPropagators(prop))}
	res, err := c.Do(r)
	require.NoError(t, err)

	t.Cleanup(func() { require.NoError(t, res.Body.Close()) })

	assert.Equal(t, expectedRequest, r)
}

func TestTransportUsesFormatter(t *testing.T) {
	prop := propagation.TraceContext{}
	spanRecorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	content := []byte("Hello, world!")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := prop.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		span := trace.SpanContextFromContext(ctx)
		if !span.IsValid() {
			t.Fatalf("invalid span wrapping handler: %#v", span)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}))
	defer ts.Close()

	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	tr := NewTransport(
		http.DefaultTransport,
		WithTracerProvider(provider),
		WithPropagators(prop),
	)

	c := http.Client{Transport: tr}
	res, err := c.Do(r)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())

	spans := spanRecorder.Ended()
	require.NotEmpty(t, spans)
	spanName := spans[0].Name()
	expectedName := "GET"
	if spanName != expectedName {
		t.Fatalf("unexpected name: got %s, expected %s", spanName, expectedName)
	}
}

func TestTransportRequestAttributesOverrideConfiguredSpanOptions(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(spanRecorder),
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := http.Client{
		Transport: NewTransport(
			http.DefaultTransport,
			WithTracerProvider(provider),
			WithSpanOptions(trace.WithAttributes(
				attribute.String("http.request.method", "POST"),
			)),
		),
	}

	req, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		server.URL,
		http.NoBody,
	)
	require.NoError(t, err)

	resp, err := client.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	spans := spanRecorder.Ended()
	require.Len(t, spans, 1)

	var method string
	var found bool
	for _, attr := range spans[0].Attributes() {
		if attr.Key == "http.request.method" {
			method, found = attr.Value.AsString(), true
			break
		}
	}

	require.True(t, found, "http.request.method must be present on the exported span")
	assert.Equal(t, "GET", method)
}

func TestTransportRequestAttributesAvailableToSampler(t *testing.T) {
	sampler := &recordingSampler{}
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sampler),
	)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	req, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		ts.URL,
		http.NoBody,
	)
	require.NoError(t, err)

	client := http.Client{
		Transport: NewTransport(
			http.DefaultTransport,
			WithTracerProvider(provider),
		),
	}

	resp, err := client.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	attrs := make(map[string]attribute.Value, len(sampler.attributes))
	for _, attr := range sampler.attributes {
		attrs[string(attr.Key)] = attr.Value
	}

	method, ok := attrs["http.request.method"]
	require.True(t, ok, "http.request.method must be available to the sampler")
	assert.Equal(t, "GET", method.AsString())

	serverAddress, ok := attrs["server.address"]
	require.True(t, ok, "server.address must be available to the sampler")
	assert.NotEmpty(t, serverAddress.AsString())

	urlFull, ok := attrs["url.full"]
	require.True(t, ok, "url.full must be available to the sampler")
	assert.Equal(t, ts.URL, urlFull.AsString())

	_, portStr, err := net.SplitHostPort(ts.Listener.Addr().String())
	require.NoError(t, err)
	wantPort, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	serverPort, ok := attrs["server.port"]
	require.True(t, ok, "server.port must be available to the sampler")
	assert.Equal(t, int64(wantPort), serverPort.AsInt64())
}

func TestTransportErrorStatus(t *testing.T) {
	// Prepare tracing stuff.
	spanRecorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))

	// Run a server and stop to make sure nothing is listening and force the error.
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.Close()

	// Create our Transport and make request.
	tr := NewTransport(
		http.DefaultTransport,
		WithTracerProvider(provider),
	)
	c := http.Client{Transport: tr}
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(r)
	if err == nil {
		if e := resp.Body.Close(); e != nil {
			t.Errorf("close response body: %v", e)
		}
		t.Fatal("transport should have returned an error, it didn't")
	}

	// Check span.
	spans := spanRecorder.Ended()
	if len(spans) != 1 {
		t.Fatalf("expected 1 span; got: %d", len(spans))
	}
	span := spans[0]

	if span.EndTime().IsZero() {
		t.Errorf("span should be ended; it isn't")
	}

	if got := span.Status().Code; got != codes.Error {
		t.Errorf("expected error status code on span; got: %q", got)
	}

	errSubstr := "connect: connection refused"
	if runtime.GOOS == "windows" {
		// tls.Dial returns an error that does not contain the substring "connection refused"
		// on Windows machines
		//
		// ref: "dial tcp 127.0.0.1:50115: connectex: No connection could be made because the target machine actively refused it."
		errSubstr = "No connection could be made because the target machine actively refused it"
	}
	if got := span.Status().Description; !strings.Contains(got, errSubstr) {
		t.Errorf("expected error status message on span; got: %q", got)
	}
}

func TestTransportRequestWithTraceContext(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(spanRecorder),
	)
	content := []byte("Hello, world!")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write(content)
		assert.NoError(t, err)
	}))
	defer ts.Close()

	tracer := provider.Tracer("")
	ctx, span := tracer.Start(t.Context(), "test_span")

	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)

	r = r.WithContext(ctx)

	tr := NewTransport(
		http.DefaultTransport,
	)

	c := http.Client{Transport: tr}
	res, err := c.Do(r)
	require.NoError(t, err)
	defer func() { assert.NoError(t, res.Body.Close()) }()

	span.End()

	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)

	require.Equal(t, content, body)

	spans := spanRecorder.Ended()
	require.Len(t, spans, 2)

	assert.Equal(t, "test_span", spans[0].Name())
	assert.Equal(t, "GET", spans[1].Name())
	assert.NotEmpty(t, spans[1].Parent().SpanID())
	assert.Equal(t, spans[0].SpanContext().SpanID(), spans[1].Parent().SpanID())
}

func TestWithHTTPTrace(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(spanRecorder),
	)
	content := []byte("Hello, world!")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write(content)
		assert.NoError(t, err)
	}))
	defer ts.Close()

	tracer := provider.Tracer("")
	ctx, span := tracer.Start(t.Context(), "test_span")

	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)

	r = r.WithContext(ctx)

	clientTracer := func(ctx context.Context) *httptrace.ClientTrace {
		var span trace.Span
		return &httptrace.ClientTrace{
			GetConn: func(string) {
				_, span = trace.SpanFromContext(ctx).TracerProvider().Tracer("").Start(ctx, "httptrace.GetConn")
			},
			GotConn: func(httptrace.GotConnInfo) {
				if span != nil {
					span.End()
				}
			},
		}
	}

	tr := NewTransport(
		http.DefaultTransport,
		WithClientTrace(clientTracer),
	)

	c := http.Client{Transport: tr}
	res, err := c.Do(r)
	require.NoError(t, err)
	defer func() { assert.NoError(t, res.Body.Close()) }()

	span.End()

	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)

	require.Equal(t, content, body)

	spans := spanRecorder.Ended()
	require.Len(t, spans, 3)

	assert.Equal(t, "httptrace.GetConn", spans[0].Name())
	assert.Equal(t, "test_span", spans[1].Name())
	assert.Equal(t, "GET", spans[2].Name())
	assert.NotEmpty(t, spans[0].Parent().SpanID())
	assert.NotEmpty(t, spans[2].Parent().SpanID())
	assert.Equal(t, spans[2].SpanContext().SpanID(), spans[0].Parent().SpanID())
	assert.Equal(t, spans[1].SpanContext().SpanID(), spans[2].Parent().SpanID())
}

func TestTransportMetrics(t *testing.T) {
	requestBody := []byte("john")
	responseBody := []byte("Hello, world!")

	collectClientMetrics := func(t *testing.T, reader sdkmetric.Reader) metricdata.ScopeMetrics {
		t.Helper()
		var sm metricdata.ScopeMetrics
		// Request-body metrics may be recorded asynchronously when the
		// transport continues uploading after RoundTrip returns. Wait until
		// both the response body is finalized and the request body settles.
		require.Eventually(t, func() bool {
			var rm metricdata.ResourceMetrics
			if err := reader.Collect(t.Context(), &rm); err != nil {
				return false
			}
			if len(rm.ScopeMetrics) != 1 {
				return false
			}
			sm = rm.ScopeMetrics[0]
			return true
		}, 2*time.Second, 5*time.Millisecond, "client metrics should be recorded after request/response bodies finish")
		return sm
	}

	t.Run("make http request and read entire response at once", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.request.body.size")
		t.Setenv("OTEL_GO_X_HTTP_METRIC_ATTRIBUTES_OPTIN", "url.scheme")
		reader := sdkmetric.NewManualReader()
		meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write(responseBody); err != nil {
				t.Fatal(err)
			}
		}))
		defer ts.Close()

		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, bytes.NewReader(requestBody))
		if err != nil {
			t.Fatal(err)
		}

		tr := NewTransport(
			http.DefaultTransport,
			WithMeterProvider(meterProvider),
		)

		c := http.Client{Transport: tr}
		res, err := c.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()

		// Must read the body or else we won't get response metrics
		bodyBytes, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		require.Len(t, bodyBytes, 13)
		require.NoError(t, res.Body.Close())

		host, portStr, _ := net.SplitHostPort(r.Host)
		if host == "" {
			host = "127.0.0.1"
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			port = 0
		}

		attrs := attribute.NewSet(
			attribute.String("http.request.method", "GET"),
			attribute.Int("http.response.status_code", 200),
			attribute.String("server.address", host),
			attribute.Int("server.port", port),
			attribute.String("url.scheme", "http"),
			attribute.String("network.protocol.name", "http"),
			attribute.String("network.protocol.version", "1.1"),
		)
		assertClientScopeMetrics(t, collectClientMetrics(t, reader), attrs)
	})

	t.Run("make http request and buffer response", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.request.body.size")
		t.Setenv("OTEL_GO_X_HTTP_METRIC_ATTRIBUTES_OPTIN", "")
		reader := sdkmetric.NewManualReader()
		meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write(responseBody); err != nil {
				t.Fatal(err)
			}
		}))
		defer ts.Close()

		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, bytes.NewReader(requestBody))
		if err != nil {
			t.Fatal(err)
		}

		tr := NewTransport(
			http.DefaultTransport,
			WithMeterProvider(meterProvider),
		)

		c := http.Client{Transport: tr}
		res, err := c.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()

		// Must read the body or else we won't get response metrics
		smallBuf := make([]byte, 10)

		// Read first 10 bytes
		bc, err := res.Body.Read(smallBuf)
		if err != nil {
			t.Fatal(err)
		}
		require.Equal(t, 10, bc)

		// reset byte array
		// Read last 3 bytes
		bc, err = res.Body.Read(smallBuf)
		require.Equal(t, io.EOF, err)
		require.Equal(t, 3, bc)

		require.NoError(t, res.Body.Close())

		host, portStr, _ := net.SplitHostPort(r.Host)
		if host == "" {
			host = "127.0.0.1"
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			port = 0
		}

		attrs := attribute.NewSet(
			attribute.String("http.request.method", "GET"),
			attribute.Int("http.response.status_code", 200),
			attribute.String("server.address", host),
			attribute.Int("server.port", port),
			attribute.String("network.protocol.name", "http"),
			attribute.String("network.protocol.version", "1.1"),
		)
		assertClientScopeMetrics(t, collectClientMetrics(t, reader), attrs)
	})

	t.Run("make http request and close body before reading completely", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.request.body.size")
		t.Setenv("OTEL_GO_X_HTTP_METRIC_ATTRIBUTES_OPTIN", "url.scheme")
		reader := sdkmetric.NewManualReader()
		meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write(responseBody); err != nil {
				t.Fatal(err)
			}
		}))
		defer ts.Close()

		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, bytes.NewReader(requestBody))
		if err != nil {
			t.Fatal(err)
		}

		tr := NewTransport(
			http.DefaultTransport,
			WithMeterProvider(meterProvider),
		)

		c := http.Client{Transport: tr}
		res, err := c.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()

		// Must read the body or else we won't get response metrics
		smallBuf := make([]byte, 10)

		// Read first 10 bytes
		bc, err := res.Body.Read(smallBuf)
		if err != nil {
			t.Fatal(err)
		}
		require.Equal(t, 10, bc)

		// close the response body early
		require.NoError(t, res.Body.Close())

		host, portStr, _ := net.SplitHostPort(r.Host)
		if host == "" {
			host = "127.0.0.1"
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			port = 0
		}

		attrs := attribute.NewSet(
			attribute.String("http.request.method", "GET"),
			attribute.Int("http.response.status_code", 200),
			attribute.String("server.address", host),
			attribute.Int("server.port", port),
			attribute.String("url.scheme", "http"),
			attribute.String("network.protocol.name", "http"),
			attribute.String("network.protocol.version", "1.1"),
		)
		assertClientScopeMetrics(t, collectClientMetrics(t, reader), attrs)
	})
}

func TestTransportMetricsReportFinalRequestBodySize(t *testing.T) {
	enableBodySizeMetrics(t)
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	serverErr := make(chan error, 1)
	go func() {
		var serverErrValue error
		defer func() { serverErr <- serverErrValue }()

		conn, err := listener.Accept()
		if err != nil {
			serverErrValue = err
			return
		}
		defer func() {
			if err := conn.Close(); serverErrValue == nil {
				serverErrValue = err
			}
		}()

		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			serverErrValue = err
			return
		}
		_ = req

		_, err = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: keep-alive\r\n\r\nok"))
		if err != nil {
			serverErrValue = err
			return
		}

		time.Sleep(250 * time.Millisecond)
	}()

	body := newSlowRequestBody(256*1024, 20*time.Millisecond)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+listener.Addr().String(), body)
	require.NoError(t, err)
	req.ContentLength = body.totalBytes

	client := http.Client{Transport: NewTransport(http.DefaultTransport, WithMeterProvider(meterProvider))}
	resp, err := client.Do(req)
	require.NoError(t, err)

	bytesWhenResponseReturned := body.bytesRead.Load()
	require.Eventually(t, func() bool {
		return body.bytesRead.Load() > bytesWhenResponseReturned
	}, 5*time.Second, 10*time.Millisecond, "request body bytes should continue increasing after the response is returned")

	require.NoError(t, resp.Body.Close())

	select {
	case <-body.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("request body was not closed")
	}

	select {
	case err := <-serverErr:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("server did not finish")
	}

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	actualBytesRead := body.bytesRead.Load()
	require.Greater(t, actualBytesRead, bytesWhenResponseReturned)
	assert.Equal(t, actualBytesRead, requestBodySizeMetricValue(t, rm))
}

func TestTransportMetricsReportFinalRequestBodySizeUnknownLength(t *testing.T) {
	enableBodySizeMetrics(t)
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })

	serverErr := make(chan error, 1)
	go func() {
		var serverErrValue error
		defer func() { serverErr <- serverErrValue }()

		conn, err := listener.Accept()
		if err != nil {
			serverErrValue = err
			return
		}
		defer func() {
			if err := conn.Close(); serverErrValue == nil {
				serverErrValue = err
			}
		}()

		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			serverErrValue = err
			return
		}
		_ = req

		_, err = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: keep-alive\r\n\r\nok"))
		if err != nil {
			serverErrValue = err
			return
		}

		time.Sleep(250 * time.Millisecond)
	}()

	// Do not set req.ContentLength: a non-nil streaming body with
	// ContentLength == 0 means the length is unknown, so only the request
	// body Close callback may publish the final size.
	body := newSlowRequestBody(256*1024, 20*time.Millisecond)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+listener.Addr().String(), body)
	require.NoError(t, err)
	require.Equal(t, int64(0), req.ContentLength)

	client := http.Client{Transport: NewTransport(http.DefaultTransport, WithMeterProvider(meterProvider))}
	resp, err := client.Do(req)
	require.NoError(t, err)

	bytesWhenResponseReturned := body.bytesRead.Load()
	require.Eventually(t, func() bool {
		return body.bytesRead.Load() > bytesWhenResponseReturned
	}, 5*time.Second, 10*time.Millisecond, "request body bytes should continue increasing after the response is returned")

	require.NoError(t, resp.Body.Close())

	select {
	case <-body.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("request body was not closed")
	}

	select {
	case err := <-serverErr:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("server did not finish")
	}

	actualBytesRead := body.bytesRead.Load()
	require.Greater(t, actualBytesRead, bytesWhenResponseReturned)
	requireEventuallyRequestBodySize(t, reader, actualBytesRead)
}

func TestTransportMetricsRecordedBeforeResponseBodyFinalized(t *testing.T) {
	enableBodySizeMetrics(t)
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		ts.Close()
	})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)

	client := http.Client{Transport: NewTransport(http.DefaultTransport, WithMeterProvider(meterProvider))}
	resp, err := client.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, resp.Body.Close()) })

	// The request has no body, so metrics must be recorded when RoundTrip
	// returns instead of being deferred for the lifetime of a long-lived
	// response body.
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	assert.Len(t, rm.ScopeMetrics[0].Metrics, 2)
}

// errAsyncBodyCloseTransport fails RoundTrip after a partial request body
// read and finishes reading and closing the body on another goroutine,
// mimicking RoundTrippers that close the request body asynchronously.
type errAsyncBodyCloseTransport struct {
	roundTripErr error
	done         chan struct{}
}

func (tr *errAsyncBodyCloseTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	buf := make([]byte, 1024)
	_, _ = r.Body.Read(buf)
	go func() {
		defer close(tr.done)
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}()
	return nil, tr.roundTripErr
}

func TestTransportErrorReportsFinalRequestBodySize(t *testing.T) {
	enableBodySizeMetrics(t)
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	body := newSlowRequestBody(16*1024, time.Millisecond)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost", body)
	require.NoError(t, err)
	req.ContentLength = body.totalBytes

	base := &errAsyncBodyCloseTransport{
		roundTripErr: errors.New("round trip failed"),
		done:         make(chan struct{}),
	}
	tr := NewTransport(base, WithMeterProvider(meterProvider))

	resp, err := tr.RoundTrip(req) //nolint:bodyclose // no response is returned on error
	require.ErrorIs(t, err, base.roundTripErr)
	require.Nil(t, resp)

	select {
	case <-base.done:
	case <-time.After(5 * time.Second):
		t.Fatal("request body was not closed")
	}

	assert.Equal(t, body.totalBytes, body.bytesRead.Load())
	requireEventuallyRequestBodySize(t, reader, body.totalBytes)
}

// overDeclaredBodyTransport reads the request body through its declared
// ContentLength, returns a response, and then drains and closes the body on
// another goroutine, mimicking RoundTrippers that keep reading a body that
// yields more bytes than it declared.
type overDeclaredBodyTransport struct {
	declared int64
	done     chan struct{}
}

func (tr *overDeclaredBodyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if _, err := io.CopyN(io.Discard, r.Body, tr.declared); err != nil {
		return nil, err
	}
	go func() {
		defer close(tr.done)
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}()
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("ok")),
		Request:    r,
	}, nil
}

func TestTransportMetricsReportActualSizeOverDeclaredContentLength(t *testing.T) {
	enableBodySizeMetrics(t)
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	// The body yields more bytes than the declared ContentLength, so a read
	// count reaching the declared length is not proof of completion; only
	// the request body Close callback may publish the final size.
	body := newSlowRequestBody(16*1024, time.Millisecond)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost", body)
	require.NoError(t, err)
	req.ContentLength = 4 * 1024

	base := &overDeclaredBodyTransport{
		declared: req.ContentLength,
		done:     make(chan struct{}),
	}
	tr := NewTransport(base, WithMeterProvider(meterProvider))

	resp, err := tr.RoundTrip(req)
	require.NoError(t, err)

	// Finalize the response body while the request body is still being
	// drained; this must not publish the declared-length prefix.
	_, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	select {
	case <-base.done:
	case <-time.After(5 * time.Second):
		t.Fatal("request body was not closed")
	}

	assert.Equal(t, body.totalBytes, body.bytesRead.Load())
	requireEventuallyRequestBodySize(t, reader, body.totalBytes)
}

// blockingCloseBody is a request body whose Close blocks until unblock is
// closed, mimicking bodies whose close path can stall.
type blockingCloseBody struct {
	io.Reader

	closing chan struct{}
	unblock chan struct{}
}

func (b *blockingCloseBody) Close() error {
	close(b.closing)
	<-b.unblock
	return nil
}

// asyncBlockedCloseTransport reads the declared request body length without
// observing io.EOF, returns a response, and then closes the request body on
// another goroutine, where the underlying Close blocks.
type asyncBlockedCloseTransport struct{}

func (asyncBlockedCloseTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if _, err := io.CopyN(io.Discard, r.Body, r.ContentLength); err != nil {
		return nil, err
	}
	go func() { _ = r.Body.Close() }()
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("ok")),
		Request:    r,
	}, nil
}

func TestTransportMetricsRecordedWhenRequestBodyCloseBlocks(t *testing.T) {
	enableBodySizeMetrics(t)
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	payload := strings.Repeat("a", 8*1024)
	body := &blockingCloseBody{
		Reader:  strings.NewReader(payload),
		closing: make(chan struct{}),
		unblock: make(chan struct{}),
	}
	t.Cleanup(func() { close(body.unblock) })

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost", body)
	require.NoError(t, err)
	req.ContentLength = int64(len(payload))

	tr := NewTransport(asyncBlockedCloseTransport{}, WithMeterProvider(meterProvider))

	resp, err := tr.RoundTrip(req)
	require.NoError(t, err)

	_, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	// Wait until the request body Close has been entered and is blocked.
	select {
	case <-body.closing:
	case <-time.After(5 * time.Second):
		t.Fatal("request body Close was not called")
	}

	// Metrics must be finalized even though the underlying Close never
	// returned.
	requireEventuallyRequestBodySize(t, reader, int64(len(payload)))
}

// bodyReplayingTransport mimics retrying RoundTrippers such as
// go-retryablehttp: it reads the request body to EOF, sends a buffered copy
// to the base RoundTripper, and never closes the original body.
type bodyReplayingTransport struct {
	base http.RoundTripper
}

func (tr bodyReplayingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	buf, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	replay := r.Clone(r.Context())
	replay.Body = io.NopCloser(bytes.NewReader(buf))
	return tr.base.RoundTrip(replay)
}

func TestTransportMetricsRecordedWhenRequestBodyDrainedWithoutClose(t *testing.T) {
	enableBodySizeMetrics(t)
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	tr := NewTransport(bodyReplayingTransport{base: http.DefaultTransport}, WithMeterProvider(meterProvider))

	payload := strings.Repeat("a", 8*1024)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL, strings.NewReader(payload))
	require.NoError(t, err)

	resp, err := (&http.Client{Transport: tr}).Do(req)
	require.NoError(t, err)
	_, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)

	var duration metricdata.Metrics
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if m.Name == "http.client.request.duration" {
			duration = m
			break
		}
	}
	require.Equal(t, "http.client.request.duration", duration.Name)
	hist, ok := duration.Data.(metricdata.Histogram[float64])
	require.True(t, ok)
	require.Len(t, hist.DataPoints, 1)
	assert.Equal(t, uint64(1), hist.DataPoints[0].Count)

	assert.Equal(t, int64(len(payload)), requestBodySizeMetricValue(t, rm))
}

func TestTransportFilterPassThrough(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	tr := NewTransport(
		http.DefaultTransport,
		WithMeterProvider(meterProvider),
		WithFilter(func(*http.Request) bool { return false }),
	)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)

	resp, err := (&http.Client{Transport: tr}).Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	// A rejected request passes through to the base RoundTripper without
	// recording any metrics.
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	assert.Empty(t, rm.ScopeMetrics)
}

func TestTransportActiveRequests(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.active_requests")
	t.Setenv("OTEL_GO_X_HTTP_METRIC_ATTRIBUTES_OPTIN", "")

	attrs := attribute.NewSet(
		attribute.String("http.request.method", "GET"),
		attribute.String("server.address", "example.com"),
		attribute.Int("server.port", 8080),
	)

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "response"},
		{name: "error", err: errors.New("connection refused")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

			tr := NewTransport(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				assertActiveRequests(t, reader, attrs, 1)
				if tc.err != nil {
					return nil, tc.err
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
			}), WithMeterProvider(meterProvider))

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com:8080/path", http.NoBody)
			require.NoError(t, err)

			resp, err := tr.RoundTrip(req)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			} else {
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
			}

			assertActiveRequests(t, reader, attrs, 0)
		})
	}

	t.Run("panic", func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

		tr := NewTransport(roundTripperFunc(func(*http.Request) (*http.Response, error) {
			assertActiveRequests(t, reader, attrs, 1)
			panic("round trip panic")
		}), WithMeterProvider(meterProvider))

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com:8080/path", http.NoBody)
		require.NoError(t, err)

		assert.PanicsWithValue(t, "round trip panic", func() { _, _ = tr.RoundTrip(req) }) //nolint:bodyclose // no response is returned on panic
		assertActiveRequests(t, reader, attrs, 0)
	})

	t.Run("additional attributes", func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

		attrs := attribute.NewSet(append(attrs.ToSlice(),
			attribute.String("labeler", "before"),
			attribute.String("fn", "value"),
		)...)

		tr := NewTransport(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			assertActiveRequests(t, reader, attrs, 1)
			// Labels added during RoundTrip must not change the decrement.
			labeler, _ := ClientLabelerFromContext(r.Context())
			labeler.Add(attribute.String("labeler", "during"))
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
		}), WithMeterProvider(meterProvider), WithMetricAttributesFn(func(*http.Request) []attribute.KeyValue {
			return []attribute.KeyValue{attribute.String("fn", "value")}
		}))

		labeler := &Labeler{}
		labeler.Add(attribute.String("labeler", "before"))
		ctx := ContextWithClientLabeler(t.Context(), labeler)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.com:8080/path", http.NoBody)
		require.NoError(t, err)

		resp, err := tr.RoundTrip(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())

		assertActiveRequests(t, reader, attrs, 0)
	})

	t.Run("metric attributes function called once", func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

		// With the opt-in, the callback runs before the base RoundTrip and
		// before the increment, since it supplies the increment's attributes.
		var calls int
		var rtCalled, rtCalledBeforeFn bool
		tr := NewTransport(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			rtCalled = true
			assertActiveRequests(t, reader, attrs, 1)
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
		}), WithMeterProvider(meterProvider), WithMetricAttributesFn(func(*http.Request) []attribute.KeyValue {
			calls++
			rtCalledBeforeFn = rtCalled
			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(t.Context(), &rm))
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					assert.NotEqual(t, "http.client.active_requests", m.Name)
				}
			}
			return nil
		}))

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com:8080/path", http.NoBody)
		require.NoError(t, err)

		resp, err := tr.RoundTrip(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, 1, calls)
		assert.False(t, rtCalledBeforeFn, "metric attributes function ran after the base RoundTrip")
		assertActiveRequests(t, reader, attrs, 0)
	})
}

func TestTransportActiveRequestsDisabled(t *testing.T) {
	// Unset the opt-in so an exported value does not enable the metric.
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "")
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	var served atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	// Without the opt-in, the callback runs after the base RoundTrip so it
	// can read data filled in during the request.
	var calls int
	var servedBeforeFn bool
	tr := NewTransport(http.DefaultTransport, WithMeterProvider(meterProvider), WithMetricAttributesFn(func(*http.Request) []attribute.KeyValue {
		calls++
		servedBeforeFn = served.Load()
		return nil
	}))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)

	resp, err := (&http.Client{Transport: tr}).Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, 1, calls)
	assert.True(t, servedBeforeFn, "metric attributes function ran before the base RoundTrip")

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	for _, m := range rm.ScopeMetrics[0].Metrics {
		assert.NotEqual(t, "http.client.active_requests", m.Name)
	}
}

func assertActiveRequests(t *testing.T, reader *sdkmetric.ManualReader, attrs attribute.Set, value int64) {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)

	want := metricdata.Metrics{
		Name:        "http.client.active_requests",
		Description: "Number of active HTTP requests.",
		Unit:        "{request}",
		Data: metricdata.Sum[int64]{
			Temporality: metricdata.CumulativeTemporality,
			DataPoints:  []metricdata.DataPoint[int64]{{Attributes: attrs, Value: value}},
		},
	}
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if m.Name == want.Name {
			metricdatatest.AssertEqual(t, want, m, metricdatatest.IgnoreTimestamp())
			return
		}
	}
	t.Fatalf("metric %q not found", want.Name)
}

func TestRequestTrackerGetBody(t *testing.T) {
	newTrackedRequest := func(t *testing.T, getBody func() (io.ReadCloser, error)) (*http.Request, *requestTracker) {
		t.Helper()
		req, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			"http://localhost",
			io.NopCloser(strings.NewReader("body")),
		)
		require.NoError(t, err)
		req.GetBody = getBody
		tracker := newRequestTracker(NewTransport(http.DefaultTransport).(*transport), req)
		return req, tracker
	}

	t.Run("wraps replayed body", func(t *testing.T) {
		replay := io.NopCloser(strings.NewReader("replayed"))
		req, tracker := newTrackedRequest(t, func() (io.ReadCloser, error) {
			return replay, nil
		})

		b, err := req.GetBody()
		require.NoError(t, err)
		tb, ok := b.(*trackedRequestBody)
		require.True(t, ok, "replayed body should be tracked")

		tracker.mu.Lock()
		current := tracker.body
		tracker.mu.Unlock()
		assert.Same(t, tb, current, "tracker should follow the replayed body")
	})

	t.Run("propagates error and records no data", func(t *testing.T) {
		getBodyErr := errors.New("GetBody error")
		req, tracker := newTrackedRequest(t, func() (io.ReadCloser, error) {
			return nil, getBodyErr
		})

		b, err := req.GetBody()
		require.ErrorIs(t, err, getBodyErr)
		require.Nil(t, b)

		tracker.mu.Lock()
		current := tracker.body
		tracker.mu.Unlock()
		assert.Nil(t, current, "tracker should record no data after a GetBody error")
	})

	t.Run("passes through NoBody untracked", func(t *testing.T) {
		req, _ := newTrackedRequest(t, func() (io.ReadCloser, error) {
			return http.NoBody, nil
		})

		b, err := req.GetBody()
		require.NoError(t, err)
		assert.Equal(t, http.NoBody, b)
	})
}

func TestTransportNetworkProtocolVersionFromResponse(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	tracerProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))

	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()

	tr := NewTransport(
		ts.Client().Transport,
		WithTracerProvider(tracerProvider),
		WithMeterProvider(meterProvider),
	)
	c := http.Client{Transport: tr}

	// http.NewRequestWithContext always stamps Proto as "HTTP/1.1", regardless
	// of what the transport ends up negotiating over ALPN.
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)

	res, err := c.Do(r)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	require.Equal(t, "HTTP/2.0", res.Proto)

	spans := spanRecorder.Ended()
	require.Len(t, spans, 1)

	var gotVersion string
	for _, kv := range spans[0].Attributes() {
		if kv.Key == "network.protocol.version" {
			gotVersion = kv.Value.AsString()
		}
	}
	assert.Equal(t, "2.0", gotVersion, "span should report the negotiated wire protocol, not req.Proto")

	rm := metricdata.ResourceMetrics{}
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.NotEmpty(t, rm.ScopeMetrics[0].Metrics)

	foundDurationMetric := false

	for _, m := range rm.ScopeMetrics[0].Metrics {
		hist, ok := m.Data.(metricdata.Histogram[float64])
		if !ok {
			continue
		}

		if m.Name != "http.client.request.duration" {
			continue
		}

		foundDurationMetric = true
		require.NotEmpty(t, hist.DataPoints)

		version, ok := hist.DataPoints[0].Attributes.Value(attribute.Key("network.protocol.version"))
		require.True(t, ok, "metric %s missing network.protocol.version", m.Name)

		assert.Equal(t, "2.0", version.AsString(),
			"metric %s should report the negotiated wire protocol, not req.Proto", m.Name)
	}

	require.True(t, foundDurationMetric, "http.client.request.duration metric was not recorded")
}

func assertClientScopeMetrics(t *testing.T, sm metricdata.ScopeMetrics, attrs attribute.Set) {
	assert.Equal(t, instrumentation.Scope{
		Name:    "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp",
		Version: Version,
	}, sm.Scope)

	require.Len(t, sm.Metrics, 2)

	want := metricdata.ScopeMetrics{
		Scope: instrumentation.Scope{
			Name:    ScopeName,
			Version: Version,
		},
		Metrics: []metricdata.Metrics{
			{
				Name:        "http.client.request.body.size",
				Description: "Size of HTTP client request bodies.",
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
				Name:        "http.client.request.duration",
				Description: "Duration of HTTP client requests.",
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
}

func TestCustomAttributesHandling(t *testing.T) {
	enableBodySizeMetrics(t)
	var rm metricdata.ResourceMetrics
	const (
		clientRequestSize = "http.client.request.size"
		clientDuration    = "http.client.duration"
	)
	ctx := t.Context()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() {
		err := provider.Shutdown(ctx)
		if err != nil {
			t.Errorf("Error shutting down provider: %v", err)
		}
	}()

	transport := NewTransport(http.DefaultTransport, WithMeterProvider(provider))
	client := http.Client{Transport: transport}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	expectedAttributes := []attribute.KeyValue{
		attribute.String("foo", "fooValue"),
		attribute.String("bar", "barValue"),
	}

	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)
	labeler := &Labeler{}
	labeler.Add(expectedAttributes...)
	ctx = ContextWithClientLabeler(ctx, labeler)
	r = r.WithContext(ctx)

	// test bonus: intententionally ignoring response to confirm that
	// metrics are recorded when the response body lifecycle finishes
	resp, err := client.Do(r)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	err = reader.Collect(ctx, &rm)
	assert.NoError(t, err)

	// http.client.response.size is not recorded so the assert.Len
	// above should be 2 instead of 3(test bonus)
	assert.Len(t, rm.ScopeMetrics[0].Metrics, 2)
	for _, m := range rm.ScopeMetrics[0].Metrics {
		switch m.Name {
		case clientRequestSize:
			d, ok := m.Data.(metricdata.Sum[int64])
			assert.True(t, ok)
			assert.Len(t, d.DataPoints, 1)
			containsAttributes(t, d.DataPoints[0].Attributes, expectedAttributes)
		case clientDuration:
			d, ok := m.Data.(metricdata.Histogram[float64])
			assert.True(t, ok)
			assert.Len(t, d.DataPoints, 1)
			containsAttributes(t, d.DataPoints[0].Attributes, expectedAttributes)
		}
	}
}

func TestMetricsExistenceOnRequestError(t *testing.T) {
	enableBodySizeMetrics(t)
	var rm metricdata.ResourceMetrics

	ctx := t.Context()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() {
		err := provider.Shutdown(ctx)
		assert.NoError(t, err)
	}()

	transport := NewTransport(http.DefaultTransport, WithMeterProvider(provider))
	client := http.Client{Transport: transport}

	// simulate an error by closing the server
	// before the request is made
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	ts.Close()

	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)

	resp, err := client.Do(r)
	if err == nil {
		e := resp.Body.Close()
		assert.NoError(t, e)
	}

	require.Error(t, err)

	err = reader.Collect(ctx, &rm)
	require.NoError(t, err)

	// make sure client request size and duration metrics is recorded
	assert.Len(t, rm.ScopeMetrics[0].Metrics, 2, "should record client request size and duration metrics")
}

func TestDefaultAttributesHandling(t *testing.T) {
	enableBodySizeMetrics(t)
	var rm metricdata.ResourceMetrics
	const (
		clientRequestSize = "http.client.request.size"
		clientDuration    = "http.client.duration"
	)
	ctx := t.Context()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() {
		err := provider.Shutdown(ctx)
		if err != nil {
			t.Errorf("Error shutting down provider: %v", err)
		}
	}()

	defaultAttributes := []attribute.KeyValue{
		attribute.String("defaultFoo", "fooValue"),
		attribute.String("defaultBar", "barValue"),
	}

	transport := NewTransport(
		http.DefaultTransport, WithMeterProvider(provider),
		WithMetricAttributesFn(func(_ *http.Request) []attribute.KeyValue {
			return defaultAttributes
		}),
	)
	client := http.Client{Transport: transport}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)

	resp, err := client.Do(r)
	require.NoError(t, err)

	_ = resp.Body.Close()

	err = reader.Collect(ctx, &rm)
	assert.NoError(t, err)

	assert.Len(t, rm.ScopeMetrics[0].Metrics, 2)
	for _, m := range rm.ScopeMetrics[0].Metrics {
		switch m.Name {
		case clientRequestSize:
			d, ok := m.Data.(metricdata.Sum[int64])
			assert.True(t, ok)
			assert.Len(t, d.DataPoints, 1)
			containsAttributes(t, d.DataPoints[0].Attributes, defaultAttributes)
		case clientDuration:
			d, ok := m.Data.(metricdata.Histogram[float64])
			assert.True(t, ok)
			assert.Len(t, d.DataPoints, 1)
			containsAttributes(t, d.DataPoints[0].Attributes, defaultAttributes)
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

func BenchmarkTransportRoundTrip(b *testing.B) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		fmt.Fprint(w, "Hello World")
	}))
	defer ts.Close()

	tp := sdktrace.NewTracerProvider()
	mp := sdkmetric.NewMeterProvider()

	payload := strings.Repeat("a", 1024)

	newRequest := func(b *testing.B, shape string) *http.Request {
		b.Helper()
		var body io.Reader
		switch shape {
		case "NoBody":
			body = http.NoBody
		case "KnownLength":
			// *bytes.Reader lets NewRequest set ContentLength.
			body = bytes.NewReader([]byte(payload))
		case "Streaming":
			// Hide the concrete reader so the length stays unknown.
			body = io.NopCloser(strings.NewReader(payload))
		}
		r, err := http.NewRequestWithContext(b.Context(), http.MethodPost, ts.URL, body)
		require.NoError(b, err)
		return r
	}

	for _, transport := range []struct {
		name string
		rt   http.RoundTripper
	}{
		{name: "Disabled", rt: http.DefaultTransport},
		{
			name: "Enabled",
			rt: NewTransport(
				http.DefaultTransport,
				WithTracerProvider(tp),
				WithMeterProvider(mp),
			),
		},
		{
			name: "OptInMetrics",
			rt: func() http.RoundTripper {
				// The variable is read when the Transport is created.
				b.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.active_requests")
				return NewTransport(
					http.DefaultTransport,
					WithTracerProvider(tp),
					WithMeterProvider(mp),
				)
			}(),
		},
	} {
		for _, shape := range []string{"NoBody", "KnownLength", "Streaming"} {
			b.Run(transport.name+"/"+shape, func(b *testing.B) {
				c := http.Client{Transport: transport.rt}

				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					resp, err := c.Do(newRequest(b, shape))
					if err != nil {
						b.Fatal(err)
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			})
		}
	}
}

func TestRequestBodyReuse(t *testing.T) {
	var (
		receivedBody1, receivedBody2 string
		requests                     int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		assert.NoError(t, err)

		requests++
		if requests == 1 {
			receivedBody1 = string(b)
			http.Redirect(w, r, "/", http.StatusPermanentRedirect) // body is not sent again on 302, but it is on 308.
		} else {
			receivedBody2 = string(b)
		}
	}))
	defer server.Close()

	body1 := "plain text body1"
	body2 := "plain text body2"

	r, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		server.URL,
		io.NopCloser(strings.NewReader(body1)), // hide *strings.Reader from NewRequestWithContext()
	)
	require.NoError(t, err)
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(body2)), nil
	}

	client := http.Client{Transport: NewTransport(http.DefaultTransport)}

	resp, err := client.Do(r)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, body1, receivedBody1)
	assert.Equal(t, body2, receivedBody2)
	assert.Equal(t, 2, requests)
}

func TestHandleErrorOnGetBodyError(t *testing.T) {
	var receivedBody string
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		b, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		receivedBody = string(b)
		http.Redirect(w, r, "/", http.StatusPermanentRedirect) // body is not sent again on 302, but it is on 308.
	}))
	defer server.Close()

	body := "plain text body"

	r, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		server.URL,
		io.NopCloser(strings.NewReader(body)), // hide *strings.Reader from NewRequestWithContext()
	)
	require.NoError(t, err)

	getBodyErr := errors.New("GetBody error")
	r.GetBody = func() (io.ReadCloser, error) {
		return nil, getBodyErr
	}

	client := http.Client{Transport: NewTransport(http.DefaultTransport)}
	_, err = client.Do(r) //nolint:bodyclose // no response is returned here
	assert.ErrorContains(t, err, getBodyErr.Error())
	assert.Equal(t, body, receivedBody) // got it one time
	assert.Equal(t, 1, requests)
}

func TestTransportErrorTypeMetricAttribute(t *testing.T) {
	enableBodySizeMetrics(t)
	ctx := t.Context()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() {
		assert.NoError(t, provider.Shutdown(ctx))
	}()

	// Simulate a connection error by closing the server before the request.
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	ts.Close()

	r, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)

	transport := NewTransport(http.DefaultTransport, WithMeterProvider(provider))
	client := http.Client{Transport: transport}

	resp, err := client.Do(r)
	if err == nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 2)

	// Find http.client.request.duration metric.
	var durationMetric metricdata.Metrics
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if m.Name == "http.client.request.duration" {
			durationMetric = m
			break
		}
	}
	require.Equal(t, "http.client.request.duration", durationMetric.Name)

	hist, ok := durationMetric.Data.(metricdata.Histogram[float64])
	require.True(t, ok)
	require.Len(t, hist.DataPoints, 1)

	errorTypeVal, hasErrorType := hist.DataPoints[0].Attributes.Value(semconv.ErrorTypeKey)
	assert.True(t, hasErrorType, "error.type attribute should be present in metrics for failed requests")
	if hasErrorType {
		// The otelhttp Transport calls t.rt.RoundTrip() directly; errors at
		// that level are typically *net.OpError (connection refused), not *url.Error
		// (which is only added by http.Client.Do above the Transport layer).
		// The exact type varies by OS and Go version, so assert only that a
		// specific named type is recorded rather than the generic "_OTHER" fallback.
		assert.NotEmpty(t, errorTypeVal.AsString())
		assert.NotEqual(t, "_OTHER", errorTypeVal.AsString())
	}
}

func TestTransportRequestBodySizeMetricOptIn(t *testing.T) {
	tests := []struct {
		name     string
		option   string
		wantSize bool
	}{
		{
			name: "disabled by default",
		},
		{
			name:     "enabled",
			option:   "http.client.request.body.size",
			wantSize: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", tt.option)

			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			transport := NewTransport(http.DefaultTransport, WithMeterProvider(provider))
			client := http.Client{Transport: transport}

			req, err := http.NewRequestWithContext(
				t.Context(),
				http.MethodPost,
				server.URL,
				strings.NewReader("request body"),
			)
			require.NoError(t, err)

			resp, err := client.Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(t.Context(), &rm))

			assertMetricPresence(t, rm, "http.client.request.body.size", tt.wantSize)
			assertMetricPresence(t, rm, "http.client.request.duration", true)
		})
	}
}

func TestTransportURLSchemeMetricAttributeOptIn(t *testing.T) {
	tests := []struct {
		name          string
		option        string
		wantURLScheme bool
	}{
		{
			name:          "disabled by default",
			option:        "",
			wantURLScheme: false,
		},
		{
			name:          "enabled",
			option:        "url.scheme",
			wantURLScheme: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.active_requests,http.client.request.body.size")
			t.Setenv("OTEL_GO_X_HTTP_METRIC_ATTRIBUTES_OPTIN", tt.option)

			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

			var activeAttrs attribute.Set
			tr := NewTransport(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				_, _ = io.Copy(io.Discard, r.Body)
				var rm metricdata.ResourceMetrics
				require.NoError(t, reader.Collect(t.Context(), &rm))
				require.Len(t, rm.ScopeMetrics, 1)
				activeMetric := assertMetricByName(t, rm.ScopeMetrics[0].Metrics, "http.client.active_requests")
				sum, ok := activeMetric.Data.(metricdata.Sum[int64])
				require.True(t, ok)
				require.Len(t, sum.DataPoints, 1)
				activeAttrs = sum.DataPoints[0].Attributes
				return &http.Response{
					StatusCode: http.StatusOK,
					Proto:      "HTTP/1.1",
					Body:       http.NoBody,
					Request:    r,
				}, nil
			}), WithMeterProvider(provider))

			req, err := http.NewRequestWithContext(
				t.Context(),
				http.MethodPost,
				"https://example.com/path",
				strings.NewReader("request body"),
			)
			require.NoError(t, err)

			resp, err := tr.RoundTrip(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(t.Context(), &rm))
			require.Len(t, rm.ScopeMetrics, 1)

			durationMetric := assertMetricByName(t, rm.ScopeMetrics[0].Metrics, "http.client.request.duration")
			durationHist, ok := durationMetric.Data.(metricdata.Histogram[float64])
			require.True(t, ok)
			require.Len(t, durationHist.DataPoints, 1)

			bodySizeMetric := assertMetricByName(t, rm.ScopeMetrics[0].Metrics, "http.client.request.body.size")
			bodySizeHist, ok := bodySizeMetric.Data.(metricdata.Histogram[int64])
			require.True(t, ok)
			require.Len(t, bodySizeHist.DataPoints, 1)

			for _, tc := range []struct {
				name  string
				attrs attribute.Set
			}{
				{name: "http.client.active_requests", attrs: activeAttrs},
				{name: "http.client.request.duration", attrs: durationHist.DataPoints[0].Attributes},
				{name: "http.client.request.body.size", attrs: bodySizeHist.DataPoints[0].Attributes},
			} {
				portVal, hasPort := tc.attrs.Value(semconv.ServerPortKey)
				require.True(t, hasPort, "%s should include server.port", tc.name)
				assert.Equal(t, int64(443), portVal.AsInt64(), tc.name)

				schemeVal, hasScheme := tc.attrs.Value(semconv.URLSchemeKey)
				assert.Equal(t, tt.wantURLScheme, hasScheme, "%s url.scheme presence mismatch", tc.name)
				if tt.wantURLScheme {
					assert.Equal(t, "https", schemeVal.AsString(), tc.name)
				}
			}
		})
	}
}

func TestTransportMetricServerAuthority(t *testing.T) {
	tests := []struct {
		name           string
		rawURL         string
		host           string
		opaque         string
		wantRequestURI string
		wantServerHost string
		wantAddress    string
		wantPort       int64
	}{
		{
			name:           "origin-form req.Host override with explicit port",
			rawURL:         "http://backend.example/path",
			host:           "tenant.example:8443",
			wantRequestURI: "/path",
			wantServerHost: "tenant.example:8443",
			wantAddress:    "tenant.example",
			wantPort:       8443,
		},
		{
			name:           "origin-form req.Host override without port infers default port",
			rawURL:         "http://backend.example:8080/path",
			host:           "tenant.example",
			wantRequestURI: "/path",
			wantServerHost: "tenant.example",
			wantAddress:    "tenant.example",
			wantPort:       80,
		},
		{
			name:           "absolute-form request-target authority takes precedence over req.Host",
			rawURL:         "http://backend.example/path",
			host:           "tenant.example:8443",
			opaque:         "//target.example:9000/path",
			wantRequestURI: "http://target.example:9000/path",
			wantServerHost: "target.example:9000",
			wantAddress:    "target.example",
			wantPort:       9000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.active_requests,http.client.request.body.size")
			t.Setenv("OTEL_GO_X_HTTP_METRIC_ATTRIBUTES_OPTIN", "")

			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

			var gotRequestURI, gotServerHost string
			var activeRM metricdata.ResourceMetrics
			var activeCollectErr error
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotRequestURI = r.RequestURI
				gotServerHost = r.Host
				_, _ = io.Copy(io.Discard, r.Body)
				activeCollectErr = reader.Collect(r.Context(), &activeRM)
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			baseTransport := &http.Transport{
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, network, srv.Listener.Addr().String())
				},
			}
			defer baseTransport.CloseIdleConnections()

			tr := NewTransport(baseTransport, WithMeterProvider(provider))

			req, err := http.NewRequestWithContext(
				t.Context(),
				http.MethodPost,
				tt.rawURL,
				strings.NewReader("request body"),
			)
			require.NoError(t, err)
			req.Host = tt.host
			req.URL.Opaque = tt.opaque

			resp, err := tr.RoundTrip(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			assert.Equal(t, tt.wantRequestURI, gotRequestURI)
			assert.Equal(t, tt.wantServerHost, gotServerHost)

			require.NoError(t, activeCollectErr)
			require.Len(t, activeRM.ScopeMetrics, 1)
			activeMetric := assertMetricByName(t, activeRM.ScopeMetrics[0].Metrics, "http.client.active_requests")
			activeSum, ok := activeMetric.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			require.Len(t, activeSum.DataPoints, 1)

			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(t.Context(), &rm))
			require.Len(t, rm.ScopeMetrics, 1)

			durationMetric := assertMetricByName(t, rm.ScopeMetrics[0].Metrics, "http.client.request.duration")
			durationHist, ok := durationMetric.Data.(metricdata.Histogram[float64])
			require.True(t, ok)
			require.Len(t, durationHist.DataPoints, 1)

			bodySizeMetric := assertMetricByName(t, rm.ScopeMetrics[0].Metrics, "http.client.request.body.size")
			bodySizeHist, ok := bodySizeMetric.Data.(metricdata.Histogram[int64])
			require.True(t, ok)
			require.Len(t, bodySizeHist.DataPoints, 1)

			for _, tc := range []struct {
				name  string
				attrs attribute.Set
			}{
				{name: "http.client.active_requests", attrs: activeSum.DataPoints[0].Attributes},
				{name: "http.client.request.duration", attrs: durationHist.DataPoints[0].Attributes},
				{name: "http.client.request.body.size", attrs: bodySizeHist.DataPoints[0].Attributes},
			} {
				addrVal, hasAddr := tc.attrs.Value(semconv.ServerAddressKey)
				require.True(t, hasAddr, "%s should include server.address", tc.name)
				assert.Equal(t, tt.wantAddress, addrVal.AsString(), tc.name)

				portVal, hasPort := tc.attrs.Value(semconv.ServerPortKey)
				require.True(t, hasPort, "%s should include server.port", tc.name)
				assert.Equal(t, tt.wantPort, portVal.AsInt64(), tc.name)
			}
		})
	}
}

func TestTransportHTTPStatusErrorTypeMetricAttribute(t *testing.T) {
	ctx := t.Context()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() {
		assert.NoError(t, provider.Shutdown(ctx))
	}()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()

	r, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)

	transport := NewTransport(http.DefaultTransport, WithMeterProvider(provider))
	client := http.Client{Transport: transport}

	resp, err := client.Do(r)
	require.NoError(t, err)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	require.NoError(t, resp.Body.Close())

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	require.Len(t, rm.ScopeMetrics, 1)

	metrics := rm.ScopeMetrics[0].Metrics

	metricNames := make([]string, 0, len(metrics))
	for _, m := range metrics {
		metricNames = append(metricNames, m.Name)
	}

	require.ElementsMatch(t, []string{
		"http.client.request.duration",
	}, metricNames)

	durationMetric := assertMetricByName(t, metrics, "http.client.request.duration")

	hist, ok := durationMetric.Data.(metricdata.Histogram[float64])
	require.True(t, ok)
	require.Len(t, hist.DataPoints, 1)

	errorTypeVal, hasErrorType := hist.DataPoints[0].Attributes.Value(semconv.ErrorTypeKey)
	require.True(t, hasErrorType, "error.type attribute should be present for HTTP error status")
	assert.Equal(t, "500", errorTypeVal.AsString())
}

func assertMetricByName(t *testing.T, metrics []metricdata.Metrics, name string) metricdata.Metrics {
	t.Helper()

	for _, m := range metrics {
		if m.Name == name {
			return m
		}
	}

	require.FailNow(t, "expected metric not found", "metric: %s", name)
	return metricdata.Metrics{}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestTransportPooledBufferReuse(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(spanRecorder),
	)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	_, portStr, err := net.SplitHostPort(ts.Listener.Addr().String())
	require.NoError(t, err)
	wantPort, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	baseRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		clone := r.Clone(r.Context())
		if clone.URL.Hostname() == "example.internal" {
			tsURL, parseErr := url.Parse(ts.URL)
			if parseErr != nil {
				return nil, parseErr
			}
			clone.URL.Scheme = tsURL.Scheme
			clone.URL.Host = tsURL.Host
		}
		return http.DefaultTransport.RoundTrip(clone)
	})

	tr := NewTransport(
		baseRT,
		WithTracerProvider(provider),
	)
	client := http.Client{Transport: tr}

	type reqCase struct {
		method      string
		target      string
		wantMethod  string
		wantOrig    string
		wantPort    int64
		hasPort     bool
		wantAddress string
	}

	cases := []reqCase{
		{
			method:      http.MethodGet,
			target:      ts.URL + "/one",
			wantMethod:  "GET",
			wantPort:    int64(wantPort),
			hasPort:     true,
			wantAddress: "127.0.0.1",
		},
		{
			method:      "CUSTOM",
			target:      ts.URL + "/two",
			wantMethod:  "_OTHER",
			wantOrig:    "CUSTOM",
			wantPort:    int64(wantPort),
			hasPort:     true,
			wantAddress: "127.0.0.1",
		},
		{
			method:      http.MethodPost,
			target:      (&url.URL{Scheme: "http", Host: "example.internal", Path: "/three"}).String(),
			wantMethod:  "POST",
			hasPort:     false,
			wantAddress: "example.internal",
		},
		{
			method:      "get",
			target:      ts.URL + "/four?foo=bar",
			wantMethod:  "GET",
			wantOrig:    "get",
			wantPort:    int64(wantPort),
			hasPort:     true,
			wantAddress: "127.0.0.1",
		},
	}

	// Sequential pass with varying attribute counts (e.g. with/without
	// http.request.method_original and with/without server.port).
	for i := range 8 {
		tc := cases[i%len(cases)]
		req, err := http.NewRequestWithContext(t.Context(), tc.method, tc.target, http.NoBody)
		require.NoError(t, err)

		resp, err := client.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}

	// Concurrent pass to exercise spanStartOptionsPool under -race.
	var wg sync.WaitGroup
	const goroutines = 8
	const perGoroutine = 6
	for g := range goroutines {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for j := range perGoroutine {
				tc := cases[(g+j)%len(cases)]
				req, err := http.NewRequestWithContext(t.Context(), tc.method, tc.target, http.NoBody)
				if !assert.NoError(t, err) {
					return
				}

				resp, err := client.Do(req)
				if !assert.NoError(t, err) {
					return
				}
				assert.NoError(t, resp.Body.Close())
			}
		}(g)
	}
	wg.Wait()

	spans := spanRecorder.Ended()
	totalExpected := 8 + goroutines*perGoroutine
	require.Len(t, spans, totalExpected)

	for _, span := range spans {
		attrs := make(map[string]attribute.Value, len(span.Attributes()))
		for _, kv := range span.Attributes() {
			attrs[string(kv.Key)] = kv.Value
		}

		urlFull, ok := attrs["url.full"]
		require.True(t, ok, "url.full must be present")

		var matched *reqCase
		for i := range cases {
			if strings.HasPrefix(urlFull.AsString(), cases[i].target) {
				matched = &cases[i]
				break
			}
		}
		require.NotNil(t, matched, "unexpected url.full: %s", urlFull.AsString())

		methodAttr, ok := attrs["http.request.method"]
		require.True(t, ok, "http.request.method must be present")
		assert.Equal(t, matched.wantMethod, methodAttr.AsString())

		origAttr, hasOrig := attrs["http.request.method_original"]
		if matched.wantOrig != "" {
			require.True(t, hasOrig, "http.request.method_original must be present")
			assert.Equal(t, matched.wantOrig, origAttr.AsString())
		} else {
			assert.False(t, hasOrig, "http.request.method_original must not leak from another request")
		}

		portAttr, hasPort := attrs["server.port"]
		if matched.hasPort {
			require.True(t, hasPort, "server.port must be present")
			assert.Equal(t, matched.wantPort, portAttr.AsInt64())
		} else {
			assert.False(t, hasPort, "server.port must not leak from another request")
		}

		addrAttr, ok := attrs["server.address"]
		require.True(t, ok, "server.address must be present")
		assert.Equal(t, matched.wantAddress, addrAttr.AsString())
	}
}
