// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelconf

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"go.opentelemetry.io/contrib/otelconf/internal/testtls"
)

func TestOTLPHTTPExporterEndpointWithoutScheme(t *testing.T) {
	certs := testtls.Write(t)
	cert, err := tls.LoadX509KeyPair(certs.ServerCertPath, certs.ServerKeyPath)
	require.NoError(t, err)

	paths := make(chan string, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		paths <- r.URL.Path
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	tlsCfg := &HttpTls{CaFile: &certs.CACertPath}

	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)

	for _, tt := range []struct {
		name     string
		endpoint string
		prefix   string
	}{
		{name: "host name", endpoint: "localhost:" + port},
		{name: "IP address", endpoint: "127.0.0.1:" + port},
		{name: "IP address with path", endpoint: "127.0.0.1:" + port + "/custom", prefix: "/custom"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			span, err := otlpHTTPSpanExporter(t.Context(), &OTLPHttpExporter{Endpoint: &tt.endpoint, Tls: tlsCfg})
			require.NoError(t, err)
			require.NoError(t, span.ExportSpans(t.Context(), tracetest.SpanStubs{{Name: "span"}}.Snapshots()))
			want := tt.prefix
			if want == "" {
				want = "/v1/traces"
			}
			assert.Equal(t, want, <-paths)

			log, err := otlpHTTPLogExporter(t.Context(), &OTLPHttpExporter{Endpoint: &tt.endpoint, Tls: tlsCfg})
			require.NoError(t, err)
			require.NoError(t, log.Export(t.Context(), make([]sdklog.Record, 1)))
			want = tt.prefix
			if want == "" {
				want = "/v1/logs"
			}
			assert.Equal(t, want, <-paths)

			metric, err := otlpHTTPMetricExporter(t.Context(), &OTLPHttpMetricExporter{Endpoint: &tt.endpoint, Tls: tlsCfg})
			require.NoError(t, err)
			require.NoError(t, metric.Export(t.Context(), &metricdata.ResourceMetrics{}))
			want = tt.prefix
			if want == "" {
				want = "/v1/metrics"
			}
			assert.Equal(t, want, <-paths)
		})
	}
}
