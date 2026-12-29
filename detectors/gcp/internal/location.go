// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package internal

import (
	"fmt"
	"slices"
	"strings"
)

// splitLocation strips an optional "u-" universe prefix and splits a GCP
// location string on "-". It returns ok=false if any segment is empty or the
// "u-" prefix is repeated.
func splitLocation(location string) (parts []string, hasUniversePrefix, ok bool) {
	trimmed, hasUniversePrefix := strings.CutPrefix(location, "u-")
	parts = strings.Split(trimmed, "-")
	if slices.Contains(parts, "") {
		return nil, false, false
	}
	if hasUniversePrefix && parts[0] == "u" {
		return nil, false, false
	}
	return parts, hasUniversePrefix, true
}

// classifyLocation classifies a GCP location string as a Region or Zone.
//
// Supported formats:
//   - Standard region: "<geo>-<region>" (e.g., "us-central1")
//   - Standard zone: "<geo>-<region>-<zone>" (e.g., "us-central1-a", "us-west4-ai2b")
//   - Universe-prefixed region: "u-<geo>-<region>" (e.g., "u-us-east1", "u-europe-west1q")
//   - Universe-prefixed zone: "u-<geo>-<region>-<zone>" (e.g., "u-us-east1-b", "u-europe-west1q-a", "u-us-west4-ai2b")
func classifyLocation(location string) LocationType {
	parts, _, ok := splitLocation(location)
	if !ok {
		return UndefinedLocation
	}
	switch len(parts) {
	case 2:
		return Region
	case 3:
		return Zone
	default:
		return UndefinedLocation
	}
}

// RegionFromZone extracts the region from a GCP zone name, supporting both
// standard ("<geo>-<region>-<zone>") and universe-prefixed
// ("u-<geo>-<region>-<zone>") formats.
func RegionFromZone(zone string) (string, error) {
	parts, hasUniversePrefix, ok := splitLocation(zone)
	if !ok || len(parts) < 3 {
		return "", fmt.Errorf("zone was not in the expected format: [u-]country-region-zone. Got %v", zone)
	}
	region := parts[0] + "-" + parts[1]
	if hasUniversePrefix {
		return "u-" + region, nil
	}
	return region, nil
}
