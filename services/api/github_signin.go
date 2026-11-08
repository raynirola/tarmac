// Signing in with GitHub, in the browser. A GitHub account linked to a tarmac account
// signs into it, once the link is confirmed again if a password reset unconfirmed it
// (github_identities.go). Otherwise one whose verified primary email matches an account whose
// email is confirmed too is linked to it; an unconfirmed account with that email is
// never linked (whoever made it may not own the address), and its owner is asked to sign
// in with the password and confirm first. Failing both, a new account (without a
// password, its email confirmed by GitHub) is made, joining any workspaces that invited
// that email.
//
// The OAuth callback here also finishes connecting an installation (github_install.go).
// Signing in from the CLI is in github_device.go.

package main

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// oauthStateCookie holds an OAuth flow's nonce in the browser that started it.
const oauthStateCookie = "tarmac_github_state"

// oauthState is an OAuth flow in progress, kept server-side so it can't be tampered with.
type oauthState struct {
	purpose      string // login, connect, or confirm (an installation awaiting a click)
	userID       string // connect: who started it; confirm: the only one who may confirm it
	workspaceID  string // connect, confirm: where the installation goes (confirm: empty for wherever they are)
	installation int64  // connect, confirm
	account      string // confirm: who the installation is on
	accountType  string
	next         string // login: where to go after
	redirect     string // where GitHub returns: the callback on the address this flow started at
	expires      time.Time
}

// githubInstallRedirect is where GitHub returns after an install that asks for the
// user's authorization: the app's first callback URL, the dashboard's own address.
func (s *server) githubInstallRedirect() string { return s.dashboardURL + "/github/callback" }

// githubCallback is the callback on the dashboard address r came to (DASHBOARD_URL, or
// one of DASHBOARD_HOSTS over HTTPS), or false at any other address. GitHub only returns
// to callback URLs registered on the app, so each address needs its own there.
func (s *server) githubCallback(r *http.Request) (string, bool) {
	_, origin, ok := webauthnRP(s.dashboardURL, r)
	return origin + "/github/callback", ok
}

// startOAuth sends the browser to GitHub to authorize, remembering why. GitHub returns
// to the dashboard address the flow started at, so the browser brings the flow's
// cookie (host-only) back with it.
func (s *server) startOAuth(w http.ResponseWriter, r *http.Request, st oauthState) {
	redirect, ok := s.githubCallback(r)
	if !ok {
		pageErr(w, badRequestf("GitHub can only be used from %s; open it there", s.dashboardURL))
		return
	}
	nonce, _ := newSecret("")
	st.redirect = redirect
	st.expires = time.Now().Add(10 * time.Minute)
	s.oauthStates.Store(nonce, st)
	setCookie(w, r, &http.Cookie{Name: oauthStateCookie, Value: nonce, HttpOnly: true, SameSite: http.SameSiteLaxMode,
		MaxAge: 600})
	http.Redirect(w, r, s.github.authorizeURL(st.redirect, nonce), http.StatusSeeOther)
}

// takeOAuthState returns the flow a callback belongs to, once.
func (s *server) takeOAuthState(r *http.Request) (oauthState, error) {
	nonce := r.URL.Query().Get("state")
	cookie, ok := requestCookie(r, oauthStateCookie)
	if nonce == "" || !ok || cookie != nonce {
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

// needGitHub reports whether GitHub is configured, and shows an error page if not.
func (s *server) needGitHub(w http.ResponseWriter) bool {
	if s.github == nil {
		pageErr(w, notFoundf("GitHub isn't available"))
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

// pageGitHubCallback finishes an OAuth flow: signing in, or connecting an installation.
// The flow's state is used up, whatever the outcome.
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
	clearCookie(w, r, oauthStateCookie)
	if e := r.URL.Query().Get("error"); e != "" {
		pageErr(w, badRequestf("GitHub didn't authorize: %s", strings.ReplaceAll(e, "_", " ")))
		return
	}
	ctx := r.Context()
	token, err := s.github.exchangeCode(ctx, r.URL.Query().Get("code"), st.redirect)
	if err != nil {
		pageErr(w, err)
		return
	}
	gu, err := s.github.user(ctx, token)
	if err != nil {
		pageErr(w, err)
		return
	}
	current := s.signedInBrowser(r)
	switch st.purpose {
	case "login":
		s.finishGitHubLogin(w, r, st, gu, current)
	case "connect":
		s.finishGitHubConnect(w, r, st, token, gu, current)
	default:
		pageErr(w, badRequestf("this GitHub sign-in didn't work; try again"))
	}
}

// signedInBrowser is who's signed in to the dashboard in the browser r came from, or
// nil. Only the session cookie counts: linking a GitHub account to an API token's user
// would let any token, read-only or about to expire, become a lasting full sign-in.
func (s *server) signedInBrowser(r *http.Request) *User {
	u, err := s.publicUser(r, true)
	if err != nil {
		return nil
	}
	return &u
}

// finishGitHubLogin signs GitHub user gu in, as the first factor only: unless someone
// is signed in already (whose account it links instead), it starts a pending sign-in
// that goes on to the second factor, then to st.next.
func (s *server) finishGitHubLogin(w http.ResponseWriter, r *http.Request, st oauthState, gu ghUser, current *User) {
	u, err := s.githubSignIn(r.Context(), gu, current)
	if errors.Is(err, errIdentityNeedsPassword) && current == nil {
		s.askPasswordForIdentity(w, r, u, gu, st.next)
		return
	}
	if err != nil {
		s.auditAs(r, User{Email: gu.Email}, "", "account.login", "github:"+gu.Login, http.StatusForbidden, map[string]any{"error": err.Error()})
		pageErr(w, err)
		return
	}
	to := st.next
	if current == nil {
		if to, err = s.startPending(w, r, u, viaGitHub, st.next, false); err != nil {
			pageErr(w, err)
			return
		}
	}
	s.auditAs(r, u, "", "account.login", u.Email, http.StatusOK, map[string]any{"via": "github", "github": gu.Login, "second_factor": "pending"})
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// finishGitHubConnect checks that the person who started connecting is the one signed
// in, and that their GitHub account administers the installation st names, then asks
// them to confirm connecting it to st's workspace (pageConfirmInstall). Nothing is
// connected or moved until they confirm, with a POST: this callback is a GET that any
// site can send a signed-in browser through. It also links their GitHub account, best
// effort, so they can sign in with it.
func (s *server) finishGitHubConnect(w http.ResponseWriter, r *http.Request, st oauthState, token string, gu ghUser, current *User) {
	if current == nil || current.ID != st.userID {
		pageErr(w, &apiError{http.StatusForbidden, "sign in as the person who started connecting GitHub"})
		return
	}
	ctx := r.Context()
	in, err := s.verifyInstallation(ctx, token, *current, st)
	if err != nil {
		s.auditAs(r, *current, st.workspaceID, "github.connect", strconv.FormatInt(st.installation, 10), http.StatusForbidden, map[string]any{"error": err.Error()})
		pageErr(w, err)
		return
	}
	if current.EmailVerified {
		s.linkIdentity(ctx, *current, gu) // best effort: they can sign in with GitHub next time
	}
	var slug string
	s.db.QueryRow(ctx, `SELECT slug FROM workspaces WHERE id = $1`, st.workspaceID).Scan(&slug)
	setWorkspaceCookie(w, r, slug)
	s.awaitConfirmation(w, r, in, current.ID, st.workspaceID)
}

// githubSignIn finds or makes the account for a GitHub user. current is who's already
// signed in, if anyone: their account gets the GitHub account linked, if its email is
// confirmed. Otherwise the account linked to it, or else the one with its verified
// email (which gets it linked, if that account's email is confirmed too), signs in;
// failing both, a new account is made. A link a password reset unconfirmed signs in as
// identityRule says: confirmed on the way, or refused with errIdentityNeedsPassword
// (and the account it's linked to).
func (s *server) githubSignIn(ctx context.Context, gu ghUser, current *User) (User, error) {
	gu.Email = strings.ToLower(strings.TrimSpace(gu.Email)) // stored lowercase, like every account's
	var u User
	var confirmed bool
	subject := strconv.FormatInt(gu.ID, 10)
	err := s.db.QueryRow(ctx, `SELECT `+userColumnsU+`, i.confirmed FROM user_identities i JOIN users u ON u.id = i.user_id
		WHERE i.provider = 'github' AND i.subject = $1`, subject).Scan(append(scanUser(&u), &confirmed)...)
	switch {
	case err == nil:
		if current != nil && current.ID != u.ID {
			return u, conflictf("GitHub account %s is linked to another tarmac account", gu.Login)
		}
		switch identityRule(confirmed, u, gu.Email, current) {
		case identityConfirms:
			by := u // the account as read just now, or the session of its owner signed in here
			if current != nil {
				by = *current
			}
			return u, s.confirmIdentity(ctx, by, subject)
		case identityNeedsPassword:
			return u, errIdentityNeedsPassword
		}
		return u, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return u, err
	case current != nil:
		if err := needVerified(*current); err != nil {
			return u, err
		}
		if err := s.linkIdentity(ctx, *current, gu); err != nil {
			if uniqueViolation(err, "user_identities_provider_user_id_key") {
				return u, conflictf("your tarmac account is already linked to another GitHub account")
			}
			return u, err
		}
		return *current, nil
	case gu.Email == "" || !validEmail(gu.Email):
		return u, badRequestf("your GitHub account has no verified primary email, which tarmac needs")
	}

	// An account with that email: link it, if its owner proved the address too.
	err = s.db.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE email = $1`, gu.Email).Scan(scanUser(&u)...)
	if err == nil {
		if err := linkableByEmail(u); err != nil {
			return User{}, err
		}
		return u, s.linkIdentity(ctx, u, gu)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return u, err
	}
	return s.githubSignUp(ctx, gu)
}

// linkableByEmail says whether GitHub sign-in may link to existing account u because
// their emails match: only when u's email is confirmed. Otherwise whoever made u may
// not own the address, and linking would hand them the GitHub user's sign-ins.
func linkableByEmail(u User) error {
	if !u.EmailVerified {
		return &apiError{http.StatusForbidden, u.Email + " already has a tarmac account that isn't confirmed yet. " +
			"Sign in with its password (or reset it), confirm your email, then connect GitHub."}
	}
	return nil
}

// githubSignUp makes a new account for GitHub user gu, linked to it, and puts it in the
// workspaces that invited its email, or in a new one. With TARMAC_SIGNUP=invite, only
// the first user or an invited email may sign up.
func (s *server) githubSignUp(ctx context.Context, gu ghUser) (User, error) {
	var (
		u              User
		err            error
		users, invites int
	)
	if err := s.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM users),
		(SELECT count(*) FROM invitations i WHERE i.email = $1 AND i.accepted_at IS NULL AND i.expires_at > now() AND `+inviterStillAllowed+`)`, gu.Email).Scan(&users, &invites); err != nil {
		return u, err
	}
	if users > 0 && invites == 0 && inviteOnly() {
		return u, &apiError{http.StatusForbidden, "signups are by invitation only, and " + gu.Email + " has no invitation"}
	}
	name := gu.Name
	if name == "" {
		name = gu.Login
	}
	// GitHub verified the email. An uninvited signup may make workspaces of its own.
	if u, err = s.createUser(ctx, newAccount{Email: gu.Email, Name: name, Verified: true, CreatesWorkspaces: invites == 0}); err != nil {
		return u, err
	}
	if err := s.linkIdentity(ctx, u, gu); err != nil {
		return u, err
	}
	if invites > 0 {
		err = s.acceptInvitationsFor(ctx, u)
	} else {
		_, err = s.createWorkspace(ctx, u, u.Name+"'s workspace")
	}
	s.writeAudit(nil, u, "", "dashboard", "account.signup", u.Email, http.StatusCreated, map[string]any{"via": "github", "github": gu.Login})
	return u, err
}

// acceptInvitationsFor accepts every pending invitation to the user's (verified) email.
func (s *server) acceptInvitationsFor(ctx context.Context, u User) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error { return acceptInvitationsTx(ctx, tx, u) })
}

// acceptInvitationsTx accepts, in tx, every pending invitation to u's email, which the
// caller has made sure u controls, whose sender may still invite at its role. Only
// those are marked accepted; it never changes the role of an existing member.
func acceptInvitationsTx(ctx context.Context, tx pgx.Tx, u User) error {
	_, err := tx.Exec(ctx, `WITH accepted AS (
			UPDATE invitations i SET accepted_at = now()
			WHERE i.email = $1 AND i.accepted_at IS NULL AND i.expires_at > now() AND `+inviterStillAllowed+`
			RETURNING i.workspace_id, i.role
		)
		INSERT INTO memberships (workspace_id, user_id, role) SELECT workspace_id, $2, role FROM accepted
		ON CONFLICT (workspace_id, user_id) DO NOTHING`, u.Email, u.ID)
	return err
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
		case identityConfirmation:
			expires = x.expires
		}
		if time.Now().After(expires) {
			s.oauthStates.Delete(k)
		}
		return true
	})
}
