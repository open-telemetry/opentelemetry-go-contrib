// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelconf

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkresource "go.opentelemetry.io/otel/sdk/resource"
)

func TestSDKResource(t *testing.T) {
	t.Run("returns nil for zero value sdk", func(t *testing.T) {
		var sdk SDK
		assert.Nil(t, sdk.Resource())
	})

	t.Run("returns resource even when providers are not configured", func(t *testing.T) {
		sdk, err := NewSDK(
			WithOpenTelemetryConfiguration(OpenTelemetryConfiguration{
				Resource: &Resource{
					Attributes: []AttributeNameValue{
						{Name: "service.name", Value: "collector"},
					},
				},
			}),
		)
		assert.NoError(t, err)

		res := sdk.Resource()
		assert.NotNil(t, res)
		assert.Contains(t, res.Attributes(), attribute.String("service.name", "collector"))
	})

	t.Run("returns empty resource for disabled sdk", func(t *testing.T) {
		sdk, err := NewSDK(
			WithOpenTelemetryConfiguration(OpenTelemetryConfiguration{
				Disabled: new(true),
			}),
		)
		assert.NoError(t, err)
		assert.NotNil(t, sdk.Resource())
		assert.Empty(t, sdk.Resource().Attributes())
	})

	t.Run("returns a defensive copy", func(t *testing.T) {
		sdk, err := NewSDK(
			WithOpenTelemetryConfiguration(OpenTelemetryConfiguration{
				Resource: &Resource{
					Attributes: []AttributeNameValue{
						{Name: "service.name", Value: "collector"},
					},
				},
			}),
		)
		assert.NoError(t, err)

		res := sdk.Resource()
		assert.NotNil(t, res)

		newRes := sdkresource.NewSchemaless(attribute.String("service.name", "mutated"))
		*res = *newRes

		assert.Contains(t, res.Attributes(), attribute.String("service.name", "mutated"))
		assert.Contains(t, sdk.Resource().Attributes(), attribute.String("service.name", "collector"))
		assert.NotContains(t, sdk.Resource().Attributes(), attribute.String("service.name", "mutated"))
	})
}

func TestResourceArrayAttributesFromConfig(t *testing.T) {
	const yamlConfig = `file_format: "0.3"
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
  "file_format": "0.3",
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
			got := newResource(cfg.Resource)
			for _, want := range wantAttrs {
				gotValue, ok := got.Set().Value(want.Key)
				if assert.Truef(t, ok, "should have %q attribute", want.Key) {
					assert.Equalf(t, want.Value, gotValue, "%q attribute value mismatch", want.Key)
				}
			}
		})
	}
}
