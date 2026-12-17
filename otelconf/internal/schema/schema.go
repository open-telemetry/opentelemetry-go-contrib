// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package schema validates resolved configuration against the model's pinned schema.
package schema

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// The artifact is copied from the same v1.0.0-rc.3 input used for model
// generation by make genjsonschema. It is not the v1.2.0 schema.
//
//go:embed opentelemetry_configuration.json
var document []byte

const schemaURL = "https://opentelemetry.io/otelconf/experimental-schema.json"

var compiled = sync.OnceValues(func() (*jsonschema.Schema, error) {
	return compile(document)
})

func compile(data []byte) (*jsonschema.Schema, error) {
	resource, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	// All references must be bundled; neither filesystem nor network loading
	// is needed to parse a configuration.
	compiler.UseLoader(nil)
	if err := compiler.AddResource(schemaURL, resource); err != nil {
		return nil, err
	}
	return compiler.Compile(schemaURL)
}

// Violation describes a failed constraint without retaining configuration values.
type Violation struct {
	Path    []string
	Keyword string
	Message string
}

// Validate checks a JSON-compatible instance, preserving the schema's extension
// points. A compilation error is separate from configuration violations.
func Validate(value any) ([]Violation, error) {
	if !isJSONValue(value) {
		return []Violation{{Keyword: "type", Message: "configuration must contain JSON-compatible values and string keys"}}, nil
	}
	sch, err := compiled()
	if err != nil {
		return nil, fmt.Errorf("compile embedded configuration schema: %w", err)
	}
	if err = sch.Validate(value); err == nil {
		return nil, nil
	}
	var validationErr *jsonschema.ValidationError
	if !errors.As(err, &validationErr) {
		return nil, errors.New("configuration schema validation failed")
	}
	var violations []Violation
	collect(validationErr, &violations)
	slices.SortFunc(violations, func(a, b Violation) int {
		if order := slices.Compare(a.Path, b.Path); order != 0 {
			return order
		}
		return strings.Compare(a.Message, b.Message)
	})
	return violations, nil
}

func collect(err *jsonschema.ValidationError, violations *[]Violation) {
	if len(err.Causes) > 0 {
		for _, cause := range err.Causes {
			collect(cause, violations)
		}
		return
	}
	path := err.InstanceLocation
	switch k := err.ErrorKind.(type) {
	case *kind.AdditionalProperties:
		for _, property := range k.Properties {
			*violations = append(*violations, Violation{
				Path: append(slices.Clone(path), property), Keyword: "additionalProperties", Message: "unrecognized field",
			})
		}
	case *kind.Required:
		for _, property := range k.Missing {
			*violations = append(*violations, Violation{
				Path: append(slices.Clone(path), property), Keyword: "required", Message: "required field is missing",
			})
		}
	case *kind.Type:
		*violations = append(*violations, Violation{
			Path: slices.Clone(path), Keyword: "type", Message: "expected " + strings.Join(k.Want, " or "),
		})
	default:
		// The validator's Error() may contain the rejected value (including
		// environment-derived secrets). Report only its schema keyword.
		keyword := strings.Join(k.KeywordPath(), "/")
		*violations = append(*violations, Violation{
			Path: slices.Clone(path), Keyword: keyword, Message: "violates schema constraint " + keyword,
		})
	}
}

func isJSONValue(value any) bool {
	switch v := value.(type) {
	case nil, bool, string, int, int64, uint64:
		return true
	case float64:
		return !math.IsInf(v, 0) && !math.IsNaN(v)
	case []any:
		for _, item := range v {
			if !isJSONValue(item) {
				return false
			}
		}
		return true
	case map[string]any:
		for _, item := range v {
			if !isJSONValue(item) {
				return false
			}
		}
		return true
	default:
		return false
	}
}
