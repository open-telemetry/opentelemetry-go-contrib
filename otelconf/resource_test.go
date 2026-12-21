// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelconf

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

func TestNewResource(t *testing.T) {
	tests := []struct {
		name          string
		config        *Resource
		wantSchemaURL string
		wantAttrs     []attribute.KeyValue
		wantErrT      error
	}{
		{
			name:          "no-resource-configuration",
			wantSchemaURL: resource.Default().SchemaURL(),
		},
		{
			name:          "resource-no-attributes",
			config:        &Resource{},
			wantSchemaURL: "",
		},
		{
			name: "resource-with-schema",
			config: &Resource{
				SchemaUrl: new(semconv.SchemaURL),
			},
			wantSchemaURL: semconv.SchemaURL,
		},
		{
			name: "resource-with-attributes",
			config: &Resource{
				Attributes: []AttributeNameValue{
					{Name: string(semconv.ServiceNameKey), Value: "service-a"},
				},
			},
			wantSchemaURL: "",
			wantAttrs:     []attribute.KeyValue{semconv.ServiceName("service-a")},
		},
		{
			name: "resource-with-attributes-and-schema",
			config: &Resource{
				Attributes: []AttributeNameValue{
					{Name: string(semconv.ServiceNameKey), Value: "service-a"},
				},
				SchemaUrl: new(semconv.SchemaURL),
			},
			wantSchemaURL: semconv.SchemaURL,
			wantAttrs:     []attribute.KeyValue{semconv.ServiceName("service-a")},
		},
		{
			name: "resource-with-array-attributes",
			config: &Resource{
				Attributes: []AttributeNameValue{
					{Name: "str-arr", Value: []any{"a", "b"}},
					{Name: "int-arr", Value: []any{1, 2}},
				},
			},
			wantSchemaURL: "",
			wantAttrs: []attribute.KeyValue{
				attribute.StringSlice("str-arr", []string{"a", "b"}),
				attribute.Int64Slice("int-arr", []int64{1, 2}),
			},
		},
		{
			name: "resource-with-additional-attributes-and-schema",
			config: &Resource{
				Attributes: []AttributeNameValue{
					{Name: string(semconv.ServiceNameKey), Value: "service-a"},
					{Name: "attr-bool", Value: true},
				},
				SchemaUrl: new(semconv.SchemaURL),
			},
			wantSchemaURL: semconv.SchemaURL,
			wantAttrs: []attribute.KeyValue{
				semconv.ServiceName("service-a"),
				attribute.Bool("attr-bool", true),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := newResource(t.Context(), tt.config)
			require.ErrorIs(t, err, tt.wantErrT)

			assert.Equal(t, tt.wantSchemaURL, got.SchemaURL())
			assert.Truef(t, got.Set().HasValue(semconv.ServiceNameKey), "should have %q attribute", semconv.ServiceNameKey)
			assert.Truef(t, got.Set().HasValue(semconv.TelemetrySDKNameKey), "should have %q attribute", semconv.TelemetrySDKNameKey)
			assert.Truef(t, got.Set().HasValue(semconv.TelemetrySDKLanguageKey), "should have %q attribute", semconv.TelemetrySDKLanguageKey)
			assert.Truef(t, got.Set().HasValue(semconv.TelemetrySDKVersionKey), "should have %q attribute", semconv.TelemetrySDKVersionKey)
			for _, want := range tt.wantAttrs {
				gotValue, ok := got.Set().Value(want.Key)
				if assert.Truef(t, ok, "should have %q attribute", want.Key) {
					assert.Equalf(t, want.Value, gotValue, "%q attribute value mismatch", want.Key)
				}
			}
		})
	}
}

func TestNewResourceUsesContext(t *testing.T) {
	wantCtx := context.WithValue(t.Context(), ctxKey{}, "resource")
	want := resource.NewSchemaless(attribute.String("from", "builder"))
	got, err := newResourceWithBuilder(wantCtx, &Resource{}, func(ctx context.Context, _ ...resource.Option) (*resource.Resource, error) {
		assert.Same(t, wantCtx, ctx)
		return want, nil
	})
	require.NoError(t, err)
	assert.Same(t, want, got)
}

type ctxKey struct{}

func TestNewResourceArrayAttributesFromConfig(t *testing.T) {
	const yamlConfig = `file_format: "1.0"
resource:
  attributes:
    - name: empty_bool_array
      type: bool_array
      value: []
    - name: empty_int_array
      type: int_array
      value: []
    - name: empty_double_array
      type: double_array
      value: []
    - name: empty_string_array
      type: string_array
      value: []
    - name: double_array_ints
      type: double_array
      value: [1, 2]
    - name: double_array_mixed
      type: double_array
      value: [1, 2.5]
`
	const jsonConfig = `{
  "file_format": "1.0",
  "resource": {
    "attributes": [
      {"name": "empty_bool_array", "type": "bool_array", "value": []},
      {"name": "empty_int_array", "type": "int_array", "value": []},
      {"name": "empty_double_array", "type": "double_array", "value": []},
      {"name": "empty_string_array", "type": "string_array", "value": []},
      {"name": "double_array_ints", "type": "double_array", "value": [1, 2]},
      {"name": "double_array_mixed", "type": "double_array", "value": [1, 2.5]}
    ]
  }
}`
	wantAttrs := []attribute.KeyValue{
		attribute.BoolSlice("empty_bool_array", []bool{}),
		attribute.Int64Slice("empty_int_array", []int64{}),
		attribute.Float64Slice("empty_double_array", []float64{}),
		attribute.StringSlice("empty_string_array", []string{}),
		attribute.Float64Slice("double_array_ints", []float64{1, 2}),
		attribute.Float64Slice("double_array_mixed", []float64{1, 2.5}),
	}
	for name, parse := range map[string]func(*testing.T) *OpenTelemetryConfiguration{
		"yaml": func(t *testing.T) *OpenTelemetryConfiguration {
			cfg, err := ParseYAML([]byte(yamlConfig))
			require.NoError(t, err)
			return cfg
		},
		"json": func(t *testing.T) *OpenTelemetryConfiguration {
			var cfg OpenTelemetryConfiguration
			require.NoError(t, json.Unmarshal([]byte(jsonConfig), &cfg))
			return &cfg
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := parse(t)
			require.NotNil(t, cfg.Resource)
			got, err := newResource(t.Context(), cfg.Resource)
			require.NoError(t, err)
			for _, want := range wantAttrs {
				gotValue, ok := got.Set().Value(want.Key)
				if assert.Truef(t, ok, "should have %q attribute", want.Key) {
					assert.Equalf(t, want.Value, gotValue, "%q attribute value mismatch", want.Key)
				}
			}
		})
	}
}
