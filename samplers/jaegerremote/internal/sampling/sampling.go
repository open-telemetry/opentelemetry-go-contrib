// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package sampling decodes the sampling strategies of the Jaeger remote sampling
// protocol, the messages of sampling.proto in github.com/jaegertracing/jaeger-idl,
// which are named here without the word Sampling, as StrategyResponse for
// SamplingStrategyResponse.
//
// The strategies are decoded from the JSON mapping of Protocol Buffers as jsonpb
// of github.com/gogo/protobuf decoded them before, so that the same responses are
// accepted, with the same values: a field has its exact name, and an unknown field
// is an error; a float or an integer may be a string, and a float "NaN",
// "Infinity" or "-Infinity"; null leaves a field unset; and of the fields of the
// same name, the last counts.
package sampling

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
)

type StrategyType int32

// The strategy types of the protocol.
const (
	StrategyTypeProbabilistic StrategyType = 0
	StrategyTypeRateLimiting  StrategyType = 1
)

// UnmarshalJSON accepts the name of a strategy type, as the protocol has it,
// and its number, as the legacy protocol has it.
// See https://github.com/open-telemetry/opentelemetry-go-contrib/issues/3184.
func (t *StrategyType) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case `"PROBABILISTIC"`:
		*t = StrategyTypeProbabilistic
	case `"RATE_LIMITING"`:
		*t = StrategyTypeRateLimiting
	default:
		if bytes.HasPrefix(data, []byte(`"`)) {
			return fmt.Errorf("unknown value %s for enum jaeger.api_v2.SamplingStrategyType", data)
		}
		return json.Unmarshal(data, (*int32)(t))
	}
	return nil
}

type StrategyResponse struct {
	StrategyType          StrategyType            `json:"strategyType,omitempty"`
	ProbabilisticSampling *ProbabilisticStrategy  `json:"probabilisticSampling,omitempty"`
	RateLimitingSampling  *RateLimitingStrategy   `json:"rateLimitingSampling,omitempty"`
	OperationSampling     *PerOperationStrategies `json:"operationSampling,omitempty"`
}

func (r *StrategyResponse) UnmarshalJSON(data []byte) error {
	return decodeFields(data, "SamplingStrategyResponse", []field{
		{"strategyType", &r.StrategyType},
		{"probabilisticSampling", &r.ProbabilisticSampling},
		{"rateLimitingSampling", &r.RateLimitingSampling},
		{"operationSampling", &r.OperationSampling},
	})
}

type ProbabilisticStrategy struct {
	SamplingRate float64 `json:"samplingRate,omitempty"`
}

func (s *ProbabilisticStrategy) UnmarshalJSON(data []byte) error {
	return decodeFields(data, "ProbabilisticSamplingStrategy", []field{
		{"samplingRate", &s.SamplingRate},
	})
}

type RateLimitingStrategy struct {
	MaxTracesPerSecond int32 `json:"maxTracesPerSecond,omitempty"`
}

func (s *RateLimitingStrategy) UnmarshalJSON(data []byte) error {
	return decodeFields(data, "RateLimitingSamplingStrategy", []field{
		{"maxTracesPerSecond", &s.MaxTracesPerSecond},
	})
}

type OperationStrategy struct {
	Operation             string                 `json:"operation,omitempty"`
	ProbabilisticSampling *ProbabilisticStrategy `json:"probabilisticSampling,omitempty"`
}

func (s *OperationStrategy) UnmarshalJSON(data []byte) error {
	return decodeFields(data, "OperationSamplingStrategy", []field{
		{"operation", &s.Operation},
		{"probabilisticSampling", &s.ProbabilisticSampling},
	})
}

type PerOperationStrategies struct {
	DefaultSamplingProbability       float64              `json:"defaultSamplingProbability,omitempty"`
	DefaultLowerBoundTracesPerSecond float64              `json:"defaultLowerBoundTracesPerSecond,omitempty"`
	PerOperationStrategies           []*OperationStrategy `json:"perOperationStrategies,omitempty"`
	DefaultUpperBoundTracesPerSecond float64              `json:"defaultUpperBoundTracesPerSecond,omitempty"`
}

func (s *PerOperationStrategies) UnmarshalJSON(data []byte) error {
	return decodeFields(data, "PerOperationSamplingStrategies", []field{
		{"defaultSamplingProbability", &s.DefaultSamplingProbability},
		{"defaultLowerBoundTracesPerSecond", &s.DefaultLowerBoundTracesPerSecond},
		{"perOperationStrategies", &s.PerOperationStrategies},
		{"defaultUpperBoundTracesPerSecond", &s.DefaultUpperBoundTracesPerSecond},
	})
}

type field struct {
	name  string
	value any
}

func decodeFields(data []byte, message string, fields []field) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return err
	}
	for _, f := range fields {
		member, ok := members[f.name]
		if !ok {
			continue
		}
		delete(members, f.name)
		if err := decode(member, f.value); err != nil {
			return err
		}
	}
	if len(members) > 0 {
		return fmt.Errorf("unknown field %q in jaeger.api_v2.%s", slices.Min(slices.Collect(maps.Keys(members))), message)
	}
	return nil
}

func decode(data []byte, value any) error {
	switch v := value.(type) {
	case *float64:
		if f, ok := nonFinite[string(data)]; ok {
			*v = f
			return nil
		}
		data = trimQuotes(data)
	case *int32:
		data = trimQuotes(data)
	}
	return json.Unmarshal(data, value)
}

var nonFinite = map[string]float64{
	`"NaN"`:       math.NaN(),
	`"Infinity"`:  math.Inf(1),
	`"-Infinity"`: math.Inf(-1),
}

func trimQuotes(data []byte) []byte {
	if bytes.HasPrefix(data, []byte(`"`)) {
		return data[1 : len(data)-1]
	}
	return data
}
