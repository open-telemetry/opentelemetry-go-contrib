// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelconf

import (
	"strings"

	"go.opentelemetry.io/otel/propagation"

	"go.opentelemetry.io/contrib/propagators/autoprop"
)

func newPropagator(p *Propagator) (propagation.TextMapPropagator, error) {
	if p == nil {
		return propagation.NewCompositeTextMapPropagator(), nil
	}

	n := len(p.Composite)
	if n == 0 && p.CompositeList == nil {
		return propagation.NewCompositeTextMapPropagator(), nil
	}

	names := make([]string, 0, n)
	for _, propagator := range p.Composite {
		if propagator.B3 != nil {
			names = append(names, "b3")
		}
		if propagator.B3Multi != nil {
			names = append(names, "b3multi")
		}
		if propagator.Baggage != nil {
			names = append(names, "baggage")
		}
		if propagator.Jaeger != nil {
			names = append(names, "jaeger")
		}
		if propagator.Ottrace != nil {
			names = append(names, "ottrace")
		}
		if propagator.Tracecontext != nil {
			names = append(names, "tracecontext")
		}
	}

	if p.CompositeList != nil {
		for v := range strings.SplitSeq(*p.CompositeList, ",") {
			names = append(names, v)
		}
	}

	if len(names) == 0 {
		return autoprop.NewTextMapPropagator(), nil
	}

	// autoprop removes duplicates while preserving the first occurrence.
	return autoprop.TextMapPropagator(names...)
}
