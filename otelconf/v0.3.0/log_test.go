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
	"sync/atomic"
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
			wantErr:      errors.Join(errors.New("must not specify multiple log processor type")),
		},
	}
	for _, tt := range tests {
		mp, shutdown, err := loggerProvider(tt.cfg, resource.Default())
		require.Equal(t, tt.wantProvider, mp)
		assert.Equal(t, tt.wantErr, err)
		require.NoError(t, shutdown(t.Context()))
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
		wantErr       string
		wantProcessor sdklog.Processor
	}{
		{
			name:    "no processor",
			wantErr: "unsupported log processor type, must be one of simple or batch",
		},
		{
			name: "multiple processor types",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{},
				},
				Simple: &SimpleLogRecordProcessor{},
			},
			wantErr: "must not specify multiple log processor type",
		},
		{
			name: "batch processor invalid batch size otlphttp exporter",

			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(-1),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol: new("http/protobuf"),
						},
					},
				},
			},
			wantErr: "invalid batch size -1",
		},
		{
			name: "batch processor invalid export timeout otlphttp exporter",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					ExportTimeout: new(-2),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol: new("http/protobuf"),
						},
					},
				},
			},
			wantErr: "invalid export timeout -2",
		},
		{
			name: "batch processor invalid queue size otlphttp exporter",

			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxQueueSize: new(-3),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol: new("http/protobuf"),
						},
					},
				},
			},
			wantErr: "invalid queue size -3",
		},
		{
			name: "batch processor invalid schedule delay console exporter",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					ScheduleDelay: new(-4),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol: new("http/protobuf"),
						},
					},
				},
			},
			wantErr: "invalid schedule delay -4",
		},
		{
			name: "batch processor invalid exporter",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{},
				},
			},
			wantErr: "no valid log exporter",
		},
		{
			name: "batch/console",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						Console: map[string]any{},
					},
				},
			},
			wantProcessor: sdklog.NewBatchProcessor(consoleExporter),
		},
		{
			name: "batch/otlp-grpc-exporter-no-endpoint",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("grpc"),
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
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("grpc"),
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
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("grpc"),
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
						OTLP: &OTLP{
							Protocol:    new("grpc"),
							Endpoint:    new("localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Certificate: new(material.CACertPath),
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
						OTLP: &OTLP{
							Protocol:    new("grpc"),
							Endpoint:    new("localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Certificate: new(material.BadCertPath),
						},
					},
				},
			},
			wantErr: "could not create certificate authority chain from certificate",
		},
		{
			name: "batch/otlp-grpc-bad-headerslist",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("grpc"),
							Endpoint:    new("localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							HeadersList: new("==="),
						},
					},
				},
			},
			wantErr: "invalid headers list",
		},
		{
			name: "batch/otlp-grpc-bad-client-certificate",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:          new("grpc"),
							Endpoint:          new("localhost:4317"),
							Compression:       new("gzip"),
							Timeout:           new(1000),
							ClientCertificate: new(material.BadCertPath),
							ClientKey:         new(material.BadCertPath),
						},
					},
				},
			},
			wantErr: "could not use client certificate: tls: failed to find any PEM data in certificate input",
		},
		{
			name: "batch/otlp-grpc-exporter-no-scheme",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("grpc"),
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
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("grpc"),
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
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("grpc"),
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
			wantErr: "parse \" \": invalid URI for request",
		},
		{
			name: "batch/otlp-grpc-invalid-compression",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("grpc"),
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
			wantErr: "unsupported compression \"invalid\"",
		},
		{
			name: "batch/otlp-http-exporter",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("http/protobuf"),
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
						OTLP: &OTLP{
							Protocol:    new("http/protobuf"),
							Endpoint:    new("localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Certificate: new(material.CACertPath),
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
						OTLP: &OTLP{
							Protocol:    new("http/protobuf"),
							Endpoint:    new("localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Certificate: new(material.BadCertPath),
						},
					},
				},
			},
			wantErr: "could not create certificate authority chain from certificate",
		},
		{
			name: "batch/otlp-http-bad-client-certificate",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:          new("http/protobuf"),
							Endpoint:          new("localhost:4317"),
							Compression:       new("gzip"),
							Timeout:           new(1000),
							ClientCertificate: new(material.BadCertPath),
							ClientKey:         new(material.BadCertPath),
						},
					},
				},
			},
			wantErr: "could not use client certificate: tls: failed to find any PEM data in certificate input",
		},
		{
			name: "batch/otlp-http-bad-headerslist",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("http/protobuf"),
							Endpoint:    new("localhost:4317"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							HeadersList: new("==="),
						},
					},
				},
			},
			wantErr: "invalid headers list",
		},
		{
			name: "batch/otlp-http-exporter-with-path",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("http/protobuf"),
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
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("http/protobuf"),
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
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("http/protobuf"),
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
			name: "batch/otlp-http-invalid-protocol",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("invalid"),
							Endpoint:    new("https://10.0.0.0:443"),
							Compression: new("gzip"),
							Timeout:     new(1000),
							Headers: []NameStringValuePair{
								{Name: "test", Value: new("test1")},
							},
						},
					},
				},
			},
			wantErr: "unsupported protocol \"invalid\"",
		},
		{
			name: "batch/otlp-http-invalid-endpoint",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("http/protobuf"),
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
			wantErr: "parse \" \": invalid URI for request",
		},
		{
			name: "batch/otlp-http-none-compression",
			processor: LogRecordProcessor{
				Batch: &BatchLogRecordProcessor{
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("http/protobuf"),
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
					MaxExportBatchSize: new(0),
					ExportTimeout:      new(0),
					MaxQueueSize:       new(0),
					ScheduleDelay:      new(0),
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("http/protobuf"),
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
			wantErr: "unsupported compression \"invalid\"",
		},
		{
			name: "simple/no-exporter",
			processor: LogRecordProcessor{
				Simple: &SimpleLogRecordProcessor{
					Exporter: LogRecordExporter{},
				},
			},
			wantErr: "no valid log exporter",
		},
		{
			name: "simple/console",
			processor: LogRecordProcessor{
				Simple: &SimpleLogRecordProcessor{
					Exporter: LogRecordExporter{
						Console: map[string]any{},
					},
				},
			},
			wantProcessor: sdklog.NewSimpleProcessor(consoleExporter),
		},
		{
			name: "simple/otlp-exporter",
			processor: LogRecordProcessor{
				Simple: &SimpleLogRecordProcessor{
					Exporter: LogRecordExporter{
						OTLP: &OTLP{
							Protocol:    new("http/protobuf"),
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
			if tt.wantErr != "" {
				require.Error(t, err)
				require.Equal(t, tt.wantErr, err.Error())
			} else {
				require.NoError(t, err)
			}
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
						OTLP: &OTLP{
							Protocol: new("http/protobuf"),
							Endpoint: new(srv.URL),
							Insecure: new(true),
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

func Test_otlpGRPCLogExporter(t *testing.T) {
	material := testtls.Write(t)
	type args struct {
		ctx        context.Context
		otlpConfig *OTLP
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
				otlpConfig: &OTLP{
					Protocol:    new("grpc"),
					Compression: new("gzip"),
					Timeout:     new(50000),
					Insecure:    new(true),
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
				otlpConfig: &OTLP{
					Protocol:    new("grpc"),
					Compression: new("gzip"),
					Timeout:     new(50000),
					Certificate: new(material.CACertPath),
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
				otlpConfig: &OTLP{
					Protocol:          new("grpc"),
					Compression:       new("gzip"),
					Timeout:           new(50000),
					Certificate:       new(material.CACertPath),
					ClientKey:         new(material.ClientKeyPath),
					ClientCertificate: new(material.ClientCertPath),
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
			if tt.args.otlpConfig.Insecure != nil && *tt.args.otlpConfig.Insecure {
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

func Test_otlpGRPCLogExporterIgnoresInsecureEnv(t *testing.T) {
	// The collector serves plaintext gRPC. The configured endpoint has an
	// https scheme, so the export must not reach it.
	n, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "localhost:0")
	require.NoError(t, err)
	startGRPCLogsCollector(t, n, nil)

	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "http://"+n.Addr().String())

	exporter, err := otlpGRPCLogExporter(t.Context(), &OTLP{
		Endpoint: new("https://" + n.Addr().String()),
		Timeout:  new(1000),
	})
	require.NoError(t, err)
	defer func() { assert.NoError(t, exporter.Shutdown(t.Context())) }()

	logFactory := sdklogtest.RecordFactory{Body: attribute.StringValue("test")}
	assert.Error(t, exporter.Export(t.Context(), []sdklog.Record{logFactory.NewRecord()}))
}

func Test_otlpHTTPLogExporterIgnoresInsecureEnv(t *testing.T) {
	// The server serves plaintext HTTP. The configured endpoint has an https
	// scheme, so the export must not reach it.
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	defer srv.Close()

	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", srv.URL)

	exporter, err := otlpHTTPLogExporter(t.Context(), &OTLP{
		Endpoint: new("https" + srv.URL[len("http"):] + "/v1/logs"),
		Timeout:  new(1000),
	})
	require.NoError(t, err)
	defer func() { assert.NoError(t, exporter.Shutdown(t.Context())) }()

	logFactory := sdklogtest.RecordFactory{Body: attribute.StringValue("test")}
	assert.Error(t, exporter.Export(t.Context(), []sdklog.Record{logFactory.NewRecord()}))
	assert.Zero(t, requests.Load())
}
