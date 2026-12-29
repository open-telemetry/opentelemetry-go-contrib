// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

func TestGCEDetectUniversePrefixedZone(t *testing.T) {
	tests := []struct {
		name         string
		zoneResp     string
		wantZone     string
		wantRegion   string
		wantNoRegion bool
	}{
		{
			name:       "standard zone",
			zoneResp:   "projects/1234567890/zones/us-central1-a",
			wantZone:   "us-central1-a",
			wantRegion: "us-central1",
		},
		{
			name:       "AI zone",
			zoneResp:   "projects/1234567890/zones/us-west4-ai2b",
			wantZone:   "us-west4-ai2b",
			wantRegion: "us-west4",
		},
		{
			name:       "universe-prefixed zone",
			zoneResp:   "projects/1234567890/zones/u-us-east1-b",
			wantZone:   "u-us-east1-b",
			wantRegion: "u-us-east1",
		},
		{
			name:       "universe-prefixed quarantine zone",
			zoneResp:   "projects/1234567890/zones/u-europe-west1q-a",
			wantZone:   "u-europe-west1q-a",
			wantRegion: "u-europe-west1q",
		},
		{
			name:       "universe-prefixed AI zone",
			zoneResp:   "projects/1234567890/zones/u-us-west4-ai2b",
			wantZone:   "u-us-west4-ai2b",
			wantRegion: "u-us-west4",
		},
		{
			name:         "bare universe-prefixed region omits cloud.region",
			zoneResp:     "projects/1234567890/zones/u-us-east1",
			wantZone:     "u-us-east1",
			wantNoRegion: true,
		},
		{
			name:         "bare standard region omits cloud.region",
			zoneResp:     "projects/1234567890/zones/us-central1",
			wantZone:     "us-central1",
			wantNoRegion: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Metadata-Flavor", "Google")
				// Intentionally return 404 for project/project-id and instance/id so
				// cloud.google.com/go/compute/metadata's process-wide caches are not poisoned.
				switch strings.TrimPrefix(r.URL.Path, "/computeMetadata/v1/") {
				case "instance/zone":
					_, _ = w.Write([]byte(tc.zoneResp))
				case "instance/name":
					_, _ = w.Write([]byte("my-instance"))
				case "instance/machine-type":
					_, _ = w.Write([]byte("projects/1234567890/machineTypes/n2-standard-2"))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			t.Setenv("GCE_METADATA_HOST", srv.Listener.Addr().String())

			res, err := (&GCE{}).Detect(t.Context())
			require.NoError(t, err)

			attrs := res.Set()
			zone, ok := attrs.Value(semconv.CloudAvailabilityZoneKey)
			assert.True(t, ok)
			assert.Equal(t, attribute.StringValue(tc.wantZone), zone)

			region, ok := attrs.Value(semconv.CloudRegionKey)
			if tc.wantNoRegion {
				assert.False(t, ok, "expected cloud.region to be omitted, got %v", region)
				return
			}
			assert.True(t, ok)
			assert.Equal(t, attribute.StringValue(tc.wantRegion), region)
		})
	}
}
