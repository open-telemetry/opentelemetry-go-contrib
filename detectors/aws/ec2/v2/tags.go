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
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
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
	retryer    aws.RetryerV2
	// tokenPerAttempt is set for a retryer that rate limits every attempt.
	tokenPerAttempt bool
	signer          *v4.Signer
	region          string
	endpoint        string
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
	var retryer aws.RetryerV2
	if cfg.Retryer != nil {
		retryer = asRetryerV2(cfg.Retryer())
	} else {
		// As the EC2 service client, honor the retry mode of the config.
		standardOpt := func(o *retry.StandardOptions) {
			if cfg.RetryMaxAttempts > 0 {
				o.MaxAttempts = cfg.RetryMaxAttempts
			}
		}
		switch cfg.RetryMode {
		case aws.RetryModeAdaptive:
			retryer = retry.NewAdaptiveMode(func(o *retry.AdaptiveModeOptions) {
				o.StandardOptions = append(o.StandardOptions, standardOpt)
			})
		default:
			retryer = retry.NewStandard(standardOpt)
		}
	}

	_, adaptive := retryer.(*retry.AdaptiveMode)
	endpoint, endpointErr := resolveEndpoint(cfg, region)

	return &tagsClient{
		httpClient:      httpClient,
		creds:           cfg.Credentials,
		retryer:         retryer,
		tokenPerAttempt: adaptive,
		signer:          v4.NewSigner(),
		region:          region,
		endpoint:        endpoint,
		endpointErr:     endpointErr,
		now:             time.Now,
		sleep:           sleepContext,
	}
}

// asRetryerV2 returns the retryer as a [aws.RetryerV2]. A retryer without
// attempt tokens gets one that does nothing, as in the AWS SDK.
func asRetryerV2(r aws.Retryer) aws.RetryerV2 {
	if v2, ok := r.(aws.RetryerV2); ok {
		return v2
	}
	return noAttemptTokenRetryer{r}
}

// noAttemptTokenRetryer adds attempt tokens to a retryer that has none.
type noAttemptTokenRetryer struct{ aws.Retryer }

// GetAttemptToken returns the initial token of the retryer, as the retryers of
// the AWS SDK do, so that successful requests give back retry quota.
func (n noAttemptTokenRetryer) GetAttemptToken(context.Context) (func(error) error, error) {
	return n.GetInitialToken(), nil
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
	// specific one of the environment. As in the EC2 service client, a
	// variable counts here once it is exported, even if it is empty.
	_, global := os.LookupEnv("AWS_ENDPOINT_URL")
	_, service := os.LookupEnv("AWS_ENDPOINT_URL_EC2")
	if global && !service {
		return endpoint, ok, nil
	}

	// The first source that sets it wins, so an explicit false of the
	// environment is not overridden by a true of the shared config.
	if ignore, found, _ := awsconfig.GetIgnoreConfiguredEndpoints(context.Background(), cfg.ConfigSources); found && ignore {
		return endpoint, ok, nil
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

	// The attempt token of the first attempt gives back retry quota after a
	// success, and the retry token of a failed attempt is released with the
	// result of the next one, as the retry middleware of the AWS SDK does.
	// The adaptive retryer also rate limits every later attempt. Its token
	// gives back the no-retry increment again after a successful retry, which
	// the SDK avoids with retry metadata that is not exported, so a standard
	// retryer only takes the token of the first attempt.
	releaseRetryToken := func(error) error { return nil }
	for attempt := 1; ; attempt++ {
		releaseAttemptToken := func(error) error { return nil }
		if attempt == 1 || c.tokenPerAttempt {
			var tokenErr error
			releaseAttemptToken, tokenErr = c.retryer.GetAttemptToken(ctx)
			if tokenErr != nil {
				return tagsPage{}, fmt.Errorf("failed to get retry send token: %w", tokenErr)
			}
		}
		page, err := c.send(ctx, body)
		if releaseErr := releaseRetryToken(err); releaseErr != nil && err != nil {
			return tagsPage{}, fmt.Errorf("failed to release retry token after request error: %w", err)
		}
		if releaseErr := releaseAttemptToken(err); releaseErr != nil && err != nil {
			return tagsPage{}, fmt.Errorf("failed to release initial token after request error: %w", err)
		}
		if err == nil {
			return page, nil
		}
		if ctx.Err() != nil || attempt >= c.retryer.MaxAttempts() || !c.retryer.IsErrorRetryable(err) {
			return tagsPage{}, err
		}
		var retryTokenErr error
		releaseRetryToken, retryTokenErr = c.retryer.GetRetryToken(ctx, err)
		if retryTokenErr != nil {
			return tagsPage{}, fmt.Errorf("%w: %w", err, retryTokenErr)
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
		// Wrap the error as the transport of the AWS SDK does, the retryer
		// only retries a failed send if it is a request send error.
		err = &smithyhttp.RequestSendError{Err: err}
		select {
		case <-ctx.Done():
			err = &smithy.CanceledError{Err: ctx.Err()}
		default:
		}
		return tagsPage{}, fmt.Errorf("DescribeTags request: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTagsResponseSize))
	if err != nil {
		return tagsPage{}, fmt.Errorf("read DescribeTags response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return tagsPage{}, parseAPIError(resp, data)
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

// parseAPIError returns the error of an error response of the EC2 API. As in
// the AWS SDK, the response is wrapped in an [awshttp.ResponseError] around a
// [smithy.GenericAPIError], so the retryer sees the HTTP status and treats an
// unmodeled error, such as a 429 response with an unknown code, as retryable.
func parseAPIError(resp *http.Response, data []byte) error {
	apiErr := &smithy.GenericAPIError{Code: "UnknownError", Message: http.StatusText(resp.StatusCode)}
	if resp.StatusCode >= http.StatusInternalServerError {
		apiErr.Fault = smithy.FaultServer
	} else {
		apiErr.Fault = smithy.FaultClient
	}
	var requestID string
	var out errorResponse
	if err := xml.Unmarshal(data, &out); err == nil {
		requestID = out.RequestID
		if len(out.Errors) > 0 {
			if out.Errors[0].Code != "" {
				apiErr.Code = out.Errors[0].Code
			}
			if out.Errors[0].Message != "" {
				apiErr.Message = out.Errors[0].Message
			}
		}
	}
	return &smithy.OperationError{
		ServiceID:     endpointSDKID,
		OperationName: "DescribeTags",
		Err: &awshttp.ResponseError{
			ResponseError: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{Response: resp},
				Err:      apiErr,
			},
			RequestID: requestID,
		},
	}
}
