// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ec2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
)

const (
	tagsPageOne = `<?xml version="1.0" encoding="UTF-8"?>
<DescribeTagsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">
  <requestId>req-1</requestId>
  <tagSet>
    <item><resourceId>i-1234567890abcdef0</resourceId><resourceType>instance</resourceType><key>Name</key><value>web-1</value></item>
    <item><resourceId>i-1234567890abcdef0</resourceId><resourceType>instance</resourceType><key>empty</key><value/></item>
    <item><resourceId>i-1234567890abcdef0</resourceId><resourceType>instance</resourceType><key>no-value</key></item>
  </tagSet>
  <nextToken>token+/=2</nextToken>
</DescribeTagsResponse>`
	tagsPageTwo = `<DescribeTagsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">
  <requestId>req-2</requestId>
  <tagSet>
    <item><key>team</key><value>pay &amp; ments</value></item>
  </tagSet>
</DescribeTagsResponse>`
	tagsErrorBody = `<?xml version="1.0" encoding="UTF-8"?>
<Response><Errors><Error><Code>UnauthorizedOperation</Code><Message>not allowed</Message></Error></Errors><RequestID>req-err</RequestID></Response>`
)

// newTestTagsClient returns a client for the test server with static
// credentials and without any retry delay.
func newTestTagsClient(t *testing.T, srv *httptest.Server, optFns ...func(*aws.Config)) *tagsClient {
	t.Helper()
	cfg := aws.Config{
		Credentials:  credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", "session-token"),
		HTTPClient:   srv.Client(),
		BaseEndpoint: aws.String(srv.URL),
	}
	for _, fn := range optFns {
		fn(&cfg)
	}
	c := newTagsClientFromConfig(cfg, "us-west-2").(*tagsClient)
	c.sleep = func(context.Context, time.Duration) error { return nil }
	return c
}

func TestTagsClientRequest(t *testing.T) {
	var (
		mu    sync.Mutex
		reqs  []*http.Request
		forms []url.Values
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		form, err := url.ParseQuery(string(body))
		assert.NoError(t, err)
		mu.Lock()
		reqs = append(reqs, r)
		forms = append(forms, form)
		n := len(reqs)
		mu.Unlock()
		if n == 1 {
			_, _ = io.WriteString(w, tagsPageOne)
			return
		}
		_, _ = io.WriteString(w, tagsPageTwo)
	}))
	t.Cleanup(srv.Close)

	c := newTestTagsClient(t, srv)
	c.now = func() time.Time { return time.Date(2026, time.December, 6, 10, 0, 0, 0, time.UTC) }

	page, err := c.DescribeTags(t.Context(), "i-1234567890abcdef0", "")
	require.NoError(t, err)
	assert.Equal(t, "token+/=2", page.NextToken)
	require.Len(t, page.Tags, 3)
	assert.Equal(t, "Name", *page.Tags[0].Key)
	assert.Equal(t, "web-1", *page.Tags[0].Value)
	assert.Empty(t, *page.Tags[1].Value)
	assert.Nil(t, page.Tags[2].Value)

	page, err = c.DescribeTags(t.Context(), "i-1234567890abcdef0", page.NextToken)
	require.NoError(t, err)
	assert.Empty(t, page.NextToken)
	require.Len(t, page.Tags, 1)
	assert.Equal(t, "pay & ments", *page.Tags[0].Value)

	require.Len(t, reqs, 2)
	r := reqs[0]
	assert.Equal(t, http.MethodPost, r.Method)
	assert.Equal(t, "application/x-www-form-urlencoded; charset=utf-8", r.Header.Get("Content-Type"))
	assert.Equal(t, "session-token", r.Header.Get("X-Amz-Security-Token"))
	assert.Equal(t, "20261206T100000Z", r.Header.Get("X-Amz-Date"))
	auth := r.Header.Get("Authorization")
	assert.True(t, strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20261206/us-west-2/ec2/aws4_request"), auth)
	assert.Contains(t, auth, "SignedHeaders=")
	assert.Contains(t, auth, "Signature=")

	assert.Equal(t, url.Values{
		"Action":           {"DescribeTags"},
		"Version":          {"2016-11-15"},
		"Filter.1.Name":    {"resource-id"},
		"Filter.1.Value.1": {"i-1234567890abcdef0"},
		"Filter.2.Name":    {"resource-type"},
		"Filter.2.Value.1": {"instance"},
	}, forms[0])
	assert.Equal(t, "token+/=2", forms[1].Get("NextToken"))
}

func TestTagsClientErrors(t *testing.T) {
	t.Run("API error is not retried", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, tagsErrorBody)
		}))
		t.Cleanup(srv.Close)

		_, err := newTestTagsClient(t, srv).DescribeTags(t.Context(), "i-1", "")
		require.Error(t, err)
		var apiErr smithy.APIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, "UnauthorizedOperation", apiErr.ErrorCode())
		assert.Equal(t, "not allowed", apiErr.ErrorMessage())
		assert.Equal(t, smithy.FaultClient, apiErr.ErrorFault())
		assert.ErrorContains(t, err, "StatusCode: 403")
		assert.ErrorContains(t, err, "req-err")
		assert.EqualValues(t, 1, calls.Load())
	})

	t.Run("unparsable error body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "not xml")
		}))
		t.Cleanup(srv.Close)

		_, err := newTestTagsClient(t, srv).DescribeTags(t.Context(), "i-1", "")
		var apiErr smithy.APIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, "UnknownError", apiErr.ErrorCode())
		assert.Equal(t, "Bad Request", apiErr.ErrorMessage())
	})

	t.Run("malformed success body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "<DescribeTagsResponse><tagSet>")
		}))
		t.Cleanup(srv.Close)

		_, err := newTestTagsClient(t, srv).DescribeTags(t.Context(), "i-1", "")
		assert.ErrorContains(t, err, "decode DescribeTags response")
	})

	t.Run("credentials error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("request must not be sent")
		}))
		t.Cleanup(srv.Close)

		errCreds := errors.New("no credentials")
		c := newTestTagsClient(t, srv, func(cfg *aws.Config) {
			cfg.Credentials = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				return aws.Credentials{}, errCreds
			})
		})
		_, err := c.DescribeTags(t.Context(), "i-1", "")
		assert.ErrorIs(t, err, errCreds)
	})

	t.Run("missing credentials provider", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		t.Cleanup(srv.Close)

		c := newTestTagsClient(t, srv, func(cfg *aws.Config) { cfg.Credentials = nil })
		_, err := c.DescribeTags(t.Context(), "i-1", "")
		assert.ErrorContains(t, err, "no AWS credentials provider")
	})
}

func TestTagsClientRetries(t *testing.T) {
	t.Run("server errors are retried until success", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `<Response><Errors><Error><Code>ServiceUnavailable</Code><Message>busy</Message></Error></Errors></Response>`)
				return
			}
			_, _ = io.WriteString(w, tagsPageTwo)
		}))
		t.Cleanup(srv.Close)

		page, err := newTestTagsClient(t, srv).DescribeTags(t.Context(), "i-1", "")
		require.NoError(t, err)
		assert.Len(t, page.Tags, 1)
		assert.EqualValues(t, 3, calls.Load())
	})

	t.Run("throttling is retried", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `<Response><Errors><Error><Code>RequestLimitExceeded</Code><Message>slow down</Message></Error></Errors></Response>`)
				return
			}
			_, _ = io.WriteString(w, tagsPageTwo)
		}))
		t.Cleanup(srv.Close)

		_, err := newTestTagsClient(t, srv).DescribeTags(t.Context(), "i-1", "")
		require.NoError(t, err)
		assert.EqualValues(t, 2, calls.Load())
	})

	t.Run("stops at the maximum attempts", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		_, err := newTestTagsClient(t, srv, func(cfg *aws.Config) { cfg.RetryMaxAttempts = 4 }).
			DescribeTags(t.Context(), "i-1", "")
		require.Error(t, err)
		assert.EqualValues(t, 4, calls.Load())
	})

	t.Run("canceled context stops retrying", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		ctx, cancel := context.WithCancel(t.Context())
		c := newTestTagsClient(t, srv)
		c.sleep = func(ctx context.Context, _ time.Duration) error {
			cancel()
			return ctx.Err()
		}
		_, err := c.DescribeTags(ctx, "i-1", "")
		assert.ErrorIs(t, err, context.Canceled)
		assert.EqualValues(t, 1, calls.Load())
	})
}

// endpointURL returns the URL of a host with the given scheme.
func endpointURL(scheme, host string) string {
	return (&url.URL{Scheme: scheme, Host: host}).String()
}

// TestTagsClientEndpoint checks the endpoints against the ones that the EC2
// service client of the AWS SDK resolves for each partition and variant.
func TestTagsClientEndpoint(t *testing.T) {
	for _, tt := range []struct {
		region                                string
		plain, fips, dualStack, fipsDualStack string
	}{
		{
			"us-west-2",
			"ec2.us-west-2.amazonaws.com", "ec2-fips.us-west-2.amazonaws.com",
			"ec2.us-west-2.api.aws", "ec2-fips.us-west-2.api.aws",
		},
		{
			// The GovCloud EC2 API has no separate FIPS host name.
			"us-gov-west-1",
			"ec2.us-gov-west-1.amazonaws.com", "ec2.us-gov-west-1.amazonaws.com",
			"ec2.us-gov-west-1.api.aws", "ec2-fips.us-gov-west-1.api.aws",
		},
		{
			"cn-north-1",
			"ec2.cn-north-1.amazonaws.com.cn", "ec2-fips.cn-north-1.amazonaws.com.cn",
			"ec2.cn-north-1.api.amazonwebservices.com.cn", "ec2-fips.cn-north-1.api.amazonwebservices.com.cn",
		},
		{
			"eusc-de-east-1",
			"ec2.eusc-de-east-1.amazonaws.eu", "ec2-fips.eusc-de-east-1.amazonaws.eu",
			"ec2.eusc-de-east-1.api.amazonwebservices.eu", "ec2-fips.eusc-de-east-1.api.amazonwebservices.eu",
		},
		{
			"us-iso-east-1",
			"ec2.us-iso-east-1.c2s.ic.gov", "ec2-fips.us-iso-east-1.c2s.ic.gov",
			"ec2.us-iso-east-1.api.aws.ic.gov", "ec2-fips.us-iso-east-1.api.aws.ic.gov",
		},
		{
			"us-isob-east-1",
			"ec2.us-isob-east-1.sc2s.sgov.gov", "ec2-fips.us-isob-east-1.sc2s.sgov.gov",
			"ec2.us-isob-east-1.api.aws.scloud", "ec2-fips.us-isob-east-1.api.aws.scloud",
		},
		{
			"eu-isoe-west-1",
			"ec2.eu-isoe-west-1.cloud.adc-e.uk", "ec2-fips.eu-isoe-west-1.cloud.adc-e.uk",
			"ec2.eu-isoe-west-1.api.cloud-aws.adc-e.uk", "ec2-fips.eu-isoe-west-1.api.cloud-aws.adc-e.uk",
		},
		{
			"us-isof-south-1",
			"ec2.us-isof-south-1.csp.hci.ic.gov", "ec2-fips.us-isof-south-1.csp.hci.ic.gov",
			"ec2.us-isof-south-1.api.aws.hci.ic.gov", "ec2-fips.us-isof-south-1.api.aws.hci.ic.gov",
		},
	} {
		for _, v := range []struct {
			name      string
			fips      aws.FIPSEndpointState
			dualState aws.DualStackEndpointState
			want      string
		}{
			{"default", aws.FIPSEndpointStateUnset, aws.DualStackEndpointStateUnset, tt.plain},
			{"disabled", aws.FIPSEndpointStateDisabled, aws.DualStackEndpointStateDisabled, tt.plain},
			{"fips", aws.FIPSEndpointStateEnabled, aws.DualStackEndpointStateUnset, tt.fips},
			{"dual-stack", aws.FIPSEndpointStateUnset, aws.DualStackEndpointStateEnabled, tt.dualStack},
			{"fips and dual-stack", aws.FIPSEndpointStateEnabled, aws.DualStackEndpointStateEnabled, tt.fipsDualStack},
		} {
			t.Run(tt.region+"/"+v.name, func(t *testing.T) {
				cfg := aws.Config{ConfigSources: []any{awsconfig.EnvConfig{
					UseFIPSEndpoint:      v.fips,
					UseDualStackEndpoint: v.dualState,
				}}}
				c := newTagsClientFromConfig(cfg, tt.region).(*tagsClient)
				require.NoError(t, c.endpointErr)
				assert.Equal(t, endpointURL("https", v.want), c.endpoint)
			})
		}
	}

	t.Run("no config sources", func(t *testing.T) {
		c := newTagsClientFromConfig(aws.Config{}, "eusc-de-east-1").(*tagsClient)
		assert.Equal(t, endpointURL("https", "ec2.eusc-de-east-1.amazonaws.eu"), c.endpoint)
	})

	t.Run("first source with a setting wins", func(t *testing.T) {
		cfg := aws.Config{ConfigSources: []any{
			awsconfig.EnvConfig{},
			awsconfig.SharedConfig{UseFIPSEndpoint: aws.FIPSEndpointStateEnabled},
			awsconfig.EnvConfig{UseFIPSEndpoint: aws.FIPSEndpointStateDisabled},
		}}
		c := newTagsClientFromConfig(cfg, "us-west-2").(*tagsClient)
		assert.Equal(t, endpointURL("https", "ec2-fips.us-west-2.amazonaws.com"), c.endpoint)
	})

	t.Run("loaded config", func(t *testing.T) {
		t.Setenv("AWS_USE_FIPS_ENDPOINT", "true")
		t.Setenv("AWS_USE_DUALSTACK_ENDPOINT", "true")
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
		t.Setenv("AWS_CONFIG_FILE", "")
		t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "")
		cfg, err := loadConfig(t.Context(), config{})
		require.NoError(t, err)
		c := newTagsClientFromConfig(cfg, "eusc-de-east-1").(*tagsClient)
		assert.Equal(t, endpointURL("https", "ec2-fips.eusc-de-east-1.api.amazonwebservices.eu"), c.endpoint)
	})

	t.Run("unknown regions use the default partition", func(t *testing.T) {
		c := newTagsClientFromConfig(aws.Config{}, "xx-nowhere-1").(*tagsClient)
		assert.Equal(t, endpointURL("https", "ec2.xx-nowhere-1.amazonaws.com"), c.endpoint)
	})
}

func TestTagsClientBaseEndpoint(t *testing.T) {
	local := endpointURL("http", "localhost:4566")
	global := endpointURL("http", "global.test")
	service := endpointURL("http", "ec2.test")
	shared := endpointURL("http", "shared.test")
	sharedConfig := awsconfig.SharedConfig{Services: awsconfig.Services{
		ServiceValues: map[string]map[string]string{
			"ec2": {"endpoint_url": shared},
			"s3":  {"endpoint_url": endpointURL("http", "s3.test")},
		},
	}}

	for _, tt := range []struct {
		name    string
		env     map[string]string
		cfg     aws.Config
		want    string
		wantErr string
	}{
		{
			name: "region endpoint",
			want: endpointURL("https", "ec2.us-west-2.amazonaws.com"),
		},
		{
			name: "base endpoint of the config",
			cfg:  aws.Config{BaseEndpoint: aws.String(local)},
			want: local,
		},
		{
			name: "empty base endpoint",
			cfg:  aws.Config{BaseEndpoint: aws.String("")},
			want: endpointURL("https", "ec2.us-west-2.amazonaws.com"),
		},
		{
			name: "service environment variable",
			env:  map[string]string{"AWS_ENDPOINT_URL_EC2": service},
			cfg:  aws.Config{ConfigSources: []any{awsconfig.EnvConfig{}}},
			want: service,
		},
		{
			name: "service environment variable wins over the global one",
			env:  map[string]string{"AWS_ENDPOINT_URL_EC2": service, "AWS_ENDPOINT_URL": global},
			cfg: aws.Config{
				BaseEndpoint:  aws.String(global),
				ConfigSources: []any{awsconfig.EnvConfig{}},
			},
			want: service,
		},
		{
			name: "global environment variable only",
			env:  map[string]string{"AWS_ENDPOINT_URL": global},
			cfg: aws.Config{
				BaseEndpoint:  aws.String(global),
				ConfigSources: []any{awsconfig.EnvConfig{}, sharedConfig},
			},
			want: global,
		},
		{
			// As in the EC2 service client, an exported empty variable
			// still keeps the shared config from setting the endpoint.
			name: "empty global environment variable",
			env:  map[string]string{"AWS_ENDPOINT_URL": ""},
			cfg:  aws.Config{ConfigSources: []any{awsconfig.EnvConfig{}, sharedConfig}},
			want: endpointURL("https", "ec2.us-west-2.amazonaws.com"),
		},
		{
			name: "empty service environment variable",
			env:  map[string]string{"AWS_ENDPOINT_URL": global, "AWS_ENDPOINT_URL_EC2": ""},
			cfg: aws.Config{
				BaseEndpoint:  aws.String(global),
				ConfigSources: []any{awsconfig.EnvConfig{}, sharedConfig},
			},
			want: shared,
		},
		{
			name: "service of the shared config",
			cfg:  aws.Config{ConfigSources: []any{awsconfig.EnvConfig{}, sharedConfig}},
			want: shared,
		},
		{
			name: "service of the shared config wins over the base endpoint",
			cfg: aws.Config{
				BaseEndpoint:  aws.String(global),
				ConfigSources: []any{awsconfig.EnvConfig{}, sharedConfig},
			},
			want: shared,
		},
		{
			name: "service environment variable wins over the shared config",
			env:  map[string]string{"AWS_ENDPOINT_URL_EC2": service},
			cfg:  aws.Config{ConfigSources: []any{awsconfig.EnvConfig{}, sharedConfig}},
			want: service,
		},
		{
			name: "ignored configured endpoints",
			env:  map[string]string{"AWS_ENDPOINT_URL_EC2": service},
			cfg: aws.Config{ConfigSources: []any{
				awsconfig.EnvConfig{IgnoreConfiguredEndpoints: aws.Bool(true)}, sharedConfig,
			}},
			want: endpointURL("https", "ec2.us-west-2.amazonaws.com"),
		},
		{
			name: "environment false wins over ignore of the shared config",
			env:  map[string]string{"AWS_ENDPOINT_URL_EC2": service},
			cfg: aws.Config{ConfigSources: []any{
				awsconfig.EnvConfig{IgnoreConfiguredEndpoints: aws.Bool(false)},
				awsconfig.SharedConfig{
					IgnoreConfiguredEndpoints: aws.Bool(true),
					Services:                  sharedConfig.Services,
				},
			}},
			want: service,
		},
		{
			name: "ignore of the shared config",
			cfg: aws.Config{ConfigSources: []any{
				awsconfig.EnvConfig{},
				awsconfig.SharedConfig{
					IgnoreConfiguredEndpoints: aws.Bool(true),
					Services:                  sharedConfig.Services,
				},
			}},
			want: endpointURL("https", "ec2.us-west-2.amazonaws.com"),
		},
		{
			name: "fips with a base endpoint",
			cfg: aws.Config{
				BaseEndpoint:  aws.String(local),
				ConfigSources: []any{awsconfig.EnvConfig{UseFIPSEndpoint: aws.FIPSEndpointStateEnabled}},
			},
			wantErr: "FIPS and custom endpoint",
		},
		{
			name: "dual-stack with a service endpoint",
			cfg: aws.Config{ConfigSources: []any{
				awsconfig.EnvConfig{UseDualStackEndpoint: aws.DualStackEndpointStateEnabled}, sharedConfig,
			}},
			wantErr: "dual-stack and custom endpoint",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AWS_ENDPOINT_URL", "")
			os.Unsetenv("AWS_ENDPOINT_URL")
			t.Setenv("AWS_ENDPOINT_URL_EC2", "")
			os.Unsetenv("AWS_ENDPOINT_URL_EC2")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			c := newTagsClientFromConfig(tt.cfg, "us-west-2").(*tagsClient)
			if tt.wantErr != "" {
				require.ErrorContains(t, c.endpointErr, tt.wantErr)
				_, err := c.DescribeTags(t.Context(), "i-1", "")
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, c.endpointErr)
			assert.Equal(t, tt.want, c.endpoint)
		})
	}
}

// TestTagsClientMaxAttemptsWinsOverEnvironment covers the interaction of the
// WithMaxAttempts option with AWS_MAX_ATTEMPTS and the shared config.
func TestTagsClientMaxAttemptsWinsOverEnvironment(t *testing.T) {
	t.Setenv("AWS_MAX_ATTEMPTS", "9")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_REGION", "us-west-2")
	t.Setenv("AWS_CONFIG_FILE", "")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "")

	t.Run("environment applies without the option", func(t *testing.T) {
		cfg, err := loadConfig(t.Context(), config{})
		require.NoError(t, err)
		assert.Equal(t, 9, cfg.RetryMaxAttempts)
		c := newTagsClientFromConfig(cfg, "us-west-2").(*tagsClient)
		assert.Equal(t, 9, c.retryer.MaxAttempts())
	})

	t.Run("environment applies with only the max backoff option", func(t *testing.T) {
		backoff := 3 * time.Second
		cfg, err := loadConfig(t.Context(), config{maxBackoff: &backoff})
		require.NoError(t, err)
		assert.Equal(t, 9, cfg.Retryer().MaxAttempts())
		c := newTagsClientFromConfig(cfg, "us-west-2").(*tagsClient)
		assert.Equal(t, 9, c.retryer.MaxAttempts())
	})

	for _, limit := range []int{2, 12} {
		t.Run("option wins", func(t *testing.T) {
			cfg, err := loadConfig(t.Context(), config{maxAttempts: &limit})
			require.NoError(t, err)
			assert.Equal(t, limit, cfg.RetryMaxAttempts)
			c := newTagsClientFromConfig(cfg, "us-west-2").(*tagsClient)
			assert.Equal(t, limit, c.retryer.MaxAttempts())
		})
	}

	t.Run("requests are limited by the option", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(srv.Close)

		attempts := 2
		cfg, err := loadConfig(t.Context(), config{maxAttempts: &attempts}, awsconfig.WithHTTPClient(srv.Client()))
		require.NoError(t, err)
		cfg.BaseEndpoint = aws.String(srv.URL)
		c := newTagsClientFromConfig(cfg, "us-west-2").(*tagsClient)
		c.sleep = func(context.Context, time.Duration) error { return nil }

		_, err = c.DescribeTags(t.Context(), "i-1", "")
		require.Error(t, err)
		assert.EqualValues(t, 2, calls.Load())
	})
}

func TestDetectDescribeTagsEndToEnd(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if calls.Add(1) == 1 {
			assert.NotContains(t, string(body), "NextToken")
			_, _ = io.WriteString(w, tagsPageOne)
			return
		}
		assert.Contains(t, string(body), "NextToken=token%2B%2F%3D2")
		_, _ = io.WriteString(w, tagsPageTwo)
	}))
	t.Cleanup(srv.Close)

	stubClientSeams(
		t,
		func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
			return aws.Config{
				Credentials:  credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", ""),
				HTTPClient:   srv.Client(),
				BaseEndpoint: aws.String(srv.URL),
			}, nil
		},
		func(aws.Config, ...func(*imds.Options)) client { return newTagsTestIMDSClient() },
	)

	res, err := NewResourceDetectorWithOptions(WithDescribeTags(regexp.MustCompile(".*"))).Detect(t.Context())
	require.NoError(t, err)
	assert.EqualValues(t, 2, calls.Load())

	got := map[attribute.Key]string{}
	for _, kv := range res.Attributes() {
		got[kv.Key] = kv.Value.String()
	}
	assert.Equal(t, "web-1", got["ec2.tag.Name"])
	assert.Empty(t, got["ec2.tag.empty"])
	assert.Equal(t, "pay & ments", got["ec2.tag.team"])
	assert.NotContains(t, got, attribute.Key("ec2.tag.no-value"))
}

// expectedAuthorization recomputes the SigV4 Authorization header of a request
// that the server received, from its body and from the headers that it lists as
// signed. The signature does not match if the payload hash of the client is not
// the hash of the body that it sent.
func expectedAuthorization(t *testing.T, r *http.Request, body []byte, creds aws.Credentials, region string, now time.Time) string {
	t.Helper()

	auth := r.Header.Get("Authorization")
	_, signed, found := strings.Cut(auth, "SignedHeaders=")
	require.True(t, found, auth)
	signed, _, _ = strings.Cut(signed, ",")

	u := url.URL{Scheme: "http", Host: r.Host, Path: r.URL.Path}
	req, err := http.NewRequestWithContext(t.Context(), r.Method, u.String(), bytes.NewReader(body))
	require.NoError(t, err)
	for name := range strings.SplitSeq(signed, ";") {
		switch name {
		case "host", "content-length", "x-amz-date", "x-amz-security-token":
			// Set from the request itself, or by the signer.
		default:
			require.NotEmpty(t, r.Header.Values(name), name)
			req.Header[http.CanonicalHeaderKey(name)] = r.Header.Values(name)
		}
	}

	sum := sha256.Sum256(body)
	require.NoError(t, v4.NewSigner().SignHTTP(t.Context(), creds, req, hex.EncodeToString(sum[:]), "ec2", region, now))
	return req.Header.Get("Authorization")
}

func TestTagsClientSignature(t *testing.T) {
	now := time.Date(2026, time.December, 6, 10, 0, 0, 0, time.UTC)
	creds := aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret", SessionToken: "session-token"}

	var (
		mu       sync.Mutex
		received []*http.Request
		bodies   [][]byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		mu.Lock()
		received = append(received, r)
		bodies = append(bodies, body)
		mu.Unlock()
		_, _ = io.WriteString(w, tagsPageTwo)
	}))
	t.Cleanup(srv.Close)

	c := newTestTagsClient(t, srv)
	c.now = func() time.Time { return now }

	// The second request has a token, which changes the body.
	for _, token := range []string{"", "token+/=2"} {
		_, err := c.DescribeTags(t.Context(), "i-1234567890abcdef0", token)
		require.NoError(t, err)
	}

	require.Len(t, received, 2)
	assert.NotEqual(t, bodies[0], bodies[1])
	for i, r := range received {
		assert.Equal(t, "20261206T100000Z", r.Header.Get("X-Amz-Date"))
		assert.Equal(t, creds.SessionToken, r.Header.Get("X-Amz-Security-Token"))
		assert.Equal(t, expectedAuthorization(t, r, bodies[i], creds, "us-west-2", now), r.Header.Get("Authorization"))
	}
}

// TestTagsClientSignatureDetectsWrongPayloadHash makes sure that the signature
// check of TestTagsClientSignature fails for a request that was signed with
// another payload hash.
func TestTagsClientSignatureDetectsWrongPayloadHash(t *testing.T) {
	now := time.Date(2026, time.December, 6, 10, 0, 0, 0, time.UTC)
	creds := aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"}
	body := []byte(describeTagsBody("i-1", ""))

	u := url.URL{Scheme: "http", Host: "ec2.test", Path: "/"}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, u.String(), bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	wrong := sha256.Sum256([]byte("other"))
	require.NoError(t, v4.NewSigner().SignHTTP(t.Context(), creds, req, hex.EncodeToString(wrong[:]), "ec2", "us-west-2", now))

	received := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", bytes.NewReader(body))
	received.Host = "ec2.test"
	received.Header = req.Header
	assert.NotEqual(t, expectedAuthorization(t, received, body, creds, "us-west-2", now), received.Header.Get("Authorization"))
}

// trackedBody records if it was closed.
type trackedBody struct {
	io.Reader
	closed atomic.Bool
}

func (b *trackedBody) Close() error {
	b.closed.Store(true)
	return nil
}

type trackedHTTPClient struct {
	status int
	reader io.Reader
	body   *trackedBody
}

func (c *trackedHTTPClient) Do(*http.Request) (*http.Response, error) {
	c.body = &trackedBody{Reader: c.reader}
	return &http.Response{StatusCode: c.status, Body: c.body, Header: http.Header{}}, nil
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestTagsClientClosesResponseBody(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  int
		reader  io.Reader
		wantErr string
	}{
		{"success", http.StatusOK, strings.NewReader(tagsPageTwo), ""},
		{"API error", http.StatusForbidden, strings.NewReader(tagsErrorBody), "UnauthorizedOperation"},
		{"server error", http.StatusBadRequest, strings.NewReader("not xml"), "UnknownError"},
		{"malformed body", http.StatusOK, strings.NewReader("<DescribeTagsResponse>"), "decode DescribeTags response"},
		{"read error", http.StatusOK, errReader{errors.New("connection reset")}, "connection reset"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hc := &trackedHTTPClient{status: tt.status, reader: tt.reader}
			c := newTagsClientFromConfig(aws.Config{
				Credentials:  credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", ""),
				HTTPClient:   hc,
				BaseEndpoint: aws.String(endpointURL("http", "ec2.test")),
				Retryer:      func() aws.Retryer { return aws.NopRetryer{} },
			}, "us-west-2")

			_, err := c.DescribeTags(t.Context(), "i-1", "")
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
			require.NotNil(t, hc.body)
			assert.True(t, hc.body.closed.Load(), "response body was not closed")
		})
	}
}

func TestTagsClientResponseSizeCap(t *testing.T) {
	// padded returns a valid response of exactly size bytes.
	padded := func(size int) string {
		const head, tail = "<DescribeTagsResponse><tagSet><item><key>k</key><value>v</value></item></tagSet>", "</DescribeTagsResponse>"
		return head + strings.Repeat(" ", size-len(head)-len(tail)) + tail
	}

	for _, tt := range []struct {
		name    string
		size    int
		wantErr bool
	}{
		{"at the cap", maxTagsResponseSize, false},
		{"over the cap", maxTagsResponseSize + 1, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, padded(tt.size))
			}))
			t.Cleanup(srv.Close)

			page, err := newTestTagsClient(t, srv).DescribeTags(t.Context(), "i-1", "")
			if tt.wantErr {
				assert.ErrorContains(t, err, "decode DescribeTags response")
				return
			}
			require.NoError(t, err)
			assert.Len(t, page.Tags, 1)
		})
	}

	t.Run("error bodies are capped", func(t *testing.T) {
		var read atomic.Int64
		hc := &trackedHTTPClient{
			status: http.StatusBadRequest,
			reader: io.TeeReader(io.LimitReader(zeroReader{}, 4*maxTagsResponseSize), countWriter{&read}),
		}
		c := newTagsClientFromConfig(aws.Config{
			Credentials:  credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", ""),
			HTTPClient:   hc,
			BaseEndpoint: aws.String(endpointURL("http", "ec2.test")),
			Retryer:      func() aws.Retryer { return aws.NopRetryer{} },
		}, "us-west-2")
		_, err := c.DescribeTags(t.Context(), "i-1", "")
		require.Error(t, err)
		assert.LessOrEqual(t, read.Load(), int64(maxTagsResponseSize))
	})
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

type countWriter struct{ n *atomic.Int64 }

func (w countWriter) Write(p []byte) (int, error) {
	w.n.Add(int64(len(p)))
	return len(p), nil
}

// tokenRetryer records the retry tokens that are acquired and how they are
// released.
type tokenRetryer struct {
	aws.RetryerV2

	mu       sync.Mutex
	acquired int
	released []error
	// releaseErr is returned by the release functions.
	releaseErr error
}

func (r *tokenRetryer) GetRetryToken(context.Context, error) (func(error) error, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.acquired++
	return func(err error) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.released = append(r.released, err)
		return r.releaseErr
	}, nil
}

func TestTagsClientReleasesRetryTokens(t *testing.T) {
	newRetryer := func(attempts int) *tokenRetryer {
		return &tokenRetryer{RetryerV2: retry.NewStandard(func(o *retry.StandardOptions) { o.MaxAttempts = attempts })}
	}
	serve := func(t *testing.T, failures int) *httptest.Server {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if int(calls.Add(1)) <= failures {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = io.WriteString(w, tagsPageTwo)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	with := func(r *tokenRetryer) func(*aws.Config) {
		return func(cfg *aws.Config) { cfg.Retryer = func() aws.Retryer { return r } }
	}

	t.Run("released without an error after a success", func(t *testing.T) {
		r := newRetryer(3)
		_, err := newTestTagsClient(t, serve(t, 1), with(r)).DescribeTags(t.Context(), "i-1", "")
		require.NoError(t, err)
		assert.Equal(t, 1, r.acquired)
		assert.Equal(t, []error{nil}, r.released)
	})

	t.Run("released with the error after a failure", func(t *testing.T) {
		r := newRetryer(3)
		_, err := newTestTagsClient(t, serve(t, 10), with(r)).DescribeTags(t.Context(), "i-1", "")
		require.Error(t, err)
		assert.Equal(t, 2, r.acquired)
		require.Len(t, r.released, 2)
		for _, releaseErr := range r.released {
			var apiErr smithy.APIError
			assert.ErrorAs(t, releaseErr, &apiErr)
		}
	})

	t.Run("no token without a retry", func(t *testing.T) {
		r := newRetryer(3)
		_, err := newTestTagsClient(t, serve(t, 0), with(r)).DescribeTags(t.Context(), "i-1", "")
		require.NoError(t, err)
		assert.Zero(t, r.acquired)
		assert.Empty(t, r.released)
	})

	t.Run("release error after a failure is returned", func(t *testing.T) {
		r := newRetryer(3)
		r.releaseErr = errors.New("quota")
		_, err := newTestTagsClient(t, serve(t, 10), with(r)).DescribeTags(t.Context(), "i-1", "")
		assert.ErrorContains(t, err, "failed to release retry token")
		assert.Equal(t, 1, r.acquired)
	})

	t.Run("release error after a success is ignored", func(t *testing.T) {
		r := newRetryer(3)
		r.releaseErr = errors.New("quota")
		_, err := newTestTagsClient(t, serve(t, 1), with(r)).DescribeTags(t.Context(), "i-1", "")
		assert.NoError(t, err)
	})
}

// eofTransport closes the connection without a response for the first
// failures requests and then serves the second page of tags.
type eofTransport struct {
	failures int
	calls    int
}

func (r *eofTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.calls++
	if r.calls <= r.failures {
		return nil, &url.Error{Op: "Post", URL: "https://ec2.test", Err: io.EOF}
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(tagsPageTwo)),
	}, nil
}

func TestTagsClientRetriesTransportError(t *testing.T) {
	newClient := func(rt http.RoundTripper, attempts int) *tagsClient {
		c := newTagsClientFromConfig(aws.Config{
			Credentials:  credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", ""),
			HTTPClient:   &http.Client{Transport: rt},
			BaseEndpoint: aws.String("https://ec2.test"),
			Retryer: func() aws.Retryer {
				return retry.NewStandard(func(o *retry.StandardOptions) { o.MaxAttempts = attempts })
			},
		}, "us-west-2").(*tagsClient)
		c.sleep = func(context.Context, time.Duration) error { return nil }
		return c
	}

	t.Run("succeeds after an initial EOF", func(t *testing.T) {
		rt := &eofTransport{failures: 1}
		page, err := newClient(rt, 3).DescribeTags(t.Context(), "i-1", "")
		require.NoError(t, err)
		assert.Len(t, page.Tags, 1)
		assert.Equal(t, 2, rt.calls)
	})

	t.Run("gives up at the limit", func(t *testing.T) {
		rt := &eofTransport{failures: 10}
		_, err := newClient(rt, 3).DescribeTags(t.Context(), "i-1", "")
		require.ErrorIs(t, err, io.EOF)
		assert.Equal(t, 3, rt.calls)
	})
}

// TestTagsClientRestoresRetryQuota checks that successful calls give back the
// retry quota that failed retries used.
func TestTagsClientRestoresRetryQuota(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, tagsPageTwo)
	}))
	t.Cleanup(srv.Close)

	var attempts atomic.Int32
	counting := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		attempts.Add(1)
		return srv.Client().Transport.RoundTrip(r)
	})}
	c := newTestTagsClient(t, srv, func(cfg *aws.Config) {
		cfg.HTTPClient = counting
		limiter := ratelimit.NewTokenRateLimit(10)
		cfg.Retryer = func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.MaxAttempts = 3
				o.RetryCost = 5
				o.NoRetryIncrement = 1
				o.RateLimiter = limiter
			})
		}
	})

	// The failing calls use up the quota of the retryer.
	fail.Store(true)
	for range 3 {
		_, err := c.DescribeTags(t.Context(), "i-1", "")
		require.Error(t, err)
	}
	attempts.Store(0)
	_, err := c.DescribeTags(t.Context(), "i-1", "")
	require.Error(t, err)
	require.EqualValues(t, 1, attempts.Load(), "no quota is left for a retry")

	// Successful calls give the quota back.
	fail.Store(false)
	for range 5 {
		_, err := c.DescribeTags(t.Context(), "i-1", "")
		require.NoError(t, err)
	}
	fail.Store(true)
	attempts.Store(0)
	_, err = c.DescribeTags(t.Context(), "i-1", "")
	require.Error(t, err)
	assert.EqualValues(t, 2, attempts.Load(), "the quota allows a retry again")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestTagsClientRetriesUnmodeledTooManyRequests checks that a 429 response is
// retried whatever its error code, as for the EC2 service client.
func TestTagsClientRetriesUnmodeledTooManyRequests(t *testing.T) {
	for name, body := range map[string]string{
		"unknown code": `<Response><Errors><Error><Code>SomethingElse</Code><Message>slow down</Message></Error></Errors><RequestID>req-429</RequestID></Response>`,
		"not xml":      "too many requests",
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) < 3 {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, body)
					return
				}
				_, _ = io.WriteString(w, tagsPageTwo)
			}))
			t.Cleanup(srv.Close)

			page, err := newTestTagsClient(t, srv).DescribeTags(t.Context(), "i-1", "")
			require.NoError(t, err)
			assert.Len(t, page.Tags, 1)
			assert.EqualValues(t, 3, calls.Load())
		})
	}
}

func TestTagsClientErrorTypes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, tagsErrorBody)
	}))
	t.Cleanup(srv.Close)

	_, err := newTestTagsClient(t, srv).DescribeTags(t.Context(), "i-1", "")
	var generic *smithy.GenericAPIError
	require.ErrorAs(t, err, &generic)
	assert.Equal(t, smithy.FaultClient, generic.ErrorFault())
	var awsResp *awshttp.ResponseError
	require.ErrorAs(t, err, &awsResp)
	assert.Equal(t, http.StatusForbidden, awsResp.HTTPStatusCode())
	assert.Equal(t, "req-err", awsResp.ServiceRequestID())
	var smithyResp *smithyhttp.ResponseError
	require.ErrorAs(t, err, &smithyResp)
}

func TestParseAPIErrorFault(t *testing.T) {
	err := parseAPIError(&http.Response{StatusCode: http.StatusServiceUnavailable}, nil)
	var apiErr smithy.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, smithy.FaultServer, apiErr.ErrorFault())
}

func TestTagsClientRetryMode(t *testing.T) {
	for _, tt := range []struct {
		name     string
		mode     aws.RetryMode
		adaptive bool
	}{
		{name: "unset", adaptive: false},
		{name: "standard", mode: aws.RetryModeStandard, adaptive: false},
		{name: "adaptive", mode: aws.RetryModeAdaptive, adaptive: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newTagsClientFromConfig(aws.Config{
				RetryMode:        tt.mode,
				RetryMaxAttempts: 7,
			}, "us-west-2").(*tagsClient)
			_, isAdaptive := c.retryer.(*retry.AdaptiveMode)
			assert.Equal(t, tt.adaptive, isAdaptive)
			assert.Equal(t, 7, c.retryer.MaxAttempts())
		})
	}
}

// TestTagsClientAdaptiveAttemptTokens checks that an adaptive retryer gets an
// attempt token for every attempt, so that it rate limits the retries too.
func TestTagsClientAdaptiveAttemptTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)

	c := newTestTagsClient(t, srv, func(cfg *aws.Config) { cfg.RetryMode = aws.RetryModeAdaptive })
	require.True(t, c.tokenPerAttempt)
	var released []error
	c.retryer = recordingRetryer{
		RetryerV2: c.retryer,
		onRelease: func(err error) { released = append(released, err) },
	}
	_, err := c.DescribeTags(t.Context(), "i-1", "")
	require.Error(t, err)
	require.Len(t, released, 3)
	for _, releaseErr := range released {
		var apiErr smithy.APIError
		assert.ErrorAs(t, releaseErr, &apiErr)
	}
}

// recordingRetryer reports the results that its attempt tokens are released
// with.
type recordingRetryer struct {
	aws.RetryerV2

	onRelease func(error)
}

func (r recordingRetryer) GetAttemptToken(ctx context.Context) (func(error) error, error) {
	release, err := r.RetryerV2.GetAttemptToken(ctx)
	if err != nil {
		return nil, err
	}
	return func(opErr error) error {
		r.onRelease(opErr)
		return release(opErr)
	}, nil
}
