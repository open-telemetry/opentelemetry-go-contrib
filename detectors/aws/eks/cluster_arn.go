// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package eks

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/eks"
)

const clusterARNTimeout = 10 * time.Second

var (
	errClusterNameUnavailable   = errors.New("EKS cluster name is unavailable")
	errLiveIssuerUnavailable    = errors.New("live EKS OIDC issuer is unavailable")
	errAWSConfigUnavailable     = errors.New("AWS configuration is unavailable")
	errAWSRegionUnavailable     = errors.New("AWS Region is unavailable")
	errDescribeClusterFailed    = errors.New("EKS DescribeCluster failed")
	errClusterResponseMissing   = errors.New("EKS DescribeCluster response has no cluster")
	errClusterIssuerUnavailable = errors.New("EKS DescribeCluster response has no OIDC issuer")
	errClusterARNUnavailable    = errors.New("EKS DescribeCluster response has no cluster ARN")
	errClusterMismatch          = errors.New("EKS cluster identity does not match the live cluster")
)

// issuerRegion matches the Region label of an EKS OIDC issuer host.
var issuerRegion = regexp.MustCompile(`^[a-z]{2,4}(-[a-z]+)+-\d+$`)

// issuerDNSSuffixes are the DNS suffixes of the AWS partitions that EKS OIDC
// issuer hosts (oidc.eks.<region>.<suffix>) are published under.
var issuerDNSSuffixes = []string{
	"amazonaws.com",
	"amazonaws.com.cn",
	"amazonaws.eu",
	"c2s.ic.gov",
	"sc2s.sgov.gov",
	"cloud.adc-e.uk",
	"csp.hci.ic.gov",
}

// loadAWSConfig is replaced in tests.
var loadAWSConfig = awsconfig.LoadDefaultConfig

// WithClusterARN enables detection of aws.eks.cluster.arn. The detector calls
// EKS DescribeCluster for the detected k8s.cluster.name and reports the ARN
// only when the returned OIDC issuer matches the issuer published by the live
// Kubernetes API server. If the AWS configuration has no Region, the Region of
// the live OIDC issuer is used. A configuration passed with [WithAWSConfig]
// keeps its own credential providers, so give it a Region if they need one,
// for example for IRSA. If the ARN cannot be established, Detect
// returns the other EKS attributes with resource.ErrPartialResource.
func WithClusterARN() Option {
	return optionFunc(func(c *config) { c.clusterARN = true })
}

func withEKSClient(client eksClient) Option {
	return optionFunc(func(c *config) { c.eksClient = client })
}

// eksClient captures the subset of EKS API methods needed by the detector.
type eksClient interface {
	DescribeCluster(context.Context, *eks.DescribeClusterInput, ...func(*eks.Options)) (*eks.DescribeClusterOutput, error)
}

var _ eksClient = (*eks.Client)(nil)

type clusterARNDetector struct{}

func (*clusterARNDetector) detect(ctx context.Context, detector *resourceDetector, clusterName string) (string, error) {
	if clusterName == "" {
		return "", errClusterNameUnavailable
	}

	liveIssuer, err := detector.utils.getOIDCIssuer(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errLiveIssuerUnavailable, err)
	}
	liveIssuer = normalizeIssuer(liveIssuer)
	if liveIssuer == "" {
		return "", errLiveIssuerUnavailable
	}

	awsCtx, cancel := context.WithTimeout(ctx, clusterARNTimeout)
	defer cancel()

	client, err := detector.getEKSClient(awsCtx, liveIssuer)
	if err != nil {
		if ctxErr := awsCtx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		if errors.Is(err, errAWSRegionUnavailable) {
			return "", err
		}
		return "", fmt.Errorf("%w: %w", errAWSConfigUnavailable, err)
	}
	out, err := client.DescribeCluster(awsCtx, &eks.DescribeClusterInput{Name: aws.String(clusterName)})
	if err != nil {
		return "", fmt.Errorf("%w: %w", errDescribeClusterFailed, err)
	}
	if out == nil || out.Cluster == nil {
		return "", errClusterResponseMissing
	}
	if out.Cluster.Identity == nil || out.Cluster.Identity.Oidc == nil {
		return "", errClusterIssuerUnavailable
	}

	describedIssuer := normalizeIssuer(aws.ToString(out.Cluster.Identity.Oidc.Issuer))
	if describedIssuer == "" {
		return "", errClusterIssuerUnavailable
	}
	if describedIssuer != liveIssuer {
		return "", errClusterMismatch
	}

	arn := aws.ToString(out.Cluster.Arn)
	if arn == "" {
		return "", errClusterARNUnavailable
	}
	return arn, nil
}

// getEKSClient returns an EKS client for the detector's AWS configuration. The
// Region of issuer is used only when no Region is configured. For the default
// configuration it is passed as the default Region, so credential providers
// created while loading the configuration, such as web identity and assume
// role, use it too.
func (detector *resourceDetector) getEKSClient(ctx context.Context, issuer string) (eksClient, error) {
	if detector.cfg.eksClient != nil {
		return detector.cfg.eksClient, nil
	}
	region := regionFromIssuer(issuer)
	var optFns []func(*awsconfig.LoadOptions) error
	if region != "" {
		optFns = append(optFns, awsconfig.WithDefaultRegion(region))
	}
	cfg, err := detector.getAWSConfig(ctx, optFns...)
	if err != nil {
		return nil, err
	}
	if cfg.Region == "" {
		cfg.Region = region
	}
	if cfg.Region == "" {
		return nil, errAWSRegionUnavailable
	}
	return eks.NewFromConfig(cfg), nil
}

// regionFromIssuer returns the Region of an EKS OIDC issuer URL, or an empty
// string if issuer is not one. An EKS issuer uses the https scheme, the host
// oidc.eks.<region>.<partition DNS suffix>, and the path /id/<id>.
func regionFromIssuer(issuer string) string {
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" ||
		!strings.HasPrefix(u.Path, "/id/") || len(u.Path) == len("/id/") {
		return ""
	}
	rest, ok := strings.CutPrefix(u.Hostname(), "oidc.eks.")
	if !ok {
		return ""
	}
	region, suffix, ok := strings.Cut(rest, ".")
	if !ok || !issuerRegion.MatchString(region) || !slices.Contains(issuerDNSSuffixes, suffix) {
		return ""
	}
	return region
}

func normalizeIssuer(issuer string) string {
	return strings.TrimRight(strings.TrimSpace(issuer), "/")
}
