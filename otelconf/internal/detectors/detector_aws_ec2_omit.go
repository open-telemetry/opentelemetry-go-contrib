// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build omit_detector_aws_ec2

package detectors

import (
	"regexp"

	"go.opentelemetry.io/otel/sdk/resource"
)

func ec2Detector([]*regexp.Regexp) resource.Detector {
	return nil
}
