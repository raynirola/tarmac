// Tokens for the platform's image registry, which compose.yaml runs with the Docker
// registry token authentication protocol (REGISTRY_AUTH=token): every request to it
// carries a short-lived JWT, signed here (ES256) and naming each repository it may
// touch and how (its access claim). The registry checks the signature against the
// certificate bundle it mounts (registryCertPath), whose certificate each token carries
// in its x5c header.
//
// The signing key is made at first start (or by `tarmac-api registry-key`, which
// `just up` runs before starting the registry) under the data dir, readable by this
// user only; its self-signed certificate sits in a directory of its own, the only part
// the registry mounts. Who may be given which repositories is registry_scope.go. There
// is no token endpoint: only the API mints tokens, in-process.

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// What the registry is told to trust (compose.yaml's REGISTRY_AUTH_TOKEN_*): tokens
// from this issuer, for this service.
const (
	registryTokenIssuer = "tarmac"
	registryService     = "tarmac-registry"
)

// registryTokenTTL is how long a token lasts: one push or pull may take up to
// registryTimeout, and a token can't be renewed partway through one.
const registryTokenTTL = registryTimeout + time.Minute

// registryCertLife is how long the signing certificate is valid; one with less than
// registryCertRenew left is made again at start-up (and the registry must restart).
const (
	registryCertLife  = 20 * 365 * 24 * time.Hour
	registryCertRenew = 30 * 24 * time.Hour
)

// registryKeyPath is the token signing key (PKCS #8, PEM), private to this user.
func registryKeyPath(dataDir string) string {
	return filepath.Join(dataDir, "registry-key", "token.key")
}

// registryCertPath is the signing key's certificate (PEM), in the directory the
// registry mounts (compose.yaml), which holds nothing else.
func registryCertPath(dataDir string) string {
	return filepath.Join(dataDir, "registry-certs", "token.crt")
}

// registryAccess is one entry of a token's access claim: the actions (pull, push,
// delete, *) allowed on one resource (a repository, or the registry's catalog).
type registryAccess struct {
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

// repositoryAccess is access to the repository name for actions.
func repositoryAccess(name string, actions ...string) registryAccess {
	return registryAccess{Type: "repository", Name: name, Actions: actions}
}

// catalogAccess is access to the registry's list of repositories.
var catalogAccess = registryAccess{Type: "registry", Name: "catalog", Actions: []string{"*"}}

// registryClaims are a token's claims.
type registryClaims struct {
	Issuer    string           `json:"iss"`
	Subject   string           `json:"sub"`
	Audience  string           `json:"aud"`
	Expiry    int64            `json:"exp"`
	NotBefore int64            `json:"nbf"`
	IssuedAt  int64            `json:"iat"`
	ID        string           `json:"jti"`
	Access    []registryAccess `json:"access"`
}

// registryTokenSigner signs registry tokens with its key, putting its certificate
// (DER) in each one's header.
type registryTokenSigner struct {
	key  *ecdsa.PrivateKey
	cert []byte
	now  func() time.Time
}

// registryTokens is the platform's signer, set at start-up (setupRegistryAuth).
var registryTokens *registryTokenSigner

// issueRegistryToken is a token from the platform's signer for subject, with access
// only if subject may have all of it (registryAllowsAll).
func issueRegistryToken(subject string, access ...registryAccess) (string, error) {
	if registryTokens == nil {
		return "", errors.New("registry tokens aren't set up")
	}
	if err := registryAllowsAll(subject, access); err != nil {
		return "", err
	}
	return registryTokens.sign(subject, access)
}

// sign makes a token for subject with exactly access, lasting registryTokenTTL. A
// little before now is its start, so a registry whose clock runs behind takes it.
func (s *registryTokenSigner) sign(subject string, access []registryAccess) (string, error) {
	now := s.now()
	jti := make([]byte, 16)
	rand.Read(jti)
	if access == nil {
		access = []registryAccess{} // the registry reads a missing claim as none, but say so
	}
	claims := registryClaims{
		Issuer: registryTokenIssuer, Subject: subject, Audience: registryService,
		Expiry: now.Add(registryTokenTTL).Unix(), NotBefore: now.Add(-time.Minute).Unix(), IssuedAt: now.Unix(),
		ID: hex.EncodeToString(jti), Access: access,
	}
	header := map[string]any{"alg": "ES256", "typ": "JWT", "x5c": []string{base64.StdEncoding.EncodeToString(s.cert)}}
	h, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	c, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	input := b64url(h) + "." + b64url(c)
	sig, err := signES256(s.key, input)
	if err != nil {
		return "", err
	}
	return input + "." + b64url(sig), nil
}

// b64url is b's unpadded base64url encoding, as JWTs use.
func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// signES256 is the JWS ES256 signature of input: r and s, 32 bytes each.
func signES256(key *ecdsa.PrivateKey, input string) ([]byte, error) {
	sum := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return nil, err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return sig, nil
}

// registryAuthHeader is the X-Registry-Auth value that has a Docker daemon send token
// to the registry as it is, without asking a token server for one of its own.
func registryAuthHeader(token string) string {
	b, _ := json.Marshal(map[string]string{"registrytoken": token, "serveraddress": registryHere})
	return base64.URLEncoding.EncodeToString(b)
}

// loadRegistrySigner reads the signing key and certificate under dataDir, making
// either if it's missing (or the certificate no longer fits the key, or nears its
// end). renewed reports a new certificate, which the registry reads only as it starts.
// The API and `tarmac-api registry-key` may start at once: both hold the key
// directory's lock (lockRegistryKeys) throughout, so the second reads what the first
// made instead of making a key or certificate of its own over it.
func loadRegistrySigner(dataDir string) (signer *registryTokenSigner, renewed bool, err error) {
	unlock, err := lockRegistryKeys(filepath.Dir(registryKeyPath(dataDir)))
	if err != nil {
		return nil, false, fmt.Errorf("registry token key: %w", err)
	}
	defer unlock()
	key, err := loadOrCreateRegistryKey(registryKeyPath(dataDir))
	if err != nil {
		return nil, false, fmt.Errorf("registry token key: %w", err)
	}
	cert, renewed, err := loadOrCreateRegistryCert(registryCertPath(dataDir), key, time.Now())
	if err != nil {
		return nil, false, fmt.Errorf("registry token certificate: %w", err)
	}
	return &registryTokenSigner{key: key, cert: cert, now: time.Now}, renewed, nil
}

// lockRegistryKeys makes the private directory dir, if need be, and takes an exclusive
// lock on a file in it, waiting for whoever holds it; unlock lets it go.
func lockRegistryKeys(dir string) (unlock func(), err error) {
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil // closing releases the lock
}

// loadOrCreateRegistryKey reads the P-256 key at path, or makes one there, in a
// directory only this user can enter, readable by this user only.
func loadOrCreateRegistryKey(path string) (*ecdsa.PrivateKey, error) {
	if err := privateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return createRegistryKey(path)
	}
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	return parseRegistryKey(b)
}

// createRegistryKey makes a P-256 key and writes it to path, private to this user.
func createRegistryKey(path string) (*ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := writePrivateFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); err != nil {
		return nil, err
	}
	return key, nil
}

// parseRegistryKey reads a PEM PKCS #8 P-256 key.
func parseRegistryKey(b []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, errors.New("not a PEM key")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := k.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("not a P-256 key")
	}
	return key, nil
}

// loadOrCreateRegistryCert reads the certificate at path (DER), or makes a self-signed
// one for key there when it's missing, isn't key's, or has less than
// registryCertRenew left at now; renewed says it made one.
func loadOrCreateRegistryCert(path string, key *ecdsa.PrivateKey, now time.Time) (der []byte, renewed bool, err error) {
	if b, err := os.ReadFile(path); err == nil {
		if cert, ok := usableRegistryCert(b, key, now); ok {
			return cert, false, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}
	der, err = createRegistryCert(key, now)
	if err != nil {
		return nil, false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, false, err
	}
	if err := writeFileAtomic(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return nil, false, err
	}
	return der, true, nil
}

// usableRegistryCert is the DER of the PEM certificate b if it's key's and valid for
// at least registryCertRenew from now.
func usableRegistryCert(b []byte, key *ecdsa.PrivateKey, now time.Time) ([]byte, bool) {
	block, _ := pem.Decode(b)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, false
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, false
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) || now.Before(cert.NotBefore) || now.Add(registryCertRenew).After(cert.NotAfter) {
		return nil, false
	}
	return block.Bytes, true
}

// createRegistryCert is a self-signed certificate (DER) for key, valid from a little
// before now for registryCertLife: the root the registry trusts.
func createRegistryCert(key *ecdsa.PrivateKey, now time.Time) ([]byte, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "tarmac registry tokens"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(registryCertLife),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	return x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
}

// privateDir makes dir, if need be, and makes it private to this user.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

// runRegistryKeyCommand is `tarmac-api registry-key`: it makes the token signing key
// and certificate under DATA_DIR if they're missing, before the registry first starts
// (`just up`), saying so when it makes a certificate.
func runRegistryKeyCommand() error {
	dir := env("DATA_DIR", "var")
	_, renewed, err := loadRegistrySigner(dir)
	if err != nil {
		return err
	}
	path := registryCertPath(dir)
	if renewed {
		fmt.Println("registry-key: made the registry's token certificate", path, "(restart the registry if it's running)")
	}
	return nil
}
