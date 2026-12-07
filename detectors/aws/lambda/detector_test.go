// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package lambda

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

// successfully return resource when process is running on Amazon Lambda environment.
func TestDetectSuccess(t *testing.T) {
	setLambdaEnv(t)

	attributes := []attribute.KeyValue{
		semconv.CloudProviderAWS,
		semconv.CloudPlatformAWSLambda,
		semconv.FaaSName("testFunction"),
		semconv.CloudRegion("us-texas-1"),
		semconv.FaaSVersion("$LATEST"),
		semconv.FaaSInstance("2023/01/01/[$LATEST]5d1edb9e525d486696cf01a3503487bc"),
		semconv.AWSLogStreamNames("2023/01/01/[$LATEST]5d1edb9e525d486696cf01a3503487bc"),
		semconv.AWSLogGroupNames("/aws/lambda/testFunction"),
		semconv.FaaSMaxMemory(128 * miB),
	}
	expectedResource := resource.NewWithAttributes(semconv.SchemaURL, attributes...)
	detector := NewResourceDetector()
	res, err := detector.Detect(t.Context())

	assert.NoError(t, err, "Detector unexpectedly returned error")
	assert.Equal(t, expectedResource, res, "Resource returned is incorrect")
}

// return empty resource and no error when not running on lambda.
func TestReturnsIfNoEnvVars(t *testing.T) {
	os.Clearenv()
	detector := NewResourceDetector()
	res, err := detector.Detect(t.Context())

	assert.NoError(t, err, "Detector unexpectedly returned error when not running on Lambda")
	assert.Empty(t, res.Attributes())
}

// only emit attributes whose environment variable is actually set: an unset
// variable must not surface as an empty-string attribute.
func TestDetectPartialEnv(t *testing.T) {
	os.Clearenv()
	t.Setenv(lambdaFunctionNameEnvVar, "testFunction")

	detector := NewResourceDetector()
	res, err := detector.Detect(t.Context())

	assert.NoError(t, err, "Detector unexpectedly returned error")
	assert.ElementsMatch(t, []attribute.KeyValue{
		semconv.CloudProviderAWS,
		semconv.CloudPlatformAWSLambda,
		semconv.FaaSName("testFunction"),
	}, res.Attributes())
}

// an unparsable memory limit is skipped rather than reported as zero.
func TestDetectInvalidMemoryLimit(t *testing.T) {
	os.Clearenv()
	t.Setenv(lambdaFunctionNameEnvVar, "testFunction")
	t.Setenv(lambdaMemoryLimitEnvVar, "not-a-number")

	detector := NewResourceDetector()
	res, err := detector.Detect(t.Context())

	assert.NoError(t, err, "Detector unexpectedly returned error")
	for _, kv := range res.Attributes() {
		assert.NotEqual(t, semconv.FaaSMaxMemoryKey, kv.Key)
	}
}

func TestDetectWithAttributeFilter(t *testing.T) {
	setLambdaEnv(t)

	detector := NewResourceDetector(WithAttributeFilter(func(kv attribute.KeyValue) bool {
		return kv.Key == semconv.FaaSNameKey
	}))
	res, err := detector.Detect(t.Context())

	assert.NoError(t, err, "Detector unexpectedly returned error")
	assert.Equal(t, []attribute.KeyValue{semconv.FaaSName("testFunction")}, res.Attributes())
}

func TestDetectAvailabilityZone(t *testing.T) {
	setLambdaEnv(t)
	t.Setenv(lambdaMetadataAPIEnvVar, "169.254.100.1:9001")
	t.Setenv(lambdaMetadataTokenEnvVar, "test-token")

	detector := NewResourceDetector()
	var requestMade bool
	detector.metadataClient = &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			requestMade = true
			assert.Equal(t, http.MethodGet, req.Method)
			assert.Equal(t, "169.254.100.1:9001", req.URL.Host)
			assert.Equal(t, "/2026-01-15/metadata/execution-environment", req.URL.Path)
			assert.Equal(t, "Bearer test-token", req.Header.Get("Authorization"))
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"AvailabilityZoneID":"use1-az1"}`)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}),
	}

	res, err := detector.Detect(t.Context())
	require.NoError(t, err)
	assert.True(t, requestMade)
	assert.Contains(t, res.Attributes(), semconv.CloudAvailabilityZone("use1-az1"))
}

func TestDetectAvailabilityZoneDisabled(t *testing.T) {
	setLambdaEnv(t)
	t.Setenv(lambdaMetadataAPIEnvVar, "169.254.100.1:9001")
	t.Setenv(lambdaMetadataTokenEnvVar, "test-token")

	detector := NewResourceDetector(WithAvailabilityZoneDetection(false))
	var requestMade bool
	detector.metadataClient = &http.Client{
		Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			requestMade = true
			return nil, nil
		}),
	}

	res, err := detector.Detect(t.Context())
	require.NoError(t, err)
	assert.False(t, requestMade)
	for _, kv := range res.Attributes() {
		assert.NotEqual(t, semconv.CloudAvailabilityZoneKey, kv.Key)
	}
}

func TestDetectAvailabilityZoneReturnsAPIError(t *testing.T) {
	setLambdaEnv(t)
	t.Setenv(lambdaMetadataAPIEnvVar, "169.254.100.1:9001")
	t.Setenv(lambdaMetadataTokenEnvVar, "test-token")

	detector := NewResourceDetector()
	detector.metadataClient = &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Status:     "401 Unauthorized",
				Body:       io.NopCloser(strings.NewReader("")),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}),
	}

	res, err := detector.Detect(t.Context())
	assert.ErrorContains(t, err, "Lambda metadata API returned 401 Unauthorized")
	assert.ErrorIs(t, err, resource.ErrPartialResource)
	require.NotNil(t, res)
	assert.Contains(t, res.Attributes(), semconv.FaaSName("testFunction"))
}

func TestDetectAvailabilityZoneTimeout(t *testing.T) {
	setLambdaEnv(t)
	t.Setenv(lambdaMetadataAPIEnvVar, "169.254.100.1:9001")
	t.Setenv(lambdaMetadataTokenEnvVar, "test-token")

	detector := NewResourceDetector()
	requestStarted := make(chan struct{})
	detector.metadataClient.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		close(requestStarted)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})

	type result struct {
		res *resource.Resource
		err error
	}
	resultCh := make(chan result, 1)
	go func() {
		res, err := detector.Detect(t.Context())
		resultCh <- result{res: res, err: err}
	}()

	select {
	case <-requestStarted:
	case <-time.After(lambdaMetadataTimeout):
		t.Fatal("metadata request did not start")
	}

	select {
	case result := <-resultCh:
		assert.ErrorIs(t, result.err, resource.ErrPartialResource)
		require.NotNil(t, result.res)
		assert.Contains(t, result.res.Attributes(), semconv.FaaSName("testFunction"))
	case <-time.After(2 * lambdaMetadataTimeout):
		t.Fatal("metadata request did not time out")
	}
}

func TestDetectAvailabilityZoneCallerCancellation(t *testing.T) {
	setLambdaEnv(t)
	t.Setenv(lambdaMetadataAPIEnvVar, "169.254.100.1:9001")
	t.Setenv(lambdaMetadataTokenEnvVar, "test-token")

	detector := NewResourceDetector()
	requestStarted := make(chan struct{})
	detector.metadataClient.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		close(requestStarted)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})

	ctx, cancel := context.WithCancel(t.Context())
	type result struct {
		res *resource.Resource
		err error
	}
	resultCh := make(chan result, 1)
	go func() {
		res, err := detector.Detect(ctx)
		resultCh <- result{res: res, err: err}
	}()

	select {
	case <-requestStarted:
	case <-time.After(lambdaMetadataTimeout):
		cancel()
		t.Fatal("metadata request did not start")
	}
	cancel()

	select {
	case result := <-resultCh:
		assert.ErrorIs(t, result.err, resource.ErrPartialResource)
		require.NotNil(t, result.res)
		assert.Contains(t, result.res.Attributes(), semconv.FaaSName("testFunction"))
	case <-time.After(lambdaMetadataTimeout):
		t.Fatal("metadata request did not stop after caller cancellation")
	}
}

func TestDetectAvailabilityZoneDoesNotFollowRedirect(t *testing.T) {
	setLambdaEnv(t)
	t.Setenv(lambdaMetadataAPIEnvVar, "169.254.100.1:9001")
	t.Setenv(lambdaMetadataTokenEnvVar, "test-token")

	detector := NewResourceDetector()
	requests := 0
	detector.metadataClient.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if requests == 1 {
			return &http.Response{
				StatusCode: http.StatusFound,
				Status:     "302 Found",
				Header:     http.Header{"Location": []string{"http://203.0.113.1:9001/redirected"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"AvailabilityZoneID":"redirected"}`)),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})

	_, err := detector.Detect(t.Context())
	assert.ErrorContains(t, err, "Lambda metadata API returned 302 Found")
	assert.Equal(t, 1, requests)
}

func TestDetectAvailabilityZoneRejectsNonLinkLocalAddress(t *testing.T) {
	setLambdaEnv(t)
	t.Setenv(lambdaMetadataAPIEnvVar, "203.0.113.1:9001")
	t.Setenv(lambdaMetadataTokenEnvVar, "test-token")

	detector := NewResourceDetector()
	var requestMade bool
	detector.metadataClient = &http.Client{
		Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			requestMade = true
			return nil, nil
		}),
	}

	res, err := detector.Detect(t.Context())
	assert.ErrorContains(t, err, "Lambda metadata API address must be link-local")
	assert.False(t, requestMade)
	require.NotNil(t, res)
	assert.Contains(t, res.Attributes(), semconv.FaaSName("testFunction"))
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// setLambdaEnv puts the process in a Lambda-like environment so the detector
// returns a populated resource rather than an empty one.
func setLambdaEnv(t *testing.T) {
	t.Helper()
	t.Setenv(lambdaFunctionNameEnvVar, "testFunction")
	t.Setenv(awsRegionEnvVar, "us-texas-1")
	t.Setenv(lambdaFunctionVersionEnvVar, "$LATEST")
	t.Setenv(lambdaLogGroupNameEnvVar, "/aws/lambda/testFunction")
	t.Setenv(lambdaLogStreamNameEnvVar, "2023/01/01/[$LATEST]5d1edb9e525d486696cf01a3503487bc")
	t.Setenv(lambdaMemoryLimitEnvVar, "128")
	t.Setenv(lambdaMetadataAPIEnvVar, "")
	t.Setenv(lambdaMetadataTokenEnvVar, "")
}

// TestComposition_MergeWithDefault guards against schema URL drift between this
// detector and the SDK. [resource.Merge] reports [resource.ErrSchemaURLConflict]
// and drops the schema URL when the two disagree, so this fails as soon as the
// semconv version here and the one behind [resource.Default] diverge.
func TestComposition_MergeWithDefault(t *testing.T) {
	setLambdaEnv(t)

	detected, err := NewResourceDetector().Detect(t.Context())
	require.NoError(t, err)

	merged, err := resource.Merge(resource.Default(), detected)
	require.NoError(t, err)
	assert.NotErrorIs(t, err, resource.ErrSchemaURLConflict)
	assert.Equal(t, resource.Default().SchemaURL(), merged.SchemaURL())
}

// TestComposition_WithCoreDetectors asserts this detector composes with the
// detectors built into the SDK.
func TestComposition_WithCoreDetectors(t *testing.T) {
	setLambdaEnv(t)

	res, err := resource.New(t.Context(),
		resource.WithDetectors(NewResourceDetector()),
		resource.WithHost(),
		resource.WithOS(),
		resource.WithProcessPID(),
		resource.WithTelemetrySDK(),
	)
	require.NoError(t, err)
	assert.Equal(t, resource.Default().SchemaURL(), res.SchemaURL())
}

func TestComposition_WithDetectorsRetainsAttributesOnMetadataFailure(t *testing.T) {
	setLambdaEnv(t)
	t.Setenv(lambdaMetadataAPIEnvVar, "169.254.100.1:9001")
	t.Setenv(lambdaMetadataTokenEnvVar, "test-token")

	detector := NewResourceDetector()
	detector.metadataClient.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Status:     "401 Unauthorized",
			Body:       io.NopCloser(strings.NewReader("")),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})

	res, err := resource.New(t.Context(), resource.WithDetectors(detector))
	require.ErrorIs(t, err, resource.ErrPartialResource)
	assert.ErrorContains(t, err, "Lambda metadata API returned 401 Unauthorized")
	require.NotNil(t, res)
	assert.Contains(t, res.Attributes(), semconv.FaaSName("testFunction"))
}
