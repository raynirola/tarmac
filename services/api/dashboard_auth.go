// Dashboard sign-in, sign-up, password resets, invitations, workspace switching and
// the workspace page. The account page is in account.go, GitHub sign-in in
// github_signin.go, second factors in dashboard_2fa.go; their templates are under
// web/templates.

package main

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// dashboardAuthRoutes registers the pages and forms for signing in and up, accounts,
// workspaces and their GitHub and notification settings.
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
	rt.HandleFunc("GET /verify", s.pageVerifyPending)
	rt.HandleFunc("GET /verify/{token}", s.pageVerify)
	rt.HandleFunc("POST /verify/{token}", s.actionVerify)
	rt.HandleFunc("POST /account/verify", s.actionResendVerification)
	rt.HandleFunc("POST /workspace/switch", s.actionSwitchWorkspace)
	rt.HandleFunc("GET /workspaces/new", s.pageNewWorkspace)
	rt.HandleFunc("POST /workspaces/new", s.actionNewWorkspace)
	rt.HandleFunc("GET /workspace", s.pageWorkspace)
	rt.HandleFunc("POST /workspace/invite", s.actionInvite)
	rt.HandleFunc("POST /workspace/members/{member}/role", s.actionSetRole)
	rt.HandleFunc("POST /workspace/members/{member}/remove", s.actionRemoveMember)
	rt.HandleFunc("GET /account", s.pageAccount)
	rt.HandleFunc("POST /account/profile", s.actionUpdateProfile)
	rt.HandleFunc("POST /account/password", s.actionChangePassword)
	rt.HandleFunc("POST /account/tokens", s.actionCreateToken)
	rt.HandleFunc("POST /account/tokens/{id}/revoke", s.actionRevokeToken)
	rt.HandleFunc("POST /account/github/{subject}/remove", s.actionRemoveIdentity)
	rt.HandleFunc("GET /account/github/confirm", s.pageConfirmPendingIdentity)
	rt.HandleFunc("POST /account/github/confirm", s.actionConfirmPendingIdentity)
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
	s.dashboard2FARoutes(rt)
}

// safeNext keeps post-login and post-form redirects on this site: next must be a path
// (one leading slash, no scheme or host) of printable ASCII without spaces or
// backslashes, or it's "/". Browsers drop tabs and newlines and read a backslash as a
// slash, so "/\t/evil.example" or "/\\evil.example" would leave the site.
func safeNext(next string) string {
	for i := 0; i < len(next); i++ {
		if c := next[i]; c <= ' ' || c >= 0x7f || c == '\\' {
			return "/"
		}
	}
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		return "/"
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" || !strings.HasPrefix(u.Path, "/") {
		return "/"
	}
	return next
}

// startSession signs u in: it creates a session, bound to where r was sent, and sets
// its cookie on w. Nobody signs in where sessions aren't accepted (sessionScope).
func (s *server) startSession(w http.ResponseWriter, r *http.Request, u User) error {
	scope, ok := sessionScope(r)
	if !ok {
		return badRequestf("sign in at %s", s.dashboardURL)
	}
	token, err := s.createSession(r.Context(), u, scope)
	if err != nil {
		return err
	}
	setCookie(w, r, &http.Cookie{Name: sessionCookie, Value: token, HttpOnly: true, SameSite: http.SameSiteLaxMode,
		MaxAge: int(sessionLifetime.Seconds())})
	return nil
}

// setWorkspaceCookie makes the workspace with this slug the one the browser works in,
// for a year.
func setWorkspaceCookie(w http.ResponseWriter, r *http.Request, slug string) {
	setCookie(w, r, &http.Cookie{Name: workspaceCookie, Value: slug, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 365 * 24 * 3600})
}

// pageLogin shows the sign-in form; ?next= is where it goes after.
func (s *server) pageLogin(w http.ResponseWriter, r *http.Request) {
	render(w, loginPage, s.loginData(r, r.URL.Query().Get("next"), "", ""))
}

// loginData is what the sign-in page shows for r: where it goes after, the email typed,
// the last try's error, and which other ways to sign in there are here.
func (s *server) loginData(r *http.Request, next, email, errMsg string) map[string]any {
	_, _, passkeys := webauthnRP(s.dashboardURL, r)
	return map[string]any{"Title": "Sign in", "Next": safeNext(next), "Email": email, "Err": errMsg, "GitHub": s.github != nil,
		"Passkeys": passkeys, "ConfirmGitHub": s.pendingIdentityLogin(r), "LastUsed": lastSignIn(r)}
}

// actionLogin checks an email and password, the first factor, and sends the browser on
// to its second (or to enrolling one), in a pending sign-in that remembers the form's
// next page. Wrong passwords answer 401 and, repeated, block the address for a while.
func (s *server) actionLogin(w http.ResponseWriter, r *http.Request) {
	email, next := r.FormValue("email"), safeNext(r.FormValue("next"))
	fail := func(status int, msg string) {
		w.WriteHeader(status)
		render(w, loginPage, s.loginData(r, next, email, msg))
	}
	key := s.logins.key(r, email)
	if s.logins.blocked(key) {
		fail(http.StatusUnauthorized, "Too many failed sign-ins. Try again in a few minutes.")
		return
	}
	u, err := s.authenticateUser(r.Context(), email, r.FormValue("password"), clientIP(r))
	if err != nil && err != errBadLogin { // limited or busy: not a failed sign-in
		fail(errStatus(err), userMessage(err))
		return
	}
	if err != nil {
		s.logins.fail(key)
		s.auditAs(r, User{Email: strings.ToLower(email)}, "", "account.login", email, http.StatusUnauthorized, nil)
		fail(http.StatusUnauthorized, "Wrong email or password.")
		return
	}
	to, err := s.startPending(w, r, u, viaPassword, next, false)
	if err != nil {
		pageErr(w, err)
		return
	}
	s.auditAs(r, u, "", "account.login", u.Email, http.StatusOK, map[string]any{"second_factor": "pending"})
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// pageSignup shows the sign-up form, filled in from an invitation's link.
func (s *server) pageSignup(w http.ResponseWriter, r *http.Request) {
	render(w, signupPage, map[string]any{"Title": "Create your account", "GitHub": s.github != nil,
		"Invite": r.URL.Query().Get("invite"), "Email": r.URL.Query().Get("email")})
}

// actionSignup creates an account and sends it on to enroll its first second factor,
// in a pending sign-in. A rejected sign-up shows the form again with the reason, under
// the error's status. An invited sign-up goes back to its invitation after, to accept
// once the email is confirmed.
func (s *server) actionSignup(w http.ResponseWriter, r *http.Request) {
	invite := strings.TrimSpace(r.FormValue("invite"))
	u, err := s.signup(r.Context(), signupRequest{Email: r.FormValue("email"), Name: r.FormValue("name"),
		Password: r.FormValue("password"), Invite: invite, ClientIP: clientIP(r)})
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
	next := "/"
	if invite != "" {
		next = "/invite/" + url.PathEscape(invite)
	}
	to, err := s.startPending(w, r, u, viaPassword, next, false)
	if err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// actionLogout ends the browser's session, or its sign-in waiting for a second
// factor, and returns to the sign-in page.
func (s *server) actionLogout(w http.ResponseWriter, r *http.Request) {
	s.endPending(w, r)
	if token := requestSession(r); token != "" {
		s.db.Exec(r.Context(), `DELETE FROM sessions WHERE token_hash = $1`, hashSecret(token))
	}
	if p, ok := principalFrom(r.Context()); ok {
		s.revoked(p.User.ID)
	}
	clearCookie(w, r, sessionCookie)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// pageForgot shows the form that asks for a password reset email.
func (s *server) pageForgot(w http.ResponseWriter, r *http.Request) {
	render(w, forgotPage, map[string]any{"Title": "Reset your password", "Email": r.URL.Query().Get("email")})
}

// actionForgot sends a password reset email to the address, if it has an account, and
// says it was sent either way.
func (s *server) actionForgot(w http.ResponseWriter, r *http.Request) {
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	if err := s.requestReset(r.Context(), clientIP(r), email); err != nil {
		pageErr(w, err)
		return
	}
	s.auditAs(r, User{Email: email}, "", "account.password_reset_request", "", http.StatusAccepted, nil)
	render(w, forgotPage, map[string]any{"Title": "Reset your password", "Sent": email})
}

// pageReset shows the form for choosing a new password, from a reset email's link.
func (s *server) pageReset(w http.ResponseWriter, r *http.Request) {
	u, err := s.resetUser(r.Context(), r.PathValue("token"))
	if err != nil {
		pageErr(w, err)
		return
	}
	render(w, resetPage, map[string]any{"Title": "Choose a new password", "Token": r.PathValue("token"), "Email": u.Email})
}

// actionReset sets a new password from a reset link and goes on to sign in: only the
// first factor, so the browser goes to the second (or to enrolling one, with no emailed
// code: the link came from the address). A refused password shows the form again with
// the reason; a reset that recovered the account says what that changed, as confirming
// does.
func (s *server) actionReset(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	u, recovered, err := s.resetPassword(r.Context(), token, r.FormValue("password"))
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
	s.auditAs(r, u, "", "account.password_reset", u.Email, http.StatusOK, resetDetails(recovered))
	to, err := s.startPending(w, r, u, viaPassword, "/", true)
	if err != nil {
		pageErr(w, err)
		return
	}
	if recovered { // say what came of it, as confirming does
		render(w, verifyPage, map[string]any{"Title": "Password changed", "Done": u.Email, "Recovered": true, "Continue": to})
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// pageInvite shows an invitation. Signed-in users accept it; others sign up or sign in first.
func (s *server) pageInvite(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	var email, role, workspace string
	err := s.db.QueryRow(r.Context(),
		`SELECT i.email, i.role, w.name FROM invitations i JOIN workspaces w ON w.id = i.workspace_id
		 WHERE i.token_hash = $1 AND i.accepted_at IS NULL AND i.expires_at > now() AND `+inviterStillAllowed, hashSecret(token)).Scan(&email, &role, &workspace)
	if errors.Is(err, pgx.ErrNoRows) {
		pageErr(w, notFoundf("This invitation doesn't exist, was already used, or expired."))
		return
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	u, uerr := s.publicUser(r, true)
	render(w, invitePage, map[string]any{"Title": "Invitation", "Token": token, "Email": email, "Role": role,
		"Workspace": workspace, "SignedIn": uerr == nil, "Me": map[string]any{"User": u}, "Query": url.Values{"invite": {token}, "email": {email}}.Encode(),
		"Flash": r.URL.Query().Get("flash"), "FormErr": r.URL.Query().Get("error")})
}

// actionAcceptInvite adds the signed-in user to the invitation's workspace and switches
// to it.
func (s *server) actionAcceptInvite(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	ws, err := s.acceptInvitation(r.Context(), p.User, r.PathValue("token"))
	if err != nil {
		pageErr(w, err)
		return
	}
	setWorkspaceCookie(w, r, ws.Slug)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// actionSwitchWorkspace switches to the workspace the header's menu picked, or goes to
// the new-workspace form for "+new".
func (s *server) actionSwitchWorkspace(w http.ResponseWriter, r *http.Request) {
	slug := r.FormValue("slug")
	if slug == "+new" {
		http.Redirect(w, r, "/workspaces/new", http.StatusSeeOther)
		return
	}
	setWorkspaceCookie(w, r, slug)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// pageNewWorkspace shows the form for creating a workspace, or why the user can't.
func (s *server) pageNewWorkspace(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	data := map[string]any{"Title": "New workspace"}
	var ae *apiError
	if err := s.mayCreateWorkspace(r.Context(), p.User); errors.As(err, &ae) {
		data["Blocked"] = ae.msg
	} else if err != nil {
		pageErr(w, err)
		return
	}
	render(w, newWorkspacePage, data)
}

// actionNewWorkspace creates a workspace owned by the signed-in user and switches to it.
func (s *server) actionNewWorkspace(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	name, err := checkWorkspaceName(r.FormValue("name"))
	if err != nil {
		render(w, newWorkspacePage, map[string]any{"Title": "New workspace", "Err": userMessage(err)})
		return
	}
	err = s.mayCreateWorkspace(r.Context(), p.User)
	var ws Workspace
	if err == nil {
		ws, err = s.createWorkspace(r.Context(), p.User, name)
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	s.auditAs(r, p.User, ws.ID, "workspace.create", ws.Slug, http.StatusCreated, nil)
	setWorkspaceCookie(w, r, ws.Slug)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// pageWorkspace shows members, invitations, your API tokens, recent activity and usage.
func (s *server) pageWorkspace(w http.ResponseWriter, r *http.Request) {
	s.renderWorkspace(w, r, map[string]any{})
}

// renderWorkspace draws the workspace page with data, which may already hold what an
// action just made (a new invitation, channel or test result) for the page to show once.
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

// actionInvite invites an email address to the workspace with a role, and shows the
// invitation's link.
func (s *server) actionInvite(w http.ResponseWriter, r *http.Request) {
	inv, err := s.invite(r.Context(), clientIP(r), r.FormValue("email"), r.FormValue("role"))
	if err != nil {
		pageErr(w, err)
		return
	}
	auditNote(r.Context(), "email", inv.Email)
	auditNote(r.Context(), "role", inv.Role)
	s.renderWorkspace(w, r, map[string]any{"NewInvite": inv})
}

// actionSetRole changes a member's role.
func (s *server) actionSetRole(w http.ResponseWriter, r *http.Request) {
	s.memberAction(w, r, r.FormValue("role"))
}

// actionRemoveMember removes a member from the workspace.
func (s *server) actionRemoveMember(w http.ResponseWriter, r *http.Request) {
	s.memberAction(w, r, "")
}

// memberAction gives a member roleName, or removes them when it's empty, and returns to
// the workspace page.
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

// actionCreateToken creates an API token for the signed-in user, with the scope and
// lifetime in days the form asks for (defaults when empty), and shows it once on the
// account page. Without a name, it's named for today's date. It takes a recent sign-in.
func (s *server) actionCreateToken(w http.ResponseWriter, r *http.Request) {
	if !s.needRecentPage(w, r) {
		return
	}
	p, _ := principalFrom(r.Context())
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = "token " + time.Now().UTC().Format("2006-01-02")
	}
	scope, err := parseScope(r.FormValue("scope"))
	days := 0
	if v := strings.TrimSpace(r.FormValue("days")); err == nil && v != "" {
		if days, err = strconv.Atoi(v); err != nil {
			err = badRequestf("give the token's lifetime in days")
		}
	}
	var t APIToken
	var token string
	if err == nil {
		t, token, err = s.newTokenFor(r.Context(), p, name, tokenAsk{Scope: scope, Days: days})
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	s.renderAccount(w, r, map[string]any{"NewToken": token, "NewTokenName": name, "NewTokenExpires": t.ExpiresAt})
}

// actionDisconnectInstallation disconnects a GitHub App installation from the workspace.
func (s *server) actionDisconnectInstallation(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.disconnectInstallation(r.Context(), id); err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, "/workspace#github", http.StatusSeeOther)
}

// actionAddChannel adds a notification channel and shows it on the workspace page.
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

// actionTestChannel sends a test notification to a channel and shows how it went.
func (s *server) actionTestChannel(w http.ResponseWriter, r *http.Request) {
	d, err := s.testChannel(r.Context(), r.PathValue("id"))
	if err != nil {
		pageErr(w, err)
		return
	}
	s.renderWorkspace(w, r, map[string]any{"TestResult": d})
}

// actionRemoveChannel removes a notification channel.
func (s *server) actionRemoveChannel(w http.ResponseWriter, r *http.Request) {
	if err := s.removeChannel(r.Context(), r.PathValue("id")); err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, "/workspace", http.StatusSeeOther)
}

// actionRevokeToken deletes one of the signed-in user's API tokens.
func (s *server) actionRevokeToken(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	s.revokeToken(r.Context(), p.User.ID, r.PathValue("id"))
	http.Redirect(w, r, "/account#tokens", http.StatusSeeOther)
}

// The sign-in, sign-up and workspace pages, parsed at start.
var (
	loginPage         = page(dashboardFile("templates/login.html"))
	signupPage        = page(dashboardFile("templates/signup.html"))
	invitePage        = page(dashboardFile("templates/invite.html"))
	forgotPage        = page(dashboardFile("templates/forgot.html"))
	resetPage         = page(dashboardFile("templates/reset.html"))
	newWorkspacePage  = page(dashboardFile("templates/new_workspace.html"))
	workspacePage     = page(dashboardFile("templates/workspace.html"))
	confirmGitHubPage = page(dashboardFile("templates/confirm_github.html"))
)
