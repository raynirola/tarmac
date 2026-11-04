package main

// Dashboard sign-in, sign-up, invitations, workspace switching and the workspace page.

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func (s *server) dashboardAuthRoutes(rt *router) {
	rt.HandleFunc("GET /login", s.pageLogin)
	rt.HandleFunc("POST /login", s.actionLogin)
	rt.HandleFunc("GET /signup", s.pageSignup)
	rt.HandleFunc("POST /signup", s.actionSignup)
	rt.HandleFunc("POST /logout", s.actionLogout)
	rt.HandleFunc("GET /forgot", s.pageForgot)
	rt.HandleFunc("POST /forgot", s.actionForgot)
	rt.HandleFunc("GET /reset/{token}", s.pageReset)
	rt.HandleFunc("POST /reset/{token}", s.actionReset)
	rt.HandleFunc("GET /invite/{token}", s.pageInvite)
	rt.HandleFunc("POST /invite/{token}", s.actionAcceptInvite)
	rt.HandleFunc("POST /workspace/switch", s.actionSwitchWorkspace)
	rt.HandleFunc("GET /workspaces/new", s.pageNewWorkspace)
	rt.HandleFunc("POST /workspaces/new", s.actionNewWorkspace)
	rt.HandleFunc("GET /workspace", s.pageWorkspace)
	rt.HandleFunc("POST /workspace/invite", s.actionInvite)
	rt.HandleFunc("POST /workspace/members/{member}/role", s.actionSetRole)
	rt.HandleFunc("POST /workspace/members/{member}/remove", s.actionRemoveMember)
	rt.HandleFunc("POST /workspace/tokens", s.actionCreateToken)
	rt.HandleFunc("POST /workspace/tokens/{id}/revoke", s.actionRevokeToken)
	rt.HandleFunc("GET /login/github", s.pageGitHubLogin)
	rt.HandleFunc("GET /github/callback", s.pageGitHubCallback)
	rt.HandleFunc("GET /github/install", s.pageGitHubInstall)
	rt.HandleFunc("GET /github/setup", s.pageGitHubSetup)
	rt.HandleFunc("GET /github/connect/{nonce}", s.pageConfirmInstall)
	rt.HandleFunc("POST /github/connect/{nonce}", s.actionConfirmInstall)
	rt.HandleFunc("POST /workspace/github/{id}/disconnect", s.actionDisconnectInstallation)
	rt.HandleFunc("POST /workspace/notifications", s.actionAddChannel)
	rt.HandleFunc("POST /workspace/notifications/{id}/test", s.actionTestChannel)
	rt.HandleFunc("POST /workspace/notifications/{id}/remove", s.actionRemoveChannel)
}

// safeNext keeps post-login redirects on this site.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.Contains(next, "\\") {
		return "/"
	}
	return next
}

func (s *server) startSession(w http.ResponseWriter, r *http.Request, u User) error {
	token, err := s.createSession(r.Context(), u.ID)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: r.TLS != nil, MaxAge: int(sessionLifetime.Seconds())})
	return nil
}

func setWorkspaceCookie(w http.ResponseWriter, slug string) {
	http.SetCookie(w, &http.Cookie{Name: workspaceCookie, Value: slug, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 365 * 24 * 3600})
}

func (s *server) pageLogin(w http.ResponseWriter, r *http.Request) {
	var users int
	s.db.QueryRow(r.Context(), `SELECT count(*) FROM users`).Scan(&users)
	if users == 0 {
		http.Redirect(w, r, "/signup", http.StatusSeeOther)
		return
	}
	render(w, loginPage, map[string]any{"Title": "Sign in", "Next": safeNext(r.URL.Query().Get("next")), "GitHub": s.github != nil})
}

func (s *server) actionLogin(w http.ResponseWriter, r *http.Request) {
	email, next := r.FormValue("email"), safeNext(r.FormValue("next"))
	fail := func(msg string) {
		w.WriteHeader(http.StatusUnauthorized)
		render(w, loginPage, map[string]any{"Title": "Sign in", "Next": next, "Email": email, "Err": msg, "GitHub": s.github != nil})
	}
	key := s.logins.key(r, email)
	if s.logins.blocked(key) {
		fail("Too many failed sign-ins. Try again in a few minutes.")
		return
	}
	u, err := s.authenticateUser(r.Context(), email, r.FormValue("password"))
	if err != nil {
		s.logins.fail(key)
		s.auditAs(r, User{Email: strings.ToLower(email)}, "", "account.login", email, http.StatusUnauthorized, nil)
		fail("Wrong email or password.")
		return
	}
	if err := s.startSession(w, r, u); err != nil {
		pageErr(w, err)
		return
	}
	s.auditAs(r, u, "", "account.login", u.Email, http.StatusOK, nil)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *server) pageSignup(w http.ResponseWriter, r *http.Request) {
	var users int
	s.db.QueryRow(r.Context(), `SELECT count(*) FROM users`).Scan(&users)
	render(w, signupPage, map[string]any{"Title": "Create your account", "First": users == 0, "GitHub": s.github != nil,
		"Invite": r.URL.Query().Get("invite"), "Email": r.URL.Query().Get("email")})
}

func (s *server) actionSignup(w http.ResponseWriter, r *http.Request) {
	invite := r.FormValue("invite")
	u, err := s.signup(r.Context(), r.FormValue("email"), r.FormValue("name"), r.FormValue("password"), invite)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			w.WriteHeader(ae.status)
			render(w, signupPage, map[string]any{"Title": "Create your account", "Invite": invite,
				"Email": r.FormValue("email"), "Name": r.FormValue("name"), "Err": ae.msg})
			return
		}
		pageErr(w, err)
		return
	}
	s.auditAs(r, u, "", "account.signup", u.Email, http.StatusCreated, nil)
	if err := s.startSession(w, r, u); err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *server) actionLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.db.Exec(r.Context(), `DELETE FROM sessions WHERE token_hash = $1`, hashSecret(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *server) pageForgot(w http.ResponseWriter, r *http.Request) {
	render(w, forgotPage, map[string]any{"Title": "Reset your password", "Email": r.URL.Query().Get("email")})
}

func (s *server) actionForgot(w http.ResponseWriter, r *http.Request) {
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	if err := s.requestReset(r.Context(), email); err != nil {
		pageErr(w, err)
		return
	}
	s.auditAs(r, User{Email: email}, "", "account.password_reset_request", "", http.StatusAccepted, nil)
	render(w, forgotPage, map[string]any{"Title": "Reset your password", "Sent": email})
}

func (s *server) pageReset(w http.ResponseWriter, r *http.Request) {
	u, err := s.resetUser(r.Context(), r.PathValue("token"))
	if err != nil {
		pageErr(w, err)
		return
	}
	render(w, resetPage, map[string]any{"Title": "Choose a new password", "Token": r.PathValue("token"), "Email": u.Email})
}

func (s *server) actionReset(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	u, err := s.resetPassword(r.Context(), token, r.FormValue("password"))
	var ae *apiError
	if errors.As(err, &ae) && ae.status == http.StatusBadRequest {
		w.WriteHeader(ae.status)
		render(w, resetPage, map[string]any{"Title": "Choose a new password", "Token": token, "Err": ae.msg})
		return
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	s.auditAs(r, u, "", "account.password_reset", u.Email, http.StatusOK, nil)
	if err := s.startSession(w, r, u); err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// pageInvite shows an invitation. Signed-in users accept it; others sign up or sign in first.
func (s *server) pageInvite(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	var email, role, workspace string
	err := s.db.QueryRow(r.Context(),
		`SELECT i.email, i.role, w.name FROM invitations i JOIN workspaces w ON w.id = i.workspace_id
		 WHERE i.token_hash = $1 AND i.accepted_at IS NULL AND i.expires_at > now()`, hashSecret(token)).Scan(&email, &role, &workspace)
	if errors.Is(err, pgx.ErrNoRows) {
		pageErr(w, notFoundf("This invitation doesn't exist, was already used, or expired."))
		return
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	u, _, _, uerr := s.userForRequest(r)
	render(w, invitePage, map[string]any{"Title": "Invitation", "Token": token, "Email": email, "Role": role,
		"Workspace": workspace, "SignedIn": uerr == nil, "Me": map[string]any{"User": u}, "Query": url.Values{"invite": {token}, "email": {email}}.Encode()})
}

func (s *server) actionAcceptInvite(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	ws, err := s.acceptInvitation(r.Context(), p.User, r.PathValue("token"))
	if err != nil {
		pageErr(w, err)
		return
	}
	setWorkspaceCookie(w, ws.Slug)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *server) actionSwitchWorkspace(w http.ResponseWriter, r *http.Request) {
	slug := r.FormValue("slug")
	if slug == "+new" {
		http.Redirect(w, r, "/workspaces/new", http.StatusSeeOther)
		return
	}
	setWorkspaceCookie(w, slug)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *server) pageNewWorkspace(w http.ResponseWriter, r *http.Request) {
	render(w, newWorkspacePage, map[string]any{"Title": "New workspace"})
}

func (s *server) actionNewWorkspace(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		render(w, newWorkspacePage, map[string]any{"Title": "New workspace", "Err": "Name the workspace."})
		return
	}
	ws, err := s.createWorkspace(r.Context(), p.User, name)
	if err != nil {
		pageErr(w, err)
		return
	}
	s.auditAs(r, p.User, ws.ID, "workspace.create", ws.Slug, http.StatusCreated, nil)
	setWorkspaceCookie(w, ws.Slug)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// pageWorkspace shows members, invitations, your API tokens, recent activity and usage.
func (s *server) pageWorkspace(w http.ResponseWriter, r *http.Request) {
	s.renderWorkspace(w, r, map[string]any{})
}

func (s *server) renderWorkspace(w http.ResponseWriter, r *http.Request, data map[string]any) {
	ctx := r.Context()
	p, _ := principalFrom(ctx)
	members, err := s.members(ctx, p.Workspace.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	data["Title"], data["Members"], data["IsAdmin"], data["IsOwner"] = p.Workspace.Name, members, p.Role >= roleAdmin, p.Role >= roleOwner
	data["Roles"] = []string{"viewer", "developer", "admin", "owner"}
	if p.Role >= roleAdmin {
		if data["Invites"], err = s.invitations(ctx, p.Workspace.ID); err != nil {
			pageErr(w, err)
			return
		}
	}
	rows, err := s.db.Query(ctx, `SELECT id, name, created_at, last_used_at FROM api_tokens WHERE user_id = $1 ORDER BY created_at`, p.User.ID)
	if err == nil {
		data["Tokens"], err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (APIToken, error) {
			var t APIToken
			return t, row.Scan(&t.ID, &t.Name, &t.CreatedAt, &t.LastUsedAt)
		})
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	if data["Audit"], err = s.auditEvents(ctx, p.Workspace.ID, "", 50); err != nil {
		pageErr(w, err)
		return
	}
	if usage, err := s.usage(ctx, p.Workspace.ID, 30); err == nil {
		data["Usage"] = usage
	}
	if data["Channels"], err = s.channels(ctx, p.Workspace.ID); err != nil {
		pageErr(w, err)
		return
	}
	data["Events"] = notificationEvents
	if s.github != nil {
		data["GitHub"] = true
		if data["Installations"], err = s.installations(ctx, p.Workspace.ID); err == nil {
			data["RepoLinks"], err = s.workspaceLinks(ctx, p.Workspace.ID)
		}
		if err != nil {
			pageErr(w, err)
			return
		}
	}
	if data["Projects"], err = s.listProjects(ctx); err != nil {
		pageErr(w, err)
		return
	}
	s.render(w, r, workspacePage, data)
}

func (s *server) actionInvite(w http.ResponseWriter, r *http.Request) {
	inv, err := s.invite(r.Context(), r.FormValue("email"), r.FormValue("role"))
	if err != nil {
		pageErr(w, err)
		return
	}
	auditNote(r.Context(), "email", inv.Email)
	auditNote(r.Context(), "role", inv.Role)
	s.renderWorkspace(w, r, map[string]any{"NewInvite": inv})
}

func (s *server) actionSetRole(w http.ResponseWriter, r *http.Request) {
	s.memberAction(w, r, r.FormValue("role"))
}

func (s *server) actionRemoveMember(w http.ResponseWriter, r *http.Request) {
	s.memberAction(w, r, "")
}

func (s *server) memberAction(w http.ResponseWriter, r *http.Request, roleName string) {
	id, err := s.memberID(r.Context(), r.PathValue("member"))
	if err == nil {
		err = s.setRole(r.Context(), id, roleName)
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	auditNote(r.Context(), "role", roleName)
	http.Redirect(w, r, "/workspace", http.StatusSeeOther)
}

func (s *server) actionCreateToken(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = "token " + time.Now().UTC().Format("2006-01-02")
	}
	_, token, err := s.createAPIToken(r.Context(), p.User.ID, name)
	if err != nil {
		pageErr(w, err)
		return
	}
	s.renderWorkspace(w, r, map[string]any{"NewToken": token, "NewTokenName": name})
}

func (s *server) actionDisconnectInstallation(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.disconnectInstallation(r.Context(), id); err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, "/workspace#github", http.StatusSeeOther)
}

func (s *server) actionAddChannel(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	c, err := s.addChannel(r.Context(), channelRequest{Name: r.FormValue("name"), URL: r.FormValue("url"),
		Events: r.Form["events"], Project: r.FormValue("project")})
	if err != nil {
		pageErr(w, err)
		return
	}
	auditNote(r.Context(), "name", c.Name)
	auditNote(r.Context(), "kind", c.Kind)
	s.renderWorkspace(w, r, map[string]any{"NewChannel": c})
}

func (s *server) actionTestChannel(w http.ResponseWriter, r *http.Request) {
	d, err := s.testChannel(r.Context(), r.PathValue("id"))
	if err != nil {
		pageErr(w, err)
		return
	}
	s.renderWorkspace(w, r, map[string]any{"TestResult": d})
}

func (s *server) actionRemoveChannel(w http.ResponseWriter, r *http.Request) {
	if err := s.removeChannel(r.Context(), r.PathValue("id")); err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, "/workspace", http.StatusSeeOther)
}

func (s *server) actionRevokeToken(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	s.db.Exec(r.Context(), `DELETE FROM api_tokens WHERE id = $1 AND user_id = $2`, r.PathValue("id"), p.User.ID)
	http.Redirect(w, r, "/workspace", http.StatusSeeOther)
}

var (
	loginPage        = page(loginHTML)
	signupPage       = page(signupHTML)
	invitePage       = page(inviteHTML)
	forgotPage       = page(forgotHTML)
	resetPage        = page(resetHTML)
	newWorkspacePage = page(newWorkspaceHTML)
	workspacePage    = page(workspaceHTML)
)

const loginHTML = `{{define "content"}}<div class="auth">
<h1>Sign in</h1>
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}
<form method="post" action="/login">
  <input type="hidden" name="next" value="{{.Next}}">
  <label>Email<input name="email" type="email" autocomplete="username" value="{{.Email}}" required autofocus></label>
  <label>Password<input name="password" type="password" autocomplete="current-password" required></label>
  <button class="primary">Sign in</button>
</form>
{{if .GitHub}}<form method="get" action="/login/github"><input type="hidden" name="next" value="{{.Next}}"><button style="width:100%">Sign in with GitHub</button></form>{{end}}
<p class="muted"><a href="/forgot{{with .Email}}?email={{.}}{{end}}">Forgot your password?</a> New here? <a href="/signup">Create an account</a>.</p>
</div>{{end}}`

const forgotHTML = `{{define "content"}}<div class="auth">
<h1>Reset your password</h1>
{{if .Sent}}<p class="flash">If {{.Sent}} has an account, a reset link is on its way. It works for an hour.</p>
<p class="muted"><a href="/login">Back to sign in</a></p>
{{else}}<form method="post" action="/forgot">
  <label>Email<input name="email" type="email" autocomplete="username" value="{{.Email}}" required autofocus></label>
  <button class="primary">Email me a reset link</button>
</form>
<p class="muted">Remembered it? <a href="/login">Sign in</a>.</p>{{end}}
</div>{{end}}`

const resetHTML = `{{define "content"}}<div class="auth">
<h1>Choose a new password</h1>
{{with .Email}}<p class="muted">For {{.}}. You'll be signed out of the dashboard everywhere else.</p>{{end}}
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}
<form method="post" action="/reset/{{.Token}}">
  <label>New password (10+ characters)<input name="password" type="password" autocomplete="new-password" minlength="10" required autofocus></label>
  <button class="primary">Set password and sign in</button>
</form>
</div>{{end}}`

const signupHTML = `{{define "content"}}<div class="auth">
<h1>Create your account</h1>
{{if .First}}<p class="flash">You're the first user: you'll own this platform's existing projects.</p>{{end}}
{{if .Invite}}<p class="muted">You'll join the workspace that invited you.</p>{{end}}
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}
<form method="post" action="/signup">
  <input type="hidden" name="invite" value="{{.Invite}}">
  <label>Email<input name="email" type="email" autocomplete="username" value="{{.Email}}" required autofocus></label>
  <label>Name<input name="name" autocomplete="name" value="{{.Name}}"></label>
  <label>Password (10+ characters)<input name="password" type="password" autocomplete="new-password" minlength="10" required></label>
  <button class="primary">Create account</button>
</form>
{{if and .GitHub (not .Invite)}}<form method="get" action="/login/github"><button style="width:100%">Sign up with GitHub</button></form>{{end}}
<p class="muted">Have an account? <a href="/login">Sign in</a>.</p>
</div>{{end}}`

const inviteHTML = `{{define "content"}}<div class="auth">
<h1>Join {{.Workspace}}</h1>
<p>{{.Email}} is invited as <strong>{{.Role}}</strong>.</p>
{{if .SignedIn}}<form method="post" action="/invite/{{.Token}}"><button class="primary">Accept invitation</button></form>
{{else}}<p><a href="/signup?{{.Query}}">Create an account</a> or <a href="/login?next=/invite/{{.Token}}">sign in</a> to accept.</p>{{end}}
</div>{{end}}`

const newWorkspaceHTML = `{{define "content"}}<div class="auth">
<h1>New workspace</h1>
{{if .Err}}<p class="err">{{.Err}}</p>{{end}}
<form method="post" action="/workspaces/new">
  <label>Name<input name="name" required autofocus></label>
  <button class="primary">Create workspace</button>
</form></div>{{end}}`

const workspaceHTML = `{{define "crumbs"}}<a href="/">projects</a> / workspace{{end}}
{{define "content"}}
<h1>{{.Me.Workspace.Name}} <span class="type">{{.Me.Workspace.Slug}}</span></h1>
{{if .IsAdmin}}<details class="panel"><summary>Rename workspace</summary><form class="form" method="post" action="/workspace/rename">
  <label class="grow">Name<input name="name" value="{{.Me.Workspace.Name}}" required></label><button>Rename</button>
  <p class="hint">The slug, <code>{{.Me.Workspace.Slug}}</code>, stays the same.</p></form></details>{{end}}
{{with .NewInvite}}<p class="flash">Invitation for {{.Email}} ({{.Role}}). {{if .Emailed}}It's been emailed to them; the link is also here, shown once, in case it doesn't arrive{{else}}Send them this link; it's shown once{{end}}. It works for 7 days:<br><code>{{.URL}}</code></p>{{end}}
{{with .NewToken}}<p class="flash">New API token "{{$.NewTokenName}}". Copy it now; it isn't shown again:<br><code>{{.}}</code><br>Use it as <code>NEO_TOKEN</code> in CI.</p>{{end}}

<h2>Members</h2>
<div class="card"><table><tr><th>Member</th><th>Role</th><th>Joined</th>{{if .IsAdmin}}<th></th>{{end}}</tr>
{{range .Members}}<tr><td>{{.Email}} <span class="muted">{{.Name}}</span></td>
<td>{{if $.IsAdmin}}<form method="post" action="/workspace/members/{{.UserID}}/role" style="margin:0"><select name="role" onchange="this.form.submit()" style="font:inherit">
  {{$r := .Role}}{{range $.Roles}}<option{{if eq . $r}} selected{{end}}>{{.}}</option>{{end}}</select></form>{{else}}{{.Role}}{{end}}</td>
<td class="muted">{{ago .CreatedAt}}</td>
{{if $.IsAdmin}}<td><form method="post" action="/workspace/members/{{.UserID}}/remove" style="margin:0"><button class="link">Remove</button></form></td>{{end}}</tr>{{end}}
</table></div>
{{if .IsAdmin}}
<form class="actions console" method="post" action="/workspace/invite" style="margin-top:.8rem">
  <input name="email" type="email" placeholder="teammate@example.com" required>
  <select name="role" style="font:inherit;border-radius:8px;border:1px solid var(--line);background:var(--card);color:var(--fg)">
    <option>developer</option><option>viewer</option><option>admin</option>{{if .IsOwner}}<option>owner</option>{{end}}</select>
  <button>Invite</button></form>
{{if .Invites}}<div class="card"><table><tr><th>Pending invitation</th><th>Role</th><th>Expires</th><th></th></tr>
{{range .Invites}}<tr><td>{{.Email}}</td><td>{{.Role}}</td><td class="muted">{{utc .ExpiresAt}}</td>
<td><form method="post" action="/workspace/invitations/{{.ID}}/revoke" style="margin:0"><input type="hidden" name="back" value="/workspace"><button class="link">Revoke</button></form></td></tr>{{end}}</table></div>{{end}}
{{end}}
<p class="muted">Viewers read; developers deploy and change settings; admins also approve deployments, protect environments, delete environments and databases, restore backups and manage members; owners also manage admins and owners.</p>

{{if .GitHub}}<h2 id="github">GitHub</h2>
{{if .Installations}}<div class="card"><table><tr><th>Installed on</th><th>Connected</th>{{if .IsAdmin}}<th></th>{{end}}</tr>
{{range .Installations}}<tr><td><strong>{{.Account}}</strong> <span class="type">{{.AccountType}}</span> <a class="muted" href="{{.SettingsURL}}" target="_blank">choose repositories ↗</a></td><td class="muted">{{ago .CreatedAt}}</td>
{{if $.IsAdmin}}<td><form method="post" action="/workspace/github/{{.ID}}/disconnect" style="margin:0"><button class="link">Disconnect</button></form></td>{{end}}</tr>{{end}}
</table></div>
{{if .RepoLinks}}<div class="card"><table><tr><th>Service</th><th>Repository</th><th>Branch</th><th>Previews</th></tr>
{{range .RepoLinks}}<tr><td><a href="/p/{{.Project}}/{{.Environment}}/{{.Service}}">{{.Project}} / {{.Environment}} / <strong>{{.Service}}</strong></a></td>
<td><a href="https://github.com/{{.Repo}}" target="_blank">{{.Repo}}</a>{{with .RootDir}} <span class="muted">/{{.}}</span>{{end}}</td><td><code>{{.Branch}}</code></td><td>{{if .Previews}}per pull request{{else}}<span class="muted">off</span>{{end}}</td></tr>{{end}}
</table></div>{{else}}<p class="muted">No services deploy from GitHub yet. Link one from its page, or <code>neo github link owner/repo -s web</code>.</p>{{end}}
{{else}}<p class="muted">Connect GitHub to deploy services on every push and get a preview environment for each pull request.</p>{{end}}
{{if .IsAdmin}}<form method="get" action="/github/install" style="margin-top:.8rem"><button{{if not .Installations}} class="primary"{{end}}>{{if .Installations}}Connect another GitHub account{{else}}Connect GitHub{{end}}</button></form>{{end}}
{{end}}

<h2 id="notifications">Notifications</h2>
{{with .NewChannel}}<p class="flash">Channel "{{.Name}}" ({{.Kind}}) added.{{with .Secret}} Its signing secret, shown once; verify the <code>X-Neo-Signature</code> header with it:<br><code>{{.}}</code>{{end}}</p>{{end}}
{{with .TestResult}}<p class="{{if .OK}}flash{{else}}err{{end}}">Test notification: {{if .OK}}delivered ({{.Status}}){{else}}not delivered: {{if .Status}}HTTP {{.Status}} {{end}}{{.Error}}{{end}}</p>{{end}}
{{if .Channels}}<div class="card"><table><tr><th>Channel</th><th>Events</th><th>Project</th><th>Recent deliveries</th>{{if .IsAdmin}}<th></th>{{end}}</tr>
{{range .Channels}}<tr><td><strong>{{.Name}}</strong> <span class="type">{{.Kind}}</span><br><span class="muted">{{.URL}}</span></td>
<td class="wrap">{{if .Events}}{{range .Events}}<code>{{.}}</code> {{end}}{{else}}<span class="muted">all</span>{{end}}</td>
<td>{{or .Project "all"}}</td>
<td class="wrap">{{range .Deliveries}}<span class="badge {{if .OK}}live{{else}}failed{{end}}" title="{{.Summary}}{{with .Error}} · {{.}}{{end}}">{{.Event}}{{if not .OK}} ✕{{end}}</span> {{else}}<span class="muted">none yet</span>{{end}}</td>
{{if $.IsAdmin}}<td style="white-space:nowrap"><form method="post" action="/workspace/notifications/{{.ID}}/test" style="display:inline;margin:0"><button class="link">Test</button></form>
<form method="post" action="/workspace/notifications/{{.ID}}/remove" style="display:inline;margin:0"><button class="link">Remove</button></form></td>{{end}}</tr>{{end}}
</table></div>{{else}}<p class="muted">No channels yet. Add a Slack incoming webhook or any URL that takes JSON to hear about deploys, approvals, alerts and failures.</p>{{end}}
{{if .IsAdmin}}<form class="card" method="post" action="/workspace/notifications" style="margin-top:.8rem;padding:.8rem">
  <div class="actions console" style="margin:0 0 .6rem"><input name="name" placeholder="name, e.g. ops" style="max-width:10rem"><input name="url" type="url" placeholder="https://hooks.slack.com/services/... or https://example.com/hook" required>
  <select name="project" style="font:inherit;border-radius:8px;border:1px solid var(--line);background:var(--card);color:var(--fg)"><option value="">all projects</option>{{range .Projects}}<option>{{.Name}}</option>{{end}}</select></div>
  <div class="muted" style="display:flex;flex-wrap:wrap;gap:.3rem .9rem;margin-bottom:.6rem">{{range .Events}}<label style="display:inline-flex;gap:.3rem;align-items:center;margin:0"><input type="checkbox" name="events" value="{{.}}"> <code>{{.}}</code></label>{{end}}<span>(none ticked: all)</span></div>
  <button>Add channel</button></form>{{end}}

<h2>Usage <span class="muted" style="font-weight:400">· last 30 days</span></h2>
{{with .Usage}}<div class="card"><table><tr><th>Service</th><th>CPU (core-hours)</th><th>Memory (GB-hours)</th><th>Egress (GB)</th><th>Requests</th><th>Backups (GB)</th></tr>
{{range .Services}}<tr><td>{{.Project}} / {{.Environment}} / <strong>{{.Service}}</strong> <span class="type">{{.Type}}</span></td>
<td>{{printf "%.3f" .CPUCoreHours}}</td><td>{{printf "%.3f" .MemoryGBHours}}</td><td>{{printf "%.4f" .EgressGB}}</td><td>{{.Requests}}</td><td>{{printf "%.4f" .BackupStorageGB}}</td></tr>{{end}}
<tr><td><strong>Total</strong></td><td><strong>{{printf "%.3f" .Total.CPUCoreHours}}</strong></td><td><strong>{{printf "%.3f" .Total.MemoryGBHours}}</strong></td>
<td><strong>{{printf "%.4f" .Total.EgressGB}}</strong></td><td><strong>{{.Total.Requests}}</strong></td><td><strong>{{printf "%.4f" .Total.BackupStorageGB}}</strong></td></tr>
</table></div>{{else}}<p class="muted">Usage needs ClickHouse, which isn't reachable.</p>{{end}}

<h2>Your API tokens</h2>
<div class="card"><table><tr><th>Token</th><th>Created</th><th>Last used</th><th></th></tr>
{{range .Tokens}}<tr><td>{{.Name}} <code class="muted">{{.ID}}</code></td><td class="muted">{{ago .CreatedAt}}</td><td class="muted">{{with .LastUsedAt}}{{ago .}}{{else}}never{{end}}</td>
<td><form method="post" action="/workspace/tokens/{{.ID}}/revoke" style="margin:0"><button class="link">Revoke</button></form></td></tr>{{end}}
</table></div>
<form class="actions console" method="post" action="/workspace/tokens" style="margin-top:.8rem"><input name="name" placeholder="token name, e.g. github-actions"><button>Create token</button></form>

<h2>Activity</h2>
<div class="card"><table><tr><th>When</th><th>Who</th><th>Action</th><th>Target</th><th>Result</th></tr>
{{range .Audit}}<tr><td class="muted">{{ago .At}}</td><td>{{.Actor}} <span class="muted">via {{.Via}}</span></td><td><code>{{.Action}}</code></td>
<td class="wrap">{{.Target}}{{range $k, $v := .Details}} <span class="muted">{{$k}}={{$v}}</span>{{end}}</td>
<td><span class="badge {{if lt .Status 300}}live{{else if lt .Status 500}}building{{else}}failed{{end}}">{{.Status}}</span></td></tr>{{end}}
</table></div>
{{end}}`
