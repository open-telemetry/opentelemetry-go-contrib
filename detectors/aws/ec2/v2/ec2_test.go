// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ec2

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	aws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/smithy-go/logging"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

type mockClient struct {
	mock.Mock
}

func (m *mockClient) GetInstanceIdentityDocument(ctx context.Context, params *imds.GetInstanceIdentityDocumentInput, optFns ...func(*imds.Options)) (*imds.GetInstanceIdentityDocumentOutput, error) {
	args := m.Called(ctx, params, optFns)
	return args.Get(0).(*imds.GetInstanceIdentityDocumentOutput), args.Error(1)
}

func (m *mockClient) GetMetadata(ctx context.Context, params *imds.GetMetadataInput, optFns ...func(*imds.Options)) (*imds.GetMetadataOutput, error) {
	args := m.Called(ctx, params, optFns)
	return args.Get(0).(*imds.GetMetadataOutput), args.Error(1)
}

type testCase struct {
	name           string
	metadataOutput *imds.GetMetadataOutput
	metadataErr    error
	docOutput      *imds.GetInstanceIdentityDocumentOutput
	docErr         error
	expectedAttrs  []attribute.KeyValue
	expectedErr    error
}

func TestAWSResourceDetection(t *testing.T) {
	doc := validIdentityDocument()

	testCases := []testCase{
		{
			name:           "AllFields",
			docOutput:      doc,
			metadataOutput: mockMetadataOutput("ip-12-34-56-78.us-west-2.compute.internal"),
			expectedAttrs: []attribute.KeyValue{
				semconv.CloudProviderAWS,
				semconv.CloudPlatformAWSEC2,
				semconv.CloudRegion("us-west-2"),
				semconv.CloudAvailabilityZone("us-west-2b"),
				semconv.CloudAccountID("123456789012"),
				semconv.HostID("i-1234567890abcdef0"),
				semconv.HostImageID("ami-5fb8c835"),
				semconv.HostType("t2.micro"),
				semconv.HostName("ip-12-34-56-78.us-west-2.compute.internal"),
			},
		},
		{
			name:           "NoHostname",
			docOutput:      doc,
			metadataOutput: mockMetadataOutput(""),
			metadataErr:    errors.New("mock error"),
			expectedAttrs: []attribute.KeyValue{
				semconv.CloudProviderAWS,
				semconv.CloudPlatformAWSEC2,
				semconv.CloudRegion("us-west-2"),
				semconv.CloudAvailabilityZone("us-west-2b"),
				semconv.CloudAccountID("123456789012"),
				semconv.HostID("i-1234567890abcdef0"),
				semconv.HostImageID("ami-5fb8c835"),
				semconv.HostType("t2.micro"),
			},
		},
		{
			name:           "NonEC2Host",
			docErr:         errors.New("error getting InstanceIdentityDocument"),
			docOutput:      &imds.GetInstanceIdentityDocumentOutput{},
			metadataOutput: mockMetadataOutput(""),
			expectedAttrs:  nil, // Empty resource
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientMock := new(mockClient)

			clientMock.On("GetInstanceIdentityDocument", mock.Anything, mock.Anything, mock.Anything).
				Return(tc.docOutput, tc.docErr)
			clientMock.On("GetMetadata", mock.Anything, mock.Anything, mock.Anything).
				Return(tc.metadataOutput, tc.metadataErr)

			res, _ := detectWithClient(t, clientMock)

			if tc.expectedAttrs == nil {
				assert.Equal(t, resource.Empty(), res, "Resource should be empty")
			} else {
				expected := resource.NewWithAttributes(semconv.SchemaURL, tc.expectedAttrs...)
				assert.Equal(t, expected, res, "Resource returned is incorrect")
			}
		})
	}
}

func TestNewResourceDetector(t *testing.T) {
	assert.NotNil(t, NewResourceDetector())
}

func TestNewResourceDetectorWithOptions(t *testing.T) {
	logger := logging.NewStandardLogger(io.Discard)

	testCases := []struct {
		name                string
		opts                []Option
		expectedLogger      logging.Logger
		expectedMaxAttempts *int
		expectedMaxBackoff  *time.Duration

		expectedDescribeTag int
	}{
		{
			name: "no options",
		},
		{
			name:           "with logger",
			opts:           []Option{WithAWSLogger(logger)},
			expectedLogger: logger,
		},
		{
			name:                "with describe tags",
			opts:                []Option{WithDescribeTags(regexp.MustCompile("^Name$"))},
			expectedDescribeTag: 1,
		},
		{
			name: "with retry settings",
			opts: []Option{
				WithMaxAttempts(5),
				WithMaxBackoff(3 * time.Second),
			},
			expectedMaxAttempts: new(5),
			expectedMaxBackoff:  new(3 * time.Second),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			detector := NewResourceDetectorWithOptions(tc.opts...)
			require.NotNil(t, detector)
			cfg := detector.(*resourceDetector).cfg
			assert.Equal(t, tc.expectedLogger, cfg.logger)
			assert.Equal(t, tc.expectedMaxAttempts, cfg.maxAttempts)
			assert.Equal(t, tc.expectedMaxBackoff, cfg.maxBackoff)
			assert.Len(t, cfg.describeTagPatterns, tc.expectedDescribeTag)
		})
	}
}

// TestDetectReturnsClientError verifies the client construction error is
// surfaced from Detect rather than the constructor.
func TestDetectReturnsClientError(t *testing.T) {
	errLoad := errors.New("load config failed")
	stubClientSeams(
		t,
		func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
			return aws.Config{}, errLoad
		},
		func(aws.Config, ...func(*imds.Options)) client {
			t.Fatal("newIMDSClient should not be called")
			return nil
		},
	)

	_, err := NewResourceDetector().Detect(t.Context())
	assert.ErrorIs(t, err, errLoad)
}

func TestNewClient(t *testing.T) {
	t.Run("returns error when config load fails", func(t *testing.T) {
		stubClientSeams(
			t,
			func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
				return aws.Config{}, errors.New("load failed")
			},
			func(aws.Config, ...func(*imds.Options)) client {
				t.Fatal("newIMDSClient should not be called")
				return nil
			},
		)

		c, err := newClient(t.Context(), config{})
		require.Error(t, err)
		assert.Nil(t, c)
	})

	t.Run("passes configured logger to the AWS config", func(t *testing.T) {
		logger := logging.NewStandardLogger(io.Discard)
		var actualLogger logging.Logger
		stubClientSeams(
			t,
			func(_ context.Context, optFns ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
				var lo awsconfig.LoadOptions
				for _, fn := range optFns {
					require.NoError(t, fn(&lo))
				}
				actualLogger = lo.Logger
				return aws.Config{}, nil
			},
			func(aws.Config, ...func(*imds.Options)) client { return new(mockClient) },
		)

		_, err := newClient(t.Context(), config{logger: logger})
		require.NoError(t, err)
		assert.Same(t, logger, actualLogger)
	})

	t.Run("returns created imds client when config load succeeds", func(t *testing.T) {
		fakeClient := new(mockClient)
		stubClientSeams(
			t,
			func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
				return aws.Config{Region: "us-west-2"}, nil
			},
			func(cfg aws.Config, optFns ...func(*imds.Options)) client {
				assert.Equal(t, "us-west-2", cfg.Region)
				assert.Nil(t, cfg.Retryer)
				assert.Empty(t, optFns)
				return fakeClient
			},
		)

		c, err := newClient(t.Context(), config{})
		require.NoError(t, err)
		assert.Same(t, fakeClient, c)
	})

	t.Run("applies configured retry limits", func(t *testing.T) {
		maxAttempts := 5
		maxBackoff := 3 * time.Second
		baseRetryer := retry.NewStandard()
		testCases := []struct {
			name                    string
			cfg                     config
			wantMaxAttempts         int
			wantMaxBackoff          time.Duration
			wantDisableDefaultLimit bool
		}{
			{
				name:            "max attempts only",
				cfg:             config{maxAttempts: &maxAttempts},
				wantMaxAttempts: maxAttempts,
			},
			{
				name:                    "max backoff only",
				cfg:                     config{maxBackoff: &maxBackoff},
				wantMaxAttempts:         baseRetryer.MaxAttempts(),
				wantMaxBackoff:          maxBackoff,
				wantDisableDefaultLimit: true,
			},
			{
				name:                    "both limits",
				cfg:                     config{maxAttempts: &maxAttempts, maxBackoff: &maxBackoff},
				wantMaxAttempts:         maxAttempts,
				wantMaxBackoff:          maxBackoff,
				wantDisableDefaultLimit: true,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				var actualRetryer aws.Retryer
				var imdsOptions imds.Options
				stubClientSeams(
					t,
					func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
						return aws.Config{Retryer: func() aws.Retryer { return baseRetryer }}, nil
					},
					func(cfg aws.Config, optFns ...func(*imds.Options)) client {
						actualRetryer = cfg.Retryer()
						for _, fn := range optFns {
							fn(&imdsOptions)
						}
						return new(mockClient)
					},
				)

				_, err := newClient(t.Context(), tc.cfg)
				require.NoError(t, err)
				require.NotNil(t, actualRetryer)
				assert.Equal(t, tc.wantMaxAttempts, actualRetryer.MaxAttempts())
				assert.Equal(t, tc.wantDisableDefaultLimit, imdsOptions.DisableDefaultMaxBackoff)

				if tc.wantMaxBackoff > 0 {
					delay, err := actualRetryer.RetryDelay(10, nil)
					require.NoError(t, err)
					assert.LessOrEqual(t, delay, tc.wantMaxBackoff)
				}
			})
		}
	})

	t.Run("rejects invalid retry limits", func(t *testing.T) {
		testCases := []struct {
			name string
			cfg  config
		}{
			{name: "zero attempts", cfg: config{maxAttempts: new(0)}},
			{name: "negative attempts", cfg: config{maxAttempts: new(-1)}},
			{name: "zero backoff", cfg: config{maxBackoff: new(time.Duration(0))}},
			{name: "negative backoff", cfg: config{maxBackoff: new(-time.Second)}},
		}
		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				stubClientSeams(
					t,
					func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
						t.Fatal("loadDefaultConfig should not be called")
						return aws.Config{}, nil
					},
					func(aws.Config, ...func(*imds.Options)) client {
						t.Fatal("newIMDSClient should not be called")
						return nil
					},
				)

				_, err := newClient(t.Context(), tc.cfg)
				assert.Error(t, err)
			})
		}
	})

	t.Run("passes context to config load", func(t *testing.T) {
		ctx := t.Context()
		var gotCtx context.Context
		stubClientSeams(
			t,
			func(c context.Context, _ ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
				gotCtx = c
				return aws.Config{}, nil
			},
			func(aws.Config, ...func(*imds.Options)) client { return new(mockClient) },
		)

		_, err := newClient(ctx, config{})
		require.NoError(t, err)
		assert.Equal(t, ctx, gotCtx)
	})
}

func TestDetectCachesClient(t *testing.T) {
	var loadCalls, newCalls int
	fake := new(mockClient)
	fake.On("GetInstanceIdentityDocument", mock.Anything, mock.Anything, mock.Anything).
		Return(validIdentityDocument(), nil)
	fake.On("GetMetadata", mock.Anything, mock.Anything, mock.Anything).
		Return(mockMetadataOutput("host"), nil)

	stubClientSeams(
		t,
		func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
			loadCalls++
			return aws.Config{}, nil
		},
		func(aws.Config, ...func(*imds.Options)) client {
			newCalls++
			return fake
		},
	)

	d := NewResourceDetector()
	_, err := d.Detect(t.Context())
	require.NoError(t, err)
	_, err = d.Detect(t.Context())
	require.NoError(t, err)

	assert.Equal(t, 1, loadCalls)
	assert.Equal(t, 1, newCalls)
}

func TestDetectRetriesFailedClientConstruction(t *testing.T) {
	errLoad := errors.New("load config failed")
	var loadCalls int
	fake := new(mockClient)
	fake.On("GetInstanceIdentityDocument", mock.Anything, mock.Anything, mock.Anything).
		Return(validIdentityDocument(), nil)
	fake.On("GetMetadata", mock.Anything, mock.Anything, mock.Anything).
		Return(mockMetadataOutput("host"), nil)

	stubClientSeams(
		t,
		func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
			loadCalls++
			if loadCalls == 1 {
				return aws.Config{}, errLoad
			}
			return aws.Config{}, nil
		},
		func(aws.Config, ...func(*imds.Options)) client {
			return fake
		},
	)

	d := NewResourceDetector()
	_, err := d.Detect(t.Context())
	assert.ErrorIs(t, err, errLoad)

	_, err = d.Detect(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, loadCalls)
}

func TestDetectPassesContextToConfigLoad(t *testing.T) {
	ctx := t.Context()
	var gotCtx context.Context
	fake := new(mockClient)
	fake.On("GetInstanceIdentityDocument", mock.Anything, mock.Anything, mock.Anything).
		Return(validIdentityDocument(), nil)
	fake.On("GetMetadata", mock.Anything, mock.Anything, mock.Anything).
		Return(mockMetadataOutput("host"), nil)

	stubClientSeams(
		t,
		func(c context.Context, _ ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
			gotCtx = c
			return aws.Config{}, nil
		},
		func(aws.Config, ...func(*imds.Options)) client { return fake },
	)

	_, err := NewResourceDetector().Detect(ctx)
	require.NoError(t, err)
	assert.Equal(t, ctx, gotCtx)
}

// stubClientSeams temporarily replaces the AWS client construction seams,
// restoring them when the test completes.
func stubClientSeams(
	t *testing.T,
	load func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error),
	newIMDS func(aws.Config, ...func(*imds.Options)) client,
) {
	t.Helper()
	origLoad, origNew := loadDefaultConfig, newIMDSClient
	t.Cleanup(func() {
		loadDefaultConfig = origLoad
		newIMDSClient = origNew
	})
	loadDefaultConfig = load
	newIMDSClient = newIMDS
}

// detectWithClient runs Detect with c injected as the IMDS client via the
// construction seams.
func detectWithClient(t *testing.T, c client, opts ...Option) (*resource.Resource, error) {
	t.Helper()
	stubClientSeams(
		t,
		func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
			return aws.Config{}, nil
		},
		func(aws.Config, ...func(*imds.Options)) client { return c },
	)
	return NewResourceDetectorWithOptions(opts...).Detect(t.Context())
}

func TestDetectIMDSTags(t *testing.T) {
	baseAttrs := []attribute.KeyValue{
		semconv.CloudProviderAWS,
		semconv.CloudPlatformAWSEC2,
		semconv.CloudRegion("us-west-2"),
		semconv.CloudAvailabilityZone("us-west-2b"),
		semconv.CloudAccountID("123456789012"),
		semconv.HostID("i-1234567890abcdef0"),
		semconv.HostImageID("ami-5fb8c835"),
		semconv.HostType("t2.micro"),
		semconv.HostName("ip-12-34-56-78.us-west-2.compute.internal"),
	}
	type metadataResponse struct {
		value string
		err   error
	}

	testCases := []struct {
		name          string
		opts          []Option
		metadata      map[string]metadataResponse
		expectedAttrs []attribute.KeyValue
		expectedErr   error
	}{
		{
			name:          "disabled by default",
			expectedAttrs: baseAttrs,
		},
		{
			name: "no patterns",
			opts: []Option{WithIMDSTags()},
			// tags/instance must not be requested.
			expectedAttrs: baseAttrs,
		},
		{
			name: "matching tags",
			opts: []Option{WithIMDSTags(regexp.MustCompile("^Name$"), regexp.MustCompile("^env"), nil)},
			metadata: map[string]metadataResponse{
				// team must not be requested because it does not match.
				"tags/instance":             {value: "Name\nenvironment\nteam\n"},
				"tags/instance/Name":        {value: "web-1"},
				"tags/instance/environment": {value: "prod"},
			},
			expectedAttrs: append(slices.Clone(baseAttrs),
				attribute.String("ec2.tag.Name", "web-1"),
				attribute.String("ec2.tag.environment", "prod"),
			),
		},
		{
			name: "tags not enabled in instance metadata",
			opts: []Option{WithIMDSTags(regexp.MustCompile(".*"))},
			metadata: map[string]metadataResponse{
				"tags/instance": {err: newAwsResponseError(http.StatusNotFound)},
			},
			expectedAttrs: baseAttrs,
		},
		{
			name: "tag list error",
			opts: []Option{WithIMDSTags(regexp.MustCompile(".*"))},
			metadata: map[string]metadataResponse{
				"tags/instance": {err: newAwsResponseError(http.StatusBadGateway)},
			},
			expectedAttrs: baseAttrs,
			expectedErr:   resource.ErrPartialResource,
		},
		{
			name: "tag value error",
			opts: []Option{WithIMDSTags(regexp.MustCompile(".*"))},
			metadata: map[string]metadataResponse{
				"tags/instance":      {value: "Name\nenv"},
				"tags/instance/Name": {err: newAwsResponseError(http.StatusBadGateway)},
				"tags/instance/env":  {value: "prod"},
			},
			expectedAttrs: append(slices.Clone(baseAttrs), attribute.String("ec2.tag.env", "prod")),
			expectedErr:   resource.ErrPartialResource,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientMock := new(mockClient)
			clientMock.On("GetInstanceIdentityDocument", mock.Anything, mock.Anything, mock.Anything).
				Return(validIdentityDocument(), nil)
			clientMock.On("GetMetadata", mock.Anything, &imds.GetMetadataInput{Path: "hostname"}, mock.Anything).
				Return(mockMetadataOutput("ip-12-34-56-78.us-west-2.compute.internal"), nil)
			for path, resp := range tc.metadata {
				out := mockMetadataOutput(resp.value)
				if resp.err != nil {
					out = nil
				}
				clientMock.On("GetMetadata", mock.Anything, &imds.GetMetadataInput{Path: path}, mock.Anything).
					Return(out, resp.err).Once()
			}

			res, err := detectWithClient(t, clientMock, tc.opts...)
			if tc.expectedErr != nil {
				assert.ErrorIs(t, err, tc.expectedErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, resource.NewWithAttributes(semconv.SchemaURL, tc.expectedAttrs...), res)
			clientMock.AssertExpectations(t)
		})
	}
}

// fakeTagsClient serves DescribeTags responses one page per call and records
// the requests it receives.
type fakeTagsClient struct {
	pages  []tagsPage
	errAt  int // 1-based call number that fails, zero for none.
	err    error
	tokens []string
	ids    []string
}

func (f *fakeTagsClient) DescribeTags(_ context.Context, instanceID, token string) (tagsPage, error) {
	f.ids = append(f.ids, instanceID)
	f.tokens = append(f.tokens, token)
	n := len(f.ids)
	if f.errAt == n {
		return tagsPage{}, f.err
	}
	return f.pages[n-1], nil
}

func ec2Tag(key, value string) tag {
	return tag{Key: aws.String(key), Value: aws.String(value)}
}

// stubTagsClient replaces the EC2 API client construction seam. The returned
// region is the one the client was configured with.
func stubTagsClient(t *testing.T, c describeTagsAPI) (region *string, calls *int) {
	t.Helper()
	orig := newTagsClient
	t.Cleanup(func() { newTagsClient = orig })
	region, calls = new(string), new(int)
	newTagsClient = func(_ aws.Config, r string) describeTagsAPI {
		*calls++
		*region = r
		return c
	}
	return region, calls
}

func newTagsTestIMDSClient() *mockClient {
	clientMock := new(mockClient)
	clientMock.On("GetInstanceIdentityDocument", mock.Anything, mock.Anything, mock.Anything).
		Return(validIdentityDocument(), nil)
	clientMock.On("GetMetadata", mock.Anything, &imds.GetMetadataInput{Path: "hostname"}, mock.Anything).
		Return(mockMetadataOutput("ip-12-34-56-78.us-west-2.compute.internal"), nil)
	return clientMock
}

func TestDetectDescribeTags(t *testing.T) {
	baseAttrs := []attribute.KeyValue{
		semconv.CloudProviderAWS,
		semconv.CloudPlatformAWSEC2,
		semconv.CloudRegion("us-west-2"),
		semconv.CloudAvailabilityZone("us-west-2b"),
		semconv.CloudAccountID("123456789012"),
		semconv.HostID("i-1234567890abcdef0"),
		semconv.HostImageID("ami-5fb8c835"),
		semconv.HostType("t2.micro"),
		semconv.HostName("ip-12-34-56-78.us-west-2.compute.internal"),
	}

	testCases := []struct {
		name          string
		opts          []Option
		fake          *fakeTagsClient
		expectedAttrs []attribute.KeyValue
		expectedErr   error
		expectedCalls int
	}{
		{
			name:          "disabled by default",
			fake:          &fakeTagsClient{},
			expectedAttrs: baseAttrs,
		},
		{
			name:          "no patterns",
			opts:          []Option{WithDescribeTags()},
			fake:          &fakeTagsClient{},
			expectedAttrs: baseAttrs,
		},
		{
			name: "matching tags",
			opts: []Option{WithDescribeTags(regexp.MustCompile("^Name$"), regexp.MustCompile("^env"), nil)},
			fake: &fakeTagsClient{pages: []tagsPage{{
				Tags: []tag{
					ec2Tag("Name", "web-1"),
					ec2Tag("environment", "prod"),
					ec2Tag("team", "payments"),
					{Key: aws.String("env-nil-value")},
					{Value: aws.String("nil-key")},
				},
			}}},
			expectedAttrs: append(slices.Clone(baseAttrs),
				attribute.String("ec2.tag.Name", "web-1"),
				attribute.String("ec2.tag.environment", "prod"),
			),
			expectedCalls: 1,
		},
		{
			name: "tags across pages",
			opts: []Option{WithDescribeTags(regexp.MustCompile(".*"))},
			fake: &fakeTagsClient{pages: []tagsPage{
				{Tags: []tag{ec2Tag("a", "1")}, NextToken: "page2"},
				{Tags: []tag{ec2Tag("b", "2")}},
			}},
			expectedAttrs: append(slices.Clone(baseAttrs),
				attribute.String("ec2.tag.a", "1"),
				attribute.String("ec2.tag.b", "2"),
			),
			expectedCalls: 2,
		},
		{
			name: "error on a later page keeps earlier tags",
			opts: []Option{WithDescribeTags(regexp.MustCompile(".*"))},
			fake: &fakeTagsClient{
				pages: []tagsPage{
					{Tags: []tag{ec2Tag("a", "1")}, NextToken: "page2"},
				},
				errAt: 2,
				err:   errors.New("UnauthorizedOperation"),
			},
			expectedAttrs: append(slices.Clone(baseAttrs), attribute.String("ec2.tag.a", "1")),
			expectedErr:   resource.ErrPartialResource,
			expectedCalls: 2,
		},
		{
			name: "error on the first page",
			opts: []Option{WithDescribeTags(regexp.MustCompile(".*"))},
			fake: &fakeTagsClient{
				errAt: 1,
				err:   errors.New("UnauthorizedOperation"),
			},
			expectedAttrs: baseAttrs,
			expectedErr:   resource.ErrPartialResource,
			expectedCalls: 1,
		},
		{
			name: "repeated next token stops pagination",
			opts: []Option{WithDescribeTags(regexp.MustCompile(".*"))},
			fake: &fakeTagsClient{pages: []tagsPage{
				{Tags: []tag{ec2Tag("a", "1")}, NextToken: "page2"},
				{Tags: []tag{ec2Tag("b", "2")}, NextToken: "page2"},
			}},
			expectedAttrs: append(slices.Clone(baseAttrs),
				attribute.String("ec2.tag.a", "1"),
				attribute.String("ec2.tag.b", "2"),
			),
			expectedErr:   resource.ErrPartialResource,
			expectedCalls: 2,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			region, newCalls := stubTagsClient(t, tc.fake)

			res, err := detectWithClient(t, newTagsTestIMDSClient(), tc.opts...)
			if tc.expectedErr != nil {
				assert.ErrorIs(t, err, tc.expectedErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, resource.NewWithAttributes(semconv.SchemaURL, tc.expectedAttrs...), res)

			require.Len(t, tc.fake.ids, tc.expectedCalls)
			if tc.expectedCalls > 0 {
				assert.Equal(t, "us-west-2", *region)
				assert.Equal(t, 1, *newCalls)
				assert.Equal(t, "i-1234567890abcdef0", tc.fake.ids[0])
				assert.Empty(t, tc.fake.tokens[0])
				if tc.expectedCalls > 1 {
					assert.Equal(t, "page2", tc.fake.tokens[1])
				}
			} else {
				assert.Zero(t, *newCalls)
			}
		})
	}
}

func TestDetectDescribeTagsClientConstruction(t *testing.T) {
	t.Run("config load error is a partial result", func(t *testing.T) {
		errLoad := errors.New("load config failed")
		var loadCalls int
		stubClientSeams(
			t,
			func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
				loadCalls++
				if loadCalls == 1 {
					return aws.Config{}, nil
				}
				return aws.Config{}, errLoad
			},
			func(aws.Config, ...func(*imds.Options)) client { return newTagsTestIMDSClient() },
		)
		_, calls := stubTagsClient(t, &fakeTagsClient{})

		res, err := NewResourceDetectorWithOptions(WithDescribeTags(regexp.MustCompile(".*"))).Detect(t.Context())
		assert.ErrorIs(t, err, resource.ErrPartialResource)
		assert.ErrorContains(t, err, errLoad.Error())
		assert.Zero(t, *calls)
		_, ok := res.Set().Value(semconv.HostIDKey)
		assert.True(t, ok)
	})

	t.Run("client is created once and reused", func(t *testing.T) {
		fake := &fakeTagsClient{pages: []tagsPage{
			{Tags: []tag{ec2Tag("Name", "web-1")}},
			{Tags: []tag{ec2Tag("Name", "web-1")}},
		}}
		_, calls := stubTagsClient(t, fake)
		stubClientSeams(
			t,
			func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
				return aws.Config{}, nil
			},
			func(aws.Config, ...func(*imds.Options)) client { return newTagsTestIMDSClient() },
		)

		d := NewResourceDetectorWithOptions(WithDescribeTags(regexp.MustCompile(".*")))
		for range 2 {
			_, err := d.Detect(t.Context())
			require.NoError(t, err)
		}
		assert.Equal(t, 1, *calls)
		assert.Len(t, fake.ids, 2)
	})

	t.Run("retry limits apply to the tags client", func(t *testing.T) {
		var retryer aws.Retryer
		orig := newTagsClient
		t.Cleanup(func() { newTagsClient = orig })
		newTagsClient = func(cfg aws.Config, region string) describeTagsAPI {
			c := newTagsClientFromConfig(cfg, region)
			retryer = c.(*tagsClient).retryer
			return &fakeTagsClient{pages: []tagsPage{{}}}
		}
		stubClientSeams(
			t,
			func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
				return aws.Config{}, nil
			},
			func(aws.Config, ...func(*imds.Options)) client { return newTagsTestIMDSClient() },
		)

		_, err := NewResourceDetectorWithOptions(
			WithDescribeTags(regexp.MustCompile(".*")),
			WithMaxAttempts(7),
		).Detect(t.Context())
		require.NoError(t, err)
		require.NotNil(t, retryer)
		assert.Equal(t, 7, retryer.MaxAttempts())
	})
}

func TestDetectBothTagSources(t *testing.T) {
	clientMock := newTagsTestIMDSClient()
	clientMock.On("GetMetadata", mock.Anything, &imds.GetMetadataInput{Path: "tags/instance"}, mock.Anything).
		Return(mockMetadataOutput("Name"), nil).Once()
	clientMock.On("GetMetadata", mock.Anything, &imds.GetMetadataInput{Path: "tags/instance/Name"}, mock.Anything).
		Return(mockMetadataOutput("web-1"), nil).Once()
	stubTagsClient(t, &fakeTagsClient{pages: []tagsPage{{
		Tags: []tag{ec2Tag("Name", "web-1"), ec2Tag("team", "payments")},
	}}})

	res, err := detectWithClient(t, clientMock,
		WithIMDSTags(regexp.MustCompile("^Name$")),
		WithDescribeTags(regexp.MustCompile(".*")),
	)
	require.NoError(t, err)

	v, ok := res.Set().Value("ec2.tag.Name")
	require.True(t, ok)
	assert.Equal(t, "web-1", v.AsString())
	v, ok = res.Set().Value("ec2.tag.team")
	require.True(t, ok)
	assert.Equal(t, "payments", v.AsString())
	clientMock.AssertExpectations(t)
}

func TestRecordErrors(t *testing.T) {
	doc := validIdentityDocument()

	testCases := []testCase{
		{
			name:        "404 returns no error",
			docOutput:   doc,
			metadataErr: newAwsResponseError(404),
		},
		{
			name:        "502 returns error",
			docOutput:   doc,
			metadataErr: newAwsResponseError(502),
			expectedErr: resource.ErrPartialResource,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientMock := new(mockClient)

			clientMock.On("GetInstanceIdentityDocument", mock.Anything, mock.Anything, mock.Anything).
				Return(tc.docOutput, tc.docErr)
			clientMock.On("GetMetadata", mock.Anything, mock.Anything, mock.Anything).
				Return(tc.metadataOutput, tc.metadataErr)

			_, err := detectWithClient(t, clientMock)
			assert.ErrorIs(t, err, tc.expectedErr)
		})
	}
}

func validIdentityDocument() *imds.GetInstanceIdentityDocumentOutput {
	doc := imds.InstanceIdentityDocument{
		MarketplaceProductCodes: []string{"1abc2defghijklm3nopqrs4tu"},
		AvailabilityZone:        "us-west-2b",
		PrivateIP:               "10.158.112.84",
		Version:                 "2017-09-30",
		Region:                  "us-west-2",
		InstanceID:              "i-1234567890abcdef0",
		InstanceType:            "t2.micro",
		AccountID:               "123456789012",
		PendingTime:             time.Date(2016, time.November, 19, 16, 32, 11, 0, time.UTC),
		ImageID:                 "ami-5fb8c835",
		Architecture:            "x86_64",
	}

	return &imds.GetInstanceIdentityDocumentOutput{
		InstanceIdentityDocument: doc,
		ResultMetadata:           middleware.Metadata{},
	}
}

func mockMetadataOutput(val string) *imds.GetMetadataOutput {
	return &imds.GetMetadataOutput{
		Content: io.NopCloser(bytes.NewReader([]byte(val))),
	}
}

func newAwsResponseError(statusCode int) *awshttp.ResponseError {
	err := &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{
			Response: &http.Response{
				StatusCode: statusCode,
				Body:       io.NopCloser(strings.NewReader("Bad Request")),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
			},
		},
		Err: errors.New("error fetching metadata"),
	}

	return &awshttp.ResponseError{
		ResponseError: err,
		RequestID:     "test123",
	}
}

func TestDetectDescribeTagsLoadsConfigWithInstanceRegion(t *testing.T) {
	t.Run("region is a config load option", func(t *testing.T) {
		var loaded awsconfig.LoadOptions
		var loadCalls int
		stubClientSeams(
			t,
			func(_ context.Context, optFns ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
				loadCalls++
				// The first load is the IMDS client, the second the tags client.
				if loadCalls == 2 {
					for _, fn := range optFns {
						require.NoError(t, fn(&loaded))
					}
				}
				return aws.Config{}, nil
			},
			func(aws.Config, ...func(*imds.Options)) client { return newTagsTestIMDSClient() },
		)
		stubTagsClient(t, &fakeTagsClient{pages: []tagsPage{{}}})

		_, err := NewResourceDetectorWithOptions(WithDescribeTags(regexp.MustCompile(".*"))).Detect(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "us-west-2", loaded.Region)
	})

	t.Run("assume-role profile without a region", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config")
		credsPath := filepath.Join(dir, "credentials")
		require.NoError(t, os.WriteFile(cfgPath, []byte(
			"[profile target]\nrole_arn = arn:aws:iam::123456789012:role/example\nsource_profile = base\n",
		), 0o600))
		require.NoError(t, os.WriteFile(credsPath, []byte(
			"[base]\naws_access_key_id = AKIDEXAMPLE\naws_secret_access_key = secret\n",
		), 0o600))
		t.Setenv("AWS_CONFIG_FILE", cfgPath)
		t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credsPath)
		t.Setenv("AWS_PROFILE", "target")
		t.Setenv("AWS_REGION", "")
		t.Setenv("AWS_DEFAULT_REGION", "")

		t.Setenv("AWS_ACCESS_KEY_ID", "")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "")
		t.Setenv("AWS_SESSION_TOKEN", "")

		// retrieve loads the config and retrieves credentials, which makes
		// the assume-role provider call STS. It returns the hosts that the
		// stubbed HTTP client was asked for.
		retrieve := func(extra ...func(*awsconfig.LoadOptions) error) (hosts []string, err error) {
			stub := stubHTTPClient(func(r *http.Request) (*http.Response, error) {
				hosts = append(hosts, r.URL.Host)
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"text/xml"}},
					Body: io.NopCloser(strings.NewReader(
						`<ErrorResponse><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>denied</Message></Error></ErrorResponse>`,
					)),
					Request: r,
				}, nil
			})
			opts := append([]func(*awsconfig.LoadOptions) error{awsconfig.WithHTTPClient(stub)}, extra...)
			cfg, loadErr := loadConfig(t.Context(), config{}, opts...)
			require.NoError(t, loadErr)
			_, err = cfg.Credentials.Retrieve(t.Context())
			return hosts, err
		}

		hosts, err := retrieve()
		require.Error(t, err)
		assert.ErrorContains(t, err, "Missing Region")
		assert.Empty(t, hosts)

		hosts, err = retrieve(awsconfig.WithRegion("us-west-2"))
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "Missing Region")
		assert.ErrorContains(t, err, "AccessDenied")
		assert.Equal(t, []string{"sts.us-west-2.amazonaws.com"}, hosts)
	})
}

// stubHTTPClient is an [aws.HTTPClient] that answers requests with fn.
type stubHTTPClient func(*http.Request) (*http.Response, error)

func (f stubHTTPClient) Do(r *http.Request) (*http.Response, error) { return f(r) }
