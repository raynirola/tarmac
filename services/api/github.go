package main

// The GitHub App: the platform authenticates as the app (a short-lived JWT signed with
// its private key) to mint installation tokens, which read repositories and write commit
// statuses and pull request comments. People authorize it (OAuth) to sign in with GitHub
// and to prove they can see an installation before it's connected to a workspace.
//
// Configured by GITHUB_APP_ID, GITHUB_APP_SLUG, GITHUB_CLIENT_ID, GITHUB_CLIENT_SECRET,
// GITHUB_WEBHOOK_SECRET and GITHUB_APP_PRIVATE_KEY_PATH; without them GitHub is off.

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
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

type githubApp struct {
	id, slug, clientID, clientSecret, webhookSecret string
	key                                             *rsa.PrivateKey
	api, web                                        string // https://api.github.com, https://github.com
	client                                          *http.Client

	mu     sync.Mutex
	tokens map[int64]installationToken
}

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

func (e *githubError) Error() string { return fmt.Sprintf("GitHub: %s (%d)", e.Message, e.Status) }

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
	req.Header.Set("User-Agent", "neocloud/"+g.slug)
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

// --- what the platform reads from GitHub

type ghRepo struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	HTMLURL       string `json:"html_url"`
}

type ghCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Message string `json:"message"`
		Author  struct {
			Name string `json:"name"`
		} `json:"author"`
	} `json:"commit"`
	Author *struct {
		Login string `json:"login"`
	} `json:"author"`
}

// repos lists what an installation can read.
func (g *githubApp) repos(ctx context.Context, installation int64) ([]ghRepo, error) {
	token, err := g.installationToken(ctx, installation)
	if err != nil {
		return nil, err
	}
	var all []ghRepo
	for page := 1; ; page++ {
		var resp struct {
			Repositories []ghRepo `json:"repositories"`
		}
		if err := g.call(ctx, http.MethodGet, fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page), token, nil, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Repositories...)
		if len(resp.Repositories) < 100 || page == 10 {
			return all, nil
		}
	}
}

func (g *githubApp) repo(ctx context.Context, installation int64, fullName string) (ghRepo, error) {
	var r ghRepo
	token, err := g.installationToken(ctx, installation)
	if err == nil {
		err = g.call(ctx, http.MethodGet, "/repos/"+fullName, token, nil, &r)
	}
	return r, err
}

func (g *githubApp) commit(ctx context.Context, installation int64, fullName, ref string) (ghCommit, error) {
	var c ghCommit
	token, err := g.installationToken(ctx, installation)
	if err == nil {
		err = g.call(ctx, http.MethodGet, "/repos/"+fullName+"/commits/"+url.PathEscape(ref), token, nil, &c)
	}
	return c, err
}

// tarball downloads a commit's source as a gzipped tarball into a file.
func (g *githubApp) tarball(ctx context.Context, installation int64, fullName, sha, dst string) error {
	token, err := g.installationToken(ctx, installation)
	if err != nil {
		return err
	}
	resp, err := g.request(ctx, http.MethodGet, "/repos/"+fullName+"/tarball/"+sha, token, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, maxUpload+1))
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if n > maxUpload {
		return fmt.Errorf("%s at %.7s is over %d MB", fullName, sha, maxUpload>>20)
	}
	return nil
}

// --- OAuth (sign in with GitHub, and proving access to an installation)

func (g *githubApp) authorizeURL(redirect, state string) string {
	return g.web + "/login/oauth/authorize?" + url.Values{"client_id": {g.clientID}, "redirect_uri": {redirect}, "state": {state}}.Encode()
}

// exchangeCode turns an OAuth code into a user token.
func (g *githubApp) exchangeCode(ctx context.Context, code, redirect string) (string, error) {
	form := url.Values{"client_id": {g.clientID}, "client_secret": {g.clientSecret}, "code": {code}, "redirect_uri": {redirect}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.web+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := g.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		AccessToken      string `json:"access_token"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if out.AccessToken == "" {
		return "", badRequestf("GitHub sign-in failed: %s Start again from neocloud.", orNone2(out.ErrorDescription, out.Error))
	}
	return out.AccessToken, nil
}

func orNone2(a, b string) string {
	if a != "" {
		return a
	}
	if b != "" {
		return b
	}
	return "no token"
}

type ghUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Name  string `json:"name"`
	Email string // the primary, verified email
}

// user is who a user token belongs to, with their primary verified email.
func (g *githubApp) user(ctx context.Context, token string) (ghUser, error) {
	var u ghUser
	if err := g.call(ctx, http.MethodGet, "/user", token, nil, &u); err != nil {
		return u, err
	}
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := g.call(ctx, http.MethodGet, "/user/emails", token, nil, &emails); err != nil {
		return u, err
	}
	for _, e := range emails {
		if e.Primary && e.Verified {
			u.Email = strings.ToLower(e.Email)
		}
	}
	return u, nil
}

type ghInstallation struct {
	ID      int64     `json:"id"`
	Account ghAccount `json:"account"`
}

type ghAccount struct {
	Login string `json:"login"`
	Type  string `json:"type"` // User, Organization
}

// userInstallation finds an installation of this app that the user can access.
func (g *githubApp) userInstallation(ctx context.Context, token string, id int64) (ghInstallation, bool, error) {
	var resp struct {
		Installations []ghInstallation `json:"installations"`
	}
	if err := g.call(ctx, http.MethodGet, "/user/installations?per_page=100", token, nil, &resp); err != nil {
		return ghInstallation{}, false, err
	}
	for _, in := range resp.Installations {
		if in.ID == id {
			return in, true, nil
		}
	}
	return ghInstallation{}, false, nil
}

// --- writing back: commit statuses and pull request comments

func (g *githubApp) setStatus(ctx context.Context, installation int64, fullName, sha, state, target, description, statusContext string) error {
	token, err := g.installationToken(ctx, installation)
	if err != nil {
		return err
	}
	if len(description) > 140 {
		description = description[:137] + "..."
	}
	return g.call(ctx, http.MethodPost, "/repos/"+fullName+"/statuses/"+sha, token,
		map[string]string{"state": state, "target_url": target, "description": description, "context": statusContext}, nil)
}

// comment creates a pull request comment, or edits commentID; it returns the comment's ID.
func (g *githubApp) comment(ctx context.Context, installation int64, fullName string, pr int, commentID int64, body string) (int64, error) {
	token, err := g.installationToken(ctx, installation)
	if err != nil {
		return 0, err
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if commentID != 0 {
		err = g.call(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/issues/comments/%d", fullName, commentID), token, map[string]string{"body": body}, &out)
		if !isGitHubStatus(err, http.StatusNotFound) { // deleted on GitHub: post a new one
			return commentID, err
		}
	}
	err = g.call(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/issues/%d/comments", fullName, pr), token, map[string]string{"body": body}, &out)
	return out.ID, err
}

// --- GitHub Deployments: the "View deployment" button on commits and pull requests

// createDeployment records a deployment of sha to environment on GitHub. It never
// blocks on the repository's own status checks (required_contexts is empty).
func (g *githubApp) createDeployment(ctx context.Context, installation int64, fullName, sha, environment, description string, transient, production bool) (int64, error) {
	token, err := g.installationToken(ctx, installation)
	if err != nil {
		return 0, err
	}
	var out struct {
		ID int64 `json:"id"`
	}
	err = g.call(ctx, http.MethodPost, "/repos/"+fullName+"/deployments", token, map[string]any{
		"ref": sha, "environment": environment, "description": description, "auto_merge": false, "required_contexts": []string{},
		"transient_environment": transient, "production_environment": production,
	}, &out)
	return out.ID, err
}

// deploymentStatus moves a GitHub deployment along: queued, in_progress, success,
// failure, error or inactive. A success marks the environment's earlier ones inactive.
func (g *githubApp) deploymentStatus(ctx context.Context, installation int64, fullName string, id int64, state, environmentURL, logURL, description string) error {
	token, err := g.installationToken(ctx, installation)
	if err != nil {
		return err
	}
	if len(description) > 140 {
		description = description[:137] + "..."
	}
	body := map[string]any{"state": state, "log_url": logURL, "description": description, "auto_inactive": true}
	if environmentURL != "" {
		body["environment_url"] = environmentURL
	}
	return g.call(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/deployments/%d/statuses", fullName, id), token, body, nil)
}

// --- CI: the check suites on a commit

type checkSuite struct {
	Status     string `json:"status"`     // queued, in_progress, completed
	Conclusion string `json:"conclusion"` // success, failure, neutral, cancelled, skipped, timed_out, action_required...
	App        struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	} `json:"app"`
	LatestCheckRuns int `json:"latest_check_runs_count"`
}

func (g *githubApp) checkSuites(ctx context.Context, installation int64, fullName, sha string) ([]checkSuite, error) {
	token, err := g.installationToken(ctx, installation)
	if err != nil {
		return nil, err
	}
	var out struct {
		CheckSuites []checkSuite `json:"check_suites"`
	}
	err = g.call(ctx, http.MethodGet, "/repos/"+fullName+"/commits/"+sha+"/check-suites?per_page=100", token, nil, &out)
	return out.CheckSuites, err
}

// ciResult sums up a commit's CI: suites from other apps that ran checks. ok and done
// are both false while any is still going.
func (g *githubApp) ciResult(suites []checkSuite) (done, ok bool, summary string) {
	var ran, failed []string
	for _, cs := range suites {
		if cs.App.Slug == g.slug || cs.LatestCheckRuns == 0 {
			continue // ours, or a suite GitHub made that nothing ran in
		}
		if cs.Status != "completed" {
			return false, false, cs.App.Name + " is still running"
		}
		ran = append(ran, cs.App.Name)
		switch cs.Conclusion {
		case "success", "neutral", "skipped":
		default:
			failed = append(failed, cs.App.Name+" "+cs.Conclusion)
		}
	}
	if len(failed) > 0 {
		return true, false, strings.Join(failed, ", ")
	}
	if len(ran) == 0 {
		return false, false, "no checks have run yet"
	}
	return true, true, strings.Join(ran, ", ") + " passed"
}

// --- device flow: signing in from the CLI. The device code stays on the server; the
// CLI only ever sees the short user code.

type deviceCode struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

func (g *githubApp) startDevice(ctx context.Context) (deviceCode, error) {
	var dc deviceCode
	err := g.oauthPost(ctx, "/login/device/code", url.Values{"client_id": {g.clientID}}, &dc)
	if err == nil && dc.DeviceCode == "" {
		err = badRequestf("GitHub didn't start a device sign-in; is Device Flow enabled in the app's settings?")
	}
	return dc, err
}

var errDevicePending = errors.New("authorization pending")

// pollDevice returns a user token once the user has entered the code, errDevicePending
// until then.
func (g *githubApp) pollDevice(ctx context.Context, deviceCode string) (string, error) {
	var out struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := g.oauthPost(ctx, "/login/oauth/access_token", url.Values{"client_id": {g.clientID}, "device_code": {deviceCode},
		"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}}, &out); err != nil {
		return "", err
	}
	switch out.Error {
	case "":
		return out.AccessToken, nil
	case "authorization_pending", "slow_down":
		return "", errDevicePending
	case "expired_token":
		return "", badRequestf("the code expired; run neo login --github again")
	case "access_denied":
		return "", &apiError{http.StatusForbidden, "GitHub sign-in was cancelled"}
	default:
		return "", badRequestf("GitHub sign-in failed: %s", strings.ReplaceAll(out.Error, "_", " "))
	}
}

func (g *githubApp) oauthPost(ctx context.Context, path string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.web+path, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var e struct {
		Error string `json:"error"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(b, &e) == nil && e.Error == "device_flow_disabled" {
		return badRequestf("Device Flow isn't enabled for the GitHub app; tick \"Enable Device Flow\" in its settings")
	}
	return json.Unmarshal(b, out)
}
