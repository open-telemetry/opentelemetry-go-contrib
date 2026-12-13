// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ecs

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"

	metadata "github.com/brunoscheufler/aws-ecs-metadata-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

// Create interface for functions that need to be mocked.
type MockDetectorUtils struct {
	mock.Mock
}

func (detectorUtils *MockDetectorUtils) getContainerID() (string, error) {
	args := detectorUtils.Called()
	return args.String(0), args.Error(1)
}

func (detectorUtils *MockDetectorUtils) getContainerName() (string, error) {
	args := detectorUtils.Called()
	return args.String(0), args.Error(1)
}

func (detectorUtils *MockDetectorUtils) getContainerMetadataV4(context.Context) (*metadata.ContainerMetadataV4, error) {
	args := detectorUtils.Called()
	return args.Get(0).(*metadata.ContainerMetadataV4), args.Error(1)
}

func (detectorUtils *MockDetectorUtils) getTaskMetadataV4(context.Context) (*metadata.TaskMetadataV4, error) {
	args := detectorUtils.Called()
	return args.Get(0).(*metadata.TaskMetadataV4), args.Error(1)
}

// successfully returns resource when process is running on Amazon ECS environment
// with no Metadata v4.
func TestDetectV3(t *testing.T) {
	t.Setenv(metadataV3EnvVar, "3")

	detectorUtils := new(MockDetectorUtils)

	detectorUtils.On("getContainerName").Return("container-Name", nil)
	detectorUtils.On("getContainerID").Return("0123456789A", nil)
	detectorUtils.On("getContainerMetadataV4").Return(nil, fmt.Errorf("not supported"))
	detectorUtils.On("getTaskMetadataV4").Return(nil, fmt.Errorf("not supported"))

	attributes := []attribute.KeyValue{
		semconv.CloudProviderAWS,
		semconv.CloudPlatformAWSECS,
		semconv.ContainerName("container-Name"),
		semconv.ContainerID("0123456789A"),
	}
	expectedResource := resource.NewWithAttributes(semconv.SchemaURL, attributes...)
	detector := &resourceDetector{utils: detectorUtils}
	res, _ := detector.Detect(t.Context())

	assert.Equal(t, expectedResource, res, "Resource returned is incorrect")
}

// successfully returns resource when process is running on Amazon ECS environment
// with Metadata v4.
func TestDetectV4(t *testing.T) {
	t.Setenv(metadataV4EnvVar, "4")

	detectorUtils := new(MockDetectorUtils)

	detectorUtils.On("getContainerName").Return("container-Name", nil)
	detectorUtils.On("getContainerID").Return("0123456789A", nil)
	detectorUtils.On("getContainerMetadataV4").Return(&metadata.ContainerMetadataV4{
		ContainerARN: "arn:aws:ecs:us-west-2:111122223333:container/05966557-f16c-49cb-9352-24b3a0dcd0e1",
	}, nil)
	detectorUtils.On("getTaskMetadataV4").Return(&metadata.TaskMetadataV4{
		Cluster:       "arn:aws:ecs:us-west-2:111122223333:cluster/default",
		TaskARN:       "arn:aws:ecs:us-west-2:111122223333:task/default/e9028f8d5d8e4f258373e7b93ce9a3c3",
		Family:        "curltest",
		Revision:      "3",
		DesiredStatus: "RUNNING",
		KnownStatus:   "RUNNING",
		Limits: metadata.Limits{
			CPU:    0.25,
			Memory: 512,
		},
		AvailabilityZone: "us-west-2a",
		LaunchType:       "FARGATE",
	}, nil)

	attributes := []attribute.KeyValue{
		semconv.CloudProviderAWS,
		semconv.CloudPlatformAWSECS,
		semconv.CloudAccountID("111122223333"),
		semconv.CloudRegion("us-west-2"),
		semconv.CloudAvailabilityZone("us-west-2a"),
		semconv.CloudResourceID("arn:aws:ecs:us-west-2:111122223333:container/05966557-f16c-49cb-9352-24b3a0dcd0e1"),
		semconv.ContainerName("container-Name"),
		semconv.ContainerID("0123456789A"),
		semconv.AWSECSClusterARN("arn:aws:ecs:us-west-2:111122223333:cluster/default"),
		semconv.AWSECSTaskARN("arn:aws:ecs:us-west-2:111122223333:task/default/e9028f8d5d8e4f258373e7b93ce9a3c3"),
		semconv.AWSECSTaskID("e9028f8d5d8e4f258373e7b93ce9a3c3"),
		semconv.AWSECSLaunchtypeKey.String("fargate"),
		semconv.AWSECSTaskFamily("curltest"),
		semconv.AWSECSTaskRevision("3"),
		semconv.AWSECSContainerARN("arn:aws:ecs:us-west-2:111122223333:container/05966557-f16c-49cb-9352-24b3a0dcd0e1"),
	}
	expectedResource := resource.NewWithAttributes(semconv.SchemaURL, attributes...)
	detector := &resourceDetector{utils: detectorUtils}
	res, _ := detector.Detect(t.Context())

	assert.Equal(t, expectedResource, res, "Resource returned is incorrect")
}

func TestDetectV4TaskID(t *testing.T) {
	tests := []struct {
		name    string
		taskARN string
		want    string
	}{
		{name: "long ARN format", taskARN: "arn:aws:ecs:us-west-2:111122223333:task/default/e9028f8d5d8e4f258373e7b93ce9a3c3", want: "e9028f8d5d8e4f258373e7b93ce9a3c3"},
		{name: "legacy ARN format", taskARN: "arn:aws:ecs:us-west-2:111122223333:task/e9028f8d5d8e4f258373e7b93ce9a3c3", want: "e9028f8d5d8e4f258373e7b93ce9a3c3"},
		{name: "task ID only", taskARN: "e9028f8d5d8e4f258373e7b93ce9a3c3", want: "e9028f8d5d8e4f258373e7b93ce9a3c3"},
		{name: "empty resource", taskARN: "arn:aws:ecs:us-west-2:111122223333:"},
		{name: "resource ends with slash", taskARN: "arn:aws:ecs:us-west-2:111122223333:task/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(metadataV4EnvVar, "4")

			detectorUtils := new(MockDetectorUtils)
			detectorUtils.On("getContainerName").Return("container-Name", nil)
			detectorUtils.On("getContainerID").Return("0123456789A", nil)
			detectorUtils.On("getContainerMetadataV4").Return(&metadata.ContainerMetadataV4{
				ContainerARN: "arn:aws:ecs:us-west-2:111122223333:container/05966557-f16c-49cb-9352-24b3a0dcd0e1",
			}, nil)
			detectorUtils.On("getTaskMetadataV4").Return(&metadata.TaskMetadataV4{
				Cluster: "default",
				TaskARN: tt.taskARN,
			}, nil)

			detector := &resourceDetector{utils: detectorUtils}
			res, err := detector.Detect(t.Context())
			require.NoError(t, err)

			got, ok := res.Set().Value(semconv.AWSECSTaskIDKey)
			if tt.want == "" {
				assert.False(t, ok, "aws.ecs.task.id should be omitted when the ID is empty")
				return
			}
			require.True(t, ok, "aws.ecs.task.id is missing")
			assert.Equal(t, tt.want, got.AsString())
		})
	}
}

// returns empty resource when detector receives a bad task ARN from the Metadata v4 endpoint.
func TestDetectBadARNsv4(t *testing.T) {
	t.Setenv(metadataV4EnvVar, "4")

	detectorUtils := new(MockDetectorUtils)

	detectorUtils.On("getContainerName").Return("container-Name", nil)
	detectorUtils.On("getContainerID").Return("0123456789A", nil)
	detectorUtils.On("getContainerMetadataV4").Return(&metadata.ContainerMetadataV4{
		ContainerARN: "container/05966557-f16c-49cb-9352-24b3a0dcd0e1",
	}, nil)
	detectorUtils.On("getTaskMetadataV4").Return(&metadata.TaskMetadataV4{
		Cluster:       "default",
		TaskARN:       "default/e9028f8d5d8e4f258373e7b93ce9a3c3",
		Family:        "curltest",
		Revision:      "3",
		DesiredStatus: "RUNNING",
		KnownStatus:   "RUNNING",
		Limits: metadata.Limits{
			CPU:    0.25,
			Memory: 512,
		},
		AvailabilityZone: "us-west-2a",
		LaunchType:       "FARGATE",
	}, nil)

	detector := &resourceDetector{utils: detectorUtils}
	_, err := detector.Detect(t.Context())

	assert.Equal(t, errCannotParseTaskArn, err)
}

func TestDetectV4ContainerID(t *testing.T) {
	tests := []struct {
		name     string
		cgroupID string
		dockerID string
		want     string
	}{
		{name: "cgroup ID", cgroupID: "0123456789A", dockerID: "0123456789B", want: "0123456789A"},
		{name: "Fargate DockerId", dockerID: "cd189a933e5849daa93386466019ab50-2495160603", want: "cd189a933e5849daa93386466019ab50-2495160603"},
		{name: "no ID"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(metadataV4EnvVar, "4")

			detectorUtils := new(MockDetectorUtils)
			detectorUtils.On("getContainerName").Return("container-Name", nil)
			detectorUtils.On("getContainerID").Return(tt.cgroupID, nil)
			detectorUtils.On("getContainerMetadataV4").Return(&metadata.ContainerMetadataV4{
				ContainerARN: "arn:aws:ecs:us-west-2:111122223333:container/05966557-f16c-49cb-9352-24b3a0dcd0e1",
				DockerID:     tt.dockerID,
			}, nil)
			detectorUtils.On("getTaskMetadataV4").Return(&metadata.TaskMetadataV4{
				Cluster: "default",
				TaskARN: "arn:aws:ecs:us-west-2:111122223333:task/default/e9028f8d5d8e4f258373e7b93ce9a3c3",
			}, nil)

			detector := &resourceDetector{utils: detectorUtils}
			res, err := detector.Detect(t.Context())
			require.NoError(t, err)

			got, ok := res.Set().Value(semconv.ContainerIDKey)
			if tt.want == "" {
				assert.False(t, ok, "container.id should be omitted when the ID is empty")
				return
			}
			require.True(t, ok, "container.id is missing")
			assert.Equal(t, tt.want, got.AsString())
		})
	}
}

// returns empty resource when detector cannot read container ID.
func TestDetectCannotReadContainerID(t *testing.T) {
	t.Setenv(metadataV3EnvVar, "3")
	detectorUtils := new(MockDetectorUtils)

	detectorUtils.On("getContainerName").Return("container-Name", nil)
	detectorUtils.On("getContainerID").Return("", nil)
	detectorUtils.On("getContainerMetadataV4").Return(nil, fmt.Errorf("not supported"))
	detectorUtils.On("getTaskMetadataV4").Return(nil, fmt.Errorf("not supported"))

	attributes := []attribute.KeyValue{
		semconv.CloudProviderAWS,
		semconv.CloudPlatformAWSECS,
		semconv.ContainerName("container-Name"),
	}
	expectedResource := resource.NewWithAttributes(semconv.SchemaURL, attributes...)
	detector := &resourceDetector{utils: detectorUtils}
	res, err := detector.Detect(t.Context())

	assert.NoError(t, err)
	assert.Equal(t, expectedResource, res, "Resource returned is incorrect")
}

// returns empty resource when detector cannot read container Name.
func TestDetectCannotReadContainerName(t *testing.T) {
	t.Setenv(metadataV3EnvVar, "3")
	detectorUtils := new(MockDetectorUtils)

	detectorUtils.On("getContainerName").Return("", errCannotReadContainerName)
	detectorUtils.On("getContainerID").Return("0123456789A", nil)
	detectorUtils.On("getContainerMetadataV4").Return(nil, fmt.Errorf("not supported"))
	detectorUtils.On("getTaskMetadataV4").Return(nil, fmt.Errorf("not supported"))

	detector := &resourceDetector{utils: detectorUtils}
	res, err := detector.Detect(t.Context())

	assert.Equal(t, errCannotReadContainerName, err)
	assert.Empty(t, res.Attributes())
}

// returns empty resource when process is not running ECS.
func TestReturnsIfNoEnvVars(t *testing.T) {
	detector := &resourceDetector{utils: nil}
	res, err := detector.Detect(t.Context())

	// When not on ECS, the detector should return nil and not error.
	assert.NoError(t, err, "failure to detect when not on platform must not be an error")
	assert.Nil(t, res, "failure to detect should return a nil Resource to optimize merge")
}

// handles alternative aws partitions (e.g. AWS GovCloud).
func TestLogsAttributesAlternatePartition(t *testing.T) {
	detector := &resourceDetector{utils: nil}

	containerMetadata := &metadata.ContainerMetadataV4{
		LogDriver: "awslogs",
		LogOptions: struct {
			AwsLogsCreateGroup string `json:"awslogs-create-group"`
			AwsLogsGroup       string `json:"awslogs-group"`
			AwsLogsStream      string `json:"awslogs-stream"`
			AwsRegion          string `json:"awslogs-region"`
		}{
			"fake-create",
			"fake-group",
			"fake-stream",
			"",
		},
		ContainerARN: "arn:arn-partition:arn-svc:arn-region:arn-account:arn-resource",
	}
	actualAttributes, err := detector.getLogsAttributes(containerMetadata)
	assert.NoError(t, err, "failure with nonstandard partition")

	expectedAttributes := []attribute.KeyValue{
		semconv.AWSLogGroupNames(containerMetadata.LogOptions.AwsLogsGroup),
		semconv.AWSLogGroupARNs("arn:arn-partition:logs:arn-region:arn-account:log-group:fake-group:*"),
		semconv.AWSLogStreamNames(containerMetadata.LogOptions.AwsLogsStream),
		semconv.AWSLogStreamARNs("arn:arn-partition:logs:arn-region:arn-account:log-group:fake-group:log-stream:fake-stream"),
	}
	assert.Equal(t, expectedAttributes, actualAttributes, "logs attributes are incorrect")
}

func TestCgroupContainerID(t *testing.T) {
	cgroups := []struct {
		cgroupPath      string
		wantContainerID string
	}{
		{
			"10:memory:/ecs/my-task-name/1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
			"1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
		},
		{
			"10:memory:/ecs/api_service_1/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		},
		{
			"10:memory:/ecs/my-task-name/12345abc",
			"",
		},
		{
			"10:memory:/docker/my-task-name/1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
			"",
		},
	}

	for _, c := range cgroups {
		t.Run(c.cgroupPath, func(t *testing.T) {
			containerID := getCgroupContainerID([]byte(c.cgroupPath))
			assert.Equal(t, c.wantContainerID, containerID)
		})
	}
}

func TestNewResourceDetector(t *testing.T) {
	detector := NewResourceDetector()
	require.NotNil(t, detector)

	res, err := detector.Detect(t.Context())
	assert.NoError(t, err)
	assert.Nil(t, res)
}

func TestNewResourceDetectorDisablesProxy(t *testing.T) {
	proxy := "http://" + net.JoinHostPort("127.0.0.1", "1")
	t.Setenv("HTTP_PROXY", proxy)
	t.Setenv("HTTPS_PROXY", proxy)

	detector, ok := NewResourceDetector().(*resourceDetector)
	require.True(t, ok)
	utils, ok := detector.utils.(ecsDetectorUtils)
	require.True(t, ok)
	require.NotNil(t, utils.client)
	transport, ok := utils.client.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, transport.Proxy)
	assert.True(t, transport.DisableKeepAlives)
	assert.NotNil(t, transport.DialContext, "dial to the metadata endpoint must be bounded")
}

func TestLogsAttributesErrors(t *testing.T) {
	detector := &resourceDetector{utils: nil}

	tests := []struct {
		name          string
		metadata      *metadata.ContainerMetadataV4
		expectedAttrs []attribute.KeyValue
		expectedErr   error
	}{
		{
			name: "non-awslogs driver returns empty slice without error",
			metadata: &metadata.ContainerMetadataV4{
				LogDriver: "json-file",
			},
			expectedAttrs: []attribute.KeyValue{},
		},
		{
			name: "missing awslogs group returns error",
			metadata: &metadata.ContainerMetadataV4{
				LogDriver: "awslogs",
				LogOptions: struct {
					AwsLogsCreateGroup string `json:"awslogs-create-group"`
					AwsLogsGroup       string `json:"awslogs-group"`
					AwsLogsStream      string `json:"awslogs-stream"`
					AwsRegion          string `json:"awslogs-region"`
				}{
					AwsLogsGroup:  "",
					AwsLogsStream: "valid-stream",
				},
				ContainerARN: "arn:aws:ecs:us-west-2:111122223333:container/05966557-f16c-49cb-9352-24b3a0dcd0e1",
			},
			expectedErr: errCannotRetrieveLogsGroupMetadataV4,
		},
		{
			name: "missing awslogs stream returns error",
			metadata: &metadata.ContainerMetadataV4{
				LogDriver: "awslogs",
				LogOptions: struct {
					AwsLogsCreateGroup string `json:"awslogs-create-group"`
					AwsLogsGroup       string `json:"awslogs-group"`
					AwsLogsStream      string `json:"awslogs-stream"`
					AwsRegion          string `json:"awslogs-region"`
				}{
					AwsLogsGroup:  "valid-group",
					AwsLogsStream: "",
				},
				ContainerARN: "arn:aws:ecs:us-west-2:111122223333:container/05966557-f16c-49cb-9352-24b3a0dcd0e1",
			},
			expectedErr: errCannotRetrieveLogsStreamMetadataV4,
		},
		{
			name: "malformed container ARN with fewer than 6 segments",
			metadata: &metadata.ContainerMetadataV4{
				LogDriver: "awslogs",
				LogOptions: struct {
					AwsLogsCreateGroup string `json:"awslogs-create-group"`
					AwsLogsGroup       string `json:"awslogs-group"`
					AwsLogsStream      string `json:"awslogs-stream"`
					AwsRegion          string `json:"awslogs-region"`
				}{
					AwsLogsGroup:  "valid-group",
					AwsLogsStream: "valid-stream",
				},
				ContainerARN: "arn:aws:ecs:us-west-2",
			},
			expectedErr: errCannotRetrieveLogsStreamMetadataV4,
		},
		{
			name: "fallback to container ARN region when log options region is empty",
			metadata: &metadata.ContainerMetadataV4{
				LogDriver: "awslogs",
				LogOptions: struct {
					AwsLogsCreateGroup string `json:"awslogs-create-group"`
					AwsLogsGroup       string `json:"awslogs-group"`
					AwsLogsStream      string `json:"awslogs-stream"`
					AwsRegion          string `json:"awslogs-region"`
				}{
					AwsLogsGroup:  "my-group",
					AwsLogsStream: "my-stream",
					AwsRegion:     "",
				},
				ContainerARN: "arn:aws:ecs:us-east-1:123456789012:container/abc",
			},
			expectedAttrs: []attribute.KeyValue{
				semconv.AWSLogGroupNames("my-group"),
				semconv.AWSLogGroupARNs("arn:aws:logs:us-east-1:123456789012:log-group:my-group:*"),
				semconv.AWSLogStreamNames("my-stream"),
				semconv.AWSLogStreamARNs("arn:aws:logs:us-east-1:123456789012:log-group:my-group:log-stream:my-stream"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attrs, err := detector.getLogsAttributes(tt.metadata)
			if tt.expectedErr != nil {
				assert.ErrorIs(t, err, tt.expectedErr)
				assert.Nil(t, attrs)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedAttrs, attrs)
			}
		})
	}
}

func TestDetectErrorsV4(t *testing.T) {
	t.Setenv(metadataV4EnvVar, "4")

	var nilTaskMeta *metadata.TaskMetadataV4

	errLookup := errors.New("lookup failed")

	tests := []struct {
		name        string
		setupUtils  func(*MockDetectorUtils)
		expectedErr error
	}{
		{
			name: "container ID lookup error",
			setupUtils: func(m *MockDetectorUtils) {
				m.On("getContainerName").Return("my-container", nil)
				m.On("getContainerID").Return("", errLookup)
			},
			expectedErr: errLookup,
		},
		{
			name: "task metadata v4 lookup error",
			setupUtils: func(m *MockDetectorUtils) {
				m.On("getContainerName").Return("my-container", nil)
				m.On("getContainerID").Return("12345", nil)
				m.On("getContainerMetadataV4").Return(&metadata.ContainerMetadataV4{
					ContainerARN: "arn:aws:ecs:us-west-2:111122223333:container/05966557",
				}, nil)
				m.On("getTaskMetadataV4").Return(nilTaskMeta, errLookup)
			},
			expectedErr: errLookup,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := new(MockDetectorUtils)
			tt.setupUtils(m)

			detector := &resourceDetector{utils: m}
			res, err := detector.Detect(t.Context())

			assert.ErrorIs(t, err, tt.expectedErr)
			assert.Equal(t, resource.Empty(), res)
			m.AssertExpectations(t)
		})
	}
}

func TestDetectPartialV4(t *testing.T) {
	t.Setenv(metadataV4EnvVar, "4")

	errLookup := errors.New("lookup failed")
	containerARN := "arn:aws:ecs:us-west-2:111122223333:container/05966557"
	taskMetadata := &metadata.TaskMetadataV4{
		Cluster:    "arn:aws:ecs:us-west-2:111122223333:cluster/default",
		TaskARN:    "arn:aws:ecs:us-west-2:111122223333:task/default/e9028f8d5d8e4f258373e7b93ce9a3c3",
		Family:     "test",
		Revision:   "1",
		LaunchType: "EC2",
	}
	taskAttributes := []attribute.KeyValue{
		semconv.CloudProviderAWS,
		semconv.CloudPlatformAWSECS,
		semconv.ContainerName("my-container"),
		semconv.CloudRegion("us-west-2"),
		semconv.CloudAccountID("111122223333"),
		semconv.AWSECSClusterARN("arn:aws:ecs:us-west-2:111122223333:cluster/default"),
		semconv.AWSECSLaunchtypeEC2,
		semconv.AWSECSTaskARN("arn:aws:ecs:us-west-2:111122223333:task/default/e9028f8d5d8e4f258373e7b93ce9a3c3"),
		semconv.AWSECSTaskFamily("test"),
		semconv.AWSECSTaskRevision("1"),
		semconv.AWSECSTaskID("e9028f8d5d8e4f258373e7b93ce9a3c3"),
	}

	tests := []struct {
		name              string
		cgroupContainerID string
		containerMetadata *metadata.ContainerMetadataV4
		containerErr      error
		expectedAttrs     []attribute.KeyValue
		expectedErr       error
	}{
		{
			name:              "container metadata v4 lookup error",
			cgroupContainerID: "12345",
			containerErr:      errLookup,
			expectedAttrs:     append([]attribute.KeyValue{semconv.ContainerID("12345")}, taskAttributes...),
			expectedErr:       errLookup,
		},
		{
			name:          "no cgroup container ID and container metadata v4 lookup error",
			containerErr:  errLookup,
			expectedAttrs: taskAttributes,
			expectedErr:   errLookup,
		},
		{
			name:              "incomplete awslogs options",
			cgroupContainerID: "67890",
			containerMetadata: &metadata.ContainerMetadataV4{
				ContainerARN: containerARN,
				LogDriver:    "awslogs",
				// Empty AwsLogsGroup triggers errCannotRetrieveLogsGroupMetadataV4.
			},
			expectedAttrs: append([]attribute.KeyValue{
				semconv.ContainerID("67890"),
				semconv.CloudResourceID(containerARN),
				semconv.AWSECSContainerARN(containerARN),
			}, taskAttributes...),
			expectedErr: errCannotRetrieveLogsGroupMetadataV4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := new(MockDetectorUtils)
			m.On("getContainerName").Return("my-container", nil)
			m.On("getContainerID").Return(tt.cgroupContainerID, nil)
			m.On("getContainerMetadataV4").Return(tt.containerMetadata, tt.containerErr)
			m.On("getTaskMetadataV4").Return(taskMetadata, nil)

			detector := &resourceDetector{utils: m}
			res, err := detector.Detect(t.Context())

			assert.ErrorIs(t, err, resource.ErrPartialResource)
			assert.ErrorIs(t, err, tt.expectedErr)
			assert.Equal(t, resource.NewWithAttributes(semconv.SchemaURL, tt.expectedAttrs...), res)
			m.AssertExpectations(t)
		})
	}
}
