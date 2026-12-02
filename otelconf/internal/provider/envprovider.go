// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package provider contains various providers
// used to replace variables in configuration files.
package provider

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const validationPattern = `^[a-zA-Z_][a-zA-Z0-9_]*$`

// stringStyles are the scalar styles that always resolve to a string.
const stringStyles = yaml.SingleQuotedStyle | yaml.DoubleQuotedStyle | yaml.LiteralStyle | yaml.FoldedStyle

var validationRegexp = regexp.MustCompile(validationPattern)

// ReplaceEnvVars parses input as YAML and substitutes environment variable
// references in its scalar values. Substitution happens on the parsed nodes,
// so a value cannot add YAML structure to the document. Mapping keys are not
// substituted.
func ReplaceEnvVars(input []byte) (*yaml.Node, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(input, &root); err != nil {
		return nil, err
	}
	if err := replaceNode(&root); err != nil {
		return nil, err
	}
	return &root, nil
}

func replaceNode(n *yaml.Node) error {
	switch n.Kind {
	case yaml.MappingNode:
		// Only the values are substituted, never the keys.
		for i := 1; i < len(n.Content); i += 2 {
			if err := replaceValue(n.Content, i); err != nil {
				return err
			}
		}
	case yaml.DocumentNode, yaml.SequenceNode:
		for i := range n.Content {
			if err := replaceValue(n.Content, i); err != nil {
				return err
			}
		}
	}
	return nil
}

// replaceValue substitutes into the value at content[i].
//
// An anchored scalar and an alias to one are a single node shared by every use
// of that anchor, including a use as a mapping key, so the substitution is made
// on a copy that takes the place of the value. Without the copy, substituting
// an anchor that is also used as a key would let a value add a key, and an
// anchor defined on a key would stay unsubstituted where it is used as a value.
// Each copy is made from the anchored node, so $$ escapes are only ever applied
// once per use.
func replaceValue(content []*yaml.Node, i int) error {
	n := content[i]
	if n.Kind == yaml.AliasNode {
		// A non-scalar anchor is substituted where it is defined. Not
		// following the alias also keeps a recursive one from looping.
		if n.Alias == nil || n.Alias.Kind != yaml.ScalarNode {
			return nil
		}
		n = n.Alias
	}
	if n.Kind != yaml.ScalarNode {
		return replaceNode(n)
	}
	if !strings.Contains(n.Value, "$") {
		return nil
	}
	if n.Anchor != "" {
		cp := *n
		cp.Anchor = ""
		n = &cp
	}
	content[i] = n
	return replaceScalar(n)
}

func replaceScalar(n *yaml.Node) error {
	val, err := substitute(n.Value, n.Style)
	if err != nil {
		return err
	}

	plain := n.Style&stringStyles == 0
	if plain {
		// A plain scalar never starts or ends with whitespace, so drop what
		// an empty reference leaves behind before the type is resolved.
		val = strings.Trim(val, " \t\r\n")
	}

	if !plain || n.Style&yaml.TaggedStyle != 0 {
		// The style or tag fixes the type, so the text is taken as is.
		n.Value = val
		return nil
	}

	if val == "" {
		// An empty plain scalar resolves to null.
		n.Tag, n.Value = "", ""
		return nil
	}

	// The type is resolved once from the assembled text, as if it had been
	// written in place of the references.
	v, err := resolveScalar(val)
	if err != nil {
		return err
	}
	n.Tag, n.Style, n.Value = v.Tag, v.Style, v.Value
	return nil
}

// substitute replaces the environment variable references in s, a scalar
// written in the given style. The input is consumed left to right so that, as
// the data model requires, a $ produced by a $$ escape is never part of a
// reference.
//
// A quoted or block scalar is complete as written, so a reference in it with
// no closing brace is literal text. In a plain scalar the YAML parser has cut
// the reference short, as in ${NAME:-default # comment}, and it is an error.
func substitute(s string, style yaml.Style) (string, error) {
	out := make([]byte, 0, len(s))
	for s != "" {
		i := strings.IndexByte(s, '$')
		if i < 0 {
			out = append(out, s...)
			break
		}
		out = append(out, s[:i]...)
		s = s[i:]
		rest := strings.TrimLeft(s, "$")
		dollars := len(s) - len(rest)
		s = rest

		// Each $$ pair is an escaped $.
		for range dollars / 2 {
			out = append(out, '$')
		}
		if dollars%2 == 0 || !strings.HasPrefix(s, "{") {
			if dollars%2 == 1 {
				out = append(out, '$')
			}
			continue
		}

		end := strings.IndexByte(s, '}')
		if end < 0 {
			if style&stringStyles == 0 {
				return "", fmt.Errorf(
					"unterminated environment variable reference %q:"+
						" wrap the value in quotes if it contains YAML syntax such as %q", "$"+s, " #",
				)
			}
			out = append(out, '$')
			out = append(out, s...)
			break
		}
		val, err := replaceEnvVar(s[1:end])
		if err != nil {
			return "", err
		}
		out = append(out, val...)
		s = s[end+1:]
	}
	return string(out), nil
}

func replaceEnvVar(in string) (string, error) {
	envVarName, defaultValue := parseEnvVar(in)
	if strings.Contains(envVarName, ":") {
		return "", fmt.Errorf("invalid environment variable name: %s", envVarName)
	}
	if !validationRegexp.MatchString(envVarName) {
		return "", fmt.Errorf("invalid environment variable name: %s", envVarName)
	}

	val := os.Getenv(envVarName)
	if val == "" && defaultValue.valid {
		val = strings.ReplaceAll(defaultValue.data, "$$", "$")
	}
	return val, nil
}

type defaultValue struct {
	data  string
	valid bool
}

func parseEnvVar(in string) (string, defaultValue) {
	in = strings.TrimPrefix(in, "env:")
	const sep = ":-"
	if before, after, ok := strings.Cut(in, sep); ok {
		return before, defaultValue{data: after, valid: true}
	}
	return in, defaultValue{}
}

// resolveScalar parses val on its own and returns the scalar it resolves to.
// A value that resolves to a string is used as written, as the collector does,
// so no quote, comment or line break in it is interpreted. A value that is not
// a scalar is rejected.
func resolveScalar(val string) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(val), &doc); err != nil {
		return nil, fmt.Errorf("invalid value type: %w", err)
	}

	var rawConf any
	if len(doc.Content) > 0 {
		if err := doc.Decode(&rawConf); err != nil {
			return nil, fmt.Errorf("invalid value type: %w", err)
		}
	}

	switch rawConf.(type) {
	case string:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: val}, nil
	case int, int32, int64, float32, float64, bool, time.Time:
		return doc.Content[0], nil
	default:
		return nil, fmt.Errorf(
			"invalid value type: unsupported type=%T for retrieved config,"+
				" ensure that values are wrapped in quotes", rawConf,
		)
	}
}
