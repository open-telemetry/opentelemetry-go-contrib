// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package lambda provides a resource detector for AWS Lambda.
package lambda

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

// For a complete list of reserved environment variables in Lambda, see:
// https://docs.aws.amazon.com/lambda/latest/dg/configuration-envvars.html
const (
	lambdaFunctionNameEnvVar    = "AWS_LAMBDA_FUNCTION_NAME"
	awsRegionEnvVar             = "AWS_REGION"
	lambdaFunctionVersionEnvVar = "AWS_LAMBDA_FUNCTION_VERSION"
	lambdaLogGroupNameEnvVar    = "AWS_LAMBDA_LOG_GROUP_NAME"
	lambdaLogStreamNameEnvVar   = "AWS_LAMBDA_LOG_STREAM_NAME"
	lambdaMemoryLimitEnvVar     = "AWS_LAMBDA_FUNCTION_MEMORY_SIZE"
	lambdaMetadataAPIEnvVar     = "AWS_LAMBDA_METADATA_API"
	lambdaMetadataTokenEnvVar   = "AWS_LAMBDA_METADATA_TOKEN" //nolint:gosec // Environment variable name, not a credential.
	lambdaMetadataEndpoint      = "/2026-01-15/metadata/execution-environment"
	lambdaMetadataTimeout       = time.Second
	miB                         = 1 << 20
)

var empty = resource.Empty()

type config struct {
	filter                    attribute.Filter
	availabilityZoneDetection bool
}

// Option configures a [ResourceDetector].
type Option interface {
	apply(*config)
}

type optionFunc func(*config)

func (f optionFunc) apply(c *config) { f(c) }

// WithAttributeFilter sets a filter that controls which detected attributes are
// included in the returned resource. Only attributes for which filter returns
// true are included. By default all attributes are included.
func WithAttributeFilter(filter attribute.Filter) Option {
	return optionFunc(func(c *config) { c.filter = filter })
}

// WithAvailabilityZoneDetection enables or disables querying the Lambda
// metadata API for the cloud.availability_zone resource attribute. It is
// enabled by default.
func WithAvailabilityZoneDetection(enabled bool) Option {
	return optionFunc(func(c *config) { c.availabilityZoneDetection = enabled })
}

// ResourceDetector collects resource information from the AWS Lambda environment.
type ResourceDetector struct {
	cfg            config
	metadataClient *http.Client
}

// Compile-time interface assertion.
var _ resource.Detector = (*ResourceDetector)(nil)

// NewResourceDetector returns a [resource.Detector] that detects resource
// attributes on AWS Lambda.
func NewResourceDetector(opts ...Option) *ResourceDetector {
	cfg := config{availabilityZoneDetection: true}
	for _, opt := range opts {
		opt.apply(&cfg)
	}
	return &ResourceDetector{
		cfg: cfg,
		metadataClient: &http.Client{
			Timeout:       lambdaMetadataTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{
				Proxy:             nil,
				DisableKeepAlives: true,
				DialContext: (&net.Dialer{
					Timeout: lambdaMetadataTimeout,
				}).DialContext,
			},
		},
	}
}

// Detect collects resource attributes available when running on lambda.
func (d *ResourceDetector) Detect(ctx context.Context) (*resource.Resource, error) {
	// Lambda resources come from ENV
	lambdaName := os.Getenv(lambdaFunctionNameEnvVar)
	if lambdaName == "" {
		return empty, nil
	}

	attrs := []attribute.KeyValue{
		semconv.CloudProviderAWS,
		semconv.CloudPlatformAWSLambda,
		semconv.FaaSName(lambdaName),
	}

	var metadataErr error
	if d.cfg.availabilityZoneDetection {
		availabilityZone, err := d.detectAvailabilityZone(ctx)
		if err != nil {
			metadataErr = err
		} else if availabilityZone != "" {
			attrs = append(attrs, semconv.CloudAvailabilityZone(availabilityZone))
		}
	}

	if v, ok := os.LookupEnv(awsRegionEnvVar); ok {
		attrs = append(attrs, semconv.CloudRegion(v))
	}
	if v, ok := os.LookupEnv(lambdaFunctionVersionEnvVar); ok {
		attrs = append(attrs, semconv.FaaSVersion(v))
	}
	// The instance attribute corresponds to the log stream name for AWS lambda,
	// see the FaaS resource specification for more details.
	if v, ok := os.LookupEnv(lambdaLogStreamNameEnvVar); ok {
		attrs = append(attrs, semconv.FaaSInstance(v), semconv.AWSLogStreamNames(v))
	}
	if v, ok := os.LookupEnv(lambdaLogGroupNameEnvVar); ok {
		attrs = append(attrs, semconv.AWSLogGroupNames(v))
	}
	// faas.max_memory is measured in bytes, the environment variable reports MiB.
	if maxMemory, err := strconv.Atoi(os.Getenv(lambdaMemoryLimitEnvVar)); err == nil {
		attrs = append(attrs, semconv.FaaSMaxMemory(maxMemory*miB))
	}

	if d.cfg.filter != nil {
		filtered := attrs[:0]
		for _, kv := range attrs {
			if d.cfg.filter(kv) {
				filtered = append(filtered, kv)
			}
		}
		attrs = filtered
	}

	res := resource.NewWithAttributes(semconv.SchemaURL, attrs...)
	if metadataErr != nil {
		return res, fmt.Errorf("%w: %w", resource.ErrPartialResource, metadataErr)
	}
	return res, nil
}

func (d *ResourceDetector) detectAvailabilityZone(ctx context.Context) (string, error) {
	apiAddress := os.Getenv(lambdaMetadataAPIEnvVar)
	token := os.Getenv(lambdaMetadataTokenEnvVar)
	if apiAddress == "" && token == "" {
		return "", nil
	}
	if apiAddress == "" || token == "" {
		return "", errors.New("lambda metadata API address and token must both be set")
	}

	host, port, err := net.SplitHostPort(apiAddress)
	if err != nil {
		return "", fmt.Errorf("invalid Lambda metadata API address: %w", err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLinkLocalUnicast() {
		return "", errors.New("lambda metadata API address must be link-local")
	}

	endpoint := url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(host, port),
		Path:   lambdaMetadataEndpoint,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), http.NoBody)
	if err != nil {
		return "", fmt.Errorf("create Lambda metadata API request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := d.metadataClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request Lambda metadata API: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("lambda metadata API returned %s", resp.Status)
	}

	var metadata struct {
		AvailabilityZoneID string
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&metadata); err != nil {
		return "", fmt.Errorf("decode Lambda metadata API response: %w", err)
	}
	if metadata.AvailabilityZoneID == "" {
		return "", errors.New("lambda metadata API response is missing AvailabilityZoneID")
	}

	return metadata.AvailabilityZoneID, nil
}
