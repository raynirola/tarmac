// The GitHub App's API client. The platform authenticates as the app (a short-lived
// JWT signed with its private key) to mint installation tokens, which read repositories
// and write commit statuses and pull request comments. People authorize it (OAuth) to
// sign in with GitHub and to prove they can see an installation before it's connected
// to a workspace.
//
// Configured by GITHUB_APP_ID, GITHUB_APP_SLUG, GITHUB_CLIENT_ID, GITHUB_CLIENT_SECRET,
// GITHUB_WEBHOOK_SECRET and GITHUB_APP_PRIVATE_KEY_PATH; without them GitHub is off.
// What the app reads from and writes to repositories is in github_app_repos.go; its
// OAuth and device-flow calls are in github_app_oauth.go.

package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// githubApp is the GitHub App's client: its credentials, the API and web base URLs,
// and a cache of installation tokens. It's safe for concurrent use.
type githubApp struct {
	id, slug, clientID, clientSecret, webhookSecret string
	key                                             *rsa.PrivateKey
	api, web                                        string // https://api.github.com, https://github.com
	client                                          *http.Client

	mu     sync.Mutex
	tokens map[int64]installationToken
}

// installationToken is a cached installation token and when it expires.
type installationToken struct {
	token   string
	expires time.Time
}

// loadGitHubApp reads the app's settings; nil (and no error) when they aren't set.
func loadGitHubApp() (*githubApp, error) {
	g := &githubApp{id: os.Getenv("GITHUB_APP_ID"), slug: os.Getenv("GITHUB_APP_SLUG"),
		clientID: os.Getenv("GITHUB_CLIENT_ID"), clientSecret: os.Getenv("GITHUB_CLIENT_SECRET"),
		webhookSecret: os.Getenv("GITHUB_WEBHOOK_SECRET"),
		api:           env("GITHUB_API_URL", "https://api.github.com"), web: env("GITHUB_URL", "https://github.com"),
		client: &http.Client{Timeout: 60 * time.Second}, tokens: map[int64]installationToken{}}
	keyPath := os.Getenv("GITHUB_APP_PRIVATE_KEY_PATH")
	if g.id == "" && keyPath == "" {
		return nil, nil
	}
	var missing []string
	for name, v := range map[string]string{"GITHUB_APP_ID": g.id, "GITHUB_APP_SLUG": g.slug, "GITHUB_CLIENT_ID": g.clientID,
		"GITHUB_CLIENT_SECRET": g.clientSecret, "GITHUB_WEBHOOK_SECRET": g.webhookSecret, "GITHUB_APP_PRIVATE_KEY_PATH": keyPath} {
		if v == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("set %s too", strings.Join(missing, ", "))
	}
	b, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, fmt.Errorf("%s isn't a PEM private key", keyPath)
	}
	if g.key, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
		k, err8 := x509.ParsePKCS8PrivateKey(block.Bytes)
		rk, ok := k.(*rsa.PrivateKey)
		if err8 != nil || !ok {
			return nil, fmt.Errorf("%s: %w", keyPath, err)
		}
		g.key = rk
	}
	return g, nil
}

// jwt authenticates as the app itself, for 9 minutes (GitHub allows 10).
func (g *githubApp) jwt() (string, error) {
	enc := base64.RawURLEncoding
	now := time.Now().Unix()
	claims, _ := json.Marshal(map[string]any{"iat": now - 60, "exp": now + 9*60, "iss": g.id})
	signing := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, g.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// installationToken is a token for one installation, cached until shortly before it expires.
func (g *githubApp) installationToken(ctx context.Context, id int64) (string, error) {
	g.mu.Lock()
	t, ok := g.tokens[id]
	g.mu.Unlock()
	if ok && time.Until(t.expires) > 5*time.Minute {
		return t.token, nil
	}
	jwt, err := g.jwt()
	if err != nil {
		return "", err
	}
	var resp struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := g.call(ctx, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", id), jwt, nil, &resp); err != nil {
		return "", err
	}
	g.mu.Lock()
	g.tokens[id] = installationToken{resp.Token, resp.ExpiresAt}
	g.mu.Unlock()
	return resp.Token, nil
}

// githubError is a GitHub API response that wasn't a success.
type githubError struct {
	Status  int
	Message string
}

// Error says what GitHub answered, with the HTTP status.
func (e *githubError) Error() string { return fmt.Sprintf("GitHub: %s (%d)", e.Message, e.Status) }

// isGitHubStatus reports whether err is a GitHub API response with the given status.
func isGitHubStatus(err error, status int) bool {
	var ge *githubError
	return errors.As(err, &ge) && ge.Status == status
}

// call makes a GitHub API request with a token (an app JWT, installation or user token).
func (g *githubApp) call(ctx context.Context, method, path, token string, body, out any) error {
	resp, err := g.request(ctx, method, path, token, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// request returns a successful response, whose body the caller closes.
func (g *githubApp) request(ctx context.Context, method, path, token string, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	target := path
	if strings.HasPrefix(path, "/") {
		target = g.api + path
	}
	req, err := http.NewRequestWithContext(ctx, method, target, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "tarmac/"+g.slug)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		var e struct{ Message string }
		json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&e)
		if e.Message == "" {
			e.Message = resp.Status
		}
		return nil, &githubError{resp.StatusCode, e.Message}
	}
	return resp, nil
}
