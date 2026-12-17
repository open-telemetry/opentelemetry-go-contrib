// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompileRejectsUnbundledReferences(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	data, err := json.Marshal(map[string]any{"$ref": server.URL + "/external-schema.json"})
	require.NoError(t, err)

	_, err = compile(data)

	require.ErrorContains(t, err, "no URLLoader set")
	assert.Zero(t, requests.Load(), "configuration parsing must not fetch schema references")
	_, err = compile([]byte("{"))
	require.Error(t, err)
}

func TestValidatePreservesIntegerPrecision(t *testing.T) {
	const largeInteger int64 = 9007199254740993
	instance := map[string]any{
		"file_format": "1.0",
		"attribute_limits": map[string]any{
			"attribute_count_limit": largeInteger,
		},
	}

	violations, err := Validate(instance)

	require.NoError(t, err)
	assert.Empty(t, violations)
	assert.Equal(t, largeInteger, instance["attribute_limits"].(map[string]any)["attribute_count_limit"])
}

func TestValidateRejectsNonJSONValues(t *testing.T) {
	for _, value := range []any{
		math.NaN(),
		math.Inf(1),
		time.Time{},
		map[any]any{1: "value"},
		map[string]any{"nested": []any{math.Inf(-1)}},
	} {
		violations, err := Validate(map[string]any{"file_format": "1.0", "custom": value})
		require.NoError(t, err)
		require.Len(t, violations, 1)
		assert.Contains(t, violations[0].Message, "JSON-compatible")
	}
}

func TestValidateDiagnosticsAreSortedAndValueFree(t *testing.T) {
	instance := map[string]any{
		"file_format": "1.0",
		"instrumentation/development": map[string]any{
			"z_unknown": "secret-value",
			"a_unknown": "secret-value",
		},
	}
	for range 10 {
		violations, err := Validate(instance)
		require.NoError(t, err)
		require.Len(t, violations, 2)
		assert.Equal(t, []string{"instrumentation/development", "a_unknown"}, violations[0].Path)
		assert.Equal(t, []string{"instrumentation/development", "z_unknown"}, violations[1].Path)
		assert.Equal(t, "unrecognized field", violations[0].Message)
	}
}

func TestValidateConcurrent(t *testing.T) {
	const workers = 8
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			violations, err := Validate(map[string]any{"file_format": "1.0"})
			assert.NoError(t, err)
			assert.Empty(t, violations)
		})
	}
	wg.Wait()
}
