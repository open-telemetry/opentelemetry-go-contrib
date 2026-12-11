// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelconf

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdoutlog"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/noop"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdklogtest "go.opentelemetry.io/otel/sdk/log/logtest"
	"go.opentelemetry.io/otel/sdk/resource"
	collogpb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"go.opentelemetry.io/contrib/otelconf/internal/testtls"
)

func TestLoggerProvider(t *testing.T) {
	tests := []struct {
		name         string
		cfg          configOptions
		wantProvider log.LoggerProvider
		wantErr      error
	}{
		{
			name:         "no-logger-provider-configured",
			wantProvider: noop.NewLoggerProvider(),
		},
		{
			name: "error-in-config",
			cfg: configOptions{
				opentelemetryConfig: OpenTelemetryConfiguration{
					LoggerProvider: &LoggerProvider{
						Processors: []LogRecordProcessor{
							{
								Simple: &SimpleLogRecordProcessor{},
								Batch:  &BatchLogRecordProcessor{},
							},
						},
					},
				},
			},
			wantProvider: noop.NewLoggerProvider(),
			wantErr:      newErrInvalid("must not specify multiple log processor type"),
		},
		{
			name: "with-limits",
			cfg: configOptions{
				opentelemetryConfig: OpenTelemetryConfiguration{
					LoggerProvider: &LoggerProvider{
						Limits: &LogRecordLimits{
							AttributeCountLimit:       new(50),
							AttributeValueLengthLimit: new(100),
						},
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lp, shutdown, err := loggerProvider(tt.cfg, resource.Default())
			if tt.wantProvider != nil {
				require.Equal(t, tt.wantProvider, lp)
			} else {
				require.NotNil(t, lp)
				require.IsType(t, &sdklog.LoggerProvider{}, lp)
			}
			assert.ErrorIs(t, err, tt.wantErr)
			require.NoError(t, shutdown(t.Context()))
		})
	}
}

func TestLogProcessor(t *testing.T) {
	ctx := t.Context()
	material := testtls.Write(t)

	otlpHTTPExporter, err := otlploghttp.New(ctx)
	require.NoError(t, err)

	otlpGRPCExporter, err := otlploggrpc.New(ctx)
	require.NoError(t, err)

	consoleExporter, err := stdoutlog.New(
		stdoutlog.WithPrettyPrint(),
	)
	require.NoError(t, err)

	testCases := []struct {
		name          string
		processor     LogRecordProcessor
		args          any
		wantErrT      error
		wantProcessor sdklog.Processor
	}{
		{
			name:     "no processor",
			wantErrT: newErrInvalid("unsupported log processor type, must be one of simple or batch"),
		},
		{
			name: "multiple processor types",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{},
				},
				Simple: &SimpleLogRecordProcessor{},
			},
			wantErrT: newErrInvalid("must not specify multiple log processor type"),
		},
		{
			name: "batch processor invalid batch size otlphttp exporter",

			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(0),
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{},
					},
				},
			},
			wantErrT: newErrGreaterThanZero("max_export_batch_size"),
		},
		{
			name: "batch processor invalid export timeout otlphttp exporter",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					ExportTimeout: new(-2),
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{},
					},
				},
			},
			wantErrT: newErrGreaterOrEqualZero("export_timeout"),
		},
		{
			name: "batch processor invalid queue size otlphttp exporter",

			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxQueueSize: new(-3),
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{},
					},
				},
			},
			wantErrT: newErrGreaterThanZero("max_queue_size"),
		},
		{
			name: "batch processor invalid schedule delay console exporter",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					ScheduleDelay: new(-4),
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{},
					},
				},
			},
			wantErrT: newErrGreaterOrEqualZero("schedule_delay"),
		},
		{
			name: "batch processor invalid exporter",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{},
				},
			},
			wantErrT: newErrInvalid("no valid log exporter"),
		},
		{
			name: "batch/console",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						Console: ConsoleExporter{},
					},
				},
			},
			wantProcessor: sdklog.NewBatchProcessor(consoleExporter),
		},
		{
			name: "batch/otlp-grpc-exporter-no-endpoint",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPGrpc: &OTLPGrpcExporter{
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantProcessor: sdklog.NewBatchProcessor(otlpGRPCExporter),
		},
		{
			name: "batch/otlp-grpc-exporter",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPGrpc: &OTLPGrpcExporter{
							Endpoint:    new("http://localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantProcessor: sdklog.NewBatchProcessor(otlpGRPCExporter),
		},
		{
			name: "batch/otlp-grpc-exporter-socket-endpoint",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPGrpc: &OTLPGrpcExporter{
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
			wantProcessor: sdklog.NewBatchProcessor(otlpGRPCExporter),
		},
		{
			name: "batch/otlp-grpc-good-ca-certificate",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLPGrpc: &OTLPGrpcExporter{
							Endpoint:    new("localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Tls: &GrpcTls{
								CaFile: new(material.CACertPath),
							},
						},
					},
				},
			},
			wantProcessor: sdklog.NewBatchProcessor(otlpGRPCExporter),
		},
		{
			name: "batch/otlp-grpc-bad-ca-certificate",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLPGrpc: &OTLPGrpcExporter{
							Endpoint:    new("localhost:4317"),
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
			name: "batch/otlp-grpc-bad-headerslist",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLPGrpc: &OTLPGrpcExporter{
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
			name: "batch/otlp-grpc-bad-client-certificate",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLPGrpc: &OTLPGrpcExporter{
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
			name: "batch/otlp-grpc-exporter-no-scheme",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPGrpc: &OTLPGrpcExporter{
							Endpoint:    new("localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantProcessor: sdklog.NewBatchProcessor(otlpGRPCExporter),
		},
		{
			name: "batch/otlp-grpc-exporter-ipv4-endpoint",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPGrpc: &OTLPGrpcExporter{
							Endpoint:    new("127.0.0.1:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantProcessor: sdklog.NewBatchProcessor(otlpGRPCExporter),
		},
		{
			name: "batch/otlp-grpc-invalid-endpoint",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPGrpc: &OTLPGrpcExporter{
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
			name: "batch/otlp-grpc-invalid-compression",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPGrpc: &OTLPGrpcExporter{
							Endpoint:    new("localhost:4317"),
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
			name: "batch/otlp-http-exporter",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{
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
			wantProcessor: sdklog.NewBatchProcessor(otlpHTTPExporter),
		},
		{
			name: "batch/otlp-http-good-ca-certificate",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{
							Endpoint:    new("localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Tls: &HttpTls{
								CaFile: new(material.CACertPath),
							},
						},
					},
				},
			},
			wantProcessor: sdklog.NewBatchProcessor(otlpHTTPExporter),
		},
		{
			name: "batch/otlp-http-bad-ca-certificate",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{
							Endpoint:    new("localhost:4317"),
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
			name: "batch/otlp-http-bad-client-certificate",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{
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
			name: "batch/otlp-http-bad-headerslist",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{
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
			name: "batch/otlp-http-exporter-with-path",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{
							Endpoint:    new("http://localhost:4318/path/123"),
							Compression: new("none"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantProcessor: sdklog.NewBatchProcessor(otlpHTTPExporter),
		},
		{
			name: "batch/otlp-http-exporter-no-endpoint",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantProcessor: sdklog.NewBatchProcessor(otlpHTTPExporter),
		},
		{
			name: "batch/otlp-http-exporter-no-scheme",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{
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
			wantProcessor: sdklog.NewBatchProcessor(otlpHTTPExporter),
		},
		{
			name: "batch/otlp-http-invalid-endpoint",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{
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
			name: "batch/otlp-http-none-compression",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{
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
			wantProcessor: sdklog.NewBatchProcessor(otlpHTTPExporter),
		},
		{
			name: "batch/otlp-http-invalid-compression",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{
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
			name: "batch/otlp-http-invalid-encoding",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(1),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(1),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{
							Endpoint: new("http://localhost:4318"),
							Encoding: new(OTLPHttpEncoding("json")),
						},
					},
				},
			},
			wantErrT: newErrInvalid("unsupported encoding \"json\""),
		},
		{
			name: "simple/no-exporter",
			processor: LogRecordProcessor{
				Simple: &SimpleLogRecordProcessor{
					Exporter: LogRecordExporter{},
				},
			},
			wantErrT: newErrInvalid("no valid log exporter"),
		},
		{
			name: "simple/console",
			processor: LogRecordProcessor{
				Simple: &SimpleLogRecordProcessor{
					Exporter: LogRecordExporter{
						Console: ConsoleExporter{},
					},
				},
			},
			wantProcessor: sdklog.NewSimpleProcessor(consoleExporter),
		},
		{
			name: "simple/otlp_file",
			processor: LogRecordProcessor{
				Simple: &SimpleLogRecordProcessor{
					Exporter: LogRecordExporter{},
				},
			},
			wantErrT: newErrInvalid("otlp_file/development"),
		},
		{
			name: "simple/multiple",
			processor: LogRecordProcessor{
				Simple: &SimpleLogRecordProcessor{
					Exporter: LogRecordExporter{
						Console:  ConsoleExporter{},
						OTLPGrpc: &OTLPGrpcExporter{},
					},
				},
			},
			wantErrT: newErrInvalid("must not specify multiple exporters"),
		},
		{
			name: "simple/otlp-exporter",
			processor: LogRecordProcessor{
				Simple: &SimpleLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{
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
			wantProcessor: sdklog.NewSimpleProcessor(otlpHTTPExporter),
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := logProcessor(t.Context(), tt.processor)
			require.ErrorIs(t, err, tt.wantErrT)
			if tt.wantProcessor == nil {
				require.Nil(t, got)
			} else {
				require.Equal(t, reflect.TypeOf(tt.wantProcessor), reflect.TypeOf(got))
				wantExporterType := reflect.Indirect(reflect.ValueOf(tt.wantProcessor)).FieldByName("exporter").Elem().Type()
				gotExporterType := reflect.Indirect(reflect.ValueOf(got)).FieldByName("exporter").Elem().Type()
				require.Equal(t, wantExporterType.String(), gotExporterType.String())
			}
		})
	}
}

func TestLoggerProviderOptions(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls++
	}))
	defer srv.Close()

	cfg := OpenTelemetryConfiguration{
		LoggerProvider: &LoggerProvider{
			Processors: []LogRecordProcessor{{
				Simple: &SimpleLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLPHttp: &OTLPHttpExporter{
							Endpoint: new(srv.URL),
						},
					},
				},
			}},
		},
	}

	var buf bytes.Buffer
	stdoutlogExporter, err := stdoutlog.New(stdoutlog.WithWriter(&buf))
	require.NoError(t, err)

	res := resource.NewSchemaless(attribute.String("foo", "bar"))
	sdk, err := NewSDK(
		WithOpenTelemetryConfiguration(cfg),
		WithLoggerProviderOptions(sdklog.WithProcessor(sdklog.NewSimpleProcessor(stdoutlogExporter))),
		WithLoggerProviderOptions(sdklog.WithResource(res)),
	)
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, sdk.Shutdown(t.Context()))
	}()

	// The exporter, which we passed in as an extra option to NewSDK,
	// should be wired up to the provider in addition to the
	// configuration-based OTLP exporter.
	logger := sdk.LoggerProvider().Logger("test")
	logger.Emit(t.Context(), log.Record{})
	assert.NotZero(t, buf)
	assert.Equal(t, 1, calls)
	// Options provided by WithMeterProviderOptions may be overridden
	// by configuration, e.g. the resource is always defined via
	// configuration.
	assert.NotContains(t, buf.String(), "foo")
}

func TestLogProcessorLimits(t *testing.T) {
	tests := []struct {
		name               string
		limits             LogRecordLimits
		wantAdditionalOpts int
	}{
		{
			name:               "no-limits",
			limits:             LogRecordLimits{},
			wantAdditionalOpts: 0,
		},
		{
			name: "attribute-count-limit-only",
			limits: LogRecordLimits{
				AttributeCountLimit: new(50),
			},
			wantAdditionalOpts: 1,
		},
		{
			name: "attribute-value-length-limit-only",
			limits: LogRecordLimits{
				AttributeValueLengthLimit: new(100),
			},
			wantAdditionalOpts: 1,
		},
		{
			name: "both-limits",
			limits: LogRecordLimits{
				AttributeCountLimit:       new(50),
				AttributeValueLengthLimit: new(100),
			},
			wantAdditionalOpts: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initialOpts := []sdklog.LoggerProviderOption{}
			result := logProcessorLimits(initialOpts, tt.limits)

			assert.Len(t, result, tt.wantAdditionalOpts, "unexpected number of options returned")
		})
	}
}

func Test_otlpGRPCLogExporter(t *testing.T) {
	material := testtls.Write(t)
	type args struct {
		ctx        context.Context
		otlpConfig *OTLPGrpcExporter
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
				otlpConfig: &OTLPGrpcExporter{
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
				otlpConfig: &OTLPGrpcExporter{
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
				otlpConfig: &OTLPGrpcExporter{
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

			startGRPCLogsCollector(t, n, serverOpts)

			exporter, err := otlpGRPCLogExporter(tt.args.ctx, tt.args.otlpConfig)
			require.NoError(t, err)

			logFactory := sdklogtest.RecordFactory{
				Body: attribute.StringValue("test"),
			}

			assert.NoError(t, exporter.Export(t.Context(), []sdklog.Record{logFactory.NewRecord()}))
		})
	}
}

// grpcLogsCollector is an OTLP gRPC server that collects all requests it receives.
type grpcLogsCollector struct {
	collogpb.UnimplementedLogsServiceServer
}

var _ collogpb.LogsServiceServer = (*grpcLogsCollector)(nil)

// startGRPCLogsCollector returns a *grpcLogsCollector that is listening at the provided
// endpoint.
//
// If endpoint is an empty string, the returned collector will be listening on
// the localhost interface at an OS chosen port.
func startGRPCLogsCollector(t *testing.T, listener net.Listener, serverOptions []grpc.ServerOption) {
	srv := grpc.NewServer(serverOptions...)
	c := &grpcLogsCollector{}

	collogpb.RegisterLogsServiceServer(srv, c)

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
func (*grpcLogsCollector) Export(
	_ context.Context,
	_ *collogpb.ExportLogsServiceRequest,
) (*collogpb.ExportLogsServiceResponse, error) {
	return &collogpb.ExportLogsServiceResponse{}, nil
}

type recordingLogProcessor struct {
	records []sdklog.Record
}

func (p *recordingLogProcessor) OnEmit(_ context.Context, r *sdklog.Record) error {
	p.records = append(p.records, r.Clone())
	return nil
}

func (*recordingLogProcessor) Enabled(context.Context, sdklog.EnabledParameters) bool { return true }
func (*recordingLogProcessor) Shutdown(context.Context) error                         { return nil }
func (*recordingLogProcessor) ForceFlush(context.Context) error                       { return nil }

func TestLoggerProviderGeneralAttributeLimits(t *testing.T) {
	tests := []struct {
		name       string
		general    *AttributeLimits
		limits     *LogRecordLimits
		wantCount  int
		wantString string
	}{
		{
			name:       "general",
			general:    &AttributeLimits{AttributeCountLimit: new(1), AttributeValueLengthLimit: new(2)},
			wantCount:  1,
			wantString: "ab",
		},
		{
			name:       "logger-provider-overrides-general",
			general:    &AttributeLimits{AttributeCountLimit: new(1), AttributeValueLengthLimit: new(2)},
			limits:     &LogRecordLimits{AttributeCountLimit: new(2), AttributeValueLengthLimit: new(3)},
			wantCount:  2,
			wantString: "abc",
		},
		{
			name:       "general-fills-unset-logger-provider-limits",
			general:    &AttributeLimits{AttributeCountLimit: new(1), AttributeValueLengthLimit: new(2)},
			limits:     &LogRecordLimits{AttributeValueLengthLimit: new(3)},
			wantCount:  1,
			wantString: "abc",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &recordingLogProcessor{}
			cfg := configOptions{
				loggerProviderOptions: []sdklog.LoggerProviderOption{sdklog.WithProcessor(p)},
				opentelemetryConfig: OpenTelemetryConfiguration{
					AttributeLimits: tt.general,
					LoggerProvider:  &LoggerProvider{Limits: tt.limits},
				},
			}
			lp, shutdown, err := loggerProvider(cfg, resource.Default())
			require.NoError(t, err)
			defer func() { require.NoError(t, shutdown(t.Context())) }()

			var r log.Record
			r.AddAttributes(
				attribute.String("a", "abcdef"),
				attribute.String("b", "abcdef"),
				attribute.String("c", "abcdef"),
			)
			lp.Logger("test").Emit(t.Context(), r)

			require.Len(t, p.records, 1)
			var got []attribute.KeyValue
			p.records[0].WalkAttributes(func(kv attribute.KeyValue) bool {
				got = append(got, kv)
				return true
			})
			require.Len(t, got, tt.wantCount)
			assert.Equal(t, tt.wantString, got[0].Value.AsString())
		})
	}
}

func Test_otlpHTTPLogExporterIgnoresEndpointEnv(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		wantPath string
	}{
		{name: "with path", path: "/custom/logs", wantPath: "/custom/logs"},
		{name: "without path", wantPath: "/v1/logs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var configured, env pathRecorder
			httpsURL, caFile := startTLSServer(t, &configured)
			httpSrv := httptest.NewServer(&env)
			defer httpSrv.Close()
			t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", httpSrv.URL+"/env/logs")

			exporter, err := otlpHTTPLogExporter(t.Context(), &OTLPHttpExporter{
				Endpoint: new(httpsURL + tt.path),
				Tls:      &HttpTls{CaFile: new(caFile)},
			})
			require.NoError(t, err)
			defer func() { assert.NoError(t, exporter.Shutdown(t.Context())) }()

			logFactory := sdklogtest.RecordFactory{Body: attribute.StringValue("test")}
			require.NoError(t, exporter.Export(t.Context(), []sdklog.Record{logFactory.NewRecord()}))

			assert.Equal(t, []string{tt.wantPath}, configured.Paths())
			assert.Empty(t, env.Paths())
		})
	}
}

func Test_otlpHTTPLogExporterEndpointWithOtherScheme(t *testing.T) {
	var configured pathRecorder
	httpsURL, caFile := startTLSServer(t, &configured)

	// Only the host and the path are used from an endpoint with a scheme
	// other than http or https.
	exporter, err := otlpHTTPLogExporter(t.Context(), &OTLPHttpExporter{
		Endpoint: new("other" + httpsURL[len("https"):] + "/custom/logs"),
		Tls:      &HttpTls{CaFile: new(caFile)},
	})
	require.NoError(t, err)
	defer func() { assert.NoError(t, exporter.Shutdown(t.Context())) }()

	logFactory := sdklogtest.RecordFactory{Body: attribute.StringValue("test")}
	require.NoError(t, exporter.Export(t.Context(), []sdklog.Record{logFactory.NewRecord()}))

	assert.Equal(t, []string{"/custom/logs"}, configured.Paths())
}
