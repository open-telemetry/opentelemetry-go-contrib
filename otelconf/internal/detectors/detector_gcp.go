// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !omit_detector_gcp

package detectors

import (
	"regexp"

	"go.opentelemetry.io/otel/sdk/resource"

	gcpdetector "go.opentelemetry.io/contrib/detectors/gcp"
)

func gcpDetector(labels []*regexp.Regexp) resource.Detector {
	if len(labels) == 0 {
		return gcpdetector.NewDetector()
	}
	return gcpdetector.NewDetectorWithOptions(gcpdetector.WithGCEInstanceLabelKeyFilter(matchAny(labels)))
}
