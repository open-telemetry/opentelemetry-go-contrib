// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !omit_detector_azure_vm

package detectors

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAzureVMDetector(t *testing.T) {
	assert.NotNil(t, azurevmDetector(nil))
}

func TestAzureVMDetectorTagFilter(t *testing.T) {
	// The detector does not expose its filter, so check that configuring
	// patterns changes the detector at all.
	assert.NotEqual(t, azurevmDetector(nil), azurevmDetector([]*regexp.Regexp{regexp.MustCompile(`^team$`)}))
}
