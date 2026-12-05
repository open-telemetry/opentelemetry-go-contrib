// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"testing"

	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

func TestResourceExcludesProcessCommandArgs(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "dice-test")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")

	res, err := newResource(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	attrs := res.Set()
	if attrs.HasValue(semconv.ProcessCommandArgsKey) {
		t.Error("resource contains process.command_args")
	}
	if pid, ok := attrs.Value(semconv.ProcessPIDKey); !ok || pid.AsInt64() != int64(os.Getpid()) {
		t.Errorf("expected process.pid %d, got %v", os.Getpid(), pid)
	}
	if serviceName, ok := attrs.Value(semconv.ServiceNameKey); !ok || serviceName.AsString() != "dice-test" {
		t.Errorf("expected service.name dice-test, got %v", serviceName)
	}
}
