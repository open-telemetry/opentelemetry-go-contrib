// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/exporters/stdout/stdoutmetric"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/exemplar"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/trace"
	v1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"go.opentelemetry.io/contrib/otelconf/internal/testtls"
)

func TestMeterProvider(t *testing.T) {
	tests := []struct {
		name         string
		cfg          configOptions
		wantProvider metric.MeterProvider
		wantErr      error
	}{
		{
			name:         "no-meter-provider-configured",
			wantProvider: noop.NewMeterProvider(),
		},
		{
			name: "error-in-config",
			cfg: configOptions{
				opentelemetryConfig: OpenTelemetryConfiguration{
					MeterProvider: &MeterProvider{
						Readers: []MetricReader{
							{
								Periodic: &PeriodicMetricReader{},
								Pull:     &PullMetricReader{},
							},
						},
					},
				},
			},
			wantProvider: noop.NewMeterProvider(),
			wantErr:      newErrInvalid("must not specify multiple metric reader type"),
		},
		{
			name: "multiple-errors-in-config",
			cfg: configOptions{
				opentelemetryConfig: OpenTelemetryConfiguration{
					MeterProvider: &MeterProvider{
						Readers: []MetricReader{
							{
								Periodic: &PeriodicMetricReader{},
								Pull:     &PullMetricReader{},
							},
							{
								Periodic: &PeriodicMetricReader{
									Exporter: PushMetricExporter{
										Console:  &ConsoleMetricExporter{},
										OTLPGrpc: &OTLPGrpcMetricExporter{},
									},
								},
							},
						},
					},
				},
			},
			wantProvider: noop.NewMeterProvider(),
			wantErr:      newErrInvalid("must not specify multiple metric reader type"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mp, shutdown, err := meterProvider(tt.cfg, resource.Default())
			require.Equal(t, tt.wantProvider, mp)
			assert.ErrorIs(t, err, tt.wantErr)
			require.NoError(t, shutdown(t.Context()))
		})
	}
}

func TestMeterProviderOptions(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls++
	}))
	defer srv.Close()

	cfg := OpenTelemetryConfiguration{
		MeterProvider: &MeterProvider{
			Readers: []MetricReader{{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint: new(srv.URL),
						},
					},
				},
			}},
		},
	}

	var buf bytes.Buffer
	stdoutmetricExporter, err := stdoutmetric.New(stdoutmetric.WithWriter(&buf))
	require.NoError(t, err)

	res := resource.NewSchemaless(attribute.String("foo", "bar"))
	sdk, err := NewSDK(
		WithOpenTelemetryConfiguration(cfg),
		WithMeterProviderOptions(sdkmetric.WithReader(sdkmetric.NewPeriodicReader(stdoutmetricExporter))),
		WithMeterProviderOptions(sdkmetric.WithResource(res)),
	)
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, sdk.Shutdown(t.Context()))
		// The exporter, which we passed in as an extra option to NewSDK,
		// should be wired up to the provider in addition to the
		// configuration-based OTLP exporter.
		assert.NotZero(t, buf)
		assert.Equal(t, 1, calls) // flushed on shutdown

		// Options provided by WithMeterProviderOptions may be overridden
		// by configuration, e.g. the resource is always defined via
		// configuration.
		assert.NotContains(t, buf.String(), "foo")
	}()

	counter, _ := sdk.MeterProvider().Meter("test").Int64Counter("counter")
	counter.Add(t.Context(), 1)
}

func TestReader(t *testing.T) {
	material := testtls.Write(t)
	consoleExporter, err := stdoutmetric.New(
		stdoutmetric.WithPrettyPrint(),
	)
	require.NoError(t, err)
	ctx := t.Context()
	otlpGRPCExporter, err := otlpmetricgrpc.New(ctx)
	require.NoError(t, err)
	otlpHTTPExporter, err := otlpmetrichttp.New(ctx)
	require.NoError(t, err)
	promExporter, err := otelprom.New()
	require.NoError(t, err)
	testCases := []struct {
		name       string
		reader     MetricReader
		args       any
		wantErrT   error
		wantReader sdkmetric.Reader
	}{
		{
			name:     "no reader",
			wantErrT: newErrInvalid("no valid metric reader"),
		},
		{
			name: "pull/no-exporter",
			reader: MetricReader{
				Pull: &PullMetricReader{},
			},
			wantErrT: newErrInvalid("no valid metric exporter"),
		},
		{
			name: "pull/prometheus-no-host",
			reader: MetricReader{
				Pull: &PullMetricReader{
					Exporter: PullMetricExporter{
						PrometheusDevelopment: &ExperimentalPrometheusMetricExporter{},
					},
				},
			},
			wantErrT: newErrInvalid("host must be specified"),
		},
		{
			name: "pull/prometheus-no-port",
			reader: MetricReader{
				Pull: &PullMetricReader{
					Exporter: PullMetricExporter{
						PrometheusDevelopment: &ExperimentalPrometheusMetricExporter{
							Host: new("localhost"),
						},
					},
				},
			},
			wantErrT: newErrInvalid("port must be specified"),
		},
		{
			name: "pull/prometheus",
			reader: MetricReader{
				Pull: &PullMetricReader{
					Exporter: PullMetricExporter{
						PrometheusDevelopment: &ExperimentalPrometheusMetricExporter{
							Host:                new("localhost"),
							Port:                new(0),
							WithoutScopeInfo:    new(true),
							TranslationStrategy: new(ExperimentalPrometheusTranslationStrategyUnderscoreEscapingWithoutSuffixes),
							WithResourceConstantLabels: &IncludeExclude{
								Included: []string{"include"},
								Excluded: []string{"exclude"},
							},
						},
					},
				},
			},
			wantReader: readerWithServer{promExporter, nil},
		},
		{
			name: "pull/prometheus/invalid strategy",
			reader: MetricReader{
				Pull: &PullMetricReader{
					Exporter: PullMetricExporter{
						PrometheusDevelopment: &ExperimentalPrometheusMetricExporter{
							Host:                new("localhost"),
							Port:                new(0),
							WithoutScopeInfo:    new(true),
							TranslationStrategy: new(ExperimentalPrometheusTranslationStrategy("invalid-strategy")),
							WithResourceConstantLabels: &IncludeExclude{
								Included: []string{"include"},
								Excluded: []string{"exclude"},
							},
						},
					},
				},
			},
			wantErrT: newErrInvalid("translation strategy invalid"),
		},
		{
			name: "periodic/otlp-grpc-exporter",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("http://localhost:4318"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpGRPCExporter),
		},
		{
			name: "periodic/otlp-grpc-exporter-with-path",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("http://localhost:4318/path/123"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpGRPCExporter),
		},
		{
			name: "periodic/otlp-grpc-good-ca-certificate",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("https://localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Tls: &GrpcTls{
								CaFile: new(material.CACertPath),
							},
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpGRPCExporter),
		},
		{
			name: "periodic/otlp-grpc-bad-ca-certificate",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("https://localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Tls: &GrpcTls{
								CaFile: new(material.BadCertPath),
							},
						},
					},
				},
			},
			wantErrT: newErrInvalid("tls configuration"),
		},
		{
			name: "periodic/otlp-grpc-bad-client-certificate",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Tls: &GrpcTls{
								KeyFile:  new(material.BadCertPath),
								CertFile: new(material.BadCertPath),
							},
						},
					},
				},
			},
			wantErrT: newErrInvalid("tls configuration"),
		},
		{
			name: "periodic/otlp-grpc-bad-headerslist",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							HeadersList: new("==="),
						},
					},
				},
			},
			wantErrT: newErrInvalid("invalid headers_list"),
		},
		{
			name: "periodic/otlp-grpc-exporter-no-endpoint",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpGRPCExporter),
		},
		{
			name: "periodic/otlp-grpc-exporter-socket-endpoint",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("unix:collector.sock"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpGRPCExporter),
		},
		{
			name: "periodic/otlp-grpc-exporter-no-scheme",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("localhost:4318"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpGRPCExporter),
		},
		{
			name: "periodic/otlp-grpc-exporter-ipv4-endpoint",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("127.0.0.1:4318"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpGRPCExporter),
		},
		{
			name: "periodic/otlp-grpc-invalid-endpoint",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new(" "),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantErrT: newErrInvalid("endpoint parsing failed"),
		},
		{
			name: "periodic/otlp-grpc-none-compression",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("localhost:4318"),
							Compression: new("none"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpGRPCExporter),
		},
		{
			name: "periodic/otlp-grpc-delta-temporality",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("localhost:4318"),
							Compression: new("none"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
							TemporalityPreference: new(ExporterTemporalityPreferenceDelta),
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpGRPCExporter),
		},
		{
			name: "periodic/otlp-grpc-cumulative-temporality",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("localhost:4318"),
							Compression: new("none"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
							TemporalityPreference: new(ExporterTemporalityPreferenceCumulative),
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpGRPCExporter),
		},
		{
			name: "periodic/otlp-grpc-lowmemory-temporality",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("localhost:4318"),
							Compression: new("none"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
							TemporalityPreference: new(ExporterTemporalityPreferenceLowMemory),
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpGRPCExporter),
		},
		{
			name: "periodic/otlp-grpc-invalid-temporality",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("localhost:4318"),
							Compression: new("none"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
							TemporalityPreference: (*ExporterTemporalityPreference)(new("invalid")),
						},
					},
				},
			},
			wantErrT: newErrInvalid("unsupported temporality preference \"invalid\""),
		},
		{
			name: "periodic/otlp-grpc-invalid-compression",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPGrpc: &OTLPGrpcMetricExporter{
							Endpoint:    new("localhost:4318"),
							Compression: new("invalid"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantErrT: newErrInvalid("unsupported compression \"invalid\""),
		},
		{
			name: "periodic/otlp-http-exporter",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint:    new("http://localhost:4318"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpHTTPExporter),
		},
		{
			name: "periodic/otlp-http-good-ca-certificate",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint:    new("https://localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Tls: &HttpTls{
								CaFile: new(material.CACertPath),
							},
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpHTTPExporter),
		},
		{
			name: "periodic/otlp-http-bad-ca-certificate",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint:    new("https://localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Tls: &HttpTls{
								CaFile: new(material.BadCertPath),
							},
						},
					},
				},
			},
			wantErrT: newErrInvalid("tls configuration"),
		},
		{
			name: "periodic/otlp-http-bad-client-certificate",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint:    new("localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Tls: &HttpTls{
								KeyFile:  new(material.BadCertPath),
								CertFile: new(material.BadCertPath),
							},
						},
					},
				},
			},
			wantErrT: newErrInvalid("tls configuration"),
		},
		{
			name: "periodic/otlp-http-bad-headerslist",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint:    new("localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							HeadersList: new("==="),
						},
					},
				},
			},
			wantErrT: newErrInvalid("invalid headers_list"),
		},
		{
			name: "periodic/otlp-http-exporter-with-path",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint:    new("http://localhost:4318/path/123"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpHTTPExporter),
		},
		{
			name: "periodic/otlp-http-exporter-no-endpoint",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpHTTPExporter),
		},
		{
			name: "periodic/otlp-http-exporter-no-scheme",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint:    new("localhost:4318"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpHTTPExporter),
		},
		{
			name: "periodic/otlp-http-invalid-endpoint",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint:    new(" "),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantErrT: newErrInvalid("endpoint parsing failed"),
		},
		{
			name: "periodic/otlp-http-none-compression",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint:    new("localhost:4318"),
							Compression: new("none"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpHTTPExporter),
		},
		{
			name: "periodic/otlp-http-cumulative-temporality",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint:    new("localhost:4318"),
							Compression: new("none"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
							TemporalityPreference: new(ExporterTemporalityPreferenceCumulative),
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpHTTPExporter),
		},
		{
			name: "periodic/otlp-http-lowmemory-temporality",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint:    new("localhost:4318"),
							Compression: new("none"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
							TemporalityPreference: new(ExporterTemporalityPreferenceLowMemory),
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpHTTPExporter),
		},
		{
			name: "periodic/otlp-http-delta-temporality",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint:    new("localhost:4318"),
							Compression: new("none"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
							TemporalityPreference: new(ExporterTemporalityPreferenceDelta),
						},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(otlpHTTPExporter),
		},
		{
			name: "periodic/otlp-http-invalid-temporality",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint:    new("localhost:4318"),
							Compression: new("none"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
							TemporalityPreference: (*ExporterTemporalityPreference)(new("invalid")),
						},
					},
				},
			},
			wantErrT: newErrInvalid("unsupported temporality preference \"invalid\""),
		},
		{
			name: "periodic/otlp-http-invalid-compression",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint:    new("localhost:4318"),
							Compression: new("invalid"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantErrT: newErrInvalid("unsupported compression \"invalid\""),
		},
		{
			name: "periodic/otlp-http-invalid-encoding",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPHttp: &OTLPHttpMetricExporter{
							Endpoint: new("http://localhost:4318"),
							Encoding: new(OTLPHttpEncoding("json")),
						},
					},
				},
			},
			wantErrT: newErrInvalid("unsupported encoding \"json\""),
		},
		{
			name: "periodic/no-exporter",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{},
				},
			},
			wantErrT: newErrInvalid("no valid metric exporter"),
		},
		{
			name: "periodic/console-exporter-with-cardinality-limits",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					CardinalityLimits: &CardinalityLimits{
						Counter:                 new(100),
						UpDownCounter:           new(200),
						Histogram:               new(300),
						ObservableCounter:       new(400),
						ObservableUpDownCounter: new(500),
						ObservableGauge:         new(600),
						Gauge:                   new(700),
					},
					Exporter: PushMetricExporter{
						Console: &ConsoleMetricExporter{},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(
				consoleExporter,
				sdkmetric.WithCardinalityLimitSelector(func(ik sdkmetric.InstrumentKind) (int, bool) {
					switch ik {
					case sdkmetric.InstrumentKindCounter:
						return 100, false
					case sdkmetric.InstrumentKindUpDownCounter:
						return 200, false
					case sdkmetric.InstrumentKindHistogram:
						return 300, false
					case sdkmetric.InstrumentKindObservableCounter:
						return 400, false
					case sdkmetric.InstrumentKindObservableUpDownCounter:
						return 500, false
					case sdkmetric.InstrumentKindObservableGauge:
						return 600, false
					case sdkmetric.InstrumentKindGauge:
						return 700, false
					}
					return 0, true
				}),
			),
		},
		{
			name: "periodic/console-exporter-with-default-cardinality-limit",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					CardinalityLimits: &CardinalityLimits{
						Default: new(50),
					},
					Exporter: PushMetricExporter{
						Console: &ConsoleMetricExporter{},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(
				consoleExporter,
				sdkmetric.WithCardinalityLimitSelector(func(sdkmetric.InstrumentKind) (int, bool) {
					return 50, false
				}),
			),
		},
		{
			name: "periodic/console-exporter",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						Console: &ConsoleMetricExporter{},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(consoleExporter),
		},
		{
			name: "periodic/console-exporter-with-extra-options",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Interval: new(30_000),
					Timeout:  new(5_000),
					Exporter: PushMetricExporter{
						Console: &ConsoleMetricExporter{},
					},
				},
			},
			wantReader: sdkmetric.NewPeriodicReader(
				consoleExporter,
				sdkmetric.WithInterval(30_000*time.Millisecond),
				sdkmetric.WithTimeout(5_000*time.Millisecond),
			),
		},
		{
			name: "periodic/otlp_file",
			reader: MetricReader{
				Periodic: &PeriodicMetricReader{
					Exporter: PushMetricExporter{
						OTLPFileDevelopment: &ExperimentalOTLPFileMetricExporter{},
					},
				},
			},
			wantErrT: newErrInvalid("otlp_file/development"),
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := metricReader(t.Context(), tt.reader)
			require.ErrorIs(t, err, tt.wantErrT)
			if tt.wantReader == nil {
				require.Nil(t, got)
			} else {
				require.Equal(t, reflect.TypeOf(tt.wantReader), reflect.TypeOf(got))
				var fieldName string
				switch reflect.TypeOf(tt.wantReader).String() {
				case "*metric.PeriodicReader":
					fieldName = "exporter"
				case "x.readerWithServer":
					fieldName = "Reader"
				default:
					fieldName = "e"
				}
				wantExporterType := reflect.Indirect(reflect.ValueOf(tt.wantReader)).FieldByName(fieldName).Elem().Type()
				gotExporterType := reflect.Indirect(reflect.ValueOf(got)).FieldByName(fieldName).Elem().Type()
				require.Equal(t, wantExporterType.String(), gotExporterType.String())
				require.NoError(t, got.Shutdown(t.Context()))
			}
		})
	}
}

func TestCardinalityLimitSelector(t *testing.T) {
	allKinds := []sdkmetric.InstrumentKind{
		sdkmetric.InstrumentKindCounter,
		sdkmetric.InstrumentKindUpDownCounter,
		sdkmetric.InstrumentKindHistogram,
		sdkmetric.InstrumentKindObservableCounter,
		sdkmetric.InstrumentKindObservableUpDownCounter,
		sdkmetric.InstrumentKindObservableGauge,
		sdkmetric.InstrumentKindGauge,
	}

	t.Run("per-kind limits", func(t *testing.T) {
		cl := &CardinalityLimits{
			Counter:                 new(100),
			UpDownCounter:           new(200),
			Histogram:               new(300),
			ObservableCounter:       new(400),
			ObservableUpDownCounter: new(500),
			ObservableGauge:         new(600),
			Gauge:                   new(700),
		}
		sel := cardinalityLimitSelector(cl)
		expected := map[sdkmetric.InstrumentKind]int{
			sdkmetric.InstrumentKindCounter:                 100,
			sdkmetric.InstrumentKindUpDownCounter:           200,
			sdkmetric.InstrumentKindHistogram:               300,
			sdkmetric.InstrumentKindObservableCounter:       400,
			sdkmetric.InstrumentKindObservableUpDownCounter: 500,
			sdkmetric.InstrumentKindObservableGauge:         600,
			sdkmetric.InstrumentKindGauge:                   700,
		}
		for _, ik := range allKinds {
			limit, fallback := sel(ik)
			assert.Equal(t, expected[ik], limit)
			assert.False(t, fallback)
		}
	})

	t.Run("default limit used when kind not set", func(t *testing.T) {
		cl := &CardinalityLimits{
			Default: new(50),
		}
		sel := cardinalityLimitSelector(cl)
		for _, ik := range allKinds {
			limit, fallback := sel(ik)
			assert.Equal(t, 50, limit)
			assert.False(t, fallback)
		}
	})

	t.Run("per-kind overrides default", func(t *testing.T) {
		cl := &CardinalityLimits{
			Default: new(50),
			Counter: new(100),
		}
		sel := cardinalityLimitSelector(cl)
		limit, fallback := sel(sdkmetric.InstrumentKindCounter)
		assert.Equal(t, 100, limit)
		assert.False(t, fallback)

		limit, fallback = sel(sdkmetric.InstrumentKindGauge)
		assert.Equal(t, 50, limit)
		assert.False(t, fallback)
	})

	t.Run("fallback to provider when no limit set", func(t *testing.T) {
		cl := &CardinalityLimits{}
		sel := cardinalityLimitSelector(cl)
		for _, ik := range allKinds {
			limit, fallback := sel(ik)
			assert.Equal(t, 0, limit)
			assert.True(t, fallback)
		}
	})
}

// TestMetricReaderCardinalityLimitsWired verifies that CardinalityLimits set on
// a PeriodicMetricReader are actually wired into the returned SDK reader.
// It records 3 distinct attribute sets with a per-kind limit of 1; the SDK
// must produce exactly 1 data point (only the overflow bucket) rather than
// 3, which would happen if the selector were never registered. With limit=1
// the overflow slot consumes the entire limit, so no normal data points fit.
func TestMetricReaderCardinalityLimitsWired(t *testing.T) {
	ctx := t.Context()

	reader, err := metricReader(ctx, MetricReader{
		Periodic: &PeriodicMetricReader{
			CardinalityLimits: &CardinalityLimits{
				Counter: new(1),
			},
			Exporter: PushMetricExporter{
				Console: &ConsoleMetricExporter{},
			},
		},
	})
	require.NoError(t, err)

	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { assert.NoError(t, mp.Shutdown(t.Context())) }()

	counter, err := mp.Meter("test").Int64Counter("cardinality.wiring.test")
	require.NoError(t, err)

	// Record 3 distinct attribute sets; with limit=1 the SDK must emit only
	// 1 data point: the overflow bucket (the limit counts the overflow slot
	// itself, so no "normal" data points fit alongside it).
	counter.Add(ctx, 1, metric.WithAttributes(attribute.Int("k", 1)))
	counter.Add(ctx, 1, metric.WithAttributes(attribute.Int("k", 2)))
	counter.Add(ctx, 1, metric.WithAttributes(attribute.Int("k", 3)))

	pr := reader.(*sdkmetric.PeriodicReader)
	var rm metricdata.ResourceMetrics
	require.NoError(t, pr.Collect(ctx, &rm))

	require.Len(t, rm.ScopeMetrics, 1)
	require.Len(t, rm.ScopeMetrics[0].Metrics, 1)
	dataPoints := rm.ScopeMetrics[0].Metrics[0].Data.(metricdata.Sum[int64]).DataPoints
	// limit=1: all measurements overflow into 1 overflow bucket (not 3 unconstrained).
	assert.Len(t, dataPoints, 1)
}

func TestView(t *testing.T) {
	testCases := []struct {
		name            string
		view            View
		args            any
		wantErr         string
		matchInstrument *sdkmetric.Instrument
		wantStream      sdkmetric.Stream
		wantResult      bool
	}{
		{
			name: "selector/invalid_type",
			view: View{
				Selector: ViewSelector{
					InstrumentType: (*InstrumentType)(new("invalid_type")),
				},
			},
			wantErr: "view_selector: instrument_type: invalid value",
		},
		{
			name: "selector/invalid_type",
			view: View{
				Selector: ViewSelector{},
			},
			wantErr: "view_selector: empty selector not supporter",
		},
		{
			name: "all selectors match",
			view: View{
				Selector: ViewSelector{
					InstrumentName: new("test_name"),
					InstrumentType: new(InstrumentTypeCounter),
					Unit:           new("test_unit"),
					MeterName:      new("test_meter_name"),
					MeterVersion:   new("test_meter_version"),
					MeterSchemaUrl: new("test_schema_url"),
				},
			},
			matchInstrument: &sdkmetric.Instrument{
				Name: "test_name",
				Unit: "test_unit",
				Kind: sdkmetric.InstrumentKindCounter,
				Scope: instrumentation.Scope{
					Name:      "test_meter_name",
					Version:   "test_meter_version",
					SchemaURL: "test_schema_url",
				},
			},
			wantStream: sdkmetric.Stream{Name: "test_name", Unit: "test_unit"},
			wantResult: true,
		},
		{
			name: "all selectors no match name",
			view: View{
				Selector: ViewSelector{
					InstrumentName: new("test_name"),
					InstrumentType: new(InstrumentTypeCounter),
					Unit:           new("test_unit"),
					MeterName:      new("test_meter_name"),
					MeterVersion:   new("test_meter_version"),
					MeterSchemaUrl: new("test_schema_url"),
				},
			},
			matchInstrument: &sdkmetric.Instrument{
				Name: "not_match",
				Unit: "test_unit",
				Kind: sdkmetric.InstrumentKindCounter,
				Scope: instrumentation.Scope{
					Name:      "test_meter_name",
					Version:   "test_meter_version",
					SchemaURL: "test_schema_url",
				},
			},
			wantStream: sdkmetric.Stream{},
			wantResult: false,
		},
		{
			name: "all selectors no match unit",
			view: View{
				Selector: ViewSelector{
					InstrumentName: new("test_name"),
					InstrumentType: new(InstrumentTypeCounter),
					Unit:           new("test_unit"),
					MeterName:      new("test_meter_name"),
					MeterVersion:   new("test_meter_version"),
					MeterSchemaUrl: new("test_schema_url"),
				},
			},
			matchInstrument: &sdkmetric.Instrument{
				Name: "test_name",
				Unit: "not_match",
				Kind: sdkmetric.InstrumentKindCounter,
				Scope: instrumentation.Scope{
					Name:      "test_meter_name",
					Version:   "test_meter_version",
					SchemaURL: "test_schema_url",
				},
			},
			wantStream: sdkmetric.Stream{},
			wantResult: false,
		},
		{
			name: "all selectors no match kind",
			view: View{
				Selector: ViewSelector{
					InstrumentName: new("test_name"),
					InstrumentType: (*InstrumentType)(new("histogram")),
					Unit:           new("test_unit"),
					MeterName:      new("test_meter_name"),
					MeterVersion:   new("test_meter_version"),
					MeterSchemaUrl: new("test_schema_url"),
				},
			},
			matchInstrument: &sdkmetric.Instrument{
				Name: "test_name",
				Unit: "test_unit",
				Kind: sdkmetric.InstrumentKindCounter,
				Scope: instrumentation.Scope{
					Name:      "test_meter_name",
					Version:   "test_meter_version",
					SchemaURL: "test_schema_url",
				},
			},
			wantStream: sdkmetric.Stream{},
			wantResult: false,
		},
		{
			name: "all selectors no match meter name",
			view: View{
				Selector: ViewSelector{
					InstrumentName: new("test_name"),
					InstrumentType: new(InstrumentTypeCounter),
					Unit:           new("test_unit"),
					MeterName:      new("test_meter_name"),
					MeterVersion:   new("test_meter_version"),
					MeterSchemaUrl: new("test_schema_url"),
				},
			},
			matchInstrument: &sdkmetric.Instrument{
				Name: "test_name",
				Unit: "test_unit",
				Kind: sdkmetric.InstrumentKindCounter,
				Scope: instrumentation.Scope{
					Name:      "not_match",
					Version:   "test_meter_version",
					SchemaURL: "test_schema_url",
				},
			},
			wantStream: sdkmetric.Stream{},
			wantResult: false,
		},
		{
			name: "all selectors no match meter version",
			view: View{
				Selector: ViewSelector{
					InstrumentName: new("test_name"),
					InstrumentType: new(InstrumentTypeCounter),
					Unit:           new("test_unit"),
					MeterName:      new("test_meter_name"),
					MeterVersion:   new("test_meter_version"),
					MeterSchemaUrl: new("test_schema_url"),
				},
			},
			matchInstrument: &sdkmetric.Instrument{
				Name: "test_name",
				Unit: "test_unit",
				Kind: sdkmetric.InstrumentKindCounter,
				Scope: instrumentation.Scope{
					Name:      "test_meter_name",
					Version:   "not_match",
					SchemaURL: "test_schema_url",
				},
			},
			wantStream: sdkmetric.Stream{},
			wantResult: false,
		},
		{
			name: "all selectors no match meter schema url",
			view: View{
				Selector: ViewSelector{
					InstrumentName: new("test_name"),
					InstrumentType: new(InstrumentTypeCounter),
					Unit:           new("test_unit"),
					MeterName:      new("test_meter_name"),
					MeterVersion:   new("test_meter_version"),
					MeterSchemaUrl: new("test_schema_url"),
				},
			},
			matchInstrument: &sdkmetric.Instrument{
				Name: "test_name",
				Unit: "test_unit",
				Kind: sdkmetric.InstrumentKindCounter,
				Scope: instrumentation.Scope{
					Name:      "test_meter_name",
					Version:   "test_meter_version",
					SchemaURL: "not_match",
				},
			},
			wantStream: sdkmetric.Stream{},
			wantResult: false,
		},
		{
			name: "with stream",
			view: View{
				Selector: ViewSelector{
					InstrumentName: new("test_name"),
					Unit:           new("test_unit"),
				},
				Stream: ViewStream{
					Name:          new("new_name"),
					Description:   new("new_description"),
					AttributeKeys: new(IncludeExclude{Included: []string{"foo", "bar"}}),
					Aggregation:   &Aggregation{Sum: make(SumAggregation)},
				},
			},
			matchInstrument: &sdkmetric.Instrument{
				Name:        "test_name",
				Description: "test_description",
				Unit:        "test_unit",
			},
			wantStream: sdkmetric.Stream{
				Name:        "new_name",
				Description: "new_description",
				Unit:        "test_unit",
				Aggregation: sdkmetric.AggregationSum{},
			},
			wantResult: true,
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := view(tt.view)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				require.Nil(t, got)
			} else {
				require.NoError(t, err)
				gotStream, gotResult := got(*tt.matchInstrument)
				// Remove filter, since it cannot be compared
				gotStream.AttributeFilter = nil
				require.Equal(t, tt.wantStream, gotStream)
				require.Equal(t, tt.wantResult, gotResult)
			}
		})
	}
}

func TestInstrumentType(t *testing.T) {
	testCases := []struct {
		name     string
		instType *InstrumentType
		wantErr  error
		wantKind sdkmetric.InstrumentKind
	}{
		{
			name:     "nil",
			wantKind: sdkmetric.InstrumentKind(0),
		},
		{
			name:     "counter",
			instType: new(InstrumentTypeCounter),
			wantKind: sdkmetric.InstrumentKindCounter,
		},
		{
			name:     "up_down_counter",
			instType: new(InstrumentTypeUpDownCounter),
			wantKind: sdkmetric.InstrumentKindUpDownCounter,
		},
		{
			name:     "histogram",
			instType: new(InstrumentTypeHistogram),
			wantKind: sdkmetric.InstrumentKindHistogram,
		},
		{
			name:     "observable_counter",
			instType: new(InstrumentTypeObservableCounter),
			wantKind: sdkmetric.InstrumentKindObservableCounter,
		},
		{
			name:     "observable_up_down_counter",
			instType: new(InstrumentTypeObservableUpDownCounter),
			wantKind: sdkmetric.InstrumentKindObservableUpDownCounter,
		},
		{
			name:     "observable_gauge",
			instType: new(InstrumentTypeObservableGauge),
			wantKind: sdkmetric.InstrumentKindObservableGauge,
		},
		{
			name:     "invalid",
			instType: (*InstrumentType)(new("invalid")),
			wantErr:  errors.New("instrument_type: invalid value"),
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := instrumentKind(tt.instType)
			if tt.wantErr != nil {
				require.Equal(t, tt.wantErr, err)
				require.Zero(t, got)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.wantKind, got)
			}
		})
	}
}

func TestAggregation(t *testing.T) {
	testCases := []struct {
		name            string
		aggregation     *Aggregation
		wantAggregation sdkmetric.Aggregation
	}{
		{
			name:            "nil",
			wantAggregation: nil,
		},
		{
			name:            "empty",
			aggregation:     &Aggregation{},
			wantAggregation: nil,
		},
		{
			name: "Base2ExponentialBucketHistogram empty",
			aggregation: &Aggregation{
				Base2ExponentialBucketHistogram: &Base2ExponentialBucketHistogramAggregation{},
			},
			wantAggregation: sdkmetric.AggregationBase2ExponentialHistogram{
				MaxSize:  0,
				MaxScale: 0,
				NoMinMax: true,
			},
		},
		{
			name: "Base2ExponentialBucketHistogram",
			aggregation: &Aggregation{
				Base2ExponentialBucketHistogram: &Base2ExponentialBucketHistogramAggregation{
					MaxSize:      new(2),
					MaxScale:     new(3),
					RecordMinMax: new(true),
				},
			},
			wantAggregation: sdkmetric.AggregationBase2ExponentialHistogram{
				MaxSize:  2,
				MaxScale: 3,
				NoMinMax: false,
			},
		},
		{
			name: "Default",
			aggregation: &Aggregation{
				Default: make(DefaultAggregation),
			},
			wantAggregation: nil,
		},
		{
			name: "Drop",
			aggregation: &Aggregation{
				Drop: make(DropAggregation),
			},
			wantAggregation: sdkmetric.AggregationDrop{},
		},
		{
			name: "ExplicitBucketHistogram empty",
			aggregation: &Aggregation{
				ExplicitBucketHistogram: &ExplicitBucketHistogramAggregation{},
			},
			wantAggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: nil,
				NoMinMax:   true,
			},
		},
		{
			name: "ExplicitBucketHistogram",
			aggregation: &Aggregation{
				ExplicitBucketHistogram: &ExplicitBucketHistogramAggregation{
					Boundaries:   []float64{1, 2, 3},
					RecordMinMax: new(true),
				},
			},
			wantAggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: []float64{1, 2, 3},
				NoMinMax:   false,
			},
		},
		{
			name: "LastValue",
			aggregation: &Aggregation{
				LastValue: make(LastValueAggregation),
			},
			wantAggregation: sdkmetric.AggregationLastValue{},
		},
		{
			name: "Sum",
			aggregation: &Aggregation{
				Sum: make(SumAggregation),
			},
			wantAggregation: sdkmetric.AggregationSum{},
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			got := aggregation(tt.aggregation)
			require.Equal(t, tt.wantAggregation, got)
		})
	}
}

func TestNewIncludeExcludeFilter(t *testing.T) {
	testCases := []struct {
		name          string
		attributeKeys *IncludeExclude
		wantPass      []string
		wantFail      []string
	}{
		{
			name:          "empty",
			attributeKeys: nil,
			wantPass:      []string{"foo", "bar"},
			wantFail:      nil,
		},
		{
			name: "filter-with-include",
			attributeKeys: new(IncludeExclude{
				Included: []string{"foo"},
			}),
			wantPass: []string{"foo"},
			wantFail: []string{"bar"},
		},
		{
			name: "filter-with-exclude",
			attributeKeys: new(IncludeExclude{
				Excluded: []string{"foo"},
			}),
			wantPass: []string{"bar"},
			wantFail: []string{"foo"},
		},
		{
			name: "filter-with-include-and-exclude",
			attributeKeys: new(IncludeExclude{
				Included: []string{"bar"},
				Excluded: []string{"foo"},
			}),
			wantPass: []string{"bar"},
			wantFail: []string{"foo"},
		},
		{
			name: "exclude-star-wildcard",
			attributeKeys: new(IncludeExclude{
				Excluded: []string{"secret.*", "process.*"},
			}),
			wantPass: []string{"service.name", "secret", "my.secret.token"},
			wantFail: []string{"secret.token", "secret.", "process.command_args"},
		},
		{
			name: "exclude-question-wildcard",
			attributeKeys: new(IncludeExclude{
				Excluded: []string{"process.?ommand_args"},
			}),
			wantPass: []string{"process.ommand_args", "process.xxommand_args", "service.name"},
			wantFail: []string{"process.command_args"},
		},
		{
			name: "include-wildcard",
			attributeKeys: new(IncludeExclude{
				Included: []string{"http.*.size", "service.name"},
			}),
			wantPass: []string{"http.request.size", "http.response.body.size", "http..size", "service.name"},
			wantFail: []string{"http.size", "http.request.sizes", "service.version"},
		},
		{
			name: "wildcards-are-case-sensitive",
			attributeKeys: new(IncludeExclude{
				Included: []string{"Foo.*"},
			}),
			wantPass: []string{"Foo.bar"},
			wantFail: []string{"foo.bar"},
		},
		{
			name: "wildcard-matches-whole-key",
			attributeKeys: new(IncludeExclude{
				Included: []string{"a*b*c"},
			}),
			wantPass: []string{"abc", "aXbYc", "abbbcbc", "a.b.c"},
			wantFail: []string{"ab", "abcd", "xabc", "bc"},
		},
		{
			name: "wildcard-matches-single-character-not-byte",
			attributeKeys: new(IncludeExclude{
				Included: []string{"k?y"},
			}),
			wantPass: []string{"key", "k\u00e9y"},
			wantFail: []string{"ky", "keey"},
		},
		{
			name: "star-only-matches-everything-including-empty-key",
			attributeKeys: new(IncludeExclude{
				Included: []string{"*"},
			}),
			wantPass: []string{"", "a", "service.name", "k\u00e9y"},
			wantFail: nil,
		},
		{
			name: "empty-key-does-not-match-literal-pattern",
			attributeKeys: new(IncludeExclude{
				Included: []string{"foo"},
			}),
			wantPass: []string{"foo"},
			wantFail: []string{""},
		},
		{
			name: "multiple-stars-backtrack",
			attributeKeys: new(IncludeExclude{
				Included: []string{"a*b*c"},
			}),
			wantPass: []string{"aXbYbZc", "abXbc"},
			wantFail: []string{"aXbYbZ", "aXbYbZcd"},
		},
		{
			name: "consecutive-stars",
			attributeKeys: new(IncludeExclude{
				Included: []string{"a**b"},
			}),
			wantPass: []string{"ab", "aXb", "aXXXb", "abab"},
			wantFail: []string{"a", "b", "aXbX"},
		},
		{
			name: "backtrack-over-multi-byte-characters",
			attributeKeys: new(IncludeExclude{
				Included: []string{"*\u00e9?z"},
			}),
			wantPass: []string{"\u00e9\u00e9\u00e9xz", "a\u00e9\u4e16z"},
			wantFail: []string{"\u00e9z", "a\u00e9\u4e16\u4e16z"},
		},
		{
			name: "exclude-wins-over-include-for-identical-entries",
			attributeKeys: new(IncludeExclude{
				Included: []string{"foo", "bar"},
				Excluded: []string{"foo"},
			}),
			wantPass: []string{"bar"},
			wantFail: []string{"foo", "baz"},
		},
		{
			name: "exclude-wins-over-include-for-overlapping-patterns",
			attributeKeys: new(IncludeExclude{
				Included: []string{"service.*"},
				Excluded: []string{"service.instance.*"},
			}),
			wantPass: []string{"service.name", "service.version"},
			wantFail: []string{"service.instance.id", "host.name"},
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			got := newIncludeExcludeFilter(tt.attributeKeys)
			for _, pass := range tt.wantPass {
				require.True(t, got(attribute.KeyValue{Key: attribute.Key(pass), Value: attribute.StringValue("")}))
			}
			for _, fail := range tt.wantFail {
				require.False(t, got(attribute.KeyValue{Key: attribute.Key(fail), Value: attribute.StringValue("")}))
			}
		})
	}
}

func BenchmarkNewIncludeExcludeFilter(b *testing.B) {
	keys := []attribute.KeyValue{
		attribute.String("service.name", ""),
		attribute.String("http.request.method", ""),
		attribute.String("process.command_args", ""),
		attribute.String("secret.token", ""),
		attribute.String("k\u00e9y.\u4e16\u754c", ""),
	}
	benchCases := []struct {
		name  string
		lists *IncludeExclude
	}{
		{
			name: "literal",
			lists: new(IncludeExclude{
				Included: []string{"service.name", "http.request.method", "process.command_args"},
				Excluded: []string{"secret.token"},
			}),
		},
		{
			name: "wildcard",
			lists: new(IncludeExclude{
				Included: []string{"http.*", "service.*", "process.?ommand_args"},
				Excluded: []string{"secret.*"},
			}),
		},
		{
			name: "mixed",
			lists: new(IncludeExclude{
				Included: []string{"service.name", "http.*", "process.?ommand_args"},
				Excluded: []string{"secret.token", "*.\u4e16\u754c"},
			}),
		},
	}
	for _, bc := range benchCases {
		b.Run(bc.name, func(b *testing.B) {
			filter := newIncludeExcludeFilter(bc.lists)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				for _, kv := range keys {
					_ = filter(kv)
				}
			}
		})
	}
}

func TestPrometheusReaderOpts(t *testing.T) {
	testCases := []struct {
		name        string
		cfg         ExperimentalPrometheusMetricExporter
		wantOptions int
	}{
		{
			name:        "no options",
			cfg:         ExperimentalPrometheusMetricExporter{},
			wantOptions: 0,
		},
		{
			name: "all set",
			cfg: ExperimentalPrometheusMetricExporter{
				WithoutScopeInfo:           new(true),
				TranslationStrategy:        new(ExperimentalPrometheusTranslationStrategyUnderscoreEscapingWithoutSuffixes),
				WithResourceConstantLabels: &IncludeExclude{Included: []string{"service.name"}},
			},
			wantOptions: 3,
		},
		{
			name: "all set false",
			cfg: ExperimentalPrometheusMetricExporter{
				WithoutScopeInfo:           new(false),
				TranslationStrategy:        new(ExperimentalPrometheusTranslationStrategyUnderscoreEscapingWithSuffixes),
				WithResourceConstantLabels: &IncludeExclude{Excluded: []string{"service.name"}},
			},
			wantOptions: 2,
		},
		{
			name: "empty resource constant labels",
			cfg: ExperimentalPrometheusMetricExporter{
				WithResourceConstantLabels: &IncludeExclude{},
			},
			wantOptions: 0,
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			opts, err := prometheusReaderOpts(&tt.cfg)
			require.NoError(t, err)
			require.Len(t, opts, tt.wantOptions)
		})
	}
}

func TestPrometheusResourceConstantLabels(t *testing.T) {
	tests := []struct {
		name      string
		rcl       *IncludeExclude
		wantLabel bool
	}{
		{name: "empty", rcl: &IncludeExclude{}},
		{name: "empty lists", rcl: &IncludeExclude{Included: []string{}, Excluded: []string{}}},
		{name: "included", rcl: &IncludeExclude{Included: []string{"service.name"}}, wantLabel: true},
		{name: "excluded wildcard", rcl: &IncludeExclude{Excluded: []string{"service.*"}}},
		{name: "included wildcard", rcl: &IncludeExclude{Included: []string{"service.*"}}, wantLabel: true},
		{name: "excluded wins over included", rcl: &IncludeExclude{Included: []string{"service.name"}, Excluded: []string{"service.*"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := ExperimentalPrometheusMetricExporter{
				Host:                       new("localhost"),
				Port:                       new(0),
				WithResourceConstantLabels: tt.rcl,
			}
			rs, err := prometheusReader(t.Context(), &cfg)
			require.NoError(t, err)

			mp := sdkmetric.NewMeterProvider(
				sdkmetric.WithReader(rs),
				sdkmetric.WithResource(resource.NewSchemaless(attribute.String("service.name", "svc"))),
			)
			t.Cleanup(func() {
				//nolint:usetesting // required to avoid getting a canceled context at cleanup.
				require.NoError(t, mp.Shutdown(context.Background()))
			})
			c, err := mp.Meter("test").Int64Counter("test_counter")
			require.NoError(t, err)
			c.Add(t.Context(), 1)

			addr := rs.(readerWithServer).server.Addr
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/metrics", http.NoBody)
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, resp.Body.Close()) })
			var body bytes.Buffer
			_, err = body.ReadFrom(resp.Body)
			require.NoError(t, err)

			var series []string
			for line := range strings.Lines(body.String()) {
				if strings.HasPrefix(line, "test_counter") {
					series = append(series, line)
				}
			}
			require.NotEmpty(t, series, body.String())
			for _, line := range series {
				assert.Equal(t, tt.wantLabel, strings.Contains(line, `service_name="svc"`), line)
			}
		})
	}
}

func TestPrometheusIPv6(t *testing.T) {
	tests := []struct {
		name string
		host string
	}{
		{
			name: "IPv6",
			host: "::1",
		},
		{
			name: "[IPv6]",
			host: "[::1]",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			port := 0
			cfg := ExperimentalPrometheusMetricExporter{
				Host:                       &tt.host,
				Port:                       &port,
				WithoutScopeInfo:           new(true),
				TranslationStrategy:        new(ExperimentalPrometheusTranslationStrategyUnderscoreEscapingWithSuffixes),
				WithResourceConstantLabels: &IncludeExclude{},
			}

			rs, err := prometheusReader(t.Context(), &cfg)
			require.NoError(t, err)

			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(rs))
			t.Cleanup(func() {
				//nolint:usetesting // required to avoid getting a canceled context at cleanup.
				require.NoError(t, mp.Shutdown(context.Background()))
			})

			hServ := rs.(readerWithServer).server
			assert.True(t, strings.HasPrefix(hServ.Addr, "[::1]:"))

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+hServ.Addr+"/metrics", http.NoBody)
			require.NoError(t, err)

			resp, err := http.DefaultClient.Do(req)
			t.Cleanup(func() {
				require.NoError(t, resp.Body.Close())
			})
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		})
	}
}

func Test_otlpGRPCMetricExporter(t *testing.T) {
	material := testtls.Write(t)
	type args struct {
		ctx        context.Context
		otlpConfig *OTLPGrpcMetricExporter
	}
	tests := []struct {
		name           string
		args           args
		grpcServerOpts func() ([]grpc.ServerOption, error)
	}{
		{
			name: "no TLS config",
			args: args{
				ctx: t.Context(),
				otlpConfig: &OTLPGrpcMetricExporter{
					Compression: new("gzip"),
					Timeout:     new(50000),
					Tls: &GrpcTls{
						Insecure: new(true),
					},
					Headers: []NameStringValuePair{
						{Name: "test", Value: new("test1")},
					},
				},
			},
			grpcServerOpts: func() ([]grpc.ServerOption, error) {
				return []grpc.ServerOption{}, nil
			},
		},
		{
			name: "with TLS config",
			args: args{
				ctx: t.Context(),
				otlpConfig: &OTLPGrpcMetricExporter{
					Compression: new("gzip"),
					Timeout:     new(50000),
					Tls: &GrpcTls{
						CaFile: new(material.CACertPath),
					},
					Headers: []NameStringValuePair{
						{Name: "test", Value: new("test1")},
					},
				},
			},
			grpcServerOpts: func() ([]grpc.ServerOption, error) {
				opts := []grpc.ServerOption{}
				tlsCreds, err := credentials.NewServerTLSFromFile(material.ServerCertPath, material.ServerKeyPath)
				if err != nil {
					return nil, err
				}
				opts = append(opts, grpc.Creds(tlsCreds))
				return opts, nil
			},
		},
		{
			name: "with TLS config and client key",
			args: args{
				ctx: t.Context(),
				otlpConfig: &OTLPGrpcMetricExporter{
					Compression: new("gzip"),
					Timeout:     new(50000),
					Tls: &GrpcTls{
						CaFile:   new(material.CACertPath),
						KeyFile:  new(material.ClientKeyPath),
						CertFile: new(material.ClientCertPath),
					},
					Headers: []NameStringValuePair{
						{Name: "test", Value: new("test1")},
					},
				},
			},
			grpcServerOpts: func() ([]grpc.ServerOption, error) {
				opts := []grpc.ServerOption{}
				cert, err := tls.LoadX509KeyPair(material.ServerCertPath, material.ServerKeyPath)
				if err != nil {
					return nil, err
				}
				caCert, err := os.ReadFile(material.CACertPath)
				if err != nil {
					return nil, err
				}
				caCertPool := x509.NewCertPool()
				caCertPool.AppendCertsFromPEM(caCert)
				tlsCreds := credentials.NewTLS(&tls.Config{
					Certificates: []tls.Certificate{cert},
					ClientCAs:    caCertPool,
					ClientAuth:   tls.RequireAndVerifyClientCert,
				})
				opts = append(opts, grpc.Creds(tlsCreds))
				return opts, nil
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "localhost:0")
			require.NoError(t, err)

			scheme := "https"
			if tt.args.otlpConfig.Tls != nil && tt.args.otlpConfig.Tls.Insecure != nil && *tt.args.otlpConfig.Tls.Insecure {
				scheme = "http"
			}
			tt.args.otlpConfig.Endpoint = new(scheme + "://" + n.Addr().String())

			serverOpts, err := tt.grpcServerOpts()
			require.NoError(t, err)

			startGRPCMetricCollector(t, n, serverOpts)

			exporter, err := otlpGRPCMetricExporter(tt.args.ctx, tt.args.otlpConfig)
			require.NoError(t, err)

			res, err := resource.New(t.Context())
			require.NoError(t, err)

			assert.NoError(t, exporter.Export(t.Context(), &metricdata.ResourceMetrics{
				Resource: res,
				ScopeMetrics: []metricdata.ScopeMetrics{
					{
						Metrics: []metricdata.Metrics{
							{
								Name: "test-metric",
								Data: metricdata.Gauge[int64]{
									DataPoints: []metricdata.DataPoint[int64]{
										{
											Value: 1,
										},
									},
								},
							},
						},
					},
				},
			}))
		})
	}
}

// grpcMetricCollector is an OTLP gRPC server that collects all requests it receives.
type grpcMetricCollector struct {
	v1.UnimplementedMetricsServiceServer
}

var _ v1.MetricsServiceServer = (*grpcMetricCollector)(nil)

// startGRPCMetricCollector returns a *grpcMetricCollector that is listening at the provided
// endpoint.
//
// If endpoint is an empty string, the returned collector will be listening on
// the localhost interface at an OS chosen port.
func startGRPCMetricCollector(t *testing.T, listener net.Listener, serverOptions []grpc.ServerOption) {
	srv := grpc.NewServer(serverOptions...)
	c := &grpcMetricCollector{}

	v1.RegisterMetricsServiceServer(srv, c)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(listener) }()

	t.Cleanup(func() {
		srv.Stop()
		if err := <-errCh; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			assert.NoError(t, err)
		}
	})
}

// Export handles the export req.
func (*grpcMetricCollector) Export(
	_ context.Context,
	_ *v1.ExportMetricsServiceRequest,
) (*v1.ExportMetricsServiceResponse, error) {
	return &v1.ExportMetricsServiceResponse{}, nil
}

func Test_otlpHTTPMetricExporterIgnoresEndpointEnv(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		wantPath string
	}{
		{name: "with path", path: "/custom/metrics", wantPath: "/custom/metrics"},
		{name: "without path", wantPath: "/v1/metrics"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var configured, env pathRecorder
			httpsURL, caFile := startTLSServer(t, &configured)
			httpSrv := httptest.NewServer(&env)
			defer httpSrv.Close()
			t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", httpSrv.URL+"/env/metrics")

			exporter, err := otlpHTTPMetricExporter(t.Context(), &OTLPHttpMetricExporter{
				Endpoint: new(httpsURL + tt.path),
				Tls:      &HttpTls{CaFile: new(caFile)},
			})
			require.NoError(t, err)
			defer func() { assert.NoError(t, exporter.Shutdown(t.Context())) }()

			require.NoError(t, exporter.Export(t.Context(), &metricdata.ResourceMetrics{}))

			assert.Equal(t, []string{tt.wantPath}, configured.Paths())
			assert.Empty(t, env.Paths())
		})
	}
}

func Test_otlpHTTPMetricExporterEndpointWithOtherScheme(t *testing.T) {
	var configured pathRecorder
	httpsURL, caFile := startTLSServer(t, &configured)

	// Only the host and the path are used from an endpoint with a scheme
	// other than http or https.
	exporter, err := otlpHTTPMetricExporter(t.Context(), &OTLPHttpMetricExporter{
		Endpoint: new("other" + httpsURL[len("https"):] + "/custom/metrics"),
		Tls:      &HttpTls{CaFile: new(caFile)},
	})
	require.NoError(t, err)
	defer func() { assert.NoError(t, exporter.Shutdown(t.Context())) }()

	require.NoError(t, exporter.Export(t.Context(), &metricdata.ResourceMetrics{}))

	assert.Equal(t, []string{"/custom/metrics"}, configured.Paths())
}

func collectExemplars(t *testing.T, sdk SDK, reader *sdkmetric.ManualReader) (sampled, unsampled []metricdata.Exemplar[int64], sampledSC trace.SpanContext) {
	t.Helper()

	traceID := trace.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	spanID := trace.SpanID{1, 2, 3, 4, 5, 6, 7, 8}
	sampledSC = trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
	})
	unsampledSC := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID,
		SpanID:  spanID,
	})

	meter := sdk.MeterProvider().Meter("exemplar-test")
	// Use distinct counters so each datapoint has its own reservoir and stays
	// deterministic even when GOMAXPROCS=1 (reservoir size 1).
	sampledCounter, err := meter.Int64Counter("sampled_counter")
	require.NoError(t, err)
	unsampledCounter, err := meter.Int64Counter("unsampled_counter")
	require.NoError(t, err)

	sampledCounter.Add(trace.ContextWithSpanContext(t.Context(), sampledSC), 1)
	unsampledCounter.Add(trace.ContextWithSpanContext(t.Context(), unsampledSC), 2)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok, "expected Sum[int64] for %s", m.Name)
			require.Len(t, sum.DataPoints, 1, "expected single datapoint for %s", m.Name)
			switch m.Name {
			case "sampled_counter":
				sampled = sum.DataPoints[0].Exemplars
			case "unsampled_counter":
				unsampled = sum.DataPoints[0].Exemplars
			}
		}
	}
	return sampled, unsampled, sampledSC
}

type wantExemplars struct {
	sampled   bool
	unsampled bool
}

func assertExemplarBehavior(t *testing.T, sdk SDK, reader *sdkmetric.ManualReader, want wantExemplars) {
	t.Helper()

	sampled, unsampled, sampledSC := collectExemplars(t, sdk, reader)
	if want.sampled {
		require.Len(t, sampled, 1, "expected exemplar for sampled measurement")
		assert.Equal(t, sampledSC.TraceID(), trace.TraceID(sampled[0].TraceID))
		assert.Equal(t, sampledSC.SpanID(), trace.SpanID(sampled[0].SpanID))
	} else {
		assert.Empty(t, sampled, "expected no exemplar for sampled measurement")
	}
	if want.unsampled {
		require.Len(t, unsampled, 1, "expected exemplar for unsampled measurement")
	} else {
		assert.Empty(t, unsampled, "expected no exemplar for unsampled measurement")
	}
}

func TestMeterProviderExemplarFilter(t *testing.T) {
	tests := []struct {
		name          string
		env           string
		filter        *ExemplarFilter
		extraOpts     []sdkmetric.Option
		wantSampled   bool
		wantUnsampled bool
	}{
		{
			name:          "default nil is trace_based",
			wantSampled:   true,
			wantUnsampled: false,
		},
		{
			name:          "always_on",
			filter:        new(ExemplarFilterAlwaysOn),
			wantSampled:   true,
			wantUnsampled: true,
		},
		{
			name:          "always_off",
			filter:        new(ExemplarFilterAlwaysOff),
			wantSampled:   false,
			wantUnsampled: false,
		},
		{
			name:          "trace_based",
			filter:        new(ExemplarFilterTraceBased),
			wantSampled:   true,
			wantUnsampled: false,
		},
		{
			name:          "nil ignores env always_on",
			env:           "always_on",
			wantSampled:   true,
			wantUnsampled: false,
		},
		{
			name:          "always_off overrides env always_on",
			env:           "always_on",
			filter:        new(ExemplarFilterAlwaysOff),
			wantSampled:   false,
			wantUnsampled: false,
		},
		{
			name:          "trace_based overrides env always_on",
			env:           "always_on",
			filter:        new(ExemplarFilterTraceBased),
			wantSampled:   true,
			wantUnsampled: false,
		},
		{
			name:          "nil ignores env always_off",
			env:           "always_off",
			wantSampled:   true,
			wantUnsampled: false,
		},
		{
			name:          "always_on overrides env always_off",
			env:           "always_off",
			filter:        new(ExemplarFilterAlwaysOn),
			wantSampled:   true,
			wantUnsampled: true,
		},
		{
			name:          "nil allows WithMeterProviderOptions override over env",
			env:           "always_on",
			extraOpts:     []sdkmetric.Option{sdkmetric.WithExemplarFilter(exemplar.AlwaysOffFilter)},
			wantSampled:   false,
			wantUnsampled: false,
		},
		{
			name:          "explicit always_on overrides WithMeterProviderOptions always_off",
			filter:        new(ExemplarFilterAlwaysOn),
			extraOpts:     []sdkmetric.Option{sdkmetric.WithExemplarFilter(exemplar.AlwaysOffFilter)},
			wantSampled:   true,
			wantUnsampled: true,
		},
		{
			name:          "explicit always_off overrides WithMeterProviderOptions always_on and env",
			env:           "always_on",
			filter:        new(ExemplarFilterAlwaysOff),
			extraOpts:     []sdkmetric.Option{sdkmetric.WithExemplarFilter(exemplar.AlwaysOnFilter)},
			wantSampled:   false,
			wantUnsampled: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", tt.env)

			reader := sdkmetric.NewManualReader()
			mpOpts := make([]sdkmetric.Option, 0, len(tt.extraOpts)+2)
			mpOpts = append(mpOpts, sdkmetric.WithReader(reader))
			mpOpts = append(mpOpts, tt.extraOpts...)
			origLen := len(mpOpts)
			origCap := cap(mpOpts)
			sentinel := sdkmetric.WithView(sdkmetric.NewView(
				sdkmetric.Instrument{Name: "sentinel"},
				sdkmetric.Stream{Name: "sentinel_renamed"},
			))
			mpOptsWithSpare := append(mpOpts, sentinel)[:origLen]
			require.Equal(t, origCap, cap(mpOptsWithSpare))

			sdk, err := CreateSDK(
				WithContext(t.Context()),
				WithOpenTelemetryConfiguration(OpenTelemetryConfiguration{
					MeterProvider: &MeterProvider{
						ExemplarFilter: tt.filter,
					},
				}),
				WithMeterProviderOptions(mpOptsWithSpare...),
			)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sdk.Shutdown(t.Context())) })

			assertExemplarBehavior(t, sdk, reader, wantExemplars{sampled: tt.wantSampled, unsampled: tt.wantUnsampled})

			// Verify caller-supplied option slice backing array was not mutated.
			extended := mpOptsWithSpare[:origLen+1]
			assert.Equal(t, reflect.ValueOf(sentinel).Pointer(), reflect.ValueOf(extended[origLen]).Pointer())
		})
	}
}

func TestMeterProviderExemplarFilterDisabledOrNil(t *testing.T) {
	t.Run("nil meter provider with env set", func(t *testing.T) {
		t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "always_on")

		sdk, err := CreateSDK(
			WithContext(t.Context()),
			WithOpenTelemetryConfiguration(OpenTelemetryConfiguration{}),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sdk.Shutdown(t.Context())) })
		assert.Equal(t, noop.NewMeterProvider(), sdk.MeterProvider())
	})

	t.Run("disabled root config with invalid exemplar filter", func(t *testing.T) {
		t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "")

		sdk, err := CreateSDK(
			WithContext(t.Context()),
			WithOpenTelemetryConfiguration(OpenTelemetryConfiguration{
				Disabled: new(true),
				MeterProvider: &MeterProvider{
					ExemplarFilter: new(ExemplarFilter("invalid")),
				},
			}),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sdk.Shutdown(t.Context())) })
		assert.Equal(t, noop.NewMeterProvider(), sdk.MeterProvider())
	})
}

func TestMeterProviderExemplarFilterInvalid(t *testing.T) {
	invalidValues := []string{"invalid", "", "ALWAYS_ON", " always_on "}
	for _, val := range invalidValues {
		t.Run(fmt.Sprintf("%q", val), func(t *testing.T) {
			t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "")

			sdk, err := CreateSDK(
				WithContext(t.Context()),
				WithOpenTelemetryConfiguration(OpenTelemetryConfiguration{
					MeterProvider: &MeterProvider{
						ExemplarFilter: new(ExemplarFilter(val)),
					},
				}),
			)
			require.ErrorIs(t, err, newErrInvalid(""))
			assert.ErrorContains(t, err, fmt.Sprintf("unsupported exemplar filter %q", val))
			assert.Equal(t, noop.NewMeterProvider(), sdk.MeterProvider())
			require.NoError(t, sdk.Shutdown(t.Context()))
		})
	}
}

func TestMeterProviderExemplarFilterFailFastBeforePrometheusBind(t *testing.T) {
	t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "")

	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, lis.Close()) })

	port := lis.Addr().(*net.TCPAddr).Port
	sdk, err := CreateSDK(
		WithContext(t.Context()),
		WithOpenTelemetryConfiguration(OpenTelemetryConfiguration{
			MeterProvider: &MeterProvider{
				ExemplarFilter: new(ExemplarFilter("invalid")),
				Readers: []MetricReader{
					{
						Pull: &PullMetricReader{
							Exporter: PullMetricExporter{
								PrometheusDevelopment: &ExperimentalPrometheusMetricExporter{
									Host: new("127.0.0.1"),
									Port: new(port),
								},
							},
						},
					},
				},
			},
		}),
	)
	require.ErrorIs(t, err, newErrInvalid(""))
	assert.ErrorContains(t, err, `unsupported exemplar filter "invalid"`)
	assert.NotContains(t, err.Error(), "binding address")
	assert.Equal(t, noop.NewMeterProvider(), sdk.MeterProvider())
	require.NoError(t, sdk.Shutdown(t.Context()))
}

func TestMeterProviderExemplarFilterNullAndOmittedParsing(t *testing.T) {
	tests := []struct {
		name  string
		parse func(t *testing.T) OpenTelemetryConfiguration
	}{
		{
			name: "yaml null",
			parse: func(t *testing.T) OpenTelemetryConfiguration {
				cfg, err := ParseYAML([]byte("file_format: \"1.0\"\nmeter_provider:\n  exemplar_filter: null\n"))
				require.NoError(t, err)
				return *cfg
			},
		},
		{
			name: "yaml omitted",
			parse: func(t *testing.T) OpenTelemetryConfiguration {
				cfg, err := ParseYAML([]byte("file_format: \"1.0\"\nmeter_provider: {}\n"))
				require.NoError(t, err)
				return *cfg
			},
		},
		{
			name: "json null",
			parse: func(t *testing.T) OpenTelemetryConfiguration {
				var cfg OpenTelemetryConfiguration
				require.NoError(t, json.Unmarshal([]byte(`{"file_format":"1.0","meter_provider":{"exemplar_filter":null}}`), &cfg))
				return cfg
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "always_on")

			cfg := tt.parse(t)
			require.NotNil(t, cfg.MeterProvider)
			assert.Nil(t, cfg.MeterProvider.ExemplarFilter)

			reader := sdkmetric.NewManualReader()
			sdk, err := CreateSDK(
				WithContext(t.Context()),
				WithOpenTelemetryConfiguration(cfg),
				WithMeterProviderOptions(sdkmetric.WithReader(reader)),
			)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sdk.Shutdown(t.Context())) })

			assertExemplarBehavior(t, sdk, reader, wantExemplars{sampled: true, unsampled: false})
		})
	}
}

func TestNewSDKExemplarFilterFromConfigFile(t *testing.T) {
	t.Run("valid always_on", func(t *testing.T) {
		t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "always_off")
		cfgFile := filepath.Join(t.TempDir(), "otel.yaml")
		require.NoError(t, os.WriteFile(cfgFile, []byte("file_format: \"1.0\"\nmeter_provider:\n  exemplar_filter: always_on\n"), 0o600))
		t.Setenv(envVarConfigFile, cfgFile)

		reader := sdkmetric.NewManualReader()
		sdk, err := NewSDK(
			WithContext(t.Context()),
			WithMeterProviderOptions(sdkmetric.WithReader(reader)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sdk.Shutdown(t.Context())) })

		assertExemplarBehavior(t, sdk, reader, wantExemplars{sampled: true, unsampled: true})
	})

	t.Run("invalid value", func(t *testing.T) {
		t.Setenv("OTEL_METRICS_EXEMPLAR_FILTER", "")
		cfgFile := filepath.Join(t.TempDir(), "otel.yaml")
		require.NoError(t, os.WriteFile(cfgFile, []byte("file_format: \"1.0\"\nmeter_provider:\n  exemplar_filter: invalid\n"), 0o600))
		t.Setenv(envVarConfigFile, cfgFile)

		sdk, err := NewSDK(WithContext(t.Context()))
		require.ErrorIs(t, err, newErrInvalid(""))
		assert.ErrorContains(t, err, `unsupported exemplar filter "invalid"`)
		assert.Equal(t, noop.NewMeterProvider(), sdk.MeterProvider())
		require.NoError(t, sdk.Shutdown(t.Context()))
	})
}

func Test_exemplarFilterIdentity(t *testing.T) {
	tests := []struct {
		filter ExemplarFilter
		want   exemplar.Filter
	}{
		{filter: ExemplarFilterAlwaysOff, want: exemplar.AlwaysOffFilter},
		{filter: ExemplarFilterAlwaysOn, want: exemplar.AlwaysOnFilter},
		{filter: ExemplarFilterTraceBased, want: exemplar.TraceBasedFilter},
	}

	for _, tt := range tests {
		t.Run(string(tt.filter), func(t *testing.T) {
			got, err := exemplarFilter(tt.filter)
			require.NoError(t, err)
			assert.Equal(t, reflect.ValueOf(tt.want).Pointer(), reflect.ValueOf(got).Pointer())
		})
	}
}
