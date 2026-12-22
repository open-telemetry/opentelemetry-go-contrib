// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package otelconf provides OpenTelemetry declarative configuration support.
// Use [ParseYAML] to parse a configuration and [NewSDK] to create the configured
// SDK components.
//
// The OTLP exporters load their client certificate and key again when one of
// the files changes, so that the connections they open from then on present
// the new certificate. A connection that is already open keeps its
// certificate. If the files can't be loaded, for example while they are being
// replaced, the exporters keep the previous certificate and report the error
// to the global error handler. The CA certificate is only read when an
// exporter is created.
package otelconf
