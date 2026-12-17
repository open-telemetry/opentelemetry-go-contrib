// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseYAMLStrict(t *testing.T) {
	for _, tt := range []struct {
		name string
		data string
		path string
	}{
		{name: "minimal", data: "file_format: '1.0'\n"},
		{
			name: "supported HTTP option",
			data: "file_format: '1.0'\ninstrumentation/development:\n  general:\n    http:\n      client:\n        request_captured_headers: [x-request-id]\n",
		},
		{
			name: "unsupported schema version option",
			data: "file_format: '1.2'\ninstrumentation/development:\n  general:\n    http:\n      client:\n        known_methods: [GET, QUERY]\n",
			path: "/instrumentation~1development/general/http/client/known_methods",
		},
		{
			name: "misspelled HTTP option",
			data: "file_format: '1.0'\ninstrumentation/development:\n  general:\n    http:\n      client:\n        request_captured_header: [x-request-id]\n",
			path: "/instrumentation~1development/general/http/client/request_captured_header",
		},
		{
			name: "language-specific extension",
			data: "file_format: '1.0'\ninstrumentation/development:\n  go:\n    example:\n      custom_option: kept\n",
		},
		{
			name: "peer remains supported by the pinned model",
			data: "file_format: '1.0'\ninstrumentation/development:\n  general:\n    peer:\n      service_mapping: [{peer: '127.0.0.1', service: database}]\n",
		},
		{
			name: "extension configuration must be an object",
			data: "file_format: '1.0'\ninstrumentation/development:\n  go:\n    example: true\n",
			path: "/instrumentation~1development/go/example",
		},
		{
			name: "unknown language",
			data: "file_format: '1.0'\ninstrumentation/development:\n  unknown_language: {}\n",
			path: "/instrumentation~1development/unknown_language",
		},
		{
			name: "custom exporter",
			data: "file_format: '1.0'\ntracer_provider:\n  processors:\n    - simple:\n        exporter:\n          custom:\n            setting: value\n",
		},
		{
			name: "root extension follows upstream schema",
			data: "file_format: '1.0'\ncustom_root: {setting: value}\n",
		},
		{
			name: "missing required field",
			data: "disabled: false\n",
			path: "/file_format",
		},
		{
			name: "strict scalar types",
			data: "file_format: 1.0\n",
			path: "/file_format",
		},
		{
			name: "list element type",
			data: "file_format: '1.0'\ninstrumentation/development:\n  general:\n    http:\n      client:\n        request_captured_headers: [true]\n",
			path: "/instrumentation~1development/general/http/client/request_captured_headers/0",
		},
		{
			name: "list constraint",
			data: "file_format: '1.0'\nresource:\n  attributes: []\n",
			path: "/resource/attributes",
		},
		{
			name: "numeric constraint",
			data: "file_format: '1.0'\nattribute_limits:\n  attribute_count_limit: -987654321\n",
			path: "/attribute_limits/attribute_count_limit",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := ParseYAMLStrict([]byte(tt.data))
			if tt.path != "" {
				require.ErrorContains(t, err, tt.path)
				assert.Nil(t, cfg)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, cfg)
			permissive, parseErr := ParseYAML([]byte(tt.data))
			require.NoError(t, parseErr)
			assert.Equal(t, permissive, cfg, "validation must not change supported model values")
		})
	}
}

func TestParseYAMLStrictPreservesValuesAndDefaultParser(t *testing.T) {
	data := []byte(`file_format: '1.0'
instrumentation/development:
  general:
    http:
      client:
        request_captured_headers: [x-request-id]
  go:
    example:
      custom_option: kept
`)
	want, err := ParseYAML(data)
	require.NoError(t, err)
	got, err := ParseYAMLStrict(data)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.Equal(t, "kept", got.InstrumentationDevelopment.Go["example"]["custom_option"])
	assert.Equal(t, []string{"x-request-id"}, got.InstrumentationDevelopment.General.Http.Client.RequestCapturedHeaders)

	unsupported := []byte("file_format: '1.2'\ninstrumentation/development:\n  general:\n    http:\n      client:\n        known_methods: [GET]\n")
	_, err = ParseYAML(unsupported)
	require.NoError(t, err, "the existing permissive API must remain compatible")
	_, err = ParseYAMLStrict(unsupported)
	require.Error(t, err)
}

func TestParseYAMLStrictSourceLocationAndRedaction(t *testing.T) {
	data := []byte("# keep original line numbers\nfile_format: '1.0'\n\ninstrumentation/development:\n  general:\n    http:\n      client:\n        typo: do-not-log-this-value\n")
	_, err := ParseYAMLStrict(data)
	require.ErrorContains(t, err, "line 8, column 9")
	require.ErrorContains(t, err, "/instrumentation~1development/general/http/client/typo")
	assert.NotContains(t, err.Error(), "do-not-log-this-value")

	_, err = ParseYAMLStrict([]byte("file_format: '1.0'\nlog_level: do-not-log-this-enum\n"))
	require.ErrorContains(t, err, "/log_level")
	assert.NotContains(t, err.Error(), "do-not-log-this-enum")
	_, err = ParseYAMLStrict([]byte("file_format: '1.0'\nattribute_limits: {attribute_count_limit: -987654321}\n"))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "987654321")

	_, err = ParseYAMLStrict([]byte("file_format: '1.0'\ninstrumentation/development:\n  general:\n    http:\n      client: &options\n        typo: true\n      server: *options\n"))
	require.Error(t, err)
	assert.Equal(t, 2, strings.Count(err.Error(), "line 6, column 9"), "aliases use the anchor's source location")
}

func TestParseYAMLStrictEnvironmentAndAliases(t *testing.T) {
	t.Setenv("OTELCONF_STRICT_TEST_DISABLED", "true")
	cfg, err := ParseYAMLStrict([]byte("file_format: '1.0'\ndisabled: ${OTELCONF_STRICT_TEST_DISABLED}\n"))
	require.NoError(t, err)
	require.NotNil(t, cfg.Disabled)
	assert.True(t, *cfg.Disabled)

	cfg, err = ParseYAMLStrict([]byte("file_format: '1.0'\ninstrumentation/development:\n  go:\n    first: &options {enabled: true}\n    second: *options\n"))
	require.NoError(t, err)
	assert.Equal(t, cfg.InstrumentationDevelopment.Go["first"], cfg.InstrumentationDevelopment.Go["second"])
	cfg, err = ParseYAMLStrict([]byte("file_format: '1.0'\ninstrumentation/development:\n  go:\n    first: &options {enabled: true}\n    second: {<<: *options, enabled: false}\n"))
	require.NoError(t, err)
	assert.Equal(t, true, cfg.InstrumentationDevelopment.Go["first"]["enabled"])
	assert.Equal(t, false, cfg.InstrumentationDevelopment.Go["second"]["enabled"])

	for _, data := range []string{
		"file_format: [\n",
		"file_format: '1.0'\n---\nfile_format: '1.0'\n",
		"file_format: '1.0'\ninstrumentation/development:\n  go:\n    example: &cycle {self: *cycle}\n",
	} {
		cfg, parseErr := ParseYAMLStrict([]byte(data))
		require.Error(t, parseErr)
		assert.Nil(t, cfg)
	}
}

func TestParseYAMLStrictConcurrent(t *testing.T) {
	const workers = 8
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			_, err := ParseYAMLStrict([]byte("file_format: '1.0'\n"))
			assert.NoError(t, err)
		})
	}
	wg.Wait()
}

func TestParseYAMLStrictBoundsDiagnosticOutput(t *testing.T) {
	data := []byte("file_format: '1.0'\ninstrumentation/development:\n  general:\n")
	for i := range 32 {
		data = fmt.Appendf(data, "    unknown_%02d: do-not-log-this-value\n", i)
	}
	_, err := ParseYAMLStrict(data)
	require.Error(t, err)
	assert.Less(t, len(err.Error()), 4096)
	assert.Equal(t, 8, strings.Count(err.Error(), "unrecognized field"))
	assert.Contains(t, err.Error(), "additional schema violations omitted")
	assert.NotContains(t, err.Error(), "do-not-log-this-value")
}

func TestParseYAMLStrictRejectsNonJSONValues(t *testing.T) {
	for _, data := range []string{
		"file_format: '1.0'\ncustom: .nan\n",
		"file_format: '1.0'\ncustom: .inf\n",
		"file_format: '1.0'\ncustom: {1: value}\n",
	} {
		_, err := ParseYAMLStrict([]byte(data))
		require.ErrorContains(t, err, "JSON-compatible")
	}
}

func BenchmarkParseYAMLValidation(b *testing.B) {
	data := []byte("file_format: '1.0'\ninstrumentation/development:\n  go:\n    example: {enabled: true}\n")
	for name, parse := range map[string]func([]byte) (*OpenTelemetryConfiguration, error){
		"permissive": ParseYAML,
		"strict":     ParseYAMLStrict,
	} {
		b.Run(name, func(b *testing.B) {
			// Measure steady-state validation separately from one-time schema compilation.
			_, err := parse(data)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, parseErr := parse(data); parseErr != nil {
					b.Fatal(parseErr)
				}
			}
		})
	}
}
