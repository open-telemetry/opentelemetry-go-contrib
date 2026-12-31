// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package otelhttp

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"

	otelsemconv "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp/internal/semconv"
)

func openConnectionCounts(t *testing.T, reader *sdkmetric.ManualReader) (active, idle int64, found bool) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "http.client.open_connections" {
				continue
			}
			found = true
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok, "expected Sum[int64] for http.client.open_connections")
			for _, dp := range sum.DataPoints {
				state, hasState := dp.Attributes.Value(semconv.HTTPConnectionStateKey)
				require.True(t, hasState, "missing http.connection.state attribute")
				switch state.AsString() {
				case "active":
					active += dp.Value
				case "idle":
					idle += dp.Value
				default:
					t.Fatalf("unexpected http.connection.state: %q", state.AsString())
				}
			}
		}
	}
	return active, idle, found
}

func openConnectionDataPoints(t *testing.T, reader *sdkmetric.ManualReader) []metricdata.DataPoint[int64] {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "http.client.open_connections" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			return sum.DataPoints
		}
	}
	return nil
}

func assertEventuallyOpenConnections(t *testing.T, reader *sdkmetric.ManualReader, wantActive, wantIdle int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		active, idle, found := openConnectionCounts(t, reader)
		return found && active == wantActive && idle == wantIdle
	}, 3*time.Second, 10*time.Millisecond, "timed out waiting for open_connections active=%d idle=%d", wantActive, wantIdle)
}

func waitOrFail(t *testing.T, ch <-chan struct{}, releaseOnce *sync.Once, release chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		if releaseOnce != nil && release != nil {
			releaseOnce.Do(func() { close(release) })
		}
		t.Fatal(msg)
	}
}

func newOpenConnectionsMeterProvider() (*sdkmetric.ManualReader, *sdkmetric.MeterProvider) {
	reader := sdkmetric.NewManualReader()
	return reader, sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
}

func parseHostPort(t *testing.T, rawURL string) (string, int64) {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	h, pStr, err := net.SplitHostPort(u.Host)
	require.NoError(t, err)
	p, err := strconv.ParseInt(pStr, 10, 64)
	require.NoError(t, err)
	return h, p
}

func newConnCountingServer(t *testing.T, handler http.Handler) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var openSockets atomic.Int64
	ts := httptest.NewUnstartedServer(handler)
	ts.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			openSockets.Add(1)
		case http.StateClosed, http.StateHijacked:
			openSockets.Add(-1)
		}
	}
	ts.Start()
	t.Cleanup(ts.Close)
	return ts, &openSockets
}

func TestTransportOpenConnectionsDisabled(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "")
	reader, mp := newOpenConnectionsMeterProvider()

	var dials atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	base := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}
	tr := NewTransport(base, WithConnectionTracking(), WithMeterProvider(mp))
	assert.Same(t, base, tr.(*transport).rt, "base transport must not be cloned when disabled")
	_, exposesCloseIdle := tr.(interface{ CloseIdleConnections() })
	assert.False(t, exposesCloseIdle, "disabled wrapper must not expose CloseIdleConnections")

	// Warm a bare client sharing base, then call CloseIdleConnections on the
	// disabled wrapper; the bare client's idle socket must remain open.
	bareClient := &http.Client{Transport: base}
	warmReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)
	warmResp, err := bareClient.Do(warmReq)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, warmResp.Body)
	require.NoError(t, warmResp.Body.Close())

	disabledClient := &http.Client{Transport: tr}
	disabledClient.CloseIdleConnections()

	reuseReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)
	reuseResp, err := bareClient.Do(reuseReq)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, reuseResp.Body)
	require.NoError(t, reuseResp.Body.Close())
	assert.Equal(t, int64(1), dials.Load(), "disabled wrapper must not close bare client's idle socket")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)
	resp, err := disabledClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	_, _, found := openConnectionCounts(t, reader)
	assert.False(t, found, "http.client.open_connections must not be exported when disabled")
}

func TestTransportOpenConnectionsKeepAliveReuseAndClose(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	var insideActive, insideIdle atomic.Int64
	var insideFound atomic.Bool
	ts, serverSockets := newConnCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		a, i, f := openConnectionCounts(t, reader)
		insideActive.Store(a)
		insideIdle.Store(i)
		insideFound.Store(f)
		_, _ = w.Write([]byte("ok"))
	}))

	base := &http.Transport{MaxIdleConnsPerHost: 4}
	tr := NewTransport(base, WithConnectionTracking(), WithMeterProvider(mp))
	assert.Nil(t, base.DialContext, "caller dial hook must not be mutated")
	client := &http.Client{Transport: tr}

	wantHost, wantPort := parseHostPort(t, ts.URL)
	for range 3 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		// Go ignores req.Proto for outbound client requests and sends HTTP/1.1.
		req.Proto = "HTTP/1.0"
		resp, err := client.Do(req)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())

		assert.True(t, insideFound.Load())
		assert.Equal(t, int64(1), insideActive.Load())
		assert.Equal(t, int64(0), insideIdle.Load())
		assertEventuallyOpenConnections(t, reader, 0, 1)
	}
	assert.Equal(t, int64(1), serverSockets.Load(), "server should observe one reused socket")

	for _, dp := range openConnectionDataPoints(t, reader) {
		addr, ok := dp.Attributes.Value(semconv.ServerAddressKey)
		require.True(t, ok)
		assert.Equal(t, wantHost, addr.AsString())
		port, ok := dp.Attributes.Value(semconv.ServerPortKey)
		require.True(t, ok)
		assert.Equal(t, wantPort, port.AsInt64())
		proto, ok := dp.Attributes.Value(semconv.NetworkProtocolVersionKey)
		require.True(t, ok)
		assert.Equal(t, "1.1", proto.AsString())
	}

	client.CloseIdleConnections()
	assertEventuallyOpenConnections(t, reader, 0, 0)
	require.Eventually(t, func() bool {
		return serverSockets.Load() == 0
	}, 3*time.Second, 10*time.Millisecond)
}

func TestTransportOpenConnectionsBothOptInMetricsTogether(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", " , unknown , http.client.active_requests , http.client.open_connections , http.client.open_connections , ")
	reader, mp := newOpenConnectionsMeterProvider()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	client := &http.Client{Transport: NewTransport(&http.Transport{}, WithConnectionTracking(), WithMeterProvider(mp))}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	var names []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			names = append(names, m.Name)
		}
	}
	assert.Contains(t, names, "http.client.active_requests")
	assert.Contains(t, names, "http.client.open_connections")
	client.CloseIdleConnections()
}

func TestTransportOpenConnectionsExplicitPortZero(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	client := &http.Client{Transport: NewTransport(&http.Transport{}, WithConnectionTracking(), WithMeterProvider(mp))}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)
	req.Host = "tenant.example:0"
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	assertEventuallyOpenConnections(t, reader, 0, 1)
	dps := openConnectionDataPoints(t, reader)
	require.NotEmpty(t, dps)
	for _, dp := range dps {
		addr, ok := dp.Attributes.Value(semconv.ServerAddressKey)
		require.True(t, ok)
		assert.Equal(t, "tenant.example", addr.AsString())
		port, ok := dp.Attributes.Value(semconv.ServerPortKey)
		require.True(t, ok, "server.port must be preserved for explicit :0")
		assert.Equal(t, int64(0), port.AsInt64())
	}
	client.CloseIdleConnections()
}

func TestTransportOpenConnectionsDisableKeepAlives(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	var insideActive atomic.Int64
	ts, serverSockets := newConnCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		a, _, _ := openConnectionCounts(t, reader)
		insideActive.Store(a)
		w.WriteHeader(http.StatusOK)
	}))

	tr := NewTransport(&http.Transport{DisableKeepAlives: true}, WithConnectionTracking(), WithMeterProvider(mp))
	client := &http.Client{Transport: tr}

	for range 3 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())

		assert.Equal(t, int64(1), insideActive.Load())
		assertEventuallyOpenConnections(t, reader, 0, 0)
	}
	require.Eventually(t, func() bool {
		return serverSockets.Load() == 0
	}, 3*time.Second, 10*time.Millisecond)

	for _, dp := range openConnectionDataPoints(t, reader) {
		state, _ := dp.Attributes.Value(semconv.HTTPConnectionStateKey)
		assert.NotEqual(t, "idle", state.AsString(), "connections must never enter idle state with keep-alive disabled")
	}
}

func TestTransportOpenConnectionsIdleTimeoutAndServerClose(t *testing.T) {
	t.Run("client idle timeout", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
		reader, mp := newOpenConnectionsMeterProvider()

		ts, serverSockets := newConnCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		tr := NewTransport(&http.Transport{IdleConnTimeout: 80 * time.Millisecond}, WithConnectionTracking(), WithMeterProvider(mp))
		client := &http.Client{Transport: tr}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())

		assertEventuallyOpenConnections(t, reader, 0, 1)
		assertEventuallyOpenConnections(t, reader, 0, 0)
		require.Eventually(t, func() bool {
			return serverSockets.Load() == 0
		}, 3*time.Second, 10*time.Millisecond)
	})

	t.Run("server closes idle connection", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
		reader, mp := newOpenConnectionsMeterProvider()

		ts, serverSockets := newConnCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		tr := NewTransport(&http.Transport{}, WithConnectionTracking(), WithMeterProvider(mp))
		client := &http.Client{Transport: tr}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())

		assertEventuallyOpenConnections(t, reader, 0, 1)
		ts.CloseClientConnections()
		assertEventuallyOpenConnections(t, reader, 0, 0)
		require.Eventually(t, func() bool {
			return serverSockets.Load() == 0
		}, 3*time.Second, 10*time.Millisecond)
	})
}

func TestTransportOpenConnectionsFailedDialAndTLS(t *testing.T) {
	t.Run("filtered request preserves legacy dial error", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
		reader, mp := newOpenConnectionsMeterProvider()
		dialErr := errors.New("dial rejected")
		base := &http.Transport{
			Dial: func(string, string) (net.Conn, error) { return nil, dialErr }, //nolint:staticcheck // Exercise the legacy Dial fallback.
		}
		tr := NewTransport(base, WithConnectionTracking(), WithMeterProvider(mp),
			WithFilter(func(*http.Request) bool { return false }))
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com", http.NoBody)
		require.NoError(t, err)
		resp, err := tr.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.ErrorIs(t, err, dialErr)
		_, _, found := openConnectionCounts(t, reader)
		assert.False(t, found)
	})

	t.Run("failed dial records nothing", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
		reader, mp := newOpenConnectionsMeterProvider()

		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		closedAddr := ln.Addr().String()
		require.NoError(t, ln.Close())

		tr := NewTransport(&http.Transport{}, WithConnectionTracking(), WithMeterProvider(mp))
		client := &http.Client{Transport: tr}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+closedAddr, http.NoBody)
		require.NoError(t, err)
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.Error(t, err)

		_, _, found := openConnectionCounts(t, reader)
		assert.False(t, found)
	})

	t.Run("failed TLS handshake records nothing", func(t *testing.T) {
		t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
		reader, mp := newOpenConnectionsMeterProvider()

		ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		ts.Config.ErrorLog = log.New(io.Discard, "", 0)
		ts.StartTLS()
		defer ts.Close()

		// Default transport does not trust httptest's self-signed certificate.
		tr := NewTransport(&http.Transport{}, WithConnectionTracking(), WithMeterProvider(mp))
		client := &http.Client{Transport: tr}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.Error(t, err)

		_, _, found := openConnectionCounts(t, reader)
		assert.False(t, found)
	})
}

func TestTransportOpenConnectionsCanceledRequest(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	ts, serverSockets := newConnCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))

	tr := NewTransport(&http.Transport{}, WithConnectionTracking(), WithMeterProvider(mp))
	client := &http.Client{Transport: tr}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	defer releaseOnce.Do(func() { close(release) })
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)

	errCh := make(chan error, 1)
	go func() {
		resp, doErr := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		errCh <- doErr
	}()

	waitOrFail(t, started, &releaseOnce, release, "timed out waiting for server handler")
	assertEventuallyOpenConnections(t, reader, 1, 0)
	cancel()
	select {
	case doErr := <-errCh:
		require.ErrorIs(t, doErr, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for canceled request")
	}

	client.CloseIdleConnections()
	assertEventuallyOpenConnections(t, reader, 0, 0)
	require.Eventually(t, func() bool {
		return serverSockets.Load() == 0
	}, 3*time.Second, 10*time.Millisecond)
}

func TestTransportOpenConnectionsUnusedSuccessfulDial(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	ts, serverSockets := newConnCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	dialEntered := make(chan struct{})
	releaseDial := make(chan struct{})
	var releaseDialOnce sync.Once
	defer releaseDialOnce.Do(func() { close(releaseDial) })
	var dialCount atomic.Int64
	base := &http.Transport{
		DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
			dialCount.Add(1)
			close(dialEntered)
			<-releaseDial
			var d net.Dialer
			return d.DialContext(t.Context(), network, addr)
		},
	}
	client := &http.Client{Transport: NewTransport(base, WithConnectionTracking(), WithMeterProvider(mp))}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)

	errCh := make(chan error, 1)
	go func() {
		resp, doErr := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		errCh <- doErr
	}()

	waitOrFail(t, dialEntered, &releaseDialOnce, releaseDial, "timed out waiting for dial start")
	cancel()
	select {
	case doErr := <-errCh:
		require.ErrorIs(t, doErr, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for canceled dial request")
	}

	releaseDialOnce.Do(func() { close(releaseDial) })
	// Unused successful direct HTTP dial is pooled as idle by net/http.
	assertEventuallyOpenConnections(t, reader, 0, 1)
	require.Eventually(t, func() bool {
		return serverSockets.Load() == 1
	}, 3*time.Second, 10*time.Millisecond)

	var reused, wasIdle atomic.Bool
	ctx2 := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			reused.Store(info.Reused)
			wasIdle.Store(info.WasIdle)
		},
	})
	req2, err := http.NewRequestWithContext(ctx2, http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)
	resp2, err := client.Do(req2)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp2.Body)
	require.NoError(t, resp2.Body.Close())

	assert.Equal(t, int64(1), dialCount.Load())
	assert.True(t, reused.Load())
	assert.True(t, wasIdle.Load())
	assertEventuallyOpenConnections(t, reader, 0, 1)

	client.CloseIdleConnections()
	assertEventuallyOpenConnections(t, reader, 0, 0)
}

func TestTransportOpenConnectionsHTTP2Multiplexing(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	t.Setenv("OTEL_GO_X_HTTP_METRIC_ATTRIBUTES_OPTIN", "url.scheme")
	reader, mp := newOpenConnectionsMeterProvider()

	const numReqs = 5
	arrived := make(chan struct{}, numReqs)
	release := make(chan struct{})
	var releaseOnce sync.Once

	var openSockets atomic.Int64
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/warmup" {
			arrived <- struct{}{}
			<-release
		}
		if r.URL.Path == "/empty" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = w.Write([]byte("h2-ok"))
	}))
	ts.EnableHTTP2 = true
	ts.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			openSockets.Add(1)
		case http.StateClosed, http.StateHijacked:
			openSockets.Add(-1)
		}
	}
	ts.StartTLS()
	defer ts.Close()
	defer releaseOnce.Do(func() { close(release) })

	base := ts.Client().Transport.(*http.Transport)
	tr := NewTransport(base, WithConnectionTracking(), WithMeterProvider(mp))
	client := &http.Client{Transport: tr}

	warmReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/warmup", http.NoBody)
	require.NoError(t, err)
	warmResp, err := client.Do(warmReq)
	require.NoError(t, err)
	require.Equal(t, "HTTP/2.0", warmResp.Proto)
	_, err = io.Copy(io.Discard, warmResp.Body)
	require.NoError(t, err)
	require.NoError(t, warmResp.Body.Close())
	assertEventuallyOpenConnections(t, reader, 0, 1)
	assert.Equal(t, int64(1), openSockets.Load())

	var wg sync.WaitGroup
	protos := make([]string, numReqs)
	for i := range numReqs {
		wg.Go(func() {
			path := "/data"
			if i == 0 {
				path = "/empty"
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+path, http.NoBody)
			if !assert.NoError(t, err) {
				return
			}
			resp, err := client.Do(req)
			if !assert.NoError(t, err) {
				return
			}
			protos[i] = resp.Proto
			_, _ = io.Copy(io.Discard, resp.Body)
			assert.NoError(t, resp.Body.Close())
		})
	}

	for range numReqs {
		waitOrFail(t, arrived, &releaseOnce, release, "timed out waiting for HTTP/2 stream")
	}
	active, idle, found := openConnectionCounts(t, reader)
	require.True(t, found)
	assert.Equal(t, int64(1), active)
	assert.Equal(t, int64(0), idle)
	assert.Equal(t, int64(1), openSockets.Load())

	releaseOnce.Do(func() { close(release) })
	wg.Wait()

	for _, p := range protos {
		assert.Equal(t, "HTTP/2.0", p)
	}
	assertEventuallyOpenConnections(t, reader, 0, 1)

	for _, dp := range openConnectionDataPoints(t, reader) {
		proto, ok := dp.Attributes.Value(semconv.NetworkProtocolVersionKey)
		require.True(t, ok)
		assert.Equal(t, "2", proto.AsString())
		scheme, ok := dp.Attributes.Value(semconv.URLSchemeKey)
		require.True(t, ok)
		assert.Equal(t, "https", scheme.AsString())
	}

	ts.CloseClientConnections()
	assertEventuallyOpenConnections(t, reader, 0, 0)
}

func TestTransportOpenConnectionsHTTP2ContextReuse(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()

	client := &http.Client{Transport: NewTransport(ts.Client().Transport, WithConnectionTracking(), WithMeterProvider(mp))}

	// First request completes and closes.
	req1, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)
	resp1, err := client.Do(req1)
	require.NoError(t, err)
	require.Equal(t, "HTTP/2.0", resp1.Proto)
	_, err = io.Copy(io.Discard, resp1.Body)
	require.NoError(t, err)
	require.NoError(t, resp1.Body.Close())
	assertEventuallyOpenConnections(t, reader, 0, 1)

	// Reusing resp1.Request.Context() must not re-fire the completed tracker's GotConn.
	req2, err := http.NewRequestWithContext(resp1.Request.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)
	resp2, err := client.Do(req2)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp2.Body)
	require.NoError(t, err)
	require.NoError(t, resp2.Body.Close())
	assertEventuallyOpenConnections(t, reader, 0, 1)

	// Reusing resp2.Request.Context() while resp3 body is still open.
	req3, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)
	resp3, err := client.Do(req3)
	require.NoError(t, err)
	req4, err := http.NewRequestWithContext(resp3.Request.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)
	resp4, err := client.Do(req4)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp4.Body)
	require.NoError(t, resp4.Body.Close())
	assertEventuallyOpenConnections(t, reader, 1, 0)
	_, _ = io.Copy(io.Discard, resp3.Body)
	require.NoError(t, resp3.Body.Close())
	assertEventuallyOpenConnections(t, reader, 0, 1)

	client.CloseIdleConnections()
	assertEventuallyOpenConnections(t, reader, 0, 0)
}

func TestTransportOpenConnectionsHTTP2CancelBeforeBodyAccess(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	for _, path := range []string{"/active", "/filtered"} {
		t.Run(path[1:], func(t *testing.T) {
			reader, mp := newOpenConnectionsMeterProvider()
			ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/warm" {
					return
				}
				w.WriteHeader(http.StatusOK)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				<-r.Context().Done()
			}))
			ts.EnableHTTP2 = true
			ts.StartTLS()
			defer ts.Close()
			client := &http.Client{Transport: NewTransport(
				ts.Client().Transport,
				WithConnectionTracking(),
				WithMeterProvider(mp),
				WithFilter(func(r *http.Request) bool { return r.URL.Path != "/filtered" }),
			)}
			defer client.CloseIdleConnections()
			warmReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/warm", http.NoBody)
			require.NoError(t, err)
			warm, err := client.Do(warmReq)
			require.NoError(t, err)
			require.NoError(t, warm.Body.Close())
			assertEventuallyOpenConnections(t, reader, 0, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+path, http.NoBody)
			require.NoError(t, err)
			resp, err := client.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			require.Equal(t, 2, resp.ProtoMajor)
			if path == "/filtered" {
				assertEventuallyOpenConnections(t, reader, 0, 0)
			} else {
				assertEventuallyOpenConnections(t, reader, 1, 0)
			}
			cancel()
			assertEventuallyOpenConnections(t, reader, 0, 1)
		})
	}
}

func TestTransportOpenConnectionsHTTP2TerminalReadErrorReleases(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	started := make(chan struct{})
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("head"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(started)
		<-r.Context().Done()
	}))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()

	client := &http.Client{Transport: NewTransport(ts.Client().Transport, WithConnectionTracking(), WithMeterProvider(mp))}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.Equal(t, "HTTP/2.0", resp.Proto)

	waitOrFail(t, started, nil, nil, "timed out waiting for flushed response")
	assertEventuallyOpenConnections(t, reader, 1, 0)

	cancel()
	_, readErr := io.ReadAll(resp.Body)
	require.Error(t, readErr)
	// Must release to idle on terminal read error even before resp.Body.Close().
	assertEventuallyOpenConnections(t, reader, 0, 1)

	require.NoError(t, resp.Body.Close())
	assertEventuallyOpenConnections(t, reader, 0, 1)

	client.CloseIdleConnections()
	assertEventuallyOpenConnections(t, reader, 0, 0)
}

func TestTransportOpenConnectionsH2C(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	const numReqs = 4
	arrived := make(chan struct{}, numReqs)
	release := make(chan struct{})
	var releaseOnce sync.Once

	srvProtos := &http.Protocols{}
	srvProtos.SetUnencryptedHTTP2(true)
	var openSockets atomic.Int64
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/warmup" {
			arrived <- struct{}{}
			<-release
		}
		_, _ = w.Write([]byte("h2c-ok"))
	}))
	ts.Config.Protocols = srvProtos
	ts.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			openSockets.Add(1)
		case http.StateClosed, http.StateHijacked:
			openSockets.Add(-1)
		}
	}
	ts.Start()
	defer ts.Close()
	defer releaseOnce.Do(func() { close(release) })

	cliProtos := &http.Protocols{}
	cliProtos.SetUnencryptedHTTP2(true)
	client := &http.Client{Transport: NewTransport(&http.Transport{Protocols: cliProtos}, WithConnectionTracking(), WithMeterProvider(mp))}

	warmReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/warmup", http.NoBody)
	require.NoError(t, err)
	warmResp, err := client.Do(warmReq)
	require.NoError(t, err)
	require.Equal(t, "HTTP/2.0", warmResp.Proto)
	_, err = io.Copy(io.Discard, warmResp.Body)
	require.NoError(t, err)
	require.NoError(t, warmResp.Body.Close())
	assertEventuallyOpenConnections(t, reader, 0, 1)

	var wg sync.WaitGroup
	for range numReqs {
		wg.Go(func() {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/data", http.NoBody)
			if !assert.NoError(t, err) {
				return
			}
			resp, err := client.Do(req)
			if !assert.NoError(t, err) {
				return
			}
			assert.Equal(t, "HTTP/2.0", resp.Proto)
			_, _ = io.Copy(io.Discard, resp.Body)
			assert.NoError(t, resp.Body.Close())
		})
	}
	for range numReqs {
		waitOrFail(t, arrived, &releaseOnce, release, "timed out waiting for h2c stream")
	}
	active, idle, found := openConnectionCounts(t, reader)
	require.True(t, found)
	assert.Equal(t, int64(1), active)
	assert.Equal(t, int64(0), idle)
	assert.Equal(t, int64(1), openSockets.Load())

	releaseOnce.Do(func() { close(release) })
	wg.Wait()
	assertEventuallyOpenConnections(t, reader, 0, 1)

	for _, dp := range openConnectionDataPoints(t, reader) {
		proto, ok := dp.Attributes.Value(semconv.NetworkProtocolVersionKey)
		require.True(t, ok)
		assert.Equal(t, "2", proto.AsString())
	}

	client.CloseIdleConnections()
	assertEventuallyOpenConnections(t, reader, 0, 0)
}

func TestTransportOpenConnectionsZeroValuePreservesAutoHTTP2(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()

	caPool := ts.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs

	t.Run("fresh zero-value transport", func(t *testing.T) {
		base := &http.Transport{}
		tr := NewTransport(base, WithConnectionTracking(), WithMeterProvider(mp))
		cloned := tr.(*openConnectionsTransport).rt.(*http.Transport)
		require.NotNil(t, cloned.TLSClientConfig)
		cloned.TLSClientConfig.RootCAs = caPool

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := (&http.Client{Transport: tr}).Do(req)
		require.NoError(t, err)
		require.Equal(t, "HTTP/2.0", resp.Proto)
		require.NoError(t, resp.Body.Close())

		assertEventuallyOpenConnections(t, reader, 0, 1)
		tr.(*openConnectionsTransport).CloseIdleConnections()
		assertEventuallyOpenConnections(t, reader, 0, 0)
	})

	t.Run("previously used zero-value transport", func(t *testing.T) {
		base := &http.Transport{}
		warmReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		// Perform a real request so base initializes HTTP/2 defaults naturally;
		// clone only for RootCAs on the control request.
		warmBase := base.Clone()
		warmBase.TLSClientConfig = &tls.Config{RootCAs: caPool}
		warmResp, err := (&http.Client{Transport: warmBase}).Do(warmReq)
		require.NoError(t, err)
		require.NoError(t, warmResp.Body.Close())

		// Now exercise base itself against a plain HTTP endpoint before wrapping.
		plainTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer plainTS.Close()
		plainReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, plainTS.URL, http.NoBody)
		require.NoError(t, err)
		plainResp, err := (&http.Client{Transport: base}).Do(plainReq)
		require.NoError(t, err)
		require.NoError(t, plainResp.Body.Close())

		tr := NewTransport(base, WithConnectionTracking(), WithMeterProvider(mp))
		cloned := tr.(*openConnectionsTransport).rt.(*http.Transport)
		require.NotNil(t, cloned.TLSClientConfig)
		cloned.TLSClientConfig.RootCAs = caPool

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := (&http.Client{Transport: tr}).Do(req)
		require.NoError(t, err)
		require.Equal(t, "HTTP/2.0", resp.Proto)
		require.NoError(t, resp.Body.Close())

		tr.(*openConnectionsTransport).CloseIdleConnections()
	})

	t.Run("explicit Protocols with empty non-nil TLSNextProto falls back without stub error", func(t *testing.T) {
		fallbackReader, fallbackMP := newOpenConnectionsMeterProvider()
		protos := &http.Protocols{}
		protos.SetHTTP1(true)
		protos.SetHTTP2(true)

		control := &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: caPool},
			Protocols:       protos,
			TLSNextProto:    make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
		}
		ctrlReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		ctrlResp, err := (&http.Client{Transport: control}).Do(ctrlReq)
		require.NoError(t, err)
		require.Equal(t, "HTTP/2.0", ctrlResp.Proto)
		require.NoError(t, ctrlResp.Body.Close())
		control.CloseIdleConnections()

		base := &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: caPool},
			Protocols:       protos,
			TLSNextProto:    make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
		}
		tr := NewTransport(base, WithConnectionTracking(), WithMeterProvider(fallbackMP))
		_, exposesCloseIdle := tr.(interface{ CloseIdleConnections() })
		assert.False(t, exposesCloseIdle, "fallback transport must not expose CloseIdleConnections")

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := (&http.Client{Transport: tr}).Do(req)
		require.NoError(t, err)
		require.Equal(t, "HTTP/2.0", resp.Proto)
		require.NoError(t, resp.Body.Close())

		_, _, found := openConnectionCounts(t, fallbackReader)
		assert.False(t, found, "fallback transport must skip connection tracking")
		base.CloseIdleConnections()
	})

	t.Run("custom TLSClientConfig without ForceAttemptHTTP2 stays HTTP/1.1", func(t *testing.T) {
		base := &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: caPool},
		}
		tr := NewTransport(base, WithConnectionTracking(), WithMeterProvider(mp))
		cloned := tr.(*openConnectionsTransport).rt.(*http.Transport)
		assert.False(t, cloned.ForceAttemptHTTP2)

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := (&http.Client{Transport: tr}).Do(req)
		require.NoError(t, err)
		require.Equal(t, "HTTP/1.1", resp.Proto)
		require.NoError(t, resp.Body.Close())
		tr.(*openConnectionsTransport).CloseIdleConnections()
	})
}

func TestTransportOpenConnectionsTraceChainingAndCustomDialTLS(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")

	t.Run("DialTLSContext preserves HTTP/2, TLS state, and callbacks", func(t *testing.T) {
		reader, mp := newOpenConnectionsMeterProvider()
		ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		ts.EnableHTTP2 = true
		ts.StartTLS()
		defer ts.Close()

		var dialTLSCalled, optionTraceCalled, reqTraceCalled atomic.Bool
		var handshakeDone atomic.Int64
		base := ts.Client().Transport.(*http.Transport).Clone()
		origTLS := base.TLSClientConfig
		base.ForceAttemptHTTP2 = true
		base.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialTLSCalled.Store(true)
			var d tls.Dialer
			d.Config = origTLS
			return d.DialContext(ctx, network, addr)
		}

		tr := NewTransport(
			base,
			WithConnectionTracking(), WithMeterProvider(mp),
			WithClientTrace(func(context.Context) *httptrace.ClientTrace {
				return &httptrace.ClientTrace{
					GotConn: func(httptrace.GotConnInfo) { optionTraceCalled.Store(true) },
				}
			}),
		)

		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn:          func(httptrace.GotConnInfo) { reqTraceCalled.Store(true) },
			TLSHandshakeDone: func(tls.ConnectionState, error) { handshakeDone.Add(1) },
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := (&http.Client{Transport: tr}).Do(req)
		require.NoError(t, err)
		assert.Equal(t, "HTTP/2.0", resp.Proto)
		require.NotNil(t, resp.TLS)
		require.NoError(t, resp.Body.Close())

		assert.True(t, dialTLSCalled.Load())
		assert.True(t, optionTraceCalled.Load())
		assert.True(t, reqTraceCalled.Load())
		assert.Equal(t, int64(1), handshakeDone.Load())
		// Custom DialTLSContext connections are left untouched and uncounted.
		_, _, found := openConnectionCounts(t, reader)
		assert.False(t, found)
	})

	t.Run("legacy DialTLS preserves HTTP/1.1 TLS state and suppresses failed handshake", func(t *testing.T) {
		reader, mp := newOpenConnectionsMeterProvider()
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		ts.Config.ErrorLog = log.New(io.Discard, "", 0)
		defer ts.Close()

		var handshakeDone atomic.Int64
		base := &http.Transport{
			//nolint:staticcheck // intentionally testing deprecated DialTLS preservation
			DialTLS: func(network, addr string) (net.Conn, error) {
				var d net.Dialer
				raw, err := d.DialContext(t.Context(), network, addr)
				if err != nil {
					return nil, err
				}
				return tls.Client(raw, &tls.Config{ServerName: "127.0.0.1"}), nil
			},
		}
		tr := NewTransport(base, WithConnectionTracking(), WithMeterProvider(mp))
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			TLSHandshakeDone: func(tls.ConnectionState, error) { handshakeDone.Add(1) },
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := (&http.Client{Transport: tr}).Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.Error(t, err)
		assert.Equal(t, int64(1), handshakeDone.Load())
		_, _, found := openConnectionCounts(t, reader)
		assert.False(t, found)
	})

	t.Run("custom TLSNextProto handler receives concrete *tls.Conn", func(t *testing.T) {
		_, mp := newOpenConnectionsMeterProvider()
		ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		ts.EnableHTTP2 = true
		ts.StartTLS()
		defer ts.Close()

		var customCalled atomic.Bool
		origTLS := ts.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		origTLS.NextProtos = []string{"h2"}
		base := &http.Transport{
			DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				var d tls.Dialer
				d.Config = origTLS
				return d.DialContext(ctx, network, addr)
			},
			TLSNextProto: map[string]func(authority string, c *tls.Conn) http.RoundTripper{
				"h2": func(_ string, c *tls.Conn) http.RoundTripper {
					customCalled.Store(c != nil)
					return roundTripperFunc(func(*http.Request) (*http.Response, error) {
						return &http.Response{StatusCode: http.StatusTeapot, Body: http.NoBody, Proto: "HTTP/2.0"}, nil
					})
				},
			},
		}
		tr := NewTransport(base, WithConnectionTracking(), WithMeterProvider(mp))
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := (&http.Client{Transport: tr}).Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusTeapot, resp.StatusCode)
		require.NoError(t, resp.Body.Close())
		assert.True(t, customCalled.Load())
	})
}

func TestTransportOpenConnectionsRegisteredProtocol(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")

	t.Run("non-HTTP scheme routes to original transport", func(t *testing.T) {
		reader, mp := newOpenConnectionsMeterProvider()
		var handlerHits atomic.Int64
		base := &http.Transport{}
		base.RegisterProtocol("example", roundTripperFunc(func(*http.Request) (*http.Response, error) {
			handlerHits.Add(1)
			return &http.Response{StatusCode: http.StatusCreated, Body: http.NoBody}, nil
		}))
		tr := NewTransport(base, WithConnectionTracking(), WithMeterProvider(mp))
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "example://service/path", http.NoBody)
		require.NoError(t, err)
		resp, err := (&http.Client{Transport: tr}).Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusCreated, resp.StatusCode)
		assert.Equal(t, int64(1), handlerHits.Load())
		require.NoError(t, resp.Body.Close())

		_, _, found := openConnectionCounts(t, reader)
		assert.False(t, found)
	})

	t.Run("metric environment alone preserves http and https registrations", func(t *testing.T) {
		var netHits atomic.Int64
		httpTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			netHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer httpTS.Close()

		httpsTS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			netHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer httpsTS.Close()

		for _, tc := range []struct {
			name   string
			scheme string
			url    string
			base   func() *http.Transport
		}{
			{
				name:   "http",
				scheme: "http",
				url:    httpTS.URL,
				base:   func() *http.Transport { return &http.Transport{} },
			},
			{
				name:   "https",
				scheme: "https",
				url:    httpsTS.URL,
				base:   func() *http.Transport { return httpsTS.Client().Transport.(*http.Transport).Clone() },
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				netHits.Store(0)
				_, mp := newOpenConnectionsMeterProvider()
				base := tc.base()
				base.RegisterProtocol(tc.scheme, roundTripperFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusCreated, Body: http.NoBody}, nil
				}))

				// Control transport without otelhttp hits the registered handler.
				ctrlReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.url, http.NoBody)
				require.NoError(t, err)
				ctrlResp, err := (&http.Client{Transport: base}).Do(ctrlReq)
				require.NoError(t, err)
				assert.Equal(t, http.StatusCreated, ctrlResp.StatusCode)
				assert.Equal(t, int64(0), netHits.Load())
				require.NoError(t, ctrlResp.Body.Close())

				// Enabling the metric globally must not bypass registered handlers.
				tr := NewTransport(base, WithMeterProvider(mp))
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.url, http.NoBody)
				require.NoError(t, err)
				resp, err := (&http.Client{Transport: tr}).Do(req)
				require.NoError(t, err)
				assert.Equal(t, http.StatusCreated, resp.StatusCode)
				assert.Equal(t, int64(0), netHits.Load())
				require.NoError(t, resp.Body.Close())
				assert.IsType(t, &transport{}, tr)
			})
		}
	})
}

func TestTransportOpenConnectionsSharedProxyRebind(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	var currentTarget atomic.Value
	var insideTarget atomic.Value
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	proxyURL, err := url.Parse("http://" + ln.Addr().String())
	require.NoError(t, err)

	var srvConns atomic.Int64
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			srvConns.Add(1)
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				br := bufio.NewReader(c)
				for {
					req, readErr := http.ReadRequest(br)
					if readErr != nil {
						return
					}
					_, _ = io.Copy(io.Discard, req.Body)
					_ = req.Body.Close()
					currentTarget.Store(req.Host)
					var rm metricdata.ResourceMetrics
					if collectErr := reader.Collect(t.Context(), &rm); collectErr == nil {
						for _, sm := range rm.ScopeMetrics {
							for _, m := range sm.Metrics {
								if m.Name != "http.client.open_connections" {
									continue
								}
								if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
									for _, dp := range sum.DataPoints {
										st, _ := dp.Attributes.Value(semconv.HTTPConnectionStateKey)
										if st.AsString() == "active" && dp.Value == 1 {
											addr, _ := dp.Attributes.Value(semconv.ServerAddressKey)
											port, _ := dp.Attributes.Value(semconv.ServerPortKey)
											insideTarget.Store(addr.AsString() + ":" + strconv.FormatInt(port.AsInt64(), 10))
										}
									}
								}
							}
						}
					}
					_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
				}
			}(conn)
		}
	}()

	base := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	client := &http.Client{Transport: NewTransport(base, WithConnectionTracking(), WithMeterProvider(mp))}

	for _, target := range []string{"http://a.example:1234/", "http://b.example:5678/"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())
		u, _ := url.Parse(target)
		assert.Equal(t, u.Host, currentTarget.Load())
		assert.Equal(t, u.Host, insideTarget.Load())
		assertEventuallyOpenConnections(t, reader, 0, 1)
	}
	assert.Equal(t, int64(1), srvConns.Load(), "proxy must reuse one socket across targets")

	// Verify old idle point for A is 0 and idle point for B is 1.
	for _, dp := range openConnectionDataPoints(t, reader) {
		st, _ := dp.Attributes.Value(semconv.HTTPConnectionStateKey)
		addr, _ := dp.Attributes.Value(semconv.ServerAddressKey)
		if st.AsString() == "idle" && addr.AsString() == "a.example" {
			assert.Equal(t, int64(0), dp.Value)
		}
		if st.AsString() == "idle" && addr.AsString() == "b.example" {
			assert.Equal(t, int64(1), dp.Value)
		}
	}

	client.CloseIdleConnections()
	assertEventuallyOpenConnections(t, reader, 0, 0)
}

func TestTransportOpenConnectionsChangedHostOverride(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	var insideAddr atomic.Value
	ts, serverSockets := newConnCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for _, dp := range openConnectionDataPoints(t, reader) {
			st, _ := dp.Attributes.Value(semconv.HTTPConnectionStateKey)
			if st.AsString() == "active" && dp.Value == 1 {
				addr, _ := dp.Attributes.Value(semconv.ServerAddressKey)
				port, _ := dp.Attributes.Value(semconv.ServerPortKey)
				insideAddr.Store(addr.AsString() + ":" + strconv.FormatInt(port.AsInt64(), 10))
			}
		}
		w.WriteHeader(http.StatusOK)
	}))

	client := &http.Client{Transport: NewTransport(&http.Transport{}, WithConnectionTracking(), WithMeterProvider(mp))}
	for _, host := range []string{"a.example:1111", "b.example:2222"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		req.Host = host
		resp, err := client.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, host, insideAddr.Load())
		assertEventuallyOpenConnections(t, reader, 0, 1)
	}
	assert.Equal(t, int64(1), serverSockets.Load())
	client.CloseIdleConnections()
	assertEventuallyOpenConnections(t, reader, 0, 0)
}

func TestTransportOpenConnectionsFilteredTraffic(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	var insideActive, insideIdle atomic.Int64
	ts, serverSockets := newConnCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/filtered" {
			a, i, _ := openConnectionCounts(t, reader)
			insideActive.Store(a)
			insideIdle.Store(i)
		}
		w.WriteHeader(http.StatusOK)
	}))

	tr := NewTransport(
		&http.Transport{},
		WithConnectionTracking(), WithMeterProvider(mp),
		WithFilter(func(r *http.Request) bool { return r.URL.Path != "/filtered" }),
	)
	client := &http.Client{Transport: tr}

	// Filtered fresh dial must record nothing.
	req0, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/filtered", http.NoBody)
	require.NoError(t, err)
	resp0, err := client.Do(req0)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp0.Body)
	require.NoError(t, resp0.Body.Close())
	_, _, found := openConnectionCounts(t, reader)
	assert.False(t, found)

	// Normal request establishes a counted socket, then moves it idle.
	client.CloseIdleConnections()
	req1, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/normal", http.NoBody)
	require.NoError(t, err)
	resp1, err := client.Do(req1)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp1.Body)
	require.NoError(t, resp1.Body.Close())
	assertEventuallyOpenConnections(t, reader, 0, 1)

	// Filtered request reusing the idle socket withdraws it while in use and
	// restores it to idle afterward.
	req2, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/filtered", http.NoBody)
	require.NoError(t, err)
	resp2, err := client.Do(req2)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp2.Body)
	require.NoError(t, resp2.Body.Close())
	assert.Equal(t, int64(0), insideActive.Load())
	assert.Equal(t, int64(0), insideIdle.Load())
	assert.Equal(t, int64(1), serverSockets.Load())
	assertEventuallyOpenConnections(t, reader, 0, 1)

	client.CloseIdleConnections()
	assertEventuallyOpenConnections(t, reader, 0, 0)
}

func TestTransportOpenConnectionsNonHTTPTransport(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader := sdkmetric.NewManualReader()
	var createdOpenConns atomic.Bool
	baseMP := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	mp := &instrumentSpyMeterProvider{
		MeterProvider: baseMP,
		onCounter: func(name string) {
			if name == "http.client.open_connections" {
				createdOpenConns.Store(true)
			}
		},
	}

	tr := NewTransport(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       http.NoBody,
		}, nil
	}), WithConnectionTracking(), WithMeterProvider(mp))

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com", http.NoBody)
	require.NoError(t, err)
	resp, err := tr.RoundTrip(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	assert.False(t, createdOpenConns.Load(), "instrument must not be created for non-*http.Transport base")
	_, _, found := openConnectionCounts(t, reader)
	assert.False(t, found)
}

func TestTransportOpenConnectionsPreservesDisabledHTTP2(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	_, mp := newOpenConnectionsMeterProvider()

	base := &http.Transport{
		TLSNextProto: make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
	}
	tr := NewTransport(base, WithConnectionTracking(), WithMeterProvider(mp))
	wrapped := tr.(*openConnectionsTransport).rt.(*http.Transport)
	assert.NotNil(t, wrapped.TLSNextProto)
	assert.False(t, wrapped.ForceAttemptHTTP2)
}

func TestTransportOpenConnectionsConcurrentHTTP1(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	const numReqs = 4
	arrived := make(chan struct{}, numReqs)
	release := make(chan struct{})
	var releaseOnce sync.Once
	ts, serverSockets := newConnCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer releaseOnce.Do(func() { close(release) })

	tr := NewTransport(&http.Transport{MaxIdleConnsPerHost: numReqs}, WithConnectionTracking(), WithMeterProvider(mp))
	client := &http.Client{Transport: tr}

	var wg sync.WaitGroup
	for range numReqs {
		wg.Go(func() {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
			if !assert.NoError(t, err) {
				return
			}
			resp, err := client.Do(req)
			if !assert.NoError(t, err) {
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			assert.NoError(t, resp.Body.Close())
		})
	}

	for range numReqs {
		waitOrFail(t, arrived, &releaseOnce, release, "timed out waiting for HTTP/1 request")
	}
	assertEventuallyOpenConnections(t, reader, numReqs, 0)
	assert.Equal(t, int64(numReqs), serverSockets.Load())

	releaseOnce.Do(func() { close(release) })
	wg.Wait()

	assertEventuallyOpenConnections(t, reader, 0, numReqs)
	client.CloseIdleConnections()
	assertEventuallyOpenConnections(t, reader, 0, 0)
	require.Eventually(t, func() bool {
		return serverSockets.Load() == 0
	}, 3*time.Second, 10*time.Millisecond)
}

func TestTrackedConnStateMachine(t *testing.T) {
	newConn := func(t *testing.T) (*trackedConn, *sdkmetric.ManualReader) {
		t.Helper()
		reader, mp := newOpenConnectionsMeterProvider()
		sc := otelsemconv.NewHTTPClient(mp.Meter("test"), otelsemconv.HTTPClientOptions{
			RecordOpenConnections: true,
		})
		c1, c2 := net.Pipe()
		t.Cleanup(func() { _ = c2.Close() })
		tc := newTrackedConn(c1, newOpenConnectionsTracker(sc, &http.Transport{}))
		return tc, reader
	}
	snap := otelsemconv.OpenConnectionsSnapshot{Host: "example.com", Port: 80, HasPort: true, Scheme: "http"}
	snapB := otelsemconv.OpenConnectionsSnapshot{Host: "other.example", Port: 8080, HasPort: true, Scheme: "http"}

	assertHost := func(t *testing.T, reader *sdkmetric.ManualReader, host string) {
		t.Helper()
		for _, dp := range openConnectionDataPoints(t, reader) {
			if dp.Value != 0 {
				addr, _ := dp.Attributes.Value(semconv.ServerAddressKey)
				assert.Equal(t, host, addr.AsString())
			}
		}
	}

	t.Run("HTTP/2 reuse restores idle under the new host only after the last stream ends", func(t *testing.T) {
		tc, reader := newConn(t)
		defer tc.Close()
		h2 := connProtocol{version: "2", isHTTP2: true}
		require.Equal(t, leaseActive, tc.onGotConn(snap, h2))
		tc.onH2StreamDone()
		bad := snapB
		bad.HasPort = false
		require.Equal(t, leaseFiltered, tc.onGotConn(bad, h2))
		require.Equal(t, leaseFiltered, tc.onGotConn(bad, h2))
		assertEventuallyOpenConnections(t, reader, 0, 0)

		require.Equal(t, leaseActive, tc.onGotConn(snapB, h2))
		assertEventuallyOpenConnections(t, reader, 1, 0)
		tc.onH2StreamDone()
		tc.onFilteredH2StreamDone()
		assertEventuallyOpenConnections(t, reader, 0, 0)
		tc.onFilteredH2StreamDone()
		assertEventuallyOpenConnections(t, reader, 0, 1)
		assertHost(t, reader, snapB.Host)
	})

	t.Run("HTTP/1 retry leaves a handed-off socket active for its new owner", func(t *testing.T) {
		tc, reader := newConn(t)
		defer tc.Close()
		first := newReqConnState(tc.tracker, snap, connProtocolHTTP1).clientTrace()
		second := newReqConnState(tc.tracker, snapB, connProtocolHTTP1).clientTrace()
		first.GotConn(httptrace.GotConnInfo{Conn: tc})
		second.GotConn(httptrace.GotConnInfo{Conn: tc})
		// The first request retries on an untracked socket after the handoff.
		first.GotConn(httptrace.GotConnInfo{Conn: tc.NetConn()})
		assertEventuallyOpenConnections(t, reader, 1, 0)
		assertHost(t, reader, snapB.Host)
		second.PutIdleConn(nil)
		assertEventuallyOpenConnections(t, reader, 0, 1)
	})

	t.Run("HTTP/1 rejected idle return does not restore a withdrawn socket", func(t *testing.T) {
		tc, reader := newConn(t)
		defer tc.Close()
		proto := connProtocol{version: "1.1"}
		bad := snap
		bad.HasPort = false
		tc.onDialEstablished(bad, proto)
		require.Equal(t, leaseNone, tc.onGotConn(bad, proto))
		_, _, found := openConnectionCounts(t, reader)
		assert.False(t, found)
		require.Equal(t, leaseActive, tc.onGotConn(snap, proto))
		tc.onPutIdleConn(nil)
		assertEventuallyOpenConnections(t, reader, 0, 1)

		trace := newReqConnState(tc.tracker, bad, connProtocolHTTP1).clientTrace()
		trace.GotConn(httptrace.GotConnInfo{Conn: tc})
		trace.PutIdleConn(errors.New("idle pool full"))
		assertEventuallyOpenConnections(t, reader, 0, 0)
	})

	t.Run("filtered HTTP/2 retry releases the old stream and ignores late acquisition", func(t *testing.T) {
		tc, reader := newConn(t)
		defer tc.Close()
		require.Equal(t, leaseActive, tc.onGotConn(snap, connProtocol{version: "2", isHTTP2: true}))
		tc.onH2StreamDone()
		state := newFilteredConnState(tc.tracker, connProtocolUnencryptedHTTP2)
		trace := state.clientTrace()
		trace.GotConn(httptrace.GotConnInfo{Conn: tc})
		assertEventuallyOpenConnections(t, reader, 0, 0)
		trace.GotConn(httptrace.GotConnInfo{Conn: tc.NetConn()})
		assertEventuallyOpenConnections(t, reader, 0, 1)
		state.sealAcquire()
		trace.GotConn(httptrace.GotConnInfo{Conn: tc})
		assert.False(t, state.hasH2())
		assertEventuallyOpenConnections(t, reader, 0, 1)
	})

	t.Run("unpublishable HTTP/1 successor arrives before PutIdleConn", func(t *testing.T) {
		tc, reader := newConn(t)
		proto := connProtocol{version: "1.1"}
		require.Equal(t, leaseActive, tc.onGotConn(snap, proto))
		bad := snapB
		bad.HasPort = false
		assert.Equal(t, leaseFiltered, tc.onGotConn(bad, proto))
		tc.onPutIdleConn(nil)
		active, idle, _ := openConnectionCounts(t, reader)
		assert.Zero(t, active)
		assert.Zero(t, idle)
		tc.onFilteredPutIdleConn(nil)
		assertEventuallyOpenConnections(t, reader, 0, 1)
		require.NoError(t, tc.Close())
	})

	t.Run("continuous publication reuses space for consumed deltas", func(t *testing.T) {
		const total = 1024
		var tc *trackedConn
		published := 0
		mp := &barrierMeterProvider{
			MeterProvider: sdkmetric.NewMeterProvider(),
			beforeAdd: func(incr int64) {
				published++
				if published < total {
					// Replace each consumed delta before the publisher can finish.
					tc.mu.Lock()
					tc.enqueueLocked(connMetricDelta{incr: -incr, opt: tc.activeOpt})
					tc.mu.Unlock()
				}
			},
		}
		sc := otelsemconv.NewHTTPClient(mp.Meter("test"), otelsemconv.HTTPClientOptions{
			RecordOpenConnections: true,
		})
		tc = newTrackedConn(&countingCloseConn{}, newOpenConnectionsTracker(sc, &http.Transport{}))
		tc.pubQueue = make([]connMetricDelta, 0, 2)
		initialCap := cap(tc.pubQueue)
		tc.onGotConn(snap, connProtocol{version: "1.1"})
		assert.Equal(t, total, published)
		assert.Empty(t, tc.pubQueue)
		assert.Equal(t, initialCap, cap(tc.pubQueue))
		require.NoError(t, tc.Close())
	})

	t.Run("serial HTTP/1 transitions retain the delta buffer", func(t *testing.T) {
		tc, _ := newConn(t)
		proto := connProtocol{version: "1.1"}
		tc.onGotConn(snap, proto)
		tc.onPutIdleConn(nil)
		require.GreaterOrEqual(t, cap(tc.pubQueue), 2)
		first := &tc.pubQueue[:2][0]
		tc.onGotConn(snap, proto)
		tc.onPutIdleConn(nil)
		require.GreaterOrEqual(t, cap(tc.pubQueue), 2)
		assert.Same(t, first, &tc.pubQueue[:2][0])
		require.NoError(t, tc.Close())
	})

	t.Run("close before GotConn emits nothing", func(t *testing.T) {
		tc, reader := newConn(t)
		require.NoError(t, tc.Close())
		require.NoError(t, tc.Close())
		_, _, found := openConnectionCounts(t, reader)
		assert.False(t, found)
	})

	t.Run("double and concurrent close emits single decrement and single physical close", func(t *testing.T) {
		reader, mp := newOpenConnectionsMeterProvider()
		sc := otelsemconv.NewHTTPClient(mp.Meter("test"), otelsemconv.HTTPClientOptions{
			RecordOpenConnections: true,
		})
		wantErr := errors.New("close boom")
		cc := &countingCloseConn{err: wantErr}
		tc := newTrackedConn(cc, newOpenConnectionsTracker(sc, &http.Transport{}))
		assert.Equal(t, leaseActive, tc.onGotConn(snap, connProtocol{version: "1.1"}))

		const n = 8
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() { errs[i] = tc.Close() })
		}
		wg.Wait()

		assert.Equal(t, int64(1), cc.closes.Load())
		for _, err := range errs {
			assert.ErrorIs(t, err, wantErr)
		}
		active, idle, _ := openConnectionCounts(t, reader)
		assert.Equal(t, int64(0), active)
		assert.Equal(t, int64(0), idle)
	})

	t.Run("publication ordering prevents negative active count under barrier", func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		baseMP := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		enteredAdd := make(chan struct{})
		releaseAdd := make(chan struct{})
		var releaseAddOnce sync.Once
		defer releaseAddOnce.Do(func() { close(releaseAdd) })
		var blockOnce sync.Once
		mp := &barrierMeterProvider{
			MeterProvider: baseMP,
			beforeAdd: func(incr int64) {
				if incr == 1 {
					blockOnce.Do(func() {
						close(enteredAdd)
						<-releaseAdd
					})
				}
			},
		}
		sc := otelsemconv.NewHTTPClient(mp.Meter("test"), otelsemconv.HTTPClientOptions{
			RecordOpenConnections: true,
		})
		c1, c2 := net.Pipe()
		t.Cleanup(func() { _ = c2.Close() })
		tc := newTrackedConn(c1, newOpenConnectionsTracker(sc, &http.Transport{}))

		gotDone := make(chan struct{})
		go func() {
			defer close(gotDone)
			tc.onGotConn(snap, connProtocol{version: "1.1"})
		}()

		waitOrFail(t, enteredAdd, &releaseAddOnce, releaseAdd, "timed out waiting for blocked Add(+1)")
		require.NoError(t, tc.Close())

		// Close queued -1 behind the blocked +1, so active must never read -1.
		active, idle, _ := openConnectionCounts(t, reader)
		assert.Equal(t, int64(0), active)
		assert.Equal(t, int64(0), idle)

		releaseAddOnce.Do(func() { close(releaseAdd) })
		waitOrFail(t, gotDone, nil, nil, "timed out waiting for onGotConn")

		active, idle, _ = openConnectionCounts(t, reader)
		assert.Equal(t, int64(0), active)
		assert.Equal(t, int64(0), idle)
	})

	t.Run("reordered PutIdleConn after reuse stays active and swaps target", func(t *testing.T) {
		tc, reader := newConn(t)
		tc.onGotConn(snap, connProtocol{version: "1.1"})
		tc.onGotConn(snapB, connProtocol{version: "1.1"})

		tc.onPutIdleConn(nil)
		active, idle, _ := openConnectionCounts(t, reader)
		assert.Equal(t, int64(1), active)
		assert.Equal(t, int64(0), idle)
		for _, dp := range openConnectionDataPoints(t, reader) {
			st, _ := dp.Attributes.Value(semconv.HTTPConnectionStateKey)
			addr, _ := dp.Attributes.Value(semconv.ServerAddressKey)
			if st.AsString() == "active" && addr.AsString() == "other.example" {
				assert.Equal(t, int64(1), dp.Value)
			}
			if st.AsString() == "active" && addr.AsString() == "example.com" {
				assert.Equal(t, int64(0), dp.Value)
			}
		}

		tc.onPutIdleConn(nil)
		active, idle, _ = openConnectionCounts(t, reader)
		assert.Equal(t, int64(0), active)
		assert.Equal(t, int64(1), idle)

		require.NoError(t, tc.Close())
		active, idle, _ = openConnectionCounts(t, reader)
		assert.Equal(t, int64(0), active)
		assert.Equal(t, int64(0), idle)
	})

	t.Run("PutIdleConn error keeps active until Close", func(t *testing.T) {
		tc, reader := newConn(t)
		tc.onGotConn(snap, connProtocol{version: "1.1"})
		tc.onPutIdleConn(errors.New("pool full"))

		active, idle, _ := openConnectionCounts(t, reader)
		assert.Equal(t, int64(1), active)
		assert.Equal(t, int64(0), idle)

		require.NoError(t, tc.Close())
		active, idle, _ = openConnectionCounts(t, reader)
		assert.Equal(t, int64(0), active)
		assert.Equal(t, int64(0), idle)
	})

	t.Run("h2 close while streams active ignores late release", func(t *testing.T) {
		tc, reader := newConn(t)
		tc.onGotConn(snap, connProtocol{version: "2", isHTTP2: true})
		tc.onGotConn(snap, connProtocol{version: "2", isHTTP2: true})
		require.NoError(t, tc.Close())
		tc.onH2StreamDone()
		tc.onH2StreamDone()

		active, idle, _ := openConnectionCounts(t, reader)
		assert.Equal(t, int64(0), active)
		assert.Equal(t, int64(0), idle)
	})

	t.Run("superseded retry releases H2 attempt immediately across protocol switch", func(t *testing.T) {
		tcH2, reader := newConn(t)
		c1, c2 := net.Pipe()
		t.Cleanup(func() { _ = c2.Close() })
		tcH1 := newTrackedConn(c1, tcH2.tracker)
		t.Cleanup(func() { _ = tcH1.Close(); _ = tcH2.Close() })

		rs := newReqConnState(tcH2.tracker, snap, connProtocolUnencryptedHTTP2)
		trace := rs.clientTrace()
		trace.GotConn(httptrace.GotConnInfo{Conn: tcH2})
		active, idle, _ := openConnectionCounts(t, reader)
		assert.Equal(t, int64(1), active)
		assert.Equal(t, int64(0), idle)

		// Next attempt switches to HTTP/1; H2 attempt must release immediately.
		trace.GotConn(httptrace.GotConnInfo{Conn: tlsStateConn{Conn: tcH1, proto: "http/1.1"}})
		active, idle, _ = openConnectionCounts(t, reader)
		assert.Equal(t, int64(1), active)
		assert.Equal(t, int64(1), idle)
	})

	t.Run("superseded retry releases H2 attempt on untracked and filtered successors", func(t *testing.T) {
		t.Run("untracked successor", func(t *testing.T) {
			tcH2, reader := newConn(t)
			t.Cleanup(func() { _ = tcH2.Close() })
			raw1, raw2 := net.Pipe()
			t.Cleanup(func() { _ = raw1.Close(); _ = raw2.Close() })

			rs := newReqConnState(tcH2.tracker, snap, connProtocolUnencryptedHTTP2)
			trace := rs.clientTrace()
			trace.GotConn(httptrace.GotConnInfo{Conn: tcH2})
			assert.True(t, rs.hasH2())
			active, idle, _ := openConnectionCounts(t, reader)
			assert.Equal(t, int64(1), active)
			assert.Equal(t, int64(0), idle)

			// Genuine retry lands on an untracked connection (nil lease).
			trace.GotConn(httptrace.GotConnInfo{Conn: raw1})
			assert.False(t, rs.hasH2())
			active, idle, _ = openConnectionCounts(t, reader)
			assert.Equal(t, int64(0), active)
			assert.Equal(t, int64(1), idle)
		})

		t.Run("filtered successor", func(t *testing.T) {
			tcH2, reader := newConn(t)
			c1, c2 := net.Pipe()
			t.Cleanup(func() { _ = c2.Close() })
			tcH2B := newTrackedConn(c1, tcH2.tracker)
			t.Cleanup(func() { _ = tcH2B.Close(); _ = tcH2.Close() })

			rs := newReqConnState(tcH2.tracker, snap, connProtocolUnencryptedHTTP2)
			trace := rs.clientTrace()
			trace.GotConn(httptrace.GotConnInfo{Conn: tcH2})
			assert.True(t, rs.hasH2())

			// Switch snapshot to unpublishable before retry so successor acquires leaseFiltered.
			rs.snap = otelsemconv.OpenConnectionsSnapshot{}
			trace.GotConn(httptrace.GotConnInfo{Conn: tcH2B})
			assert.True(t, rs.hasH2())
			active, idle, _ := openConnectionCounts(t, reader)
			assert.Equal(t, int64(0), active)
			assert.Equal(t, int64(1), idle)

			rs.releaseH2()
			assert.False(t, rs.hasH2())
		})

		t.Run("foreign connection is ignored before acquiring or replacing", func(t *testing.T) {
			tcH2, reader := newConn(t)
			t.Cleanup(func() { _ = tcH2.Close() })
			foreignTC, foreignReader := newConn(t)
			t.Cleanup(func() { _ = foreignTC.Close() })

			rs := newReqConnState(tcH2.tracker, snap, connProtocolUnencryptedHTTP2)
			trace := rs.clientTrace()
			trace.GotConn(httptrace.GotConnInfo{Conn: tcH2})
			assert.True(t, rs.hasH2())

			trace.GotConn(httptrace.GotConnInfo{Conn: foreignTC})
			assert.True(t, rs.hasH2())
			active, idle, _ := openConnectionCounts(t, reader)
			assert.Equal(t, int64(1), active)
			assert.Equal(t, int64(0), idle)
			_, _, foreignFound := openConnectionCounts(t, foreignReader)
			assert.False(t, foreignFound)

			fs := newFilteredConnState(tcH2.tracker, connProtocolUnencryptedHTTP2)
			fTrace := fs.clientTrace()
			fTrace.GotConn(httptrace.GotConnInfo{Conn: foreignTC})
			assert.False(t, fs.hasH2())
			_, _, foreignFound = openConnectionCounts(t, foreignReader)
			assert.False(t, foreignFound)
		})
	})

	t.Run("sealed reqConnState ignores late GotConn but allows HTTP/1 PutIdleConn", func(t *testing.T) {
		tc, reader := newConn(t)
		t.Cleanup(func() { _ = tc.Close() })
		rs := newReqConnState(tc.tracker, snap, connProtocolHTTP1)
		trace := rs.clientTrace()
		trace.GotConn(httptrace.GotConnInfo{Conn: tc})
		rs.sealAcquire()

		// Late GotConn is ignored.
		trace.GotConn(httptrace.GotConnInfo{Conn: tc})
		// Late PutIdleConn for original acquisition still transitions active -> idle.
		trace.PutIdleConn(nil)
		active, idle, _ := openConnectionCounts(t, reader)
		assert.Equal(t, int64(0), active)
		assert.Equal(t, int64(1), idle)
	})

	t.Run("unwrapTrackedConn handles direct and nested NetConn wrappers", func(t *testing.T) {
		tc, _ := newConn(t)
		t.Cleanup(func() { _ = tc.Close() })

		got, pol := unwrapTrackedConn(tc, connProtocolHTTP1)
		assert.Same(t, tc, got)
		assert.Equal(t, connProtocolHTTP1, pol)

		nested := &netConnWrapper{inner: tc}
		got, pol = unwrapTrackedConn(nested, connProtocolHTTP1)
		assert.Same(t, tc, got)
		assert.Equal(t, connProtocolHTTP1, pol)

		h2Wrap := &unencryptedH2Wrapper{inner: tc}
		got, pol = unwrapTrackedConn(h2Wrap, connProtocolHTTP1)
		assert.Same(t, tc, got)
		assert.Equal(t, connProtocolUnencryptedHTTP2, pol)
	})

	t.Run("NetConn exposes inner conn and GotConn after Close emits nothing", func(t *testing.T) {
		tc, reader := newConn(t)
		assert.NotNil(t, tc.NetConn())
		require.NoError(t, tc.Close())
		assert.Equal(t, leaseNone, tc.onGotConn(snap, connProtocol{version: "1.1"}))
		_, _, found := openConnectionCounts(t, reader)
		assert.False(t, found)
	})

	t.Run("protocolForConn maps ALPN and transport policy", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			conn        net.Conn
			policy      connProtocolPolicy
			wantVersion string
			wantH2      bool
		}{
			{name: "unencrypted h2", policy: connProtocolUnencryptedHTTP2, wantVersion: "2", wantH2: true},
			{name: "tls h2", conn: tlsStateConn{proto: "h2"}, wantVersion: "2", wantH2: true},
			{name: "tls h3", conn: tlsStateConn{proto: "h3"}, wantVersion: "3", wantH2: false},
			{name: "tls http/1.1", conn: tlsStateConn{proto: "http/1.1"}, wantVersion: "1.1", wantH2: false},
			{name: "tls http/1.0", conn: tlsStateConn{proto: "http/1.0"}, wantVersion: "1.0", wantH2: false},
			{name: "tls empty alpn default 1.1", conn: tlsStateConn{proto: ""}, wantVersion: "1.1", wantH2: false},
			{name: "tls unknown nonempty alpn omitted", conn: tlsStateConn{proto: "spdy/3.1"}, wantVersion: "", wantH2: false},
			{name: "plain http1 policy", policy: connProtocolHTTP1, wantVersion: "1.1", wantH2: false},
			{name: "plain unknown policy", policy: connProtocolUnknown, wantVersion: "", wantH2: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				proto := protocolForConn(tc.conn, tc.policy)
				assert.Equal(t, tc.wantVersion, proto.version)
				assert.Equal(t, tc.wantH2, proto.isHTTP2)
			})
		}
	})
}

type tlsStateConn struct {
	net.Conn
	proto string
}

func (c tlsStateConn) ConnectionState() tls.ConnectionState {
	return tls.ConnectionState{NegotiatedProtocol: c.proto}
}

func (c tlsStateConn) NetConn() net.Conn { return c.Conn }

type netConnWrapper struct {
	net.Conn
	inner net.Conn
}

func (w *netConnWrapper) NetConn() net.Conn { return w.inner }

type unencryptedH2Wrapper struct {
	net.Conn
	inner net.Conn
}

func (w *unencryptedH2Wrapper) UnencryptedNetConn() net.Conn { return w.inner }

type countingCloseConn struct {
	net.Conn
	closes atomic.Int64
	err    error
}

func (c *countingCloseConn) Close() error {
	c.closes.Add(1)
	return c.err
}

type instrumentSpyMeterProvider struct {
	metric.MeterProvider
	onCounter func(name string)
}

func (p *instrumentSpyMeterProvider) Meter(name string, opts ...metric.MeterOption) metric.Meter {
	return &instrumentSpyMeter{Meter: p.MeterProvider.Meter(name, opts...), onCounter: p.onCounter}
}

type instrumentSpyMeter struct {
	metric.Meter
	onCounter func(name string)
}

func (m *instrumentSpyMeter) Int64UpDownCounter(name string, opts ...metric.Int64UpDownCounterOption) (metric.Int64UpDownCounter, error) {
	if m.onCounter != nil {
		m.onCounter(name)
	}
	return m.Meter.Int64UpDownCounter(name, opts...)
}

type barrierMeterProvider struct {
	metric.MeterProvider
	beforeAdd func(incr int64)
}

func (p *barrierMeterProvider) Meter(name string, opts ...metric.MeterOption) metric.Meter {
	return &barrierMeter{Meter: p.MeterProvider.Meter(name, opts...), beforeAdd: p.beforeAdd}
}

type barrierMeter struct {
	metric.Meter
	beforeAdd func(incr int64)
}

func (m *barrierMeter) Int64UpDownCounter(name string, opts ...metric.Int64UpDownCounterOption) (metric.Int64UpDownCounter, error) {
	c, err := m.Meter.Int64UpDownCounter(name, opts...)
	if err != nil {
		return nil, err
	}
	return &barrierCounter{Int64UpDownCounter: c, beforeAdd: m.beforeAdd}, nil
}

type barrierCounter struct {
	metric.Int64UpDownCounter
	beforeAdd func(incr int64)
}

func (c *barrierCounter) Add(ctx context.Context, incr int64, opts ...metric.AddOption) {
	if c.beforeAdd != nil {
		c.beforeAdd(incr)
	}
	c.Int64UpDownCounter.Add(ctx, incr, opts...)
}

func TestTransportOpenConnectionsProxyCalledOnce(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	run := func(t *testing.T, instrument bool) (calls int64, status int) {
		t.Helper()
		var proxyCalls atomic.Int64
		base := &http.Transport{
			Proxy: func(*http.Request) (*url.URL, error) {
				if proxyCalls.Add(1) == 1 {
					return nil, nil
				}
				return nil, errors.New("unexpected second Proxy call")
			},
		}
		var rt http.RoundTripper = base
		if instrument {
			_, mp := newOpenConnectionsMeterProvider()
			rt = NewTransport(base, WithConnectionTracking(), WithMeterProvider(mp))
		}
		client := &http.Client{Transport: rt}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())
		client.CloseIdleConnections()
		return proxyCalls.Load(), resp.StatusCode
	}

	ctrlCalls, ctrlStatus := run(t, false)
	gotCalls, gotStatus := run(t, true)
	assert.Equal(t, int64(1), ctrlCalls)
	assert.Equal(t, ctrlCalls, gotCalls)
	assert.Equal(t, http.StatusOK, ctrlStatus)
	assert.Equal(t, ctrlStatus, gotStatus)
}

func TestTransportOpenConnectionsFilteredFirstHTTP2Stream(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	filteredStarted := make(chan string, 1)
	releaseFiltered := make(chan struct{})
	var releaseFilteredOnce sync.Once

	normalAddr := make(chan string, 1)
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/filtered" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("hold"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			filteredStarted <- r.RemoteAddr
			<-releaseFiltered
			return
		}
		normalAddr <- r.RemoteAddr
		_, _ = w.Write([]byte("ok"))
	}))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()
	defer releaseFilteredOnce.Do(func() { close(releaseFiltered) })

	base := ts.Client().Transport.(*http.Transport).Clone()
	tr := NewTransport(
		base,
		WithConnectionTracking(), WithMeterProvider(mp),
		WithFilter(func(r *http.Request) bool { return r.URL.Path != "/filtered" }),
	)
	client := &http.Client{Transport: tr}

	// Start filtered HTTP/2 stream first and keep its handler blocked.
	fReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/filtered", http.NoBody)
	require.NoError(t, err)
	fResp, err := client.Do(fReq)
	require.NoError(t, err)
	require.Equal(t, "HTTP/2.0", fResp.Proto)

	var filteredRemote string
	select {
	case filteredRemote = <-filteredStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for filtered stream")
	}

	// No series while only the filtered first stream is open.
	_, _, found := openConnectionCounts(t, reader)
	assert.False(t, found, "filtered first stream must not publish a series")

	// Start a normal request multiplexed onto the same socket.
	nReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/normal", http.NoBody)
	require.NoError(t, err)
	nResp, err := client.Do(nReq)
	require.NoError(t, err)
	require.Equal(t, "HTTP/2.0", nResp.Proto)

	select {
	case got := <-normalAddr:
		assert.Equal(t, filteredRemote, got, "normal request must share the filtered HTTP/2 socket")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for normal stream")
	}
	assertEventuallyOpenConnections(t, reader, 1, 0)

	// Finish normal request while filtered handler is still running -> 0/0 (withdrawn).
	_, _ = io.Copy(io.Discard, nResp.Body)
	require.NoError(t, nResp.Body.Close())
	assertEventuallyOpenConnections(t, reader, 0, 0)

	// Complete filtered stream -> 0/1 (idle).
	releaseFilteredOnce.Do(func() { close(releaseFiltered) })
	_, _ = io.Copy(io.Discard, fResp.Body)
	require.NoError(t, fResp.Body.Close())
	assertEventuallyOpenConnections(t, reader, 0, 1)

	client.CloseIdleConnections()
	assertEventuallyOpenConnections(t, reader, 0, 0)
}

func TestTransportOpenConnectionsNestedRequests(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	outerReader, outerMP := newOpenConnectionsMeterProvider()
	innerReader, innerMP := newOpenConnectionsMeterProvider()

	innerTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer innerTS.Close()

	outerTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer outerTS.Close()

	innerClient := &http.Client{Transport: NewTransport(&http.Transport{}, WithConnectionTracking(), WithMeterProvider(innerMP))}

	var innerOnce sync.Once
	var innerErr error
	var publicGotConn atomic.Int64
	outerBase := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			innerOnce.Do(func() {
				innerReq, err := http.NewRequestWithContext(ctx, http.MethodGet, innerTS.URL, http.NoBody)
				if err != nil {
					innerErr = err
					return
				}
				innerReq.Host = "inner.example:8080"
				innerResp, err := innerClient.Do(innerReq)
				if err != nil {
					innerErr = err
					return
				}
				_, _ = io.Copy(io.Discard, innerResp.Body)
				innerErr = innerResp.Body.Close()
			})
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}
	outerClient := &http.Client{Transport: NewTransport(outerBase, WithConnectionTracking(), WithMeterProvider(outerMP))}

	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { publicGotConn.Add(1) },
	})
	outerReq, err := http.NewRequestWithContext(ctx, http.MethodGet, outerTS.URL, http.NoBody)
	require.NoError(t, err)
	outerReq.Host = "outer.example:9090"
	outerResp, err := outerClient.Do(outerReq)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, outerResp.Body)
	require.NoError(t, outerResp.Body.Close())
	require.NoError(t, innerErr)

	// Public caller trace was preserved for both inner and outer requests.
	assert.Equal(t, int64(2), publicGotConn.Load())

	assertEventuallyOpenConnections(t, innerReader, 0, 1)
	assertEventuallyOpenConnections(t, outerReader, 0, 1)

	for _, dp := range openConnectionDataPoints(t, innerReader) {
		addr, ok := dp.Attributes.Value(semconv.ServerAddressKey)
		require.True(t, ok)
		assert.Equal(t, "inner.example", addr.AsString())
	}
	for _, dp := range openConnectionDataPoints(t, outerReader) {
		addr, ok := dp.Attributes.Value(semconv.ServerAddressKey)
		require.True(t, ok)
		assert.Equal(t, "outer.example", addr.AsString())
	}

	innerClient.CloseIdleConnections()
	outerClient.CloseIdleConnections()
}

func TestTransportOpenConnectionsOpaqueTargetFailedTLS(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	reader, mp := newOpenConnectionsMeterProvider()

	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	ts.Config.ErrorLog = log.New(io.Discard, "", 0)
	ts.StartTLS()
	defer ts.Close()

	client := &http.Client{Transport: NewTransport(&http.Transport{}, WithConnectionTracking(), WithMeterProvider(mp))}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, http.NoBody)
	require.NoError(t, err)
	req.URL.Opaque = "http://target.example:8000/path"

	resp, err := client.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)

	_, _, found := openConnectionCounts(t, reader)
	assert.False(t, found, "failed TLS handshake with opaque http:// target must emit no series")
}

func TestTransportOpenConnectionsNestedSameClientHooks(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")

	for _, hook := range []string{
		"DialContext",
		"Proxy",
		"GetProxyConnectHeader",
		"DialTLSContext",
		"OnProxyConnectResponse",
	} {
		t.Run(hook, func(t *testing.T) {
			reader, mp := newOpenConnectionsMeterProvider()
			inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			defer inner.Close()
			outer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			defer outer.Close()
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer proxy.Close()
			proxyURL, err := url.Parse(proxy.URL)
			require.NoError(t, err)

			client := &http.Client{Timeout: 4 * time.Second}
			var nested atomic.Int32
			var leaked atomic.Bool
			var publicGotConn atomic.Int32
			run := func(ctx context.Context) error {
				nested.Add(1)
				meta, _ := ctx.Value(dialTargetKey{}).(*dialMeta)
				leaked.Store(meta != nil)
				req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, inner.URL, http.NoBody)
				if reqErr != nil {
					return reqErr
				}
				req.Host = "inner.example:8080"
				res, doErr := client.Do(req)
				if doErr != nil {
					return doErr
				}
				if _, copyErr := io.Copy(io.Discard, res.Body); copyErr != nil {
					_ = res.Body.Close()
					return copyErr
				}
				return res.Body.Close()
			}

			base := &http.Transport{TLSClientConfig: outer.Client().Transport.(*http.Transport).TLSClientConfig.Clone()}
			switch hook {
			case "DialTLSContext":
				base.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
					if e := run(ctx); e != nil {
						return nil, e
					}
					return (&tls.Dialer{Config: base.TLSClientConfig}).DialContext(ctx, network, addr)
				}
			case "DialContext":
				base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
					if addr == outer.Listener.Addr().String() {
						if e := run(ctx); e != nil {
							return nil, e
						}
					}
					return (&net.Dialer{}).DialContext(ctx, network, addr)
				}
			case "Proxy":
				base.Proxy = func(req *http.Request) (*url.URL, error) {
					if req.URL.Scheme == "https" {
						return nil, run(req.Context())
					}
					return nil, nil
				}
			default:
				base.Proxy = func(req *http.Request) (*url.URL, error) {
					if req.URL.Scheme == "https" {
						return proxyURL, nil
					}
					return nil, nil
				}
				if hook == "GetProxyConnectHeader" {
					base.GetProxyConnectHeader = func(ctx context.Context, _ *url.URL, _ string) (http.Header, error) {
						return make(http.Header), run(ctx)
					}
				} else {
					base.OnProxyConnectResponse = func(ctx context.Context, _ *url.URL, _ *http.Request, _ *http.Response) error {
						return run(ctx)
					}
				}
			}

			client.Transport = NewTransport(
				base,
				WithConnectionTracking(), WithMeterProvider(mp),
				WithFilter(func(r *http.Request) bool { return r.URL.Scheme == "https" }),
			)
			defer client.CloseIdleConnections()

			ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
				GotConn: func(httptrace.GotConnInfo) { publicGotConn.Add(1) },
			})
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, outer.URL, http.NoBody)
			require.NoError(t, err)
			req.Host = "outer.example:9090"
			resp, err := client.Do(req)
			if hook == "OnProxyConnectResponse" || hook == "GetProxyConnectHeader" {
				require.ErrorContains(t, err, "Bad Gateway")
				assert.Equal(t, int32(1), publicGotConn.Load())
			} else {
				require.NoError(t, err)
				_, _ = io.Copy(io.Discard, resp.Body)
				require.NoError(t, resp.Body.Close())
				assert.Equal(t, int32(2), publicGotConn.Load())
			}

			assert.Equal(t, int32(1), nested.Load())
			assert.False(t, leaked.Load(), "internal dial metadata must not leak into %s", hook)

			_, _, found := openConnectionCounts(t, reader)
			if hook == "DialTLSContext" || hook == "OnProxyConnectResponse" || hook == "GetProxyConnectHeader" {
				assert.False(t, found, "excluded inner HTTP socket and untracked outer request must emit no series")
			} else {
				assertEventuallyOpenConnections(t, reader, 0, 1)
				for _, dp := range openConnectionDataPoints(t, reader) {
					addr, ok := dp.Attributes.Value(semconv.ServerAddressKey)
					require.True(t, ok)
					assert.Equal(t, "outer.example", addr.AsString())
				}
			}
		})
	}
}

func TestTransportOpenConnectionsMixedHTTP2StreamOrder(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")

	for _, tc := range []struct {
		name              string
		otherPath         string
		otherFirst        bool
		releaseOtherFirst bool
		releaseBeforeGood bool
	}{
		{name: "badFirst_goodReleasedFirst", otherPath: "/bad", otherFirst: true},
		{name: "badFirst_badReleasedFirst", otherPath: "/bad", otherFirst: true, releaseOtherFirst: true},
		{name: "badFirst_badReleasedBeforeGood", otherPath: "/bad", otherFirst: true, releaseBeforeGood: true},
		{name: "badLast_goodReleasedFirst", otherPath: "/bad"},
		{name: "badLast_badReleasedFirst", otherPath: "/bad", releaseOtherFirst: true},
		{name: "filterFirst_goodReleasedFirst", otherPath: "/filtered", otherFirst: true},
		{name: "filterFirst_filterReleasedBeforeGood", otherPath: "/filtered", otherFirst: true, releaseBeforeGood: true},
		{name: "filterLast_goodReleasedFirst", otherPath: "/filtered"},
		{name: "filterLast_filterReleasedFirst", otherPath: "/filtered", releaseOtherFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, mp := newOpenConnectionsMeterProvider()
			held := make(chan struct{})
			var releaseHeldOnce sync.Once
			ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Remote", r.RemoteAddr)
				_, _ = w.Write([]byte("ok"))
				if r.URL.Path != "/good" {
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					select {
					case <-held:
					case <-r.Context().Done():
					}
				}
			}))
			ts.EnableHTTP2 = true
			ts.StartTLS()
			defer ts.Close()
			defer releaseHeldOnce.Do(func() { close(held) })

			client := &http.Client{
				Timeout: 4 * time.Second,
				Transport: NewTransport(
					ts.Client().Transport,
					WithConnectionTracking(), WithMeterProvider(mp),
					WithFilter(func(req *http.Request) bool { return req.URL.Path != "/filtered" }),
				),
			}
			defer client.CloseIdleConnections()

			get := func(path string) *http.Response {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+path, http.NoBody)
				require.NoError(t, err)
				if path == "/bad" {
					req.Host = "tenant.example:99999"
				}
				res, err := client.Do(req)
				require.NoError(t, err)
				require.Equal(t, "HTTP/2.0", res.Proto)
				return res
			}

			var good, other *http.Response
			if !tc.otherFirst {
				good = get("/good")
				assertEventuallyOpenConnections(t, reader, 1, 0)
			}
			other = get(tc.otherPath)
			if tc.otherFirst {
				_, _, found := openConnectionCounts(t, reader)
				assert.False(t, found)
				if tc.releaseBeforeGood {
					releaseHeldOnce.Do(func() { close(held) })
					_, err := io.Copy(io.Discard, other.Body)
					require.NoError(t, err)
					require.NoError(t, other.Body.Close())
					_, _, found = openConnectionCounts(t, reader)
					assert.False(t, found)
				}
				good = get("/good")
			}

			assert.Equal(t, good.Header.Get("Remote"), other.Header.Get("Remote"))
			assertEventuallyOpenConnections(t, reader, 1, 0)

			closeGood := func() {
				_, err := io.Copy(io.Discard, good.Body)
				require.NoError(t, err)
				require.NoError(t, good.Body.Close())
			}
			closeOther := func() {
				releaseHeldOnce.Do(func() { close(held) })
				_, err := io.Copy(io.Discard, other.Body)
				require.NoError(t, err)
				require.NoError(t, other.Body.Close())
			}

			switch {
			case tc.releaseBeforeGood:
				closeGood()
				assertEventuallyOpenConnections(t, reader, 0, 1)
			case tc.releaseOtherFirst:
				closeOther()
				assertEventuallyOpenConnections(t, reader, 1, 0)
				closeGood()
				assertEventuallyOpenConnections(t, reader, 0, 1)
			default:
				closeGood()
				assertEventuallyOpenConnections(t, reader, 0, 0)
				closeOther()
				assertEventuallyOpenConnections(t, reader, 0, 1)
			}
		})
	}
}

func TestTransportOpenConnectionsHTTP2EarlyResponse(t *testing.T) {
	t.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	for _, path := range []string{"/active", "/filtered"} {
		for _, end := range []string{"no-body", "eof", "cancel"} {
			t.Run(path[1:]+"/"+end, func(t *testing.T) {
				reader, mp := newOpenConnectionsMeterProvider()
				tr := NewTransport(&http.Transport{}, WithConnectionTracking(), WithMeterProvider(mp),
					WithFilter(func(r *http.Request) bool { return r.URL.Path != "/filtered" })).(*openConnectionsTransport)
				c, peer := net.Pipe()
				defer peer.Close()
				tc := newTrackedConn(c, tr.openConns)
				defer tc.Close()
				conn := tlsStateConn{Conn: tc, proto: "h2"}
				var trace *httptrace.ClientTrace
				tr.rt = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					trace = httptrace.ContextClientTrace(req.Context())
					trace.GotConn(httptrace.GotConnInfo{Conn: conn})
					var body io.ReadCloser = http.NoBody
					if req.URL.Path == "/warm" {
						if trace.WroteRequest != nil {
							trace.WroteRequest(httptrace.WroteRequestInfo{})
						}
					} else if end == "eof" {
						body = io.NopCloser(http.NoBody)
					}
					return &http.Response{Request: req, StatusCode: http.StatusOK, Body: body, ProtoMajor: 2}, nil
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				warm, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com/warm", http.NoBody)
				require.NoError(t, err)
				res, err := tr.RoundTrip(warm)
				require.NoError(t, err)
				require.NoError(t, res.Body.Close())
				assertEventuallyOpenConnections(t, reader, 0, 1)
				upload, writer := io.Pipe()
				defer writer.Close()
				defer upload.Close()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com"+path, upload)
				require.NoError(t, err)
				res, err = tr.RoundTrip(req)
				require.NoError(t, err)
				_, err = io.Copy(io.Discard, res.Body)
				require.NoError(t, err)
				require.NoError(t, res.Body.Close())
				active, idle, _ := openConnectionCounts(t, reader)
				require.Zero(t, idle, "response ended while upload was still running")
				if path == "/filtered" {
					require.Zero(t, active)
				} else {
					require.Equal(t, int64(1), active)
				}
				if end == "cancel" {
					cancel()
					assertEventuallyOpenConnections(t, reader, 0, 1)
				}
				require.NoError(t, writer.Close())
				require.NotNil(t, trace.WroteRequest)
				trace.WroteRequest(httptrace.WroteRequestInfo{})
				assertEventuallyOpenConnections(t, reader, 0, 1)
			})
		}
	}
}

func TestRequestWriteRetry(t *testing.T) {
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.com", io.NopCloser(http.NoBody))
	require.NoError(t, err)
	defer req.Body.Close()
	write := trackRequestWrite(req, trace)
	trace.GotConn(httptrace.GotConnInfo{})
	trace.WroteRequest(httptrace.WroteRequestInfo{Err: io.ErrUnexpectedEOF})
	trace.GotConn(httptrace.GotConnInfo{})
	var released atomic.Bool
	responseDone := write.responseDone(t.Context(), func() { released.Store(true) })
	responseDone()
	require.False(t, released.Load())
	trace.WroteRequest(httptrace.WroteRequestInfo{})
	require.True(t, released.Load())
}

func BenchmarkTransportOpenConnections(b *testing.B) {
	b.Setenv("OTEL_GO_X_HTTP_METRICS_OPTIN", "http.client.open_connections")
	for _, proto := range []string{"HTTP1Reuse", "HTTP2Multiplexed"} {
		b.Run(proto, func(b *testing.B) {
			ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			ts.EnableHTTP2 = proto == "HTTP2Multiplexed"
			if ts.EnableHTTP2 {
				ts.StartTLS()
			} else {
				ts.Start()
			}
			defer ts.Close()
			for _, tracking := range []bool{false, true} {
				name := "Disabled"
				if tracking {
					name = "Enabled"
				}
				b.Run(name, func(b *testing.B) {
					base := ts.Client().Transport.(*http.Transport).Clone()
					base.MaxConnsPerHost = 1
					_, mp := newOpenConnectionsMeterProvider()
					opts := []Option{WithMeterProvider(mp)}
					if tracking {
						opts = append(opts, WithConnectionTracking())
					}
					client := &http.Client{Transport: NewTransport(base, opts...)}
					defer base.CloseIdleConnections()
					defer client.CloseIdleConnections()
					req, err := http.NewRequestWithContext(b.Context(), http.MethodGet, ts.URL, http.NoBody)
					require.NoError(b, err)
					// Warm the connection and metric instruments before measuring reuse.
					warm, err := client.Do(req)
					require.NoError(b, err)
					require.NoError(b, warm.Body.Close())
					require.Equal(b, ts.EnableHTTP2, warm.ProtoMajor == 2)
					do := func() {
						res, err := client.Do(req)
						if err != nil {
							b.Error(err)
							return
						}
						if err := res.Body.Close(); err != nil {
							b.Error(err)
						}
					}
					b.ReportAllocs()
					b.ResetTimer()
					if ts.EnableHTTP2 {
						b.RunParallel(func(pb *testing.PB) {
							for pb.Next() {
								do()
							}
						})
					} else {
						for range b.N {
							do()
						}
					}
					b.StopTimer()
				})
			}
		})
	}
}
