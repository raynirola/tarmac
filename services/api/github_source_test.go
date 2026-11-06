// Tests for getting a commit's source from GitHub (github_source.go): the build
// subdirectory, the download and unpacking, and the source archive.

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCleanRootDir checks build subdirectories are normalised, and ones outside the
// repository refused.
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

// sourceTestServer is a server whose GitHub API serves a small repository's tarball at
// commit abc1234 to installation 42. The returned string holds the Authorization header
// the tarball was last fetched with.
func sourceTestServer(t *testing.T) (*server, GitCommit, *string) {
	tarball := githubTarball(t, map[string]string{"README.md": "hi", "apps/web/package.json": `{"name":"web"}`, "apps/web/src/index.js": "x"})
	sawToken := new(string)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/app/installations/42/access_tokens":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey") {
				http.Error(w, `{"message":"no JWT"}`, http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"token":"ghs_test","expires_at":"2099-01-01T00:00:00Z"}`))
		case r.URL.Path == "/repos/acme/shop/tarball/abc1234":
			*sawToken = r.Header.Get("Authorization")
			w.Write(tarball)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)

	data := t.TempDir()
	os.MkdirAll(filepath.Join(data, "builds"), 0o755)
	s := &server{dataDir: data, github: testApp(t, api.URL), store: objectStore{endpoint: "http://127.0.0.1:1"}, keys: testKeyring("ws_test")}
	return s, GitCommit{Repo: "acme/shop", SHA: "abc1234", Installation: 42}, sawToken
}

// TestPrepareSource checks a build from a subdirectory: fetched with the installation
// token, unpacked without symlinks, and refused if the directory doesn't exist.
func TestPrepareSource(t *testing.T) {
	s, c, sawToken := sourceTestServer(t)
	src, _, err := s.prepareSource(context.Background(), "ws_test", c, "apps/web")
	if err != nil {
		t.Fatal(err)
	}
	if *sawToken != "Bearer ghs_test" {
		t.Errorf("tarball fetched with %q, want the installation token", *sawToken)
	}
	if b, err := os.ReadFile(filepath.Join(src, "package.json")); err != nil || !strings.Contains(string(b), "web") {
		t.Errorf("build dir isn't the subdirectory: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(src, "..", "escape")); err == nil {
		t.Error("symlink extracted")
	}

	if _, _, err := s.prepareSource(context.Background(), "ws_test", c, "nope"); err == nil || !strings.Contains(err.Error(), "no directory nope") {
		t.Errorf("missing subdirectory: got %v", err)
	}
}

// TestPrepareSourceArchive checks a whole-repository build, and that its source archive
// round-trips through the extractor.
func TestPrepareSourceArchive(t *testing.T) {
	s, c, _ := sourceTestServer(t)
	src, _, err := s.prepareSource(context.Background(), "ws_test", c, "")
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
}
