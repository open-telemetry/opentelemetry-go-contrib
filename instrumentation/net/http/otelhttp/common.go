// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelhttp

import (
	"net/http"

	otelsemconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
)

// Filter is a predicate used to determine whether an HTTP request should be
// instrumented. It must return true if the request should be instrumented.
type Filter func(*http.Request) bool

// tracerOptions is built once because newTracer is called for every request
// when no TracerProvider is configured.
var tracerOptions = []trace.TracerOption{
	trace.WithInstrumentationVersion(Version),
	trace.WithSchemaURL(otelsemconv.SchemaURL),
}

func newTracer(tp trace.TracerProvider) trace.Tracer {
	return tp.Tracer(ScopeName, tracerOptions...)
}
