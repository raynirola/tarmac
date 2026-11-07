// Tests for who may connect the GitHub App's installations (github_install.go) and for
// what pull request previews copy from their environment (github_preview.go).

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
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

// TestConfirmableBy checks that a pending installation can be confirmed only by the user
// it's waiting on, in its workspace, before it expires.
func TestConfirmableBy(t *testing.T) {
	now := time.Now()
	pending := oauthState{purpose: "confirm", userID: "u1", workspaceID: "ws1", installation: 2, expires: now.Add(time.Minute)}
	anywhere := pending
	anywhere.workspaceID = ""
	expired := pending
	expired.expires = now.Add(-time.Second)
	flow := pending
	flow.purpose = "connect"
	unbound := pending
	unbound.userID = ""
	for name, tc := range map[string]struct {
		st         oauthState
		user, ws   string
		wantStatus int // 0: allowed
	}{
		"the user who started it":      {st: pending, user: "u1", ws: "ws1"},
		"another user":                 {st: pending, user: "u2", ws: "ws1", wantStatus: http.StatusNotFound},
		"another workspace":            {st: pending, user: "u1", ws: "ws2", wantStatus: http.StatusConflict},
		"started without a workspace":  {st: anywhere, user: "u1", ws: "ws2"},
		"expired":                      {st: expired, user: "u1", ws: "ws1", wantStatus: http.StatusNotFound},
		"an OAuth flow, not a confirm": {st: flow, user: "u1", ws: "ws1", wantStatus: http.StatusNotFound},
		"bound to nobody":              {st: unbound, user: "", ws: "ws1", wantStatus: http.StatusNotFound},
		"nothing pending":              {st: oauthState{}, user: "u1", ws: "ws1", wantStatus: http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.st.confirmableBy(tc.user, tc.ws, now)
			if tc.wantStatus == 0 {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			var ae *apiError
			if !errors.As(err, &ae) || ae.status != tc.wantStatus {
				t.Fatalf("got %v; want status %d", err, tc.wantStatus)
			}
		})
	}
}

// TestTakePendingInstall checks that a confirmation nonce works once, for its own user,
// and that someone else trying it doesn't use it up.
func TestTakePendingInstall(t *testing.T) {
	s := &server{}
	s.oauthStates.Store("nonce", oauthState{purpose: "confirm", userID: "u1", installation: 2, expires: time.Now().Add(confirmTTL)})
	owner := principal{User: User{ID: "u1"}, Workspace: Workspace{ID: "ws1"}}
	other := principal{User: User{ID: "u2"}, Workspace: Workspace{ID: "ws1"}}
	if _, err := s.takePendingInstall("nonce", other); err == nil {
		t.Fatal("another user confirmed the installation")
	}
	st, err := s.takePendingInstall("nonce", owner)
	if err != nil || st.installation != 2 {
		t.Fatalf("got %+v, %v; want installation 2", st, err)
	}
	if _, err := s.takePendingInstall("nonce", owner); err == nil {
		t.Fatal("the nonce confirmed twice")
	}
}

// TestRepoUsable checks that an installation no admin has confirmed reaches public
// repositories only.
func TestRepoUsable(t *testing.T) {
	public, private := ghRepo{FullName: "acme/site"}, ghRepo{FullName: "acme/billing", Private: true}
	if repoUsable(false, public) != nil || repoUsable(true, private) != nil || repoUsable(true, public) != nil {
		t.Error("a usable repository was refused")
	}
	var ae *apiError
	if err := repoUsable(false, private); !errors.As(err, &ae) || ae.status != http.StatusForbidden {
		t.Errorf("private repository through an unconfirmed installation: got %v; want forbidden", err)
	}
	if got := usableRepos([]ghRepo{public, private}, false); len(got) != 1 || got[0].FullName != "acme/site" {
		t.Errorf("unconfirmed: got %v; want only acme/site", got)
	}
	if got := usableRepos([]ghRepo{public, private}, true); len(got) != 2 {
		t.Errorf("confirmed: got %v; want both", got)
	}
}

// TestCopiedSecrets checks that only a preview's secrets its base has as secrets too are
// taken for copies.
func TestCopiedSecrets(t *testing.T) {
	got := copiedSecrets(map[string]bool{"STRIPE_KEY": true, "DB_PASSWORD": true, "UNUSED": true},
		map[string]bool{"STRIPE_KEY": true, "DB_PASSWORD": true, "PREVIEW_ONLY": true})
	if !slices.Equal(got, []string{"DB_PASSWORD", "STRIPE_KEY"}) {
		t.Fatalf("got %v", got)
	}
	if got := copiedSecrets(map[string]bool{}, map[string]bool{"PREVIEW_ONLY": true}); len(got) != 0 {
		t.Fatalf("got %v; want nothing", got)
	}
}
