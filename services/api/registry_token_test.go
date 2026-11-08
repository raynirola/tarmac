// Tests for registry tokens (registry_token.go, registry_scope.go,
// registry_token_server.go), without Docker or a registry: tokens are verified here
// the way the registry does (x5c chain to the mounted certificate, ES256 signature,
// issuer, audience, lifetime, exact access); each subject gets only its own
// repositories; images are named per workspace; the endpoint wants the platform's
// credential and grants only what it may.

package main

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// newTestSigner is a signer with a key and certificate under a temporary data dir,
// installed as the platform's for the test; it returns the data dir too.
func newTestSigner(t *testing.T) (*registryTokenSigner, string) {
	t.Helper()
	dir := t.TempDir()
	signer, renewed, err := loadRegistrySigner(dir)
	if err != nil || !renewed {
		t.Fatalf("loadRegistrySigner = %v, renewed %v", err, renewed)
	}
	old := registryTokens
	registryTokens = signer
	t.Cleanup(func() { registryTokens = old })
	return signer, dir
}

// verifyAsRegistry checks token as the registry does with its certificate bundle
// (the PEM file at certPath) at now, and returns its claims.
func verifyAsRegistry(token, certPath string, now time.Time) (registryClaims, error) {
	var claims registryClaims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return claims, errors.New("not a JWS")
	}
	var header struct {
		Alg string   `json:"alg"`
		X5c []string `json:"x5c"`
	}
	if err := decodeSegment(parts[0], &header); err != nil {
		return claims, err
	}
	if header.Alg != "ES256" || len(header.X5c) == 0 {
		return claims, fmt.Errorf("header %+v", header)
	}
	pub, err := verifiedLeaf(header.X5c[0], certPath, now)
	if err != nil {
		return claims, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return claims, fmt.Errorf("signature: %v", err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return claims, errors.New("bad signature")
	}
	if err := decodeSegment(parts[1], &claims); err != nil {
		return claims, err
	}
	switch {
	case claims.Issuer != registryTokenIssuer:
		return claims, fmt.Errorf("issuer %q", claims.Issuer)
	case claims.Audience != registryService:
		return claims, fmt.Errorf("audience %q", claims.Audience)
	case now.Unix() > claims.Expiry || now.Unix() < claims.NotBefore:
		return claims, errors.New("expired or not yet valid")
	}
	return claims, nil
}

// verifiedLeaf is the key of the certificate x5c (base64 DER), which must chain to
// the bundle at certPath at now.
func verifiedLeaf(x5c, certPath string, now time.Time) (*ecdsa.PublicKey, error) {
	der, err := base64.StdEncoding.DecodeString(x5c)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	bundle, err := os.ReadFile(certPath)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(bundle) {
		return nil, errors.New("empty bundle")
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return nil, err
	}
	return leaf.PublicKey.(*ecdsa.PublicKey), nil
}

// decodeSegment decodes one base64url JWS segment's JSON into v.
func decodeSegment(s string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// grants reports whether claims allow action on the repository name, matched exactly
// as the registry matches them.
func grants(claims registryClaims, typ, name, action string) bool {
	for _, a := range claims.Access {
		if a.Type == typ && a.Name == name && slices.Contains(a.Actions, action) {
			return true
		}
	}
	return false
}

// TestRegistryTokenVerifies checks a token verifies as the registry would, against the
// certificate the registry mounts, with exactly the access asked for and a short life.
func TestRegistryTokenVerifies(t *testing.T) {
	signer, dir := newTestSigner(t)
	now := time.Now()
	signer.now = func() time.Time { return now }
	repo := "tarmac/ws_0a1b2c3d4e/svc_1122334455"
	token, err := issueRegistryToken(workspaceSubject("ws_0a1b2c3d4e"), repositoryAccess(repo, "pull"))
	if err != nil {
		t.Fatal(err)
	}
	claims, err := verifyAsRegistry(token, registryCertPath(dir), now)
	if err != nil {
		t.Fatalf("the registry would refuse it: %v", err)
	}
	if claims.Subject != "workspace:ws_0a1b2c3d4e" || claims.ID == "" {
		t.Errorf("claims = %+v", claims)
	}
	if !grants(claims, "repository", repo, "pull") || grants(claims, "repository", repo, "push") || len(claims.Access) != 1 {
		t.Errorf("access = %+v; want pull on %s only", claims.Access, repo)
	}
	if life := time.Duration(claims.Expiry-now.Unix()) * time.Second; life > 10*time.Minute || life < registryTimeout {
		t.Errorf("token lasts %s", life)
	}
	if _, err := verifyAsRegistry(token, registryCertPath(dir), now.Add(registryTokenTTL+time.Minute)); err == nil {
		t.Error("an expired token verifies")
	}
	other, _ := newTestSigner(t) // a key the registry doesn't trust
	forged, _ := other.sign(registryGC, []registryAccess{catalogAccess})
	if _, err := verifyAsRegistry(forged, registryCertPath(dir), now); err == nil {
		t.Error("a token from another key verifies")
	}
	tampered := strings.Split(token, ".")
	tampered[1] = b64url([]byte(strings.Replace(mustDecode(t, tampered[1]), `"pull"`, `"push"`, 1)))
	if _, err := verifyAsRegistry(strings.Join(tampered, "."), registryCertPath(dir), now); err == nil {
		t.Error("a token with changed claims verifies")
	}
}

// mustDecode is a base64url segment decoded as a string.
func mustDecode(t *testing.T, s string) string {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestRegistryKeyFiles checks the key is private, the certificate sits alone in the
// directory the registry mounts, and both are kept across starts; a certificate that
// isn't the key's is made again.
func TestRegistryKeyFiles(t *testing.T) {
	_, dir := newTestSigner(t)
	key := registryKeyPath(dir)
	if st, err := os.Stat(key); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("%s: %v; want mode 0600", key, err)
	}
	if st, err := os.Stat(filepath.Dir(key)); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("%s: %v; want mode 0700", filepath.Dir(key), err)
	}
	certs, _ := os.ReadDir(filepath.Dir(registryCertPath(dir)))
	if len(certs) != 1 || certs[0].Name() != "token.crt" {
		t.Errorf("the registry's mount holds %v; want token.crt alone", certs)
	}
	if strings.HasPrefix(filepath.Dir(key), filepath.Dir(registryCertPath(dir))) {
		t.Error("the key is under the registry's mount")
	}
	b, _ := os.ReadFile(registryCertPath(dir))
	if block, _ := pem.Decode(b); block == nil || block.Type != "CERTIFICATE" {
		t.Errorf("certificate file: %s", b)
	}
	keyBefore, _ := os.ReadFile(key)
	if _, renewed, err := loadRegistrySigner(dir); err != nil || renewed {
		t.Errorf("second load: %v, renewed %v", err, renewed)
	}
	if keyAfter, _ := os.ReadFile(key); string(keyAfter) != string(keyBefore) {
		t.Error("the key changed on a second load")
	}
	other := t.TempDir()
	loadRegistrySigner(other)
	certOther, _ := os.ReadFile(registryCertPath(other))
	os.WriteFile(registryCertPath(dir), certOther, 0o644)
	if _, renewed, err := loadRegistrySigner(dir); err != nil || !renewed {
		t.Errorf("another key's certificate: %v, renewed %v", err, renewed)
	}
}

// TestRegistryScopes checks each subject gets only its own repositories: a workspace
// its namespace (pull and push), the platform its shared images, GC reads and deletes
// under tarmac/ and the catalog, never a push.
func TestRegistryScopes(t *testing.T) {
	ws := workspaceSubject("ws_0a1b2c3d4e")
	own := "tarmac/ws_0a1b2c3d4e/svc_1122334455"
	for _, c := range []struct {
		subject string
		access  registryAccess
		action  string
		ok      bool
	}{
		{ws, repositoryAccess(own), "pull", true},
		{ws, repositoryAccess(own), "push", true},
		{ws, repositoryAccess(own), "delete", false},
		{ws, repositoryAccess(own), "*", false},
		{ws, repositoryAccess("tarmac/ws_ffffffffff/svc_1122334455"), "pull", false},
		{ws, repositoryAccess("tarmac/ws_0a1b2c3d4e0/svc_1122334455"), "pull", false},
		{registryPlatform, repositoryAccess("tarmac/svc_1122334455"), "push", false}, // not an archiver image
		{ws, repositoryAccess("tarmac/postgres-walg"), "pull", false},
		{ws, repositoryAccess("tarmac/ws_0a1b2c3d4e/svc_1/x"), "pull", false},
		{ws, repositoryAccess("tarmac/ws_0a1b2c3d4e"), "pull", false},
		{ws, repositoryAccess("acme/ws_0a1b2c3d4e/svc_1"), "pull", false},
		{ws, catalogAccess, "*", false},
		{"workspace:", repositoryAccess("tarmac//svc_1"), "pull", false},
		{"intruder", repositoryAccess(own), "pull", false},
		{registryPlatform, repositoryAccess("tarmac/postgres-walg"), "pull", true},
		{registryPlatform, repositoryAccess("tarmac/postgres-walg"), "push", true},
		{registryPlatform, repositoryAccess("tarmac/postgres-walg"), "delete", false},
		{registryPlatform, repositoryAccess(own), "pull", false},
		{registryPlatform, catalogAccess, "*", false},
		{registryGC, repositoryAccess(own), "delete", true},
		{registryGC, repositoryAccess("tarmac/postgres-walg"), "pull", true},
		{registryGC, repositoryAccess(own), "push", false},
		{registryGC, repositoryAccess("acme/web"), "pull", false},
		{registryGC, catalogAccess, "*", true},
		{registryGC, registryAccess{Type: "registry", Name: "other"}, "*", false},
	} {
		if got := registryAllows(c.subject, c.access, c.action); got != c.ok {
			t.Errorf("registryAllows(%s, %s, %s) = %v; want %v", c.subject, c.access.Name, c.action, got, c.ok)
		}
	}
	if _, err := issueRegistryToken(ws, repositoryAccess("tarmac/ws_ffffffffff/svc_1", "pull")); err == nil {
		t.Error("a token was issued for another workspace's repository")
	}
	got := registryGrant(ws, []registryAccess{
		repositoryAccess(own, "pull", "push", "delete", "pull"),
		repositoryAccess("tarmac/ws_ffffffffff/svc_1", "pull"),
		catalogAccess,
	})
	if len(got) != 1 || got[0].Name != own || !slices.Equal(got[0].Actions, []string{"pull", "push"}) {
		t.Errorf("registryGrant = %+v; want pull,push on %s only", got, own)
	}
}

// TestImageNaming checks builds are named in their workspace's namespace, a service
// owns its builds and no other's, and each platform image maps to
// the subject whose tokens move it.
func TestImageNaming(t *testing.T) {
	svc := Service{ID: "svc_0a1b2c3d4e", env: Environment{project: Project{WorkspaceID: "ws_1122334455"}}}
	if got := imageName(svc, "dep_99"); got != "tarmac/ws_1122334455/svc_0a1b2c3d4e:dep_99" {
		t.Errorf("imageName = %s", got)
	}
	for image, ok := range map[string]bool{
		"tarmac/ws_1122334455/svc_0a1b2c3d4e:dep_99":  true,
		"tarmac/ws_ffffffffff/svc_0a1b2c3d4e:dep_99":  false,
		"tarmac/ws_1122334455/svc_0a1b2c3d4ef:dep_99": false,
		"tarmac/ws_1122334455/svc_ffffffffff:dep_99":  false,
	} {
		if got := serviceOwnsImage(svc, image); got != ok {
			t.Errorf("serviceOwnsImage(%s) = %v", image, got)
		}
	}
	for image, want := range map[string]string{
		"tarmac/ws_1122334455/svc_0a1b2c3d4e:dep_99": "workspace:ws_1122334455",
		"tarmac/ws_default/svc_0a1b2c3d4e:dep_99":    "workspace:ws_default",
		"tarmac/postgres-walg:17-v3.0.7":             registryPlatform,
		"tarmac/ws_1/svc_1/x:1":                      "",
		"tarmac/WS_1/svc_1:1":                        "",
		"acme/web:1":                                 "",
		"tarmac/:1":                                  "",
		"tarmac/redis:7":                             "",
	} {
		got, err := imageSubject(image)
		if (err != nil) != (want == "") || got != want {
			t.Errorf("imageSubject(%s) = %q, %v; want %q", image, got, err, want)
		}
	}
	for image, want := range map[string]string{
		"tarmac/ws_1/svc_1:dep":                     "tarmac/ws_1/svc_1",
		"127.0.0.1:5050/tarmac/ws_1/svc_1:dep":      "127.0.0.1:5050/tarmac/ws_1/svc_1",
		"127.0.0.1:5050/tarmac/ws_1/svc_1@sha256:a": "127.0.0.1:5050/tarmac/ws_1/svc_1",
		"127.0.0.1:5050/tarmac/ws_1/svc_1":          "127.0.0.1:5050/tarmac/ws_1/svc_1",
	} {
		if got := imageRepository(image); got != want {
			t.Errorf("imageRepository(%s) = %s; want %s", image, got, want)
		}
	}
	// Every subject an image maps to may move that image's repository.
	for _, image := range []string{"tarmac/ws_1122334455/svc_0a1b2c3d4e:dep_99", "tarmac/postgres-walg:17"} {
		subject, _ := imageSubject(image)
		if err := registryAllowsAll(subject, []registryAccess{repositoryAccess(imageRepository(image), "pull", "push")}); err != nil {
			t.Errorf("%s: %v", image, err)
		}
	}
}

// TestRegistryAuthHeader checks the X-Registry-Auth a daemon gets holds the token as a
// registry token for the platform's registry, and no password.
func TestRegistryAuthHeader(t *testing.T) {
	b, err := base64.URLEncoding.DecodeString(registryAuthHeader("tok"))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	json.Unmarshal(b, &got)
	if got["registrytoken"] != "tok" || got["serveraddress"] != registryHere || got["password"] != "" || len(got) != 2 {
		t.Errorf("X-Registry-Auth = %s", b)
	}
}

// TestImageProgress checks a push or pull fails on an error in its progress stream or
// a stream cut off, and succeeds on a clean end.
func TestImageProgress(t *testing.T) {
	ok := `{"status":"Pulling fs layer","id":"a"}` + "\n" + `{"status":"Digest: sha256:ab"}` + "\n"
	if err := readImageProgress(strings.NewReader(ok)); err != nil {
		t.Errorf("clean stream: %v", err)
	}
	denied := ok + `{"errorDetail":{"message":"denied: requested access to the resource is denied"},"error":"denied"}` + "\n"
	if err := readImageProgress(strings.NewReader(denied)); err == nil || !strings.Contains(err.Error(), "requested access") {
		t.Errorf("error in the stream: %v", err)
	}
	if err := readImageProgress(strings.NewReader(ok + `{"status":"Downl`)); err == nil {
		t.Error("a cut-off stream succeeds")
	}
	if name, tag := splitImageTag("127.0.0.1:5050/tarmac/ws_1/svc_1:dep_2"); name != "127.0.0.1:5050/tarmac/ws_1/svc_1" || tag != "dep_2" {
		t.Errorf("splitImageTag = %s, %s", name, tag)
	}
	if name, tag := splitImageTag("127.0.0.1:5050/tarmac/x"); name != "127.0.0.1:5050/tarmac/x" || tag != "latest" {
		t.Errorf("splitImageTag without a tag = %s, %s", name, tag)
	}
}

// TestRegistryTokenEndpoint checks the endpoint refuses requests without the
// platform's credential, and grants only what the GC subject may of what's
// asked; scopes parse as the protocol writes them.
func TestRegistryTokenEndpoint(t *testing.T) {
	_, dir := newTestSigner(t)
	t.Setenv("REGISTRY_USER", "")
	t.Setenv("REGISTRY_PASSWORD", "s3cret")
	ask := func(user, password, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/token?"+query, nil)
		if user != "" {
			req.SetBasicAuth(user, password)
		}
		w := httptest.NewRecorder()
		handleRegistryToken(w, req)
		return w
	}
	q := "service=tarmac-registry&scope=repository:tarmac/ws_1/svc_1:pull,push&scope=repository:acme/web:pull+registry:catalog:*"
	for _, c := range [][2]string{{"", ""}, {"tarmac", "wrong"}, {"other", "s3cret"}} {
		if w := ask(c[0], c[1], q); w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("credential %q: %d", c, w.Code)
		}
	}
	if w := ask("tarmac", "s3cret", "service=elsewhere"); w.Code != http.StatusBadRequest {
		t.Errorf("another service: %d", w.Code)
	}
	w := ask("tarmac", "s3cret", q)
	var resp struct {
		Token     string `json:"token"`
		ExpiresIn int    `json:"expires_in"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.ExpiresIn <= 0 {
		t.Fatalf("token: %d %s", w.Code, w.Body)
	}
	claims, err := verifyAsRegistry(resp.Token, registryCertPath(dir), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !grants(claims, "repository", "tarmac/ws_1/svc_1", "pull") || grants(claims, "repository", "tarmac/ws_1/svc_1", "push") || !grants(claims, "registry", "catalog", "*") ||
		grants(claims, "repository", "acme/web", "pull") || len(claims.Access) != 2 {
		t.Errorf("access = %+v", claims.Access)
	}
	t.Setenv("REGISTRY_PASSWORD", "")
	if w := ask("tarmac", "", q); w.Code != http.StatusUnauthorized {
		t.Errorf("without a password set: %d", w.Code)
	}
}
