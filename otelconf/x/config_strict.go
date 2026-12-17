// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"go.opentelemetry.io/contrib/otelconf/internal/provider"
	"go.opentelemetry.io/contrib/otelconf/internal/schema"
)

// ParseYAMLStrict parses one YAML configuration document after validating it
// against the v1.0.0-rc.3 schema used to generate this package's model. It
// reports unsupported fields in closed schema sections while accepting the
// schema's extension maps. Unlike ParseYAML, it also enforces schema value
// constraints and types, so file_format must be a string and an empty array may
// be invalid where the schema requires items. It does not provide v1.2.0 support
// or historical field migrations, or construct an SDK.
//
// Environment substitution follows ParseYAML. Schema diagnostics omit rejected
// values; syntax, substitution, and model-decoding errors retain their existing
// behavior. Diagnostic locations refer to the substituted document, and aliases
// refer to their anchor definitions.
func ParseYAMLStrict(file []byte) (*OpenTelemetryConfiguration, error) {
	resolved, err := provider.ReplaceEnvVars(file)
	if err != nil {
		return nil, err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(resolved))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		return nil, err
	}
	var extra yaml.Node
	if err = decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("configuration must contain a single YAML document")
	}
	var instance any
	if err := document.Decode(&instance); err != nil {
		return nil, err
	}
	violations, err := schema.Validate(instance)
	if err != nil {
		return nil, err
	}
	if len(violations) > 0 {
		return nil, formatSchemaViolations(&document, violations)
	}
	var cfg OpenTelemetryConfiguration
	if err := document.Decode(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func formatSchemaViolations(document *yaml.Node, violations []schema.Violation) error {
	const maxDiagnostics = 8
	const maxPathLength = 256
	var messages []string
	escape := strings.NewReplacer("~", "~0", "/", "~1")
	for _, violation := range violations[:min(len(violations), maxDiagnostics)] {
		var path strings.Builder
		for _, part := range violation.Path {
			_ = path.WriteByte('/')
			_, _ = path.WriteString(escape.Replace(part))
			if path.Len() > maxPathLength {
				break
			}
		}
		pointer := path.String()
		if len(pointer) > maxPathLength {
			pointer = pointer[:maxPathLength] + "..."
		}
		node := schemaLocation(document, violation)
		messages = append(messages, fmt.Sprintf("at %q (line %d, column %d): %s",
			pointer, node.Line, node.Column, violation.Message))
	}
	if len(violations) > maxDiagnostics {
		messages = append(messages, "additional schema violations omitted")
	}
	// Deliberately do not wrap the third-party validation error, which can
	// retain and disclose configuration values through Error or Unwrap.
	return fmt.Errorf("configuration schema validation failed: %s", strings.Join(messages, "; "))
}

func schemaLocation(node *yaml.Node, violation schema.Violation) *yaml.Node {
	for node.Kind == yaml.DocumentNode || node.Kind == yaml.AliasNode {
		switch node.Kind {
		case yaml.AliasNode:
			node = node.Alias
		case yaml.DocumentNode:
			if len(node.Content) == 0 {
				return node
			}
			node = node.Content[0]
		}
	}
	path := violation.Path
	if len(path) == 0 {
		return node
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			if node.Content[i].Value == path[0] {
				if len(path) == 1 && violation.Keyword == "additionalProperties" {
					return node.Content[i]
				}
				violation.Path = path[1:]
				return schemaLocation(node.Content[i+1], violation)
			}
		}
	}
	if node.Kind == yaml.SequenceNode {
		index, err := strconv.Atoi(path[0])
		if err == nil && index >= 0 && index < len(node.Content) {
			violation.Path = path[1:]
			return schemaLocation(node.Content[index], violation)
		}
	}
	// Missing properties and merge-derived values fall back to the nearest
	// enclosing node rather than inventing a source location.
	return node
}
