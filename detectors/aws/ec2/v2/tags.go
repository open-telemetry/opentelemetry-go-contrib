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
	now        func() time.Time
	sleep      func(context.Context, time.Duration) error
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

	endpoint := (&url.URL{Scheme: "https", Host: "ec2." + region + "." + dnsSuffix(region)}).String()
	if cfg.BaseEndpoint != nil && *cfg.BaseEndpoint != "" {
		endpoint = *cfg.BaseEndpoint
	}

	return &tagsClient{
		httpClient: httpClient,
		creds:      cfg.Credentials,
		retryer:    retryer,
		signer:     v4.NewSigner(),
		region:     region,
		endpoint:   endpoint,
		now:        time.Now,
		sleep:      sleepContext,
	}
}

// dnsSuffix returns the DNS suffix of the partition of the region.
func dnsSuffix(region string) string {
	switch {
	case strings.HasPrefix(region, "cn-"):
		return "amazonaws.com.cn"
	case strings.HasPrefix(region, "us-isob-"):
		return "sc2s.sgov.gov"
	case strings.HasPrefix(region, "us-iso-"):
		return "c2s.ic.gov"
	case strings.HasPrefix(region, "eu-isoe-"):
		return "cloud.adc-e.uk"
	case strings.HasPrefix(region, "us-isof-"):
		return "csp.hci.ic.gov"
	default:
		return "amazonaws.com"
	}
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

	for attempt := 1; ; attempt++ {
		page, err := c.send(ctx, body)
		if err == nil {
			return page, nil
		}
		if ctx.Err() != nil || attempt >= c.retryer.MaxAttempts() || !c.retryer.IsErrorRetryable(err) {
			return tagsPage{}, err
		}
		if _, tokenErr := c.retryer.GetRetryToken(ctx, err); tokenErr != nil {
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
