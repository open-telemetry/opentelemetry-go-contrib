// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package main

import "testing"

func TestDetectLambdaResourceContinuesWithPartialResource(t *testing.T) {
	t.Setenv("AWS_LAMBDA_FUNCTION_NAME", "testFunction")
	t.Setenv("AWS_LAMBDA_METADATA_API", "invalid:9001")
	t.Setenv("AWS_LAMBDA_METADATA_TOKEN", "test-token")

	res, err := detectLambdaResource(t.Context())
	if err != nil {
		t.Fatalf("detectLambdaResource() error = %v", err)
	}
	if res == nil {
		t.Fatal("detectLambdaResource() returned a nil resource")
	}

	for _, kv := range res.Attributes() {
		if kv.Key == "faas.name" && kv.Value.AsString() == "testFunction" {
			return
		}
	}
	t.Fatal("partial resource did not retain the Lambda function name")
}
