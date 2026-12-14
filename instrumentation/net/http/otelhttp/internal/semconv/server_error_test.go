// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package semconv

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	otelsemconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

func TestHTTPServerErrorType(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	deadlineCtx, deadlineCancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	t.Cleanup(deadlineCancel)

	tests := []struct {
		name          string
		statusCode    int
		cause         error
		wantOk        bool
		wantErrorType string
	}{
		{
			name:          "context canceled",
			statusCode:    http.StatusOK,
			cause:         canceledCtx.Err(),
			wantOk:        true,
			wantErrorType: "context_canceled",
		},
		{
			name:          "context deadline exceeded",
			statusCode:    http.StatusOK,
			cause:         deadlineCtx.Err(),
			wantOk:        true,
			wantErrorType: "context_deadline_exceeded",
		},
		{
			name:          "custom ErrorType method takes precedence",
			statusCode:    http.StatusOK,
			cause:         customTypeError("custom_type"),
			wantOk:        true,
			wantErrorType: "custom_type",
		},
		{
			name:          "wrapped custom ErrorType method takes precedence",
			statusCode:    http.StatusOK,
			cause:         fmt.Errorf("wrapped: %w", customTypeError("custom_type")),
			wantOk:        true,
			wantErrorType: "custom_type",
		},
		{
			name:          "pointer error matches HTTPClient.ErrorType",
			statusCode:    http.StatusOK,
			cause:         &net.OpError{Op: "dial"},
			wantOk:        true,
			wantErrorType: "net.OpError",
		},
		{
			name:          "standard error string matches HTTPClient.ErrorType",
			statusCode:    http.StatusOK,
			cause:         errors.New("fail"),
			wantOk:        true,
			wantErrorType: "errors.errorString",
		},
		{
			name:          "5xx fallback when cause is nil",
			statusCode:    http.StatusInternalServerError,
			cause:         nil,
			wantOk:        true,
			wantErrorType: "500",
		},
		{
			name:          "503 fallback when cause is nil",
			statusCode:    http.StatusServiceUnavailable,
			cause:         nil,
			wantOk:        true,
			wantErrorType: "503",
		},
		{
			name:       "200 with nil cause has no error type",
			statusCode: http.StatusOK,
			cause:      nil,
			wantOk:     false,
		},
		{
			name:       "404 with nil cause has no error type",
			statusCode: http.StatusNotFound,
			cause:      nil,
			wantOk:     false,
		},
		{
			name:          "cause takes precedence over 5xx status code",
			statusCode:    http.StatusInternalServerError,
			cause:         canceledCtx.Err(),
			wantOk:        true,
			wantErrorType: "context_canceled",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attr, ok := HTTPServer{}.ErrorType(tt.statusCode, tt.cause)
			assert.Equal(t, tt.wantOk, ok)
			if tt.wantOk {
				assert.Equal(t, otelsemconv.ErrorTypeKey, attr.Key)
				assert.Equal(t, tt.wantErrorType, attr.Value.AsString())
			}
		})
	}
}
