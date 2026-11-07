// Tests for who may connect the GitHub App's installations (github_install.go) and for
// what pull request previews copy from their environment (github_preview.go).

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// fakeInstallGitHub is a GitHub API where the token's user (me, ID 7) can see
// installations 1 (on their own account), 2 (on org "acme") and 3 (on someone else's
// account), and has the given membership of acme; status 0 means GitHub won't show it.
func fakeInstallGitHub(t *testing.T, state, role string, status int) *githubApp {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /user/installations", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"installations": []ghInstallation{
			{ID: 1, Account: ghAccount{ID: 7, Login: "me", Type: "User"}},
			{ID: 2, Account: ghAccount{ID: 50, Login: "acme", Type: "Organization"}},
			{ID: 3, Account: ghAccount{ID: 8, Login: "someone", Type: "User"}},
		}})
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(ghUser{ID: 7, Login: "me"})
	})
	mux.HandleFunc("GET /user/memberships/orgs/acme", func(w http.ResponseWriter, r *http.Request) {
		if status != 0 {
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"state": state, "role": role})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return testApp(t, srv.URL)
}

// TestAdminInstallation checks that only the account's own user, or an active owner of
// the organization, can connect an installation; seeing it isn't enough.
func TestAdminInstallation(t *testing.T) {
	for name, tc := range map[string]struct {
		id          int64
		state, role string
		status      int
		ok          bool
	}{
		"own account":              {id: 1, ok: true},
		"someone else's account":   {id: 3},
		"org owner":                {id: 2, state: "active", role: "admin", ok: true},
		"org member":               {id: 2, state: "active", role: "member"},
		"invited owner":            {id: 2, state: "pending", role: "admin"},
		"membership hidden":        {id: 2, status: http.StatusNotFound},
		"membership forbidden":     {id: 2, status: http.StatusForbidden},
		"installation not visible": {id: 4},
	} {
		t.Run(name, func(t *testing.T) {
			g := fakeInstallGitHub(t, tc.state, tc.role, tc.status)
			in, err := g.adminInstallation(context.Background(), "token", tc.id)
			if tc.ok {
				if err != nil || in.ID != tc.id {
					t.Fatalf("got %+v, %v; want installation %d", in, err, tc.id)
				}
				return
			}
			var ae *apiError
			if !errors.As(err, &ae) || ae.status != http.StatusForbidden {
				t.Fatalf("got %v; want forbidden", err)
			}
		})
	}
}

// TestAdminInstallationGitHubDown checks that a GitHub failure other than "can't see
// the membership" is passed on, not mistaken for an answer.
func TestAdminInstallationGitHubDown(t *testing.T) {
	g := fakeInstallGitHub(t, "", "", http.StatusBadGateway)
	_, err := g.adminInstallation(context.Background(), "token", 2)
	if !isGitHubStatus(err, http.StatusBadGateway) {
		t.Fatalf("got %v; want GitHub's 502", err)
	}
}

// TestAdministersOtherAccounts checks that accounts that are neither users nor
// organizations, and users GitHub didn't identify, are refused.
func TestAdministersOtherAccounts(t *testing.T) {
	g := &githubApp{}
	ctx := context.Background()
	if err := g.administers(ctx, "", ghUser{ID: 1}, ghAccount{ID: 1, Login: "big", Type: "Enterprise"}); err == nil {
		t.Error("an enterprise account was accepted")
	}
	if err := g.administers(ctx, "", ghUser{}, ghAccount{Login: "ghost", Type: "User"}); err == nil {
		t.Error("an unidentified user matched an account without an ID")
	}
}

// TestWithoutSecrets checks that secret variables are left out and the rest kept.
func TestWithoutSecrets(t *testing.T) {
	got := withoutSecrets(map[string]string{"PORT": "3000", "STRIPE_KEY": "sk_live", "API_URL": "https://x"},
		map[string]bool{"STRIPE_KEY": true, "GONE": true})
	if len(got) != 2 || got["PORT"] != "3000" || got["API_URL"] != "https://x" {
		t.Fatalf("got %v", got)
	}
	if _, ok := got["STRIPE_KEY"]; ok {
		t.Fatal("a secret variable was kept")
	}
}

// TestPreviewClone checks that previews never copy data, and copy secret variables only
// from environments that aren't protected.
func TestPreviewClone(t *testing.T) {
	if o := previewClone(Environment{Protected: true}); o.secrets || o.data {
		t.Errorf("preview of a protected environment: %+v", o)
	}
	if o := previewClone(Environment{}); !o.secrets || o.data {
		t.Errorf("preview of an unprotected environment: %+v", o)
	}
}
