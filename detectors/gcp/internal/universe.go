// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"cloud.google.com/go/compute/metadata"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	universeDomainMetadataAttr = "universe/universe-domain"
	universeDomainEnv          = "GOOGLE_CLOUD_UNIVERSE_DOMAIN"
	defaultUniverseDomain      = "googleapis.com"
)

// validateUniverseDomain ensures a universe domain is a valid bare DNS domain name
// without scheme, path, port, or whitespace.
func validateUniverseDomain(domain string) error {
	if domain == "" {
		return nil
	}
	if !isValidDNSName(domain) {
		return fmt.Errorf("invalid universe domain %q", domain)
	}
	return nil
}

func isValidDNSName(domain string) bool {
	if domain == "" || len(domain) > 253 {
		return false
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 {
			return false
		}
		for i := range len(label) {
			c := label[i]
			isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
			if !isAlphaNum && (c != '-' || i == 0 || i == len(label)-1) {
				return false
			}
		}
	}
	// Reject all-numeric TLDs (RFC 3696 Section 2), including IPv4 addresses.
	tld := labels[len(labels)-1]
	for i := range len(tld) {
		c := tld[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}

type detectedUniverse struct {
	domain  string
	fromEnv bool
}

func normalizeUniverseDomain(domain string) string {
	return strings.ToLower(strings.TrimSpace(domain))
}

func (d *Detector) resolveUniverseDomain(ctx context.Context) (detectedUniverse, error) {
	if d.os != nil {
		if envUD, ok := d.os.LookupEnv(universeDomainEnv); ok && envUD != "" {
			if err := validateUniverseDomain(envUD); err != nil {
				return detectedUniverse{}, err
			}
			return detectedUniverse{domain: strings.ToLower(envUD), fromEnv: true}, nil
		}
	}
	ud, err := d.metadataUniverseDomain(ctx)
	if err != nil {
		return detectedUniverse{}, err
	}
	return detectedUniverse{domain: ud}, nil
}

func (d *Detector) metadataUniverseDomain(ctx context.Context) (string, error) {
	ud, err := d.metadata.GetWithContext(ctx, universeDomainMetadataAttr)
	if err != nil {
		if _, ok := errors.AsType[metadata.NotDefinedError](err); ok {
			return defaultUniverseDomain, nil
		}
		return "", err
	}
	ud = strings.TrimSpace(ud)
	if ud == "" {
		return defaultUniverseDomain, nil
	}
	if err := validateUniverseDomain(ud); err != nil {
		return "", err
	}
	return strings.ToLower(ud), nil
}

type credentialMetadata struct {
	Type           string `json:"type"`
	UniverseDomain string `json:"universe_domain"`
	TokenURL       string `json:"token_url"`
}

// nonDefaultUniverseTokenSource returns a replacement TokenSource when
// golang.org/x/oauth2/google would otherwise fall back to default-universe
// endpoints (such as oauth2.googleapis.com or sts.googleapis.com), or an error
// when the credential configuration cannot safely be used in a non-default
// universe. Returning (nil, nil) indicates the caller should keep the default
// TokenSource returned by google.FindDefaultCredentials.
func nonDefaultUniverseTokenSource(credJSON []byte, credUD string) (oauth2.TokenSource, error) {
	var cred credentialMetadata
	if err := json.Unmarshal(credJSON, &cred); err != nil {
		return nil, err
	}
	switch google.CredentialsType(cred.Type) {
	case google.ServiceAccount:
		// Use an offline self-signed JWT so non-default universe service accounts
		// never call oauth2.googleapis.com/token.
		return google.JWTAccessTokenSourceWithScope(credJSON, computeInstancesGetScope)
	case google.ExternalAccount:
		if strings.TrimSpace(cred.TokenURL) == "" {
			return nil, fmt.Errorf("non-default universe domain %q requires an explicit token_url for %q credentials", credUD, google.ExternalAccount)
		}
		return nil, nil
	case google.ExternalAccountAuthorizedUser:
		return nil, nil
	default:
		// Fail closed on impersonated_service_account, authorized_user,
		// gdch_service_account, etc. Top-level external_account with
		// service_account_impersonation_url is supported via ExternalAccount above.
		return nil, fmt.Errorf("non-default universe domain %q is not supported for %q credentials", credUD, cred.Type)
	}
}
