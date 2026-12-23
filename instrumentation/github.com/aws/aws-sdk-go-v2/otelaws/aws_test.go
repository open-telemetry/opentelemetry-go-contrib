// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelaws

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsSignerV4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

type mockPropagator struct {
	injectKey   string
	injectValue string
}

func (p mockPropagator) Inject(_ context.Context, carrier propagation.TextMapCarrier) {
	carrier.Set(p.injectKey, p.injectValue)
}

func (mockPropagator) Extract(context.Context, propagation.TextMapCarrier) context.Context {
	return context.TODO()
}

func (mockPropagator) Fields() []string {
	return []string{}
}

func Test_otelMiddlewares_finalizeMiddlewareAfter(t *testing.T) {
	stack := middleware.Stack{
		Finalize: middleware.NewFinalizeStep(),
	}

	propagator := mockPropagator{
		injectKey:   "mock-key",
		injectValue: "mock-value",
	}

	m := otelMiddlewares{
		propagator: propagator,
	}

	err := m.finalizeMiddlewareAfter(&stack)
	require.NoError(t, err)

	input := &smithyhttp.Request{
		Request: &http.Request{
			Header: http.Header{},
		},
	}

	next := middleware.HandlerFunc(func(context.Context, any) (output any, metadata middleware.Metadata, err error) {
		return nil, middleware.Metadata{}, nil
	})

	_, _, err = stack.Finalize.HandleMiddleware(t.Context(), input, next)
	require.NoError(t, err)

	// Assert header has been updated with injected values
	key := http.CanonicalHeaderKey(propagator.injectKey)
	value := propagator.injectValue

	assert.Contains(t, input.Header, key)
	assert.Contains(t, input.Header[key], value)
}

func Test_otelMiddlewares_finalizeMiddlewareAfter_Noop(t *testing.T) {
	stack := middleware.Stack{
		Finalize: middleware.NewFinalizeStep(),
	}

	propagator := mockPropagator{
		injectKey:   "mock-key",
		injectValue: "mock-value",
	}

	m := otelMiddlewares{
		propagator: propagator,
	}

	err := m.finalizeMiddlewareAfter(&stack)
	require.NoError(t, err)

	// Non request input should trigger noop
	input := &struct{}{}

	next := middleware.HandlerFunc(func(context.Context, any) (output any, metadata middleware.Metadata, err error) {
		return nil, middleware.Metadata{}, nil
	})

	_, _, err = stack.Finalize.HandleMiddleware(t.Context(), input, next)
	assert.NoError(t, err)
}

type mockCredentialsProvider struct{}

func (mockCredentialsProvider) Retrieve(context.Context) (aws.Credentials, error) {
	return aws.Credentials{}, nil
}

type mockHTTPPresigner struct{}

func (mockHTTPPresigner) PresignHTTP(
	context.Context, aws.Credentials, *http.Request,
	string, string, string, time.Time,
	...func(*awsSignerV4.SignerOptions),
) (
	url string, signedHeader http.Header, err error,
) {
	return "mock-url", nil, nil
}

func Test_otelMiddlewares_presignedRequests(t *testing.T) {
	stack := middleware.Stack{
		Finalize: middleware.NewFinalizeStep(),
	}

	presignedHTTPMiddleware := awsSignerV4.NewPresignHTTPRequestMiddleware(awsSignerV4.PresignHTTPRequestMiddlewareOptions{
		CredentialsProvider: mockCredentialsProvider{},
		Presigner:           mockHTTPPresigner{},
		LogSigning:          false,
	})

	err := stack.Finalize.Add(presignedHTTPMiddleware, middleware.After)
	require.NoError(t, err)

	propagator := mockPropagator{
		injectKey:   "mock-key",
		injectValue: "mock-value",
	}

	m := otelMiddlewares{
		propagator: propagator,
	}

	err = m.finalizeMiddlewareAfter(&stack)
	require.NoError(t, err)

	input := &smithyhttp.Request{
		Request: &http.Request{
			Header: http.Header{},
		},
	}

	next := middleware.HandlerFunc(func(context.Context, any) (output any, metadata middleware.Metadata, err error) {
		return nil, middleware.Metadata{}, nil
	})

	ctx := awsSignerV4.SetPayloadHash(t.Context(), "mock-hash")
	url, _, err := stack.Finalize.HandleMiddleware(ctx, input, next)

	// verify we actually went through the presign flow
	require.NoError(t, err)
	presignedReq, ok := url.(*awsSignerV4.PresignedHTTPRequest)
	require.True(t, ok)
	require.Equal(t, "mock-url", presignedReq.URL)

	// Assert header has NOT been updated with injected values, as the presign middleware should short circuit
	key := http.CanonicalHeaderKey(propagator.injectKey)
	value := propagator.injectValue

	assert.NotContains(t, input.Header, key)
	assert.NotContains(t, input.Header[key], value)
}

func Test_Span_name(t *testing.T) {
	serviceID1 := ""
	serviceID2 := "ServiceID"
	operation1 := ""
	operation2 := "Operation"

	assert.Empty(t, spanName(serviceID1, operation1))
	assert.Equal(t, spanName(serviceID1, operation2), "."+operation2)
	assert.Equal(t, spanName(serviceID2, operation1), serviceID2)
	assert.Equal(t, spanName(serviceID2, operation2), serviceID2+"."+operation2)
}

func Test_otelMiddlewares_initializeMiddlewareAfter_spanStatus(t *testing.T) {
	responseErr := func(status int, inner error) error {
		return &awshttp.ResponseError{
			ResponseError: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{
					Response: &http.Response{StatusCode: status},
				},
				Err: inner,
			},
		}
	}

	for _, tt := range []struct {
		name          string
		err           error
		wantStatus    codes.Code
		wantErrorType bool
	}{
		{
			name:          "3xx expected service outcome is not recorded as an error",
			err:           responseErr(http.StatusNotModified, &smithy.GenericAPIError{Code: "NotModified"}),
			wantStatus:    codes.Unset,
			wantErrorType: false,
		},
		{
			name:          "301 API error is recorded as an error",
			err:           responseErr(http.StatusMovedPermanently, &smithy.GenericAPIError{Code: "PermanentRedirect"}),
			wantStatus:    codes.Error,
			wantErrorType: true,
		},
		{
			name:          "3xx deserialization error is recorded as an error",
			err:           responseErr(http.StatusTemporaryRedirect, &smithy.DeserializationError{Err: io.ErrUnexpectedEOF}),
			wantStatus:    codes.Error,
			wantErrorType: true,
		},
		{
			name:          "3xx XML decode error is recorded as an error",
			err:           responseErr(http.StatusTemporaryRedirect, errors.New("error while deserializing xml error response")),
			wantStatus:    codes.Error,
			wantErrorType: true,
		},
		{
			name:          "3xx serialization error is recorded as an error",
			err:           responseErr(http.StatusTemporaryRedirect, &smithy.SerializationError{Err: errors.New("marshal failed")}),
			wantStatus:    codes.Error,
			wantErrorType: true,
		},
		{
			name:          "3xx without API error is recorded as an error",
			err:           responseErr(http.StatusTemporaryRedirect, nil),
			wantStatus:    codes.Error,
			wantErrorType: true,
		},
		{
			name:          "2xx deserialization error is recorded as an error",
			err:           responseErr(http.StatusOK, &smithy.DeserializationError{Err: io.ErrUnexpectedEOF}),
			wantStatus:    codes.Error,
			wantErrorType: true,
		},
		{
			name:          "4xx response is recorded as an error",
			err:           responseErr(http.StatusNotFound, &smithy.GenericAPIError{Code: "NotFound"}),
			wantStatus:    codes.Error,
			wantErrorType: true,
		},
		{
			name:          "5xx response is recorded as an error",
			err:           responseErr(http.StatusInternalServerError, &smithy.GenericAPIError{Code: "InternalError"}),
			wantStatus:    codes.Error,
			wantErrorType: true,
		},
		{
			name:          "non-HTTP error is recorded as an error",
			err:           errors.New("connection refused"),
			wantStatus:    codes.Error,
			wantErrorType: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

			m := otelMiddlewares{
				tracer: provider.Tracer(ScopeName),
			}

			stack := middleware.Stack{
				Initialize: middleware.NewInitializeStep(),
			}
			require.NoError(t, m.initializeMiddlewareAfter(&stack))

			ctx := context.WithValue(t.Context(), spanTimestampKey{}, time.Now())
			next := middleware.HandlerFunc(func(context.Context, any) (any, middleware.Metadata, error) {
				return nil, middleware.Metadata{}, tt.err
			})

			_, _, err := stack.Initialize.HandleMiddleware(ctx, nil, next)
			require.Error(t, err)

			spans := sr.Ended()
			require.Len(t, spans, 1)
			assert.Equal(t, tt.wantStatus, spans[0].Status().Code)

			var hasErrorType bool
			for _, attr := range spans[0].Attributes() {
				if attr.Key == semconv.ErrorTypeKey {
					hasErrorType = true
					assert.NotEmpty(t, attr.Value.AsString())
				}
			}
			assert.Equal(t, tt.wantErrorType, hasErrorType)
		})
	}
}
