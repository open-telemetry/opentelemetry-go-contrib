// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package endpointurl

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWithScheme(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want string
	}{
		{in: "localhost:4318", want: "https://localhost:4318"},
		{in: "127.0.0.1:4318", want: "https://127.0.0.1:4318"},
		{in: "[::1]:4318", want: "https://[::1]:4318"},
		{in: "collector:4318/v1/traces", want: "https://collector:4318/v1/traces"},
		{in: "http://localhost:4318", want: "http://localhost:4318"},
		{in: "https://localhost", want: "https://localhost"},
		{in: "grpc://localhost:4318", want: "grpc://localhost:4318"},
		{in: "localhost", want: "localhost"},
		{in: "localhost:port", want: "localhost:port"},
		{in: "/v1/traces", want: "/v1/traces"},
		{in: "http:/missing-slash", want: "http:/missing-slash"},
		{in: "", want: ""},
	} {
		t.Run(tt.in, func(t *testing.T) {
			assert.Equal(t, tt.want, WithScheme(tt.in))
		})
	}
}
