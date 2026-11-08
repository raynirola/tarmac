// The account API: signing up, signing in and out, the signed-in user, and their API
// tokens. Signing in takes a second factor (api_2fa.go). Password changes and resets
// are in account.go and password.go.

package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// signup creates a password account; see signUp. Signups for one email are limited
// (authLimits) before anything is hashed.
func (s *server) signup(ctx context.Context, req signupRequest) (User, error) {
	if err := s.authLimits.signup(req.Email); err != nil {
		return User{}, err
	}
	return signUp(ctx, s, req, inviteOnly())
}

// inviteOnly reports whether only invited people may sign up (TARMAC_SIGNUP=invite);
// the first account always can.
func inviteOnly() bool { return os.Getenv("TARMAC_SIGNUP") == "invite" }

// signupRequest is what someone signing up with a password gives.
type signupRequest struct {
	Email, Name, Password string
	Invite                string // an invitation's token, if they were invited
	ClientIP              string // where the request came from, for the limits on confirmation emails
}

// pendingInvite is an invitation that can still be accepted.
type pendingInvite struct {
	Email string // who it's for
	Role  string
}

// signupStore is the storage signUp works through. The server is one; tests use a fake
// to check what happens, and in what order.
type signupStore interface {
	anyUsers(ctx context.Context) (bool, error)
	pendingInvitation(ctx context.Context, token string) (pendingInvite, error)
	mayEmail(ctx context.Context, ip, email string) error
	createUser(ctx context.Context, a newAccount) (User, error)
	createWorkspace(ctx context.Context, u User, name string) (Workspace, error)
	sendVerification(ctx context.Context, u User) error
}

// signUp creates a password account. Everything that can refuse it is checked before
// the account exists: the email and password, invite-only signups, the invitation
// (which must be pending and for this email) and the limits on confirmation emails. The
// first account on an install is confirmed from the start and gets its own workspace.
// Anyone else gets a confirmation email. An uninvited account gets its own workspace now
// and may make more; an invited one joins nothing until its owner, once confirmed,
// accepts the invitation.
func signUp(ctx context.Context, st signupStore, req signupRequest, inviteOnly bool) (User, error) {
	email, err := checkCredentials(req.Email, req.Password)
	if err != nil {
		return User{}, err
	}
	existing, err := st.anyUsers(ctx)
	if err != nil {
		return User{}, err
	}
	invite := strings.TrimSpace(req.Invite)
	switch {
	case invite != "":
		inv, err := st.pendingInvitation(ctx, invite)
		if err != nil {
			return User{}, err
		}
		if err := inviteFits(inv, email); err != nil {
			return User{}, err
		}
	case existing && inviteOnly:
		return User{}, &apiError{http.StatusForbidden, "signups are by invitation only"}
	}
	if existing { // the first account is the only one not sent a confirmation email
		if err := st.mayEmail(ctx, req.ClientIP, email); err != nil {
			return User{}, err
		}
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = strings.SplitN(email, "@", 2)[0]
	}
	u, err := st.createUser(ctx, newAccount{Email: email, Name: name, Password: req.Password,
		Verified: !existing, CreatesWorkspaces: invite == ""})
	if errors.Is(err, errExists) {
		return u, conflictf("%s already has an account; sign in instead", email)
	}
	if err != nil {
		return u, err
	}
	if invite == "" {
		if _, err := st.createWorkspace(ctx, u, u.Name+"'s workspace"); err != nil {
			return u, err
		}
	}
	if !u.EmailVerified {
		if err := st.sendVerification(ctx, u); err != nil { // they can ask again from the dashboard
			slog.Warn("sending the confirmation email", "user", u.ID, "err", err)
		}
	}
	return u, nil
}

// inviteFits checks that invitation inv is for email.
func inviteFits(inv pendingInvite, email string) error {
	if !strings.EqualFold(inv.Email, email) {
		return &apiError{http.StatusForbidden, "that invitation is for " + inv.Email + "; sign up with that address"}
	}
	return nil
}

// anyUsers reports whether any account exists yet.
func (s *server) anyUsers(ctx context.Context) (bool, error) {
	var exists bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users)`).Scan(&exists)
	return exists, err
}

// pendingInvitation is the invitation with this token, if it's still pending.
func (s *server) pendingInvitation(ctx context.Context, token string) (pendingInvite, error) {
	var inv pendingInvite
	err := s.db.QueryRow(ctx, `SELECT i.email, i.role FROM invitations i WHERE i.token_hash = $1 AND i.accepted_at IS NULL AND i.expires_at > now() AND `+inviterStillAllowed,
		hashSecret(token)).Scan(&inv.Email, &inv.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		return inv, errNoInvitation
	}
	return inv, err
}

// errNoInvitation answers an invitation token that can't be used.
var errNoInvitation = notFoundf("that invitation doesn't exist, was used, or expired")

// handleSignup creates an account from {"email", "name"?, "password", "invite"?} and
// answers with a challenge for enrolling its first second factor (handleEnrollTOTP),
// after which it gets an API token.
func (s *server) handleSignup(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email, Name, Password, Invite string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	u, err := s.signup(r.Context(), signupRequest{Email: req.Email, Name: req.Name, Password: req.Password,
		Invite: req.Invite, ClientIP: clientIP(r)})
	if err != nil {
		writeErr(w, err)
		return
	}
	s.auditAs(r, u, "", "account.signup", u.Email, http.StatusCreated, nil)
	s.respondWithChallenge(w, r, u, viaPassword, http.StatusCreated)
}

// handleLogin checks an email and password and answers with a challenge for the second
// factor (handleSecondFactor), which gets the API token; an account with no factor yet
// gets an enrollment-required error carrying a challenge to enroll with.
func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email, Password, TokenName string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	key := s.logins.key(r, req.Email)
	if s.logins.blocked(key) {
		writeErr(w, &apiError{http.StatusTooManyRequests, "too many failed sign-ins; try again in a few minutes"})
		return
	}
	u, err := s.authenticateUser(r.Context(), req.Email, req.Password, clientIP(r))
	if err != nil && err != errBadLogin { // limited or busy: not a failed sign-in
		writeErr(w, err)
		return
	}
	if err != nil {
		s.logins.fail(key)
		s.auditAs(r, User{Email: strings.ToLower(req.Email)}, "", "account.login", req.Email, http.StatusUnauthorized, nil)
		writeErr(w, err)
		return
	}
	s.auditAs(r, u, "", "account.login", u.Email, http.StatusOK, map[string]any{"second_factor": "pending"})
	s.respondWithChallenge(w, r, u, viaPassword, http.StatusOK)
}

// respondWithToken makes an API token named tokenName for u, as ask asks (a sign-in
// that proved both factors asks with SignIn), and responds with tokenResponse.
func (s *server) respondWithToken(w http.ResponseWriter, r *http.Request, u User, tokenName string, ask tokenAsk, status int) {
	resp, err := s.tokenResponse(r, u, tokenName, ask)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, status, resp)
}

// tokenResponse makes an API token named tokenName for u, as ask asks, lasting the
// default lifetime (TARMAC_TOKEN_DAYS), and returns what a sign-in answers: the token,
// when it expires, u and u's workspaces.
func (s *server) tokenResponse(r *http.Request, u User, tokenName string, ask tokenAsk) (map[string]any, error) {
	t, token, err := s.newTokenFor(r.Context(), principal{User: u}, tokenName, ask)
	if err != nil {
		return nil, err
	}
	workspaces, err := s.workspacesFor(r.Context(), u.ID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"token": token, "expires_at": t.ExpiresAt, "user": u, "workspaces": workspaces}, nil
}

// handleLogout revokes the token or session the request used, and closes the streams
// and shells it holds open.
func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	if p.TokenID != "" {
		s.db.Exec(r.Context(), `DELETE FROM api_tokens WHERE id = $1`, p.TokenID)
	}
	if token := requestSession(r); token != "" {
		s.db.Exec(r.Context(), `DELETE FROM sessions WHERE token_hash = $1`, hashSecret(token))
	}
	s.revoked(p.User.ID)
	w.WriteHeader(http.StatusNoContent)
}

// handleMe returns the signed-in user and their workspaces.
func (s *server) handleMe(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	workspaces, err := s.workspacesFor(r.Context(), p.User.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": p.User, "workspaces": workspaces})
}

// handleListTokens lists the signed-in user's API tokens, marking the one in use.
func (s *server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	tokens, err := s.listTokens(r.Context(), p.User.ID, p.TokenID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tokens)
}

// createTokenRequest asks for an API token: its name, its scope (full, the default, or
// read) and how many days it lasts (default TARMAC_TOKEN_DAYS). A token asking gets at
// most its own scope and lifetime.
type createTokenRequest struct {
	Name          string `json:"name"`
	Scope         string `json:"scope,omitempty"`
	ExpiresInDays int    `json:"expires_in_days,omitempty"`
}

// createdToken is a new API token, with its secret, shown once.
type createdToken struct {
	APIToken
	Token string `json:"token"`
}

// handleCreateToken makes a token for CI and the like; the plaintext is returned once.
// It takes a recent sign-in (needRecent).
func (s *server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	if err := needRecent(p, time.Now()); err != nil {
		writeErr(w, err)
		return
	}
	var req createTokenRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Name = strings.TrimSpace(req.Name); req.Name == "" {
		writeErr(w, badRequestf("name the token, e.g. github-actions"))
		return
	}
	scope, err := parseScope(req.Scope)
	if err != nil {
		writeErr(w, err)
		return
	}
	t, token, err := s.newTokenFor(r.Context(), p, req.Name, tokenAsk{Scope: scope, Days: req.ExpiresInDays})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, createdToken{t, token})
}

// handleDeleteToken revokes one of the signed-in user's API tokens.
func (s *server) handleDeleteToken(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	if err := s.revokeToken(r.Context(), p.User.ID, r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
