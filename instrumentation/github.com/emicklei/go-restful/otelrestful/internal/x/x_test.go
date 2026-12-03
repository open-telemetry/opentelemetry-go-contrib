// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListFeatureEnabled(t *testing.T) {
	const envKey = "OTEL_GO_X_HTTP_METRICS_OPTIN"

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
				t.Setenv(envKey, tt.envValue)
			} else {
				t.Setenv(envKey, "")
				if err := os.Unsetenv(envKey); err != nil {
					t.Fatal(err)
				}
			}

			assert.Equal(t, tt.want, OptInMetrics.Enabled(tt.query))
		})
	}
}

func TestOptInSpanAttributes(t *testing.T) {
	const key = "OTEL_GO_X_HTTP_SPAN_ATTRIBUTES_OPTIN"
	require.Equal(t, key, OptInSpanAttributes.Key())

	for _, tc := range []struct {
		name  string
		value string
		query string
		want  bool
	}{
		{name: "listed", value: "http.response.body.size", query: "http.response.body.size", want: true},
		{name: "spaces", value: " other , http.response.body.size ", query: "http.response.body.size", want: true},
		{name: "unlisted", value: "other", query: "http.response.body.size", want: false},
		{name: "prefix", value: "http.response.body", query: "http.response.body.size", want: false},
		{name: "superstring", value: "http.response.body.size.extra", query: "http.response.body.size", want: false},
		{name: "case mismatch", value: "HTTP.RESPONSE.BODY.SIZE", query: "http.response.body.size", want: false},
		{name: "empty env", value: "", query: "http.response.body.size", want: false},
		{name: "empty query", value: "", query: "", want: false},
		{name: "trailing comma empty query", value: "http.response.body.size,", query: "", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, tc.value)
			assert.Equal(t, tc.want, OptInSpanAttributes.Enabled(tc.query))
		})
	}
}
