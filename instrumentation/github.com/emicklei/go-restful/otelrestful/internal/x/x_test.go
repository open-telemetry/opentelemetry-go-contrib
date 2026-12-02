// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
