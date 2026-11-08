// Connecting the GitHub App's installations to workspaces. An admin installs the app
// from the dashboard (/github/install). GitHub returns to the setup URL
// (/github/setup?installation_id=...). Anyone can type an installation ID into that
// URL, so the platform has them authorize with GitHub and checks they administer the
// account it's on (it's theirs, or they own the organization) before connecting it.
// Seeing an installation isn't enough: anyone who can read one of an organization's
// repositories can. An installation is in one workspace at a time; the account's admin
// can move it to another by connecting it there. An installation removed on GitHub is
// forgotten, with its services' repository links.
//
// Every GET in these flows only reads and verifies: connecting or moving an
// installation waits for the admin to confirm on a page of ours, with a POST (which
// the dashboard refuses from other sites). What they confirm is held under a nonce that
// only they can use, once, for a few minutes.
//
// Installations connected before admins were checked are marked unconfirmed. They
// still deploy public repositories, but not private ones, until an admin of the GitHub
// account connects them again.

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

// confirmTTL is how long a verified installation waits for its admin to confirm it.
const confirmTTL = 10 * time.Minute

// errConnectionExpired is what a confirmation that's gone, used, or someone else's
// says; it doesn't tell those apart.
var errConnectionExpired = notFoundf("this GitHub connection expired; connect again from the workspace page")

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

// pageGitHubSetup is where GitHub returns after installing or configuring the app, and
// where an admin goes to confirm an installation again. It only starts authorizing
// with GitHub; connecting waits for a confirmation (finishGitHubConnect).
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
// (adminInstallation), then asks whoever is signed in to tarmac to confirm with a
// click; the confirmation is theirs alone. It never links GitHub accounts for sign-in.
func (s *server) installCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.URL.Query().Get("installation_id"), 10, 64)
	if err != nil {
		pageErr(w, badRequestf("GitHub sent a bad installation ID"))
		return
	}
	u, err := s.publicUser(r, true)
	if err != nil {
		pageErr(w, &apiError{http.StatusForbidden, "sign in first, then connect GitHub from the workspace page"})
		return
	}
	token, err := s.github.exchangeCode(ctx, r.URL.Query().Get("code"), s.githubInstallRedirect())
	if err != nil {
		pageErr(w, err)
		return
	}
	in, err := s.github.adminInstallation(ctx, token, id)
	if err != nil {
		pageErr(w, err)
		return
	}
	s.awaitConfirmation(w, r, in, u.ID, "")
}

// awaitConfirmation holds installation in, verified as administered by the GitHub user
// who authorized, for tarmac user userID alone to confirm connecting it to workspace wsID
// (empty: the workspace they're in when they confirm), and sends them to confirm it.
func (s *server) awaitConfirmation(w http.ResponseWriter, r *http.Request, in ghInstallation, userID, wsID string) {
	nonce, _ := newSecret("")
	s.oauthStates.Store(nonce, oauthState{purpose: "confirm", userID: userID, workspaceID: wsID, installation: in.ID,
		account: in.Account.Login, accountType: in.Account.Type, expires: time.Now().Add(confirmTTL)})
	http.Redirect(w, r, "/github/connect/"+nonce, http.StatusSeeOther)
}

// confirmableBy fails unless st is an installation awaiting confirmation by user userID,
// in workspace wsID, and hasn't expired by now.
func (st oauthState) confirmableBy(userID, wsID string, now time.Time) error {
	if st.purpose != "confirm" || st.userID == "" || st.userID != userID || !now.Before(st.expires) {
		return errConnectionExpired
	}
	if st.workspaceID != "" && st.workspaceID != wsID {
		return conflictf("this GitHub connection was started in another workspace; switch back to it (top right) and reload this page")
	}
	return nil
}

// pendingInstall is the installation awaiting p's confirmation under nonce.
func (s *server) pendingInstall(nonce string, p principal) (oauthState, error) {
	v, _ := s.oauthStates.Load(nonce)
	st, _ := v.(oauthState)
	return st, st.confirmableBy(p.User.ID, p.Workspace.ID, time.Now())
}

// takePendingInstall is pendingInstall, used up: a nonce confirms once.
func (s *server) takePendingInstall(nonce string, p principal) (oauthState, error) {
	st, err := s.pendingInstall(nonce, p)
	if err == nil && !s.oauthStates.CompareAndDelete(nonce, st) {
		err = errConnectionExpired // confirmed meanwhile
	}
	return st, err
}

// pageConfirmInstall asks to connect an installation to the current workspace, saying
// if that moves it from another one.
func (s *server) pageConfirmInstall(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	st, err := s.pendingInstall(r.PathValue("nonce"), p)
	if err != nil {
		pageErr(w, err)
		return
	}
	var ws string
	var confirmed bool
	err = s.db.QueryRow(r.Context(), `SELECT workspace_id, confirmed_by_admin FROM github_installations WHERE id = $1`, st.installation).Scan(&ws, &confirmed)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		pageErr(w, err)
		return
	}
	s.render(w, r, confirmInstallPage, map[string]any{"Title": "Connect GitHub", "Nonce": r.PathValue("nonce"), "Account": st.account,
		"AccountType": strings.ToLower(st.accountType), "App": s.github.slug, "Workspace": p.Workspace.Name, "IsAdmin": p.Role >= roleAdmin,
		"Elsewhere": ws != "" && ws != p.Workspace.ID, "Again": ws == p.Workspace.ID && !confirmed})
}

// actionConfirmInstall connects a pending installation to the current workspace, for
// the admin it's waiting on; the confirmation is used up.
func (s *server) actionConfirmInstall(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleAdmin); err != nil {
		pageErr(w, err)
		return
	}
	p, _ := principalFrom(r.Context())
	st, err := s.takePendingInstall(r.PathValue("nonce"), p)
	if err != nil {
		pageErr(w, err)
		return
	}
	err = s.saveInstallation(r.Context(), ghInstallation{ID: st.installation, Account: ghAccount{Login: st.account, Type: st.accountType}}, p.Workspace.ID, p.User.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	auditNote(r.Context(), "account", st.account)
	auditNote(r.Context(), "installation", st.installation)
	http.Redirect(w, r, "/workspace#github", http.StatusSeeOther)
}

// confirmInstallPage asks to connect an installation to the current workspace.
var confirmInstallPage = page(`{{define "content"}}<div class="auth">
<h1>Connect GitHub</h1>
<p>Connect the <strong>{{.App}}</strong> app on the GitHub {{.AccountType}} <strong>{{.Account}}</strong> to the <strong>{{.Workspace}}</strong> workspace?</p>
{{if .Elsewhere}}<p class="err">It's connected to another workspace now. Connecting it here disconnects it there, and that workspace's services stop deploying from its repositories.</p>
{{else if .Again}}<p class="muted">It's connected here already. Confirming lets this workspace deploy its private repositories.</p>{{end}}
<p class="muted">Its repositories can then be deployed by this workspace's services. To use another workspace, switch to it first (top right).</p>
{{if .IsAdmin}}<form method="post" action="/github/connect/{{.Nonce}}"><button class="primary">Connect to {{.Workspace}}</button></form>
{{else}}<p class="err">Connecting GitHub needs the admin role in {{.Workspace}}.</p>{{end}}
<p class="muted"><a href="/workspace">Cancel</a></p>
</div>{{end}}`)

// verifyInstallation checks that u is an admin of st's workspace and that the GitHub
// user token belongs to an admin of the installation's account. It connects nothing.
func (s *server) verifyInstallation(ctx context.Context, token string, u User, st oauthState) (ghInstallation, error) {
	var role string
	if err := s.db.QueryRow(ctx, `SELECT role FROM memberships WHERE workspace_id = $1 AND user_id = $2`, st.workspaceID, u.ID).Scan(&role); err != nil ||
		roleNames[role] < roleAdmin {
		return ghInstallation{}, &apiError{http.StatusForbidden, "connecting GitHub needs the admin role in the workspace"}
	}
	return s.github.adminInstallation(ctx, token, st.installation)
}

// saveInstallation connects an installation to a workspace, confirmed by an admin of its
// GitHub account. It can only be in one, and callers have checked that the person
// connecting it administers its GitHub account (adminInstallation) and confirmed it, so
// it moves here from any other workspace, taking that workspace's repository links with
// it.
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
		tag, err := tx.Exec(ctx, `INSERT INTO github_installations (id, workspace_id, account, account_type, connected_by, confirmed_by_admin)
			VALUES ($1, $2, $3, $4, $5, true)
			ON CONFLICT (id) DO UPDATE SET account = EXCLUDED.account, account_type = EXCLUDED.account_type,
				connected_by = EXCLUDED.connected_by, confirmed_by_admin = true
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

// Installation is an installation of the app connected to a workspace. Until an admin
// of its GitHub account has confirmed it (Confirmed), it can't be used for private
// repositories.
type Installation struct {
	ID          int64     `json:"id"`
	Account     string    `json:"account"`
	AccountType string    `json:"account_type"`
	Confirmed   bool      `json:"confirmed"`
	CreatedAt   time.Time `json:"created_at"`
	SettingsURL string    `json:"settings_url"`
}

// installations lists the workspace's connected installations, oldest first.
func (s *server) installations(ctx context.Context, wsID string) ([]Installation, error) {
	rows, err := s.db.Query(ctx, `SELECT id, account, account_type, confirmed_by_admin, created_at FROM github_installations
		WHERE workspace_id = $1 ORDER BY created_at`, wsID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Installation, error) {
		var in Installation
		err := row.Scan(&in.ID, &in.Account, &in.AccountType, &in.Confirmed, &in.CreatedAt)
		in.SettingsURL = fmt.Sprintf("https://github.com/settings/installations/%d", in.ID)
		if in.AccountType == "Organization" {
			in.SettingsURL = fmt.Sprintf("https://github.com/organizations/%s/settings/installations/%d", in.Account, in.ID)
		}
		return in, err
	})
}

// installationConfirmed reports whether an admin of installation id's GitHub account
// confirmed its connection; false if it isn't connected at all.
func (s *server) installationConfirmed(ctx context.Context, id int64) (bool, error) {
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT confirmed_by_admin FROM github_installations WHERE id = $1`, id).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return ok, err
}

// repoUsable fails if repo is private and the installation it's reached through hasn't
// been confirmed by an admin of its GitHub account.
func repoUsable(confirmed bool, repo ghRepo) error {
	if confirmed || !repo.Private {
		return nil
	}
	return &apiError{http.StatusForbidden, fmt.Sprintf("%s is private, and an admin of its GitHub account has to confirm the connection first: "+
		"they can reconnect it from the workspace page", repo.FullName)}
}

// usableRepos is repos less the private ones, unless confirmed (repoUsable).
func usableRepos(repos []ghRepo, confirmed bool) []ghRepo {
	out := make([]ghRepo, 0, len(repos))
	for _, r := range repos {
		if repoUsable(confirmed, r) == nil {
			out = append(out, r)
		}
	}
	return out
}

// checkRepoUse fails unless installation inst may be used for repository fullName: it's
// been confirmed by an admin of its GitHub account, or the repository is public.
func (s *server) checkRepoUse(ctx context.Context, inst int64, fullName string) error {
	confirmed, err := s.installationConfirmed(ctx, inst)
	if err != nil || confirmed {
		return err
	}
	repo, err := s.github.repo(ctx, inst, fullName)
	if err != nil {
		return err
	}
	return repoUsable(false, repo)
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
