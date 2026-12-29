// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package x provides experimental OpenTelemetry declarative configuration support.
// Use [ParseYAML] to parse a configuration and [NewSDK] to create the configured
// SDK components.
//
// # Cloud resource detector options
//
// The aws.ec2 and azure.vm resource detectors accept a "tags" option, and the
// gcp resource detector accepts a "labels" option. Each is a list of unanchored
// regular expressions matched against the tag or label keys:
//
//	resource:
//	  detection/development:
//	    detectors:
//	      - aws.ec2:
//	          tags: ["^Environment$", "^Name$"]
//	      - gcp:
//	          labels: ["^env$"]
//
// Matches are reported as ec2.tag.<key>, azure.tag.<key> and
// gcp.gce.instance.labels.<key> resource attributes.
//
// EC2 tags require access to tags in instance metadata; if it is not enabled,
// no tags are reported. GCE labels require the compute.instances.get permission
// and the compute.readonly or cloud-platform access scope; without them,
// [NewSDK] and [CreateSDK] return an error.
package x
