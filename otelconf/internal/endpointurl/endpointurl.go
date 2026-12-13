// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package endpointurl normalizes configured exporter endpoints.
package endpointurl

import "net/url"

// WithScheme returns endpoint with "https://" in front of it if it is a host
// and port without a scheme, optionally followed by a path, such as
// "localhost:4318". Any other endpoint is returned unchanged.
func WithScheme(endpoint string) string {
	// url.ParseRequestURI reads "localhost:4318" as scheme "localhost" with no
	// host, and rejects "127.0.0.1:4318".
	if u, err := url.ParseRequestURI(endpoint); err == nil && u.Host != "" {
		return endpoint
	}
	withScheme := "https://" + endpoint
	u, err := url.ParseRequestURI(withScheme)
	if err != nil || u.Hostname() == "" || u.Port() == "" {
		return endpoint
	}
	return withScheme
}
