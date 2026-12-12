// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ec2

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// plainRetryer is a retryer without attempt tokens.
type plainRetryer struct{ aws.Retryer }

func TestAsRetryerV2WithoutAttemptTokens(t *testing.T) {
	r := asRetryerV2(plainRetryer{retry.NewStandard()})
	release, err := r.GetAttemptToken(t.Context())
	require.NoError(t, err)
	assert.NoError(t, release(errors.New("failed")))
	assert.NoError(t, release(nil))
}

// endpointSource is a config source that answers the endpoint questions of
// the tags client.
type endpointSource struct {
	fipsFound, dualFound, serviceFound bool
	fipsErr, dualErr, serviceErr       error
}

func (s endpointSource) GetUseFIPSEndpoint(context.Context) (aws.FIPSEndpointState, bool, error) {
	return aws.FIPSEndpointStateEnabled, s.fipsFound, s.fipsErr
}

func (s endpointSource) GetUseDualStackEndpoint(context.Context) (aws.DualStackEndpointState, bool, error) {
	return aws.DualStackEndpointStateEnabled, s.dualFound, s.dualErr
}

func (s endpointSource) GetServiceBaseEndpoint(context.Context, string) (string, bool, error) {
	return "", s.serviceFound, s.serviceErr
}

func TestTagsClientEndpointSourceErrors(t *testing.T) {
	tests := []struct {
		name    string
		sources []any
		wantErr string
	}{
		{
			name:    "FIPS setting",
			sources: []any{endpointSource{fipsErr: errors.New("bad fips")}},
			wantErr: "resolve the FIPS endpoint setting: bad fips",
		},
		{
			name:    "dual-stack setting",
			sources: []any{endpointSource{dualErr: errors.New("bad dual")}},
			wantErr: "resolve the dual-stack endpoint setting: bad dual",
		},
		{
			name:    "service endpoint",
			sources: []any{endpointSource{serviceErr: errors.New("bad endpoint")}},
			wantErr: "resolve the endpoint of the EC2 service: bad endpoint",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTagsClientFromConfig(aws.Config{
				Credentials:   credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", ""),
				ConfigSources: tt.sources,
			}, "us-west-2")
			_, err := c.DescribeTags(t.Context(), "i-1", "")
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}

	t.Run("sources that answer nothing are skipped", func(t *testing.T) {
		c := newTagsClientFromConfig(aws.Config{
			Credentials:   credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", ""),
			ConfigSources: []any{"not a provider", endpointSource{}},
		}, "us-west-2").(*tagsClient)
		assert.NoError(t, c.endpointErr)
		assert.Equal(t, "https://ec2.us-west-2.amazonaws.com", c.endpoint)
	})
}

func TestSleepContext(t *testing.T) {
	assert.NoError(t, sleepContext(t.Context(), time.Millisecond))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, sleepContext(ctx, time.Hour), context.Canceled)
}

// tokenErrRetryer fails the steps of the retry lifecycle that are set.
type tokenErrRetryer struct {
	aws.RetryerV2

	attemptTokenErr error
	releaseErr      error
	delayErr        error
}

func (r tokenErrRetryer) GetAttemptToken(context.Context) (func(error) error, error) {
	if r.attemptTokenErr != nil {
		return nil, r.attemptTokenErr
	}
	return func(error) error { return r.releaseErr }, nil
}

func (r tokenErrRetryer) RetryDelay(attempt int, err error) (time.Duration, error) {
	if r.delayErr != nil {
		return 0, r.delayErr
	}
	return r.RetryerV2.RetryDelay(attempt, err)
}

func TestTagsClientRetryLifecycleErrors(t *testing.T) {
	serve := func(t *testing.T, status int) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			if status == http.StatusOK {
				_, _ = io.WriteString(w, tagsPageTwo)
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	with := func(r tokenErrRetryer) func(*aws.Config) {
		r.RetryerV2 = retry.NewStandard(func(o *retry.StandardOptions) { o.MaxAttempts = 3 })
		return func(cfg *aws.Config) { cfg.Retryer = func() aws.Retryer { return r } }
	}

	t.Run("no attempt token", func(t *testing.T) {
		_, err := newTestTagsClient(t, serve(t, http.StatusOK), with(tokenErrRetryer{attemptTokenErr: errors.New("no quota")})).
			DescribeTags(t.Context(), "i-1", "")
		assert.ErrorContains(t, err, "failed to get retry send token: no quota")
	})

	t.Run("attempt token release fails after an error", func(t *testing.T) {
		_, err := newTestTagsClient(t, serve(t, http.StatusInternalServerError), with(tokenErrRetryer{releaseErr: errors.New("quota")})).
			DescribeTags(t.Context(), "i-1", "")
		assert.ErrorContains(t, err, "failed to release initial token after request error")
	})

	t.Run("retry delay fails", func(t *testing.T) {
		_, err := newTestTagsClient(t, serve(t, http.StatusInternalServerError), with(tokenErrRetryer{delayErr: errors.New("no delay")})).
			DescribeTags(t.Context(), "i-1", "")
		assert.ErrorContains(t, err, "no delay")
		var apiErr smithy.APIError
		assert.ErrorAs(t, err, &apiErr)
	})
}

func TestTagsClientSendErrors(t *testing.T) {
	creds := credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", "")

	t.Run("invalid endpoint URL", func(t *testing.T) {
		c := newTagsClientFromConfig(aws.Config{
			Credentials:  creds,
			BaseEndpoint: aws.String("://bad"),
		}, "us-west-2")
		_, err := c.DescribeTags(t.Context(), "i-1", "")
		assert.Error(t, err)
	})

	t.Run("canceled while sending", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c := newTagsClientFromConfig(aws.Config{
			Credentials:  creds,
			BaseEndpoint: aws.String("https://ec2.test"),
			HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				cancel()
				return nil, errors.New("connection reset")
			})},
		}, "us-west-2")
		_, err := c.DescribeTags(ctx, "i-1", "")
		var canceled *smithy.CanceledError
		assert.ErrorAs(t, err, &canceled)
	})
}

func TestAPIErrorFault(t *testing.T) {
	assert.Equal(t, smithy.FaultServer, (&apiError{status: http.StatusServiceUnavailable}).ErrorFault())
	assert.Equal(t, smithy.FaultClient, (&apiError{status: http.StatusBadRequest}).ErrorFault())
	assert.True(t, strings.HasPrefix((&apiError{status: 500, code: "X"}).Error(), "DescribeTags"))
}
