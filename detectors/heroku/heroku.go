// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package heroku

import (
	"context"
	"errors"
	"fmt"
	"os"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

// Environment variables set by the Heroku Dyno Metadata feature, see
// https://devcenter.heroku.com/articles/dyno-metadata.
const (
	appIDEnvVar            = "HEROKU_APP_ID"
	appNameEnvVar          = "HEROKU_APP_NAME"
	dynoIDEnvVar           = "HEROKU_DYNO_ID"
	releaseCreatedAtEnvVar = "HEROKU_RELEASE_CREATED_AT"
	releaseVersionEnvVar   = "HEROKU_RELEASE_VERSION"
	slugCommitEnvVar       = "HEROKU_SLUG_COMMIT"
)

// Compile-time interface assertion.
var _ resource.Detector = (*ResourceDetector)(nil)

type config struct {
	filter attribute.Filter
}

// Option configures a [ResourceDetector].
type Option interface {
	apply(*config)
}

type optionFunc func(*config)

func (f optionFunc) apply(c *config) { f(c) }

// WithAttributeFilter sets a filter that controls which detected attributes are
// included in the returned resource. Only attributes for which filter returns
// true are included. By default all attributes are included.
func WithAttributeFilter(filter attribute.Filter) Option {
	return optionFunc(func(c *config) { c.filter = filter })
}

// ResourceDetector collects resource information of Heroku dynos.
type ResourceDetector struct {
	cfg config
}

// NewResourceDetector returns a [resource.Detector] that detects resource
// attributes on Heroku dynos.
func NewResourceDetector(opts ...Option) *ResourceDetector {
	var cfg config
	for _, opt := range opts {
		opt.apply(&cfg)
	}
	return &ResourceDetector{cfg: cfg}
}

// Detect collects resource attributes available when running on Heroku.
func (d *ResourceDetector) Detect(context.Context) (*resource.Resource, error) {
	appID := os.Getenv(appIDEnvVar)
	dynoID := os.Getenv(dynoIDEnvVar)
	if appID == "" && dynoID == "" {
		return resource.Empty(), nil
	}

	attrs := []attribute.KeyValue{semconv.CloudProviderHeroku}
	var errs []error
	if appID != "" {
		attrs = append(attrs, semconv.HerokuAppID(appID))
	} else {
		errs = append(errs, errors.New(appIDEnvVar+" not set"))
	}
	if dynoID != "" {
		attrs = append(attrs, semconv.ServiceInstanceID(dynoID))
	} else {
		errs = append(errs, errors.New(dynoIDEnvVar+" not set"))
	}
	if v := os.Getenv(appNameEnvVar); v != "" {
		attrs = append(attrs, semconv.ServiceName(v))
	}
	if v := os.Getenv(releaseVersionEnvVar); v != "" {
		attrs = append(attrs, semconv.ServiceVersion(v))
	}
	if v := os.Getenv(releaseCreatedAtEnvVar); v != "" {
		attrs = append(attrs, semconv.HerokuReleaseCreationTimestamp(v))
	}
	if v := os.Getenv(slugCommitEnvVar); v != "" {
		attrs = append(attrs, semconv.HerokuReleaseCommit(v))
	}

	if d.cfg.filter != nil {
		filtered := attrs[:0]
		for _, kv := range attrs {
			if d.cfg.filter(kv) {
				filtered = append(filtered, kv)
			}
		}
		attrs = filtered
	}

	res := resource.NewWithAttributes(semconv.SchemaURL, attrs...)
	if len(errs) > 0 {
		return res, fmt.Errorf("%w: %v", resource.ErrPartialResource, errs)
	}
	return res, nil
}
