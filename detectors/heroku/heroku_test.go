// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package heroku

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

var allEnvVars = []string{
	appIDEnvVar, appNameEnvVar, dynoIDEnvVar,
	releaseCreatedAtEnvVar, releaseVersionEnvVar, slugCommitEnvVar,
}

// setEnv clears every Heroku variable, then sets the given ones.
func setEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, k := range allEnvVars {
		t.Setenv(k, env[k])
	}
}

func setHerokuEnv(t *testing.T) {
	setEnv(t, map[string]string{
		appIDEnvVar:            "app-id",
		appNameEnvVar:          "app-name",
		dynoIDEnvVar:           "dyno-id",
		releaseCreatedAtEnvVar: "2015-04-02T18:00:42Z",
		releaseVersionEnvVar:   "v42",
		slugCommitEnvVar:       "2c3a0b24069af49b3de35b8e8c26765c1dba9ff0",
	})
}

func TestDetect(t *testing.T) {
	setHerokuEnv(t)

	res, err := NewResourceDetector().Detect(t.Context())
	require.NoError(t, err)

	want := resource.NewWithAttributes(semconv.SchemaURL,
		semconv.CloudProviderHeroku,
		semconv.HerokuAppID("app-id"),
		semconv.ServiceInstanceID("dyno-id"),
		semconv.ServiceName("app-name"),
		semconv.ServiceVersion("v42"),
		semconv.HerokuReleaseCreationTimestamp("2015-04-02T18:00:42Z"),
		semconv.HerokuReleaseCommit("2c3a0b24069af49b3de35b8e8c26765c1dba9ff0"),
	)
	assert.Equal(t, want, res)
}

func TestDetect_NotOnHeroku(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"unset": {},
		"empty": {appIDEnvVar: "", dynoIDEnvVar: ""},
		// Optional variables alone do not mean the process runs on Heroku.
		"optional only": {appNameEnvVar: "app-name", releaseVersionEnvVar: "v42"},
	} {
		t.Run(name, func(t *testing.T) {
			setEnv(t, env)

			res, err := NewResourceDetector().Detect(t.Context())
			require.NoError(t, err)
			assert.Equal(t, resource.Empty(), res)
		})
	}
}

func TestDetect_Partial(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want []attribute.KeyValue
	}{
		{
			name: "missing dyno id",
			env:  map[string]string{appIDEnvVar: "app-id", appNameEnvVar: "app-name"},
			want: []attribute.KeyValue{
				semconv.CloudProviderHeroku,
				semconv.HerokuAppID("app-id"),
				semconv.ServiceName("app-name"),
			},
		},
		{
			name: "missing app id",
			env:  map[string]string{dynoIDEnvVar: "dyno-id"},
			want: []attribute.KeyValue{
				semconv.CloudProviderHeroku,
				semconv.ServiceInstanceID("dyno-id"),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setEnv(t, tt.env)

			res, err := NewResourceDetector().Detect(t.Context())
			assert.ErrorIs(t, err, resource.ErrPartialResource)
			assert.Equal(t, resource.NewWithAttributes(semconv.SchemaURL, tt.want...), res)
		})
	}
}

func TestDetect_OptionalMissing(t *testing.T) {
	setEnv(t, map[string]string{appIDEnvVar: "app-id", dynoIDEnvVar: "dyno-id"})

	res, err := NewResourceDetector().Detect(t.Context())
	require.NoError(t, err)

	want := resource.NewWithAttributes(semconv.SchemaURL,
		semconv.CloudProviderHeroku,
		semconv.HerokuAppID("app-id"),
		semconv.ServiceInstanceID("dyno-id"),
	)
	assert.Equal(t, want, res)
}

func TestWithAttributeFilter(t *testing.T) {
	setHerokuEnv(t)

	filter := func(kv attribute.KeyValue) bool {
		return kv.Key == semconv.CloudProviderKey || kv.Key == semconv.ServiceNameKey
	}
	res, err := NewResourceDetector(WithAttributeFilter(filter)).Detect(t.Context())
	require.NoError(t, err)

	want := resource.NewWithAttributes(semconv.SchemaURL,
		semconv.CloudProviderHeroku,
		semconv.ServiceName("app-name"),
	)
	assert.Equal(t, want, res)
}

// TestComposition_MergeWithDefault guards against schema URL drift between this
// detector and the SDK. [resource.Merge] reports [resource.ErrSchemaURLConflict]
// and drops the schema URL when the two disagree, so this fails as soon as the
// semconv version here and the one behind [resource.Default] diverge.
func TestComposition_MergeWithDefault(t *testing.T) {
	setHerokuEnv(t)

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
	setHerokuEnv(t)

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
