// The GitHub App's OAuth calls: the web flow (sign in with GitHub, and proving access
// to an installation) and the device flow, for signing in from the CLI. The device code
// stays on the server; the CLI only ever sees the short user code. The pages and
// handlers that drive these flows are in github_signin.go and github_device.go.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// --- OAuth (sign in with GitHub, and proving access to an installation)

// authorizeURL is GitHub's page for authorizing the app, returning to redirect with state.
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
		return "", badRequestf("GitHub sign-in failed: %s Start again from tarmac.", orNone2(out.ErrorDescription, out.Error))
	}
	return out.AccessToken, nil
}

// orNone2 returns a, or else b, or else "no token": the best description of a failed
// code exchange.
func orNone2(a, b string) string {
	if a != "" {
		return a
	}
	if b != "" {
		return b
	}
	return "no token"
}

// ghUser is a GitHub account, as a user token sees itself.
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

// ghInstallation is an installation of the app on a GitHub account.
type ghInstallation struct {
	ID      int64     `json:"id"`
	Account ghAccount `json:"account"`
}

// ghAccount is the GitHub user or organization an installation is on.
type ghAccount struct {
	ID    int64  `json:"id"`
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

// adminInstallation finds an installation of this app that the user administers: one
// on their own GitHub account, or on an organization they're an owner of. Being able
// to see an installation isn't enough, since anyone who can read one of its
// repositories can.
func (g *githubApp) adminInstallation(ctx context.Context, token string, id int64) (ghInstallation, error) {
	in, ok, err := g.userInstallation(ctx, token, id)
	if err != nil {
		return in, err
	}
	if !ok {
		return in, &apiError{http.StatusForbidden, "your GitHub account can't access that installation of the app"}
	}
	var me ghUser
	if err := g.call(ctx, http.MethodGet, "/user", token, nil, &me); err != nil {
		return in, err
	}
	return in, g.administers(ctx, token, me, in.Account)
}

// administers fails unless GitHub user me may connect the app's installation on
// account: it's their own account, or an organization they're an active owner of.
// Without proof (GitHub won't show the membership, say) the answer is no.
func (g *githubApp) administers(ctx context.Context, token string, me ghUser, account ghAccount) error {
	switch account.Type {
	case "User":
		if me.ID != 0 && me.ID == account.ID {
			return nil
		}
		return &apiError{http.StatusForbidden, fmt.Sprintf("only %s can connect the app's installation on their GitHub account", account.Login)}
	case "Organization":
		var m struct {
			State string `json:"state"`
			Role  string `json:"role"`
		}
		err := g.call(ctx, http.MethodGet, "/user/memberships/orgs/"+url.PathEscape(account.Login), token, nil, &m)
		if err != nil && !isGitHubStatus(err, http.StatusForbidden) && !isGitHubStatus(err, http.StatusNotFound) {
			return err
		}
		if err == nil && orgOwner(m.State, m.Role) {
			return nil
		}
		return &apiError{http.StatusForbidden, fmt.Sprintf("only an owner of the GitHub organization %s can connect its installation of the app", account.Login)}
	default:
		return &apiError{http.StatusForbidden, "the app's installation is on a kind of GitHub account that can't be connected"}
	}
}

// orgOwner reports whether an organization membership's state and role make its user
// an owner: active, with the admin role.
func orgOwner(state, role string) bool { return state == "active" && role == "admin" }

// --- device flow: signing in from the CLI

// deviceCode is GitHub's answer to starting a device sign-in.
type deviceCode struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

// startDevice starts a device sign-in. It fails if the app doesn't have Device Flow
// enabled.
func (g *githubApp) startDevice(ctx context.Context) (deviceCode, error) {
	var dc deviceCode
	err := g.oauthPost(ctx, "/login/device/code", url.Values{"client_id": {g.clientID}}, &dc)
	if err == nil && dc.DeviceCode == "" {
		err = badRequestf("GitHub didn't start the sign-in; try again in a few minutes, or sign in from the dashboard")
	}
	return dc, err
}

// errDevicePending is pollDevice's answer while the user hasn't entered the code yet.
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
		return "", badRequestf("the code expired; run tarmac login --github again")
	case "access_denied":
		return "", &apiError{http.StatusForbidden, "GitHub sign-in was cancelled"}
	default:
		return "", badRequestf("GitHub sign-in failed: %s", strings.ReplaceAll(out.Error, "_", " "))
	}
}

// oauthPost posts a form to one of GitHub's OAuth endpoints (on the web host, not the
// API) and decodes the JSON answer into out. GitHub reports OAuth errors in the body,
// so a decoded answer can still be a failure.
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
		return badRequestf("signing in with GitHub from the CLI isn't available right now; sign in from the dashboard instead")
	}
	return json.Unmarshal(b, out)
}
