// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package detectors contains functionality to return resource
// detectors that can be disabled via go build tags to avoid taking
// on additional dependencies at compile time.
package detectors

import (
	"regexp"
	"slices"

	"go.opentelemetry.io/otel/sdk/resource"
)

type Detector struct {
	AWSEC2      bool
	AWSEC2Tags  []*regexp.Regexp
	AWSECS      bool
	AWSEKS      bool
	AWSLambda   bool
	AzureVM     bool
	AzureVMTags []*regexp.Regexp
	GCP         bool
	GCPLabels   []*regexp.Regexp
}

func matchAny(patterns []*regexp.Regexp) func(string) bool {
	return func(key string) bool {
		return slices.ContainsFunc(patterns, func(re *regexp.Regexp) bool { return re.MatchString(key) })
	}
}

func Options(d Detector) []resource.Option {
	opts := []resource.Option{}
	if d.AWSEC2 {
		opts = append(opts, resource.WithDetectors(ec2Detector(d.AWSEC2Tags)))
	}
	if d.AWSECS {
		opts = append(opts, resource.WithDetectors(ecsDetector()))
	}
	if d.AWSEKS {
		opts = append(opts, resource.WithDetectors(eksDetector()))
	}
	if d.AWSLambda {
		opts = append(opts, resource.WithDetectors(awsLambdaDetector()))
	}
	if d.AzureVM {
		opts = append(opts, resource.WithDetectors(azurevmDetector(d.AzureVMTags)))
	}
	if d.GCP {
		opts = append(opts, resource.WithDetectors(gcpDetector(d.GCPLabels)))
	}
	return opts
}
