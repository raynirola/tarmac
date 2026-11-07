// HTTPS for local development: a local certificate authority, created on first start,
// issues a certificate for each routable hostname when a client first connects. Trust
// the CA (var/edge-ca/ca.crt) to get padlocks without warnings. A production edge would
// get certificates from an ACME CA such as Let's Encrypt instead.

package main

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// certIssuer issues and caches certificates signed by the local CA, safe for
// concurrent use.
type certIssuer struct {
	ca       *x509.Certificate
	caKey    crypto.Signer
	caFile   string
	routable func(host string) bool // only routable hosts get certificates: generated domains, and custom ones the API verified

	mu    sync.Mutex
	cache map[string]*tls.Certificate
}

// newCertIssuer loads the CA in dir, creating it on first start, and issues
// certificates only for hosts routable accepts.
func newCertIssuer(dir string, routable func(string) bool) (*certIssuer, error) {
	ca, key, err := loadOrCreateCA(dir)
	if err != nil {
		return nil, err
	}
	return &certIssuer{ca: ca, caKey: key, caFile: filepath.Join(dir, "ca.crt"), routable: routable, cache: map[string]*tls.Certificate{}}, nil
}

// get is a tls.Config.GetCertificate: it returns the cached certificate for the SNI
// hostname, or issues one that's valid for 30 days.
func (c *certIssuer) get(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	host := strings.ToLower(strings.TrimSuffix(hello.ServerName, "."))
	if host == "" {
		return nil, errors.New("HTTPS needs a hostname (SNI)")
	}
	if !c.routable(host) {
		return nil, fmt.Errorf("no app at %s", host)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cert, ok := c.cache[host]; ok && time.Until(cert.Leaf.NotAfter) > 24*time.Hour {
		return cert, nil
	}
	cert, err := c.issue(host)
	if err != nil {
		return nil, err
	}
	c.cache[host] = cert
	return cert, nil
}

// issue makes a new key and a certificate for host, valid for 30 days, signed
// by the CA and chained to it.
func (c *certIssuer) issue(host string) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: randomSerial(),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(30 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.ca, &key.PublicKey, c.caKey)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der, c.ca.Raw}, PrivateKey: key, Leaf: leaf}, nil
}

// loadOrCreateCA reads the CA certificate and key from dir (ca.crt, ca.key), or
// creates a new CA valid for 10 years and writes it there.
func loadOrCreateCA(dir string) (*x509.Certificate, crypto.Signer, error) {
	certFile, keyFile := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	if certPEM, err := os.ReadFile(certFile); err == nil {
		keyPEM, err := os.ReadFile(keyFile)
		if err != nil {
			return nil, nil, err
		}
		pair, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return nil, nil, err
		}
		cert, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			return nil, nil, err
		}
		return cert, pair.PrivateKey.(crypto.Signer), nil
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: "tarmac local development CA", Organization: []string{"tarmac"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	return cert, key, err
}

// randomSerial is a random 127-bit certificate serial number.
func randomSerial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n
}
