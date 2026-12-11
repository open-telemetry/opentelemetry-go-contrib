// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otellambda

import (
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
)

// handlerSpan wraps the invocation span handed to the customer handler so
// the instrumentation can tell whether the application already classified
// the outcome itself. When it did, a returned error does not override that
// classification.
type handlerSpan struct {
	trace.Span

	mu        sync.Mutex
	statusSet bool
	httpCode  int64
}

func (s *handlerSpan) SetStatus(code codes.Code, description string) {
	s.mu.Lock()
	s.statusSet = true
	s.mu.Unlock()
	s.Span.SetStatus(code, description)
}

// SetAttributes holds the lock while forwarding to the underlying span on
// purpose, so the cached status code cannot diverge from the one the span
// ends up with when calls race.
func (s *handlerSpan) SetAttributes(kv ...attribute.KeyValue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range kv {
		if a.Key == semconv.HTTPResponseStatusCodeKey {
			s.httpCode = a.Value.AsInt64()
		}
	}
	s.Span.SetAttributes(kv...)
}

// classifiedByApplication reports whether the application already set the
// span status, or recorded an HTTP response status code below 500. HTTP
// server semantics leave 4xx server spans unset, so such a response is an
// expected outcome even when the handler returns an error (for example an
// API Gateway custom integration mapping the error to a 400).
func (s *handlerSpan) classifiedByApplication() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusSet || (s.httpCode >= 100 && s.httpCode < 500)
}
