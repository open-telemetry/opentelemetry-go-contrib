// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otellambda

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

// TestHandlerSpanConcurrentSetAttributes calls SetAttributes with different
// status codes from many goroutines and checks that the classification
// matches the status code the recording span ended up with.
func TestHandlerSpanConcurrentSetAttributes(t *testing.T) {
	for range 50 {
		sr := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
		_, span := tp.Tracer("test").Start(t.Context(), "invoke")
		hs := &handlerSpan{Span: span}

		var wg sync.WaitGroup
		for _, code := range []int{200, 400, 404, 500, 502, 503} {
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					hs.SetAttributes(semconv.HTTPResponseStatusCode(code))
				}()
			}
		}
		wg.Wait()
		hs.End()

		ended := sr.Ended()
		require.Len(t, ended, 1)
		var got int64
		for _, a := range ended[0].Attributes() {
			if a.Key == semconv.HTTPResponseStatusCodeKey {
				got = a.Value.AsInt64()
			}
		}
		assert.Equal(t, got < 500, hs.classifiedByApplication())
	}
}
