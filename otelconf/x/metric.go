// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/otlptranslator"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/exporters/stdout/stdoutmetric"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"google.golang.org/grpc/credentials"

	"go.opentelemetry.io/contrib/otelconf/internal/tls"
)

var zeroScope instrumentation.Scope

const instrumentKindUndefined = sdkmetric.InstrumentKind(0)

func meterProvider(cfg configOptions, res *resource.Resource) (metric.MeterProvider, shutdownFunc, error) {
	if cfg.opentelemetryConfig.MeterProvider == nil {
		return noop.NewMeterProvider(), noopShutdown, nil
	}
	opts := append(cfg.meterProviderOptions, sdkmetric.WithResource(res))

	var errs []error
	for _, reader := range cfg.opentelemetryConfig.MeterProvider.Readers {
		r, err := metricReader(cfg.ctx, reader)
		if err == nil {
			opts = append(opts, sdkmetric.WithReader(r))
		} else {
			errs = append(errs, err)
		}
	}
	for _, vw := range cfg.opentelemetryConfig.MeterProvider.Views {
		v, err := view(vw)
		if err == nil {
			opts = append(opts, sdkmetric.WithView(v))
		} else {
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return noop.NewMeterProvider(), noopShutdown, errors.Join(errs...)
	}

	mp := sdkmetric.NewMeterProvider(opts...)
	return mp, mp.Shutdown, nil
}

func metricReader(ctx context.Context, r MetricReader) (sdkmetric.Reader, error) {
	if r.Periodic != nil && r.Pull != nil {
		return nil, newErrInvalid("must not specify multiple metric reader type")
	}

	if r.Periodic != nil {
		var opts []sdkmetric.PeriodicReaderOption
		if r.Periodic.Interval != nil {
			opts = append(opts, sdkmetric.WithInterval(time.Duration(*r.Periodic.Interval)*time.Millisecond))
		}

		if r.Periodic.Timeout != nil {
			opts = append(opts, sdkmetric.WithTimeout(time.Duration(*r.Periodic.Timeout)*time.Millisecond))
		}

		if r.Periodic.CardinalityLimits != nil {
			opts = append(opts, sdkmetric.WithCardinalityLimitSelector(cardinalityLimitSelector(r.Periodic.CardinalityLimits)))
		}
		return periodicExporter(ctx, r.Periodic.Exporter, opts...)
	}

	if r.Pull != nil {
		return pullReader(ctx, r.Pull.Exporter)
	}
	return nil, newErrInvalid("no valid metric reader")
}

// cardinalityLimitSelector returns a CardinalityLimitSelector for the given CardinalityLimits config.
// Note: this function is intentionally duplicated from otelconf because the two packages define
// their own CardinalityLimits types. Changes here must be mirrored there.
func cardinalityLimitSelector(cl *CardinalityLimits) sdkmetric.CardinalityLimitSelector {
	return func(ik sdkmetric.InstrumentKind) (int, bool) {
		switch ik {
		case sdkmetric.InstrumentKindCounter:
			if cl.Counter != nil {
				return *cl.Counter, false
			}
		case sdkmetric.InstrumentKindUpDownCounter:
			if cl.UpDownCounter != nil {
				return *cl.UpDownCounter, false
			}
		case sdkmetric.InstrumentKindHistogram:
			if cl.Histogram != nil {
				return *cl.Histogram, false
			}
		case sdkmetric.InstrumentKindObservableCounter:
			if cl.ObservableCounter != nil {
				return *cl.ObservableCounter, false
			}
		case sdkmetric.InstrumentKindObservableUpDownCounter:
			if cl.ObservableUpDownCounter != nil {
				return *cl.ObservableUpDownCounter, false
			}
		case sdkmetric.InstrumentKindObservableGauge:
			if cl.ObservableGauge != nil {
				return *cl.ObservableGauge, false
			}
		case sdkmetric.InstrumentKindGauge:
			if cl.Gauge != nil {
				return *cl.Gauge, false
			}
		}
		if cl.Default != nil {
			return *cl.Default, false
		}
		// fallback=true; defer to the SDK/provider global cardinality limit
		return 0, true
	}
}

func pullReader(ctx context.Context, exporter PullMetricExporter) (sdkmetric.Reader, error) {
	if exporter.PrometheusDevelopment != nil {
		return prometheusReader(ctx, exporter.PrometheusDevelopment)
	}
	return nil, newErrInvalid("no valid metric exporter")
}

func periodicExporter(ctx context.Context, exporter PushMetricExporter, opts ...sdkmetric.PeriodicReaderOption) (sdkmetric.Reader, error) {
	exportersConfigured := 0
	var exportFunc func() (sdkmetric.Reader, error)

	if exporter.Console != nil {
		exportersConfigured++
		exp, err := consoleMetricExporter(exporter.Console)
		if err != nil {
			return nil, err
		}
		exportFunc = func() (sdkmetric.Reader, error) {
			return sdkmetric.NewPeriodicReader(exp, opts...), nil
		}
	}
	if exporter.OTLPHttp != nil {
		exportersConfigured++
		exp, err := otlpHTTPMetricExporter(ctx, exporter.OTLPHttp)
		if err != nil {
			return nil, err
		}
		exportFunc = func() (sdkmetric.Reader, error) {
			return sdkmetric.NewPeriodicReader(exp, opts...), nil
		}
	}
	if exporter.OTLPGrpc != nil {
		exportersConfigured++
		exp, err := otlpGRPCMetricExporter(ctx, exporter.OTLPGrpc)
		if err != nil {
			return nil, err
		}
		exportFunc = func() (sdkmetric.Reader, error) {
			return sdkmetric.NewPeriodicReader(exp, opts...), nil
		}
	}
	if exporter.OTLPFileDevelopment != nil {
		// TODO: implement file exporter https://github.com/open-telemetry/opentelemetry-go/issues/5408
		return nil, newErrInvalid("otlp_file/development")
	}

	if exportersConfigured > 1 {
		return nil, newErrInvalid("must not specify multiple exporters")
	}

	if exportFunc != nil {
		return exportFunc()
	}

	return nil, newErrInvalid("no valid metric exporter")
}

func consoleMetricExporter(cfg *ConsoleMetricExporter) (sdkmetric.Exporter, error) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")

	opts := []stdoutmetric.Option{
		stdoutmetric.WithEncoder(enc),
	}
	if cfg.DefaultHistogramAggregation != nil {
		selector, err := aggregationSelector(*cfg.DefaultHistogramAggregation)
		if err != nil {
			return nil, err
		}
		opts = append(opts, stdoutmetric.WithAggregationSelector(selector))
	}
	if cfg.TemporalityPreference != nil {
		selector, err := temporalitySelector(*cfg.TemporalityPreference)
		if err != nil {
			return nil, err
		}
		opts = append(opts, stdoutmetric.WithTemporalitySelector(selector))
	}
	return stdoutmetric.New(opts...)
}

func otlpHTTPMetricExporter(ctx context.Context, otlpConfig *OTLPHttpMetricExporter) (sdkmetric.Exporter, error) {
	opts := []otlpmetrichttp.Option{}

	if err := validateOTLPHTTPEncoding(otlpConfig.Encoding); err != nil {
		return nil, err
	}
	if otlpConfig.Endpoint != nil {
		u, err := url.ParseRequestURI(*otlpConfig.Endpoint)
		if err != nil {
			return nil, errors.Join(newErrInvalid("endpoint parsing failed"), err)
		}
		if u.Scheme == "http" || u.Scheme == "https" {
			// Unlike WithEndpoint, WithEndpointURL also sets the scheme and
			// path, so neither is taken from an endpoint environment variable.
			opts = append(opts, otlpmetrichttp.WithEndpointURL(*otlpConfig.Endpoint))
			if u.Path == "" {
				// WithEndpointURL uses the root path for a URL without a path.
				opts = append(opts, otlpmetrichttp.WithURLPath("/v1/metrics"))
			}
		} else {
			opts = append(opts, otlpmetrichttp.WithEndpoint(u.Host))
			if u.Path != "" {
				opts = append(opts, otlpmetrichttp.WithURLPath(u.Path))
			}
		}
	}
	if otlpConfig.Compression != nil {
		switch *otlpConfig.Compression {
		case compressionGzip:
			opts = append(opts, otlpmetrichttp.WithCompression(otlpmetrichttp.GzipCompression))
		case compressionNone:
			opts = append(opts, otlpmetrichttp.WithCompression(otlpmetrichttp.NoCompression))
		default:
			return nil, newErrInvalid(fmt.Sprintf("unsupported compression %q", *otlpConfig.Compression))
		}
	}
	if otlpConfig.Timeout != nil {
		opts = append(opts, otlpmetrichttp.WithTimeout(time.Millisecond*time.Duration(*otlpConfig.Timeout)))
	}
	headersConfig, err := createHeadersConfig(otlpConfig.Headers, otlpConfig.HeadersList)
	if err != nil {
		return nil, err
	}
	if len(headersConfig) > 0 {
		opts = append(opts, otlpmetrichttp.WithHeaders(headersConfig))
	}
	if otlpConfig.TemporalityPreference != nil {
		selector, err := temporalitySelector(*otlpConfig.TemporalityPreference)
		if err != nil {
			return nil, err
		}
		opts = append(opts, otlpmetrichttp.WithTemporalitySelector(selector))
	}
	if otlpConfig.DefaultHistogramAggregation != nil {
		selector, err := aggregationSelector(*otlpConfig.DefaultHistogramAggregation)
		if err != nil {
			return nil, err
		}
		opts = append(opts, otlpmetrichttp.WithAggregationSelector(selector))
	}
	if otlpConfig.Tls != nil {
		tlsConfig, err := tls.CreateConfig(otlpConfig.Tls.CaFile, otlpConfig.Tls.CertFile, otlpConfig.Tls.KeyFile)
		if err != nil {
			return nil, errors.Join(newErrInvalid("tls configuration"), err)
		}
		opts = append(opts, otlpmetrichttp.WithTLSClientConfig(tlsConfig))
	}

	return otlpmetrichttp.New(ctx, opts...)
}

func otlpGRPCMetricExporter(ctx context.Context, otlpConfig *OTLPGrpcMetricExporter) (sdkmetric.Exporter, error) {
	var opts []otlpmetricgrpc.Option

	if otlpConfig.Endpoint != nil {
		endpoint := *otlpConfig.Endpoint
		u, err := url.ParseRequestURI(endpoint)
		if err != nil {
			if _, _, splitErr := net.SplitHostPort(endpoint); splitErr != nil {
				return nil, errors.Join(newErrInvalid("endpoint parsing failed"), err)
			}

			u = &url.URL{Host: endpoint}
		}
		// ParseRequestURI leaves the Host field empty when no
		// scheme is specified (i.e. localhost:4317). This check is
		// here to support the case where a user may not specify a
		// scheme. The code does its best effort here by using
		// otlpConfig.Endpoint as-is in that case
		if u.Host != "" {
			opts = append(opts, otlpmetricgrpc.WithEndpoint(u.Host))
		} else {
			opts = append(opts, otlpmetricgrpc.WithEndpoint(*otlpConfig.Endpoint))
		}
		if u.Scheme == "http" || (u.Scheme != "https" && otlpConfig.Tls != nil && otlpConfig.Tls.Insecure != nil && *otlpConfig.Tls.Insecure) {
			opts = append(opts, otlpmetricgrpc.WithInsecure())
		}
	}

	if otlpConfig.Compression != nil {
		switch *otlpConfig.Compression {
		case compressionGzip:
			opts = append(opts, otlpmetricgrpc.WithCompressor(*otlpConfig.Compression))
		case compressionNone:
			// none requires no options
		default:
			return nil, newErrInvalid(fmt.Sprintf("unsupported compression %q", *otlpConfig.Compression))
		}
	}
	if otlpConfig.Timeout != nil && *otlpConfig.Timeout > 0 {
		opts = append(opts, otlpmetricgrpc.WithTimeout(time.Millisecond*time.Duration(*otlpConfig.Timeout)))
	}
	headersConfig, err := createHeadersConfig(otlpConfig.Headers, otlpConfig.HeadersList)
	if err != nil {
		return nil, err
	}
	if len(headersConfig) > 0 {
		opts = append(opts, otlpmetricgrpc.WithHeaders(headersConfig))
	}
	if otlpConfig.TemporalityPreference != nil {
		selector, err := temporalitySelector(*otlpConfig.TemporalityPreference)
		if err != nil {
			return nil, err
		}
		opts = append(opts, otlpmetricgrpc.WithTemporalitySelector(selector))
	}
	if otlpConfig.DefaultHistogramAggregation != nil {
		selector, err := aggregationSelector(*otlpConfig.DefaultHistogramAggregation)
		if err != nil {
			return nil, err
		}
		opts = append(opts, otlpmetricgrpc.WithAggregationSelector(selector))
	}

	if otlpConfig.Tls != nil && (otlpConfig.Tls.CaFile != nil || otlpConfig.Tls.CertFile != nil || otlpConfig.Tls.KeyFile != nil) {
		tlsConfig, err := tls.CreateConfig(otlpConfig.Tls.CaFile, otlpConfig.Tls.CertFile, otlpConfig.Tls.KeyFile)
		if err != nil {
			return nil, errors.Join(newErrInvalid("tls configuration"), err)
		}
		opts = append(opts, otlpmetricgrpc.WithTLSCredentials(credentials.NewTLS(tlsConfig)))
	}

	return otlpmetricgrpc.New(ctx, opts...)
}

const (
	base2ExponentialHistogramMaxSize  = 160
	base2ExponentialHistogramMaxScale = 20
	base2ExponentialHistogramNoMinMax = false
)

// aggregationSelector returns an AggregationSelector for the given
// ExporterDefaultHistogramAggregation config.
// Note: this function is intentionally duplicated from otelconf because the two packages define
// their own ExporterDefaultHistogramAggregation types. Changes here must be mirrored there.
func aggregationSelector(aggregation ExporterDefaultHistogramAggregation) (sdkmetric.AggregationSelector, error) {
	switch aggregation {
	case ExporterDefaultHistogramAggregationExplicitBucketHistogram:
		return sdkmetric.DefaultAggregationSelector, nil
	case ExporterDefaultHistogramAggregationBase2ExponentialBucketHistogram:
		return func(kind sdkmetric.InstrumentKind) sdkmetric.Aggregation {
			if kind == sdkmetric.InstrumentKindHistogram {
				return sdkmetric.AggregationBase2ExponentialHistogram{
					MaxSize:  base2ExponentialHistogramMaxSize,
					MaxScale: base2ExponentialHistogramMaxScale,
					NoMinMax: base2ExponentialHistogramNoMinMax,
				}
			}
			return sdkmetric.DefaultAggregationSelector(kind)
		}, nil
	default:
		return nil, newErrInvalid(fmt.Sprintf("unsupported default histogram aggregation %q", aggregation))
	}
}

func cumulativeTemporality(sdkmetric.InstrumentKind) metricdata.Temporality {
	return metricdata.CumulativeTemporality
}

func deltaTemporality(ik sdkmetric.InstrumentKind) metricdata.Temporality {
	switch ik {
	case sdkmetric.InstrumentKindCounter, sdkmetric.InstrumentKindHistogram, sdkmetric.InstrumentKindObservableCounter:
		return metricdata.DeltaTemporality
	default:
		return metricdata.CumulativeTemporality
	}
}

func lowMemory(ik sdkmetric.InstrumentKind) metricdata.Temporality {
	switch ik {
	case sdkmetric.InstrumentKindCounter, sdkmetric.InstrumentKindHistogram:
		return metricdata.DeltaTemporality
	default:
		return metricdata.CumulativeTemporality
	}
}

// temporalitySelector returns a TemporalitySelector for the given
// ExporterTemporalityPreference config.
// Note: this function is intentionally duplicated from otelconf because the two packages define
// their own ExporterTemporalityPreference types. Changes here must be mirrored there.
func temporalitySelector(preference ExporterTemporalityPreference) (sdkmetric.TemporalitySelector, error) {
	switch preference {
	case ExporterTemporalityPreferenceDelta:
		return deltaTemporality, nil
	case ExporterTemporalityPreferenceCumulative:
		return cumulativeTemporality, nil
	case ExporterTemporalityPreferenceLowMemory:
		return lowMemory, nil
	default:
		return nil, newErrInvalid(fmt.Sprintf("unsupported temporality preference %q", preference))
	}
}

// newIncludeExcludeFilter returns a Filter that includes attributes
// matching the include list and excludes attributes matching the exclude
// list. Entries are case-sensitive patterns where "*" matches zero or more
// characters and "?" matches exactly one character.
//
// Exclusions are evaluated after inclusions and always win, so an entry that
// appears in both lists is excluded.
//
// If IncludeExclude is empty an include-all filter is returned.
func newIncludeExcludeFilter(lists *IncludeExclude) attribute.Filter {
	if lists == nil {
		return func(attribute.KeyValue) bool { return true }
	}

	included := newKeyMatcher(lists.Included)
	excluded := newKeyMatcher(lists.Excluded)
	return func(kv attribute.KeyValue) bool {
		// check if a value is excluded first
		if excluded.match(string(kv.Key)) {
			return false
		}

		if included.empty() {
			return true
		}

		return included.match(string(kv.Key))
	}
}

// keyMatcher matches attribute keys against a list of patterns.
type keyMatcher struct {
	literals map[string]struct{}
	patterns [][]rune
}

func newKeyMatcher(entries []string) keyMatcher {
	m := keyMatcher{literals: make(map[string]struct{}, len(entries))}
	for _, e := range entries {
		if strings.ContainsAny(e, "*?") {
			m.patterns = append(m.patterns, []rune(e))
			continue
		}
		m.literals[e] = struct{}{}
	}
	return m
}

func (m keyMatcher) empty() bool {
	return len(m.literals) == 0 && len(m.patterns) == 0
}

func (m keyMatcher) match(key string) bool {
	if _, ok := m.literals[key]; ok {
		return true
	}
	for _, p := range m.patterns {
		if wildcardMatch(p, key) {
			return true
		}
	}
	return false
}

// wildcardMatch reports whether s matches pattern, where "*" matches zero or
// more characters and "?" matches exactly one character. The pattern is
// already decoded and s is walked in place, so no allocation is needed.
func wildcardMatch(pattern []rune, s string) bool {
	var pi, si int
	star, mark := -1, 0
	for si < len(s) {
		r, size := utf8.DecodeRuneInString(s[si:])
		switch {
		case pi < len(pattern) && pattern[pi] == '*':
			star, mark = pi, si
			pi++
		case pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == r):
			pi++
			si += size
		case star >= 0:
			// backtrack: let the last star absorb one more character
			_, w := utf8.DecodeRuneInString(s[mark:])
			mark += w
			pi, si = star+1, mark
		default:
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

func prometheusReader(ctx context.Context, prometheusConfig *ExperimentalPrometheusMetricExporter) (sdkmetric.Reader, error) {
	if prometheusConfig.Host == nil {
		return nil, newErrInvalid("host must be specified")
	}
	if prometheusConfig.Port == nil {
		return nil, newErrInvalid("port must be specified")
	}

	opts, err := prometheusReaderOpts(prometheusConfig)
	if err != nil {
		return nil, err
	}

	reg := prometheus.NewRegistry()
	opts = append(opts, otelprom.WithRegisterer(reg))

	reader, err := otelprom.New(opts...)
	if err != nil {
		return nil, fmt.Errorf("error creating otel prometheus exporter: %w", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg}))
	server := http.Server{
		// Timeouts are necessary to make a server resilient to attacks.
		// We use values from this example: https://blog.cloudflare.com/exposing-go-on-the-internet/#:~:text=There%20are%20three%20main%20timeouts
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  120 * time.Second,
		Handler:      mux,
	}

	// Remove surrounding "[]" from the host definition to allow users to define the host as "[::1]" or "::1".
	host := *prometheusConfig.Host
	if len(host) > 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}

	addr := net.JoinHostPort(host, strconv.Itoa(*prometheusConfig.Port))
	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("binding address %s for Prometheus exporter: %w", addr, err),
			reader.Shutdown(ctx),
		)
	}

	// Only for testing reasons, add the address to the http Server, will not be used.
	server.Addr = lis.Addr().String()

	go func() {
		if err := server.Serve(lis); err != nil && !errors.Is(err, http.ErrServerClosed) {
			otel.Handle(fmt.Errorf("the Prometheus HTTP server exited unexpectedly: %w", err))
		}
	}()

	return readerWithServer{reader, &server}, nil
}

func validTranslationStrategy(strategy ExperimentalPrometheusTranslationStrategy) bool {
	return strategy == ExperimentalPrometheusTranslationStrategyNoTranslation ||
		strategy == ExperimentalPrometheusTranslationStrategyNoUtf8EscapingWithSuffixes ||
		strategy == ExperimentalPrometheusTranslationStrategyUnderscoreEscapingWithSuffixes ||
		strategy == ExperimentalPrometheusTranslationStrategyUnderscoreEscapingWithoutSuffixes
}

func prometheusReaderOpts(prometheusConfig *ExperimentalPrometheusMetricExporter) ([]otelprom.Option, error) {
	var opts []otelprom.Option
	if prometheusConfig.WithoutScopeInfo != nil && *prometheusConfig.WithoutScopeInfo {
		opts = append(opts, otelprom.WithoutScopeInfo())
	}
	if prometheusConfig.TranslationStrategy != nil {
		if !validTranslationStrategy(*prometheusConfig.TranslationStrategy) {
			return nil, newErrInvalid("translation strategy invalid")
		}
		opts = append(opts, otelprom.WithTranslationStrategy(otlptranslator.TranslationStrategyOption(*prometheusConfig.TranslationStrategy)))
	}
	// An empty filter would include every attribute. With no lists set, keep the
	// exporter default of adding no resource attributes as labels.
	if rcl := prometheusConfig.WithResourceConstantLabels; rcl != nil && (len(rcl.Included) > 0 || len(rcl.Excluded) > 0) {
		f := newIncludeExcludeFilter(rcl)
		opts = append(opts, otelprom.WithResourceAsConstantLabels(f))
	}

	return opts, nil
}

type readerWithServer struct {
	sdkmetric.Reader
	server *http.Server
}

func (rws readerWithServer) Shutdown(ctx context.Context) error {
	return errors.Join(
		rws.Reader.Shutdown(ctx),
		rws.server.Shutdown(ctx),
	)
}

func view(v View) (sdkmetric.View, error) {
	inst, err := instrument(v.Selector)
	if err != nil {
		return nil, err
	}

	return sdkmetric.NewView(inst, stream(v.Stream)), nil
}

func instrument(vs ViewSelector) (sdkmetric.Instrument, error) {
	kind, err := instrumentKind(vs.InstrumentType)
	if err != nil {
		return sdkmetric.Instrument{}, fmt.Errorf("view_selector: %w", err)
	}
	inst := sdkmetric.Instrument{
		Name: strOrEmpty(vs.InstrumentName),
		Unit: strOrEmpty(vs.Unit),
		Kind: kind,
		Scope: instrumentation.Scope{
			Name:      strOrEmpty(vs.MeterName),
			Version:   strOrEmpty(vs.MeterVersion),
			SchemaURL: strOrEmpty(vs.MeterSchemaUrl),
		},
	}

	if instrumentIsEmpty(inst) {
		return sdkmetric.Instrument{}, errors.New("view_selector: empty selector not supporter")
	}
	return inst, nil
}

func stream(vs ViewStream) sdkmetric.Stream {
	f := newIncludeExcludeFilter(vs.AttributeKeys)
	return sdkmetric.Stream{
		Name:            strOrEmpty(vs.Name),
		Description:     strOrEmpty(vs.Description),
		Aggregation:     aggregation(vs.Aggregation),
		AttributeFilter: f,
	}
}

func aggregation(aggr *Aggregation) sdkmetric.Aggregation {
	if aggr == nil {
		return nil
	}

	if aggr.Base2ExponentialBucketHistogram != nil {
		return sdkmetric.AggregationBase2ExponentialHistogram{
			MaxSize:  int32OrZero(aggr.Base2ExponentialBucketHistogram.MaxSize),
			MaxScale: int32OrZero(aggr.Base2ExponentialBucketHistogram.MaxScale),
			// Need to negate because config has the positive action RecordMinMax.
			NoMinMax: !boolOrFalse(aggr.Base2ExponentialBucketHistogram.RecordMinMax),
		}
	}
	if aggr.Default != nil {
		// TODO: Understand what to set here.
		return nil
	}
	if aggr.Drop != nil {
		return sdkmetric.AggregationDrop{}
	}
	if aggr.ExplicitBucketHistogram != nil {
		return sdkmetric.AggregationExplicitBucketHistogram{
			Boundaries: aggr.ExplicitBucketHistogram.Boundaries,
			// Need to negate because config has the positive action RecordMinMax.
			NoMinMax: !boolOrFalse(aggr.ExplicitBucketHistogram.RecordMinMax),
		}
	}
	if aggr.LastValue != nil {
		return sdkmetric.AggregationLastValue{}
	}
	if aggr.Sum != nil {
		return sdkmetric.AggregationSum{}
	}
	return nil
}

func instrumentKind(vsit *InstrumentType) (sdkmetric.InstrumentKind, error) {
	if vsit == nil {
		// Equivalent to instrumentKindUndefined.
		return instrumentKindUndefined, nil
	}

	switch *vsit {
	case InstrumentTypeCounter:
		return sdkmetric.InstrumentKindCounter, nil
	case InstrumentTypeUpDownCounter:
		return sdkmetric.InstrumentKindUpDownCounter, nil
	case InstrumentTypeHistogram:
		return sdkmetric.InstrumentKindHistogram, nil
	case InstrumentTypeObservableCounter:
		return sdkmetric.InstrumentKindObservableCounter, nil
	case InstrumentTypeObservableUpDownCounter:
		return sdkmetric.InstrumentKindObservableUpDownCounter, nil
	case InstrumentTypeObservableGauge:
		return sdkmetric.InstrumentKindObservableGauge, nil
	}

	return instrumentKindUndefined, errors.New("instrument_type: invalid value")
}

func instrumentIsEmpty(i sdkmetric.Instrument) bool {
	return i.Name == "" &&
		i.Description == "" &&
		i.Kind == instrumentKindUndefined &&
		i.Unit == "" &&
		i.Scope == zeroScope
}

func boolOrFalse(pBool *bool) bool {
	if pBool == nil {
		return false
	}
	return *pBool
}

func int32OrZero(pInt *int) int32 {
	if pInt == nil {
		return 0
	}
	i := *pInt
	if i > math.MaxInt32 {
		return math.MaxInt32
	}
	if i < math.MinInt32 {
		return math.MinInt32
	}
	return int32(i)
}

func strOrEmpty(pStr *string) string {
	if pStr == nil {
		return ""
	}
	return *pStr
}
