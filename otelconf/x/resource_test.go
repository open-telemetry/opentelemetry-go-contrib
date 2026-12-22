// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"

	"go.opentelemetry.io/contrib/otelconf/internal/diaglogger"
)

func TestNewResource(t *testing.T) {
	tests := []struct {
		name          string
		config        *Resource
		wantSchemaURL string
		wantAttrs     []attribute.KeyValue
		wantErrT      error
	}{
		{
			name:          "no-resource-configuration",
			wantSchemaURL: resource.Default().SchemaURL(),
		},
		{
			name:          "resource-no-attributes",
			config:        &Resource{},
			wantSchemaURL: "",
		},
		{
			name: "resource-with-empty-detection",
			config: &Resource{
				DetectionDevelopment: &ExperimentalResourceDetection{},
			},
			wantSchemaURL: "",
		},
		{
			name: "resource-with-schema",
			config: &Resource{
				SchemaUrl: new(semconv.SchemaURL),
			},
			wantSchemaURL: semconv.SchemaURL,
		},
		{
			name: "resource-with-attributes",
			config: &Resource{
				Attributes: []AttributeNameValue{
					{Name: string(semconv.ServiceNameKey), Value: "service-a"},
				},
			},
			wantSchemaURL: "",
			wantAttrs:     []attribute.KeyValue{semconv.ServiceName("service-a")},
		},
		{
			name: "resource-with-attributes-and-schema",
			config: &Resource{
				Attributes: []AttributeNameValue{
					{Name: string(semconv.ServiceNameKey), Value: "service-a"},
				},
				SchemaUrl: new(semconv.SchemaURL),
			},
			wantSchemaURL: semconv.SchemaURL,
			wantAttrs:     []attribute.KeyValue{semconv.ServiceName("service-a")},
		},
		{
			name: "resource-with-additional-attributes-and-schema",
			config: &Resource{
				Attributes: []AttributeNameValue{
					{Name: string(semconv.ServiceNameKey), Value: "service-a"},
					{Name: "attr-bool", Value: true},
				},
				SchemaUrl: new(semconv.SchemaURL),
			},
			wantSchemaURL: semconv.SchemaURL,
			wantAttrs: []attribute.KeyValue{
				semconv.ServiceName("service-a"),
				attribute.Bool("attr-bool", true),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := newResource(t.Context(), tt.config, logr.Discard())
			require.ErrorIs(t, err, tt.wantErrT)

			assert.Equal(t, tt.wantSchemaURL, got.SchemaURL())
			assert.Truef(t, got.Set().HasValue(semconv.ServiceNameKey), "should have %q attribute", semconv.ServiceNameKey)
			assert.Truef(t, got.Set().HasValue(semconv.TelemetrySDKNameKey), "should have %q attribute", semconv.TelemetrySDKNameKey)
			assert.Truef(t, got.Set().HasValue(semconv.TelemetrySDKLanguageKey), "should have %q attribute", semconv.TelemetrySDKLanguageKey)
			assert.Truef(t, got.Set().HasValue(semconv.TelemetrySDKVersionKey), "should have %q attribute", semconv.TelemetrySDKVersionKey)
			for _, want := range tt.wantAttrs {
				gotValue, ok := got.Set().Value(want.Key)
				if assert.Truef(t, ok, "should have %q attribute", want.Key) {
					assert.Equalf(t, want.Value, gotValue, "%q attribute value mismatch", want.Key)
				}
			}
		})
	}
}

func TestNewResourceUsesContext(t *testing.T) {
	wantCtx := context.WithValue(t.Context(), ctxKey{}, "resource")
	want := resource.NewSchemaless(attribute.String("from", "builder"))
	got, err := newResourceWithBuilder(wantCtx, &Resource{}, func(ctx context.Context, _ ...resource.Option) (*resource.Resource, error) {
		assert.Same(t, wantCtx, ctx)
		return want, nil
	}, logr.Discard())
	require.NoError(t, err)
	assert.Same(t, want, got)
}

type ctxKey struct{}

func TestResourceOptsWithDetectors(t *testing.T) {
	tests := []struct {
		name                 string
		detectors            []ExperimentalResourceDetector
		wantHostAttributes   bool
		wantOSAttributes     bool
		wantHostIDAttribute  bool
		hostIDFromEC2        bool
		wantProcessAttribute bool
		wantServiceAttribute bool
		wantEC2Attributes    bool
	}{
		{
			name:      "no-detectors",
			detectors: []ExperimentalResourceDetector{},
		},
		{
			name: "host-detector-enabled",
			detectors: []ExperimentalResourceDetector{
				{Host: ExperimentalHostResourceDetector{}},
			},
			wantHostAttributes:  true,
			wantOSAttributes:    true,
			wantHostIDAttribute: true,
		},
		{
			name: "process-detector-only",
			detectors: []ExperimentalResourceDetector{
				{Process: ExperimentalProcessResourceDetector{}},
			},
			wantProcessAttribute: true,
		},
		{
			name: "aws.ec2-detector-only",
			detectors: []ExperimentalResourceDetector{
				{AWSEC2: ExperimentalAWSEC2ResourceDetector{}},
			},
			wantEC2Attributes:   true,
			wantHostAttributes:  true,
			wantHostIDAttribute: true,
			hostIDFromEC2:       true,
		},
		{
			name: "all-local-detectors",
			detectors: []ExperimentalResourceDetector{
				{Container: ExperimentalContainerResourceDetector{}},
				{Host: ExperimentalHostResourceDetector{}},
				{Process: ExperimentalProcessResourceDetector{}},
				{Service: ExperimentalServiceResourceDetector{}},
			},
			wantHostAttributes:   true,
			wantOSAttributes:     true,
			wantHostIDAttribute:  true,
			wantProcessAttribute: true,
			wantServiceAttribute: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, detector := range tt.detectors {
				if detector.AWSEC2 != nil {
					stubIMDS(t)
				}
			}
			config := &Resource{
				DetectionDevelopment: &ExperimentalResourceDetection{
					Detectors: tt.detectors,
				},
			}
			got, err := newResource(t.Context(), config, logr.Discard())
			require.NoError(t, err)
			require.NotNil(t, got)

			attrs := got.Attributes()
			attrSet := make(map[attribute.Key]bool)
			for _, attr := range attrs {
				attrSet[attr.Key] = true
			}

			// host.id detection is best-effort: only require it from local
			// detection when this environment has a detectable host ID. The
			// stubbed EC2 detector always supplies one.
			_, hostIDErr := resource.New(t.Context(), resource.WithHostID())
			wantHostID := tt.wantHostIDAttribute && (hostIDErr == nil || tt.hostIDFromEC2)

			assert.Equal(t, tt.wantHostAttributes, attrSet[semconv.HostNameKey], "should have host.name attribute")
			assert.Equal(t, tt.wantOSAttributes, attrSet[semconv.OSTypeKey], "should have os.type attribute (from WithOS()")
			assert.Equal(t, wantHostID, attrSet[semconv.HostIDKey], "should have host.id attribute")
			assert.Equal(t, tt.wantProcessAttribute, attrSet[semconv.ProcessPIDKey], "should have process.pid attribute")
			assert.Equal(t, tt.wantServiceAttribute, attrSet[semconv.ServiceInstanceIDKey], "should have service.instance.id attribute")
			if tt.wantEC2Attributes {
				assert.True(t, attrSet[semconv.CloudProviderAWS.Key], "should have cloud.provider attribute")
				assert.True(t, attrSet[semconv.CloudPlatformAWSEC2.Key], "should have cloud.platform attribute")
				assert.True(t, attrSet[semconv.HostIDKey], "should have host.id attribute")
			}
		})
	}
}

func TestResourceOptsWithAWSDetectors(t *testing.T) {
	tests := []struct {
		name     string
		detector ExperimentalResourceDetector
	}{
		{
			name:     "aws.ec2",
			detector: ExperimentalResourceDetector{AWSEC2: ExperimentalAWSEC2ResourceDetector{}},
		},
		{
			name:     "aws.ecs",
			detector: ExperimentalResourceDetector{AWSECS: ExperimentalAWSECSResourceDetector{}},
		},
		{
			name:     "aws.eks",
			detector: ExperimentalResourceDetector{AWSEKS: ExperimentalAWSEKSResourceDetector{}},
		},
		{
			name:     "aws.lambda",
			detector: ExperimentalResourceDetector{AWSLambda: ExperimentalAWSLambdaResourceDetector{}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Len(t, resourceOpts([]ExperimentalResourceDetector{tt.detector}, logr.Discard()), 1)
		})
	}
}

func TestResourceOptsGCP(t *testing.T) {
	opts := resourceOpts([]ExperimentalResourceDetector{
		{GCP: ExperimentalGCPResourceDetector{}},
	}, logr.Discard())
	assert.Len(t, opts, 1)
}

func TestResourceOptsAzureVM(t *testing.T) {
	opts := resourceOpts([]ExperimentalResourceDetector{
		{AzureVM: ExperimentalAzureVMResourceDetector{}},
	}, logr.Discard())
	assert.Len(t, opts, 1)
}

func TestNewResourceWithDetectionAttributesFilter(t *testing.T) {
	tests := []struct {
		name     string
		attrs    *IncludeExclude
		wantHost bool
		wantOS   bool
	}{
		{
			name:     "no-filter",
			wantHost: true,
			wantOS:   true,
		},
		{
			name: "include-host-only",
			attrs: &IncludeExclude{
				Included: []string{string(semconv.HostNameKey)},
			},
			wantHost: true,
		},
		{
			name: "exclude-os",
			attrs: &IncludeExclude{
				Excluded: []string{string(semconv.OSTypeKey)},
			},
			wantHost: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := newResource(t.Context(), &Resource{
				DetectionDevelopment: &ExperimentalResourceDetection{
					Detectors: []ExperimentalResourceDetector{
						{Host: ExperimentalHostResourceDetector{}},
					},
					Attributes: tt.attrs,
				},
			}, logr.Discard())
			require.NoError(t, err)

			attrs := got.Attributes()
			attrSet := make(map[attribute.Key]bool)
			for _, attr := range attrs {
				attrSet[attr.Key] = true
			}

			assert.Equal(t, tt.wantHost, attrSet[semconv.HostNameKey])
			assert.Equal(t, tt.wantOS, attrSet[semconv.OSTypeKey])
		})
	}
}

func TestNewResourceWithDetectionAttributesFilterDoesNotApplyToConfiguredAttributes(t *testing.T) {
	got, err := newResource(t.Context(), &Resource{
		Attributes: []AttributeNameValue{
			{Name: "custom", Value: "value"},
		},
		DetectionDevelopment: &ExperimentalResourceDetection{
			Detectors: []ExperimentalResourceDetector{
				{Host: ExperimentalHostResourceDetector{}},
			},
			Attributes: &IncludeExclude{
				Included: []string{string(semconv.HostNameKey)},
				Excluded: []string{"custom"},
			},
		},
	}, logr.Discard())
	require.NoError(t, err)

	gotAttrs := attrMap(got.Attributes())
	assert.Contains(t, gotAttrs, attribute.Key("custom"))
	assert.Contains(t, gotAttrs, semconv.HostNameKey)
	assert.NotContains(t, gotAttrs, semconv.OSTypeKey)
}

func TestNewResourceWithDetectionAttributesFilterRemovesDetectedSchema(t *testing.T) {
	schemaURL := "https://example.com/schema"
	got, err := newResource(t.Context(), &Resource{
		SchemaUrl: new(schemaURL),
		DetectionDevelopment: &ExperimentalResourceDetection{
			Detectors: []ExperimentalResourceDetector{
				{Host: ExperimentalHostResourceDetector{}},
			},
			Attributes: &IncludeExclude{
				Included: []string{"unmatched.attribute"},
			},
		},
	}, logr.Discard())
	require.NoError(t, err)

	assert.Equal(t, schemaURL, got.SchemaURL())
	assert.NotContains(t, attrMap(got.Attributes()), semconv.HostNameKey)
	assert.NotContains(t, attrMap(got.Attributes()), semconv.OSTypeKey)
}

func TestNewResourceWithDetectionDoesNotOverrideConfiguredAttributes(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "detected-service")

	got, err := newResource(t.Context(), &Resource{
		Attributes: []AttributeNameValue{
			{Name: string(semconv.ServiceNameKey), Value: "configured-service"},
		},
		DetectionDevelopment: &ExperimentalResourceDetection{
			Detectors: []ExperimentalResourceDetector{
				{Service: ExperimentalServiceResourceDetector{}},
			},
		},
	}, logr.Discard())
	require.NoError(t, err)

	gotAttrs := attrMap(got.Attributes())
	assert.Equal(t, "configured-service", gotAttrs[semconv.ServiceNameKey].AsString())
	assert.Contains(t, gotAttrs, semconv.ServiceInstanceIDKey)
}

func TestNewResourceWithDetectionAttributesFilterOverlap(t *testing.T) {
	got, err := newResource(t.Context(), &Resource{
		DetectionDevelopment: &ExperimentalResourceDetection{
			Detectors: []ExperimentalResourceDetector{
				{Host: ExperimentalHostResourceDetector{}},
			},
			Attributes: &IncludeExclude{
				Included: []string{"host.*"},
				Excluded: []string{"host.*"},
			},
		},
	}, logr.Discard())
	require.NoError(t, err)
	assert.True(t, got.Set().HasValue(semconv.ServiceNameKey))
	assert.False(t, got.Set().HasValue(semconv.HostNameKey))
}

func stubIMDS(t *testing.T) {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest/api/token":
			_, _ = w.Write([]byte("token"))
		case "/latest/dynamic/instance-identity/document":
			_, _ = w.Write([]byte(`{
				"accountId": "123456789012",
				"architecture": "x86_64",
				"availabilityZone": "us-west-2b",
				"imageId": "ami-5fb8c835",
				"instanceId": "i-1234567890abcdef0",
				"instanceType": "t2.micro",
				"pendingTime": "2016-11-19T16:32:11Z",
				"privateIp": "10.158.112.84",
				"region": "us-west-2",
				"version": "2017-09-30"
			}`))
		case "/latest/meta-data/hostname":
			_, _ = w.Write([]byte("ip-12-34-56-78.us-west-2.compute.internal"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", server.URL)
}

func attrMap(attrs []attribute.KeyValue) map[attribute.Key]attribute.Value {
	attrSet := make(map[attribute.Key]attribute.Value, len(attrs))
	for _, attr := range attrs {
		attrSet[attr.Key] = attr.Value
	}
	return attrSet
}

func TestHostIDDetector(t *testing.T) {
	// stubHostID replaces the package-level detection function for one test.
	stubHostID := func(t *testing.T, detect func(context.Context) (*resource.Resource, error)) {
		t.Helper()
		orig := hostIDDetect
		hostIDDetect = detect
		t.Cleanup(func() { hostIDDetect = orig })
	}

	t.Run("successful detection is passed through", func(t *testing.T) {
		want := resource.NewWithAttributes(semconv.SchemaURL, semconv.HostID("test-host-id"))
		stubHostID(t, func(context.Context) (*resource.Resource, error) {
			return want, nil
		})

		got, err := hostIDDetector{logger: logr.Discard()}.Detect(t.Context())
		require.NoError(t, err)
		assert.Same(t, want, got)
	})

	// Both cases build their logger with diaglogger.New, the logger the SDK
	// derives from log_level, so what the test filters is what a user gets.
	t.Run("failed detection is logged at debug level and is non-fatal", func(t *testing.T) {
		var out bytes.Buffer
		logger, err := diaglogger.New(string(SeverityNumberDebug), &out)
		require.NoError(t, err)

		detectErr := errors.New("no host id available")
		stubHostID(t, func(context.Context) (*resource.Resource, error) {
			return nil, detectErr
		})

		got, err := hostIDDetector{logger: logger}.Detect(t.Context())
		require.NoError(t, err)
		assert.NotNil(t, got)
		assert.Empty(t, got.Attributes())

		logged := out.String()
		assert.Contains(t, logged, "host ID detection failed")
		assert.Contains(t, logged, detectErr.Error())
		assert.Equal(t, 1, strings.Count(logged, "host ID detection failed"), "logged once")
	})

	t.Run("a logger above debug level stays quiet", func(t *testing.T) {
		var out bytes.Buffer
		logger, err := diaglogger.New(string(SeverityNumberInfo), &out)
		require.NoError(t, err)

		stubHostID(t, func(context.Context) (*resource.Resource, error) {
			return nil, errors.New("no host id available")
		})

		got, err := hostIDDetector{logger: logger}.Detect(t.Context())
		require.NoError(t, err)
		assert.NotNil(t, got)
		assert.Empty(t, out.String())
	})
}
