// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !omit_detector_aws_lambda

package x

import (
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkresource "go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

func TestCreateSDKWithPartialLambdaResource(t *testing.T) {
	const childProcessEnv = "OTELCONF_PARTIAL_LAMBDA_RESOURCE_TEST"

	if os.Getenv(childProcessEnv) != "1" {
		cmd := exec.CommandContext(
			t.Context(),
			os.Args[0],
			"-test.v",
			"-test.run=^TestCreateSDKWithPartialLambdaResource$",
		)
		cmd.Env = append(os.Environ(), childProcessEnv+"=1")

		output, err := cmd.CombinedOutput()
		require.NoError(t, err, string(output))
		return
	}

	t.Setenv("AWS_LAMBDA_FUNCTION_NAME", "testFunction")
	t.Setenv("AWS_LAMBDA_METADATA_API", "invalid:9001")
	t.Setenv("AWS_LAMBDA_METADATA_TOKEN", "test-token")

	var handledErr error
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		handledErr = err
	}))

	sdk, err := CreateSDK(
		WithContext(t.Context()),
		WithOpenTelemetryConfiguration(OpenTelemetryConfiguration{
			Resource: &Resource{
				DetectionDevelopment: &ExperimentalResourceDetection{
					Detectors: []ExperimentalResourceDetector{
						{AWSLambda: ExperimentalAWSLambdaResourceDetector{}},
					},
				},
			},
		}),
	)
	require.NoError(t, err)
	require.NotNil(t, sdk.Resource())
	assert.Contains(t, sdk.Resource().Attributes(), semconv.FaaSName("testFunction"))
	assert.ErrorIs(t, handledErr, sdkresource.ErrPartialResource)
	require.NoError(t, sdk.Shutdown(t.Context()))
}

func TestCreateSDKWithPartialLambdaResourceAndSchemaConflict(t *testing.T) {
	t.Setenv("AWS_LAMBDA_FUNCTION_NAME", "testFunction")
	t.Setenv("AWS_LAMBDA_METADATA_API", "invalid:9001")
	t.Setenv("AWS_LAMBDA_METADATA_TOKEN", "test-token")

	_, err := CreateSDK(
		WithContext(t.Context()),
		WithOpenTelemetryConfiguration(OpenTelemetryConfiguration{
			Resource: &Resource{
				SchemaUrl: new("conflicting-schema"),
				DetectionDevelopment: &ExperimentalResourceDetection{
					Detectors: []ExperimentalResourceDetector{
						{AWSLambda: ExperimentalAWSLambdaResourceDetector{}},
					},
				},
			},
		}),
	)
	require.ErrorIs(t, err, sdkresource.ErrSchemaURLConflict)
	require.ErrorIs(t, err, sdkresource.ErrPartialResource)
}
