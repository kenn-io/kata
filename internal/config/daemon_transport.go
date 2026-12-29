package config

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/httpurl"
)

// CatalogTransport carries the trust roots and renewable credential of a
// single catalog entry. Its zero value uses ordinary system trust.
type CatalogTransport struct {
	roots       *x509.CertPool
	certificate string
	provider    *daemonProvider
}

// HasProvider reports a configured helper without invoking it.
func (c CatalogTransport) HasProvider() bool { return c.provider != nil }

// HasCertificate reports whether the entry replaces the system trust roots.
func (c CatalogTransport) HasCertificate() bool { return c.roots != nil }

// CertificatePEM returns only the validated trust bundle for a new project grant.
func (c CatalogTransport) CertificatePEM() string { return c.certificate }

// Anonymous keeps the selected trust roots for credential-free probes.
func (c CatalogTransport) Anonymous() CatalogTransport {
	c.provider = nil
	return c
}

// CertificatePEM returns the entry's trust bundle without any credentials.
func (d CatalogDaemonConfig) CertificatePEM() string {
	if d.Certificate == nil {
		return ""
	}
	return *d.Certificate
}

// CertificateTransport builds a TLS-only policy for a catalog entry or a
// saved project grant. An invalid bundle must never fall back to system trust.
func CertificateTransport(endpoint, certificate string) (CatalogTransport, error) {
	origin, err := httpurl.CanonicalHTTPOrigin(endpoint)
	if err != nil || !strings.HasPrefix(origin, "https://") {
		return CatalogTransport{}, errors.New("certificate requires an HTTPS daemon URL")
	}
	roots, err := daemonCertificatePool(certificate)
	if err != nil {
		return CatalogTransport{}, err
	}
	return CatalogTransport{roots: roots, certificate: certificate}, nil
}

func (d *CatalogDaemonConfig) prepareTransport() error {
	if d.Certificate != nil {
		transport, err := CertificateTransport(d.URL, *d.Certificate)
		if err != nil {
			return err
		}
		d.Transport = transport
	}
	if args := d.CredentialProvider; args != nil {
		if d.Local {
			return errors.New("credential_provider requires a daemon URL")
		}
		if d.Token != "" || d.TokenFile != "" || d.TokenEnv != "" {
			return errors.New("credential_provider cannot be combined with token, token_file or token_env")
		}
		if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
			return errors.New("credential_provider requires an executable and optional arguments")
		}
		for _, arg := range args {
			if strings.ContainsRune(arg, 0) {
				return errors.New("credential_provider arguments cannot contain NUL")
			}
		}
		command, endpoint := slices.Clone(args), d.URL
		d.Transport.provider = &daemonProvider{run: func(ctx context.Context) ([]byte, error) {
			return runDaemonProvider(ctx, command, endpoint)
		}}
	}
	return nil
}

func daemonCertificatePool(data string) (*x509.CertPool, error) {
	roots := x509.NewCertPool()
	rest := bytes.TrimSpace([]byte(data))
	for {
		// pem.Decode can skip malformed blocks and leading junk. Isolate each
		// block before decoding so that a later valid one cannot hide either.
		const begin = "-----BEGIN CERTIFICATE-----"
		const end = "-----END CERTIFICATE-----"
		before, after, ok := bytes.Cut(rest, []byte(end))
		if !ok || !bytes.HasPrefix(before, []byte(begin)) || bytes.Count(before, []byte("-----BEGIN ")) != 1 {
			return nil, errors.New("certificate must contain only PEM CERTIFICATE blocks")
		}
		block, tail := pem.Decode(rest[:len(before)+len(end)])
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 || len(tail) != 0 {
			return nil, errors.New("invalid certificate PEM block")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errors.New("invalid X.509 certificate")
		}
		roots.AddCert(cert)
		rest = bytes.TrimSpace(after)
		if len(rest) == 0 {
			return roots, nil
		}
	}
}

func (c CatalogTransport) pin(client *http.Client) error {
	if c.roots == nil {
		return nil
	}
	base, ok := client.Transport.(*http.Transport)
	if !ok {
		return errors.New("cannot pin daemon certificate on a custom transport")
	}
	transport := base.Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: c.roots}
	client.Transport = transport
	return nil
}
