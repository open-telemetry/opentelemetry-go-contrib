// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package x contains support for otelrestful experimental features.
//
// This package should only be used for features defined in the specification.
// It should not be used for experiments or new project ideas.
package x

import (
	"os"
	"slices"
	"strings"
)

// OptInMetrics defines which opt-in HTTP metrics are enabled via
// OTEL_GO_X_HTTP_METRICS_OPTIN.
var OptInMetrics = listFeature{key: "OTEL_GO_X_HTTP_METRICS_OPTIN"}

type listFeature struct {
	key string
}

func (f listFeature) Enabled(value string) bool {
	return slices.ContainsFunc(strings.Split(os.Getenv(f.key), ","), func(v string) bool {
		return strings.TrimSpace(v) == value
	})
}
