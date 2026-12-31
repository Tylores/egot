package tlsutil

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
)

// LoadRootCAs loads a PEM-encoded CA certificate file into an *x509.CertPool
// suitable for sharing across thousands of mTLS DER clients without duplicating
// certificate stores in memory.
func LoadRootCAs(caFile string) (*x509.CertPool, error) {
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read CA cert from %s: %w", caFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("failed to parse CA certificate from %s", caFile)
	}
	return pool, nil
}

// NewServerConfig returns a TLS configuration for mTLS servers supporting
// TLS 1.2+ / TLS 1.3 and HTTP/2 ALPN ("h2", "http/1.1").
// sslDir must contain ca.crt, which is used to verify client certificates.
func NewServerConfig(sslDir string) (*tls.Config, error) {
	pool, err := LoadRootCAs(filepath.Join(sslDir, "ca.crt"))
	if err != nil {
		return nil, err
	}

	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		ClientAuth: tls.RequireAndVerifyClientCert,
		CipherSuites: []uint16{
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
		},
		ClientCAs:  pool,
		NextProtos: []string{"h2", "http/1.1"},
	}, nil
}

// NewClientConfig returns an mTLS client *tls.Config pinned to a single DER's
// leaf certificate while reusing a shared root CA pool and TLS 1.3 client
// session cache across a fleet of up to 10,000+ clients.
func NewClientConfig(cert tls.Certificate, rootCAs *x509.CertPool, sessionCache tls.ClientSessionCache) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		Certificates:       []tls.Certificate{cert},
		RootCAs:            rootCAs,
		ClientSessionCache: sessionCache,
		NextProtos:         []string{"http/1.1"},
	}
}
