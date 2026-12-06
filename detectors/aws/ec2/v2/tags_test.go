// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ec2

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/smithy-go"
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

func TestTagsClientEndpoint(t *testing.T) {
	for region, wantHost := range map[string]string{
		"us-west-2":       "ec2.us-west-2.amazonaws.com",
		"cn-north-1":      "ec2.cn-north-1.amazonaws.com.cn",
		"us-iso-east-1":   "ec2.us-iso-east-1.c2s.ic.gov",
		"us-isob-east-1":  "ec2.us-isob-east-1.sc2s.sgov.gov",
		"eu-isoe-west-1":  "ec2.eu-isoe-west-1.cloud.adc-e.uk",
		"us-isof-south-1": "ec2.us-isof-south-1.csp.hci.ic.gov",
	} {
		c := newTagsClientFromConfig(aws.Config{}, region).(*tagsClient)
		assert.Equal(t, (&url.URL{Scheme: "https", Host: wantHost}).String(), c.endpoint, region)
	}

	c := newTagsClientFromConfig(aws.Config{BaseEndpoint: aws.String("http://localhost:4566")}, "us-west-2").(*tagsClient)
	assert.Equal(t, "http://localhost:4566", c.endpoint)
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
