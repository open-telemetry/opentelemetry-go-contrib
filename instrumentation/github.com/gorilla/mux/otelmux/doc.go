// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package otelmux instruments the github.com/gorilla/mux package.
//
// It provides tracing and metrics instrumentation for incoming HTTP requests
// handled by github.com/gorilla/mux. Use [Middleware] to instrument a
// [mux.Router].
package otelmux
