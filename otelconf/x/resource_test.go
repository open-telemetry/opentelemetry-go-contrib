// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package x

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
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
			got, err := newResource(t.Context(), tt.config)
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
	})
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
			wantHostAttributes: true,
			wantOSAttributes:   true,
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
			wantEC2Attributes:  true,
			wantHostAttributes: true,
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
			got, err := newResource(t.Context(), config)
			require.NoError(t, err)
			require.NotNil(t, got)

			attrs := got.Attributes()
			attrSet := make(map[attribute.Key]bool)
			for _, attr := range attrs {
				attrSet[attr.Key] = true
			}

			assert.Equal(t, tt.wantHostAttributes, attrSet[semconv.HostNameKey], "should have host.name attribute")
			assert.Equal(t, tt.wantOSAttributes, attrSet[semconv.OSTypeKey], "should have os.type attribute (from WithOS()")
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
			opts, err := resourceOpts([]ExperimentalResourceDetector{tt.detector})
			require.NoError(t, err)
			assert.Len(t, opts, 1)
		})
	}
}

func TestResourceOptsGCP(t *testing.T) {
	opts, err := resourceOpts([]ExperimentalResourceDetector{
		{GCP: ExperimentalGCPResourceDetector{}},
	})
	require.NoError(t, err)
	assert.Len(t, opts, 1)
}

func TestResourceOptsAzureVM(t *testing.T) {
	opts, err := resourceOpts([]ExperimentalResourceDetector{
		{AzureVM: ExperimentalAzureVMResourceDetector{}},
	})
	require.NoError(t, err)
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
			})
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
	})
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
	})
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
	})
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
	})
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
		case "/latest/meta-data/tags/instance":
			_, _ = w.Write([]byte("Environment\nName\nOwner"))
		case "/latest/meta-data/tags/instance/Environment":
			_, _ = w.Write([]byte("staging"))
		case "/latest/meta-data/tags/instance/Name":
			_, _ = w.Write([]byte("web-1"))
		case "/latest/meta-data/tags/instance/Owner":
			_, _ = w.Write([]byte("someone@example.com"))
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

func TestNewResourceWithAWSEC2Tags(t *testing.T) {
	tests := []struct {
		name     string
		detector ExperimentalAWSEC2ResourceDetector
		want     map[string]string
	}{
		{
			name:     "no-tags-option",
			detector: ExperimentalAWSEC2ResourceDetector{},
			want:     map[string]string{},
		},
		{
			name:     "selected-tags",
			detector: ExperimentalAWSEC2ResourceDetector{"tags": []any{"^Environment$", "^Name$"}},
			want:     map[string]string{"ec2.tag.Environment": "staging", "ec2.tag.Name": "web-1"},
		},
		{
			name:     "empty-tags",
			detector: ExperimentalAWSEC2ResourceDetector{"tags": []any{}},
			want:     map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubIMDS(t)
			got, err := newResource(t.Context(), &Resource{
				DetectionDevelopment: &ExperimentalResourceDetection{
					Detectors: []ExperimentalResourceDetector{{AWSEC2: tt.detector}},
				},
			})
			require.NoError(t, err)

			tags := map[string]string{}
			for _, kv := range got.Attributes() {
				if strings.HasPrefix(string(kv.Key), "ec2.tag.") {
					tags[string(kv.Key)] = kv.Value.AsString()
				}
			}
			assert.Equal(t, tt.want, tags)
		})
	}
}

func TestResourceOptsInvalidDetectorOptions(t *testing.T) {
	tests := []struct {
		name     string
		detector ExperimentalResourceDetector
		wantErr  string
	}{
		{
			name:     "invalid-aws.ec2-tag-regex",
			detector: ExperimentalResourceDetector{AWSEC2: ExperimentalAWSEC2ResourceDetector{"tags": []any{"("}}},
			wantErr:  `aws.ec2: invalid tags regular expression "("`,
		},
		{
			name:     "aws.ec2-tags-not-a-list",
			detector: ExperimentalResourceDetector{AWSEC2: ExperimentalAWSEC2ResourceDetector{"tags": "^Name$"}},
			wantErr:  "aws.ec2: tags must be a list of regular expressions",
		},
		{
			name:     "aws.ec2-tags-not-strings",
			detector: ExperimentalResourceDetector{AWSEC2: ExperimentalAWSEC2ResourceDetector{"tags": []any{1}}},
			wantErr:  "aws.ec2: tags must be a list of regular expressions",
		},
		{
			name:     "invalid-azure.vm-tag-regex",
			detector: ExperimentalResourceDetector{AzureVM: ExperimentalAzureVMResourceDetector{"tags": []any{"["}}},
			wantErr:  `azure.vm: invalid tags regular expression "["`,
		},
		{
			name:     "invalid-gcp-label-regex",
			detector: ExperimentalResourceDetector{GCP: ExperimentalGCPResourceDetector{"labels": []any{"("}}},
			wantErr:  `gcp: invalid labels regular expression "("`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := resourceOpts([]ExperimentalResourceDetector{tt.detector})
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestResourceOptsGCPLabels(t *testing.T) {
	opts, err := resourceOpts([]ExperimentalResourceDetector{
		{GCP: ExperimentalGCPResourceDetector{"labels": []any{"^env$"}}},
	})
	require.NoError(t, err)
	assert.Len(t, opts, 1)
}

func TestResourceOptsAzureVMTags(t *testing.T) {
	opts, err := resourceOpts([]ExperimentalResourceDetector{
		{AzureVM: ExperimentalAzureVMResourceDetector{"tags": []any{"^team$"}}},
	})
	require.NoError(t, err)
	assert.Len(t, opts, 1)
}

func TestParseYAMLAWSEC2Tags(t *testing.T) {
	cfg, err := ParseYAML([]byte(`
file_format: "1.0-rc.3"
resource:
  detection/development:
    detectors:
      - aws.ec2:
          tags: ["^Environment$"]
`))
	require.NoError(t, err)
	stubIMDS(t)
	got, err := newResource(t.Context(), cfg.Resource)
	require.NoError(t, err)
	assert.Equal(t, "staging", attrMap(got.Attributes())["ec2.tag.Environment"].AsString())
	_, hasName := attrMap(got.Attributes())["ec2.tag.Name"]
	assert.False(t, hasName, "only the selected tags are reported")
}

func TestDetectorPatterns(t *testing.T) {
	t.Run("string-slice", func(t *testing.T) {
		patterns, err := detectorPatterns("aws.ec2", "tags", map[string]any{"tags": []string{"^Name$"}})
		require.NoError(t, err)
		require.Len(t, patterns, 1)
		assert.Equal(t, "^Name$", patterns[0].String())
	})
	t.Run("nil-option", func(t *testing.T) {
		patterns, err := detectorPatterns("aws.ec2", "tags", map[string]any{"tags": nil})
		require.NoError(t, err)
		assert.Empty(t, patterns)
	})
	t.Run("unknown-options-are-ignored", func(t *testing.T) {
		patterns, err := detectorPatterns("aws.ec2", "tags", map[string]any{"tag": []any{"("}, "other": 1})
		require.NoError(t, err)
		assert.Empty(t, patterns)
	})
	t.Run("errors-are-invalid-config", func(t *testing.T) {
		_, err := detectorPatterns("gcp", "labels", map[string]any{"labels": []any{"("}})
		assert.ErrorIs(t, err, newErrInvalid(""))
		assert.ErrorContains(t, err, `invalid config: gcp: invalid labels regular expression "("`)
	})
}

func TestParseYAMLCloudDetectorPatterns(t *testing.T) {
	cfg, err := ParseYAML([]byte(`
file_format: "1.0-rc.3"
resource:
  detection/development:
    detectors:
      - aws.ec2:
          tags: ["^Environment$"]
      - azure.vm:
          tags: ["^team$"]
      - gcp:
          labels: ["^env$"]
`))
	require.NoError(t, err)
	detectors := cfg.Resource.DetectionDevelopment.Detectors
	require.Len(t, detectors, 3)
	assert.Equal(t, []any{"^Environment$"}, detectors[0].AWSEC2["tags"])
	assert.Equal(t, []any{"^team$"}, detectors[1].AzureVM["tags"])
	assert.Equal(t, []any{"^env$"}, detectors[2].GCP["labels"])
	_, err = resourceOpts(detectors)
	require.NoError(t, err)
}

func TestUnmarshalJSONCloudDetectorPatterns(t *testing.T) {
	var detection ExperimentalResourceDetection
	require.NoError(t, json.Unmarshal([]byte(`{
		"detectors": [
			{"aws.ec2": {"tags": ["^Environment$"]}},
			{"azure.vm": {"tags": ["^team$"]}},
			{"gcp": {"labels": ["^env$"]}}
		]
	}`), &detection))
	require.Len(t, detection.Detectors, 3)
	assert.Equal(t, []any{"^Environment$"}, detection.Detectors[0].AWSEC2["tags"])
	assert.Equal(t, []any{"^team$"}, detection.Detectors[1].AzureVM["tags"])
	assert.Equal(t, []any{"^env$"}, detection.Detectors[2].GCP["labels"])
	_, err := resourceOpts(detection.Detectors)
	require.NoError(t, err)
}
