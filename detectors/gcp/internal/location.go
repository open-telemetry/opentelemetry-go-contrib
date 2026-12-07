// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package internal

import (
	"fmt"
	"strings"
)

// classifyLocation classifies a GCP location string as a Region or Zone.
//
// Supported formats:
//   - Standard region: "<geo>-<region>" (e.g., "us-central1")
//   - Standard zone: "<geo>-<region>-<zone>" (e.g., "us-central1-a", "us-west4-ai2b")
//   - Universe-prefixed region: "u-<geo>-<region>" (e.g., "u-us-east1", "u-europe-west1q")
//   - Universe-prefixed zone: "u-<geo>-<region>-<zone>" (e.g., "u-us-east1-b", "u-europe-west1q-a", "u-us-west4-ai2b")
func classifyLocation(location string) (LocationType, error) {
	if location == "" {
		return UndefinedLocation, fmt.Errorf("unrecognized format for cluster location: %v", location)
	}
	trimmed, hasUniversePrefix := strings.CutPrefix(location, "u-")
	parts := strings.Split(trimmed, "-")
	for _, p := range parts {
		if !isLocationSegment(p) {
			return UndefinedLocation, fmt.Errorf("unrecognized format for cluster location: %v", location)
		}
	}
	if hasUniversePrefix && parts[0] == "u" {
		return UndefinedLocation, fmt.Errorf("unrecognized format for cluster location: %v", location)
	}
	switch len(parts) {
	case 2:
		return Region, nil
	case 3:
		return Zone, nil
	default:
		return UndefinedLocation, fmt.Errorf("unrecognized format for cluster location: %v", location)
	}
}

func isLocationSegment(seg string) bool {
	if seg == "" {
		return false
	}
	for i := range len(seg) {
		c := seg[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// RegionFromZone extracts the region from a GCP zone name, supporting both
// standard ("<geo>-<region>-<zone>") and universe-prefixed ("u-<geo>-<region>-<zone>") formats.
func RegionFromZone(zone string) (string, error) {
	locType, err := classifyLocation(zone)
	if err != nil || locType != Zone {
		return "", fmt.Errorf("zone was not in the expected format: [u-]country-region-zone. Got %v", zone)
	}
	return zone[:strings.LastIndexByte(zone, '-')], nil
}
