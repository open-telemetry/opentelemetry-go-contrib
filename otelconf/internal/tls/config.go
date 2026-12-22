// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package tls provides functionality to translate configuration options into tls.Config.
package tls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"

	"go.opentelemetry.io/otel"
)

// CreateConfig creates a tls.Config from certificate files.
//
// The client certificate and key are loaded again when one of their files
// changes, at the next handshake in which the server asks for a client
// certificate. If they can't be loaded, the previous pair is used and the
// error is reported to the global error handler; the load is tried again when
// a file changes again. The CA certificate is only read here.
func CreateConfig(caCertFile, clientCertFile, clientKeyFile *string) (*tls.Config, error) {
	tlsConfig := &tls.Config{}
	if caCertFile != nil {
		caText, err := os.ReadFile(*caCertFile)
		if err != nil {
			return nil, err
		}
		certPool := x509.NewCertPool()
		if !certPool.AppendCertsFromPEM(caText) {
			return nil, errors.New("could not create certificate authority chain from certificate")
		}
		tlsConfig.RootCAs = certPool
	}
	if clientCertFile != nil || clientKeyFile != nil {
		if clientCertFile == nil {
			return nil, errors.New("client key was provided but no client certificate was provided")
		}
		if clientKeyFile == nil {
			return nil, errors.New("client certificate was provided but no client key was provided")
		}
		kp := &keyPair{certFile: *clientCertFile, keyFile: *clientKeyFile}
		if err := kp.load(); err != nil {
			return nil, fmt.Errorf("could not use client certificate: %w", err)
		}
		tlsConfig.GetClientCertificate = kp.clientCertificate
	}
	return tlsConfig, nil
}

type keyPair struct {
	certFile, keyFile string

	mu                sync.Mutex
	cert              *tls.Certificate
	certStat, keyStat fileStat
}

func (kp *keyPair) clientCertificate(cri *tls.CertificateRequestInfo) (*tls.Certificate, error) {
	cert, err := kp.current()
	if err != nil {
		// Not under kp.mu, since the handler can export the error with this
		// configuration.
		otel.Handle(fmt.Errorf("could not reload client certificate, keeping the previous one: %w", kp.withoutPath(err)))
	}
	// Match the selection that crypto/tls applies to Certificates, which
	// sends no certificate when the server can't accept it.
	if cri.SupportsCertificate(cert) != nil {
		return new(tls.Certificate), nil
	}
	return cert, nil
}

// withoutPath returns err without the path of the file that couldn't be read,
// which is a configuration value and can be sensitive, but naming which of the
// two files it is.
func (kp *keyPair) withoutPath(err error) error {
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		return err
	}
	file := "client key file"
	if pathErr.Path == kp.certFile {
		file = "client certificate file"
	}
	return fmt.Errorf("%s %s: %w", pathErr.Op, file, pathErr.Err)
}

// current returns the pair, loaded again first if one of its files has
// changed. If that load fails, it returns the pair loaded before with the
// error.
func (kp *keyPair) current() (*tls.Certificate, error) {
	kp.mu.Lock()
	defer kp.mu.Unlock()
	var err error
	if statFile(kp.certFile) != kp.certStat || statFile(kp.keyFile) != kp.keyStat {
		err = kp.load()
	}
	return kp.cert, err
}

// load loads the pair and records the state of its files, also when it fails,
// so that a failed load is only tried again, and reported again, once a file
// has changed again.
func (kp *keyPair) load() error {
	kp.certStat, kp.keyStat = statFile(kp.certFile), statFile(kp.keyFile)
	cert, err := tls.LoadX509KeyPair(kp.certFile, kp.keyFile)
	if err != nil {
		return err
	}
	kp.cert = &cert
	return nil
}

// fileStat changes when its file changes. A file that was read half written,
// and then completed within the resolution of its modification time, only
// changes its size, and a file made readable after a failed load only changes
// its mode.
type fileStat struct {
	modTime int64
	size    int64
	mode    os.FileMode
}

func statFile(name string) fileStat {
	info, err := os.Stat(name)
	if err != nil {
		return fileStat{}
	}
	return fileStat{modTime: info.ModTime().UnixNano(), size: info.Size(), mode: info.Mode()}
}
