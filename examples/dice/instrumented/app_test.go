// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/exporters/stdout/stdoutlog"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"

	"go.opentelemetry.io/contrib/bridges/otelslog"
)

func TestRollDiceRejectsInvalidCounts(t *testing.T) {
	handler := newHTTPHandler()
	for _, test := range []struct {
		name  string
		query string
	}{
		{name: "malformed", query: "rolls=invalid"},
		{name: "malformed encoding", query: "rolls=%zz"},
		{name: "empty", query: "rolls="},
		{name: "zero", query: "rolls=0"},
		{name: "negative", query: "rolls=-1"},
		{name: "explicit plus", query: "rolls=%2B1"},
		{name: "fraction", query: "rolls=1.5"},
		{name: "non-ASCII digit", query: "rolls=%D9%A1"},
		{name: "over limit", query: "rolls=1001"},
		{name: "overflow", query: "rolls=999999999999999999999999"},
		{name: "repeated", query: "rolls=1&rolls=1"},
		{name: "repeated with encoded key", query: "rolls=1&%72olls=2"},
		{name: "repeated with malformed encoding", query: "rolls=1&rolls=%zz"},
		{name: "malformed rolls with malformed player", query: "player=%zz&%72olls=%zz"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/rolldice?"+test.query, nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)

			if response.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d", response.Code, http.StatusBadRequest)
			}
			checkJSONError(t, response, "Parameter rolls must be an integer from 1 to 1000")
		})
	}
}

func TestRollDiceAcceptsValidCounts(t *testing.T) {
	handler := newHTTPHandler()
	for _, test := range []struct {
		name   string
		method string
		target string
		count  int
	}{
		{name: "omitted", method: http.MethodGet, target: "/rolldice", count: 1},
		{name: "omitted with malformed player", method: http.MethodGet, target: "/rolldice?player=%zz", count: 1},
		{name: "single", method: http.MethodGet, target: "/rolldice?rolls=1", count: 1},
		{name: "decoded digit and leading zeros", method: http.MethodGet, target: "/rolldice?rolls=00%31", count: 1},
		{name: "encoded rolls key", method: http.MethodGet, target: "/rolldice?%72olls=2", count: 2},
		{name: "malformed player", method: http.MethodGet, target: "/rolldice?rolls=2&player=A;B", count: 2},
		{name: "malformed unrelated value", method: http.MethodGet, target: "/rolldice?unused=%zz&rolls=2", count: 2},
		{name: "malformed unrelated key", method: http.MethodGet, target: "/rolldice?rolls=2&%zz=unused", count: 2},
		{name: "multiple with POST", method: http.MethodPost, target: "/rolldice?rolls=3", count: 3},
		{name: "upper limit", method: http.MethodGet, target: "/rolldice?rolls=1000", count: 1000},
		{name: "many leading zeros", method: http.MethodGet, target: "/rolldice?rolls=" + strings.Repeat("0", 80) + "2", count: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), test.method, test.target, nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)

			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
			}
			if got := response.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}

			results := make([]int, 1)
			if test.count == 1 {
				if err := json.Unmarshal(response.Body.Bytes(), &results[0]); err != nil {
					t.Fatalf("decode single roll: %v", err)
				}
			} else if err := json.Unmarshal(response.Body.Bytes(), &results); err != nil {
				t.Fatalf("decode multiple rolls: %v", err)
			}
			if len(results) != test.count {
				t.Fatalf("got %d rolls, want %d", len(results), test.count)
			}
			for _, roll := range results {
				if roll < 1 || roll > 6 {
					t.Errorf("roll %d is outside 1 through 6", roll)
				}
			}
		})
	}
}

func TestMethodsNotAllowed(t *testing.T) {
	var logs bytes.Buffer
	exporter, err := stdoutlog.New(stdoutlog.WithWriter(&logs))
	if err != nil {
		t.Fatal(err)
	}
	loggerProvider := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(exporter)))
	originalLogger := logger
	logger = otelslog.NewLogger(name, otelslog.WithLoggerProvider(loggerProvider))
	t.Cleanup(func() { logger = originalLogger })

	spans := tracetest.NewSpanRecorder()
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("test")
	handler := newHTTPHandler()
	for _, test := range []struct {
		method string
		target string
		allow  string
	}{
		{method: http.MethodPut, target: "/rolldice?rolls=2", allow: "GET, HEAD, POST"},
		{method: http.MethodPost, target: "/fail", allow: "GET, HEAD"},
	} {
		t.Run(test.method+" "+test.target, func(t *testing.T) {
			logs.Reset()
			spans.Reset()
			ctx, parent := tracer.Start(t.Context(), "parent")
			defer parent.End()
			request := httptest.NewRequestWithContext(ctx, test.method, test.target, nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)

			if response.Code != http.StatusMethodNotAllowed {
				t.Errorf("status = %d, want %d", response.Code, http.StatusMethodNotAllowed)
			}
			if got := response.Header().Get("Allow"); got != test.allow {
				t.Errorf("Allow = %q, want %q", got, test.allow)
			}
			wantMessage := http.StatusText(http.StatusMethodNotAllowed)
			checkJSONError(t, response, wantMessage)

			var record struct {
				SeverityText string
				Body         string
				SpanID       string
			}
			if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
				t.Fatalf("decode warning log: %v", err)
			}
			if record.SeverityText != "WARN" || record.Body != wantMessage {
				t.Errorf("log = %s %q, want WARN %q", record.SeverityText, record.Body, wantMessage)
			}
			ended := spans.Ended()
			if len(ended) != 1 {
				t.Fatalf("recorded %d spans, want one server span", len(ended))
			}
			if want := ended[0].SpanContext().SpanID().String(); record.SpanID != want {
				t.Errorf("log span ID = %q, want server span ID %q", record.SpanID, want)
			}
		})
	}
}

func checkJSONError(t *testing.T, response *httptest.ResponseRecorder, wantMessage string) {
	t.Helper()

	if got := response.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	var body map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if body["status"] != "error" || body["message"] != wantMessage {
		t.Errorf("body = %v, want error with message %q", body, wantMessage)
	}
}

func TestSimulatedFailure(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	ctx, parent := provider.Tracer("test").Start(t.Context(), "parent")
	defer parent.End()

	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/fail", nil)
	response := httptest.NewRecorder()

	newHTTPHandler().ServeHTTP(response, request)

	if response.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", response.Code, http.StatusInternalServerError)
	}
	if response.Body.Len() != 0 {
		t.Errorf("body = %q, want an empty response", response.Body.String())
	}
	for _, span := range recorder.Ended() {
		if span.Parent().SpanID() != parent.SpanContext().SpanID() {
			continue
		}
		if !slices.Contains(span.Attributes(), semconv.HTTPRoute("/fail")) {
			t.Errorf("server span attributes = %v, want http.route=/fail", span.Attributes())
		}
		return
	}
	t.Error("server span was not recorded")
}
