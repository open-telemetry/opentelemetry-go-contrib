// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Copyright 2024 Google LLC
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

// This provides an always-passing test that simply logs the detected environment in which it is run.
// To run it on an arbitrary machine, build a test binary:
//
// go test -c -tags print -o gcp.test ./internal
//
// and then copy it to a test VM and run:
//
// ./gcp.test -test.v -test.run TestDetectorPrint

//go:build print

package internal

import (
	"testing"
)

func TestDetectorPrint(t *testing.T) {
	d := NewDetector()
	t.Logf("CloudPlatform: %+v", d.CloudPlatform(t.Context()))
	log := func(label, v any, err error) {
		t.Helper()
		if err != nil {
			t.Logf("%s returned err %v", label, err)
		} else {
			t.Logf("%s = %+v", label, v)
		}
	}
	v, err := d.ProjectID(t.Context())
	log("ProjectID", v, err)
	v, err = d.AppEngineServiceInstance(t.Context())
	log("AppEngineServiceInstance", v, err)
	v, err = d.AppEngineServiceName(t.Context())
	log("AppEngineServiceName", v, err)
	v, err = d.AppEngineServiceVersion(t.Context())
	log("AppEngineServiceVersion", v, err)
	v, err = d.AppEngineStandardAvailabilityZone(t.Context())
	log("AppEngineStandardAvailabilityZone", v, err)
	v, err = d.AppEngineStandardCloudRegion(t.Context())
	log("AppEngineStandardCloudRegion", v, err)
	v1, v2, err := d.AppEngineFlexAvailabilityZoneAndRegion(t.Context())
	log("AppEngineFlexAvailabilityZoneAndRegion.Zone", v1, err)
	log("AppEngineFlexAvailabilityZoneAndRegion.Region", v2, err)
	v, err = d.BareMetalSolutionCloudRegion(t.Context())
	log("BareMetalSolutionCloudRegion", v, err)
	v, err = d.BareMetalSolutionInstanceID(t.Context())
	log("BareMetalSolutionInstanceID", v, err)
	v, err = d.BareMetalSolutionProjectID(t.Context())
	log("BareMetalSolutionProjectID", v, err)
	v, err = d.CloudRunJobExecution(t.Context())
	log("CloudRunJobExecution", v, err)
	v, err = d.CloudRunJobTaskIndex(t.Context())
	log("CloudRunJobTaskIndex", v, err)
	v, err = d.FaaSCloudRegion(t.Context())
	log("FaaSCloudRegion", v, err)
	v, err = d.FaaSAvailabilityZone(t.Context())
	log("FaaSAvailabilityZone", v, err)
	v, err = d.FaaSID(t.Context())
	log("FaaSID", v, err)
	v, err = d.FaaSName(t.Context())
	log("FaaSName", v, err)
	v, err = d.FaaSVersion(t.Context())
	log("FaaSVersion", v, err)
	v1, v2, err = d.GCEAvailabilityZoneAndRegion(t.Context())
	log("GCEAvailabilityZoneAndRegion.Zone", v1, err)
	log("GCEAvailabilityZoneAndRegion.Region", v2, err)
	v, err = d.GCEHostID(t.Context())
	log("GCEHostID", v, err)
	v, err = d.GCEHostName(t.Context())
	log("GCEHostName", v, err)
	v, err = d.GCEHostType(t.Context())
	log("GCEHostType", v, err)
	v, err = d.GCEInstanceHostname(t.Context())
	log("GCEInstanceHostname", v, err)
	v, err = d.GCEInstanceName(t.Context())
	log("GCEInstanceName", v, err)
	mig, err := d.GCEManagedInstanceGroup(t.Context())
	log("GCEManagedInstanceGroup", mig, err)
	loc, locType, err := d.GKEAvailabilityZoneOrRegion(t.Context())
	log("GKEAvailabilityZoneOrRegion.Location", loc, err)
	log("GKEAvailabilityZoneOrRegion.Type", locType, err)
	v, err = d.GKEClusterName(t.Context())
	log("GKEClusterName", v, err)
	v, err = d.GKEHostID(t.Context())
	log("GKEHostID", v, err)
}
