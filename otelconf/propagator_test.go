// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelconf

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

func TestPropagator(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *Propagator
		want    []string
		wantErr bool
		errMsg  string
	}{
		{
			name:    "nil propagator config",
			cfg:     nil,
			want:    []string{},
			wantErr: false,
		},
		{
			name: "valid tracecontext",
			cfg: &Propagator{
				Composite: []TextMapPropagator{
					{
						Tracecontext: TraceContextPropagator{},
					},
				},
			},
			want:    []string{"traceparent", "tracestate"},
			wantErr: false,
		},
		{
			name: "valid baggage",
			cfg: &Propagator{
				Composite: []TextMapPropagator{
					{
						Baggage: BaggagePropagator{},
					},
				},
			},
			want:    []string{"baggage"},
			wantErr: false,
		},
		{
			name: "valid b3",
			cfg: &Propagator{
				Composite: []TextMapPropagator{
					{
						B3: B3Propagator{},
					},
				},
			},
			want:    []string{"b3"},
			wantErr: false,
		},
		{
			name: "valid b3multi",
			cfg: &Propagator{
				Composite: []TextMapPropagator{
					{
						B3Multi: B3MultiPropagator{},
					},
				},
			},
			want:    []string{"x-b3-traceid", "x-b3-spanid", "x-b3-sampled", "x-b3-flags"},
			wantErr: false,
		},
		{
			name: "valid jaeger",
			cfg: &Propagator{
				Composite: []TextMapPropagator{
					{
						Jaeger: JaegerPropagator{},
					},
				},
			},
			want:    []string{"uber-trace-id"},
			wantErr: false,
		},
		{
			name: "valid ottrace",
			cfg: &Propagator{
				Composite: []TextMapPropagator{
					{
						Ottrace: OpenTracingPropagator{},
					},
				},
			},
			want:    []string{"ot-tracer-traceid", "ot-tracer-spanid", "ot-tracer-sampled"},
			wantErr: false,
		},
		{
			name: "multiple propagators",
			cfg: &Propagator{
				Composite: []TextMapPropagator{
					{
						Tracecontext: TraceContextPropagator{},
					},
					{
						Baggage: BaggagePropagator{},
					},
					{
						B3: B3Propagator{},
					},
				},
			},
			want:    []string{"tracestate", "baggage", "b3", "traceparent"},
			wantErr: false,
		},
		{
			name: "empty composite",
			cfg: &Propagator{
				Composite: []TextMapPropagator{
					{},
				},
			},
			want:    []string{"tracestate", "baggage", "traceparent"},
			wantErr: false,
		},
		{
			name: "multiple propagators via composite_list",
			cfg: &Propagator{
				CompositeList: new("tracecontext,baggage,b3"),
			},
			want:    []string{"tracestate", "baggage", "b3", "traceparent"},
			wantErr: false,
		},
		{
			name: "valid xray",
			cfg: &Propagator{
				CompositeList: new("xray"),
			},
			want:    []string{"X-Amzn-Trace-Id"},
			wantErr: false,
		},
		{
			name: "empty propagator name",
			cfg: &Propagator{
				CompositeList: new(""),
			},
			want:    []string{},
			wantErr: true,
			errMsg:  "unknown propagator",
		},
		{
			name: "unsupported propagator",
			cfg: &Propagator{
				CompositeList: new("random-garbage,baggage,b3"),
			},
			want:    []string{},
			wantErr: true,
			errMsg:  "unknown propagator",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := newPropagator(tt.cfg)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.errMsg)
				return
			}
			assert.NoError(t, err)
			slices.Sort(tt.want)
			gotFields := got.Fields()
			slices.Sort(gotFields)
			assert.Equal(t, tt.want, gotFields)
		})
	}
}

func TestPropagatorExtractOrder(t *testing.T) {
	// The last matching propagator supplies the parent span. A duplicate
	// in composite_list must not move the first propagator to the end.
	headers := propagation.MapCarrier{
		"traceparent": "00-11111111111111111111111111111111-1111111111111111-00",
		"b3":          "22222222222222222222222222222222-2222222222222222-1",
	}
	for _, tt := range []struct {
		first TextMapPropagator
		list  string
		want  string
	}{
		{TextMapPropagator{Tracecontext: TraceContextPropagator{}}, "b3,tracecontext", "2222222222222222"},
		{TextMapPropagator{B3: B3Propagator{}}, "tracecontext,b3", "1111111111111111"},
	} {
		t.Run(tt.list, func(t *testing.T) {
			p, err := newPropagator(&Propagator{
				Composite:     []TextMapPropagator{tt.first},
				CompositeList: &tt.list,
			})
			require.NoError(t, err)
			sc := trace.SpanContextFromContext(p.Extract(t.Context(), headers))
			assert.Equal(t, tt.want, sc.SpanID().String())
		})
	}
}
