// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ec2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
)

const (
	// ec2APIVersion is the version of the EC2 Query API that is called.
	ec2APIVersion = "2016-11-15"
	// ec2SigningName is the SigV4 service name of the EC2 API.
	ec2SigningName = "ec2"
	// maxTagsResponseSize bounds how much of a response is read.
	maxTagsResponseSize = 16 << 20
)

// describeTagsAPI reads the tags of one EC2 instance.
type describeTagsAPI interface {
	// DescribeTags returns one page of the tags of the instance. The token is
	// empty for the first page. The returned token is empty after the last
	// page.
	DescribeTags(ctx context.Context, instanceID, token string) (tagsPage, error)
}

// tagsPage is one page of a DescribeTags response.
type tagsPage struct {
	Tags      []tag
	NextToken string
}

// tag is a tag of an instance. A nil Value means the response had no value.
type tag struct {
	Key   *string
	Value *string
}

// tagsClient calls the EC2 Query API DescribeTags action with a SigV4 signed
// HTTP request. The EC2 service client of the AWS SDK is deliberately not
// used, because it adds a very large dependency to every consumer of the
// detector.
type tagsClient struct {
	httpClient aws.HTTPClient
	creds      aws.CredentialsProvider
	retryer    aws.Retryer
	signer     *v4.Signer
	region     string
	endpoint   string
	// endpointErr is set if the endpoint configuration is invalid. It is
	// returned by every request.
	endpointErr error
	now         func() time.Time
	sleep       func(context.Context, time.Duration) error
}

var _ describeTagsAPI = (*tagsClient)(nil)

func newTagsClientFromConfig(cfg aws.Config, region string) describeTagsAPI {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = awshttp.NewBuildableClient()
	}

	// Unlike the AWS SDK service clients, which copy cfg.RetryMaxAttempts over
	// the retryer of the config, the limit of the retryer wins here. The
	// maximum attempts option is loaded into both, so it takes precedence
	// over AWS_MAX_ATTEMPTS and the max_attempts of the shared config.
	var retryer aws.Retryer
	if cfg.Retryer != nil {
		retryer = cfg.Retryer()
	} else {
		retryer = retry.NewStandard(func(o *retry.StandardOptions) {
			if cfg.RetryMaxAttempts > 0 {
				o.MaxAttempts = cfg.RetryMaxAttempts
			}
		})
	}

	endpoint, endpointErr := resolveEndpoint(cfg, region)

	return &tagsClient{
		httpClient:  httpClient,
		creds:       cfg.Credentials,
		retryer:     retryer,
		signer:      v4.NewSigner(),
		region:      region,
		endpoint:    endpoint,
		endpointErr: endpointErr,
		now:         time.Now,
		sleep:       sleepContext,
	}
}

// endpointSDKID is the SDK ID of the EC2 service, which names the service in
// AWS_ENDPOINT_URL_EC2 and in the services section of the shared config.
const endpointSDKID = "EC2"

// partition holds the DNS suffixes of an AWS partition. They are the same as
// the ones of the endpoint rules of the EC2 service client.
type partition struct {
	// prefix is the prefix of the regions of the partition.
	prefix string
	// dnsSuffix is the suffix of the default and FIPS endpoints.
	dnsSuffix string
	// dualStackDNSSuffix is the suffix of the dual-stack endpoints.
	dualStackDNSSuffix string
}

// partitions lists the partitions that are not the default one. More specific
// prefixes come before the less specific ones.
var partitions = []partition{
	{"cn-", "amazonaws.com.cn", "api.amazonwebservices.com.cn"},
	{"eusc-", "amazonaws.eu", "api.amazonwebservices.eu"},
	{"us-isob-", "sc2s.sgov.gov", "api.aws.scloud"},
	{"us-iso-", "c2s.ic.gov", "api.aws.ic.gov"},
	{"eu-isoe-", "cloud.adc-e.uk", "api.cloud-aws.adc-e.uk"},
	{"us-isof-", "csp.hci.ic.gov", "api.aws.hci.ic.gov"},
}

// defaultPartition is the partition of all other regions, including the ones
// of the aws-us-gov partition.
var defaultPartition = partition{dnsSuffix: "amazonaws.com", dualStackDNSSuffix: "api.aws"}

func partitionOf(region string) partition {
	for _, p := range partitions {
		if strings.HasPrefix(region, p.prefix) {
			return p
		}
	}
	return defaultPartition
}

// resolveEndpoint returns the URL of the EC2 API for the config and region. It
// resolves the same endpoint as the EC2 service client of the AWS SDK:
// a base endpoint wins over the one of the region, and the FIPS and dual-stack
// settings select the variant of the endpoint of the region.
func resolveEndpoint(cfg aws.Config, region string) (string, error) {
	fips, dualStack, err := endpointVariant(cfg)
	if err != nil {
		return "", err
	}

	if base, ok, err := baseEndpoint(cfg); err != nil {
		return "", err
	} else if ok {
		if fips {
			return "", errors.New("invalid configuration: FIPS and custom endpoint are not supported")
		}
		if dualStack {
			return "", errors.New("invalid configuration: dual-stack and custom endpoint are not supported")
		}
		return base, nil
	}

	p := partitionOf(region)
	host := "ec2."
	suffix := p.dnsSuffix
	switch {
	case fips && dualStack:
		host, suffix = "ec2-fips.", p.dualStackDNSSuffix
	case fips:
		// The GovCloud partition has no separate FIPS host name for the EC2
		// API, FIPS requests use the regular one.
		if p == defaultPartition && strings.HasPrefix(region, "us-gov-") {
			break
		}
		host = "ec2-fips."
	case dualStack:
		suffix = p.dualStackDNSSuffix
	}
	return (&url.URL{Scheme: "https", Host: host + region + "." + suffix}).String(), nil
}

// endpointVariant reports if the FIPS and dual-stack endpoints are enabled. The
// settings come from the config sources, which hold AWS_USE_FIPS_ENDPOINT,
// AWS_USE_DUALSTACK_ENDPOINT, the shared config and the load options, as they
// do for the AWS SDK service clients.
func endpointVariant(cfg aws.Config) (fips, dualStack bool, err error) {
	ctx := context.Background()
	for _, source := range cfg.ConfigSources {
		p, ok := source.(interface {
			GetUseFIPSEndpoint(context.Context) (aws.FIPSEndpointState, bool, error)
		})
		if !ok {
			continue
		}
		state, found, err := p.GetUseFIPSEndpoint(ctx)
		if err != nil {
			return false, false, fmt.Errorf("resolve the FIPS endpoint setting: %w", err)
		}
		if found {
			fips = state == aws.FIPSEndpointStateEnabled
			break
		}
	}
	for _, source := range cfg.ConfigSources {
		p, ok := source.(interface {
			GetUseDualStackEndpoint(context.Context) (aws.DualStackEndpointState, bool, error)
		})
		if !ok {
			continue
		}
		state, found, err := p.GetUseDualStackEndpoint(ctx)
		if err != nil {
			return false, false, fmt.Errorf("resolve the dual-stack endpoint setting: %w", err)
		}
		if found {
			dualStack = state == aws.DualStackEndpointStateEnabled
			break
		}
	}
	return fips, dualStack, nil
}

// baseEndpoint returns the endpoint that overrides the one of the region, in
// the same order of precedence as the AWS SDK service clients: the base
// endpoint of the config, which comes from the options of the SDK or from
// AWS_ENDPOINT_URL and the shared config, and then the endpoint of the EC2
// service in AWS_ENDPOINT_URL_EC2 and in the services section of the shared
// config.
func baseEndpoint(cfg aws.Config) (string, bool, error) {
	endpoint, ok := "", false
	if cfg.BaseEndpoint != nil && *cfg.BaseEndpoint != "" {
		endpoint, ok = *cfg.BaseEndpoint, true
	}

	// A global endpoint of the environment is only overridden by a service
	// specific one of the environment.
	_, global := os.LookupEnv("AWS_ENDPOINT_URL")
	_, service := os.LookupEnv("AWS_ENDPOINT_URL_EC2")
	if global && !service {
		return endpoint, ok, nil
	}

	for _, source := range cfg.ConfigSources {
		if p, isIgnorer := source.(interface {
			GetIgnoreConfiguredEndpoints(context.Context) (bool, bool, error)
		}); isIgnorer {
			if ignore, found, _ := p.GetIgnoreConfiguredEndpoints(context.Background()); found && ignore {
				return endpoint, ok, nil
			}
		}
	}
	for _, source := range cfg.ConfigSources {
		p, isProvider := source.(interface {
			GetServiceBaseEndpoint(context.Context, string) (string, bool, error)
		})
		if !isProvider {
			continue
		}
		value, found, err := p.GetServiceBaseEndpoint(context.Background(), endpointSDKID)
		if err != nil {
			return "", false, fmt.Errorf("resolve the endpoint of the EC2 service: %w", err)
		}
		if found && value != "" {
			return value, true, nil
		}
	}
	return endpoint, ok, nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// DescribeTags implements describeTagsAPI. Failed requests are retried
// according to the retryer.
func (c *tagsClient) DescribeTags(ctx context.Context, instanceID, token string) (tagsPage, error) {
	body := describeTagsBody(instanceID, token)

	// The retry token of the previous failed attempt is released with the
	// result of the next attempt, as the retry middleware of the AWS SDK does.
	// It gives back retry quota after a success.
	releaseRetryToken := func(error) error { return nil }
	for attempt := 1; ; attempt++ {
		page, err := c.send(ctx, body)
		if releaseErr := releaseRetryToken(err); releaseErr != nil && err != nil {
			return tagsPage{}, fmt.Errorf("failed to release retry token after request error: %w", err)
		}
		if err == nil {
			return page, nil
		}
		if ctx.Err() != nil || attempt >= c.retryer.MaxAttempts() || !c.retryer.IsErrorRetryable(err) {
			return tagsPage{}, err
		}
		var tokenErr error
		releaseRetryToken, tokenErr = c.retryer.GetRetryToken(ctx, err)
		if tokenErr != nil {
			return tagsPage{}, fmt.Errorf("%w: %w", err, tokenErr)
		}
		delay, delayErr := c.retryer.RetryDelay(attempt, err)
		if delayErr != nil {
			return tagsPage{}, fmt.Errorf("%w: %w", err, delayErr)
		}
		if sleepErr := c.sleep(ctx, delay); sleepErr != nil {
			return tagsPage{}, fmt.Errorf("%w: %w", err, sleepErr)
		}
	}
}

// describeTagsBody returns the form encoded DescribeTags request parameters.
func describeTagsBody(instanceID, token string) string {
	v := url.Values{}
	v.Set("Action", "DescribeTags")
	v.Set("Version", ec2APIVersion)
	v.Set("Filter.1.Name", "resource-id")
	v.Set("Filter.1.Value.1", instanceID)
	v.Set("Filter.2.Name", "resource-type")
	v.Set("Filter.2.Value.1", "instance")
	if token != "" {
		v.Set("NextToken", token)
	}
	// Encode sorts by key, which keeps the request deterministic.
	return v.Encode()
}

// send makes and signs one request.
func (c *tagsClient) send(ctx context.Context, body string) (tagsPage, error) {
	if c.endpointErr != nil {
		return tagsPage{}, c.endpointErr
	}
	if c.creds == nil {
		return tagsPage{}, errors.New("no AWS credentials provider")
	}
	creds, err := c.creds.Retrieve(ctx)
	if err != nil {
		return tagsPage{}, fmt.Errorf("retrieve credentials: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, strings.NewReader(body))
	if err != nil {
		return tagsPage{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set("Accept", "text/xml")

	sum := sha256.Sum256([]byte(body))
	if err := c.signer.SignHTTP(ctx, creds, req, hex.EncodeToString(sum[:]), ec2SigningName, c.region, c.now()); err != nil {
		return tagsPage{}, fmt.Errorf("sign request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return tagsPage{}, fmt.Errorf("DescribeTags request: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTagsResponseSize))
	if err != nil {
		return tagsPage{}, fmt.Errorf("read DescribeTags response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return tagsPage{}, parseAPIError(resp.StatusCode, data)
	}

	var out describeTagsResponse
	if err := xml.NewDecoder(bytes.NewReader(data)).Decode(&out); err != nil {
		return tagsPage{}, fmt.Errorf("decode DescribeTags response: %w", err)
	}
	page := tagsPage{NextToken: out.NextToken}
	for _, item := range out.TagSet.Items {
		page.Tags = append(page.Tags, tag{Key: item.Key, Value: item.Value})
	}
	return page, nil
}

// describeTagsResponse is the XML of a successful DescribeTags response.
type describeTagsResponse struct {
	XMLName   xml.Name `xml:"DescribeTagsResponse"`
	NextToken string   `xml:"nextToken"`
	TagSet    struct {
		Items []struct {
			Key   *string `xml:"key"`
			Value *string `xml:"value"`
		} `xml:"item"`
	} `xml:"tagSet"`
}

// errorResponse is the XML of an EC2 error response.
type errorResponse struct {
	Errors []struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	} `xml:"Errors>Error"`
	RequestID string `xml:"RequestID"`
}

// apiError is an error response of the EC2 API. It implements
// [smithy.APIError] and exposes the HTTP status so the AWS retryer can decide
// if it is retryable.
type apiError struct {
	status    int
	code      string
	message   string
	requestID string
}

var _ smithy.APIError = (*apiError)(nil)

func parseAPIError(status int, data []byte) error {
	e := &apiError{status: status, code: "UnknownError", message: http.StatusText(status)}
	var resp errorResponse
	if err := xml.Unmarshal(data, &resp); err == nil {
		e.requestID = resp.RequestID
		if len(resp.Errors) > 0 {
			if resp.Errors[0].Code != "" {
				e.code = resp.Errors[0].Code
			}
			if resp.Errors[0].Message != "" {
				e.message = resp.Errors[0].Message
			}
		}
	}
	return e
}

func (e *apiError) Error() string {
	s := fmt.Sprintf("DescribeTags: https response error StatusCode: %d", e.status)
	if e.requestID != "" {
		s += ", RequestID: " + e.requestID
	}
	return s + ", api error " + e.code + ": " + e.message
}

func (e *apiError) ErrorCode() string    { return e.code }
func (e *apiError) ErrorMessage() string { return e.message }

func (e *apiError) ErrorFault() smithy.ErrorFault {
	if e.status >= 500 {
		return smithy.FaultServer
	}
	return smithy.FaultClient
}

// HTTPStatusCode returns the HTTP status of the response.
func (e *apiError) HTTPStatusCode() int { return e.status }
