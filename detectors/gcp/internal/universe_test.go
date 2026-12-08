// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package internal

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func generateTestPrivateKeyPEM(t *testing.T) string {
	t.Helper()
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	pkcs8Bytes, err := x509.MarshalPKCS8PrivateKey(privKey)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8Bytes}))
}

func fakeServiceAccountPayload(t *testing.T, universeDomain string) map[string]any {
	t.Helper()
	payload := map[string]any{
		"type":           "service_account",
		"project_id":     "example-org:my-project",
		"private_key_id": "test-key-id",
		"private_key":    generateTestPrivateKeyPEM(t),
		"client_email":   "test-sa@example-project.iam.gserviceaccount.com",
		"client_id":      "123456789012345678901",
		"token_uri":      "https://oauth2.example.invalid/token",
	}
	if universeDomain != "" {
		payload["universe_domain"] = universeDomain
	}
	return payload
}

func writeJSONFile(t *testing.T, name string, payload any) string {
	t.Helper()
	b, err := json.Marshal(payload)
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(p, b, 0o600))
	return p
}

func writeFakeServiceAccountJSON(t *testing.T, universeDomain string) string {
	t.Helper()
	return writeJSONFile(t, "sa_creds.json", fakeServiceAccountPayload(t, universeDomain))
}

func TestGCEInstanceLabelsUniverseDomainFromMetadata(t *testing.T) {
	var requestURL string
	d := NewTestDetector(newFakeMetadataTransport(t,
		"universe/universe-domain", "example.com\n",
		"project/project-id", "example-org:my-project",
		"instance/zone", "projects/1234567890/zones/u-us-east1-b",
	), &FakeOSProvider{})
	d.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requestURL = req.URL.String()
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"labels":{"env":"sovereign"}}`)),
			}, nil
		}),
	}

	labels, err := d.GCEInstanceLabels(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, map[string]string{"env": "sovereign"}, labels)
	assert.Equal(t, "https://compute.example.com/compute/v1/projects/example-org:my-project/zones/u-us-east1-b/instances/my-instance", requestURL)
}

func TestGCEInstanceLabelsUniverseDomainFromEnvOverridesMetadata(t *testing.T) {
	var requestURL string
	d := NewTestDetector(newFakeMetadataTransport(t,
		"universe/universe-domain", "metadata.example",
	), &FakeOSProvider{
		Vars: map[string]string{
			universeDomainEnv: "env-universe.example",
		},
	})
	d.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requestURL = req.URL.String()
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"labels":{"env":"prod"}}`)),
			}, nil
		}),
	}

	labels, err := d.GCEInstanceLabels(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, map[string]string{"env": "prod"}, labels)
	assert.Equal(t, "https://compute.env-universe.example/compute/v1/projects/my-project/zones/us-central1-a/instances/my-instance", requestURL)
}

func TestGCEInstanceLabelsInvalidUniverseDomainFailsClosed(t *testing.T) {
	tests := []struct {
		name       string
		metadataUD string
		envUD      string
	}{
		{name: "metadata scheme", metadataUD: "https://evil.example"},
		{name: "metadata path", metadataUD: "evil.example/foo"},
		{name: "metadata double dot", metadataUD: "bad..example"},
		{name: "metadata backslash", metadataUD: `evil.example\foo`},
		{name: "metadata percent encoding", metadataUD: "evil.example%2f"},
		{name: "metadata control char", metadataUD: "a\x0bb.example"},
		{name: "metadata leading hyphen label", metadataUD: "-evil.example"},
		{name: "metadata single label", metadataUD: "localhost"},
		{name: "metadata IPv4 address", metadataUD: "127.0.0.1"},
		{name: "metadata numeric TLD", metadataUD: "example.123"},
		{name: "env scheme", envUD: "https://evil.example"},
		{name: "env whitespace", envUD: "   "},
		{name: "env trailing hyphen label", envUD: "evil-.example"},
		{name: "env IPv4 address", envUD: "169.254.169.254"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			httpCalled := false
			var kv []string
			if tc.metadataUD != "" {
				kv = append(kv, "universe/universe-domain", tc.metadataUD)
			}
			vars := map[string]string{}
			if tc.envUD != "" {
				vars[universeDomainEnv] = tc.envUD
			}
			d := NewTestDetector(newFakeMetadataTransport(t, kv...), &FakeOSProvider{Vars: vars})
			d.httpClient = &http.Client{
				Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					httpCalled = true
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{}`)),
					}, nil
				}),
			}

			labels, err := d.GCEInstanceLabels(t.Context())
			assert.Error(t, err)
			assert.Nil(t, labels)
			assert.False(t, httpCalled, "must fail closed without dialing compute API")
		})
	}
}

func TestGCEInstanceLabelsUniverseDomainMetadataErrFailsClosed(t *testing.T) {
	httpCalled := false
	baseTransport := newFakeMetadataTransport(t)
	d := &Detector{
		metadata: newMetadataClientWithTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, universeDomainMetadataAttr) {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Status:     "500 Internal Server Error",
					Body:       io.NopCloser(strings.NewReader("internal error")),
				}, nil
			}
			return baseTransport.RoundTrip(req)
		})),
		os: &FakeOSProvider{},
		httpClient: &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				httpCalled = true
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{}`)),
				}, nil
			}),
		},
	}

	labels, err := d.GCEInstanceLabels(t.Context())
	assert.Error(t, err)
	assert.Nil(t, labels)
	assert.False(t, httpCalled, "must fail closed on non-404 universe metadata error")
}

func TestGKEHostTypeUniverseDomainFromMetadata(t *testing.T) {
	var requestURL string
	d := NewTestDetector(newGKEFakeMetadataTransport(t,
		"universe/universe-domain", "example.com",
		"instance/zone", "projects/1234567890/zones/u-us-east1-b",
	), &FakeOSProvider{})
	d.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requestURL = req.URL.String()
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"machineType":"https://compute.example.com/compute/v1/projects/my-project/zones/u-us-east1-b/machineTypes/e2-standard-4"}`)),
			}, nil
		}),
	}

	hostType, err := d.GKEHostType(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, "e2-standard-4", hostType)
	assert.Equal(t, "https://compute.example.com/compute/v1/projects/my-project/zones/u-us-east1-b/instances/my-instance", requestURL)
}

func TestGCEInstanceLabelsNonGDUServiceAccountUsesSelfSignedJWT(t *testing.T) {
	credPath := writeFakeServiceAccountJSON(t, "example.com")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

	var gotURL, gotAuth string
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			gotURL = req.URL.String()
			gotAuth = req.Header.Get("Authorization")
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"labels":{"env":"sovereign"}}`)),
			}, nil
		}),
	})

	d := NewTestDetector(newFakeMetadataTransport(t,
		"universe/universe-domain", "example.com",
		"project/project-id", "example-org:my-project",
		"instance/zone", "projects/1234567890/zones/u-us-east1-b",
	), &FakeOSProvider{})

	labels, err := d.GCEInstanceLabels(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"env": "sovereign"}, labels)
	assert.Equal(t, "https://compute.example.com/compute/v1/projects/example-org:my-project/zones/u-us-east1-b/instances/my-instance", gotURL)
	require.True(t, strings.HasPrefix(gotAuth, "Bearer "), "expected Bearer JWT, got %q", gotAuth)
	assert.Equal(t, 2, strings.Count(strings.TrimPrefix(gotAuth, "Bearer "), "."), "non-default universe SA must send offline self-signed JWT")
}

func TestGCEInstanceLabelsCredentialsUniverseMismatchFailsClosed(t *testing.T) {
	tests := []struct {
		name       string
		credUD     string
		metadataUD string
		envUD      string
	}{
		{
			name:       "default GDU creds on non-default metadata",
			credUD:     "",
			metadataUD: "example.com",
		},
		{
			name:       "non-default creds on default metadata (404)",
			credUD:     "example.com",
			metadataUD: "",
		},
		{
			name:       "non-default creds mismatched with env",
			credUD:     "example.com",
			metadataUD: "example.com",
			envUD:      "other.example",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			credPath := writeFakeServiceAccountJSON(t, tc.credUD)
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

			httpCalled := false
			ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{
				Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					httpCalled = true
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{}`)),
					}, nil
				}),
			})

			var kv []string
			if tc.metadataUD != "" {
				kv = append(kv, "universe/universe-domain", tc.metadataUD)
			}
			vars := map[string]string{}
			if tc.envUD != "" {
				vars[universeDomainEnv] = tc.envUD
			}
			d := NewTestDetector(newFakeMetadataTransport(t, kv...), &FakeOSProvider{Vars: vars})

			labels, err := d.GCEInstanceLabels(ctx)
			assert.ErrorContains(t, err, "does not match detected universe domain")
			assert.Nil(t, labels)
			assert.False(t, httpCalled)
		})
	}
}

func TestGCEInstanceLabelsMetadataCredentialsUniverseValidation(t *testing.T) {
	tests := []struct {
		name              string
		envUD             string
		udStatus          int
		udBody            string
		wantURL           string
		wantErrContains   string
		wantMaxUDRequests int32
	}{
		{
			name:     "matching env and metadata universe domain",
			envUD:    "example.com",
			udStatus: http.StatusOK,
			udBody:   "example.com\n",
			wantURL:  "https://compute.example.com/compute/v1/projects/my-project/zones/u-us-east1-b/instances/my-instance",
		},
		{
			name:     "matching env and metadata universe domain case-insensitively",
			envUD:    "EXAMPLE.COM",
			udStatus: http.StatusOK,
			udBody:   "example.com\n",
			wantURL:  "https://compute.example.com/compute/v1/projects/my-project/zones/u-us-east1-b/instances/my-instance",
		},
		{
			name:     "uppercase googleapis.com env with 404 metadata succeeds",
			envUD:    "GOOGLEAPIS.COM",
			udStatus: http.StatusNotFound,
			wantURL:  "https://compute.googleapis.com/compute/v1/projects/my-project/zones/u-us-east1-b/instances/my-instance",
		},
		{
			name:            "mismatched env and metadata universe domain fails closed",
			envUD:           "wrong.example",
			udStatus:        http.StatusOK,
			udBody:          "example.com",
			wantErrContains: "does not match detected universe domain",
		},
		{
			name:            "googleapis.com env with non-default metadata fails closed",
			envUD:           "googleapis.com",
			udStatus:        http.StatusOK,
			udBody:          "example.com",
			wantErrContains: "does not match detected universe domain",
		},
		{
			name:            "non-default env with 404 metadata defaults metadata to googleapis.com and fails closed",
			envUD:           "example.com",
			udStatus:        http.StatusNotFound,
			wantErrContains: "does not match detected universe domain",
		},
		{
			name:     "googleapis.com env with 404 metadata succeeds",
			envUD:    "googleapis.com",
			udStatus: http.StatusNotFound,
			wantURL:  "https://compute.googleapis.com/compute/v1/projects/my-project/zones/u-us-east1-b/instances/my-instance",
		},
		{
			name:            "metadata 500 error with env set fails closed",
			envUD:           "example.com",
			udStatus:        http.StatusInternalServerError,
			udBody:          "internal error",
			wantErrContains: "500",
		},
		{
			name:            "invalid metadata universe domain with env set fails closed",
			envUD:           "example.com",
			udStatus:        http.StatusOK,
			udBody:          "https://evil.example",
			wantErrContains: "invalid universe domain",
		},
		{
			name:              "unset env uses metadata universe domain once",
			envUD:             "",
			udStatus:          http.StatusOK,
			udBody:            "example.com\n",
			wantURL:           "https://compute.example.com/compute/v1/projects/my-project/zones/u-us-east1-b/instances/my-instance",
			wantMaxUDRequests: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var udRequests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Metadata-Flavor", "Google")
				switch r.URL.Path {
				case "/computeMetadata/v1/project/project-id":
					_, _ = w.Write([]byte("my-project"))
				case "/computeMetadata/v1/instance/zone":
					_, _ = w.Write([]byte("projects/1234567890/zones/u-us-east1-b"))
				case "/computeMetadata/v1/instance/name":
					_, _ = w.Write([]byte("my-instance"))
				case "/computeMetadata/v1/universe/universe-domain":
					udRequests.Add(1)
					w.WriteHeader(tc.udStatus)
					_, _ = w.Write([]byte(tc.udBody))
				case "/computeMetadata/v1/instance/service-accounts/default/token":
					_, _ = w.Write([]byte(`{"access_token":"meta-tok","expires_in":3600,"token_type":"Bearer"}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			t.Setenv("GCE_METADATA_HOST", srv.Listener.Addr().String())
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
			t.Setenv(universeDomainEnv, tc.envUD)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("APPDATA", home)

			var gotURL, gotAuth string
			httpCalled := false
			ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					httpCalled = true
					gotURL = req.URL.String()
					gotAuth = req.Header.Get("Authorization")
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"labels":{"env":"sovereign"}}`)),
					}, nil
				}),
			})

			d := NewDetector()
			labels, err := d.GCEInstanceLabels(ctx)
			if tc.wantErrContains != "" {
				assert.ErrorContains(t, err, tc.wantErrContains)
				assert.Nil(t, labels)
				assert.False(t, httpCalled, "must fail closed without dialing compute API")
				return
			}

			require.NoError(t, err)
			assert.Equal(t, map[string]string{"env": "sovereign"}, labels)
			assert.Equal(t, tc.wantURL, gotURL)
			assert.Equal(t, "Bearer meta-tok", gotAuth)
			if tc.wantMaxUDRequests > 0 {
				assert.LessOrEqual(t, udRequests.Load(), tc.wantMaxUDRequests)
			}
		})
	}
}

func TestGCEInstanceLabelsNonGDUImpersonatedCredentials(t *testing.T) {
	subjectTokenFile := filepath.Join(t.TempDir(), "subject_token")
	require.NoError(t, os.WriteFile(subjectTokenFile, []byte("subject-token-value"), 0o600))

	externalAccountSource := func(tokenURL, ud string) map[string]any {
		src := map[string]any{
			"type":               "external_account",
			"audience":           "//iam.example.com/projects/123456/locations/global/workloadIdentityPools/pool/providers/prov",
			"subject_token_type": "urn:ietf:params:oauth:token-type:jwt",
			"credential_source": map[string]any{
				"file": subjectTokenFile,
			},
		}
		if tokenURL != "" {
			src["token_url"] = tokenURL
		}
		if ud != "" {
			src["universe_domain"] = ud
		}
		return src
	}

	t.Run("rejects impersonated_service_account with service_account source_credentials", func(t *testing.T) {
		credPath := writeJSONFile(t, "imp_sa.json", map[string]any{
			"type":                              "impersonated_service_account",
			"universe_domain":                   "example.com",
			"service_account_impersonation_url": "https://iamcredentials.example.com/v1/projects/-/serviceAccounts/target@example.iam.gserviceaccount.com:generateAccessToken",
			"source_credentials":                fakeServiceAccountPayload(t, "example.com"),
		})
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

		httpCalled := false
		ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				httpCalled = true
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{}`)),
				}, nil
			}),
		})

		d := NewTestDetector(newFakeMetadataTransport(t,
			"universe/universe-domain", "example.com",
		), &FakeOSProvider{})

		labels, err := d.GCEInstanceLabels(ctx)
		assert.ErrorContains(t, err, `not supported for "impersonated_service_account" credentials with "service_account" source_credentials`)
		assert.Nil(t, labels)
		assert.False(t, httpCalled, "must fail closed before dialing oauth2.googleapis.com or compute API")
	})

	t.Run("rejects nested impersonated_service_account with service_account source_credentials", func(t *testing.T) {
		credPath := writeJSONFile(t, "nested_imp_sa.json", map[string]any{
			"type":                              "impersonated_service_account",
			"universe_domain":                   "example.com",
			"service_account_impersonation_url": "https://iamcredentials.example.com/v1/projects/-/serviceAccounts/target2@example.iam.gserviceaccount.com:generateAccessToken",
			"source_credentials": map[string]any{
				"type":                              "impersonated_service_account",
				"universe_domain":                   "example.com",
				"service_account_impersonation_url": "https://iamcredentials.example.com/v1/projects/-/serviceAccounts/target1@example.iam.gserviceaccount.com:generateAccessToken",
				"source_credentials":                fakeServiceAccountPayload(t, "example.com"),
			},
		})
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

		httpCalled := false
		ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				httpCalled = true
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}),
		})

		d := NewTestDetector(newFakeMetadataTransport(t,
			"universe/universe-domain", "example.com",
		), &FakeOSProvider{})

		labels, err := d.GCEInstanceLabels(ctx)
		assert.ErrorContains(t, err, `not supported for "impersonated_service_account" credentials with "service_account" source_credentials`)
		assert.Nil(t, labels)
		assert.False(t, httpCalled)
	})

	t.Run("rejects impersonated_service_account with authorized_user source_credentials", func(t *testing.T) {
		credPath := writeJSONFile(t, "imp_user.json", map[string]any{
			"type":                              "impersonated_service_account",
			"universe_domain":                   "example.com",
			"service_account_impersonation_url": "https://iamcredentials.example.com/v1/projects/-/serviceAccounts/target@example.iam.gserviceaccount.com:generateAccessToken",
			"source_credentials": map[string]any{
				"type":          "authorized_user",
				"client_id":     "cid",
				"client_secret": "csec",
				"refresh_token": "rtok",
			},
		})
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

		httpCalled := false
		ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				httpCalled = true
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}),
		})

		d := NewTestDetector(newFakeMetadataTransport(t,
			"universe/universe-domain", "example.com",
		), &FakeOSProvider{})

		labels, err := d.GCEInstanceLabels(ctx)
		assert.ErrorContains(t, err, `not supported for "impersonated_service_account" credentials with "authorized_user" source_credentials`)
		assert.Nil(t, labels)
		assert.False(t, httpCalled)
	})

	t.Run("rejects impersonated_service_account with mismatched source_credentials universe_domain", func(t *testing.T) {
		credPath := writeJSONFile(t, "imp_mismatch.json", map[string]any{
			"type":                              "impersonated_service_account",
			"universe_domain":                   "example.com",
			"service_account_impersonation_url": "https://iamcredentials.example.com/v1/projects/-/serviceAccounts/target@example.iam.gserviceaccount.com:generateAccessToken",
			"source_credentials":                externalAccountSource("https://sts.other.example/v1/token", "other.example"),
		})
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

		d := NewTestDetector(newFakeMetadataTransport(t,
			"universe/universe-domain", "example.com",
		), &FakeOSProvider{})

		labels, err := d.GCEInstanceLabels(t.Context())
		assert.ErrorContains(t, err, "source_credentials universe domain")
		assert.Nil(t, labels)
	})

	t.Run("rejects non-default external_account missing token_url", func(t *testing.T) {
		credPath := writeJSONFile(t, "ext_no_url.json", externalAccountSource("", "example.com"))
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

		httpCalled := false
		ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				httpCalled = true
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}),
		})

		d := NewTestDetector(newFakeMetadataTransport(t,
			"universe/universe-domain", "example.com",
		), &FakeOSProvider{})

		labels, err := d.GCEInstanceLabels(ctx)
		assert.ErrorContains(t, err, "requires an explicit token_url")
		assert.Nil(t, labels)
		assert.False(t, httpCalled)
	})

	t.Run("rejects impersonated_service_account with external_account source missing token_url", func(t *testing.T) {
		credPath := writeJSONFile(t, "imp_ext_no_url.json", map[string]any{
			"type":                              "impersonated_service_account",
			"universe_domain":                   "example.com",
			"service_account_impersonation_url": "https://iamcredentials.example.com/v1/projects/-/serviceAccounts/target@example.iam.gserviceaccount.com:generateAccessToken",
			"source_credentials":                externalAccountSource("", "example.com"),
		})
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

		d := NewTestDetector(newFakeMetadataTransport(t,
			"universe/universe-domain", "example.com",
		), &FakeOSProvider{})

		labels, err := d.GCEInstanceLabels(t.Context())
		assert.ErrorContains(t, err, "requires an explicit token_url")
		assert.Nil(t, labels)
	})

	t.Run("allows impersonated_service_account with external_account source and explicit token_url", func(t *testing.T) {
		credPath := writeJSONFile(t, "imp_ext_ok.json", map[string]any{
			"type":                              "impersonated_service_account",
			"universe_domain":                   "example.com",
			"service_account_impersonation_url": "https://iamcredentials.example.com/v1/projects/-/serviceAccounts/target@example.iam.gserviceaccount.com:generateAccessToken",
			"source_credentials":                externalAccountSource("https://sts.example.com/v1/token", "example.com"),
		})
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

		var hosts []string
		ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hosts = append(hosts, req.URL.Host)
				switch req.URL.Host {
				case "sts.example.com":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"sts-tok","token_type":"Bearer","expires_in":3600}`)),
					}, nil
				case "iamcredentials.example.com":
					assert.Equal(t, "Bearer sts-tok", req.Header.Get("Authorization"))
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"accessToken":"imp-tok","expireTime":"2099-01-01T00:00:00Z"}`)),
					}, nil
				case "compute.example.com":
					assert.Equal(t, "Bearer imp-tok", req.Header.Get("Authorization"))
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"labels":{"env":"impersonated"}}`)),
					}, nil
				default:
					t.Errorf("unexpected host dialed: %s", req.URL.Host)
					return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(""))}, nil
				}
			}),
		})

		d := NewTestDetector(newFakeMetadataTransport(t,
			"universe/universe-domain", "example.com",
		), &FakeOSProvider{})

		labels, err := d.GCEInstanceLabels(ctx)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"env": "impersonated"}, labels)
		assert.Equal(t, []string{"sts.example.com", "iamcredentials.example.com", "compute.example.com"}, hosts)
	})

	t.Run("allows impersonated_service_account with external_account source matching case-insensitively", func(t *testing.T) {
		credPath := writeJSONFile(t, "imp_ext_case.json", map[string]any{
			"type":                              "impersonated_service_account",
			"universe_domain":                   "EXAMPLE.COM",
			"service_account_impersonation_url": "https://iamcredentials.example.com/v1/projects/-/serviceAccounts/target@example.iam.gserviceaccount.com:generateAccessToken",
			"source_credentials":                externalAccountSource("https://sts.example.com/v1/token", "example.com"),
		})
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

		var hosts []string
		ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hosts = append(hosts, req.URL.Host)
				switch req.URL.Host {
				case "sts.example.com":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"sts-tok","token_type":"Bearer","expires_in":3600}`)),
					}, nil
				case "iamcredentials.example.com":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"accessToken":"imp-tok","expireTime":"2099-01-01T00:00:00Z"}`)),
					}, nil
				case "compute.example.com":
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"labels":{"env":"impersonated-case"}}`)),
					}, nil
				default:
					t.Errorf("unexpected host dialed: %s", req.URL.Host)
					return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(""))}, nil
				}
			}),
		})

		d := NewTestDetector(newFakeMetadataTransport(t,
			"universe/universe-domain", "Example.Com",
		), &FakeOSProvider{
			Vars: map[string]string{universeDomainEnv: "EXAMPLE.COM"},
		})

		labels, err := d.GCEInstanceLabels(ctx)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"env": "impersonated-case"}, labels)
		assert.Equal(t, []string{"sts.example.com", "iamcredentials.example.com", "compute.example.com"}, hosts)
	})

	t.Run("allows non-default external_account with explicit token_url", func(t *testing.T) {
		credPath := writeJSONFile(t, "ext_ok.json", externalAccountSource("https://sts.example.com/v1/token", "example.com"))
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

		var hosts []string
		ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hosts = append(hosts, req.URL.Host)
				switch req.URL.Host {
				case "sts.example.com":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"sts-tok","token_type":"Bearer","expires_in":3600}`)),
					}, nil
				case "compute.example.com":
					assert.Equal(t, "Bearer sts-tok", req.Header.Get("Authorization"))
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"labels":{"env":"wif"}}`)),
					}, nil
				default:
					t.Errorf("unexpected host dialed: %s", req.URL.Host)
					return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(""))}, nil
				}
			}),
		})

		d := NewTestDetector(newFakeMetadataTransport(t,
			"universe/universe-domain", "example.com",
		), &FakeOSProvider{})

		labels, err := d.GCEInstanceLabels(ctx)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"env": "wif"}, labels)
		assert.Equal(t, []string{"sts.example.com", "compute.example.com"}, hosts)
	})

	t.Run("rejects authorized_user on non-default universe", func(t *testing.T) {
		credPath := writeJSONFile(t, "auth_user.json", map[string]any{
			"type":            "authorized_user",
			"universe_domain": "example.com",
			"client_id":       "cid",
			"client_secret":   "csec",
			"refresh_token":   "rtok",
		})
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

		d := NewTestDetector(newFakeMetadataTransport(t,
			"universe/universe-domain", "example.com",
		), &FakeOSProvider{})

		labels, err := d.GCEInstanceLabels(t.Context())
		assert.ErrorContains(t, err, "does not match detected universe domain")
		assert.Nil(t, labels)
	})

	t.Run("rejects gdch_service_account on non-default universe", func(t *testing.T) {
		credPath := writeJSONFile(t, "gdch_sa.json", map[string]any{
			"type":            "gdch_service_account",
			"universe_domain": "example.com",
			"project_id":      "my-project",
			"private_key_id":  "test-key-id",
			"private_key":     generateTestPrivateKeyPEM(t),
			"client_email":    "test-sa@example-project.iam.gserviceaccount.com",
		})
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

		d := NewTestDetector(newFakeMetadataTransport(t,
			"universe/universe-domain", "example.com",
		), &FakeOSProvider{})

		labels, err := d.GCEInstanceLabels(t.Context())
		assert.ErrorContains(t, err, `not supported for "gdch_service_account" credentials`)
		assert.Nil(t, labels)
	})

	t.Run("rejects excessively deep impersonation chain on non-default universe", func(t *testing.T) {
		src := externalAccountSource("https://sts.example.com/v1/token", "example.com")
		for range maxImpersonationDepth + 1 {
			src = map[string]any{
				"type":                              "impersonated_service_account",
				"universe_domain":                   "example.com",
				"service_account_impersonation_url": "https://iamcredentials.example.com/v1/projects/-/serviceAccounts/target@example.iam.gserviceaccount.com:generateAccessToken",
				"source_credentials":                src,
			}
		}
		credPath := writeJSONFile(t, "deep_imp.json", src)
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

		d := NewTestDetector(newFakeMetadataTransport(t,
			"universe/universe-domain", "example.com",
		), &FakeOSProvider{})

		labels, err := d.GCEInstanceLabels(t.Context())
		assert.ErrorContains(t, err, "exceeded maximum source_credentials depth")
		assert.Nil(t, labels)
	})
}

func TestGCEInstanceLabelsInvalidUniverseFailsBeforeADC(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/nonexistent/credentials.json")
	d := NewTestDetector(newFakeMetadataTransport(t,
		"universe/universe-domain", "https://evil.example",
	), &FakeOSProvider{})

	labels, err := d.GCEInstanceLabels(t.Context())
	assert.ErrorContains(t, err, "invalid universe domain")
	assert.Nil(t, labels)
}

func TestGCEInstanceLabelsServiceAccountCaseInsensitiveUniverseMatch(t *testing.T) {
	credPath := writeFakeServiceAccountJSON(t, "example.com")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credPath)

	var gotURL, gotAuth string
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			gotURL = req.URL.String()
			gotAuth = req.Header.Get("Authorization")
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"labels":{"env":"sovereign"}}`)),
			}, nil
		}),
	})

	d := NewTestDetector(newFakeMetadataTransport(t,
		"universe/universe-domain", "Example.Com\n",
		"project/project-id", "example-org:my-project",
		"instance/zone", "projects/1234567890/zones/u-us-east1-b",
	), &FakeOSProvider{
		Vars: map[string]string{universeDomainEnv: "EXAMPLE.COM"},
	})

	labels, err := d.GCEInstanceLabels(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"env": "sovereign"}, labels)
	assert.Equal(t, "https://compute.example.com/compute/v1/projects/example-org:my-project/zones/u-us-east1-b/instances/my-instance", gotURL)
	require.True(t, strings.HasPrefix(gotAuth, "Bearer "), "expected Bearer JWT, got %q", gotAuth)
	assert.Equal(t, 2, strings.Count(strings.TrimPrefix(gotAuth, "Bearer "), "."), "non-default universe SA must send offline self-signed JWT")
}

func TestDetectorUniverseDomainNilOSProvider(t *testing.T) {
	d := &Detector{
		metadata: newMetadataClientWithTransport(newFakeMetadataTransport(t,
			"universe/universe-domain", "example.com",
		)),
	}
	ud, err := d.resolveUniverseDomain(t.Context())
	require.NoError(t, err)
	assert.False(t, ud.fromEnv)
	assert.Equal(t, "example.com", ud.domain)
}
