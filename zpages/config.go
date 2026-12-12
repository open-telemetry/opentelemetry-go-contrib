// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package zpages

// config contains the configuration of a SpanProcessor.
type config struct {
	maxSpanNames int64
}

// newConfig returns a config configured with opts.
func newConfig(opts ...SpanProcessorOption) config {
	cfg := config{maxSpanNames: maxSpanNames}
	for _, opt := range opts {
		cfg = opt.apply(cfg)
	}
	return cfg
}

// SpanProcessorOption applies an option to a [SpanProcessor].
type SpanProcessorOption interface {
	apply(config) config
}

type optionFunc func(config) config

func (fn optionFunc) apply(cfg config) config {
	return fn(cfg)
}

// WithMaxSpanNames sets the maximum number of distinct span names a
// [SpanProcessor] retains completed span samples for. The default is 2000.
//
// Span names are not guaranteed to be low cardinality: instrumentation can
// derive them from request data. The limit bounds the memory those samples
// use. Once it is reached, admitted names are retained until
// [SpanProcessor.Shutdown] and ended spans with any other name are not
// sampled, which the tracez page reports.
//
// Values of zero or less are ignored.
func WithMaxSpanNames(n int) SpanProcessorOption {
	return optionFunc(func(cfg config) config {
		if n > 0 {
			cfg.maxSpanNames = int64(n)
		}
		return cfg
	})
}
