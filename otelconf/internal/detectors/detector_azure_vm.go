// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !omit_detector_azure_vm

package detectors

import (
	"regexp"

	"go.opentelemetry.io/otel/sdk/resource"

	azurevmdetector "go.opentelemetry.io/contrib/detectors/azure/azurevm"
)

func azurevmDetector(tags []*regexp.Regexp) resource.Detector {
	if len(tags) == 0 {
		return azurevmdetector.NewResourceDetector()
	}
	return azurevmdetector.NewResourceDetector(azurevmdetector.WithTagKeyFilter(matchAny(tags)))
}
