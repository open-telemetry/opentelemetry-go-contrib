// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package eks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

const (
	testClusterName = "example-cluster"
	testClusterARN  = "arn:aws:eks:us-west-2:123456789012:cluster/example-cluster"
	testIssuer      = "https://oidc.eks.invalid/id/EXAMPLE"
)

// arnTestUtils is an EKS environment whose cluster name comes from the
// amazon-cloudwatch/cluster-info ConfigMap and whose API server publishes
// issuer.
type arnTestUtils struct {
	clusterName string
	issuer      string
	issuerErr   error
	notK8s      bool

	mu          sync.Mutex
	issuerCalls int
}

func (u *arnTestUtils) fileExists(string) bool { return !u.notK8s }

func (u *arnTestUtils) getConfigMap(_ context.Context, namespace, name string) (map[string]string, error) {
	if namespace == cwConfigmapNS && name == cwConfigmapName {
		return map[string]string{"cluster.name": u.clusterName}, nil
	}
	return nil, errors.New("not found")
}

func (*arnTestUtils) getContainerID() (string, error) { return "container-id", nil }

func (*arnTestUtils) getServerVersion(context.Context) (string, error) {
	return "v1.31.0-eks-1234567", nil
}

func (u *arnTestUtils) getOIDCIssuer(context.Context) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.issuerCalls++
	return u.issuer, u.issuerErr
}

func (*arnTestUtils) getNodeProviderID(context.Context, string) (string, error) {
	return "", errors.New("not found")
}

func (u *arnTestUtils) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.issuerCalls
}

type mockEKSClient struct {
	output        *eks.DescribeClusterOutput
	err           error
	returnContext bool

	calls       int
	name        string
	deadline    time.Time
	hasDeadline bool
}

func (m *mockEKSClient) DescribeCluster(ctx context.Context, input *eks.DescribeClusterInput, _ ...func(*eks.Options)) (*eks.DescribeClusterOutput, error) {
	m.calls++
	m.name = aws.ToString(input.Name)
	m.deadline, m.hasDeadline = ctx.Deadline()
	if m.returnContext {
		return nil, ctx.Err()
	}
	return m.output, m.err
}

func describedCluster(arn, issuer string) *eks.DescribeClusterOutput {
	return &eks.DescribeClusterOutput{Cluster: &ekstypes.Cluster{
		Arn:      aws.String(arn),
		Identity: &ekstypes.Identity{Oidc: &ekstypes.OIDC{Issuer: aws.String(issuer)}},
	}}
}

func baseAttributes() []attribute.KeyValue {
	return []attribute.KeyValue{
		semconv.CloudProviderAWS,
		semconv.CloudPlatformAWSEKS,
		semconv.K8SClusterName(testClusterName),
		semconv.ContainerID("container-id"),
	}
}

func TestDetectWithClusterARN(t *testing.T) {
	utils := &arnTestUtils{clusterName: testClusterName, issuer: testIssuer}
	client := &mockEKSClient{output: describedCluster(testClusterARN, testIssuer+"/")}

	before := time.Now()
	res, err := newTestDetector(t, utils, WithClusterARN(), withEKSClient(client)).Detect(t.Context())
	after := time.Now()

	require.NoError(t, err)
	assert.Equal(t, resource.NewWithAttributes(semconv.SchemaURL,
		append(baseAttributes(), semconv.AWSEKSClusterARN(testClusterARN))...), res)
	assert.Equal(t, 1, utils.calls())
	assert.Equal(t, 1, client.calls)
	assert.Equal(t, testClusterName, client.name)
	require.True(t, client.hasDeadline)
	assert.WithinRange(t, client.deadline, before.Add(clusterARNTimeout), after.Add(clusterARNTimeout))
}

func TestDetectWithClusterARNMismatchReturnsPartialResource(t *testing.T) {
	utils := &arnTestUtils{clusterName: testClusterName, issuer: testIssuer}
	client := &mockEKSClient{output: describedCluster(testClusterARN, "https://oidc.eks.invalid/id/OTHER")}

	res, err := newTestDetector(t, utils, WithClusterARN(), withEKSClient(client)).Detect(t.Context())

	require.ErrorIs(t, err, resource.ErrPartialResource)
	require.ErrorIs(t, err, errClusterMismatch)
	assert.Equal(t, resource.NewWithAttributes(semconv.SchemaURL, baseAttributes()...), res)
	assert.Equal(t, 1, client.calls)
}

func TestDetectWithoutClusterARNMakesNoAdditionalRequests(t *testing.T) {
	utils := &arnTestUtils{clusterName: testClusterName, issuerErr: errors.New("must not be called")}

	res, err := newTestDetector(t, utils).Detect(t.Context())

	require.NoError(t, err)
	assert.Equal(t, resource.NewWithAttributes(semconv.SchemaURL, baseAttributes()...), res)
	assert.Zero(t, utils.calls())
}

func TestDetectWithClusterARNRequiresClusterName(t *testing.T) {
	utils := &arnTestUtils{issuer: testIssuer}
	client := &mockEKSClient{output: describedCluster(testClusterARN, testIssuer)}

	res, err := newTestDetector(t, utils, WithClusterARN(), withEKSClient(client)).Detect(t.Context())

	require.ErrorIs(t, err, resource.ErrPartialResource)
	require.ErrorIs(t, err, errClusterNameUnavailable)
	assert.NotNil(t, res)
	assert.Zero(t, utils.calls())
	assert.Zero(t, client.calls)
}

func TestDetectWithClusterARNTrimsConfigMapClusterName(t *testing.T) {
	utils := &arnTestUtils{clusterName: "  " + testClusterName + "\n", issuer: testIssuer}
	client := &mockEKSClient{output: describedCluster(testClusterARN, testIssuer)}

	res, err := newTestDetector(t, utils, WithClusterARN(), withEKSClient(client)).Detect(t.Context())

	require.NoError(t, err)
	assert.Equal(t, testClusterName, client.name)
	assert.Contains(t, res.Attributes(), semconv.K8SClusterName(testClusterName))
}

func TestClusterARNOptionMakesNoRequestsOutsideEKS(t *testing.T) {
	t.Setenv(kubernetesServiceHostEnvVar, "")
	utils := &arnTestUtils{notK8s: true, issuer: testIssuer}
	client := &mockEKSClient{output: describedCluster(testClusterARN, testIssuer)}

	res, err := newTestDetector(t, utils, WithClusterARN(), withEKSClient(client)).Detect(t.Context())

	require.NoError(t, err)
	assert.Equal(t, resource.Empty(), res)
	assert.Zero(t, utils.calls())
	assert.Zero(t, client.calls)
}

func TestClusterARNUsesEC2ClusterNameTag(t *testing.T) {
	const instanceID = "i-0123456789abcdef0"
	imdsMock := new(mockIMDSClient)
	imdsMock.On("GetInstanceIdentityDocument", mock.Anything, mock.Anything).Return(&imds.GetInstanceIdentityDocumentOutput{
		InstanceIdentityDocument: imds.InstanceIdentityDocument{InstanceID: instanceID, Region: "us-west-2", AccountID: "123456789012"},
	}, nil)
	imdsMock.On("GetMetadata", mock.Anything, mock.Anything).Return(nil, errors.New("no hostname"))
	ec2Mock := new(mockEC2Client)
	ec2Mock.On("DescribeInstances", mock.Anything, mock.Anything).Return(&ec2.DescribeInstancesOutput{
		Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{{
			Tags: []ec2types.Tag{{Key: aws.String(clusterNameAwsEksTag), Value: aws.String(testClusterName)}},
		}}}},
	}, nil)
	utils := &arnTestUtils{clusterName: "configmap-name", issuer: testIssuer}
	client := &mockEKSClient{output: describedCluster(testClusterARN, testIssuer)}

	res, err := newTestDetector(t, utils, WithClusterARN(), withEKSClient(client),
		withIMDSClient(imdsMock), withEC2Client(ec2Mock)).Detect(t.Context())

	require.NoError(t, err)
	assert.Equal(t, testClusterName, client.name, "the EC2 tag name is preferred over the ConfigMap")
	assert.Contains(t, res.Attributes(), semconv.AWSEKSClusterARN(testClusterARN))
}

func TestClusterARNKeySelectorAndFilter(t *testing.T) {
	tests := []struct {
		name        string
		opts        []Option
		wantCalls   int
		wantARN     bool
		wantName    bool
		wantPartial bool
	}{
		{
			name:      "ARN without the cluster name attribute",
			opts:      []Option{WithKeySelector(func(k attribute.Key) bool { return k != semconv.K8SClusterNameKey })},
			wantCalls: 1,
			wantARN:   true,
		},
		{
			name:     "ARN key not selected",
			opts:     []Option{WithKeySelector(func(k attribute.Key) bool { return k != semconv.AWSEKSClusterARNKey })},
			wantName: true,
		},
		{
			name:      "ARN filtered out",
			opts:      []Option{WithAttributeFilter(func(kv attribute.KeyValue) bool { return kv.Key != semconv.AWSEKSClusterARNKey })},
			wantCalls: 1,
			wantName:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			utils := &arnTestUtils{clusterName: testClusterName, issuer: testIssuer}
			client := &mockEKSClient{output: describedCluster(testClusterARN, testIssuer)}

			res, err := newTestDetector(t, utils, append([]Option{WithClusterARN(), withEKSClient(client)}, tt.opts...)...).Detect(t.Context())

			require.NoError(t, err)
			assert.Equal(t, tt.wantCalls, client.calls)
			set := res.Set()
			_, hasARN := set.Value(semconv.AWSEKSClusterARNKey)
			_, hasName := set.Value(semconv.K8SClusterNameKey)
			assert.Equal(t, tt.wantARN, hasARN)
			assert.Equal(t, tt.wantName, hasName)
		})
	}
}

func TestClusterARNFailures(t *testing.T) {
	tests := []struct {
		name    string
		utils   *arnTestUtils
		output  *eks.DescribeClusterOutput
		apiErr  error
		wantErr error
	}{
		{
			name:    "live issuer request fails",
			utils:   &arnTestUtils{issuerErr: errors.New("forbidden")},
			wantErr: errLiveIssuerUnavailable,
		},
		{
			name:    "live issuer is empty",
			utils:   &arnTestUtils{issuer: "  //"},
			wantErr: errLiveIssuerUnavailable,
		},
		{
			name:    "describe cluster fails",
			utils:   &arnTestUtils{issuer: testIssuer},
			apiErr:  errors.New("access denied"),
			wantErr: errDescribeClusterFailed,
		},
		{
			name:    "nil response",
			utils:   &arnTestUtils{issuer: testIssuer},
			wantErr: errClusterResponseMissing,
		},
		{
			name:    "response has no cluster",
			utils:   &arnTestUtils{issuer: testIssuer},
			output:  &eks.DescribeClusterOutput{},
			wantErr: errClusterResponseMissing,
		},
		{
			name:    "cluster has no identity",
			utils:   &arnTestUtils{issuer: testIssuer},
			output:  &eks.DescribeClusterOutput{Cluster: &ekstypes.Cluster{}},
			wantErr: errClusterIssuerUnavailable,
		},
		{
			name:    "cluster has no OIDC identity",
			utils:   &arnTestUtils{issuer: testIssuer},
			output:  &eks.DescribeClusterOutput{Cluster: &ekstypes.Cluster{Identity: &ekstypes.Identity{}}},
			wantErr: errClusterIssuerUnavailable,
		},
		{
			name:    "cluster issuer is empty",
			utils:   &arnTestUtils{issuer: testIssuer},
			output:  describedCluster(testClusterARN, " / "),
			wantErr: errClusterIssuerUnavailable,
		},
		{
			name:    "cluster ARN is empty",
			utils:   &arnTestUtils{issuer: testIssuer},
			output:  describedCluster("", testIssuer),
			wantErr: errClusterARNUnavailable,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &mockEKSClient{output: tt.output, err: tt.apiErr}
			detector := newTestDetector(t, tt.utils, WithClusterARN(), withEKSClient(client))

			arn, err := detector.clusterARN.detect(t.Context(), detector, testClusterName)

			require.ErrorIs(t, err, tt.wantErr)
			assert.Empty(t, arn)
		})
	}
}

func TestClusterARNPropagatesDescribeClusterCancellation(t *testing.T) {
	client := &mockEKSClient{returnContext: true}
	detector := newTestDetector(t, &arnTestUtils{issuer: testIssuer}, WithClusterARN(), withEKSClient(client))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := detector.clusterARN.detect(ctx, detector, testClusterName)

	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, errDescribeClusterFailed)
}

func TestClusterARNAWSConfigFailures(t *testing.T) {
	originalLoad := loadAWSConfig
	t.Cleanup(func() { loadAWSConfig = originalLoad })

	t.Run("load fails", func(t *testing.T) {
		loadAWSConfig = func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
			return aws.Config{}, errors.New("bad profile")
		}
		detector := newTestDetector(t, &arnTestUtils{issuer: testIssuer}, WithClusterARN())
		_, err := detector.clusterARN.detect(t.Context(), detector, testClusterName)
		require.ErrorIs(t, err, errAWSConfigUnavailable)
	})

	t.Run("no Region and the issuer is not an EKS issuer", func(t *testing.T) {
		loadAWSConfig = func(context.Context, ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
			return aws.Config{}, nil
		}
		detector := newTestDetector(t, &arnTestUtils{issuer: testIssuer}, WithClusterARN())
		_, err := detector.clusterARN.detect(t.Context(), detector, testClusterName)
		require.ErrorIs(t, err, errAWSRegionUnavailable)
	})

	t.Run("load honors the deadline", func(t *testing.T) {
		loadAWSConfig = func(ctx context.Context, _ ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
			<-ctx.Done()
			return aws.Config{}, errors.New("interrupted")
		}
		detector := newTestDetector(t, &arnTestUtils{issuer: testIssuer}, WithClusterARN())
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		defer cancel()
		_, err := detector.clusterARN.detect(ctx, detector, testClusterName)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func issuerURL(scheme, host, path string) string {
	return (&url.URL{Scheme: scheme, Host: host, Path: path}).String()
}

// awsTransport answers the STS and EKS requests made by clients built from
// the real AWS configuration loader, so the tests make no network requests.
type awsTransport struct {
	issuer string

	mu    sync.Mutex
	hosts []string
}

func (tr *awsTransport) Do(req *http.Request) (*http.Response, error) {
	tr.mu.Lock()
	tr.hosts = append(tr.hosts, req.URL.Host)
	tr.mu.Unlock()

	var contentType, body string
	switch {
	case strings.HasPrefix(req.URL.Host, "sts."):
		contentType = "text/xml"
		body = `<AssumeRoleWithWebIdentityResponse><AssumeRoleWithWebIdentityResult><Credentials>` +
			`<AccessKeyId>AKIDEXAMPLE</AccessKeyId><SecretAccessKey>SECRET</SecretAccessKey>` +
			`<SessionToken>TOKEN</SessionToken><Expiration>2100-01-01T00:00:00Z</Expiration>` +
			`</Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`
	case strings.HasPrefix(req.URL.Host, "eks."):
		contentType = "application/json"
		b, err := json.Marshal(map[string]any{"cluster": map[string]any{
			"arn":      testClusterARN,
			"identity": map[string]any{"oidc": map[string]any{"issuer": tr.issuer}},
		}})
		if err != nil {
			return nil, err
		}
		body = string(b)
	default:
		return nil, fmt.Errorf("unexpected request to %s", req.URL.Host)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {contentType}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func (tr *awsTransport) requestHosts() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return slices.Clone(tr.hosts)
}

// setWebIdentityEnv configures web identity (IRSA) credentials, as EKS does
// for a pod with an IAM role, and clears every other credential and Region
// source.
func setWebIdentityEnv(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("token"), 0o600))

	for k, v := range map[string]string{
		"AWS_CONFIG_FILE":                        filepath.Join(dir, "config"),
		"AWS_SHARED_CREDENTIALS_FILE":            filepath.Join(dir, "credentials"),
		"AWS_PROFILE":                            "",
		"AWS_DEFAULT_PROFILE":                    "",
		"AWS_REGION":                             "",
		"AWS_DEFAULT_REGION":                     "",
		"AWS_ACCESS_KEY_ID":                      "",
		"AWS_SECRET_ACCESS_KEY":                  "",
		"AWS_SESSION_TOKEN":                      "",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI":     "",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "",
		"AWS_ENDPOINT_URL":                       "",
		"AWS_ENDPOINT_URL_STS":                   "",
		"AWS_ENDPOINT_URL_EKS":                   "",
		"AWS_USE_FIPS_ENDPOINT":                  "",
		"AWS_USE_DUALSTACK_ENDPOINT":             "",
		"AWS_EC2_METADATA_DISABLED":              "true",
		"AWS_WEB_IDENTITY_TOKEN_FILE":            tokenFile,
		"AWS_ROLE_ARN":                           "arn:aws:iam::123456789012:role/example",
		"AWS_ROLE_SESSION_NAME":                  "example",
	} {
		t.Setenv(k, v)
	}
}

func TestClusterARNRegionWithWebIdentityCredentials(t *testing.T) {
	originalLoad := loadAWSConfig
	t.Cleanup(func() { loadAWSConfig = originalLoad })

	issuer := issuerURL("https", "oidc.eks.eu-west-1.amazonaws.com", "/id/EXAMPLE")
	tests := []struct {
		name   string
		region string
		want   string
	}{
		{name: "Region from issuer", want: "eu-west-1"},
		{name: "configured Region takes precedence", region: "us-west-2", want: "us-west-2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setWebIdentityEnv(t)
			t.Setenv("AWS_REGION", tt.region)
			transport := &awsTransport{issuer: issuer}
			loadAWSConfig = func(ctx context.Context, opts ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
				return awsconfig.LoadDefaultConfig(ctx, append(opts, awsconfig.WithHTTPClient(transport))...)
			}
			detector := newTestDetector(t, &arnTestUtils{issuer: issuer}, WithClusterARN())

			arn, err := detector.clusterARN.detect(t.Context(), detector, testClusterName)

			require.NoError(t, err)
			assert.Equal(t, testClusterARN, arn)
			assert.Equal(t, []string{
				"sts." + tt.want + ".amazonaws.com",
				"eks." + tt.want + ".amazonaws.com",
			}, transport.requestHosts())
		})
	}
}

func TestClusterARNWithAWSConfig(t *testing.T) {
	issuer := issuerURL("https", "oidc.eks.ap-southeast-2.amazonaws.com", "/id/EXAMPLE")
	tests := []struct {
		name   string
		region string
		want   string
	}{
		{name: "Region from issuer", want: "ap-southeast-2"},
		{name: "configured Region takes precedence", region: "us-east-2", want: "us-east-2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := &awsTransport{issuer: issuer}
			cfg := aws.Config{
				Region:      tt.region,
				Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
				HTTPClient:  transport,
			}
			detector := newTestDetector(t, &arnTestUtils{issuer: issuer}, WithClusterARN(), WithAWSConfig(cfg))

			arn, err := detector.clusterARN.detect(t.Context(), detector, testClusterName)

			require.NoError(t, err)
			assert.Equal(t, testClusterARN, arn)
			assert.Equal(t, []string{"eks." + tt.want + ".amazonaws.com"}, transport.requestHosts())
		})
	}
}

func TestRegionFromIssuer(t *testing.T) {
	const idPath = "/id/EXAMPLE"
	tests := []struct {
		name   string
		issuer string
		want   string
	}{
		{name: "commercial", issuer: issuerURL("https", "oidc.eks.us-west-2.amazonaws.com", idPath), want: "us-west-2"},
		{name: "GovCloud", issuer: issuerURL("https", "oidc.eks.us-gov-west-1.amazonaws.com", idPath), want: "us-gov-west-1"},
		{name: "China", issuer: issuerURL("https", "oidc.eks.cn-north-1.amazonaws.com.cn", idPath), want: "cn-north-1"},
		{name: "EU sovereign", issuer: issuerURL("https", "oidc.eks.eusc-de-east-1.amazonaws.eu", idPath), want: "eusc-de-east-1"},
		{name: "ISO", issuer: issuerURL("https", "oidc.eks.us-iso-east-1.c2s.ic.gov", idPath), want: "us-iso-east-1"},
		{name: "ISOB", issuer: issuerURL("https", "oidc.eks.us-isob-east-1.sc2s.sgov.gov", idPath), want: "us-isob-east-1"},
		{name: "empty", issuer: ""},
		{name: "test issuer", issuer: testIssuer},
		{name: "http scheme", issuer: issuerURL("http", "oidc.eks.us-west-2.amazonaws.com", idPath)},
		{name: "port", issuer: issuerURL("https", "oidc.eks.us-west-2.amazonaws.com:8443", idPath)},
		{name: "userinfo", issuer: (&url.URL{Scheme: "https", User: url.User("user"), Host: "oidc.eks.us-west-2.amazonaws.com", Path: idPath}).String()},
		{name: "no path", issuer: issuerURL("https", "oidc.eks.us-west-2.amazonaws.com", "")},
		{name: "empty id", issuer: issuerURL("https", "oidc.eks.us-west-2.amazonaws.com", "/id/")},
		{name: "unknown suffix", issuer: issuerURL("https", "oidc.eks.us-west-2.example.com", idPath)},
		{name: "suffix not at end", issuer: issuerURL("https", "oidc.eks.us-west-2.amazonaws.com.example.com", idPath)},
		{name: "upper case Region", issuer: issuerURL("https", "oidc.eks.US-WEST-2.amazonaws.com", idPath)},
		{name: "Region without number", issuer: issuerURL("https", "oidc.eks.us-west.amazonaws.com", idPath)},
		{name: "no oidc prefix", issuer: issuerURL("https", "eks.us-west-2.amazonaws.com", idPath)},
		{name: "API server", issuer: issuerURL("https", "kubernetes.default.svc", "")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, regionFromIssuer(tt.issuer))
		})
	}
}

func TestDefaultLeavesClusterARNDisabled(t *testing.T) {
	assert.Nil(t, NewResourceDetector().(*resourceDetector).clusterARN)
	assert.NotNil(t, NewResourceDetectorWithOptions(WithClusterARN()).(*resourceDetector).clusterARN)
}

func TestClusterARNConcurrentDetect(t *testing.T) {
	utils := &arnTestUtils{clusterName: testClusterName, issuer: testIssuer}
	detector := newTestDetector(t, utils, WithClusterARN(),
		withEKSClient(&lockedEKSClient{output: describedCluster(testClusterARN, testIssuer)}))

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			res, err := detector.Detect(t.Context())
			assert.NoError(t, err)
			assert.Contains(t, res.Attributes(), semconv.AWSEKSClusterARN(testClusterARN))
		})
	}
	wg.Wait()
	assert.Equal(t, 8, utils.calls())
}

type lockedEKSClient struct {
	output *eks.DescribeClusterOutput
}

func (c *lockedEKSClient) DescribeCluster(context.Context, *eks.DescribeClusterInput, ...func(*eks.Options)) (*eks.DescribeClusterOutput, error) {
	return c.output, nil
}
