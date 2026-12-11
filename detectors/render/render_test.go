// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package render

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

func clearRenderEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"RENDER_SERVICE_ID", "RENDER_SERVICE_NAME", "RENDER_GIT_COMMIT"} {
		t.Setenv(k, "")
	}
}

func setRenderEnv(t *testing.T) {
	t.Helper()
	t.Setenv("RENDER_SERVICE_ID", "srv-1")
	t.Setenv("RENDER_SERVICE_NAME", "web")
	t.Setenv("RENDER_GIT_COMMIT", "abc123")
}

func TestDetect(t *testing.T) {
	full := map[string]string{
		"RENDER_SERVICE_ID":   "srv-1",
		"RENDER_SERVICE_NAME": "web",
		"RENDER_GIT_COMMIT":   "abc123",
	}
	tests := []struct {
		name string
		env  map[string]string
		opts []Option
		want []attribute.KeyValue
	}{
		{name: "not on render"},
		{
			name: "all variables",
			env:  full,
			want: []attribute.KeyValue{
				cloudProviderRender,
				semconv.ServiceName("web"),
				semconv.ServiceVersion("abc123"),
			},
		},
		{
			name: "service id only",
			env:  map[string]string{"RENDER_SERVICE_ID": "srv-1"},
			want: []attribute.KeyValue{
				cloudProviderRender,
				semconv.ServiceName("srv-1"),
			},
		},
		{
			name: "attribute filter",
			env:  full,
			opts: []Option{WithAttributeFilter(func(kv attribute.KeyValue) bool {
				return kv.Key == semconv.ServiceVersionKey
			})},
			want: []attribute.KeyValue{semconv.ServiceVersion("abc123")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearRenderEnv(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			res, err := NewResourceDetector(tt.opts...).Detect(t.Context())
			require.NoError(t, err)
			if tt.want == nil {
				assert.Equal(t, resource.Empty(), res)
				return
			}
			assert.Equal(t, resource.NewWithAttributes(semconv.SchemaURL, tt.want...), res)
		})
	}
}

func TestDetectIgnoresEmptyValues(t *testing.T) {
	clearRenderEnv(t)
	res, err := NewResourceDetector().Detect(t.Context())
	require.NoError(t, err)
	assert.Equal(t, resource.Empty(), res)

	t.Setenv("RENDER_SERVICE_ID", "srv-1")
	res, err = NewResourceDetector().Detect(t.Context())
	require.NoError(t, err)
	want := resource.NewWithAttributes(semconv.SchemaURL, cloudProviderRender, semconv.ServiceName("srv-1"))
	assert.Equal(t, want, res)
}

// TestComposition_MergeWithDefault guards against schema URL drift between this
// detector and the SDK. [resource.Merge] reports [resource.ErrSchemaURLConflict]
// and drops the schema URL when the two disagree.
func TestComposition_MergeWithDefault(t *testing.T) {
	setRenderEnv(t)

	detected, err := NewResourceDetector().Detect(t.Context())
	require.NoError(t, err)

	merged, err := resource.Merge(resource.Default(), detected)
	require.NoError(t, err)
	assert.NotErrorIs(t, err, resource.ErrSchemaURLConflict)
	assert.Equal(t, resource.Default().SchemaURL(), merged.SchemaURL())
}

// TestComposition_WithCoreDetectors asserts this detector composes with the
// detectors built into the SDK.
func TestComposition_WithCoreDetectors(t *testing.T) {
	setRenderEnv(t)

	res, err := resource.New(t.Context(),
		resource.WithDetectors(NewResourceDetector()),
		resource.WithHost(),
		resource.WithOS(),
		resource.WithProcessPID(),
		resource.WithTelemetrySDK(),
	)
	require.NoError(t, err)
	assert.Equal(t, resource.Default().SchemaURL(), res.SchemaURL())
}
