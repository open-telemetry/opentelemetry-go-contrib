// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otellambda

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// orderedSpan records the last status code forwarded to it. The first call
// carrying slowCode is held back until another call has been forwarded, which
// forces the interleaving where the two callers reach the underlying span in
// the opposite order to the one in which they updated the cache.
type orderedSpan struct {
	trace.Span

	slowCode int64
	forward  chan struct{}

	mu   sync.Mutex
	last int64
}

func (s *orderedSpan) SetAttributes(kv ...attribute.KeyValue) {
	for _, a := range kv {
		if a.Key != semconv.HTTPResponseStatusCodeKey {
			continue
		}
		code := a.Value.AsInt64()
		if code == s.slowCode {
			select {
			case <-s.forward:
			case <-time.After(100 * time.Millisecond):
			}
		}
		s.mu.Lock()
		s.last = code
		s.mu.Unlock()
		if code != s.slowCode {
			close(s.forward)
		}
	}
}

// TestHandlerSpanConcurrentSetAttributes checks that the cached status code
// matches the value the underlying span ends up with when SetAttributes is
// called concurrently with different codes.
func TestHandlerSpanConcurrentSetAttributes(t *testing.T) {
	_, noopSpan := noop.NewTracerProvider().Tracer("test").Start(context.Background(), "invoke")
	inner := &orderedSpan{Span: noopSpan, slowCode: 400, forward: make(chan struct{})}
	hs := &handlerSpan{Span: inner}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		hs.SetAttributes(semconv.HTTPResponseStatusCode(400))
	}()
	go func() {
		defer wg.Done()
		// Give the 400 call a head start so it is the one held back.
		time.Sleep(20 * time.Millisecond)
		hs.SetAttributes(semconv.HTTPResponseStatusCode(500))
	}()
	wg.Wait()

	inner.mu.Lock()
	forwarded := inner.last
	inner.mu.Unlock()
	hs.mu.Lock()
	cached := hs.httpCode
	hs.mu.Unlock()

	assert.Equal(t, forwarded, cached, "cached status code diverged from the span")
	assert.Equal(t, cached >= 500, !hs.classifiedByApplication())
}
