// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"slices"
	"testing"

	"github.com/go-viper/mapstructure/v2"
	"github.com/stretchr/testify/assert"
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
		{
			name: "unsupported ottrace additional property",
			cfg: &Propagator{
				Composite: []TextMapPropagator{
					{
						AdditionalProperties: map[string]any{
							"ottrace": map[string]any{},
						},
					},
				},
			},
			wantErr: true,
			errMsg:  "ottrace propagator is no longer supported",
		},
		{
			name: "unsupported ottrace additional property with null value",
			cfg: &Propagator{
				Composite: []TextMapPropagator{
					{
						AdditionalProperties: map[string]any{
							"ottrace": nil,
						},
					},
				},
			},
			wantErr: true,
			errMsg:  "ottrace propagator is no longer supported",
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

func TestPropagatorMapstructureRejectsOTTrace(t *testing.T) {
	tests := []struct {
		name string
		key  string
	}{
		{name: "lowercase", key: "ottrace"},
		{name: "uppercase", key: "OTTRACE"},
		{name: "mixed case", key: "OtTrace"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := map[string]any{
				"composite": []any{
					map[string]any{
						tt.key: map[string]any{},
					},
				},
			}

			var cfg Propagator
			err := mapstructure.Decode(input, &cfg)
			assert.NoError(t, err)

			_, err = newPropagator(&cfg)
			assert.ErrorContains(t, err, "ottrace propagator is no longer supported")
		})
	}
}

func TestPropagatorOTTraceIsUnknown(t *testing.T) {
	_, err := newPropagator(&Propagator{
		CompositeList: new("ottrace"),
	})
	assert.ErrorContains(t, err, "unknown propagator")
}
