package main

// GitHub sign-in, connecting the app's installations to workspaces, and linking services
// to repositories.
//
// Connecting: an admin installs the app from the dashboard (/github/install). GitHub
// returns to the setup URL (/github/setup?installation_id=...). Anyone can type an
// installation ID into that URL, so the platform has them authorize with GitHub and
// checks the installation is one they can see before connecting it.
//
// Signing in: a GitHub account linked to a tarmac account signs into it. Otherwise one
// whose verified primary email matches an account is linked to it, and otherwise a new
// account (without a password) is made, joining any workspaces that invited that email.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const oauthStateCookie = "tarmac_github_state"

// oauthState is an OAuth flow in progress, kept server-side so it can't be tampered with.
type oauthState struct {
	purpose      string // login, connect, or confirm (an installation awaiting a click)
	userID       string // connect: who started it
	workspaceID  string // connect: where the installation goes
	installation int64  // connect, confirm
	account      string // confirm: who the installation is on
	accountType  string
	next         string // login: where to go after
	expires      time.Time
}

func (s *server) githubRedirectURI() string { return s.dashboardURL + "/github/callback" }

// startOAuth sends the browser to GitHub to authorize, remembering why.
func (s *server) startOAuth(w http.ResponseWriter, r *http.Request, st oauthState) {
	nonce, _ := newSecret("")
	st.expires = time.Now().Add(10 * time.Minute)
	s.oauthStates.Store(nonce, st)
	http.SetCookie(w, &http.Cookie{Name: oauthStateCookie, Value: nonce, Path: "/github", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: r.TLS != nil, MaxAge: 600})
	http.Redirect(w, r, s.github.authorizeURL(s.githubRedirectURI(), nonce), http.StatusSeeOther)
}

// takeOAuthState returns the flow a callback belongs to, once.
func (s *server) takeOAuthState(r *http.Request) (oauthState, error) {
	nonce := r.URL.Query().Get("state")
	c, err := r.Cookie(oauthStateCookie)
	if nonce == "" || err != nil || c.Value != nonce {
		return oauthState{}, badRequestf("this GitHub sign-in didn't start here, or took too long; try again")
	}
	v, _ := s.oauthStates.Load(nonce)
	st, ok := v.(oauthState)
	if !ok || st.purpose == "confirm" || time.Now().After(st.expires) {
		return oauthState{}, badRequestf("this GitHub sign-in expired; try again")
	}
	s.oauthStates.Delete(nonce)
	return st, nil
}

func (s *server) needGitHub(w http.ResponseWriter) bool {
	if s.github == nil {
		pageErr(w, notFoundf("GitHub isn't configured on this platform (GITHUB_APP_ID and friends)"))
		return false
	}
	return true
}

// pageGitHubLogin starts "Sign in with GitHub".
func (s *server) pageGitHubLogin(w http.ResponseWriter, r *http.Request) {
	if s.needGitHub(w) {
		s.startOAuth(w, r, oauthState{purpose: "login", next: safeNext(r.URL.Query().Get("next"))})
	}
}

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

// pageGitHubCallback finishes an OAuth flow.
func (s *server) pageGitHubCallback(w http.ResponseWriter, r *http.Request) {
	if !s.needGitHub(w) {
		return
	}
	// With "Request user authorization during installation" on, GitHub comes straight
	// here after an install, with no state of ours.
	if r.URL.Query().Get("state") == "" && r.URL.Query().Get("installation_id") != "" && r.URL.Query().Get("code") != "" {
		s.installCallback(w, r)
		return
	}
	st, err := s.takeOAuthState(r)
	if err != nil {
		pageErr(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: oauthStateCookie, Value: "", Path: "/github", MaxAge: -1})
	if e := r.URL.Query().Get("error"); e != "" {
		pageErr(w, badRequestf("GitHub didn't authorize: %s", strings.ReplaceAll(e, "_", " ")))
		return
	}
	ctx := r.Context()
	token, err := s.github.exchangeCode(ctx, r.URL.Query().Get("code"), s.githubRedirectURI())
	if err != nil {
		pageErr(w, err)
		return
	}
	gu, err := s.github.user(ctx, token)
	if err != nil {
		pageErr(w, err)
		return
	}
	current, _, _, cerr := s.userForRequest(r)
	signedIn := cerr == nil

	switch st.purpose {
	case "login":
		var cur *User
		if signedIn {
			cur = &current
		}
		u, err := s.githubSignIn(ctx, gu, cur)
		if err != nil {
			s.auditAs(r, User{Email: gu.Email}, "", "account.login", "github:"+gu.Login, http.StatusForbidden, map[string]any{"error": err.Error()})
			pageErr(w, err)
			return
		}
		if !signedIn {
			if err := s.startSession(w, r, u); err != nil {
				pageErr(w, err)
				return
			}
		}
		s.auditAs(r, u, "", "account.login", u.Email, http.StatusOK, map[string]any{"via": "github", "github": gu.Login})
		http.Redirect(w, r, st.next, http.StatusSeeOther)

	case "connect":
		if !signedIn || current.ID != st.userID {
			pageErr(w, &apiError{http.StatusForbidden, "sign in as the person who started connecting GitHub"})
			return
		}
		in, err := s.connectInstallation(ctx, token, current, st)
		if err != nil {
			s.auditAs(r, current, st.workspaceID, "github.connect", strconv.FormatInt(st.installation, 10), http.StatusForbidden, map[string]any{"error": err.Error()})
			pageErr(w, err)
			return
		}
		s.linkIdentity(ctx, current.ID, gu) // best effort: they can sign in with GitHub next time
		s.auditAs(r, current, st.workspaceID, "github.connect", in.Account.Login, http.StatusOK, map[string]any{"installation": in.ID})
		var slug string
		s.db.QueryRow(ctx, `SELECT slug FROM workspaces WHERE id = $1`, st.workspaceID).Scan(&slug)
		setWorkspaceCookie(w, slug)
		http.Redirect(w, r, "/workspace#github", http.StatusSeeOther)

	default:
		pageErr(w, badRequestf("unknown GitHub flow"))
	}
}

// installCallback handles an install that came back with an authorization code but no
// state. It proves the authorizing GitHub user can see the installation, then asks a
// workspace admin to confirm with a click, so a link to this URL can't connect someone
// else's installation behind their back. It never links GitHub accounts for sign-in.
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
	in, ok, err := s.github.userInstallation(ctx, token, id)
	if err != nil {
		pageErr(w, err)
		return
	}
	if !ok {
		pageErr(w, &apiError{http.StatusForbidden, "your GitHub account can't access that installation of the app"})
		return
	}
	nonce, _ := newSecret("")
	s.oauthStates.Store(nonce, oauthState{purpose: "confirm", installation: in.ID, account: in.Account.Login, accountType: in.Account.Type,
		expires: time.Now().Add(30 * time.Minute)})
	http.Redirect(w, r, "/github/connect/"+nonce, http.StatusSeeOther)
}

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
	err := s.saveInstallation(r.Context(), ghInstallation{ID: st.installation, Account: ghAccount{st.account, st.accountType}}, p.Workspace.ID, p.User.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	s.oauthStates.Delete(nonce)
	auditNote(r.Context(), "account", st.account)
	auditNote(r.Context(), "installation", st.installation)
	http.Redirect(w, r, "/workspace#github", http.StatusSeeOther)
}

var confirmInstallPage = page(`{{define "content"}}<div class="auth">
<h1>Connect GitHub</h1>
<p>Connect the <strong>{{.App}}</strong> app on the GitHub {{.AccountType}} <strong>{{.Account}}</strong> to the <strong>{{.Workspace}}</strong> workspace?</p>
<p class="muted">Its repositories can then be deployed by this workspace's services. To use another workspace, switch to it first (top right).</p>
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
	in, ok, err := s.github.userInstallation(ctx, token, st.installation)
	if err != nil {
		return in, err
	}
	if !ok {
		return in, &apiError{http.StatusForbidden, "your GitHub account can't access that installation of the app"}
	}
	return in, s.saveInstallation(ctx, in, st.workspaceID, u.ID)
}

// saveInstallation connects an installation to a workspace; it can only be in one.
func (s *server) saveInstallation(ctx context.Context, in ghInstallation, wsID, userID string) error {
	tag, err := s.db.Exec(ctx, `INSERT INTO github_installations (id, workspace_id, account, account_type, connected_by) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (id) DO UPDATE SET account = EXCLUDED.account WHERE github_installations.workspace_id = EXCLUDED.workspace_id`,
		in.ID, wsID, in.Account.Login, in.Account.Type, userID)
	if err == nil && tag.RowsAffected() == 0 {
		err = conflictf("the app's installation on %s is connected to another workspace; disconnect it there first", in.Account.Login)
	}
	return err
}

func (s *server) linkIdentity(ctx context.Context, userID string, gu ghUser) error {
	_, err := s.db.Exec(ctx, `INSERT INTO user_identities (provider, subject, user_id, login) VALUES ('github', $1, $2, $3)
		ON CONFLICT (provider, subject) DO UPDATE SET login = EXCLUDED.login WHERE user_identities.user_id = EXCLUDED.user_id`,
		strconv.FormatInt(gu.ID, 10), userID, gu.Login)
	return err
}

// githubSignIn finds or makes the account for a GitHub user. current is who's already
// signed in, if anyone: their account gets the GitHub account linked.
func (s *server) githubSignIn(ctx context.Context, gu ghUser, current *User) (User, error) {
	var u User
	err := s.db.QueryRow(ctx, `SELECT u.id, u.email, u.name, u.created_at FROM user_identities i JOIN users u ON u.id = i.user_id
		WHERE i.provider = 'github' AND i.subject = $1`, strconv.FormatInt(gu.ID, 10)).Scan(&u.ID, &u.Email, &u.Name, &u.CreatedAt)
	switch {
	case err == nil:
		if current != nil && current.ID != u.ID {
			return u, conflictf("GitHub account %s is linked to another tarmac account", gu.Login)
		}
		return u, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return u, err
	case current != nil:
		if err := s.linkIdentity(ctx, current.ID, gu); err != nil {
			if uniqueViolation(err, "user_identities_provider_user_id_key") {
				return u, conflictf("your tarmac account is already linked to another GitHub account")
			}
			return u, err
		}
		return *current, nil
	case gu.Email == "" || !validEmail(gu.Email):
		return u, badRequestf("your GitHub account has no verified primary email, which tarmac needs")
	}

	// An account with that email: link it.
	err = s.db.QueryRow(ctx, `SELECT id, email, name, created_at FROM users WHERE email = $1`, gu.Email).Scan(&u.ID, &u.Email, &u.Name, &u.CreatedAt)
	if err == nil {
		return u, s.linkIdentity(ctx, u.ID, gu)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return u, err
	}

	// A new account.
	var users, invites int
	if err := s.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM users),
		(SELECT count(*) FROM invitations WHERE email = $1 AND accepted_at IS NULL AND expires_at > now())`, gu.Email).Scan(&users, &invites); err != nil {
		return u, err
	}
	if users > 0 && invites == 0 && os.Getenv("TARMAC_SIGNUP") == "invite" {
		return u, &apiError{http.StatusForbidden, "signups are by invitation only, and " + gu.Email + " has no invitation"}
	}
	name := gu.Name
	if name == "" {
		name = gu.Login
	}
	if u, err = s.createUser(ctx, gu.Email, name, ""); err != nil {
		return u, err
	}
	if err := s.linkIdentity(ctx, u.ID, gu); err != nil {
		return u, err
	}
	if invites > 0 {
		err = s.acceptInvitationsFor(ctx, u)
	} else {
		err = s.placeNewUser(ctx, u, users == 0, "")
	}
	s.writeAudit(nil, u, "", "dashboard", "account.signup", u.Email, http.StatusCreated, map[string]any{"via": "github", "github": gu.Login})
	return u, err
}

// acceptInvitationsFor accepts every pending invitation to the user's (verified) email.
func (s *server) acceptInvitationsFor(ctx context.Context, u User) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO memberships (workspace_id, user_id, role)
			SELECT workspace_id, $2, role FROM invitations WHERE email = $1 AND accepted_at IS NULL AND expires_at > now()
			ON CONFLICT (workspace_id, user_id) DO NOTHING`, u.Email, u.ID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE invitations SET accepted_at = now() WHERE email = $1 AND accepted_at IS NULL AND expires_at > now()`, u.Email)
		return err
	})
}

// --- installations and repository links

type Installation struct {
	ID          int64     `json:"id"`
	Account     string    `json:"account"`
	AccountType string    `json:"account_type"`
	CreatedAt   time.Time `json:"created_at"`
	SettingsURL string    `json:"settings_url"`
}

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

// Repo is a repository a workspace can deploy from.
type Repo struct {
	ghRepo
	Installation int64 `json:"installation"`
}

func (s *server) workspaceRepos(ctx context.Context, wsID string) ([]Repo, error) {
	ins, err := s.installations(ctx, wsID)
	if err != nil {
		return nil, err
	}
	var out []Repo
	for _, in := range ins {
		repos, err := s.github.repos(ctx, in.ID)
		if err != nil {
			slog.Warn("listing an installation's repositories", "installation", in.ID, "err", err)
			continue
		}
		for _, r := range repos {
			out = append(out, Repo{r, in.ID})
		}
	}
	return out, nil
}

type linkRequest struct {
	Repo      string `json:"repo"`        // owner/name
	Branch    string `json:"branch"`      // default: the repository's default branch
	Dir       string `json:"dir"`         // build from this subdirectory
	Previews  bool   `json:"previews"`    // pull requests into the branch get preview environments
	WaitForCI bool   `json:"wait_for_ci"` // pushes deploy once the commit's checks pass
	Deploy    *bool  `json:"deploy"`      // deploy the branch's latest commit now (default true)
}

// linkRepo links a service to a repository branch, and deploys its latest commit.
func (s *server) linkRepo(ctx context.Context, svc Service, req linkRequest) (*RepoLink, *Deployment, error) {
	if s.github == nil {
		return nil, nil, notFoundf("GitHub isn't configured on this platform")
	}
	if !runsCode(svc.Type) {
		return nil, nil, badRequestf("%s is a %s; only apps, workers and scheduled jobs deploy from a repository", svc.Name, svc.Type)
	}
	if strings.HasPrefix(svc.env.Name, "pr-") && svc.env.ExpiresAt != nil {
		return nil, nil, badRequestf("%s is a pull request preview; link the environment it was made from", svc.env.Name)
	}
	full := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(req.Repo), "https://github.com/"), ".git")
	if strings.Count(full, "/") != 1 || strings.ContainsAny(full, " ?#") {
		return nil, nil, badRequestf("name the repository as owner/name")
	}
	dir, err := cleanRootDir(req.Dir)
	if err != nil {
		return nil, nil, err
	}
	ins, err := s.installations(ctx, svc.env.project.WorkspaceID)
	if err != nil {
		return nil, nil, err
	}
	if len(ins) == 0 {
		return nil, nil, conflictf("connect GitHub to this workspace first: %s/github/install", s.dashboardURL)
	}
	var repo ghRepo
	var inst int64
	for _, in := range ins {
		if repo, err = s.github.repo(ctx, in.ID, full); err == nil {
			inst = in.ID
			break
		}
	}
	if inst == 0 {
		return nil, nil, notFoundf("none of this workspace's GitHub installations can see %s; add it to the app's repositories on GitHub", full)
	}
	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		branch = repo.DefaultBranch
	}
	head, err := s.github.commit(ctx, inst, repo.FullName, branch)
	if isGitHubStatus(err, http.StatusNotFound) || isGitHubStatus(err, http.StatusUnprocessableEntity) {
		return nil, nil, notFoundf("%s has no branch %s", repo.FullName, branch)
	}
	if err != nil {
		return nil, nil, err
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO service_repos (service_id, installation_id, repo, repo_id, branch, root_dir, previews, wait_for_ci)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT (service_id) DO UPDATE SET installation_id = EXCLUDED.installation_id,
		repo = EXCLUDED.repo, repo_id = EXCLUDED.repo_id, branch = EXCLUDED.branch, root_dir = EXCLUDED.root_dir, previews = EXCLUDED.previews,
		wait_for_ci = EXCLUDED.wait_for_ci`,
		svc.ID, inst, repo.FullName, repo.ID, branch, dir, req.Previews, req.WaitForCI); err != nil {
		return nil, nil, err
	}
	link, err := s.repoLink(ctx, svc.ID)
	if err != nil || (req.Deploy != nil && !*req.Deploy) {
		return link, nil, err
	}
	c := commitOf(head, repo.FullName, branch, inst)
	d, err := s.deployCommit(ctx, svc, c, dir, fmt.Sprintf("linked to %s: deploying %s on %s: %s", repo.FullName, c.Short(), branch, c.Message))
	return link, d, err
}

func commitOf(head ghCommit, repo, branch string, inst int64) GitCommit {
	author := head.Commit.Author.Name
	if head.Author != nil && head.Author.Login != "" {
		author = head.Author.Login
	}
	return GitCommit{Repo: repo, SHA: head.SHA, Branch: branch, Message: firstLine(head.Commit.Message), Author: author, Installation: inst}
}

// deployRef deploys a branch, tag or commit of the service's repository now, e.g. to
// go back to an older commit, or to deploy without pushing.
func (s *server) deployRef(ctx context.Context, svc Service, ref string) (*Deployment, error) {
	link, err := s.repoLink(ctx, svc.ID)
	if err != nil {
		return nil, err
	}
	if link == nil {
		return nil, conflictf("%s isn't linked to a repository; tarmac github link owner/repo first", svc.Name)
	}
	if ref = strings.TrimSpace(ref); ref == "" {
		ref = link.Branch
	}
	head, err := s.github.commit(ctx, link.Installation, link.Repo, ref)
	if isGitHubStatus(err, http.StatusNotFound) || isGitHubStatus(err, http.StatusUnprocessableEntity) {
		return nil, notFoundf("%s has no branch, tag or commit %s", link.Repo, ref)
	}
	if err != nil {
		return nil, err
	}
	branch := ""
	if ref == link.Branch {
		branch = ref
	}
	c := commitOf(head, link.Repo, branch, link.Installation)
	return s.deployCommit(ctx, svc, c, link.RootDir, fmt.Sprintf("deploying %s of %s by request (%s): %s", c.Short(), link.Repo, ref, c.Message))
}

// handleDeployRef deploys {"ref"?} (default: the linked branch's latest commit).
func (s *server) handleDeployRef(w http.ResponseWriter, r *http.Request) {
	var req struct{ Ref string }
	if r.ContentLength > 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, err)
			return
		}
	}
	svc, err := s.pathService(r)
	var d *Deployment
	if err == nil {
		d, err = s.deployRef(context.WithoutCancel(r.Context()), svc, req.Ref)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	auditNote(r.Context(), "ref", req.Ref)
	writeJSON(w, http.StatusCreated, d)
}

func (s *server) unlinkRepo(ctx context.Context, svc Service) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM service_repos WHERE service_id = $1`, svc.ID)
	if err == nil && tag.RowsAffected() == 0 {
		err = notFoundf("%s isn't linked to a repository", svc.Name)
	}
	return err
}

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

// --- API handlers

// handleGitHub describes the workspace's GitHub connection.
func (s *server) handleGitHub(w http.ResponseWriter, r *http.Request) {
	if s.github == nil {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false})
		return
	}
	ins, err := s.installations(r.Context(), wsFrom(r.Context()))
	if err != nil {
		writeErr(w, err)
		return
	}
	links, err := s.workspaceLinks(r.Context(), wsFrom(r.Context()))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"configured": true, "app": s.github.slug, "connect_url": s.dashboardURL + "/github/install",
		"installations": ins, "links": links})
}

type ServiceRepo struct {
	Project     string `json:"project"`
	Environment string `json:"environment"`
	Service     string `json:"service"`
	RepoLink
}

func (s *server) workspaceLinks(ctx context.Context, wsID string) ([]ServiceRepo, error) {
	rows, err := s.db.Query(ctx, `SELECT p.slug, e.slug, s.slug, sr.repo, sr.branch, sr.root_dir, sr.previews, sr.installation_id, sr.created_at
		FROM service_repos sr JOIN services s ON s.id = sr.service_id JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id
		WHERE p.workspace_id = $1 ORDER BY p.slug, e.slug, s.slug`, wsID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ServiceRepo, error) {
		var x ServiceRepo
		return x, row.Scan(&x.Project, &x.Environment, &x.Service, &x.Repo, &x.Branch, &x.RootDir, &x.Previews, &x.Installation, &x.CreatedAt)
	})
}

func (s *server) handleGitHubRepos(w http.ResponseWriter, r *http.Request) {
	if s.github == nil {
		writeErr(w, notFoundf("GitHub isn't configured on this platform"))
		return
	}
	repos, err := s.workspaceRepos(r.Context(), wsFrom(r.Context()))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, repos)
}

func (s *server) handleDisconnectInstallation(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.disconnectInstallation(r.Context(), id); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleLinkRepo links the service to {"repo", "branch"?, "dir"?, "previews"?, "deploy"?}.
func (s *server) handleLinkRepo(w http.ResponseWriter, r *http.Request) {
	var req linkRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	var svc Service
	var err error
	if typ := r.URL.Query().Get("type"); r.URL.Query().Get("create") == "1" { // like uploads: make what's missing
		if typ == "" {
			typ = typeApp
		}
		if typ != typeApp && typ != typeWorker {
			writeErr(w, badRequestf("linking can create apps and workers; create scheduled jobs first"))
			return
		}
		svc, err = s.ensureService(context.WithoutCancel(r.Context()), r.PathValue("project"), r.PathValue("env"), r.PathValue("service"), typ)
	} else {
		svc, err = s.pathService(r)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	link, d, err := s.linkRepo(context.WithoutCancel(r.Context()), svc, req)
	if link != nil {
		auditNote(r.Context(), "repo", link.Repo)
		auditNote(r.Context(), "branch", link.Branch)
	}
	if err != nil && link == nil {
		writeErr(w, err)
		return
	}
	resp := map[string]any{"github": link, "deployment": d}
	if err != nil {
		resp["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) handleUnlinkRepo(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err == nil {
		err = s.unlinkRepo(r.Context(), svc)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// expireOAuthStates forgets sign-ins and connections that were never finished.
func (s *server) expireOAuthStates() {
	s.oauthStates.Range(func(k, v any) bool {
		var expires time.Time
		switch x := v.(type) {
		case oauthState:
			expires = x.expires
		case deviceSession:
			expires = x.expires
		}
		if time.Now().After(expires) {
			s.oauthStates.Delete(k)
		}
		return true
	})
}

// --- signing in from the CLI with GitHub's device flow

type deviceSession struct {
	code    deviceCode
	expires time.Time
	next    time.Time // GitHub's minimum polling interval
}

// handleStartDevice starts a device sign-in. The CLI gets a handle and the code to type
// at GitHub; the device code itself never leaves the server.
func (s *server) handleStartDevice(w http.ResponseWriter, r *http.Request) {
	if s.github == nil {
		writeErr(w, notFoundf("GitHub isn't configured on this platform"))
		return
	}
	dc, err := s.github.startDevice(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	handle, _ := newSecret("tmd_")
	interval := time.Duration(max(dc.Interval, 5)) * time.Second
	s.oauthStates.Store(handle, deviceSession{code: dc, expires: time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second), next: time.Now().Add(interval)})
	writeJSON(w, http.StatusCreated, map[string]any{"handle": handle, "user_code": dc.UserCode, "verification_uri": dc.VerificationURI,
		"expires_in": dc.ExpiresIn, "interval": int(interval.Seconds())})
}

// handlePollDevice takes {"handle", "token_name"?}: 202 while waiting, then the same
// response as a password login.
func (s *server) handlePollDevice(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Handle    string `json:"handle"`
		TokenName string `json:"token_name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	v, ok := s.oauthStates.Load(req.Handle)
	ds, isDevice := v.(deviceSession)
	if !ok || !isDevice || !strings.HasPrefix(req.Handle, "tmd_") || time.Now().After(ds.expires) {
		s.oauthStates.Delete(req.Handle)
		writeErr(w, badRequestf("that sign-in expired; run tarmac login --github again"))
		return
	}
	if time.Now().Before(ds.next) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	ds.next = time.Now().Add(time.Duration(max(ds.code.Interval, 5)) * time.Second)
	s.oauthStates.Store(req.Handle, ds)
	token, err := s.github.pollDevice(r.Context(), ds.code.DeviceCode)
	if errors.Is(err, errDevicePending) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	if err != nil {
		s.oauthStates.Delete(req.Handle)
		writeErr(w, err)
		return
	}
	s.oauthStates.Delete(req.Handle)
	gu, err := s.github.user(r.Context(), token)
	if err != nil {
		writeErr(w, err)
		return
	}
	u, err := s.githubSignIn(r.Context(), gu, nil)
	if err != nil {
		s.auditAs(r, User{Email: gu.Email}, "", "account.login", "github:"+gu.Login, http.StatusForbidden, map[string]any{"error": err.Error()})
		writeErr(w, err)
		return
	}
	if req.TokenName == "" {
		req.TokenName = "tarmac CLI"
	}
	s.auditAs(r, u, "", "account.login", u.Email, http.StatusOK, map[string]any{"via": "github", "github": gu.Login, "token": req.TokenName})
	s.respondWithToken(w, r, u, req.TokenName, http.StatusOK)
}
