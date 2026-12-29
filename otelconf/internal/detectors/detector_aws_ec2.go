// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !omit_detector_aws_ec2

package detectors

import (
	"regexp"

	"go.opentelemetry.io/otel/sdk/resource"

	ec2detector "go.opentelemetry.io/contrib/detectors/aws/ec2/v2"
)

func ec2Detector(tags []*regexp.Regexp) resource.Detector {
	if len(tags) == 0 {
		return ec2detector.NewResourceDetector()
	}
	return ec2detector.NewResourceDetectorWithOptions(ec2detector.WithIMDSTags(tags...))
}
