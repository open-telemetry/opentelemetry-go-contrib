// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package kv contains function to translate name value pairs into
// attribute.KeyValue.
package kv

import (
	"fmt"
	"strconv"

	"go.opentelemetry.io/otel/attribute"
)

func FromNameValue(k string, v any) attribute.KeyValue {
	switch val := v.(type) {
	case bool:
		return attribute.Bool(k, val)
	case int64:
		return attribute.Int64(k, val)
	case uint64:
		return attribute.String(k, strconv.FormatUint(val, 10))
	case float64:
		return attribute.Float64(k, val)
	case int8:
		return attribute.Int64(k, int64(val))
	case uint8:
		return attribute.Int64(k, int64(val))
	case int16:
		return attribute.Int64(k, int64(val))
	case uint16:
		return attribute.Int64(k, int64(val))
	case int32:
		return attribute.Int64(k, int64(val))
	case uint32:
		return attribute.Int64(k, int64(val))
	case float32:
		return attribute.Float64(k, float64(val))
	case int:
		return attribute.Int(k, val)
	case uint:
		return attribute.String(k, strconv.FormatUint(uint64(val), 10))
	case string:
		return attribute.String(k, val)
	case []any:
		return fromAnySlice(k, val)
	case []string:
		return attribute.StringSlice(k, val)
	case []bool:
		return attribute.BoolSlice(k, val)
	case []int:
		return attribute.IntSlice(k, val)
	case []int64:
		return attribute.Int64Slice(k, val)
	case []float64:
		return attribute.Float64Slice(k, val)
	default:
		return attribute.String(k, fmt.Sprint(v))
	}
}

// fromAnySlice converts an array decoded from JSON or YAML. Arrays that mix
// types have no matching attribute type and are formatted as a string.
func fromAnySlice(k string, v []any) attribute.KeyValue {
	if len(v) == 0 {
		return attribute.StringSlice(k, nil)
	}
	switch v[0].(type) {
	case string:
		if s, ok := sliceOf[string](v); ok {
			return attribute.StringSlice(k, s)
		}
	case bool:
		if s, ok := sliceOf[bool](v); ok {
			return attribute.BoolSlice(k, s)
		}
	case int:
		if s, ok := sliceOf[int](v); ok {
			return attribute.IntSlice(k, s)
		}
	case float64:
		if s, ok := sliceOf[float64](v); ok {
			return attribute.Float64Slice(k, s)
		}
	}
	return attribute.String(k, fmt.Sprint(v))
}

func sliceOf[T any](v []any) ([]T, bool) {
	s := make([]T, len(v))
	for i, e := range v {
		t, ok := e.(T)
		if !ok {
			return nil, false
		}
		s[i] = t
	}
	return s, true
}
