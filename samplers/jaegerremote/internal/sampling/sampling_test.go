// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package sampling_test

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/contrib/samplers/jaegerremote/internal/sampling"
)

func TestUnmarshalJSON(t *testing.T) {
	tests := []struct {
		name string
		json string
		want sampling.StrategyResponse
	}{
		{
			name: "strategy type by name",
			json: `{"strategyType":"RATE_LIMITING","rateLimitingSampling":{"maxTracesPerSecond":42}}`,
			want: sampling.StrategyResponse{
				StrategyType:         sampling.StrategyTypeRateLimiting,
				RateLimitingSampling: &sampling.RateLimitingStrategy{MaxTracesPerSecond: 42},
			},
		},
		{
			name: "strategy type by number",
			json: `{"strategyType":1,"rateLimitingSampling":{"maxTracesPerSecond":42}}`,
			want: sampling.StrategyResponse{
				StrategyType:         sampling.StrategyTypeRateLimiting,
				RateLimitingSampling: &sampling.RateLimitingStrategy{MaxTracesPerSecond: 42},
			},
		},
		{
			name: "probabilistic strategy type by name",
			json: `{"strategyType":"PROBABILISTIC","probabilisticSampling":{"samplingRate":0.42}}`,
			want: sampling.StrategyResponse{
				StrategyType:          sampling.StrategyTypeProbabilistic,
				ProbabilisticSampling: &sampling.ProbabilisticStrategy{SamplingRate: 0.42},
			},
		},
		{
			name: "numbers in strings",
			json: `{"probabilisticSampling":{"samplingRate":"0.42"},"rateLimitingSampling":{"maxTracesPerSecond":"42"}}`,
			want: sampling.StrategyResponse{
				ProbabilisticSampling: &sampling.ProbabilisticStrategy{SamplingRate: 0.42},
				RateLimitingSampling:  &sampling.RateLimitingStrategy{MaxTracesPerSecond: 42},
			},
		},
		{
			name: "per-operation strategies",
			json: `{"operationSampling":{"defaultSamplingProbability":0.5,"defaultLowerBoundTracesPerSecond":1,` +
				`"perOperationStrategies":[{"operation":"op","probabilisticSampling":{"samplingRate":0.8}}],` +
				`"defaultUpperBoundTracesPerSecond":2}}`,
			want: sampling.StrategyResponse{
				OperationSampling: &sampling.PerOperationStrategies{
					DefaultSamplingProbability:       0.5,
					DefaultLowerBoundTracesPerSecond: 1,
					PerOperationStrategies: []*sampling.OperationStrategy{
						{Operation: "op", ProbabilisticSampling: &sampling.ProbabilisticStrategy{SamplingRate: 0.8}},
					},
					DefaultUpperBoundTracesPerSecond: 2,
				},
			},
		},
		{
			name: "nulls",
			json: `{"strategyType":null,"probabilisticSampling":null,"operationSampling":` +
				`{"defaultSamplingProbability":null,"perOperationStrategies":[null,{"operation":null}]}}`,
			want: sampling.StrategyResponse{
				OperationSampling: &sampling.PerOperationStrategies{
					PerOperationStrategies: []*sampling.OperationStrategy{nil, {}},
				},
			},
		},
		{
			name: "last duplicated strategy counts",
			json: `{"probabilisticSampling":{"samplingRate":0.5},"probabilisticSampling":{}}`,
			want: sampling.StrategyResponse{ProbabilisticSampling: &sampling.ProbabilisticStrategy{}},
		},
		{
			name: "last duplicated strategy counts when null",
			json: `{"probabilisticSampling":{"samplingRate":0.5},"probabilisticSampling":null}`,
			want: sampling.StrategyResponse{},
		},
		{
			name: "last duplicated strategy type counts",
			json: `{"strategyType":"foo_bar","strategyType":"RATE_LIMITING"}`,
			want: sampling.StrategyResponse{StrategyType: sampling.StrategyTypeRateLimiting},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got sampling.StrategyResponse

			require.NoError(t, json.Unmarshal([]byte(tt.json), &got))

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestUnmarshalJSONNonFiniteNumbers(t *testing.T) {
	var got sampling.StrategyResponse

	err := json.Unmarshal([]byte(`{"operationSampling":{"defaultSamplingProbability":"NaN",`+
		`"defaultLowerBoundTracesPerSecond":"Infinity","defaultUpperBoundTracesPerSecond":"-Infinity"}}`), &got)

	require.NoError(t, err)
	require.NotNil(t, got.OperationSampling)
	assert.True(t, math.IsNaN(got.OperationSampling.DefaultSamplingProbability))
	assert.Equal(t, math.Inf(1), got.OperationSampling.DefaultLowerBoundTracesPerSecond)
	assert.Equal(t, math.Inf(-1), got.OperationSampling.DefaultUpperBoundTracesPerSecond)
}

func TestUnmarshalJSONError(t *testing.T) {
	tests := []struct {
		name string
		json string
		err  string
	}{
		{
			name: "field name in another case",
			json: `{"probabilisticSampling":{"SamplingRate":0.42}}`,
			err:  `unknown field "SamplingRate"`,
		},
		{
			name: "unknown field",
			json: `{"strategyType":1,"unknown":1}`,
			err:  `unknown field "unknown"`,
		},
		{
			name: "unknown field of probabilistic strategy",
			json: `{"probabilisticSampling":{"samplingRate":0.42,"unknown":1}}`,
			err:  `unknown field "unknown"`,
		},
		{
			name: "unknown field of rate limiting strategy",
			json: `{"rateLimitingSampling":{"maxTracesPerSecond":42,"unknown":1}}`,
			err:  `unknown field "unknown"`,
		},
		{
			name: "unknown field of per-operation strategies",
			json: `{"operationSampling":{"defaultSamplingProbability":0.5,"unknown":1}}`,
			err:  `unknown field "unknown"`,
		},
		{
			name: "unknown field of operation strategy",
			json: `{"operationSampling":{"perOperationStrategies":[{"operation":"op","unknown":1}]}}`,
			err:  `unknown field "unknown"`,
		},
		{
			name: "strategy type of another case",
			json: `{"strategyType":"probabilistic"}`,
			err:  `unknown value "probabilistic"`,
		},
		{
			name: "rate limit with a fraction",
			json: `{"rateLimitingSampling":{"maxTracesPerSecond":42.5}}`,
			err:  "cannot unmarshal number 42.5",
		},
		{
			name: "sampling rate of another type",
			json: `{"probabilisticSampling":{"samplingRate":true}}`,
			err:  "cannot unmarshal bool",
		},
		{
			name: "per-operation strategies of another type",
			json: `{"operationSampling":{"perOperationStrategies":{}}}`,
			err:  "cannot unmarshal object",
		},
		{
			name: "strategy of another type",
			json: `{"probabilisticSampling":0.42}`,
			err:  "cannot unmarshal number",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got sampling.StrategyResponse

			err := json.Unmarshal([]byte(tt.json), &got)

			assert.ErrorContains(t, err, tt.err)
		})
	}
}
