// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package kv contains function to translate name value pairs into
// attribute.KeyValue.
package kv

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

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
	default:
		return attribute.String(k, fmt.Sprint(v))
	}
}

// FromList parses a comma separated list of key=value pairs in the format of
// the OTEL_RESOURCE_ATTRIBUTES environment variable, as the
// go.opentelemetry.io/otel/sdk/resource package does. Unlike that package,
// which keeps the valid pairs, FromList returns an error and no attributes when
// any entry has no "=", because the specification says the entire value should
// be discarded on error.
func FromList(list string) ([]attribute.KeyValue, error) {
	list = strings.TrimSpace(list)
	if list == "" {
		return nil, nil
	}
	pairs := strings.Split(list, ",")
	attrs := make([]attribute.KeyValue, 0, len(pairs))
	for _, p := range pairs {
		k, v, found := strings.Cut(p, "=")
		if !found {
			return nil, errors.New("missing value")
		}
		v = strings.TrimSpace(v)
		if decoded, err := url.PathUnescape(v); err == nil {
			// Like the SDK, keep a value that is not valid percent-encoding as is.
			v = decoded
		}
		attrs = append(attrs, attribute.String(strings.TrimSpace(k), v))
	}
	return attrs, nil
}
