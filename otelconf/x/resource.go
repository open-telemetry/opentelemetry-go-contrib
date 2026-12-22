// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"context"
	"errors"

	"github.com/go-logr/logr"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"

	"go.opentelemetry.io/contrib/otelconf/internal/detectors"
	"go.opentelemetry.io/contrib/otelconf/internal/kv"
)

func resourceOpts(resourceDetectors []ExperimentalResourceDetector, logger logr.Logger) []resource.Option {
	opts := []resource.Option{}
	for _, d := range resourceDetectors {
		opts = append(opts, detectors.Options(detectors.Detector{
			AWSEC2:    d.AWSEC2 != nil,
			AWSECS:    d.AWSECS != nil,
			AWSEKS:    d.AWSEKS != nil,
			AWSLambda: d.AWSLambda != nil,
			AzureVM:   d.AzureVM != nil,
			GCP:       d.GCP != nil,
		})...)

		if d.Container != nil {
			opts = append(opts, resource.WithContainer())
		}
		if d.Host != nil {
			opts = append(opts, resource.WithHost(), resource.WithOS(), resource.WithDetectors(hostIDDetector{logger: logger}))
		}
		if d.Process != nil {
			opts = append(opts, resource.WithProcess())
		}
		if d.Service != nil {
			opts = append(opts, resource.WithService())
		}
	}
	return opts
}

// hostIDDetect reads the host ID from the SDK. It is a package-level variable so
// tests can replace it, following the pattern in
// go.opentelemetry.io/otel/sdk/resource/host_id.go.
var hostIDDetect = func(ctx context.Context) (*resource.Resource, error) {
	return resource.New(ctx, resource.WithHostID())
}

// hostIDDetector wraps the SDK host ID detector so that host ID detection is
// best-effort: a failure is logged at debug level and the detector reports no
// attributes, since a stable host ID is not available in every environment (for
// example, containers). Reporting it through the error handler would raise it to
// error level, which is too noisy for something the SDK can work without.
type hostIDDetector struct {
	logger logr.Logger
}

// Detect implements resource.Detector.
func (d hostIDDetector) Detect(ctx context.Context) (*resource.Resource, error) {
	res, err := hostIDDetect(ctx)
	if err != nil {
		d.logger.V(8).Info("host ID detection failed", "error", err)
		return resource.NewSchemaless(), nil
	}
	return res, nil
}

type resourceBuilder func(context.Context, ...resource.Option) (*resource.Resource, error)

func newResource(ctx context.Context, r *Resource, logger logr.Logger) (*resource.Resource, error) {
	return newResourceWithBuilder(ctx, r, resource.New, logger)
}

func newResourceWithBuilder(ctx context.Context, r *Resource, build resourceBuilder, logger logr.Logger) (*resource.Resource, error) {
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

	detected, err := newDetectedResource(ctx, r.DetectionDevelopment, build, logger)
	if detected == nil {
		return result, err
	}

	merged, mergeErr := resource.Merge(detected, result)
	return merged, errors.Join(err, mergeErr)
}

func newDetectedResource(ctx context.Context, detection *ExperimentalResourceDetection, build resourceBuilder, logger logr.Logger) (*resource.Resource, error) {
	filter := newIncludeExcludeFilter(detection.Attributes)

	opts := resourceOpts(detection.Detectors, logger)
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
