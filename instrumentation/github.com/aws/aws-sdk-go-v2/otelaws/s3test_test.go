// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelaws_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithyauth "github.com/aws/smithy-go/auth"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"go.opentelemetry.io/contrib/instrumentation/github.com/aws/aws-sdk-go-v2/otelaws"
)

type s3AuthResolver struct{}

func (*s3AuthResolver) ResolveAuthSchemes(context.Context, *s3.AuthResolverParameters) ([]*smithyauth.Option, error) {
	return []*smithyauth.Option{
		{SchemeID: smithyauth.SchemeIDAnonymous},
	}, nil
}

func TestAppendMiddlewaresS3(t *testing.T) {
	cases := map[string]struct {
		handler            func(w http.ResponseWriter)
		wantSpanStatus     codes.Code
		wantErrorType      bool
		wantErrIs          error
		expectedStatusCode int
	}{
		"304 Not Modified conditional response": {
			handler: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusNotModified)
			},
			wantSpanStatus:     codes.Unset,
			wantErrorType:      false,
			expectedStatusCode: http.StatusNotModified,
		},
		"301 PermanentRedirect response": {
			handler: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusMovedPermanently)
				_, _ = w.Write([]byte(`<Error><Code>PermanentRedirect</Code><Message>The bucket must be addressed using the specified endpoint.</Message></Error>`))
			},
			wantSpanStatus:     codes.Error,
			wantErrorType:      true,
			expectedStatusCode: http.StatusMovedPermanently,
		},
		"307 truncated response body": {
			handler: func(w http.ResponseWriter) {
				w.Header().Set("Content-Length", "1000")
				w.WriteHeader(http.StatusTemporaryRedirect)
				_, _ = w.Write([]byte("<Error>"))
			},
			wantSpanStatus:     codes.Error,
			wantErrorType:      true,
			wantErrIs:          io.ErrUnexpectedEOF,
			expectedStatusCode: http.StatusTemporaryRedirect,
		},
		"404 NotFound response": {
			handler: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`))
			},
			wantSpanStatus:     codes.Error,
			wantErrorType:      true,
			expectedStatusCode: http.StatusNotFound,
		},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				c.handler(w)
			}))
			defer srv.Close()

			sr := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

			svc := s3.New(s3.Options{
				Region:             "us-east-1",
				BaseEndpoint:       &srv.URL,
				UsePathStyle:       true,
				AuthSchemeResolver: &s3AuthResolver{},
				AuthSchemes: []smithyhttp.AuthScheme{
					smithyhttp.NewAnonymousScheme(),
				},
				Retryer: aws.NopRetryer{},
			})

			_, err := svc.GetObject(t.Context(), &s3.GetObjectInput{
				Bucket:          aws.String("bucket"),
				Key:             aws.String("key"),
				IfModifiedSince: aws.Time(time.Unix(0, 0)),
			}, func(options *s3.Options) {
				otelaws.AppendMiddlewares(
					&options.APIOptions, otelaws.WithTracerProvider(provider),
				)
			})
			require.Error(t, err)
			if c.wantErrIs != nil {
				require.ErrorIs(t, err, c.wantErrIs)
			}

			spans := sr.Ended()
			require.Len(t, spans, 1)
			span := spans[0]

			assert.Equal(t, "S3.GetObject", span.Name())
			assert.Equal(t, trace.SpanKindClient, span.SpanKind())
			assert.Equal(t, c.wantSpanStatus, span.Status().Code)

			attrs := span.Attributes()
			assert.Contains(t, attrs, attribute.Int("http.response.status_code", c.expectedStatusCode))

			var hasErrorType bool
			for _, attr := range attrs {
				if attr.Key == attribute.Key("error.type") {
					hasErrorType = true
					assert.NotEmpty(t, attr.Value.AsString())
				}
			}
			assert.Equal(t, c.wantErrorType, hasErrorType)
		})
	}
}
