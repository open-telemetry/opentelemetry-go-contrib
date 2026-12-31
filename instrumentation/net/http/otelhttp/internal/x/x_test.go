// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOptInMetrics(t *testing.T) {
	const key = "OTEL_GO_X_HTTP_METRICS_OPTIN"
	require.Equal(t, key, OptInMetrics.Key())

	for _, tc := range []struct {
		name  string
		value string
		want  bool
	}{
		{name: "listed", value: "http.client.active_requests", want: true},
		{name: "spaces", value: " other , http.client.active_requests ", want: true},
		{name: "unlisted", value: "other", want: false},
		{name: "prefix", value: "http.client", want: false},
		{name: "empty", value: "", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, tc.value)
			assert.Equal(t, tc.want, OptInMetrics.Enabled("http.client.active_requests"))
		})
	}

	t.Run("open_connections token matrix", func(t *testing.T) {
		const target = "http.client.open_connections"
		for _, tc := range []struct {
			name       string
			value      string
			wantOpen   bool
			wantActive bool
		}{
			{name: "exact", value: "http.client.open_connections", wantOpen: true, wantActive: false},
			{name: "both with whitespace empty dup unknown", value: " , unknown , http.client.active_requests , http.client.open_connections , http.client.open_connections , ", wantOpen: true, wantActive: true},
			{name: "uppercase rejected", value: "HTTP.CLIENT.OPEN_CONNECTIONS", wantOpen: false, wantActive: false},
			{name: "prefix rejected", value: "http.client.open", wantOpen: false, wantActive: false},
			{name: "suffix rejected", value: "client.open_connections", wantOpen: false, wantActive: false},
			{name: "empty", value: "", wantOpen: false, wantActive: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(key, tc.value)
				assert.Equal(t, tc.wantOpen, OptInMetrics.Enabled(target))
				assert.Equal(t, tc.wantActive, OptInMetrics.Enabled("http.client.active_requests"))
			})
		}
	})
}

func TestOptInMetricAttributes(t *testing.T) {
	const key = "OTEL_GO_X_HTTP_METRIC_ATTRIBUTES_OPTIN"
	require.Equal(t, key, OptInMetricAttributes.Key())

	for _, tc := range []struct {
		name  string
		value string
		want  bool
	}{
		{name: "listed", value: "url.scheme", want: true},
		{name: "spaces", value: " other , url.scheme ", want: true},
		{name: "unlisted", value: "other", want: false},
		{name: "prefix", value: "url", want: false},
		{name: "empty", value: "", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, tc.value)
			assert.Equal(t, tc.want, OptInMetricAttributes.Enabled("url.scheme"))
		})
	}
}
