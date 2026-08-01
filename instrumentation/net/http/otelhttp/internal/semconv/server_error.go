// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package semconv

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

// ErrorType returns the cause-derived error.type, a 5xx status-code fallback,
// or false when the server request succeeded.
func (HTTPServer) ErrorType(statusCode int, cause error) (attribute.KeyValue, bool) {
	if cause != nil {
		// These low-cardinality cancellation values are intentional, not Go type
		// names or values defined by the semantic conventions. Other errors use
		// the same classification as HTTPClient.ErrorType.
		switch {
		case errors.Is(cause, context.Canceled):
			return semconv.ErrorTypeKey.String("context_canceled"), true
		case errors.Is(cause, context.DeadlineExceeded):
			return semconv.ErrorTypeKey.String("context_deadline_exceeded"), true
		default:
			return errorType(cause), true
		}
	}
	if statusCode >= http.StatusInternalServerError {
		return semconv.ErrorTypeKey.String(strconv.Itoa(statusCode)), true
	}
	return attribute.KeyValue{}, false
}
