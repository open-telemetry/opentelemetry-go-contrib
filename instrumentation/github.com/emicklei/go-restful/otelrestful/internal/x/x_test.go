// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestListFeatureEnabled(t *testing.T) {
	const envKey = "OTEL_GO_X_HTTP_METRICS_OPTIN"
	t.Setenv(envKey, "")
	if err := os.Unsetenv(envKey); err != nil {
		t.Fatal(err)
	}
	const metricA = "http.server.request.body.size"
	const metricB = "http.server.response.body.size"
	const otherMetric = "http.server.request.duration"

	tests := []struct {
		name     string
		envSet   bool
		envValue string
		query    string
		want     bool
	}{
		{
			name:   "unset environment variable",
			envSet: false,
			query:  metricA,
			want:   false,
		},
		{
			name:     "empty environment variable",
			envSet:   true,
			envValue: "",
			query:    metricA,
			want:     false,
		},
		{
			name:     "single matching value",
			envSet:   true,
			envValue: metricA,
			query:    metricA,
			want:     true,
		},
		{
			name:     "single non-matching value",
			envSet:   true,
			envValue: metricA,
			query:    metricB,
			want:     false,
		},
		{
			name:     "comma-separated list match",
			envSet:   true,
			envValue: metricA + "," + metricB,
			query:    metricB,
			want:     true,
		},
		{
			name:     "comma-separated list non-match",
			envSet:   true,
			envValue: metricA + "," + metricB,
			query:    otherMetric,
			want:     false,
		},
		{
			name:     "whitespace around comma-separated entries",
			envSet:   true,
			envValue: "  " + metricA + " ,  " + metricB + "  ",
			query:    metricB,
			want:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.envSet {
				t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", tt.envValue)
			}
			assert.Equal(t, tt.want, OptInMetrics.Enabled(tt.query))
		})
	}
}
