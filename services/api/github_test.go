package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidSignature(t *testing.T) {
	body := []byte(`{"zen":"Keep it logically awesome."}`)
	want := "sha256=" + strings.TrimSpace(opensslHMAC(t, "secret", body))
	if !validSignature("secret", body, want) {
		t.Fatalf("rejected openssl's signature %s", want)
	}
	if validSignature("secret", body, "") || validSignature("other", body, signFor("secret", body)) {
		t.Fatal("accepted a missing or wrongly keyed signature")
	}
	if !validSignature("secret", body, signFor("secret", body)) {
		t.Fatal("rejected a good signature")
	}
}

func signFor(secret string, body []byte) string { return "sha256=" + hmacHex(secret, body) }

// opensslHMAC computes the digest with openssl, independently of Go.
func opensslHMAC(t *testing.T, secret string, body []byte) string {
	cmd := exec.Command("openssl", "dgst", "-sha256", "-hmac", secret, "-r")
	cmd.Stdin = bytes.NewReader(body)
	out, err := cmd.Output()
	if err != nil {
		t.Skip("openssl not available")
	}
	return strings.Fields(string(out))[0]
}

func TestCleanRootDir(t *testing.T) {
	for in, want := range map[string]string{"": "", ".": "", "apps/web/": "apps/web", "/api": "api", "a/../b": "b"} {
		if got, err := cleanRootDir(in); err != nil || got != want {
			t.Errorf("cleanRootDir(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"..", "../x", "a/../../x", `a\b`} {
		if _, err := cleanRootDir(bad); err == nil {
			t.Errorf("cleanRootDir(%q) accepted a path outside the repository", bad)
		}
	}
}

// githubTarball is what GitHub serves: everything under owner-repo-sha/.
func githubTarball(t *testing.T, files map[string]string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "acme-shop-abc1234/", Typeflag: tar.TypeDir, Mode: 0o755})
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: "acme-shop-abc1234/" + name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))})
		tw.Write([]byte(body))
	}
	tw.WriteHeader(&tar.Header{Name: "acme-shop-abc1234/escape", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func testApp(t *testing.T, api string) *githubApp {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "key.pem")
	os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600)
	for k, v := range map[string]string{"GITHUB_APP_ID": "1", "GITHUB_APP_SLUG": "neo-test", "GITHUB_CLIENT_ID": "c", "GITHUB_CLIENT_SECRET": "s",
		"GITHUB_WEBHOOK_SECRET": "w", "GITHUB_APP_PRIVATE_KEY_PATH": path, "GITHUB_API_URL": api} {
		t.Setenv(k, v)
	}
	g, err := loadGitHubApp()
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestPrepareSource(t *testing.T) {
	tarball := githubTarball(t, map[string]string{"README.md": "hi", "apps/web/package.json": `{"name":"web"}`, "apps/web/src/index.js": "x"})
	var sawToken string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/app/installations/42/access_tokens":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey") {
				http.Error(w, `{"message":"no JWT"}`, http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"token":"ghs_test","expires_at":"2099-01-01T00:00:00Z"}`))
		case r.URL.Path == "/repos/acme/shop/tarball/abc1234":
			sawToken = r.Header.Get("Authorization")
			w.Write(tarball)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	data := t.TempDir()
	os.MkdirAll(filepath.Join(data, "builds"), 0o755)
	s := &server{dataDir: data, github: testApp(t, api.URL), store: objectStore{endpoint: "http://127.0.0.1:1"}}
	c := GitCommit{Repo: "acme/shop", SHA: "abc1234", Installation: 42}

	src, _, err := s.prepareSource(context.Background(), c, "apps/web")
	if err != nil {
		t.Fatal(err)
	}
	if sawToken != "Bearer ghs_test" {
		t.Errorf("tarball fetched with %q, want the installation token", sawToken)
	}
	if b, err := os.ReadFile(filepath.Join(src, "package.json")); err != nil || !strings.Contains(string(b), "web") {
		t.Errorf("build dir isn't the subdirectory: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(src, "..", "escape")); err == nil {
		t.Error("symlink extracted")
	}

	// A whole-repository build, and its source archive round-trips through the extractor.
	src, _, err = s.prepareSource(context.Background(), c, "")
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "a.tar.gz")
	if err := archiveDir(src, archive); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	if err := extractArchive(archive, out); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"README.md", "apps/web/src/index.js"} {
		if _, err := os.Stat(filepath.Join(out, f)); err != nil {
			t.Errorf("%s missing after archive round trip: %v", f, err)
		}
	}

	if _, _, err := s.prepareSource(context.Background(), c, "nope"); err == nil || !strings.Contains(err.Error(), "no directory nope") {
		t.Errorf("missing subdirectory: got %v", err)
	}
}

func hmacHex(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
