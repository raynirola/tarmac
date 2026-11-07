// Connecting the GitHub App's installations to workspaces. An admin installs the app
// from the dashboard (/github/install). GitHub returns to the setup URL
// (/github/setup?installation_id=...). Anyone can type an installation ID into that
// URL, so the platform has them authorize with GitHub and checks they administer the
// account it's on (it's theirs, or they own the organization) before connecting it.
// Seeing an installation isn't enough: anyone who can read one of an organization's
// repositories can. An installation is in one workspace at a time; the account's admin
// can move it to another by connecting it there. An installation removed on GitHub is
// forgotten, with its services' repository links.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// pageGitHubInstall sends an admin to install the app; GitHub comes back to /github/setup.
func (s *server) pageGitHubInstall(w http.ResponseWriter, r *http.Request) {
	if !s.needGitHub(w) {
		return
	}
	if err := need(r.Context(), roleAdmin); err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("%s/apps/%s/installations/new", s.github.web, s.github.slug), http.StatusSeeOther)
}

// pageGitHubSetup is where GitHub returns after installing or configuring the app.
func (s *server) pageGitHubSetup(w http.ResponseWriter, r *http.Request) {
	if !s.needGitHub(w) {
		return
	}
	id, err := strconv.ParseInt(r.URL.Query().Get("installation_id"), 10, 64)
	if err != nil {
		pageErr(w, badRequestf("GitHub didn't say which installation; connect again from the workspace page"))
		return
	}
	if err := need(r.Context(), roleAdmin); err != nil {
		pageErr(w, err)
		return
	}
	p, _ := principalFrom(r.Context())
	s.startOAuth(w, r, oauthState{purpose: "connect", userID: p.User.ID, workspaceID: p.Workspace.ID, installation: id})
}

// installCallback handles an install that came back with an authorization code but no
// state. It proves the authorizing GitHub user administers the installation's account
// (adminInstallation), then asks a workspace admin to confirm with a click, so a link
// to this URL can't connect someone else's installation behind their back. It never
// links GitHub accounts for sign-in.
func (s *server) installCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.URL.Query().Get("installation_id"), 10, 64)
	if err != nil {
		pageErr(w, badRequestf("GitHub sent a bad installation ID"))
		return
	}
	token, err := s.github.exchangeCode(ctx, r.URL.Query().Get("code"), s.githubRedirectURI())
	if err != nil {
		pageErr(w, err)
		return
	}
	in, err := s.github.adminInstallation(ctx, token, id)
	if err != nil {
		pageErr(w, err)
		return
	}
	nonce, _ := newSecret("")
	s.oauthStates.Store(nonce, oauthState{purpose: "confirm", installation: in.ID, account: in.Account.Login, accountType: in.Account.Type,
		expires: time.Now().Add(30 * time.Minute)})
	http.Redirect(w, r, "/github/connect/"+nonce, http.StatusSeeOther)
}

// pendingInstall is the installation awaiting confirmation under nonce, if it hasn't
// expired.
func (s *server) pendingInstall(nonce string) (oauthState, bool) {
	v, _ := s.oauthStates.Load(nonce)
	st, ok := v.(oauthState)
	return st, ok && st.purpose == "confirm" && time.Now().Before(st.expires)
}

// pageConfirmInstall asks to connect an installation to the current workspace.
func (s *server) pageConfirmInstall(w http.ResponseWriter, r *http.Request) {
	st, ok := s.pendingInstall(r.PathValue("nonce"))
	if !ok {
		pageErr(w, notFoundf("this GitHub connection expired; connect again from the workspace page"))
		return
	}
	p, _ := principalFrom(r.Context())
	s.render(w, r, confirmInstallPage, map[string]any{"Title": "Connect GitHub", "Nonce": r.PathValue("nonce"), "Account": st.account,
		"AccountType": strings.ToLower(st.accountType), "App": s.github.slug, "Workspace": p.Workspace.Name, "IsAdmin": p.Role >= roleAdmin})
}

// actionConfirmInstall connects a pending installation to the current workspace, for
// its admins.
func (s *server) actionConfirmInstall(w http.ResponseWriter, r *http.Request) {
	nonce := r.PathValue("nonce")
	st, ok := s.pendingInstall(nonce)
	if !ok {
		pageErr(w, notFoundf("this GitHub connection expired; connect again from the workspace page"))
		return
	}
	if err := need(r.Context(), roleAdmin); err != nil {
		pageErr(w, err)
		return
	}
	p, _ := principalFrom(r.Context())
	err := s.saveInstallation(r.Context(), ghInstallation{ID: st.installation, Account: ghAccount{Login: st.account, Type: st.accountType}}, p.Workspace.ID, p.User.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	s.oauthStates.Delete(nonce)
	auditNote(r.Context(), "account", st.account)
	auditNote(r.Context(), "installation", st.installation)
	http.Redirect(w, r, "/workspace#github", http.StatusSeeOther)
}

// confirmInstallPage asks to connect an installation to the current workspace.
var confirmInstallPage = page(`{{define "content"}}<div class="auth">
<h1>Connect GitHub</h1>
<p>Connect the <strong>{{.App}}</strong> app on the GitHub {{.AccountType}} <strong>{{.Account}}</strong> to the <strong>{{.Workspace}}</strong> workspace?</p>
<p class="muted">Its repositories can then be deployed by this workspace's services. If another workspace has it connected, it moves here. To use another workspace, switch to it first (top right).</p>
{{if .IsAdmin}}<form method="post" action="/github/connect/{{.Nonce}}"><button class="primary">Connect to {{.Workspace}}</button></form>
{{else}}<p class="err">Connecting GitHub needs the admin role in {{.Workspace}}.</p>{{end}}
<p class="muted"><a href="/workspace">Cancel</a></p>
</div>{{end}}`)

// connectInstallation attaches an installation the user can see to the workspace.
func (s *server) connectInstallation(ctx context.Context, token string, u User, st oauthState) (ghInstallation, error) {
	var role string
	if err := s.db.QueryRow(ctx, `SELECT role FROM memberships WHERE workspace_id = $1 AND user_id = $2`, st.workspaceID, u.ID).Scan(&role); err != nil ||
		roleNames[role] < roleAdmin {
		return ghInstallation{}, &apiError{http.StatusForbidden, "connecting GitHub needs the admin role in the workspace"}
	}
	in, err := s.github.adminInstallation(ctx, token, st.installation)
	if err != nil {
		return in, err
	}
	return in, s.saveInstallation(ctx, in, st.workspaceID, u.ID)
}

// saveInstallation connects an installation to a workspace. It can only be in one, and
// callers have checked that the person connecting it administers its GitHub account
// (adminInstallation), so it moves here from any other workspace, taking that
// workspace's repository links with it.
func (s *server) saveInstallation(ctx context.Context, in ghInstallation, wsID, userID string) error {
	var moved []string // the workspaces it was taken from
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `DELETE FROM github_installations WHERE id = $1 AND workspace_id <> $2 RETURNING workspace_id`, in.ID, wsID)
		if err != nil {
			return err
		}
		if moved, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO github_installations (id, workspace_id, account, account_type, connected_by) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (id) DO UPDATE SET account = EXCLUDED.account, account_type = EXCLUDED.account_type
			WHERE github_installations.workspace_id = EXCLUDED.workspace_id`,
			in.ID, wsID, in.Account.Login, in.Account.Type, userID)
		if err == nil && tag.RowsAffected() == 0 { // connected elsewhere meanwhile
			err = conflictf("the app's installation on %s is connected to another workspace; try again", in.Account.Login)
		}
		return err
	})
	if err != nil {
		return err
	}
	for _, ws := range moved {
		s.auditSystem(ws, "github.moved", in.Account.Login, map[string]any{"installation": in.ID})
	}
	return nil
}

// Installation is an installation of the app connected to a workspace.
type Installation struct {
	ID          int64     `json:"id"`
	Account     string    `json:"account"`
	AccountType string    `json:"account_type"`
	CreatedAt   time.Time `json:"created_at"`
	SettingsURL string    `json:"settings_url"`
}

// installations lists the workspace's connected installations, oldest first.
func (s *server) installations(ctx context.Context, wsID string) ([]Installation, error) {
	rows, err := s.db.Query(ctx, `SELECT id, account, account_type, created_at FROM github_installations WHERE workspace_id = $1 ORDER BY created_at`, wsID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Installation, error) {
		var in Installation
		err := row.Scan(&in.ID, &in.Account, &in.AccountType, &in.CreatedAt)
		in.SettingsURL = fmt.Sprintf("https://github.com/settings/installations/%d", in.ID)
		if in.AccountType == "Organization" {
			in.SettingsURL = fmt.Sprintf("https://github.com/organizations/%s/settings/installations/%d", in.Account, in.ID)
		}
		return in, err
	})
}

// disconnectInstallation disconnects installation id from the current workspace, for
// admins; its services' repository links go with it.
func (s *server) disconnectInstallation(ctx context.Context, id int64) error {
	if err := need(ctx, roleAdmin); err != nil {
		return err
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM github_installations WHERE id = $1 AND workspace_id = $2`, id, wsFrom(ctx))
	if err == nil && tag.RowsAffected() == 0 {
		err = notFoundf("no GitHub installation %d in this workspace", id)
	}
	return err
}

// handleDisconnectInstallation disconnects the installation in the path.
func (s *server) handleDisconnectInstallation(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.disconnectInstallation(r.Context(), id); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// onInstallation forgets installations removed on GitHub; their links go with them.
func (s *server) onInstallation(ctx context.Context, body []byte) error {
	var ev struct {
		Action       string         `json:"action"`
		Installation ghInstallation `json:"installation"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return err
	}
	if ev.Action != "deleted" {
		return nil
	}
	var ws string
	err := s.db.QueryRow(ctx, `DELETE FROM github_installations WHERE id = $1 RETURNING workspace_id`, ev.Installation.ID).Scan(&ws)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err == nil {
		s.auditSystem(ws, "github.uninstalled", ev.Installation.Account.Login, nil)
	}
	return err
}
