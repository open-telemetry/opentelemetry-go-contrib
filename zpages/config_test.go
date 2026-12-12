// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package zpages

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestNewConfig(t *testing.T) {
	tests := []struct {
		name     string
		opts     []SpanProcessorOption
		expected int64
	}{
		{
			name:     "default",
			expected: maxSpanNames,
		},
		{
			name:     "lower limit",
			opts:     []SpanProcessorOption{WithMaxSpanNames(5)},
			expected: 5,
		},
		{
			name:     "higher limit",
			opts:     []SpanProcessorOption{WithMaxSpanNames(10_000)},
			expected: 10_000,
		},
		{
			name:     "last option wins",
			opts:     []SpanProcessorOption{WithMaxSpanNames(5), WithMaxSpanNames(7)},
			expected: 7,
		},
		{
			name:     "zero is ignored",
			opts:     []SpanProcessorOption{WithMaxSpanNames(0)},
			expected: maxSpanNames,
		},
		{
			name:     "negative is ignored",
			opts:     []SpanProcessorOption{WithMaxSpanNames(-1)},
			expected: maxSpanNames,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, test.expected, newConfig(test.opts...).maxSpanNames)
			assert.Equal(t, test.expected, NewSpanProcessor(test.opts...).retentionStatus().maxSpanNames)
		})
	}
}

func TestSpanProcessorZeroValueSpanNameLimit(t *testing.T) {
	// A zero-value SpanProcessor has no options applied and must fall back to
	// the default limit rather than retaining samples for no span names at all.
	var zsp SpanProcessor
	zsp.OnEnd(&testSpan{
		name:      "zero-value-span",
		startTime: time.Unix(10, 0),
		endTime:   time.Unix(10, int64(time.Millisecond)),
		status:    sdktrace.Status{Code: codes.Ok},
	})
	assert.Equal(t, 1, totalLatencySamples(&zsp, "zero-value-span"))
	assert.Equal(t, int64(maxSpanNames), zsp.retentionStatus().maxSpanNames)
}
