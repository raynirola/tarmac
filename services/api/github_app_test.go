// Tests for the GitHub App's client (github_app*.go), against fake GitHub servers: CI
// results and the device flow.

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testApp is a GitHub App client with a fresh private key, talking to the API at api.
func testApp(t *testing.T, api string) *githubApp {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "key.pem")
	os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600)
	for k, v := range map[string]string{"GITHUB_APP_ID": "1", "GITHUB_APP_SLUG": "tarmac-test", "GITHUB_CLIENT_ID": "c", "GITHUB_CLIENT_SECRET": "s",
		"GITHUB_WEBHOOK_SECRET": "w", "GITHUB_APP_PRIVATE_KEY_PATH": path, "GITHUB_API_URL": api} {
		t.Setenv(k, v)
	}
	g, err := loadGitHubApp()
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// TestCIResult checks how check suites sum up: the app's own and empty suites are
// ignored, and any suite still going or failed holds a commit back.
func TestCIResult(t *testing.T) {
	g := &githubApp{slug: "neocloud-dev"}
	suite := func(app, status, conclusion string, runs int) checkSuite {
		cs := checkSuite{Status: status, Conclusion: conclusion, LatestCheckRuns: runs}
		cs.App.Slug, cs.App.Name = app, app
		return cs
	}
	ours := suite("neocloud-dev", "queued", "", 0) // never completes; ignored
	empty := suite("other-app", "queued", "", 0)   // nothing ran in it; ignored
	for name, tc := range map[string]struct {
		suites   []checkSuite
		done, ok bool
	}{
		"passed":           {[]checkSuite{ours, empty, suite("github-actions", "completed", "success", 3)}, true, true},
		"still running":    {[]checkSuite{suite("github-actions", "in_progress", "", 1), suite("circleci", "completed", "success", 1)}, false, false},
		"one failed":       {[]checkSuite{suite("github-actions", "completed", "failure", 2), suite("circleci", "completed", "success", 1)}, true, false},
		"skipped counts":   {[]checkSuite{suite("github-actions", "completed", "skipped", 1)}, true, true},
		"nothing ran yet":  {[]checkSuite{ours}, false, false},
		"cancelled blocks": {[]checkSuite{suite("github-actions", "completed", "cancelled", 1)}, true, false},
	} {
		done, ok, summary := g.ciResult(tc.suites)
		if done != tc.done || ok != tc.ok {
			t.Errorf("%s: done=%v ok=%v (%s), want done=%v ok=%v", name, done, ok, summary, tc.done, tc.ok)
		}
	}
}

// TestPollDevice checks each answer GitHub gives a device-flow poll, and that the poll
// never sends the client secret.
func TestPollDevice(t *testing.T) {
	answer := ""
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.URL.Path != "/login/oauth/access_token" || r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" ||
			r.Form.Get("client_secret") != "" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		w.Write([]byte(answer))
	}))
	defer web.Close()
	g := testApp(t, web.URL)
	g.web = web.URL
	for body, check := range map[string]func(string, error) bool{
		`{"error":"authorization_pending"}`: func(_ string, err error) bool { return errors.Is(err, errDevicePending) },
		`{"error":"slow_down"}`:             func(_ string, err error) bool { return errors.Is(err, errDevicePending) },
		`{"error":"access_denied"}`:         func(_ string, err error) bool { return err != nil && strings.Contains(err.Error(), "cancelled") },
		`{"error":"expired_token"}`:         func(_ string, err error) bool { return err != nil && strings.Contains(err.Error(), "expired") },
		`{"access_token":"ghu_x"}`:          func(tok string, err error) bool { return err == nil && tok == "ghu_x" },
	} {
		answer = body
		if tok, err := g.pollDevice(context.Background(), "dc"); !check(tok, err) {
			t.Errorf("GitHub said %s: got %q, %v", body, tok, err)
		}
	}
}
