// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package x provides experimental OpenTelemetry declarative configuration support.
// Use [ParseYAML] to parse a configuration and [NewSDK] to create the configured
// SDK components.
// [ParseYAMLStrict] additionally validates resolved input against the schema
// used to generate the experimental model.
package x
