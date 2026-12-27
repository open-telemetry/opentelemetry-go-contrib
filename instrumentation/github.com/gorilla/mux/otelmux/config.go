// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelmux

import (
	"net/http"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// config is used to configure the mux middleware.
type config struct {
	TracerProvider     oteltrace.TracerProvider
	Propagators        propagation.TextMapPropagator
	spanNameFormatter  func(string, *http.Request) string
	PublicEndpoint     bool
	PublicEndpointFn   func(*http.Request) bool
	Filters            []Filter
	MeterProvider      metric.MeterProvider
	MetricAttributesFn func(*http.Request) []attribute.KeyValue
}

// Option specifies instrumentation configuration options.
type Option interface {
	apply(*config)
}

type optionFunc func(*config)

func (o optionFunc) apply(c *config) {
	o(c)
}

// Filter is a predicate used to determine whether a given [http.Request]
// should be instrumented. A Filter must return true if the request should be
// instrumented.
type Filter func(*http.Request) bool

// WithPublicEndpoint configures the middleware to link the span with an
// incoming span context. If this option is not provided, then the association
// is a child association instead of a link.
func WithPublicEndpoint() Option {
	return optionFunc(func(c *config) {
		c.PublicEndpoint = true
	})
}

// WithPublicEndpointFn runs with every request, and allows conditionally
// configuring the middleware to link the span with an incoming span context.
// If this option is not provided or returns false, then the association is a
// child association instead of a link.
// Note: [WithPublicEndpoint] takes precedence over [WithPublicEndpointFn].
func WithPublicEndpointFn(fn func(*http.Request) bool) Option {
	return optionFunc(func(c *config) {
		c.PublicEndpointFn = fn
	})
}

// WithPropagators specifies propagators to use for extracting
// information from the HTTP requests. If none are specified, global
// ones will be used.
func WithPropagators(propagators propagation.TextMapPropagator) Option {
	return optionFunc(func(cfg *config) {
		if propagators != nil {
			cfg.Propagators = propagators
		}
	})
}

// WithTracerProvider specifies a tracer provider to use for creating a tracer.
// If none is specified, the global provider is used.
func WithTracerProvider(provider oteltrace.TracerProvider) Option {
	return optionFunc(func(cfg *config) {
		if provider != nil {
			cfg.TracerProvider = provider
		}
	})
}

// WithSpanNameFormatter specifies a function to use for generating a custom span
// name. The routeName parameter is the normalized HTTP route extracted from
// [http.Request.Pattern] (if present) or the matched route's path template, or
// an empty string if unavailable.
//
// By default, or if fn is nil, span names follow OpenTelemetry HTTP semantic
// conventions: "{method} {routeName}" when routeName is non-empty, or
// "{method}" otherwise, where "{method}" is the upper-cased standard HTTP
// method or "HTTP" for unrecognized methods.
func WithSpanNameFormatter(fn func(routeName string, r *http.Request) string) Option {
	return optionFunc(func(cfg *config) {
		cfg.spanNameFormatter = fn
	})
}

// WithFilter adds a filter to the list of filters used by the middleware.
// If any filter rejects a request, the request will not be instrumented
// (neither traces nor metrics will be recorded).
// All filters must accept a request for telemetry to be recorded.
// If no filters are provided, all requests are instrumented.
// Filters are invoked for each processed request, so they should be simple and fast.
func WithFilter(f Filter) Option {
	return optionFunc(func(c *config) {
		c.Filters = append(c.Filters, f)
	})
}

// WithMeterProvider specifies a meter provider to use for creating a meter.
// If none is specified, the global provider is used.
func WithMeterProvider(provider metric.MeterProvider) Option {
	return optionFunc(func(cfg *config) {
		if provider != nil {
			cfg.MeterProvider = provider
		}
	})
}

// WithMetricAttributesFn returns an Option to set a function that maps an HTTP request to a slice of attribute.KeyValue.
// These attributes will be included in metrics for every request.
func WithMetricAttributesFn(metricAttributesFn func(r *http.Request) []attribute.KeyValue) Option {
	return optionFunc(func(c *config) {
		c.MetricAttributesFn = metricAttributesFn
	})
}
