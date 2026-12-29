// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package eks provides a resource detector for AWS EKS.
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
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"k8s.io/client-go/rest"
)

const (
	k8sTokenPath                    = "/var/run/secrets/kubernetes.io/serviceaccount/token" //nolint:gosec // False positive G101: Potential hardcoded credentials. The detector only check if the token exists.
	k8sCertPath                     = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	authConfigmapNS                 = "kube-system"
	authConfigmapName               = "aws-auth"
	cwConfigmapNS                   = "amazon-cloudwatch"
	cwConfigmapName                 = "cluster-info"
	defaultCgroupPath               = "/proc/self/cgroup"
	containerIDLength               = 64
	configMapTimeout                = 10 * time.Second
	k8sAPITimeout                   = 10 * time.Second
	imdsTimeout                     = 2 * time.Second
	ec2Timeout                      = 5 * time.Second
	kubernetesServiceHostEnvVar     = "KUBERNETES_SERVICE_HOST"
	eksClusterStringIdentifier      = "-eks-"
	eksOIDCIssuerIdentifier         = "oidc.eks."
	oidcDiscoveryPath               = "/.well-known/openid-configuration"
	eksIRSATokenPathIdentifier      = "eks.amazonaws.com" //nolint:gosec // not a credential
	eksPodIdentityPathIdentifier    = "eks-pod-identity"
	awsWebIdentityTokenFileEnvVar   = "AWS_WEB_IDENTITY_TOKEN_FILE"            //nolint:gosec // env var name, not a credential
	awsContainerAuthTokenFileEnvVar = "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE" //nolint:gosec // env var name, not a credential
	defaultNodeEnvVar               = "K8S_NODE_NAME"

	clusterNameAwsEksTag     = "aws:eks:cluster-name"
	clusterNameEksTag        = "eks:cluster-name"
	kubernetesClusterNameTag = "kubernetes.io/cluster/"
)

// detectorUtils is used for testing the resourceDetector by abstracting functions that rely on external systems.
type detectorUtils interface {
	fileExists(filename string) bool
	getConfigMap(ctx context.Context, namespace, name string) (map[string]string, error)
	getContainerID() (string, error)
	getServerVersion(ctx context.Context) (string, error)
	getOIDCIssuer(ctx context.Context) (string, error)
	getNodeProviderID(ctx context.Context, nodeName string) (string, error)
}

// imdsClient captures the subset of EC2 IMDS methods needed by the detector.
type imdsClient interface {
	GetInstanceIdentityDocument(ctx context.Context, params *imds.GetInstanceIdentityDocumentInput, optFns ...func(*imds.Options)) (*imds.GetInstanceIdentityDocumentOutput, error)
	GetMetadata(ctx context.Context, params *imds.GetMetadataInput, optFns ...func(*imds.Options)) (*imds.GetMetadataOutput, error)
}

// ec2Client captures the subset of EC2 API methods needed by the detector.
type ec2Client interface {
	DescribeInstances(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
}

var errK8sClientUnavailable = errors.New("kubernetes API client unavailable")

// This struct will implement the detectorUtils interface.
// The Kubernetes client is created on first use so IRSA, Pod Identity, and
// IMDS detection work without it.
type eksDetectorUtils struct {
	inClusterConfig func() (*rest.Config, error)

	initOnce sync.Once
	host     string
	client   *http.Client
	initErr  error
}

// configMap is the subset of a Kubernetes ConfigMap response needed by the detector.
type configMap struct {
	Data map[string]string `json:"data"`
}

// node is the subset of a Kubernetes Node response needed by the detector.
type node struct {
	Spec struct {
		ProviderID string `json:"providerID"`
	} `json:"spec"`
}

// serverVersion is the subset of a Kubernetes /version response needed by the detector.
type serverVersion struct {
	GitVersion string `json:"gitVersion"`
}

// oidcConfiguration is the subset of the service account issuer discovery
// document needed by the detector.
type oidcConfiguration struct {
	Issuer string `json:"issuer"`
}

type nodeMetadata struct {
	instanceID       string
	availabilityZone string
	region           string
	accountID        string
	imageID          string
	instanceType     string
	hostname         string
	clusterName      string
}

type config struct {
	nodeEnvVar  string
	filter      attribute.Filter
	keySelector func(attribute.Key) bool
	awsConfig   *aws.Config
	imdsClient  imdsClient
	ec2Client   ec2Client
	clusterARN  bool
	eksClient   eksClient
}

// Option configures the detector returned by [NewResourceDetectorWithOptions].
type Option interface {
	apply(*config)
}

type optionFunc func(*config)

func (f optionFunc) apply(c *config) {
	f(c)
}

// WithAttributeFilter sets a filter that controls which detected attributes
// are included in the returned resource. Only attributes for which filter
// returns true are included. By default all attributes are included.
func WithAttributeFilter(filter attribute.Filter) Option {
	return optionFunc(func(c *config) { c.filter = filter })
}

// WithKeySelector sets a predicate that controls which attribute keys are
// detected and emitted. Excluded keys skip metadata lookups such as IMDS,
// Kubernetes Node, EC2, and ConfigMap queries. By default all keys are selected.
func WithKeySelector(selector func(attribute.Key) bool) Option {
	return optionFunc(func(c *config) { c.keySelector = selector })
}

// WithNodeEnvVar sets the environment variable name from which the Kubernetes
// node name is read. Defaults to "K8S_NODE_NAME".
func WithNodeEnvVar(name string) Option {
	return optionFunc(func(c *config) { c.nodeEnvVar = name })
}

// WithAWSConfig sets the AWS SDK configuration used to query AWS APIs.
func WithAWSConfig(cfg aws.Config) Option {
	return optionFunc(func(c *config) { c.awsConfig = &cfg })
}

func withIMDSClient(client imdsClient) Option {
	return optionFunc(func(c *config) { c.imdsClient = client })
}

func withEC2Client(client ec2Client) Option {
	return optionFunc(func(c *config) { c.ec2Client = client })
}

// resourceDetector for detecting resources running on Amazon EKS.
type resourceDetector struct {
	cfg        config
	utils      detectorUtils
	clusterARN *clusterARNDetector
}

// Compile time assertion that resourceDetector implements the resource.Detector interface.
var _ resource.Detector = (*resourceDetector)(nil)

// Compile time assertion that eksDetectorUtils implements the detectorUtils interface.
var _ detectorUtils = (*eksDetectorUtils)(nil)

// is this going to stop working with 1.20 when Docker is deprecated?
var containerIDRegex = regexp.MustCompile(`^.*/docker/(.+)$`)

// regionRegex matches the parent region prefix of an availability zone, including
// Local Zones (us-west-2-lax-1a) and Wavelength Zones (us-east-1-wl1-bos-wlz-1).
var regionRegex = regexp.MustCompile(`^[a-z]{2}(?:-[a-z]+)+-\d+`)

// NewResourceDetector returns a resource detector that will detect AWS EKS resources.
func NewResourceDetector() resource.Detector {
	return NewResourceDetectorWithOptions()
}

// NewResourceDetectorWithOptions returns a resource detector that will detect
// AWS EKS resources, configured with the provided options.
func NewResourceDetectorWithOptions(opts ...Option) resource.Detector {
	cfg := config{nodeEnvVar: defaultNodeEnvVar}
	for _, opt := range opts {
		opt.apply(&cfg)
	}

	return newResourceDetector(cfg, newK8sDetectorUtils())
}

func newResourceDetector(cfg config, utils detectorUtils) *resourceDetector {
	detector := &resourceDetector{cfg: cfg, utils: utils}
	if cfg.clusterARN {
		detector.clusterARN = &clusterARNDetector{}
	}
	return detector
}

// Detect returns a Resource describing the Amazon EKS environment being run in.
//
// With [WithClusterARN], Detect also reports aws.eks.cluster.arn. When the ARN
// cannot be established, Detect returns the other EKS attributes together with
// [resource.ErrPartialResource].
func (detector *resourceDetector) Detect(ctx context.Context) (*resource.Resource, error) {
	if !isEKS(ctx, detector.utils) {
		return resource.Empty(), nil
	}

	// Create variable to hold resource attributes
	attributes := []attribute.KeyValue{
		semconv.CloudProviderAWS,
		semconv.CloudPlatformAWSEKS,
	}

	nodeMeta := detector.detectNodeMetadata(ctx)

	if nodeMeta.accountID != "" {
		attributes = append(attributes, semconv.CloudAccountID(nodeMeta.accountID))
	}
	if nodeMeta.availabilityZone != "" {
		attributes = append(attributes, semconv.CloudAvailabilityZone(nodeMeta.availabilityZone))
	}
	if nodeMeta.region != "" {
		attributes = append(attributes, semconv.CloudRegion(nodeMeta.region))
	}
	if nodeMeta.instanceID != "" {
		attributes = append(attributes, semconv.HostID(nodeMeta.instanceID))
	}
	if nodeMeta.imageID != "" {
		attributes = append(attributes, semconv.HostImageID(nodeMeta.imageID))
	}
	if nodeMeta.instanceType != "" {
		attributes = append(attributes, semconv.HostType(nodeMeta.instanceType))
	}
	if nodeMeta.hostname != "" {
		attributes = append(attributes, semconv.HostNameKey.String(nodeMeta.hostname))
	}

	// Cluster name: prefer EC2 instance tags, fallback to CloudWatch ConfigMap.
	clusterName := nodeMeta.clusterName
	if clusterName == "" && detector.wantsClusterName() {
		clusterName = getClusterName(ctx, detector.utils)
	}
	if clusterName != "" {
		attributes = append(attributes, semconv.K8SClusterName(clusterName))
	}

	if detector.wants(semconv.ContainerIDKey) {
		// Get containerID and append to attributes
		containerID, err := detector.utils.getContainerID()
		if err != nil {
			return nil, err
		}
		if containerID != "" {
			attributes = append(attributes, semconv.ContainerID(containerID))
		}
	}

	var clusterARNErr error
	if detector.clusterARN != nil && detector.wants(semconv.AWSEKSClusterARNKey) {
		var arn string
		arn, clusterARNErr = detector.clusterARN.detect(ctx, detector, clusterName)
		if clusterARNErr == nil {
			attributes = append(attributes, semconv.AWSEKSClusterARN(arn))
		}
	}

	if detector.cfg.keySelector != nil || detector.cfg.filter != nil {
		filtered := attributes[:0]
		for _, kv := range attributes {
			if detector.wants(kv.Key) && (detector.cfg.filter == nil || detector.cfg.filter(kv)) {
				filtered = append(filtered, kv)
			}
		}
		attributes = filtered
	}

	res := resource.NewWithAttributes(semconv.SchemaURL, attributes...)
	if clusterARNErr != nil {
		return res, fmt.Errorf("%w: EKS cluster ARN: %w", resource.ErrPartialResource, clusterARNErr)
	}
	return res, nil
}

// wantsClusterName reports whether the cluster name must be detected, either
// to report k8s.cluster.name or to look up aws.eks.cluster.arn.
func (detector *resourceDetector) wantsClusterName() bool {
	return detector.wants(semconv.K8SClusterNameKey) ||
		(detector.clusterARN != nil && detector.wants(semconv.AWSEKSClusterARNKey))
}

func (detector *resourceDetector) wants(key attribute.Key) bool {
	return detector.cfg.keySelector == nil || detector.cfg.keySelector(key)
}

func (detector *resourceDetector) needsEC2(meta nodeMetadata) bool {
	return detector.wantsClusterName() ||
		(meta.accountID == "" && detector.wants(semconv.CloudAccountIDKey)) ||
		(meta.imageID == "" && detector.wants(semconv.HostImageIDKey)) ||
		(meta.instanceType == "" && detector.wants(semconv.HostTypeKey)) ||
		(meta.hostname == "" && detector.wants(semconv.HostNameKey))
}

func (detector *resourceDetector) getAWSConfig(ctx context.Context, optFns ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
	if detector.cfg.awsConfig != nil {
		return *detector.cfg.awsConfig, nil
	}
	cfg, err := loadAWSConfig(ctx, optFns...)
	if err != nil {
		return aws.Config{}, err
	}
	cfg.Retryer = func() aws.Retryer {
		return retry.NewStandard(func(options *retry.StandardOptions) {
			options.MaxAttempts = 1
		})
	}
	return cfg, nil
}

func (detector *resourceDetector) getIMDSClient(ctx context.Context) (imdsClient, error) {
	if detector.cfg.imdsClient != nil {
		return detector.cfg.imdsClient, nil
	}
	cfg, err := detector.getAWSConfig(ctx)
	if err != nil {
		return nil, err
	}
	return imds.NewFromConfig(cfg), nil
}

func (detector *resourceDetector) getEC2Client(ctx context.Context, optFns ...func(*ec2.Options)) (ec2Client, error) {
	if detector.cfg.ec2Client != nil {
		return detector.cfg.ec2Client, nil
	}
	cfg, err := detector.getAWSConfig(ctx)
	if err != nil {
		return nil, err
	}
	return ec2.NewFromConfig(cfg, optFns...), nil
}

func (detector *resourceDetector) detectNodeMetadata(ctx context.Context) nodeMetadata {
	if !detector.wants(semconv.CloudAccountIDKey) &&
		!detector.wants(semconv.CloudAvailabilityZoneKey) &&
		!detector.wants(semconv.CloudRegionKey) &&
		!detector.wants(semconv.HostIDKey) &&
		!detector.wants(semconv.HostImageIDKey) &&
		!detector.wants(semconv.HostTypeKey) &&
		!detector.wants(semconv.HostNameKey) &&
		!detector.wantsClusterName() {
		return nodeMetadata{}
	}

	var meta nodeMetadata

	// 1. Try IMDS first with a bounded timeout.
	imdsCtx, cancel := context.WithTimeout(ctx, imdsTimeout)
	defer cancel()

	if imdsCl, err := detector.getIMDSClient(imdsCtx); err == nil {
		if docOut, err := imdsCl.GetInstanceIdentityDocument(imdsCtx, nil); err == nil && docOut != nil {
			meta.instanceID = docOut.InstanceID
			meta.availabilityZone = docOut.AvailabilityZone
			meta.region = docOut.Region
			meta.accountID = docOut.AccountID
			meta.imageID = docOut.ImageID
			meta.instanceType = docOut.InstanceType
			if detector.wants(semconv.HostNameKey) {
				meta.hostname = getHostnameFromIMDS(imdsCtx, imdsCl)
			}
		}
	}

	// 2. If instanceID is empty, fallback to K8s Node API (EKS Auto Mode / IMDS disabled).
	if meta.instanceID == "" {
		if nodeMeta, err := detector.getK8sNodeMetadata(ctx); err == nil {
			meta.instanceID = nodeMeta.instanceID
			meta.availabilityZone = nodeMeta.availabilityZone
			meta.region = nodeMeta.region
		}
	}

	// 3. If instanceID and region are available, query EC2 DescribeInstances for tags and missing fields.
	if meta.instanceID != "" && meta.region != "" && detector.needsEC2(meta) {
		ec2Ctx, cancel := context.WithTimeout(ctx, ec2Timeout)
		defer cancel()

		if ec2Cl, err := detector.getEC2Client(ec2Ctx, func(o *ec2.Options) { o.Region = meta.region }); err == nil {
			descOut, err := ec2Cl.DescribeInstances(ec2Ctx, &ec2.DescribeInstancesInput{
				InstanceIds: []string{meta.instanceID},
			})
			if err == nil && descOut != nil {
				meta.clusterName = getClusterNameTagFromReservations(descOut.Reservations)
				if len(descOut.Reservations) > 0 && len(descOut.Reservations[0].Instances) > 0 {
					inst := descOut.Reservations[0].Instances[0]
					if meta.accountID == "" {
						meta.accountID = aws.ToString(descOut.Reservations[0].OwnerId)
					}
					if meta.imageID == "" {
						meta.imageID = aws.ToString(inst.ImageId)
					}
					if meta.instanceType == "" {
						meta.instanceType = string(inst.InstanceType)
					}
					if meta.hostname == "" {
						meta.hostname = aws.ToString(inst.PrivateDnsName)
					}
				}
			}
		}
	}

	return meta
}

func (detector *resourceDetector) getK8sNodeMetadata(ctx context.Context) (nodeMetadata, error) {
	nodeName := os.Getenv(detector.cfg.nodeEnvVar)
	if nodeName == "" {
		return nodeMetadata{}, errors.New("node name is empty")
	}

	providerID, err := detector.utils.getNodeProviderID(ctx, nodeName)
	if err != nil {
		return nodeMetadata{}, fmt.Errorf("failed to retrieve k8s node: %w", err)
	}

	region, availabilityZone, instanceID := parseRegionAndInstanceID(providerID)
	if region == "" || instanceID == "" {
		return nodeMetadata{}, fmt.Errorf("failed to parse region or instanceID from providerID: %s", providerID)
	}

	return nodeMetadata{
		region:           region,
		availabilityZone: availabilityZone,
		instanceID:       instanceID,
	}, nil
}

func parseRegionAndInstanceID(input string) (string, string, string) {
	// Format: "aws:///us-west-2a/i-049ca2df511bec762"
	parts := strings.Split(input, "/")
	if len(parts) < 5 || parts[0] != "aws:" || parts[3] == "" || parts[4] == "" {
		return "", "", ""
	}

	availabilityZone := parts[3]
	region := regionRegex.FindString(availabilityZone)
	if region == "" {
		return "", "", ""
	}
	instanceID := parts[4]

	return region, availabilityZone, instanceID
}

// getClusterNameTagFromReservations returns the first non-empty cluster name
// by tag priority, independent of tag order: aws:eks:cluster-name, then
// eks:cluster-name, then the kubernetes.io/cluster/<name> suffix.
func getClusterNameTagFromReservations(reservations []types.Reservation) string {
	var eksName, legacyName string
	for _, reservation := range reservations {
		for i := range reservation.Instances {
			for _, tag := range reservation.Instances[i].Tags {
				key, value := aws.ToString(tag.Key), aws.ToString(tag.Value)
				switch key {
				case clusterNameAwsEksTag:
					if value != "" {
						return value
					}
				case clusterNameEksTag:
					if eksName == "" {
						eksName = value
					}
				default:
					if name, ok := strings.CutPrefix(key, kubernetesClusterNameTag); ok && legacyName == "" {
						legacyName = name
					}
				}
			}
		}
	}
	if eksName != "" {
		return eksName
	}
	return legacyName
}

func getHostnameFromIMDS(ctx context.Context, client imdsClient) string {
	out, err := client.GetMetadata(ctx, &imds.GetMetadataInput{Path: "hostname"})
	if err != nil || out == nil || out.Content == nil {
		return ""
	}
	defer out.Content.Close()
	data, err := io.ReadAll(out.Content)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// isEKS checks if the current environment is running in EKS.
func isEKS(ctx context.Context, utils detectorUtils) bool {
	if !isK8s(utils) {
		return false
	}

	// Check for EKS-specific IRSA token file path
	if tokenFile := os.Getenv(awsWebIdentityTokenFileEnvVar); strings.Contains(tokenFile, eksIRSATokenPathIdentifier) {
		return true
	}

	// Check for EKS Pod Identity token file path
	if authFile := os.Getenv(awsContainerAuthTokenFileEnvVar); strings.Contains(authFile, eksPodIdentityPathIdentifier) {
		return true
	}

	// Check cluster server version for -eks- identifier
	if version, err := utils.getServerVersion(ctx); err == nil && strings.Contains(version, eksClusterStringIdentifier) {
		return true
	}

	// EKS 1.35+ no longer includes -eks- in the server version.
	if issuer, err := utils.getOIDCIssuer(ctx); err == nil && strings.Contains(issuer, eksOIDCIssuerIdentifier) {
		return true
	}

	// Fallback: check for aws-auth ConfigMap in kube-system
	awsAuth, err := utils.getConfigMap(ctx, authConfigmapNS, authConfigmapName)
	return err == nil && awsAuth != nil
}

func newK8sDetectorUtils() *eksDetectorUtils {
	return &eksDetectorUtils{inClusterConfig: rest.InClusterConfig}
}

func (eksUtils *eksDetectorUtils) k8sClient() (string, *http.Client, error) {
	eksUtils.initOnce.Do(func() {
		if eksUtils.client != nil {
			return
		}

		confs, err := eksUtils.inClusterConfig()
		if err != nil {
			eksUtils.initErr = fmt.Errorf("%w: failed to create config: %w", errK8sClientUnavailable, err)
			return
		}

		client, err := rest.HTTPClientFor(confs)
		if err != nil {
			eksUtils.initErr = fmt.Errorf("%w: failed to create HTTP client: %w", errK8sClientUnavailable, err)
			return
		}

		eksUtils.host, eksUtils.client = confs.Host, client
	})
	return eksUtils.host, eksUtils.client, eksUtils.initErr
}

// isK8s checks if the current environment is running in a Kubernetes environment.
func isK8s(utils detectorUtils) bool {
	if os.Getenv(kubernetesServiceHostEnvVar) != "" {
		return true
	}
	return utils.fileExists(k8sTokenPath) && utils.fileExists(k8sCertPath)
}

// fileExists checks if a file with a given filename exists.
func (*eksDetectorUtils) fileExists(filename string) bool {
	info, err := os.Stat(filename)
	return err == nil && !info.IsDir()
}

// getConfigMap retrieves the configuration map from the k8s API.
func (eksUtils *eksDetectorUtils) getConfigMap(ctx context.Context, namespace, name string) (map[string]string, error) {
	host, client, err := eksUtils.k8sClient()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, configMapTimeout)
	defer cancel()

	u, err := url.JoinPath(host, "api", "v1", "namespaces", url.PathEscape(namespace), "configmaps", url.PathEscape(name))
	if err != nil {
		return nil, fmt.Errorf("failed to build ConfigMap URL for %s/%s: %w", namespace, name, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("failed to create ConfigMap request for %s/%s: %w", namespace, name, err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve ConfigMap %s/%s: %w", namespace, name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("failed to retrieve ConfigMap %s/%s: unexpected status %s", namespace, name, resp.Status)
	}

	var cm configMap
	if err := json.NewDecoder(resp.Body).Decode(&cm); err != nil {
		return nil, fmt.Errorf("failed to decode ConfigMap %s/%s: %w", namespace, name, err)
	}

	return cm.Data, nil
}

// getServerVersion retrieves the Kubernetes cluster server version.
func (eksUtils *eksDetectorUtils) getServerVersion(ctx context.Context) (string, error) {
	var v serverVersion
	if err := eksUtils.getK8sAPI(ctx, &v, "/version"); err != nil {
		return "", fmt.Errorf("failed to retrieve server version: %w", err)
	}
	return v.GitVersion, nil
}

// getOIDCIssuer retrieves the Kubernetes service account issuer.
func (eksUtils *eksDetectorUtils) getOIDCIssuer(ctx context.Context) (string, error) {
	var c oidcConfiguration
	if err := eksUtils.getK8sAPI(ctx, &c, oidcDiscoveryPath); err != nil {
		return "", fmt.Errorf("failed to retrieve OIDC issuer: %w", err)
	}
	return c.Issuer, nil
}

// getNodeProviderID retrieves the provider ID of the named Kubernetes node.
func (eksUtils *eksDetectorUtils) getNodeProviderID(ctx context.Context, nodeName string) (string, error) {
	// url.PathEscape leaves dot segments intact, so reject names that would
	// resolve to a different API path.
	if nodeName == "" || nodeName == "." || nodeName == ".." {
		return "", fmt.Errorf("invalid node name %q", nodeName)
	}
	var n node
	if err := eksUtils.getK8sAPI(ctx, &n, "/api/v1/nodes/"+url.PathEscape(nodeName)); err != nil {
		return "", fmt.Errorf("failed to retrieve node %s: %w", nodeName, err)
	}
	return n.Spec.ProviderID, nil
}

// getK8sAPI performs a GET request against the Kubernetes API and decodes the JSON response into out.
// path must be an absolute, already-escaped request path.
func (eksUtils *eksDetectorUtils) getK8sAPI(ctx context.Context, out any, path string) error {
	host, client, err := eksUtils.k8sClient()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, k8sAPITimeout)
	defer cancel()

	u := strings.TrimSuffix(host, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("unexpected status %s", resp.Status)
	}

	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("failed to decode response: %w", err)
	}
	return nil
}

// getClusterName retrieves the clusterName resource attribute. Errors are
// ignored: default RBAC returns 403 for this ConfigMap even when it is absent.
func getClusterName(ctx context.Context, utils detectorUtils) string {
	resp, err := utils.getConfigMap(ctx, cwConfigmapNS, cwConfigmapName)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(resp["cluster.name"])
}

// getContainerID returns the containerID if currently running within a container.
func (*eksDetectorUtils) getContainerID() (string, error) {
	if runtime.GOOS != "linux" {
		return "", nil
	}

	fileData, err := os.ReadFile(defaultCgroupPath)
	if err != nil {
		return "", nil
	}

	// Retrieve containerID from file
	splitData := strings.SplitSeq(strings.TrimSpace(string(fileData)), "\n")
	for str := range splitData {
		if containerIDRegex.MatchString(str) {
			return str[len(str)-containerIDLength:], nil
		}
	}
	return "", nil
}
