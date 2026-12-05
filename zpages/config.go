// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package zpages

// defaultMaxSpanNames is the default maximum number of span names samples of
// ended spans are stored for. It matches the bound samplers/jaegerremote uses
// for its per-operation samplers.
const defaultMaxSpanNames = 2000

// config contains the configuration of a SpanProcessor.
type config struct {
	maxSpanNames int64
}

// newConfig returns a config configured with opts.
func newConfig(opts ...SpanProcessorOption) config {
	cfg := config{maxSpanNames: defaultMaxSpanNames}
	for _, opt := range opts {
		cfg = opt.apply(cfg)
	}
	return cfg
}

// SpanProcessorOption sets SpanProcessor option values.
type SpanProcessorOption interface {
	apply(config) config
}

type optionFunc func(config) config

func (fn optionFunc) apply(cfg config) config {
	return fn(cfg)
}

// WithMaxSpanNames sets the maximum number of distinct span names a
// [SpanProcessor] stores samples of ended spans for. The default is 2000.
//
// Span names are not guaranteed to be low cardinality: instrumentation can
// derive them from request data. The limit bounds the memory the samples use.
// Once it is reached, spans with a name that has no samples stored are still
// listed as active while they run, but are not sampled when they end, and the
// tracez page reports that the limit was reached.
//
// Values of zero or less are ignored. Raise the limit instead if samples for
// more span names are needed.
func WithMaxSpanNames(n int) SpanProcessorOption {
	return optionFunc(func(cfg config) config {
		if n > 0 {
			cfg.maxSpanNames = int64(n)
		}
		return cfg
	})
}
