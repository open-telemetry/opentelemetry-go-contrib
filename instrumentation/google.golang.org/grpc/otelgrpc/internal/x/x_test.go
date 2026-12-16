// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOptInMetrics(t *testing.T) {
	const key = "OTEL_GO_X_RPC_METRICS_OPTIN"
	require.Equal(t, key, OptInMetrics.Key())

	for _, tc := range []struct {
		name  string
		unset bool
		env   string
		value string
		want  bool
	}{
		{name: "unset", unset: true, value: "server.address", want: false},
		{name: "empty env", env: "", value: "server.address", want: false},
		{name: "empty value with empty env", env: "", value: "", want: false},
		{name: "empty value with non-empty env", env: "server.address,", value: "", want: false},
		{name: "listed single", env: "server.address", value: "server.address", want: true},
		{name: "listed pair first", env: "server.address,server.port", value: "server.address", want: true},
		{name: "listed pair second", env: "server.address,server.port", value: "server.port", want: true},
		{name: "spaces", env: " other , server.address , server.port ", value: "server.address", want: true},
		{name: "unlisted", env: "other", value: "server.address", want: false},
		{name: "prefix", env: "server", value: "server.address", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, tc.env)
			if tc.unset {
				require.NoError(t, os.Unsetenv(key))
			}
			assert.Equal(t, tc.want, OptInMetrics.Enabled(tc.value))
		})
	}
}
