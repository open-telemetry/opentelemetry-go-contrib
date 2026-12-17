// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package ec2 provides a resource detector for EC2 instances using aws-sdk-go-v2.
package ec2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	aws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/smithy-go/logging"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

var (
	loadDefaultConfig = awsconfig.LoadDefaultConfig
	newIMDSClient     = func(cfg aws.Config, optFns ...func(*imds.Options)) client {
		return imds.NewFromConfig(cfg, optFns...)
	}
	newTagsClient = newTagsClientFromConfig
)

const tagAttributePrefix = "ec2.tag."

// client implements methods to capture EC2 environment metadata information.
type client interface {
	GetInstanceIdentityDocument(ctx context.Context, params *imds.GetInstanceIdentityDocumentInput, optFns ...func(*imds.Options)) (*imds.GetInstanceIdentityDocumentOutput, error)
	GetMetadata(ctx context.Context, params *imds.GetMetadataInput, optFns ...func(*imds.Options)) (*imds.GetMetadataOutput, error)
}

// resource detector collects resource information from EC2 environment.
type resourceDetector struct {
	cfg config

	mu sync.Mutex
	c  client
	// tc is the EC2 API client used to describe instance tags. It is only
	// created when tags are requested through WithDescribeTags.
	tc describeTagsAPI
}

// compile time assertion that imds.Client implements client.
var _ client = (*imds.Client)(nil)

// compile time assertion that resourceDetector implements the resource.Detector interface.
var _ resource.Detector = (*resourceDetector)(nil)

// NewResourceDetector returns a resource detector that will detect AWS EC2 resources.
func NewResourceDetector() resource.Detector {
	return &resourceDetector{}
}

// NewResourceDetectorWithOptions returns a resource detector that will detect
// AWS EC2 resources. The options configure the AWS SDK client.
func NewResourceDetectorWithOptions(opts ...Option) resource.Detector {
	var c config
	for _, opt := range opts {
		opt.apply(&c)
	}
	return &resourceDetector{cfg: c}
}

// WithAWSLogger passes the AWS SDK [logging.Logger] to the AWS SDK client.
// Note this is the AWS SDK's logger, not an OpenTelemetry logger.
func WithAWSLogger(logger logging.Logger) Option {
	return optionFunc(func(c *config) {
		c.logger = logger
	})
}

// WithMaxAttempts sets the maximum number of attempts for EC2 metadata
// requests. The value must be greater than zero; invalid values cause
// resource detection to return an error.
func WithMaxAttempts(attempts int) Option {
	return optionFunc(func(c *config) {
		c.maxAttempts = &attempts
	})
}

// WithMaxBackoff sets the maximum delay between retries for EC2 metadata
// requests. The value must be greater than zero; invalid values cause
// resource detection to return an error.
func WithMaxBackoff(backoff time.Duration) Option {
	return optionFunc(func(c *config) {
		c.maxBackoff = &backoff
	})
}

// WithIMDSTags adds the EC2 instance tags whose keys match any of the
// patterns as "ec2.tag.<key>" resource attributes. Tags are read from the
// instance metadata service, which requires access to tags in instance
// metadata to be enabled for the instance. If it is not enabled, no tag
// attributes are added. Tags are not read if no patterns are provided.
func WithIMDSTags(patterns ...*regexp.Regexp) Option {
	return optionFunc(func(c *config) {
		c.tagPatterns = patterns
	})
}

// WithDescribeTags adds the EC2 instance tags whose keys match any of the
// patterns as "ec2.tag.<key>" resource attributes. Tags are read with the EC2
// DescribeTags API, so the instance credentials must allow the
// "ec2:DescribeTags" action. Unlike [WithIMDSTags], this does not require
// access to tags in instance metadata to be enabled. Tags are not read if no
// patterns are provided.
//
// The request goes to the EC2 endpoint of the region of the instance, in the
// FIPS or dual-stack variant if the AWS SDK configuration enables it. A base
// endpoint overrides it, either from AWS_ENDPOINT_URL_EC2 and the EC2 entry of
// the services section of the shared config, or from AWS_ENDPOINT_URL and the
// endpoint_url of the profile. A FIPS or dual-stack setting together with a
// custom endpoint is an error, as it is for the AWS SDK.
func WithDescribeTags(patterns ...*regexp.Regexp) Option {
	return optionFunc(func(c *config) {
		c.describeTagPatterns = patterns
	})
}

// Option configures an AWS SDK client.
type Option interface {
	apply(*config)
}

type optionFunc func(*config)

func (f optionFunc) apply(c *config) { f(c) }

type config struct {
	logger      logging.Logger
	maxAttempts *int
	maxBackoff  *time.Duration
	tagPatterns []*regexp.Regexp

	describeTagPatterns []*regexp.Regexp
}

func (detector *resourceDetector) getClient(ctx context.Context) (client, error) {
	detector.mu.Lock()
	defer detector.mu.Unlock()
	if detector.c != nil {
		return detector.c, nil
	}

	c, err := newClient(ctx, detector.cfg)
	if err != nil {
		return nil, err
	}
	detector.c = c
	return c, nil
}

// Detect detects associated resources when running in AWS environment.
func (detector *resourceDetector) Detect(ctx context.Context) (*resource.Resource, error) {
	client, err := detector.getClient(ctx)
	if err != nil {
		return nil, err
	}

	// Available method removed in aws-sdk-go-v2, return empty resource if client returns error
	doc, err := client.GetInstanceIdentityDocument(ctx, nil)
	if err != nil {
		return resource.Empty(), nil
	}

	attributes := []attribute.KeyValue{
		semconv.CloudProviderAWS,
		semconv.CloudPlatformAWSEC2,
		semconv.CloudRegion(doc.Region),
		semconv.CloudAvailabilityZone(doc.AvailabilityZone),
		semconv.CloudAccountID(doc.AccountID),
		semconv.HostID(doc.InstanceID),
		semconv.HostImageID(doc.ImageID),
		semconv.HostType(doc.InstanceType),
	}

	m := &metadata{client: client}
	m.add(ctx, semconv.HostNameKey, "hostname")
	if len(detector.cfg.tagPatterns) > 0 {
		m.addTags(ctx, detector.cfg.tagPatterns)
	}

	attributes = append(attributes, m.attributes...)

	if len(detector.cfg.describeTagPatterns) > 0 {
		tags, err := detector.describeTags(ctx, doc.Region, doc.InstanceID)
		attributes = append(attributes, tags...)
		if err != nil {
			m.errs = append(m.errs, fmt.Errorf("describe tags: %w", err))
		}
	}

	if len(m.errs) > 0 {
		err = fmt.Errorf("%w: %s", resource.ErrPartialResource, m.errs)
	}

	return resource.NewWithAttributes(semconv.SchemaURL, attributes...), err
}

// describeTags returns the matching tags of the instance as resource
// attributes. Tags read before a failing page are returned with the error.
func (detector *resourceDetector) describeTags(ctx context.Context, region, instanceID string) ([]attribute.KeyValue, error) {
	tc, err := detector.getTagsClient(ctx, region)
	if err != nil {
		return nil, err
	}

	var attrs []attribute.KeyValue
	var token string
	for {
		page, err := tc.DescribeTags(ctx, instanceID, token)
		if err != nil {
			return attrs, err
		}
		for _, t := range page.Tags {
			if t.Key == nil || t.Value == nil {
				continue
			}
			key := *t.Key
			if slices.ContainsFunc(detector.cfg.describeTagPatterns, func(re *regexp.Regexp) bool {
				return re != nil && re.MatchString(key)
			}) {
				attrs = append(attrs, attribute.String(tagAttributePrefix+key, *t.Value))
			}
		}
		if page.NextToken == "" {
			return attrs, nil
		}
		if page.NextToken == token {
			return attrs, errors.New("next token did not change")
		}
		token = page.NextToken
	}
}

func (detector *resourceDetector) getTagsClient(ctx context.Context, region string) (describeTagsAPI, error) {
	detector.mu.Lock()
	defer detector.mu.Unlock()
	if detector.tc != nil {
		return detector.tc, nil
	}

	// The instance region goes into the config rather than only the client,
	// because credential providers such as assume-role build their own STS
	// client from the config region while it is being loaded.
	cfg, err := loadConfig(ctx, detector.cfg, awsconfig.WithRegion(region))
	if err != nil {
		return nil, err
	}
	detector.tc = newTagsClient(cfg, region)
	return detector.tc, nil
}

func newClient(ctx context.Context, c config) (client, error) {
	cfg, err := loadConfig(ctx, c)
	if err != nil {
		return nil, err
	}

	var imdsOptFns []func(*imds.Options)
	if c.maxBackoff != nil {
		imdsOptFns = append(imdsOptFns, func(o *imds.Options) {
			o.DisableDefaultMaxBackoff = true
		})
	}

	return newIMDSClient(cfg, imdsOptFns...), nil
}

// loadConfig loads the AWS SDK configuration with the logger and retry limits
// of c applied, followed by any extra load options.
func loadConfig(ctx context.Context, c config, extra ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
	if c.maxAttempts != nil && *c.maxAttempts <= 0 {
		return aws.Config{}, fmt.Errorf("max attempts must be greater than zero: %d", *c.maxAttempts)
	}
	if c.maxBackoff != nil && *c.maxBackoff <= 0 {
		return aws.Config{}, fmt.Errorf("max backoff must be greater than zero: %s", *c.maxBackoff)
	}

	var optFns []func(*awsconfig.LoadOptions) error
	if c.maxAttempts != nil {
		// Clients that copy the retry limit from the config, as the STS client
		// of an assume-role profile does, would otherwise take it from
		// AWS_MAX_ATTEMPTS or the shared config instead of the option.
		optFns = append(optFns, awsconfig.WithRetryMaxAttempts(*c.maxAttempts))
	}
	if c.logger != nil {
		optFns = append(optFns, awsconfig.WithLogger(c.logger))
	}

	optFns = append(optFns, extra...)

	cfg, err := loadDefaultConfig(ctx, optFns...)
	if err != nil {
		return aws.Config{}, err
	}

	if c.maxAttempts != nil || c.maxBackoff != nil {
		retryer := cfg.Retryer
		if retryer == nil {
			retryer = func() aws.Retryer { return retry.NewStandard() }
		}
		cfg.Retryer = func() aws.Retryer {
			r := retryer()
			// A default retryer ignores cfg.RetryMaxAttempts, which holds
			// AWS_MAX_ATTEMPTS or the max_attempts of the shared config, so
			// apply it as the AWS SDK service clients do.
			if c.maxAttempts != nil {
				r = retry.AddWithMaxAttempts(r, *c.maxAttempts)
			} else if cfg.RetryMaxAttempts > 0 {
				r = retry.AddWithMaxAttempts(r, cfg.RetryMaxAttempts)
			}
			if c.maxBackoff != nil {
				r = retry.AddWithMaxBackoffDelay(r, *c.maxBackoff)
			}
			return r
		}
	}

	return cfg, nil
}

type metadata struct {
	client     client
	errs       []error
	attributes []attribute.KeyValue
}

func (m *metadata) add(ctx context.Context, k attribute.Key, n string) {
	if v, ok := m.get(ctx, n); ok {
		m.attributes = append(m.attributes, k.String(v))
	}
}

func (m *metadata) addTags(ctx context.Context, patterns []*regexp.Regexp) {
	keys, ok := m.get(ctx, "tags/instance")
	if !ok {
		return
	}
	for key := range strings.SplitSeq(keys, "\n") {
		key = strings.TrimSpace(key)
		if key == "" || !slices.ContainsFunc(patterns, func(re *regexp.Regexp) bool {
			return re != nil && re.MatchString(key)
		}) {
			continue
		}
		m.add(ctx, attribute.Key(tagAttributePrefix+key), "tags/instance/"+key)
	}
}

func (m *metadata) get(ctx context.Context, n string) (string, bool) {
	metadataInput := &imds.GetMetadataInput{Path: n}
	md, err := m.client.GetMetadata(ctx, metadataInput)
	if err != nil {
		m.recordError(n, err)
		return "", false
	}
	defer md.Content.Close()
	data, err := io.ReadAll(md.Content)
	if err != nil {
		m.recordError(n, err)
		return "", false
	}
	return string(data), true
}

func (m *metadata) recordError(path string, err error) {
	var rf *awshttp.ResponseError
	ok := errors.As(err, &rf)
	if !ok {
		m.errs = append(m.errs, fmt.Errorf("%q: %w", path, err))
		return
	}

	if rf.HTTPStatusCode() == http.StatusNotFound {
		return
	}

	m.errs = append(m.errs, fmt.Errorf("%q: %d %s", path, rf.HTTPStatusCode(), rf.Error()))
}
