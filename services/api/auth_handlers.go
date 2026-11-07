// The account API: signing up, signing in and out, the signed-in user, and their API
// tokens. Password changes and resets are in account.go and password.go.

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

// signup creates a password account; see signUp.
func (s *server) signup(ctx context.Context, req signupRequest) (User, error) {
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
	err := s.db.QueryRow(ctx, `SELECT email, role FROM invitations WHERE token_hash = $1 AND accepted_at IS NULL AND expires_at > now()`,
		hashSecret(token)).Scan(&inv.Email, &inv.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		return inv, errNoInvitation
	}
	return inv, err
}

// errNoInvitation answers an invitation token that can't be used.
var errNoInvitation = notFoundf("that invitation doesn't exist, was used, or expired")

// handleSignup creates an account from {"email", "name"?, "password", "invite"?} and
// signs it in, returning an API token for the CLI.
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
	s.respondWithToken(w, r, u, "tarmac CLI", http.StatusCreated)
}

// handleLogin exchanges an email and password for an API token.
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
	u, err := s.authenticateUser(r.Context(), req.Email, req.Password)
	if err != nil {
		s.logins.fail(key)
		s.auditAs(r, User{Email: strings.ToLower(req.Email)}, "", "account.login", req.Email, http.StatusUnauthorized, nil)
		writeErr(w, err)
		return
	}
	if req.TokenName == "" {
		req.TokenName = "tarmac CLI"
	}
	s.auditAs(r, u, "", "account.login", u.Email, http.StatusOK, map[string]any{"token": req.TokenName})
	s.respondWithToken(w, r, u, req.TokenName, http.StatusOK)
}

// respondWithToken makes an API token named tokenName for u and responds with it, u and
// u's workspaces.
func (s *server) respondWithToken(w http.ResponseWriter, r *http.Request, u User, tokenName string, status int) {
	_, token, err := s.createAPIToken(r.Context(), u.ID, tokenName)
	if err != nil {
		writeErr(w, err)
		return
	}
	workspaces, err := s.workspacesFor(r.Context(), u.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, status, map[string]any{"token": token, "user": u, "workspaces": workspaces})
}

// handleLogout revokes the token or session the request used.
func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	if p.TokenID != "" {
		s.db.Exec(r.Context(), `DELETE FROM api_tokens WHERE id = $1`, p.TokenID)
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.db.Exec(r.Context(), `DELETE FROM sessions WHERE token_hash = $1`, hashSecret(c.Value))
	}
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

// APIToken is an API token as its owner sees it: never its secret.
type APIToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Current    bool       `json:"current,omitempty"`
}

// handleListTokens lists the signed-in user's API tokens, marking the one in use.
func (s *server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	rows, err := s.db.Query(r.Context(), `SELECT id, name, created_at, last_used_at FROM api_tokens WHERE user_id = $1 ORDER BY created_at`, p.User.ID)
	var tokens []APIToken
	if err == nil {
		tokens, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (APIToken, error) {
			var t APIToken
			err := row.Scan(&t.ID, &t.Name, &t.CreatedAt, &t.LastUsedAt)
			t.Current = t.ID == p.TokenID
			return t, err
		})
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tokens)
}

// handleCreateToken makes a token for CI and the like; the plaintext is returned once.
func (s *server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	var req struct{ Name string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Name = strings.TrimSpace(req.Name); req.Name == "" {
		writeErr(w, badRequestf("name the token, e.g. github-actions"))
		return
	}
	p, _ := principalFrom(r.Context())
	id, token, err := s.createAPIToken(r.Context(), p.User.ID, req.Name)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": id, "name": req.Name, "token": token})
}

// handleDeleteToken revokes one of the signed-in user's API tokens.
func (s *server) handleDeleteToken(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	tag, err := s.db.Exec(r.Context(), `DELETE FROM api_tokens WHERE id = $1 AND user_id = $2`, r.PathValue("id"), p.User.ID)
	if err == nil && tag.RowsAffected() == 0 {
		err = notFoundf("you have no token %s", r.PathValue("id"))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
