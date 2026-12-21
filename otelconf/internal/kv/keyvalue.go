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

// FromNameValueWithType is like FromNameValue, but uses the declared attribute
// type where the decoded value alone is ambiguous: empty arrays have no element
// type, and whole numbers are decoded as integers.
func FromNameValueWithType(k string, v any, typ string) attribute.KeyValue {
	switch val := v.(type) {
	case int:
		if typ == "double" {
			return attribute.Float64(k, float64(val))
		}
	case []any:
		switch {
		case typ == "double_array":
			if s, ok := float64Slice(val); ok {
				return attribute.Float64Slice(k, s)
			}
		case typ == "bool_array" && len(val) == 0:
			return attribute.BoolSlice(k, nil)
		case typ == "int_array" && len(val) == 0:
			return attribute.Int64Slice(k, nil)
		}
	}
	return FromNameValue(k, v)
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
	case int64:
		if s, ok := sliceOf[int64](v); ok {
			return attribute.Int64Slice(k, s)
		}
	case float64:
		if s, ok := sliceOf[float64](v); ok {
			return attribute.Float64Slice(k, s)
		}
	}
	return attribute.String(k, fmt.Sprint(v))
}

func float64Slice(v []any) ([]float64, bool) {
	s := make([]float64, len(v))
	for i, e := range v {
		switch n := e.(type) {
		case float64:
			s[i] = n
		case int:
			s[i] = float64(n)
		case int64:
			s[i] = float64(n)
		default:
			return nil, false
		}
	}
	return s, true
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
