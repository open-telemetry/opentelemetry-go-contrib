// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"

	"go.opentelemetry.io/contrib/detectors/gcp/internal"
)

func TestDetect(t *testing.T) {
	// Set this before all tests to ensure metadata.onGCE() returns true
	t.Setenv("GCE_METADATA_HOST", "169.254.169.254")

	for _, tc := range []struct {
		desc             string
		detector         resource.Detector
		expectErr        bool
		expectedResource *resource.Resource
	}{
		{
			desc: "zonal GKE cluster",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:           "my-project",
				cloudPlatform:       internal.GKE,
				gkeHostID:           "1472385723456792345",
				gkeHostType:         "e2-standard-4",
				gkeClusterName:      "my-cluster",
				gkeAvailabilityZone: "us-central1-c",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudAvailabilityZone("us-central1-c"),
				semconv.CloudRegion("us-central1"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc: "zonal GKE cluster in AI zone",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:           "my-project",
				cloudPlatform:       internal.GKE,
				gkeHostID:           "1472385723456792345",
				gkeClusterName:      "my-cluster",
				gkeAvailabilityZone: "us-west4-ai2b",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudAvailabilityZone("us-west4-ai2b"),
				semconv.CloudRegion("us-west4"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc: "zonal GKE cluster with multi-part region",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:           "my-project",
				cloudPlatform:       internal.GKE,
				gkeHostID:           "1472385723456792345",
				gkeClusterName:      "my-cluster",
				gkeAvailabilityZone: "northamerica-northeast2-b",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudAvailabilityZone("northamerica-northeast2-b"),
				semconv.CloudRegion("northamerica-northeast2"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc: "zonal GKE cluster in universe-prefixed zone",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:           "my-project",
				cloudPlatform:       internal.GKE,
				gkeHostID:           "1472385723456792345",
				gkeClusterName:      "my-cluster",
				gkeAvailabilityZone: "u-us-east1-b",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudAvailabilityZone("u-us-east1-b"),
				semconv.CloudRegion("u-us-east1"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc: "zonal GKE cluster with malformed zone omits cloud.region",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:           "my-project",
				cloudPlatform:       internal.GKE,
				gkeHostID:           "1472385723456792345",
				gkeClusterName:      "my-cluster",
				gkeAvailabilityZone: "us-central1",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudAvailabilityZone("us-central1"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc: "zonal GKE cluster with bare universe-prefixed region omits cloud.region",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:           "my-project",
				cloudPlatform:       internal.GKE,
				gkeHostID:           "1472385723456792345",
				gkeClusterName:      "my-cluster",
				gkeAvailabilityZone: "u-us-east1",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudAvailabilityZone("u-us-east1"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc: "zonal GKE cluster with host.type enabled",
			detector: &detector{
				detector: &fakeGCPDetector{
					projectID:           "my-project",
					cloudPlatform:       internal.GKE,
					gkeHostID:           "1472385723456792345",
					gkeHostType:         "e2-standard-4",
					gkeClusterName:      "my-cluster",
					gkeAvailabilityZone: "us-central1-c",
				},
				cfg: config{gkeHostType: true},
			},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudAvailabilityZone("us-central1-c"),
				semconv.CloudRegion("us-central1"),
				semconv.HostID("1472385723456792345"),
				semconv.HostType("e2-standard-4"),
			),
		},
		{
			desc: "zonal GKE cluster with host.name enabled",
			detector: &detector{
				detector: &fakeGCPDetector{
					projectID:           "my-project",
					cloudPlatform:       internal.GKE,
					gkeHostID:           "1472385723456792345",
					gceHostName:         "my-gke-node-1234",
					gkeClusterName:      "my-cluster",
					gkeAvailabilityZone: "us-central1-c",
				},
				cfg: config{gkeHostName: true},
			},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudAvailabilityZone("us-central1-c"),
				semconv.CloudRegion("us-central1"),
				semconv.HostID("1472385723456792345"),
				semconv.HostName("my-gke-node-1234"),
			),
		},
		{
			desc: "zonal GKE cluster with host.name error",
			detector: &detector{
				detector: &fakeGCPDetector{
					projectID:           "my-project",
					cloudPlatform:       internal.GKE,
					gkeHostID:           "1472385723456792345",
					gceHostNameErr:      fmt.Errorf("instance/name unavailable"),
					gkeClusterName:      "my-cluster",
					gkeAvailabilityZone: "us-central1-c",
				},
				cfg: config{gkeHostName: true},
			},
			expectErr: true,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudAvailabilityZone("us-central1-c"),
				semconv.CloudRegion("us-central1"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc: "regional GKE cluster",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:      "my-project",
				cloudPlatform:  internal.GKE,
				gkeHostID:      "1472385723456792345",
				gkeClusterName: "my-cluster",
				gkeRegion:      "us-central1",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudRegion("us-central1"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc: "GCE without MIG",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:              "my-project",
				cloudPlatform:          internal.GCE,
				gceHostID:              "1472385723456792345",
				gceHostName:            "my-gke-node-1234",
				gceHostType:            "n1-standard1",
				gceAvailabilityZone:    "us-central1-c",
				gceRegion:              "us-central1",
				gcpGceInstanceName:     "my-gke-node-1234",
				gcpGceInstanceHostname: "hostname",
				gcpGceInstanceLabels: map[string]string{
					"env": "prod",
				},
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPComputeEngine,
				semconv.HostID("1472385723456792345"),
				semconv.HostName("my-gke-node-1234"),
				semconv.GCPGCEInstanceNameKey.String("my-gke-node-1234"),
				semconv.GCPGCEInstanceHostnameKey.String("hostname"),
				semconv.HostType("n1-standard1"),
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-c"),
			),
		},
		{
			desc: "GCE with instance labels filter enabled",
			detector: &detector{
				detector: &fakeGCPDetector{
					projectID:              "my-project",
					cloudPlatform:          internal.GCE,
					gceHostID:              "1472385723456792345",
					gceHostName:            "my-gke-node-1234",
					gceHostType:            "n1-standard1",
					gceAvailabilityZone:    "us-central1-c",
					gceRegion:              "us-central1",
					gcpGceInstanceName:     "my-gke-node-1234",
					gcpGceInstanceHostname: "hostname",
					gcpGceInstanceLabels: map[string]string{
						"env":     "prod",
						"team":    "instrumentation",
						"ignored": "secret",
					},
				},
				cfg: config{
					gceLabelKeyFilter: func(k string) bool {
						return k == "env" || k == "team"
					},
				},
			},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPComputeEngine,
				semconv.HostID("1472385723456792345"),
				semconv.HostName("my-gke-node-1234"),
				semconv.GCPGCEInstanceNameKey.String("my-gke-node-1234"),
				semconv.GCPGCEInstanceHostnameKey.String("hostname"),
				semconv.HostType("n1-standard1"),
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-c"),
				semconv.GCPGCEInstanceLabels("env", "prod"),
				semconv.GCPGCEInstanceLabels("team", "instrumentation"),
			),
		},
		{
			desc: "GCE with instance labels error",
			detector: &detector{
				detector: &fakeGCPDetector{
					projectID:              "my-project",
					cloudPlatform:          internal.GCE,
					gceHostID:              "1472385723456792345",
					gceHostName:            "my-gke-node-1234",
					gceHostType:            "n1-standard1",
					gceAvailabilityZone:    "us-central1-c",
					gceRegion:              "us-central1",
					gcpGceInstanceName:     "my-gke-node-1234",
					gcpGceInstanceHostname: "hostname",
					gceLabelsErr:           fmt.Errorf("failed to get GCE labels"),
				},
				cfg: config{
					gceLabelKeyFilter: func(string) bool { return true },
				},
			},
			expectErr: true,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPComputeEngine,
				semconv.HostID("1472385723456792345"),
				semconv.HostName("my-gke-node-1234"),
				semconv.GCPGCEInstanceNameKey.String("my-gke-node-1234"),
				semconv.GCPGCEInstanceHostnameKey.String("hostname"),
				semconv.HostType("n1-standard1"),
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-c"),
			),
		},
		{
			desc: "Cloud Run",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:            "my-project",
				cloudPlatform:        internal.CloudRun,
				faaSID:               "1472385723456792345",
				faaSCloudRegion:      "us-central1",
				faaSAvailabilityZone: "us-central1-1",
				faaSName:             "my-service",
				faaSVersion:          "123456",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-1"),
				semconv.CloudResourceID("//run.googleapis.com/projects/my-project/locations/us-central1/services/my-service"),
				semconv.FaaSName("my-service"),
				semconv.FaaSVersion("123456"),
				semconv.FaaSInstance("1472385723456792345"),
			),
		},
		{
			desc: "Cloud Run without availability zone",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:       "my-project",
				cloudPlatform:   internal.CloudRun,
				faaSID:          "1472385723456792345",
				faaSCloudRegion: "us-central1",
				faaSName:        "my-service",
				faaSVersion:     "123456",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.CloudRegion("us-central1"),
				semconv.CloudResourceID("//run.googleapis.com/projects/my-project/locations/us-central1/services/my-service"),
				semconv.FaaSName("my-service"),
				semconv.FaaSVersion("123456"),
				semconv.FaaSInstance("1472385723456792345"),
			),
		},
		{
			desc: "Cloud Run with availability zone error",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:               "my-project",
				cloudPlatform:           internal.CloudRun,
				faaSID:                  "1472385723456792345",
				faaSCloudRegion:         "us-central1",
				faaSAvailabilityZoneErr: fmt.Errorf("failed to get zone"),
				faaSName:                "my-service",
				faaSVersion:             "123456",
			}},
			expectErr: true,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.CloudRegion("us-central1"),
				semconv.CloudResourceID("//run.googleapis.com/projects/my-project/locations/us-central1/services/my-service"),
				semconv.FaaSName("my-service"),
				semconv.FaaSVersion("123456"),
				semconv.FaaSInstance("1472385723456792345"),
			),
		},
		{
			desc: "Cloud Run missing region omits cloud.resource_id",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:     "my-project",
				cloudPlatform: internal.CloudRun,
				faaSID:        "1472385723456792345",
				faaSName:      "my-service",
				faaSVersion:   "123456",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.CloudRegion(""),
				semconv.FaaSName("my-service"),
				semconv.FaaSVersion("123456"),
				semconv.FaaSInstance("1472385723456792345"),
			),
		},
		{
			desc: "Cloud Run Job",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:            "my-project",
				cloudPlatform:        internal.CloudRunJob,
				faaSID:               "1472385723456792345",
				faaSCloudRegion:      "us-central1",
				faaSAvailabilityZone: "us-central1-1",
				faaSName:             "my-service",
				cloudRunJobExecution: "my-service-ekdih",
				cloudRunJobTaskIndex: "0",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-1"),
				semconv.CloudResourceID("//run.googleapis.com/projects/my-project/locations/us-central1/jobs/my-service"),
				semconv.FaaSName("my-service"),
				semconv.GCPCloudRunJobExecution("my-service-ekdih"),
				semconv.GCPCloudRunJobTaskIndex(0),
				semconv.FaaSInstance("1472385723456792345"),
			),
		},
		{
			desc: "Cloud Run Job Bad Index",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:            "my-project",
				cloudPlatform:        internal.CloudRunJob,
				faaSID:               "1472385723456792345",
				faaSCloudRegion:      "us-central1",
				faaSName:             "my-service",
				cloudRunJobExecution: "my-service-ekdih",
				cloudRunJobTaskIndex: "bad-value",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.CloudRegion("us-central1"),
				semconv.CloudResourceID("//run.googleapis.com/projects/my-project/locations/us-central1/jobs/my-service"),
				semconv.FaaSName("my-service"),
				semconv.GCPCloudRunJobExecution("my-service-ekdih"),
				semconv.FaaSInstance("1472385723456792345"),
			),
			expectErr: true,
		},
		{
			desc: "Cloud Functions",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:            "my-project",
				cloudPlatform:        internal.CloudFunctions,
				faaSID:               "1472385723456792345",
				faaSCloudRegion:      "us-central1",
				faaSAvailabilityZone: "us-central1-1",
				faaSName:             "my-service",
				faaSVersion:          "123456",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudFunctions,
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-1"),
				semconv.CloudResourceID("//cloudfunctions.googleapis.com/projects/my-project/locations/us-central1/functions/my-service"),
				semconv.FaaSName("my-service"),
				semconv.FaaSVersion("123456"),
				semconv.FaaSInstance("1472385723456792345"),
			),
		},
		{
			desc: "App Engine Flex",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:                 "my-project",
				cloudPlatform:             internal.AppEngineFlex,
				appEngineServiceInstance:  "1472385723456792345",
				appEngineAvailabilityZone: "us-central1-c",
				appEngineRegion:           "us-central1",
				appEngineServiceName:      "my-service",
				appEngineServiceVersion:   "123456",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPAppEngine,
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-c"),
				semconv.FaaSName("my-service"),
				semconv.FaaSVersion("123456"),
				semconv.FaaSInstance("1472385723456792345"),
			),
		},
		{
			desc: "App Engine Standard",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:                 "my-project",
				cloudPlatform:             internal.AppEngineStandard,
				appEngineServiceInstance:  "1472385723456792345",
				appEngineAvailabilityZone: "us-central1-c",
				appEngineRegion:           "us-central1",
				appEngineServiceName:      "my-service",
				appEngineServiceVersion:   "123456",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPAppEngine,
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-c"),
				semconv.FaaSName("my-service"),
				semconv.FaaSVersion("123456"),
				semconv.FaaSInstance("1472385723456792345"),
			),
		},
		{
			desc: "GCE with MIG",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:              "my-project",
				cloudPlatform:          internal.GCE,
				gceHostID:              "1472385723456792345",
				gceHostName:            "my-gke-node-1234",
				gceHostType:            "n1-standard1",
				gceAvailabilityZone:    "us-central1-c",
				gceRegion:              "us-central1",
				gcpGceInstanceName:     "my-gke-node-1234",
				gcpGceInstanceHostname: "hostname",
				gcpGceManagedInstanceGroup: internal.ManagedInstanceGroup{
					Name:     "my-mig",
					Location: "us-central1",
					Type:     internal.Region,
				},
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPComputeEngine,
				semconv.HostID("1472385723456792345"),
				semconv.HostName("my-gke-node-1234"),
				semconv.GCPGCEInstanceNameKey.String("my-gke-node-1234"),
				semconv.GCPGCEInstanceHostnameKey.String("hostname"),
				semconv.HostType("n1-standard1"),
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-c"),
				semconv.GCPGCEInstanceGroupManagerName("my-mig"),
				semconv.GCPGCEInstanceGroupManagerRegion("us-central1"),
			),
		},
		{
			desc: "GCE with zonal MIG",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:              "my-project",
				cloudPlatform:          internal.GCE,
				gceHostID:              "1472385723456792345",
				gceHostName:            "my-gke-node-1234",
				gceHostType:            "n1-standard1",
				gceAvailabilityZone:    "us-central1-c",
				gceRegion:              "us-central1",
				gcpGceInstanceName:     "my-gke-node-1234",
				gcpGceInstanceHostname: "hostname",
				gcpGceManagedInstanceGroup: internal.ManagedInstanceGroup{
					Name:     "my-mig",
					Location: "us-central1-c",
					Type:     internal.Zone,
				},
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPComputeEngine,
				semconv.HostID("1472385723456792345"),
				semconv.HostName("my-gke-node-1234"),
				semconv.GCPGCEInstanceNameKey.String("my-gke-node-1234"),
				semconv.GCPGCEInstanceHostnameKey.String("hostname"),
				semconv.HostType("n1-standard1"),
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-c"),
				semconv.GCPGCEInstanceGroupManagerName("my-mig"),
				semconv.GCPGCEInstanceGroupManagerZone("us-central1-c"),
			),
		},
		{
			desc: "GCE with MIG invalid type",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:              "my-project",
				cloudPlatform:          internal.GCE,
				gceHostID:              "1472385723456792345",
				gceHostName:            "my-gke-node-1234",
				gceHostType:            "n1-standard1",
				gceAvailabilityZone:    "us-central1-c",
				gceRegion:              "us-central1",
				gcpGceInstanceName:     "my-gke-node-1234",
				gcpGceInstanceHostname: "hostname",
				gcpGceManagedInstanceGroup: internal.ManagedInstanceGroup{
					Name:     "my-mig",
					Location: "us-central1",
					Type:     internal.LocationType(99),
				},
			}},
			expectErr: true,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPComputeEngine,
				semconv.HostID("1472385723456792345"),
				semconv.HostName("my-gke-node-1234"),
				semconv.GCPGCEInstanceNameKey.String("my-gke-node-1234"),
				semconv.GCPGCEInstanceHostnameKey.String("hostname"),
				semconv.HostType("n1-standard1"),
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-c"),
				semconv.GCPGCEInstanceGroupManagerName("my-mig"),
			),
		},
		{
			desc: "GCE with MIG error",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:              "my-project",
				cloudPlatform:          internal.GCE,
				gceHostID:              "1472385723456792345",
				gceHostName:            "my-gke-node-1234",
				gceHostType:            "n1-standard1",
				gceAvailabilityZone:    "us-central1-c",
				gceRegion:              "us-central1",
				gcpGceInstanceName:     "my-gke-node-1234",
				gcpGceInstanceHostname: "hostname",
				migErr:                 fmt.Errorf("failed to get MIG"),
			}},
			expectErr: true,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPComputeEngine,
				semconv.HostID("1472385723456792345"),
				semconv.HostName("my-gke-node-1234"),
				semconv.GCPGCEInstanceNameKey.String("my-gke-node-1234"),
				semconv.GCPGCEInstanceHostnameKey.String("hostname"),
				semconv.HostType("n1-standard1"),
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-c"),
			),
		},
		{
			desc: "Cloud Run Worker Pool",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:       "my-project",
				cloudPlatform:   internal.CloudRunWorkerPool,
				faaSID:          "1472385723456792345",
				faaSCloudRegion: "us-central1",
				faaSName:        "my-service",
				faaSVersion:     "123456",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.CloudRegion("us-central1"),
				semconv.CloudResourceID("//run.googleapis.com/projects/my-project/locations/us-central1/workerPools/my-service"),
				semconv.FaaSName("my-service"),
				semconv.FaaSVersion("123456"),
				semconv.FaaSInstance("1472385723456792345"),
			),
		},
		{
			desc: "Cloud Run Worker Pool missing region omits cloud.resource_id",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:     "my-project",
				cloudPlatform: internal.CloudRunWorkerPool,
				faaSID:        "1472385723456792345",
				faaSName:      "my-service",
				faaSVersion:   "123456",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.CloudRegion(""),
				semconv.FaaSName("my-service"),
				semconv.FaaSVersion("123456"),
				semconv.FaaSInstance("1472385723456792345"),
			),
		},
		{
			desc: "Cloud Run Instance",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:       "my-project",
				cloudPlatform:   internal.CloudRunInstance,
				faaSID:          "1472385723456792345",
				faaSCloudRegion: "us-west1",
				faaSName:        "my-instance",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.CloudRegion("us-west1"),
				semconv.CloudResourceID("//run.googleapis.com/projects/my-project/locations/us-west1/instances/my-instance"),
				semconv.FaaSName("my-instance"),
				semconv.FaaSInstance("1472385723456792345"),
			),
		},
		{
			desc: "Cloud Run Instance missing region omits cloud.resource_id",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:     "my-project",
				cloudPlatform: internal.CloudRunInstance,
				faaSID:        "1472385723456792345",
				faaSName:      "my-instance",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.CloudRegion(""),
				semconv.FaaSName("my-instance"),
				semconv.FaaSInstance("1472385723456792345"),
			),
		},
		{
			desc: "Bare Metal Solution",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:                       "my-project",
				cloudPlatform:                   internal.BareMetalSolution,
				gcpBareMetalSolutionCloudRegion: "us-central1",
				gcpBareMetalSolutionInstanceID:  "1472385723456792345",
				gcpBareMetalSolutionProjectID:   "my-project",
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudPlatformGCPBareMetalSolution,
				semconv.CloudAccountID("my-project"),
				semconv.HostID("1472385723456792345"),
				semconv.CloudRegion("us-central1"),
			),
		},
		{
			desc: "Unknown Platform",
			detector: &detector{detector: &fakeGCPDetector{
				projectID:     "my-project",
				cloudPlatform: internal.UnknownPlatform,
			}},
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
			),
		},
		{
			desc: "error",
			detector: &detector{detector: &fakeGCPDetector{
				err: fmt.Errorf("failed to get metadata"),
			}},
			expectErr: true,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
			),
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			res, err := tc.detector.Detect(t.Context())
			if tc.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.expectedResource, res, "Resource object returned is incorrect")
		})
	}
}

func TestBareMetalSolutionEnv(t *testing.T) {
	expectedResource := resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.CloudProviderGCP,
		semconv.CloudPlatformGCPBareMetalSolution,
		semconv.CloudAccountID("my-project"),
		semconv.HostID("my-instance-id"),
		semconv.CloudRegion("us-central1"),
	)

	t.Run("documented BMS_LOCATION env vars", func(t *testing.T) {
		t.Setenv("BMS_PROJECT_ID", "my-project")
		t.Setenv("BMS_LOCATION", "us-central1")
		t.Setenv("BMS_INSTANCE_ID", "my-instance-id")

		res, err := NewDetector().Detect(t.Context())
		assert.NoError(t, err)
		assert.Equal(t, expectedResource, res)
	})

	t.Run("legacy BMS_REGION alias", func(t *testing.T) {
		t.Setenv("BMS_PROJECT_ID", "my-project")
		t.Setenv("BMS_REGION", "us-central1")
		t.Setenv("BMS_INSTANCE_ID", "my-instance-id")

		res, err := NewDetector().Detect(t.Context())
		assert.NoError(t, err)
		assert.Equal(t, expectedResource, res)
	})

	t.Run("partial BMS env vars do not trigger BMS resource or extra CloudPlatform probe", func(t *testing.T) {
		t.Setenv("GCE_METADATA_HOST", "169.254.169.254")
		fake := &fakeGCPDetector{
			projectID:                     "my-project",
			cloudPlatform:                 internal.UnknownPlatform,
			gcpBareMetalSolutionProjectID: "my-project",
		}
		d := &detector{detector: fake}

		res, err := d.Detect(t.Context())
		assert.NoError(t, err)
		assert.NotEqual(t, expectedResource, res)
		assert.Equal(t, 1, fake.cloudPlatformCalls, "CloudPlatform should only be called once after OnGCE")
	})
}

func TestNewDetectorWithOptions(t *testing.T) {
	filter := func(k string) bool { return k == "env" }
	d, ok := NewDetectorWithOptions(
		WithGKEHostType(),
		WithGKEHostName(),
		WithGCEInstanceLabelKeyFilter(filter),
	).(*detector)
	assert.True(t, ok)
	assert.True(t, d.cfg.gkeHostType)
	assert.True(t, d.cfg.gkeHostName)
	assert.NotNil(t, d.cfg.gceLabelKeyFilter)
	assert.True(t, d.cfg.gceLabelKeyFilter("env"))
	assert.False(t, d.cfg.gceLabelKeyFilter("other"))

	defaultDetector, ok := NewDetector().(*detector)
	assert.True(t, ok)
	assert.False(t, defaultDetector.cfg.gkeHostType)
	assert.False(t, defaultDetector.cfg.gkeHostName)
	assert.Nil(t, defaultDetector.cfg.gceLabelKeyFilter)
}

func TestDetectCloudPlatformContextCancellation(t *testing.T) {
	t.Setenv("GCE_METADATA_HOST", "169.254.169.254")

	ctx, cancel := context.WithCancel(t.Context())
	fake := &fakeGCPDetector{
		projectID: "my-project",
		onCloudPlatform: func(context.Context) internal.Platform {
			cancel()
			return internal.UnknownPlatform
		},
	}
	d := &detector{detector: fake}

	res, err := d.Detect(ctx)
	assert.ErrorIs(t, err, resource.ErrPartialResource)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Same(t, ctx, fake.cloudPlatformCtx)
	assert.Equal(t, resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.CloudProviderGCP,
		semconv.CloudAccountID("my-project"),
	), res)
}

func TestDetectGKEHostTypeContextCancellation(t *testing.T) {
	t.Setenv("GCE_METADATA_HOST", "169.254.169.254")

	ctx, cancel := context.WithCancel(t.Context())
	fake := &fakeGCPDetector{
		projectID:           "my-project",
		gkeHostID:           "1472385723456792345",
		gkeHostType:         "e2-standard-4",
		gkeClusterName:      "my-cluster",
		gkeAvailabilityZone: "us-central1-c",
		onCloudPlatform: func(context.Context) internal.Platform {
			cancel()
			return internal.GKE
		},
	}
	d := &detector{
		detector: fake,
		cfg:      config{gkeHostType: true},
	}

	res, err := d.Detect(ctx)
	assert.ErrorIs(t, err, resource.ErrPartialResource)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Same(t, ctx, fake.gkeHostTypeCtx)
	assert.Equal(t, resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.CloudProviderGCP,
		semconv.CloudAccountID("my-project"),
		semconv.CloudPlatformGCPKubernetesEngine,
		semconv.K8SClusterName("my-cluster"),
		semconv.CloudAvailabilityZone("us-central1-c"),
		semconv.CloudRegion("us-central1"),
		semconv.HostID("1472385723456792345"),
	), res)
}

func TestRegionFromZone(t *testing.T) {
	for _, tc := range []struct {
		zone   string
		region string
		ok     bool
	}{
		{zone: "us-central1-c", region: "us-central1", ok: true},
		{zone: "europe-west3-c", region: "europe-west3", ok: true},
		{zone: "northamerica-northeast2-b", region: "northamerica-northeast2", ok: true},
		{zone: "us-west4-ai2b", region: "us-west4", ok: true},
		{zone: "u-us-east1-b", region: "u-us-east1", ok: true},
		{zone: "u-europe-west1q-a", region: "u-europe-west1q", ok: true},
		{zone: "u-us-west4-ai2b", region: "u-us-west4", ok: true},
		{zone: "", ok: false},
		{zone: "us", ok: false},
		{zone: "us-central1", ok: false},
		{zone: "u-us", ok: false},
		{zone: "u-us-east1", ok: false},
		{zone: "u-u-us-east1-a", ok: false},
		{zone: "-a", ok: false},
		{zone: "-central1-c", ok: false},
		{zone: "us-central1-", ok: false},
		{zone: "u-us-east1-", ok: false},
		{zone: "us--c", ok: false},
		{zone: "us--central1-c", ok: false},
		{zone: "u--east1-a", ok: false},
		{zone: "a-b-c-d", region: "a-b", ok: true},
		{zone: "u-us-east1-a-b", region: "u-us-east1", ok: true},
	} {
		t.Run(tc.zone, func(t *testing.T) {
			region, err := internal.RegionFromZone(tc.zone)
			assert.Equal(t, tc.ok, err == nil)
			assert.Equal(t, tc.region, region)
		})
	}
}

func TestDetectGKEClusterLocation(t *testing.T) {
	for _, tc := range []struct {
		desc             string
		clusterLocation  string
		expectedResource *resource.Resource
	}{
		{
			desc:            "zonal GKE cluster",
			clusterLocation: "us-central1-c",
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudAvailabilityZone("us-central1-c"),
				semconv.CloudRegion("us-central1"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc:            "zonal GKE cluster in AI zone",
			clusterLocation: "us-west4-ai2b",
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudAvailabilityZone("us-west4-ai2b"),
				semconv.CloudRegion("us-west4"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc:            "regional GKE cluster",
			clusterLocation: "us-central1",
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudRegion("us-central1"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc:            "zonal GKE cluster in universe-prefixed zone",
			clusterLocation: "u-us-east1-b",
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudAvailabilityZone("u-us-east1-b"),
				semconv.CloudRegion("u-us-east1"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc:            "zonal GKE cluster in universe-prefixed quarantine zone",
			clusterLocation: "u-europe-west1q-a",
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudAvailabilityZone("u-europe-west1q-a"),
				semconv.CloudRegion("u-europe-west1q"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc:            "zonal GKE cluster in universe-prefixed AI zone",
			clusterLocation: "u-us-west4-ai2b",
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudAvailabilityZone("u-us-west4-ai2b"),
				semconv.CloudRegion("u-us-west4"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc:            "regional GKE cluster in universe-prefixed region",
			clusterLocation: "u-us-east1",
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudRegion("u-us-east1"),
				semconv.HostID("1472385723456792345"),
			),
		},
		{
			desc:            "regional GKE cluster in universe-prefixed quarantine region",
			clusterLocation: "u-europe-west1q",
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPKubernetesEngine,
				semconv.K8SClusterName("my-cluster"),
				semconv.CloudRegion("u-europe-west1q"),
				semconv.HostID("1472385723456792345"),
			),
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			metadataResp := map[string]string{
				"/computeMetadata/v1/project/project-id":                   "my-project",
				"/computeMetadata/v1/instance/id":                          "1472385723456792345",
				"/computeMetadata/v1/instance/zone":                        "projects/1234567890/zones/europe-west1-b",
				"/computeMetadata/v1/instance/attributes/cluster-name":     "my-cluster",
				"/computeMetadata/v1/instance/attributes/cluster-location": tc.clusterLocation,
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				v, ok := metadataResp[r.URL.Path]
				if !ok {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write([]byte(v))
			}))
			defer srv.Close()

			t.Setenv("BMS_PROJECT_ID", "")
			t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
			t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(srv.URL, "http://"))

			res, err := NewDetector().Detect(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tc.expectedResource, res)
		})
	}
}

func TestDetectGCEInstanceLabelsContextCancellation(t *testing.T) {
	t.Setenv("GCE_METADATA_HOST", "169.254.169.254")

	ctx, cancel := context.WithCancel(t.Context())
	fake := &fakeGCPDetector{
		projectID:              "my-project",
		gceHostID:              "1472385723456792345",
		gceHostName:            "my-gke-node-1234",
		gceHostType:            "n1-standard1",
		gceAvailabilityZone:    "us-central1-c",
		gceRegion:              "us-central1",
		gcpGceInstanceName:     "my-gke-node-1234",
		gcpGceInstanceHostname: "hostname",
		gcpGceInstanceLabels: map[string]string{
			"env": "prod",
		},
		onCloudPlatform: func(context.Context) internal.Platform {
			cancel()
			return internal.GCE
		},
	}
	d := &detector{
		detector: fake,
		cfg: config{
			gceLabelKeyFilter: func(string) bool { return true },
		},
	}

	res, err := d.Detect(ctx)
	assert.ErrorIs(t, err, resource.ErrPartialResource)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Same(t, ctx, fake.gceLabelsCtx)
	assert.Equal(t, resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.CloudProviderGCP,
		semconv.CloudAccountID("my-project"),
		semconv.CloudPlatformGCPComputeEngine,
		semconv.HostID("1472385723456792345"),
		semconv.HostName("my-gke-node-1234"),
		semconv.GCPGCEInstanceNameKey.String("my-gke-node-1234"),
		semconv.GCPGCEInstanceHostnameKey.String("hostname"),
		semconv.HostType("n1-standard1"),
		semconv.CloudRegion("us-central1"),
		semconv.CloudAvailabilityZone("us-central1-c"),
	), res)
}

func TestDetectFaaSAvailabilityZone(t *testing.T) {
	for _, tc := range []struct {
		desc             string
		env              map[string]string
		zoneStatus       int
		zoneBody         string
		expectErr        bool
		expectZoneLookup bool
		expectedResource *resource.Resource
	}{
		{
			desc: "Cloud Run service with zone",
			env: map[string]string{
				"K_CONFIGURATION": "my-config",
				"K_SERVICE":       "my-service",
				"K_REVISION":      "my-service-00001",
			},
			zoneStatus:       http.StatusOK,
			zoneBody:         "projects/123456789012/zones/us-central1-1",
			expectZoneLookup: true,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.FaaSName("my-service"),
				semconv.FaaSVersion("my-service-00001"),
				semconv.FaaSInstance("1472385723456792345"),
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-1"),
				semconv.CloudResourceID("//run.googleapis.com/projects/my-project/locations/us-central1/services/my-service"),
			),
		},
		{
			desc: "Cloud Run service with zone not defined",
			env: map[string]string{
				"K_CONFIGURATION": "my-config",
				"K_SERVICE":       "my-service",
				"K_REVISION":      "my-service-00001",
			},
			zoneStatus:       http.StatusNotFound,
			expectZoneLookup: true,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.FaaSName("my-service"),
				semconv.FaaSVersion("my-service-00001"),
				semconv.FaaSInstance("1472385723456792345"),
				semconv.CloudRegion("us-central1"),
				semconv.CloudResourceID("//run.googleapis.com/projects/my-project/locations/us-central1/services/my-service"),
			),
		},
		{
			desc: "Cloud Run service with zone error returns partial resource",
			env: map[string]string{
				"K_CONFIGURATION": "my-config",
				"K_SERVICE":       "my-service",
				"K_REVISION":      "my-service-00001",
			},
			zoneStatus:       http.StatusForbidden,
			zoneBody:         "forbidden",
			expectErr:        true,
			expectZoneLookup: true,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.FaaSName("my-service"),
				semconv.FaaSVersion("my-service-00001"),
				semconv.FaaSInstance("1472385723456792345"),
				semconv.CloudRegion("us-central1"),
				semconv.CloudResourceID("//run.googleapis.com/projects/my-project/locations/us-central1/services/my-service"),
			),
		},
		{
			desc: "Cloud Run job with zone",
			env: map[string]string{
				"CLOUD_RUN_JOB":        "my-job",
				"CLOUD_RUN_EXECUTION":  "my-job-exec-1",
				"CLOUD_RUN_TASK_INDEX": "0",
			},
			zoneStatus:       http.StatusOK,
			zoneBody:         "projects/123456789012/zones/us-central1-1",
			expectZoneLookup: true,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.FaaSName("my-job"),
				semconv.FaaSInstance("1472385723456792345"),
				semconv.GCPCloudRunJobExecution("my-job-exec-1"),
				semconv.GCPCloudRunJobTaskIndex(0),
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-1"),
				semconv.CloudResourceID("//run.googleapis.com/projects/my-project/locations/us-central1/jobs/my-job"),
			),
		},
		{
			desc: "Cloud Run job with zone not defined",
			env: map[string]string{
				"CLOUD_RUN_JOB":        "my-job",
				"CLOUD_RUN_EXECUTION":  "my-job-exec-1",
				"CLOUD_RUN_TASK_INDEX": "0",
			},
			zoneStatus:       http.StatusNotFound,
			expectZoneLookup: true,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.FaaSName("my-job"),
				semconv.FaaSInstance("1472385723456792345"),
				semconv.GCPCloudRunJobExecution("my-job-exec-1"),
				semconv.GCPCloudRunJobTaskIndex(0),
				semconv.CloudRegion("us-central1"),
				semconv.CloudResourceID("//run.googleapis.com/projects/my-project/locations/us-central1/jobs/my-job"),
			),
		},
		{
			desc: "Cloud Functions with zone",
			env: map[string]string{
				"FUNCTION_TARGET": "my-func",
				"K_SERVICE":       "my-func",
				"K_REVISION":      "1",
			},
			zoneStatus:       http.StatusOK,
			zoneBody:         "projects/123456789012/zones/us-central1-1",
			expectZoneLookup: true,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudFunctions,
				semconv.FaaSName("my-func"),
				semconv.FaaSVersion("1"),
				semconv.FaaSInstance("1472385723456792345"),
				semconv.CloudRegion("us-central1"),
				semconv.CloudAvailabilityZone("us-central1-1"),
				semconv.CloudResourceID("//cloudfunctions.googleapis.com/projects/my-project/locations/us-central1/functions/my-func"),
			),
		},
		{
			desc: "Cloud Functions with zone not defined",
			env: map[string]string{
				"FUNCTION_TARGET": "my-func",
				"K_SERVICE":       "my-func",
				"K_REVISION":      "1",
			},
			zoneStatus:       http.StatusNotFound,
			expectZoneLookup: true,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudFunctions,
				semconv.FaaSName("my-func"),
				semconv.FaaSVersion("1"),
				semconv.FaaSInstance("1472385723456792345"),
				semconv.CloudRegion("us-central1"),
				semconv.CloudResourceID("//cloudfunctions.googleapis.com/projects/my-project/locations/us-central1/functions/my-func"),
			),
		},
		{
			desc: "Cloud Run worker pool omits zone without querying metadata",
			env: map[string]string{
				"CLOUD_RUN_WORKER_POOL": "my-pool",
				"CLOUD_RUN_REVISION":    "my-pool-00001",
			},
			zoneStatus:       http.StatusOK,
			zoneBody:         "projects/123456789012/zones/us-central1-1",
			expectZoneLookup: false,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.FaaSName("my-pool"),
				semconv.FaaSVersion("my-pool-00001"),
				semconv.FaaSInstance("1472385723456792345"),
				semconv.CloudRegion("us-central1"),
				semconv.CloudResourceID("//run.googleapis.com/projects/my-project/locations/us-central1/workerPools/my-pool"),
			),
		},
		{
			desc: "Cloud Run instance omits zone without querying metadata",
			env: map[string]string{
				"CLOUD_RUN_INSTANCE": "my-instance",
			},
			zoneStatus:       http.StatusOK,
			zoneBody:         "projects/123456789012/zones/us-central1-1",
			expectZoneLookup: false,
			expectedResource: resource.NewWithAttributes(
				semconv.SchemaURL,
				semconv.CloudProviderGCP,
				semconv.CloudAccountID("my-project"),
				semconv.CloudPlatformGCPCloudRun,
				semconv.FaaSName("my-instance"),
				semconv.FaaSInstance("1472385723456792345"),
				semconv.CloudRegion("us-central1"),
				semconv.CloudResourceID("//run.googleapis.com/projects/my-project/locations/us-central1/instances/my-instance"),
			),
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			var zoneRequested bool
			metadataResp := map[string]string{
				"/computeMetadata/v1/project/project-id": "my-project",
				"/computeMetadata/v1/instance/id":        "1472385723456792345",
				"/computeMetadata/v1/instance/region":    "projects/123456789012/regions/us-central1",
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/computeMetadata/v1/instance/zone" {
					zoneRequested = true
					w.WriteHeader(tc.zoneStatus)
					_, _ = w.Write([]byte(tc.zoneBody))
					return
				}
				v, ok := metadataResp[r.URL.Path]
				if !ok {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write([]byte(v))
			}))
			defer srv.Close()

			for _, env := range []string{
				"BMS_PROJECT_ID",
				"KUBERNETES_SERVICE_HOST",
				"K_CONFIGURATION",
				"K_SERVICE",
				"K_REVISION",
				"FUNCTION_TARGET",
				"CLOUD_RUN_JOB",
				"CLOUD_RUN_EXECUTION",
				"CLOUD_RUN_TASK_INDEX",
				"CLOUD_RUN_WORKER_POOL",
				"CLOUD_RUN_REVISION",
				"CLOUD_RUN_INSTANCE",
				"GAE_ENV",
				"GAE_SERVICE",
			} {
				t.Setenv(env, "")
				require.NoError(t, os.Unsetenv(env))
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(srv.URL, "http://"))

			res, err := NewDetector().Detect(t.Context())
			if tc.expectErr {
				require.ErrorIs(t, err, resource.ErrPartialResource)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.expectZoneLookup, zoneRequested)
			assert.Equal(t, tc.expectedResource, res)
		})
	}
}

func TestGCEDetectHostType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/computeMetadata/v1/instance/machine-type" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("projects/123456789012/machineTypes/e2-medium"))
	}))
	defer srv.Close()
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(srv.URL, "http://"))

	res, err := (&GCE{}).Detect(t.Context())
	require.NoError(t, err)
	v, ok := res.Set().Value(semconv.HostTypeKey)
	require.True(t, ok)
	assert.Equal(t, "e2-medium", v.AsString())
}

func TestDetectCanceledContext(t *testing.T) {
	t.Setenv("GCE_METADATA_HOST", "")

	fake := &fakeGCPDetector{
		projectID:     "my-project",
		cloudPlatform: internal.UnknownPlatform,
	}
	d := &detector{detector: fake}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	res, err := d.Detect(canceledCtx)
	assert.Nil(t, res)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, fake.cloudPlatformCalls)

	gceRes, gceErr := (&GCE{}).Detect(canceledCtx)
	assert.Nil(t, gceRes)
	assert.ErrorIs(t, gceErr, context.Canceled)

	crRes, crErr := NewCloudRun().Detect(canceledCtx)
	assert.Nil(t, crRes)
	assert.ErrorIs(t, crErr, context.Canceled)

	t.Setenv("GCE_METADATA_HOST", "169.254.169.254")

	res, err = d.Detect(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.CloudProviderGCP,
		semconv.CloudAccountID("my-project"),
	), res)
}

func TestDetectProjectIDContextCancellationNoDuplicateError(t *testing.T) {
	t.Setenv("GCE_METADATA_HOST", "169.254.169.254")

	ctx, cancel := context.WithCancel(t.Context())
	fake := &fakeGCPDetector{
		onProjectID: func(ctx context.Context) (string, error) {
			cancel()
			return "", fmt.Errorf("project id lookup: %w", ctx.Err())
		},
		cloudPlatform: internal.UnknownPlatform,
	}
	d := &detector{detector: fake}

	res, err := d.Detect(ctx)
	assert.ErrorIs(t, err, resource.ErrPartialResource)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, strings.Count(err.Error(), context.Canceled.Error()), "expected single context.Canceled in error: %v", err)
	assert.Equal(t, resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.CloudProviderGCP,
	), res)
}

// fakeGCPDetector implements gcpDetector and uses fake values.
type fakeGCPDetector struct {
	err                             error
	migErr                          error
	gceLabelsErr                    error
	gceHostNameErr                  error
	faaSAvailabilityZoneErr         error
	cloudPlatformCalls              int
	cloudPlatformCtx                context.Context
	onProjectID                     func(context.Context) (string, error)
	onCloudPlatform                 func(context.Context) internal.Platform
	gkeHostTypeCtx                  context.Context
	gceLabelsCtx                    context.Context
	projectID                       string
	cloudPlatform                   internal.Platform
	gkeAvailabilityZone             string
	gkeRegion                       string
	gkeClusterName                  string
	gkeHostID                       string
	gkeHostType                     string
	gkeHostName                     string
	faaSName                        string
	faaSVersion                     string
	faaSID                          string
	faaSCloudRegion                 string
	faaSAvailabilityZone            string
	appEngineAvailabilityZone       string
	appEngineRegion                 string
	appEngineServiceName            string
	appEngineServiceVersion         string
	appEngineServiceInstance        string
	gceAvailabilityZone             string
	gceRegion                       string
	gceHostType                     string
	gceHostID                       string
	gceHostName                     string
	gcpGceInstanceName              string
	gcpGceInstanceHostname          string
	gcpGceInstanceLabels            map[string]string
	gcpGceManagedInstanceGroup      internal.ManagedInstanceGroup
	gcpBareMetalSolutionCloudRegion string
	gcpBareMetalSolutionInstanceID  string
	gcpBareMetalSolutionProjectID   string
	cloudRunJobExecution            string
	cloudRunJobTaskIndex            string
}

func (f *fakeGCPDetector) ProjectID(ctx context.Context) (string, error) {
	if f.onProjectID != nil {
		return f.onProjectID(ctx)
	}
	if f.err != nil {
		return "", f.err
	}
	return f.projectID, nil
}

func (f *fakeGCPDetector) CloudPlatform(ctx context.Context) internal.Platform {
	f.cloudPlatformCalls++
	f.cloudPlatformCtx = ctx
	if f.onCloudPlatform != nil {
		return f.onCloudPlatform(ctx)
	}
	return f.cloudPlatform
}

func (f *fakeGCPDetector) GKEAvailabilityZoneOrRegion(_ context.Context) (string, internal.LocationType, error) {
	if f.err != nil {
		return "", internal.UndefinedLocation, f.err
	}
	if f.gkeAvailabilityZone != "" {
		return f.gkeAvailabilityZone, internal.Zone, nil
	}
	return f.gkeRegion, internal.Region, nil
}

func (f *fakeGCPDetector) GKEClusterName(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.gkeClusterName, nil
}

func (f *fakeGCPDetector) GKEHostID(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.gkeHostID, nil
}

func (f *fakeGCPDetector) GKEHostType(ctx context.Context) (string, error) {
	f.gkeHostTypeCtx = ctx
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if f.err != nil {
		return "", f.err
	}
	return f.gkeHostType, nil
}

func (f *fakeGCPDetector) GKEHostName() (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.gkeHostName, nil
}

func (f *fakeGCPDetector) FaaSName(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.faaSName, nil
}

func (f *fakeGCPDetector) FaaSVersion(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.faaSVersion, nil
}

func (f *fakeGCPDetector) FaaSID(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.faaSID, nil
}

func (f *fakeGCPDetector) FaaSCloudRegion(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.faaSCloudRegion, nil
}

func (f *fakeGCPDetector) FaaSAvailabilityZone(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	if f.faaSAvailabilityZoneErr != nil {
		return "", f.faaSAvailabilityZoneErr
	}
	return f.faaSAvailabilityZone, nil
}

func (f *fakeGCPDetector) AppEngineFlexAvailabilityZoneAndRegion(_ context.Context) (string, string, error) {
	if f.err != nil {
		return "", "", f.err
	}
	return f.appEngineAvailabilityZone, f.appEngineRegion, nil
}

func (f *fakeGCPDetector) AppEngineStandardAvailabilityZone(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.appEngineAvailabilityZone, nil
}

func (f *fakeGCPDetector) AppEngineStandardCloudRegion(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.appEngineRegion, nil
}

func (f *fakeGCPDetector) AppEngineServiceName(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.appEngineServiceName, nil
}

func (f *fakeGCPDetector) AppEngineServiceVersion(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.appEngineServiceVersion, nil
}

func (f *fakeGCPDetector) AppEngineServiceInstance(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.appEngineServiceInstance, nil
}

func (f *fakeGCPDetector) GCEAvailabilityZoneAndRegion(_ context.Context) (string, string, error) {
	if f.err != nil {
		return "", "", f.err
	}
	return f.gceAvailabilityZone, f.gceRegion, nil
}

func (f *fakeGCPDetector) GCEHostType(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.gceHostType, nil
}

func (f *fakeGCPDetector) GCEHostID(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.gceHostID, nil
}

func (f *fakeGCPDetector) GCEHostName(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	if f.gceHostNameErr != nil {
		return "", f.gceHostNameErr
	}
	return f.gceHostName, nil
}

func (f *fakeGCPDetector) GCEInstanceName(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.gcpGceInstanceName, nil
}

func (f *fakeGCPDetector) GCEInstanceHostname(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.gcpGceInstanceHostname, nil
}

func (f *fakeGCPDetector) GCEInstanceLabels(ctx context.Context) (map[string]string, error) {
	f.gceLabelsCtx = ctx
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.gceLabelsErr != nil {
		return nil, f.gceLabelsErr
	}
	if f.err != nil {
		return nil, f.err
	}
	return f.gcpGceInstanceLabels, nil
}

func (f *fakeGCPDetector) CloudRunJobExecution(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.cloudRunJobExecution, nil
}

func (f *fakeGCPDetector) CloudRunJobTaskIndex(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.cloudRunJobTaskIndex, nil
}

func (f *fakeGCPDetector) GCEManagedInstanceGroup(_ context.Context) (internal.ManagedInstanceGroup, error) {
	if f.migErr != nil {
		return internal.ManagedInstanceGroup{}, f.migErr
	}
	if f.err != nil {
		return internal.ManagedInstanceGroup{}, f.err
	}
	return f.gcpGceManagedInstanceGroup, nil
}

func (f *fakeGCPDetector) BareMetalSolutionInstanceID(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.gcpBareMetalSolutionInstanceID, nil
}

func (f *fakeGCPDetector) BareMetalSolutionCloudRegion(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.gcpBareMetalSolutionCloudRegion, nil
}

func (f *fakeGCPDetector) BareMetalSolutionProjectID(_ context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.gcpBareMetalSolutionProjectID, nil
}
