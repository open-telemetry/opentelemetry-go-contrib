// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !omit_detector_gcp

package detectors

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGCPDetector(t *testing.T) {
	assert.NotNil(t, gcpDetector(nil))
}

func TestGCPDetectorLabelFilter(t *testing.T) {
	// The detector does not expose its filter, so check that configuring
	// patterns changes the detector at all.
	assert.NotEqual(t, gcpDetector(nil), gcpDetector([]*regexp.Regexp{regexp.MustCompile(`^env$`)}))
}
