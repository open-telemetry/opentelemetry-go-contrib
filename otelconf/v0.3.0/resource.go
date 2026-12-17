// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelconf

import (
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"

	"go.opentelemetry.io/contrib/otelconf/internal/kv"
)

func newResource(res *Resource) *resource.Resource {
	if res == nil {
		return resource.Default()
	}

	attrs := make([]attribute.KeyValue, 0, len(res.Attributes))

	for _, v := range res.Attributes {
		var typ string
		if v.Type != nil {
			if s, ok := v.Type.Value.(string); ok {
				typ = s
			}
		}
		attrs = append(attrs, kv.FromNameValueWithType(v.Name, v.Value, typ))
	}

	if res.SchemaUrl == nil {
		return resource.NewSchemaless(attrs...)
	}
	return resource.NewWithAttributes(*res.SchemaUrl, attrs...)
}
