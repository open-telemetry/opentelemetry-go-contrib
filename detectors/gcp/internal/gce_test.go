// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Copyright 2022 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package internal

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGCEHostType(t *testing.T) {
	d := NewTestDetector(newFakeMetadataTransport(t), &FakeOSProvider{})
	hostType, err := d.GCEHostType(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, "n1-standard1", hostType)
}

func TestGCEHostTypeErr(t *testing.T) {
	d := NewTestDetector(&FakeMetadataTransport{
		Err: fmt.Errorf("fake error"),
	}, &FakeOSProvider{})
	hostType, err := d.GCEHostType(t.Context())
	assert.Error(t, err)
	assert.Empty(t, hostType)
}

func TestGCEHostImageName(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rawImage string
		want     string
	}{
		{
			name:     "full resource path",
			rawImage: fakeInstanceImage,
			want:     "debian-12-bookworm-v20240110",
		},
		{
			name:     "surrounding whitespace",
			rawImage: "  projects/cos-cloud/global/images/cos-stable-109-17800-147-54\n",
			want:     "cos-stable-109-17800-147-54",
		},
		{
			name:     "bare image name",
			rawImage: "debian-12-bookworm-v20240110",
			want:     "debian-12-bookworm-v20240110",
		},
		{
			name:     "trailing slash without image name",
			rawImage: "projects/cos-cloud/global/images/",
			want:     "",
		},
		{
			name:     "trailing slash and whitespace",
			rawImage: "projects/cos-cloud/global/images/ \n",
			want:     "",
		},
		{
			name:     "empty value",
			rawImage: "",
			want:     "",
		},
		{
			name:     "whitespace only",
			rawImage: "  \n",
			want:     "",
		},
		{
			name:     "slash only",
			rawImage: "/",
			want:     "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewTestDetector(newFakeMetadataTransport(t,
				imageMetadataAttr, tc.rawImage,
			), &FakeOSProvider{})
			imageName, err := d.GCEHostImageName(t.Context())
			assert.NoError(t, err)
			assert.Equal(t, tc.want, imageName)
		})
	}
}

func TestGCEHostImageNameNotDefined(t *testing.T) {
	fmpi := newFakeMetadataTransport(t)
	delete(fmpi.Metadata, imageMetadataAttr)
	d := NewTestDetector(fmpi, &FakeOSProvider{})

	imageName, err := d.GCEHostImageName(t.Context())
	assert.NoError(t, err)
	assert.Empty(t, imageName)
}

func TestGCEHostImageNameErr(t *testing.T) {
	d := NewTestDetector(&FakeMetadataTransport{
		Err: fmt.Errorf("fake error"),
	}, &FakeOSProvider{})
	imageName, err := d.GCEHostImageName(t.Context())
	assert.Error(t, err)
	assert.Empty(t, imageName)
}

func TestGCEHostID(t *testing.T) {
	d := NewTestDetector(newFakeMetadataTransport(t), &FakeOSProvider{})
	instanceID, err := d.GCEHostID(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, fakeInstanceID, instanceID)
}

func TestGCEHostIDErr(t *testing.T) {
	d := NewTestDetector(&FakeMetadataTransport{
		Err: fmt.Errorf("fake error"),
	}, &FakeOSProvider{})
	instanceID, err := d.GCEHostID(t.Context())
	assert.Error(t, err)
	assert.Empty(t, instanceID)
}

func TestGCEHostName(t *testing.T) {
	d := NewTestDetector(newFakeMetadataTransport(t), &FakeOSProvider{})
	hostName, err := d.GCEHostName(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, fakeInstanceName, hostName)
}

func TestGCEInstanceName(t *testing.T) {
	d := NewTestDetector(newFakeMetadataTransport(t), &FakeOSProvider{})
	hostName, err := d.GCEInstanceName(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, fakeInstanceName, hostName)
}

func TestGCEInstanceHostname(t *testing.T) {
	d := NewTestDetector(newFakeMetadataTransport(t), &FakeOSProvider{})
	hostName, err := d.GCEInstanceHostname(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, fakeInstanceHostname, hostName)
}

func TestGCEInstanceCustomHostname(t *testing.T) {
	d := NewTestDetector(newFakeMetadataTransport(t,
		"instance/name", "my-host-123",
		"instance/hostname", "custom-dns.fakevm.example",
	), &FakeOSProvider{})
	hostName, err := d.GCEInstanceHostname(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, "custom-dns.fakevm.example", hostName)
}

func TestGCEHostNameErr(t *testing.T) {
	d := NewTestDetector(&FakeMetadataTransport{
		Err: fmt.Errorf("fake error"),
	}, &FakeOSProvider{})
	hostName, err := d.GCEHostName(t.Context())
	assert.Error(t, err)
	assert.Empty(t, hostName)
}

func TestGCEAvailabilityZoneAndRegion(t *testing.T) {
	d := NewTestDetector(newFakeMetadataTransport(t), &FakeOSProvider{})
	zone, region, err := d.GCEAvailabilityZoneAndRegion(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, fakeZone, zone)
	assert.Equal(t, fakeRegion, region)
}

func TestGCEAvailabilityZoneAndRegionFormats(t *testing.T) {
	tests := []struct {
		name       string
		zone       string
		wantZone   string
		wantRegion string
		wantErr    bool
	}{
		{
			name:       "standard zone",
			zone:       "projects/1234567890/zones/us-central1-a",
			wantZone:   "us-central1-a",
			wantRegion: "us-central1",
		},
		{
			name:       "AI zone",
			zone:       "projects/1234567890/zones/us-west4-ai2b",
			wantZone:   "us-west4-ai2b",
			wantRegion: "us-west4",
		},
		{
			name:       "universe-prefixed zone",
			zone:       "projects/1234567890/zones/u-us-east1-b",
			wantZone:   "u-us-east1-b",
			wantRegion: "u-us-east1",
		},
		{
			name:       "universe-prefixed quarantine zone",
			zone:       "projects/1234567890/zones/u-europe-west1q-a",
			wantZone:   "u-europe-west1q-a",
			wantRegion: "u-europe-west1q",
		},
		{
			name:       "universe-prefixed AI zone",
			zone:       "projects/1234567890/zones/u-us-west4-ai2b",
			wantZone:   "u-us-west4-ai2b",
			wantRegion: "u-us-west4",
		},
		{
			name:       "multi-segment zone preserves permissive region extraction",
			zone:       "projects/1234567890/zones/a-b-c-d",
			wantZone:   "a-b-c-d",
			wantRegion: "a-b",
		},
		{
			name:       "uppercase zone accepted permissively",
			zone:       "projects/1234567890/zones/US-CENTRAL1-A",
			wantZone:   "US-CENTRAL1-A",
			wantRegion: "US-CENTRAL1",
		},
		{
			name:    "bare standard region rejected",
			zone:    "us-central1",
			wantErr: true,
		},
		{
			name:    "bare universe-prefixed region rejected",
			zone:    "u-us-east1",
			wantErr: true,
		},
		{
			name:    "short universe-prefixed string rejected",
			zone:    "u-us",
			wantErr: true,
		},
		{
			name:    "double universe prefix rejected",
			zone:    "u-u-us-east1-a",
			wantErr: true,
		},
		{
			name:    "empty segment rejected",
			zone:    "u--east1-a",
			wantErr: true,
		},
		{
			name:    "trailing hyphen rejected",
			zone:    "u-us-east1-",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := NewTestDetector(newFakeMetadataTransport(t, "instance/zone", tc.zone), &FakeOSProvider{})
			zone, region, err := d.GCEAvailabilityZoneAndRegion(t.Context())
			if tc.wantErr {
				assert.Error(t, err)
				assert.Empty(t, zone)
				assert.Empty(t, region)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.wantZone, zone)
			assert.Equal(t, tc.wantRegion, region)
		})
	}
}

func TestRegionFromZoneRejectsMalformedInputs(t *testing.T) {
	for _, zone := range []string{"", "us-central1", "u-us-east1", "u--east1-a", "u-us-east1-"} {
		_, err := RegionFromZone(zone)
		assert.Error(t, err, "zone=%q", zone)
	}
}

func TestGCEAvailabilityZoneAndRegionMalformedZone(t *testing.T) {
	d := NewTestDetector(newFakeMetadataTransport(t,
		"instance/zone", "us-central1",
	), &FakeOSProvider{})
	zone, region, err := d.GCEAvailabilityZoneAndRegion(t.Context())
	assert.Error(t, err)
	assert.Empty(t, zone)
	assert.Empty(t, region)
}

func TestGCEAvailabilityZoneAndRegionNoZone(t *testing.T) {
	d := NewTestDetector(newFakeMetadataTransport(t,
		"instance/zone", "",
	), &FakeOSProvider{})
	zone, region, err := d.GCEAvailabilityZoneAndRegion(t.Context())
	assert.Error(t, err)
	assert.Empty(t, zone)
	assert.Empty(t, region)
}

func TestGCEAvailabilityZoneAndRegionErr(t *testing.T) {
	d := NewTestDetector(&FakeMetadataTransport{
		Err: fmt.Errorf("fake error"),
	}, &FakeOSProvider{})
	zone, region, err := d.GCEAvailabilityZoneAndRegion(t.Context())
	assert.Error(t, err)
	assert.Empty(t, zone)
	assert.Empty(t, region)
}

func TestGCEManagedInstanceGroup(t *testing.T) {
	for _, test := range []struct {
		createdBy string
		mig       *ManagedInstanceGroup
	}{
		{
			"projects/123456789012/zones/us-central1-f/instanceGroupManagers/igm-metadata",
			&ManagedInstanceGroup{
				Name:     "igm-metadata",
				Location: "us-central1-f",
				Type:     Zone,
			},
		},
		{
			"projects/123456789012/regions/us-central1-f/instanceGroupManagers/igm-metadata",
			&ManagedInstanceGroup{
				Name:     "igm-metadata",
				Location: "us-central1-f",
				Type:     Region,
			},
		},
		{
			"projects/123456789012/zones/us-central1-f/someOtherInstanceGroup/igm-metadata",
			&ManagedInstanceGroup{},
		},
		{
			"",
			&ManagedInstanceGroup{},
		},
		{
			"",
			nil,
		},
	} {
		t.Run(test.createdBy, func(t *testing.T) {
			fmpi := newFakeMetadataTransport(t)
			if test.createdBy != "" {
				fmpi.Metadata["instance/attributes/created-by"] = test.createdBy
			}
			if test.mig == nil {
				fmpi.Err = fmt.Errorf("fake error")
			}
			d := NewTestDetector(fmpi, &FakeOSProvider{})
			mig, err := d.GCEManagedInstanceGroup(t.Context())
			if test.mig == nil {
				assert.Error(t, err)
			} else {
				assert.Equal(t, *test.mig, mig)
			}
		})
	}
}

func TestGCEInstanceLabels(t *testing.T) {
	var requestPath string
	computeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestPath = r.URL.Path
		_, _ = w.Write([]byte(`{"labels":{"env":"prod","team":"instrumentation"}}`))
	}))
	defer computeServer.Close()

	d := NewTestDetector(newFakeMetadataTransport(t), &FakeOSProvider{})
	d.httpClient = computeServer.Client()
	d.computeBaseURL = computeServer.URL

	labels, err := d.GCEInstanceLabels(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, map[string]string{
		"env":  "prod",
		"team": "instrumentation",
	}, labels)
	assert.Equal(t, "/projects/my-project/zones/us-central1-a/instances/my-instance", requestPath)
}

func TestGCEInstanceLabelsEmpty(t *testing.T) {
	computeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"machineType":"n1-standard-1"}`))
	}))
	defer computeServer.Close()

	d := NewTestDetector(newFakeMetadataTransport(t), &FakeOSProvider{})
	d.httpClient = computeServer.Client()
	d.computeBaseURL = computeServer.URL

	labels, err := d.GCEInstanceLabels(t.Context())
	assert.NoError(t, err)
	assert.Empty(t, labels)
}

func TestGCEInstanceLabelsErr(t *testing.T) {
	computeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer computeServer.Close()

	d := NewTestDetector(newFakeMetadataTransport(t), &FakeOSProvider{})
	d.httpClient = computeServer.Client()
	d.computeBaseURL = computeServer.URL

	labels, err := d.GCEInstanceLabels(t.Context())
	assert.Error(t, err)
	assert.Nil(t, labels)
}

func TestGCEInstanceLabelsMetadataErr(t *testing.T) {
	for _, missingKey := range []string{
		"project/project-id",
		"instance/zone",
		"instance/name",
	} {
		t.Run(missingKey, func(t *testing.T) {
			fmpi := newFakeMetadataTransport(t)
			delete(fmpi.Metadata, missingKey)
			d := NewTestDetector(fmpi, &FakeOSProvider{})

			labels, err := d.GCEInstanceLabels(t.Context())
			assert.Error(t, err)
			assert.Nil(t, labels)
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestGCEInstanceLabelsDefaultBaseURL(t *testing.T) {
	var requestURL string
	d := NewTestDetector(newFakeMetadataTransport(t), &FakeOSProvider{})
	d.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requestURL = req.URL.String()
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"labels":{"env":"prod"}}`)),
			}, nil
		}),
	}

	labels, err := d.GCEInstanceLabels(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, map[string]string{"env": "prod"}, labels)
	assert.Equal(t, "https://compute.googleapis.com/compute/v1/projects/my-project/zones/us-central1-a/instances/my-instance", requestURL)
}

func TestGCEInstanceLabelsInvalidJSON(t *testing.T) {
	computeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{invalid`))
	}))
	defer computeServer.Close()

	d := NewTestDetector(newFakeMetadataTransport(t), &FakeOSProvider{})
	d.httpClient = computeServer.Client()
	d.computeBaseURL = computeServer.URL

	labels, err := d.GCEInstanceLabels(t.Context())
	assert.Error(t, err)
	assert.Nil(t, labels)
}

func TestGCEInstanceLabelsInvalidBaseURL(t *testing.T) {
	d := NewTestDetector(newFakeMetadataTransport(t), &FakeOSProvider{})
	d.httpClient = &http.Client{}
	d.computeBaseURL = "://invalid-url"

	labels, err := d.GCEInstanceLabels(t.Context())
	assert.Error(t, err)
	assert.Nil(t, labels)
}

func TestGCEInstanceLabelsDefaultClientErr(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/nonexistent/credentials.json")
	d := NewTestDetector(newFakeMetadataTransport(t), &FakeOSProvider{})

	labels, err := d.GCEInstanceLabels(t.Context())
	assert.Error(t, err)
	assert.Nil(t, labels)
}

func TestGCEInstanceLabelsContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	computeServer := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	defer computeServer.Close()

	d := NewTestDetector(newFakeMetadataTransport(t), &FakeOSProvider{})
	d.httpClient = computeServer.Client()
	d.computeBaseURL = computeServer.URL

	labels, err := d.GCEInstanceLabels(ctx)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, labels)
}
