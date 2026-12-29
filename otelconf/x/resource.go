// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"

	"go.opentelemetry.io/contrib/otelconf/internal/detectors"
	"go.opentelemetry.io/contrib/otelconf/internal/kv"
)

func resourceOpts(resourceDetectors []ExperimentalResourceDetector) ([]resource.Option, error) {
	opts := []resource.Option{}
	var errs []error
	for _, d := range resourceDetectors {
		ec2Tags, err := detectorPatterns("aws.ec2", "tags", d.AWSEC2)
		errs = append(errs, err)
		azureVMTags, err := detectorPatterns("azure.vm", "tags", d.AzureVM)
		errs = append(errs, err)
		gcpLabels, err := detectorPatterns("gcp", "labels", d.GCP)
		errs = append(errs, err)

		opts = append(opts, detectors.Options(detectors.Detector{
			AWSEC2:      d.AWSEC2 != nil,
			AWSEC2Tags:  ec2Tags,
			AWSECS:      d.AWSECS != nil,
			AWSEKS:      d.AWSEKS != nil,
			AWSLambda:   d.AWSLambda != nil,
			AzureVM:     d.AzureVM != nil,
			AzureVMTags: azureVMTags,
			GCP:         d.GCP != nil,
			GCPLabels:   gcpLabels,
		})...)

		if d.Container != nil {
			opts = append(opts, resource.WithContainer())
		}
		if d.Host != nil {
			opts = append(opts, resource.WithHost(), resource.WithOS())
		}
		if d.Process != nil {
			opts = append(opts, resource.WithProcess())
		}
		if d.Service != nil {
			opts = append(opts, resource.WithService())
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return opts, nil
}

// detectorPatterns compiles the regular expressions configured under option.
// Other keys are ignored.
func detectorPatterns(name, option string, cfg map[string]any) ([]*regexp.Regexp, error) {
	var exprs []string
	switch v := cfg[option].(type) {
	case nil:
		return nil, nil
	case []string:
		exprs = v
	case []any:
		for _, item := range v {
			expr, ok := item.(string)
			if !ok {
				return nil, newErrInvalid(fmt.Sprintf("%s: %s must be a list of regular expressions", name, option))
			}
			exprs = append(exprs, expr)
		}
	default:
		return nil, newErrInvalid(fmt.Sprintf("%s: %s must be a list of regular expressions", name, option))
	}

	patterns := make([]*regexp.Regexp, 0, len(exprs))
	for _, expr := range exprs {
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, errors.Join(newErrInvalid(fmt.Sprintf("%s: invalid %s regular expression %q", name, option, expr)), err)
		}
		patterns = append(patterns, re)
	}
	return patterns, nil
}

type resourceBuilder func(context.Context, ...resource.Option) (*resource.Resource, error)

func newResource(ctx context.Context, r *Resource) (*resource.Resource, error) {
	return newResourceWithBuilder(ctx, r, resource.New)
}

func newResourceWithBuilder(ctx context.Context, r *Resource, build resourceBuilder) (*resource.Resource, error) {
	if r == nil {
		return resource.DefaultWithContext(ctx), nil
	}

	attrs := make([]attribute.KeyValue, 0, len(r.Attributes))
	for _, v := range r.Attributes {
		attrs = append(attrs, kv.FromNameValue(v.Name, v.Value))
	}

	var schema string
	if r.SchemaUrl != nil {
		schema = *r.SchemaUrl
	}
	opts := []resource.Option{
		resource.WithAttributes(resource.DefaultWithContext(ctx).Attributes()...),
		resource.WithAttributes(attrs...),
		resource.WithSchemaURL(schema),
	}

	result, err := build(ctx, opts...)
	if err != nil {
		return nil, err
	}

	if r.DetectionDevelopment == nil {
		return result, nil
	}

	detected, err := newDetectedResource(ctx, r.DetectionDevelopment, build)
	if detected == nil {
		return result, err
	}

	merged, mergeErr := resource.Merge(detected, result)
	return merged, errors.Join(err, mergeErr)
}

func newDetectedResource(ctx context.Context, detection *ExperimentalResourceDetection, build resourceBuilder) (*resource.Resource, error) {
	filter := newIncludeExcludeFilter(detection.Attributes)

	opts, err := resourceOpts(detection.Detectors)
	if err != nil {
		return nil, err
	}
	if len(opts) == 0 {
		return resource.NewSchemaless(), nil
	}

	detected, err := build(ctx, opts...)
	if detected == nil {
		return nil, err
	}

	attrs := detected.Attributes()
	filtered := make([]attribute.KeyValue, 0, len(attrs))
	for _, attr := range attrs {
		if filter(attr) {
			filtered = append(filtered, attr)
		}
	}
	if len(filtered) == 0 {
		return resource.NewSchemaless(), err
	}

	return resource.NewWithAttributes(detected.SchemaURL(), filtered...), err
}
