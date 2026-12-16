// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

const (
	metadataPath     = "/openstack/latest/meta_data.json"
	instanceTypePath = "/latest/meta-data/instance-type"
)

// fakeServer is a metadata service serving both the Nova metadata document and
// the EC2 compatible instance type endpoint.
type fakeServer struct {
	url string
	// metadataRequests counts the requests made to the metadata document.
	metadataRequests atomic.Int64
}

// newFakeServer starts a metadata service serving meta as the metadata
// document and instanceType from the EC2 compatible endpoint. An empty
// instanceType makes that endpoint respond with 404, as deployments without EC2
// compatibility do. The server is closed via t.Cleanup.
func newFakeServer(t *testing.T, meta metadataResponse, instanceType string) *fakeServer {
	t.Helper()

	fs := &fakeServer{}

	mux := http.NewServeMux()
	mux.HandleFunc(metadataPath, func(w http.ResponseWriter, _ *http.Request) {
		fs.metadataRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(meta)
	})
	mux.HandleFunc(instanceTypePath, func(w http.ResponseWriter, _ *http.Request) {
		if instanceType == "" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(instanceType))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	fs.url = srv.URL
	return fs
}

// newTestDetector returns a detector pointed at url instead of the real
// link-local metadata endpoints.
func newTestDetector(url string, opts ...Option) *ResourceDetector {
	d := NewResourceDetector(opts...)
	d.endpoint = url + metadataPath
	d.ec2Endpoint = url + instanceTypePath
	return d
}

func fullMetadata() metadataResponse {
	return metadataResponse{
		AvailabilityZone: "az1",
		Hostname:         "test-openstack-instance.example.com",
		Meta: map[string]string{
			"team":  "observability",
			"env":   "testing",
			"other": "ignored",
		},
		ProjectID: "test-project-id-12345",
		UUID:      "b221c929-59b8-4c45-a6fa-104ee0b8b175",
	}
}

func TestNewResourceDetector(t *testing.T) {
	d := NewResourceDetector()
	require.NotNil(t, d)
	assert.Equal(t, defaultEndpoint, d.endpoint)
	assert.Equal(t, defaultEC2Endpoint, d.ec2Endpoint)
}

func TestDetect_OK(t *testing.T) {
	srv := newFakeServer(t, fullMetadata(), "m1.medium")

	keys := regexp.MustCompile(`^(team|env)$`)
	res, err := newTestDetector(srv.url, WithMetaKeyFilter(keys.MatchString)).Detect(t.Context())
	require.NoError(t, err)

	expected := resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.CloudProviderKey.String("openstack"),
		semconv.CloudPlatformKey.String("openstack_nova"),
		semconv.CloudAccountID("test-project-id-12345"),
		semconv.CloudAvailabilityZone("az1"),
		semconv.HostID("b221c929-59b8-4c45-a6fa-104ee0b8b175"),
		semconv.HostName("test-openstack-instance.example.com"),
		semconv.HostType("m1.medium"),
		attribute.String("openstack.nova.meta.team", "observability"),
		attribute.String("openstack.nova.meta.env", "testing"),
	)
	assert.Equal(t, expected, res)
}

func TestDetect_NoMetaKeyFilter(t *testing.T) {
	// Without WithMetaKeyFilter no instance metadata entry is emitted.
	srv := newFakeServer(t, fullMetadata(), "m1.medium")

	res, err := newTestDetector(srv.url).Detect(t.Context())
	require.NoError(t, err)

	for _, k := range []attribute.Key{
		"openstack.nova.meta.team",
		"openstack.nova.meta.env",
		"openstack.nova.meta.other",
	} {
		_, ok := res.Set().Value(k)
		assert.False(t, ok, "expected %s to be absent", k)
	}
}

func TestDetect_SingleMetadataRequest(t *testing.T) {
	// The metadata document holds every attribute but host.type, so a single
	// request must be enough to detect them.
	srv := newFakeServer(t, fullMetadata(), "m1.medium")

	_, err := newTestDetector(srv.url).Detect(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(1), srv.metadataRequests.Load())
}

func TestDetect_HostTypeUnavailable(t *testing.T) {
	// Deployments without EC2 compatibility do not serve the instance type.
	// The attribute is omitted, but detection still succeeds.
	srv := newFakeServer(t, fullMetadata(), "")

	res, err := newTestDetector(srv.url).Detect(t.Context())
	require.NoError(t, err)

	_, ok := res.Set().Value(semconv.HostTypeKey)
	assert.False(t, ok, "expected host.type to be absent")

	val, ok := res.Set().Value(semconv.HostIDKey)
	require.True(t, ok)
	assert.Equal(t, attribute.StringValue("b221c929-59b8-4c45-a6fa-104ee0b8b175"), val)
}

func TestDetect_NotOnOpenStack(t *testing.T) {
	// A client error means something other than the Nova metadata service
	// answered the request: not on OpenStack, so no error is reported.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	res, err := newTestDetector(srv.URL).Detect(t.Context())
	require.NoError(t, err)
	assert.Equal(t, resource.Empty(), res)
}

func TestDetect_ServerError(t *testing.T) {
	// The metadata service answered but failed: surface the error instead of
	// silently reporting "not on OpenStack".
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	res, err := newTestDetector(srv.URL).Detect(t.Context())
	require.Error(t, err)
	assert.Nil(t, res)
}

func TestDetect_MalformedJSON(t *testing.T) {
	// 200 OK with a body that isn't valid JSON. The metadata service responded,
	// so this is a failure rather than "not on OpenStack".
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("not json"))
	}))
	t.Cleanup(srv.Close)

	res, err := newTestDetector(srv.URL).Detect(t.Context())
	require.Error(t, err)
	assert.Nil(t, res)
}

func TestDetect_ConnectionRefused(t *testing.T) {
	// Closed server → connection refused → not on OpenStack → empty resource,
	// no error.
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()

	res, err := newTestDetector(url).Detect(t.Context())
	require.NoError(t, err)
	assert.Equal(t, resource.Empty(), res)
}

func TestDetect_ContextCanceled(t *testing.T) {
	srv := newFakeServer(t, fullMetadata(), "m1.medium")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	res, err := newTestDetector(srv.url).Detect(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, res)
}

func TestDetect_CancelsInFlightRequest(t *testing.T) {
	tests := []struct {
		name    string
		handler func(block http.Handler) http.Handler
	}{
		{
			name: "metadata",
			handler: func(block http.Handler) http.Handler {
				return block
			},
		},
		{
			name: "instance_type",
			handler: func(block http.Handler) http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc(metadataPath, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(fullMetadata())
				})
				mux.Handle(instanceTypePath, block)
				return mux
			},
		},
	}

	type result struct {
		res *resource.Resource
		err error
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{})
			aborted := make(chan struct{})
			block := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				close(started)
				<-r.Context().Done()
				close(aborted)
			})
			srv := httptest.NewServer(tc.handler(block))
			t.Cleanup(srv.Close)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			results := make(chan result, 1)
			d := newTestDetector(srv.URL)
			go func() {
				res, err := d.Detect(ctx)
				results <- result{res: res, err: err}
			}()

			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatalf("%s request did not start", tc.name)
			}

			cancel()

			select {
			case res := <-results:
				require.ErrorIs(t, res.err, context.Canceled)
				assert.Nil(t, res.res)
			case <-time.After(time.Second):
				t.Fatal("Detect did not return after context cancellation")
			}

			select {
			case <-aborted:
			case <-time.After(time.Second):
				t.Fatalf("%s request outlived Detect", tc.name)
			}
		})
	}
}

func TestDetect_PartialFailure(t *testing.T) {
	// Serve a metadata document with every field absent.
	srv := newFakeServer(t, metadataResponse{}, "")

	res, err := newTestDetector(srv.url).Detect(t.Context())
	require.Error(t, err)
	assert.ErrorIs(t, err, resource.ErrPartialResource)

	// cloud.provider and cloud.platform must still be present.
	for _, kv := range []attribute.KeyValue{
		semconv.CloudProviderKey.String("openstack"),
		semconv.CloudPlatformKey.String("openstack_nova"),
	} {
		val, ok := res.Set().Value(kv.Key)
		assert.True(t, ok, "expected %s to be present", kv.Key)
		assert.Equal(t, kv.Value, val)
	}

	// Everything read from the metadata document must be absent.
	for _, k := range []attribute.Key{
		semconv.CloudAccountIDKey,
		semconv.CloudAvailabilityZoneKey,
		semconv.HostIDKey,
		semconv.HostNameKey,
		semconv.HostTypeKey,
	} {
		_, ok := res.Set().Value(k)
		assert.False(t, ok, "expected %s to be absent", k)
	}
}

func TestDetect_WithAttributeFilter(t *testing.T) {
	srv := newFakeServer(t, fullMetadata(), "m1.medium")

	keys := regexp.MustCompile(`^team$`)
	filter := attribute.NewDenyKeysFilter(semconv.CloudPlatformKey, "openstack.nova.meta.team")
	res, err := newTestDetector(
		srv.url,
		WithMetaKeyFilter(keys.MatchString),
		WithAttributeFilter(filter),
	).Detect(t.Context())
	require.NoError(t, err)

	// Denied keys are dropped, including the instance metadata ones.
	for _, k := range []attribute.Key{semconv.CloudPlatformKey, "openstack.nova.meta.team"} {
		_, ok := res.Set().Value(k)
		assert.False(t, ok, "expected %s to be absent", k)
	}

	for _, kv := range []attribute.KeyValue{
		semconv.CloudProviderKey.String("openstack"),
		semconv.CloudAccountID("test-project-id-12345"),
		semconv.CloudAvailabilityZone("az1"),
		semconv.HostID("b221c929-59b8-4c45-a6fa-104ee0b8b175"),
		semconv.HostName("test-openstack-instance.example.com"),
		semconv.HostType("m1.medium"),
	} {
		val, ok := res.Set().Value(kv.Key)
		assert.True(t, ok, "expected %s to be present", kv.Key)
		assert.Equal(t, kv.Value, val)
	}
}

type countingRoundTripper struct {
	base http.RoundTripper
	path string
	read *atomic.Int64
}

func (rt countingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := rt.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if req.URL.Path == rt.path {
		resp.Body = &countingReadCloser{ReadCloser: resp.Body, read: rt.read}
	}
	return resp, nil
}

type countingReadCloser struct {
	io.ReadCloser
	read *atomic.Int64
}

func (r countingReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.read.Add(int64(n))
	return n, err
}

func TestDetect_ResponseSizeLimit(t *testing.T) {
	raw, err := json.Marshal(fullMetadata())
	require.NoError(t, err)

	startMetadataServer := func(t *testing.T, body string) string {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == metadataPath {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}

	writeStream := func(w http.ResponseWriter, r *http.Request, prefix, chunk []byte, capBytes int64) {
		var written int64
		if len(prefix) > 0 {
			n, writeErr := w.Write(prefix)
			written += int64(n)
			if writeErr != nil {
				return
			}
		}
		for written < capBytes {
			select {
			case <-r.Context().Done():
				return
			default:
			}
			n, writeErr := w.Write(chunk)
			written += int64(n)
			if writeErr != nil {
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	}

	t.Run("metadata_exact_limit", func(t *testing.T) {
		body := string(raw) + strings.Repeat(" ", maxMetadataSize-len(raw))
		require.Len(t, body, maxMetadataSize)

		res, err := newTestDetector(startMetadataServer(t, body)).Detect(t.Context())
		require.NoError(t, err)
		require.NotNil(t, res)

		val, ok := res.Set().Value(semconv.HostIDKey)
		require.True(t, ok)
		assert.Equal(t, attribute.StringValue("b221c929-59b8-4c45-a6fa-104ee0b8b175"), val)
	})

	t.Run("metadata_over_limit", func(t *testing.T) {
		body := string(raw) + strings.Repeat(" ", maxMetadataSize-len(raw)+1)
		require.Len(t, body, maxMetadataSize+1)

		res, err := newTestDetector(startMetadataServer(t, body)).Detect(t.Context())
		require.ErrorContains(t, err, "exceeds")
		assert.Nil(t, res)
	})

	t.Run("metadata_streaming_bounded", func(t *testing.T) {
		const capBytes = 16 << 20
		chunk := []byte(strings.Repeat(" ", 64<<10))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != metadataPath {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			writeStream(w, r, []byte(`{"uuid":"u1"`), chunk, capBytes)
		}))
		t.Cleanup(srv.Close)

		var clientRead atomic.Int64
		d := newTestDetector(srv.URL)
		d.client.Transport = countingRoundTripper{
			base: d.client.Transport,
			path: metadataPath,
			read: &clientRead,
		}

		res, err := d.Detect(t.Context())
		require.ErrorContains(t, err, "exceeds")
		assert.Nil(t, res)
		assert.LessOrEqual(t, clientRead.Load(), int64(maxMetadataSize+1))
	})

	t.Run("instance_type_exact_limit", func(t *testing.T) {
		flavor := strings.Repeat("a", maxInstanceTypeSize)
		srv := newFakeServer(t, fullMetadata(), flavor)

		res, err := newTestDetector(srv.url).Detect(t.Context())
		require.NoError(t, err)

		val, ok := res.Set().Value(semconv.HostTypeKey)
		require.True(t, ok)
		assert.Equal(t, attribute.StringValue(flavor), val)
	})

	t.Run("instance_type_over_limit", func(t *testing.T) {
		flavor := strings.Repeat("a", maxInstanceTypeSize+1)
		srv := newFakeServer(t, fullMetadata(), flavor)

		res, err := newTestDetector(srv.url).Detect(t.Context())
		require.NoError(t, err)

		_, ok := res.Set().Value(semconv.HostTypeKey)
		assert.False(t, ok, "oversized instance-type response must be rejected, not truncated")
	})

	t.Run("instance_type_streaming_bounded", func(t *testing.T) {
		const capBytes = 1 << 20
		chunk := []byte(strings.Repeat("a", 4<<10))

		mux := http.NewServeMux()
		mux.HandleFunc(metadataPath, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(raw)
		})
		mux.HandleFunc(instanceTypePath, func(w http.ResponseWriter, r *http.Request) {
			writeStream(w, r, nil, chunk, capBytes)
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		var clientRead atomic.Int64
		d := newTestDetector(srv.URL)
		d.client.Transport = countingRoundTripper{
			base: d.client.Transport,
			path: instanceTypePath,
			read: &clientRead,
		}

		res, err := d.Detect(t.Context())
		require.NoError(t, err)
		require.NotNil(t, res)

		_, ok := res.Set().Value(semconv.HostTypeKey)
		assert.False(t, ok, "oversized instance-type response must be rejected, not truncated")
		assert.Equal(t, int64(maxInstanceTypeSize+1), clientRead.Load())
	})
}

func TestDetect_ClosesConnection(t *testing.T) {
	var open atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc(metadataPath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fullMetadata())
	})
	mux.HandleFunc(instanceTypePath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("m1.medium"))
	})

	srv := httptest.NewUnstartedServer(mux)
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed:
			open.Add(-1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	d := newTestDetector(srv.URL)

	res, err := d.Detect(t.Context())
	require.NoError(t, err)
	require.NotNil(t, res)

	assert.Eventually(t, func() bool {
		return open.Load() == 0
	}, time.Second, 10*time.Millisecond)
}
