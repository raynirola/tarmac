// The account API: signing up, signing in and out, the signed-in user, and their API
// tokens. Password changes and resets are in account.go and password.go.

package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// signup creates a user, who joins a workspace through an invitation or gets a new one
// of their own. TARMAC_SIGNUP=invite allows only invited signups (and the first account).
func (s *server) signup(ctx context.Context, email, name, password, invite string) (User, error) {
	email, err := checkCredentials(email, password)
	if err != nil {
		return User{}, err
	}
	var users int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&users); err != nil {
		return User{}, err
	}
	if users > 0 && invite == "" && os.Getenv("TARMAC_SIGNUP") == "invite" {
		return User{}, &apiError{http.StatusForbidden, "signups are by invitation only"}
	}
	if name == "" {
		name = strings.SplitN(email, "@", 2)[0]
	}
	u, err := s.createUser(ctx, email, name, password)
	if errors.Is(err, errExists) {
		return u, conflictf("%s already has an account; sign in instead", email)
	}
	if err != nil {
		return u, err
	}
	return u, s.placeNewUser(ctx, u, invite)
}

// placeNewUser gives a new account its first workspace: the inviting one, or a new one
// of its own.
func (s *server) placeNewUser(ctx context.Context, u User, invite string) error {
	var err error
	if invite != "" {
		_, err = s.acceptInvitation(ctx, u, invite)
	} else {
		_, err = s.createWorkspace(ctx, u, u.Name+"'s workspace")
	}
	return err
}

// handleSignup creates an account from {"email", "name"?, "password", "invite"?} and
// signs it in, returning an API token for the CLI.
func (s *server) handleSignup(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email, Name, Password, Invite string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	u, err := s.signup(r.Context(), req.Email, req.Name, req.Password, req.Invite)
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
