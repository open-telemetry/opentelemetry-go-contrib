// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package otelconf can be used to parse a configuration file that follows
// the JSON Schema defined by the OpenTelemetry Configuration schema. Different
// versions of the schema are supported by the code in the directory that
// matches the version number of the schema. For example, the import
// go.opentelemetry.io/contrib/otelconf/v0.3.0 includes code that supports the
// v0.3.0 release of the configuration schema.
//
// # Environment variable substitution
//
// [ParseYAML] substitutes environment variable references of the form
// ${NAME}, ${env:NAME} and ${NAME:-default} in scalar values, as described by
// the declarative configuration data model. $$ is an escaped $. References in
// mapping keys and comments are not substituted.
//
// The configuration is parsed as YAML before any value is substituted, so a
// value can never add structure to the document. A reference therefore has to
// be a complete YAML scalar as written:
//
//   - In a plain scalar, " #" starts a comment and cuts the reference short,
//     which is an error. Quote a reference whose default contains it:
//     name: "${SERVICE_NAME:-default # label}".
//   - In a flow collection, quote the reference: [ "${LIMIT}", 10 ]. Use a tag
//     to keep a type: [ !!int "${LIMIT}", 10 ]. A block sequence needs neither.
//
// The type of a plain scalar is resolved from its text after substitution, so
// ${LIMIT} with LIMIT=10 is an integer and "${LIMIT}" is a string. A value
// that resolves to a string is used as written. A value that is a mapping or a
// sequence is an error. Quoted, block and tagged scalars take the value as
// text.
package otelconf
