// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package tls

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"net"
	"os"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"

	"go.opentelemetry.io/contrib/otelconf/internal/testtls"
)

func TestCreateConfig(t *testing.T) {
	material := testtls.Write(t)

	tests := []struct {
		name            string
		caCertFile      *string
		clientCertFile  *string
		clientKeyFile   *string
		wantErrContains string
		want            func(*tls.Config, *testing.T)
	}{
		{
			name: "no-input",
			want: func(result *tls.Config, t *testing.T) {
				require.Nil(t, result.Certificates)
				require.Nil(t, result.RootCAs)
			},
		},
		{
			name:       "only-cacert-provided",
			caCertFile: new(material.CACertPath),
			want: func(result *tls.Config, t *testing.T) {
				require.Nil(t, result.Certificates)
				require.NotNil(t, result.RootCAs)
			},
		},
		{
			name:            "nonexistent-cacert-file",
			caCertFile:      new("nowhere.crt"),
			wantErrContains: "open nowhere.crt:",
		},
		{
			name:            "nonexistent-clientcert-file",
			clientCertFile:  new("nowhere.crt"),
			clientKeyFile:   new("nowhere.crt"),
			wantErrContains: "could not use client certificate: open nowhere.crt:",
		},
		{
			name:            "clientkey-without-clientcert",
			clientKeyFile:   new("nowhere.key"),
			wantErrContains: "client key was provided but no client certificate was provided",
		},
		{
			name:            "bad-cacert-file",
			caCertFile:      new(material.BadCertPath),
			wantErrContains: "could not create certificate authority chain from certificate",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CreateConfig(tt.caCertFile, tt.clientCertFile, tt.clientKeyFile)

			if tt.wantErrContains != "" {
				require.Contains(t, err.Error(), tt.wantErrContains)
			} else {
				require.NoError(t, err)
				tt.want(got, t)
			}
		})
	}
}

func TestCreateConfigOmitsUnacceptableClientCertificate(t *testing.T) {
	material := testtls.Write(t)
	certFile, keyFile := material.ClientCertPath, material.ClientKeyPath
	// A self-signed certificate isn't signed by the CA that the server lists.
	testWriteKeyPair(t, nil, certFile, keyFile, time.Now())

	client, err := CreateConfig(&material.CACertPath, &certFile, &keyFile)
	require.NoError(t, err)
	server := testServerConfig(t, material)
	server.ClientAuth = tls.RequestClientCert

	assert.Empty(t, testHandshake(t, server, client))
}

func TestCreateConfigReloadsClientCertificate(t *testing.T) {
	material := testtls.Write(t)
	ca := testCA(t, material)
	certFile, keyFile := material.ClientCertPath, material.ClientKeyPath
	modTime := time.Now().Add(-time.Hour)
	loaded := testWriteKeyPair(t, ca, certFile, keyFile, modTime)

	client, err := CreateConfig(&material.CACertPath, &certFile, &keyFile)
	require.NoError(t, err)
	server := testServerConfig(t, material)
	require.Equal(t, loaded, testHandshake(t, server, client))

	rotated := testWriteKeyPair(t, ca, certFile, keyFile, modTime.Add(time.Second))
	assert.Equal(t, rotated, testHandshake(t, server, client))
}

func TestCreateConfigKeepsUnchangedClientCertificate(t *testing.T) {
	material := testtls.Write(t)
	certFile, keyFile := material.ClientCertPath, material.ClientKeyPath
	modTime := time.Now().Add(-time.Hour)
	loaded := testWriteKeyPair(t, testCA(t, material), certFile, keyFile, modTime)

	client, err := CreateConfig(&material.CACertPath, &certFile, &keyFile)
	require.NoError(t, err)
	server := testServerConfig(t, material)
	require.Equal(t, loaded, testHandshake(t, server, client))

	// Only a client that reads the file again can see this change, since the
	// size and the modification time stay the same.
	info, err := os.Stat(certFile)
	require.NoError(t, err)
	testWriteFile(t, certFile, bytes.Repeat([]byte("x"), int(info.Size())), modTime)
	for range 3 {
		assert.Equal(t, loaded, testHandshake(t, server, client))
	}
}

func TestCreateConfigKeepsClientCertificateOnFailedReload(t *testing.T) {
	material := testtls.Write(t)
	ca := testCA(t, material)
	certFile, keyFile := material.ClientCertPath, material.ClientKeyPath
	modTime := time.Now().Add(-time.Hour)
	loaded := testWriteKeyPair(t, ca, certFile, keyFile, modTime)

	client, err := CreateConfig(&material.CACertPath, &certFile, &keyFile)
	require.NoError(t, err)
	server := testServerConfig(t, material)
	require.Equal(t, loaded, testHandshake(t, server, client))
	errs := newTestErrorHandler(t)

	_, certPEM, keyPEM := testKeyPair(t, ca)
	testWriteFile(t, certFile, certPEM[:len(certPEM)/2], modTime.Add(time.Second))
	testWriteFile(t, keyFile, keyPEM, modTime.Add(time.Second))
	for range 3 {
		assert.Equal(t, loaded, testHandshake(t, server, client))
	}
	assert.Len(t, errs.errors(), 1)
}

func TestCreateConfigReportsReloadErrorWithoutPaths(t *testing.T) {
	tests := []struct {
		name   string
		change func(t *testing.T, ca *tls.Certificate, certFile, keyFile string)
		cause  string
	}{
		{
			name: "missing-certificate-file",
			change: func(t *testing.T, _ *tls.Certificate, certFile, _ string) {
				require.NoError(t, os.Remove(certFile))
			},
			cause: "open client certificate file: " + syscall.ENOENT.Error(),
		},
		{
			name: "missing-key-file",
			change: func(t *testing.T, _ *tls.Certificate, _, keyFile string) {
				require.NoError(t, os.Remove(keyFile))
			},
			cause: "open client key file: " + syscall.ENOENT.Error(),
		},
		{
			name: "certificate-file-without-pem",
			change: func(t *testing.T, ca *tls.Certificate, certFile, _ string) {
				_, certPEM, _ := testKeyPair(t, ca)
				block, _ := pem.Decode(certPEM)
				testWriteFile(t, certFile, block.Bytes, time.Now())
			},
			cause: "tls: failed to find any PEM data in certificate input",
		},
		{
			name: "mismatching-pair",
			change: func(t *testing.T, ca *tls.Certificate, certFile, keyFile string) {
				_, certPEM, _ := testKeyPair(t, ca)
				_, _, keyPEM := testKeyPair(t, ca)
				testWriteFile(t, certFile, certPEM, time.Now())
				testWriteFile(t, keyFile, keyPEM, time.Now())
			},
			cause: "tls: private key does not match public key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			material := testtls.Write(t)
			ca := testCA(t, material)
			certFile, keyFile := material.ClientCertPath, material.ClientKeyPath
			testWriteKeyPair(t, ca, certFile, keyFile, time.Now().Add(-time.Hour))

			client, err := CreateConfig(&material.CACertPath, &certFile, &keyFile)
			require.NoError(t, err)
			errs := newTestErrorHandler(t)

			tt.change(t, ca, certFile, keyFile)
			testHandshake(t, testServerConfig(t, material), client)

			got := errs.errors()
			require.Len(t, got, 1)
			assert.NotContains(t, got[0].Error(), certFile)
			assert.NotContains(t, got[0].Error(), keyFile)
			assert.EqualError(t, got[0], "could not reload client certificate, keeping the previous one: "+tt.cause)
		})
	}
}

func TestCreateConfigRetriesFailedReload(t *testing.T) {
	material := testtls.Write(t)
	ca := testCA(t, material)
	certFile, keyFile := material.ClientCertPath, material.ClientKeyPath
	modTime := time.Now().Add(-time.Hour)
	loaded := testWriteKeyPair(t, ca, certFile, keyFile, modTime)

	client, err := CreateConfig(&material.CACertPath, &certFile, &keyFile)
	require.NoError(t, err)
	server := testServerConfig(t, material)
	require.Equal(t, loaded, testHandshake(t, server, client))
	errs := newTestErrorHandler(t)

	rotated, certPEM, keyPEM := testKeyPair(t, ca)
	modTime = modTime.Add(time.Second)
	testWriteFile(t, certFile, certPEM[:len(certPEM)/2], modTime)
	testWriteFile(t, keyFile, keyPEM, modTime)
	require.Equal(t, loaded, testHandshake(t, server, client))

	// Completed within the resolution of the modification time, which a
	// file system may then keep.
	testWriteFile(t, certFile, certPEM, modTime)
	assert.Equal(t, rotated, testHandshake(t, server, client))
	assert.Len(t, errs.errors(), 1)
}

func TestCreateConfigRetriesReloadAfterChmod(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Chmod can't make a file unreadable on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	material := testtls.Write(t)
	ca := testCA(t, material)
	certFile, keyFile := material.ClientCertPath, material.ClientKeyPath
	modTime := time.Now().Add(-time.Hour)
	loaded := testWriteKeyPair(t, ca, certFile, keyFile, modTime)

	client, err := CreateConfig(&material.CACertPath, &certFile, &keyFile)
	require.NoError(t, err)
	server := testServerConfig(t, material)
	require.Equal(t, loaded, testHandshake(t, server, client))
	errs := newTestErrorHandler(t)

	rotated := testWriteKeyPair(t, ca, certFile, keyFile, modTime.Add(time.Second))
	require.NoError(t, os.Chmod(keyFile, 0o000))
	require.Equal(t, loaded, testHandshake(t, server, client))

	// A chmod keeps the modification time and the size.
	require.NoError(t, os.Chmod(keyFile, 0o600))
	assert.Equal(t, rotated, testHandshake(t, server, client))
	assert.Len(t, errs.errors(), 1)
}

func TestCreateConfigHandshakesFromErrorHandler(t *testing.T) {
	material := testtls.Write(t)
	ca := testCA(t, material)
	certFile, keyFile := material.ClientCertPath, material.ClientKeyPath
	modTime := time.Now().Add(-time.Hour)
	loaded := testWriteKeyPair(t, ca, certFile, keyFile, modTime)

	client, err := CreateConfig(&material.CACertPath, &certFile, &keyFile)
	require.NoError(t, err)
	server := testServerConfig(t, material)
	require.Equal(t, loaded, testHandshake(t, server, client))

	// As an error handler that exports the error with this configuration.
	var fromHandler string
	prev := otel.GetErrorHandler()
	t.Cleanup(func() { otel.SetErrorHandler(prev) })
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) {
		fromHandler = testHandshake(t, server, client)
	}))

	_, certPEM, keyPEM := testKeyPair(t, ca)
	modTime = modTime.Add(time.Second)
	testWriteFile(t, certFile, certPEM[:len(certPEM)/2], modTime)
	testWriteFile(t, keyFile, keyPEM, modTime)
	handshaken := make(chan string, 1)
	go func() { handshaken <- testHandshake(t, server, client) }()
	select {
	case got := <-handshaken:
		assert.Equal(t, loaded, got)
		assert.Equal(t, loaded, fromHandler)
	case <-time.After(10 * time.Second):
		assert.Fail(t, "handshake blocked")
	}
}

func TestCreateConfigClientCertificateReloadConcurrentSafe(t *testing.T) {
	material := testtls.Write(t)
	ca := testCA(t, material)
	certFile, keyFile := material.ClientCertPath, material.ClientKeyPath
	serials := []string{testWriteKeyPair(t, ca, certFile, keyFile, time.Now().Add(-time.Hour))}
	var certs, keys [][]byte
	for i := range 5 {
		serial, certPEM, keyPEM := testKeyPair(t, ca)
		serials = append(serials, serial)
		// A size of its own tells each pair apart, whatever the resolution of
		// modification times.
		certs = append(certs, testPadPEM(certPEM, 2048+i))
		keys = append(keys, testPadPEM(keyPEM, 2048+i))
	}

	client, err := CreateConfig(&material.CACertPath, &certFile, &keyFile)
	require.NoError(t, err)
	server := testServerConfig(t, material)
	// A handshake can read a pair that is being written, and fail to load it.
	newTestErrorHandler(t)

	var wg sync.WaitGroup
	const handshakers, handshakes = 8, 5
	handshaken := make(chan struct{}, handshakers*handshakes)
	for range handshakers {
		wg.Go(func() {
			for range handshakes {
				assert.Contains(t, serials, testHandshake(t, server, client))
				handshaken <- struct{}{}
			}
		})
	}
	// Without os.Chtimes, which fails on Windows while a handshake reads the
	// file.
	for i := range certs {
		<-handshaken
		require.NoError(t, os.WriteFile(certFile, certs[i], 0o600))
		require.NoError(t, os.WriteFile(keyFile, keys[i], 0o600))
	}
	wg.Wait()
	assert.Equal(t, serials[len(serials)-1], testHandshake(t, server, client))
}

// testCA returns the CA certificate of m with its key.
func testCA(t *testing.T, m testtls.Material) *tls.Certificate {
	t.Helper()
	ca, err := tls.LoadX509KeyPair(m.CACertPath, m.CAKeyPath)
	require.NoError(t, err)
	return &ca
}

// testServerConfig returns the configuration of a server that requires a
// client certificate signed by the CA of m.
func testServerConfig(t *testing.T, m testtls.Material) *tls.Config {
	t.Helper()
	cert, err := tls.LoadX509KeyPair(m.ServerCertPath, m.ServerKeyPath)
	require.NoError(t, err)
	caPEM, err := os.ReadFile(m.CACertPath)
	require.NoError(t, err)
	clientCAs := x509.NewCertPool()
	require.True(t, clientCAs.AppendCertsFromPEM(caPEM))
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientCAs,
	}
}

// testHandshake returns the serial number of the certificate that a server
// with the configuration server receives from a client with the configuration
// client, or "" if it receives none.
func testHandshake(t *testing.T, server, client *tls.Config) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	srv := tls.Server(serverConn, server)
	serverErr := make(chan error, 1)
	go func() { serverErr <- srv.HandshakeContext(ctx) }()

	client = client.Clone()
	client.ServerName = "localhost"
	clientErr := tls.Client(clientConn, client).HandshakeContext(ctx)
	if clientErr != nil {
		_ = clientConn.Close() // Unblocks the server.
	}
	if err := <-serverErr; !assert.NoError(t, clientErr) || !assert.NoError(t, err) {
		return ""
	}
	if certs := srv.ConnectionState().PeerCertificates; len(certs) > 0 {
		return certs[0].SerialNumber.String()
	}
	return ""
}

// testWriteKeyPair writes a new client certificate signed by ca, or
// self-signed if ca is nil, and its key, both modified at modTime, and returns
// the serial number of the certificate.
func testWriteKeyPair(t *testing.T, ca *tls.Certificate, certFile, keyFile string, modTime time.Time) string {
	t.Helper()
	serial, certPEM, keyPEM := testKeyPair(t, ca)
	testWriteFile(t, certFile, certPEM, modTime)
	testWriteFile(t, keyFile, keyPEM, modTime)
	return serial
}

// testKeyPair returns the serial number and the PEM encoding of a new client
// certificate signed by ca, or self-signed if ca is nil, and of its key.
func testKeyPair(t *testing.T, ca *tls.Certificate) (serial string, certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		Subject:     pkix.Name{CommonName: "otelconf test client"},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	parent, signer := template, crypto.Signer(key)
	if ca != nil {
		parent, signer = ca.Leaf, ca.PrivateKey.(crypto.Signer)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return cert.SerialNumber.String(),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// testWriteFile writes data to the file name and sets its modification time.
func testWriteFile(t *testing.T, name string, data []byte, modTime time.Time) {
	t.Helper()
	require.NoError(t, os.WriteFile(name, data, 0o600))
	require.NoError(t, os.Chtimes(name, time.Time{}, modTime))
}

// testPadPEM returns data, PEM encoded, with as many newlines before it as
// make it size bytes long. PEM decoding skips them.
func testPadPEM(data []byte, size int) []byte {
	return append(bytes.Repeat([]byte("\n"), size-len(data)), data...)
}

// testErrorHandler records the errors reported to the global error handler.
type testErrorHandler struct {
	mu   sync.Mutex
	errs []error
}

// newTestErrorHandler makes a new testErrorHandler the global error handler
// for the rest of the test.
func newTestErrorHandler(t *testing.T) *testErrorHandler {
	t.Helper()
	prev := otel.GetErrorHandler()
	t.Cleanup(func() { otel.SetErrorHandler(prev) })
	h := &testErrorHandler{}
	otel.SetErrorHandler(h)
	return h
}

func (h *testErrorHandler) Handle(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.errs = append(h.errs, err)
}

func (h *testErrorHandler) errors() []error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.errs)
}
