// The signed-in user's own settings: their name and password. API tokens, linked
// GitHub accounts (github_identities.go) and second factors are theirs too, and are
// listed with them on the dashboard's account page (web/account.html); their API is in
// auth_handlers.go, the two-factor pages in dashboard_2fa.go.

package main

import (
	"context"
	_ "embed"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// setName changes user u's name (trimmed; at most 100 characters), if u is still at
// the credentials epoch it was read at: a rename already under way when the account was
// recovered (which resets the name) can't land after.
func (s *server) setName(ctx context.Context, u User, name string) error {
	name = strings.TrimSpace(name)
	if len(name) > 100 {
		return badRequestf("names are at most 100 characters")
	}
	tag, err := s.db.Exec(ctx, `UPDATE users SET name = $2 WHERE id = $1 AND credentials_epoch = $3`, u.ID, name, u.Epoch)
	return credentialWritten(tag, err)
}

// hasPassword reports whether a user can sign in with a password (accounts made with
// GitHub may have none).
func (s *server) hasPassword(ctx context.Context, userID string) (bool, error) {
	var has bool
	err := s.db.QueryRow(ctx, `SELECT password_hash IS NOT NULL AND password_hash <> '' FROM users WHERE id = $1`, userID).Scan(&has)
	return has, err
}

// changePassword checks the current password (unless the account has none, like one made
// with GitHub), and signs the user out everywhere but the request making the change:
// every dashboard session other than keepSession (a session's secret) ends, and every
// API token other than keepToken (a token's ID) is revoked. Empty keeps none. u is the
// account as the request was authenticated: if it was signed out everywhere since, the
// change is refused (errCredentialsChanged).
func (s *server) changePassword(ctx context.Context, u User, current, password, keepSession, keepToken string) error {
	if len(password) < minPasswordLen {
		return badRequestf("passwords are at least %d characters", minPasswordLen)
	}
	if err := s.authLimits.account(u.ID); err != nil { // before anything is looked up or hashed
		return err
	}
	var hash string
	if err := s.db.QueryRow(ctx, `SELECT COALESCE(password_hash, '') FROM users WHERE id = $1`, u.ID).Scan(&hash); err != nil {
		return err
	}
	if hash != "" {
		match, err := passwordMatches(ctx, hash, current)
		if err != nil {
			return err
		}
		if !match {
			return badRequestf("the current password isn't right")
		}
	}
	newHash, err := hashPassword(ctx, password)
	if err != nil {
		return err
	}
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := setPassword(ctx, tx, u, newHash); err != nil {
			return err
		}
		_, err := signOutEverywhere(ctx, tx, u.ID, keepSession, keepToken)
		return err
	})
	if err == nil {
		s.revoked(u.ID)
	}
	return err
}

// requestSession is the session secret a request was made with, bound to where it was
// sent (boundSession), if it came with one where sessions are accepted. Its hash is the
// session's stored one.
func requestSession(r *http.Request) string {
	token, _ := requestCookie(r, sessionCookie, "/")
	scope, ok := sessionScope(r)
	if token == "" || !ok {
		return ""
	}
	return boundSession(scope, token)
}

// handleUpdateMe takes {"name"}.
func (s *server) handleUpdateMe(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	var req struct{ Name string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.setName(r.Context(), p.User, req.Name); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleChangePassword takes {"current_password", "password"}; it signs out every
// session and revokes every API token except the one the request came with. It takes a
// recent sign-in (needRecent).
func (s *server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	if err := needRecent(p, time.Now()); err != nil {
		writeErr(w, err)
		return
	}
	var req struct {
		Current  string `json:"current_password"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	keepSession := ""
	if p.TokenID == "" {
		keepSession = requestSession(r)
	}
	if err := s.changePassword(r.Context(), p.User, req.Current, req.Password, keepSession, p.TokenID); err != nil {
		writeErr(w, err)
		return
	}
	s.auditAs(r, p.User, "", "account.password_changed", p.User.Email, http.StatusOK, nil)
	w.WriteHeader(http.StatusNoContent)
}

// pageAccount shows the dashboard's account page.
func (s *server) pageAccount(w http.ResponseWriter, r *http.Request) {
	s.renderAccount(w, r, map[string]any{})
}

// renderAccount renders the account page with data, plus the user's API tokens, linked
// GitHub accounts, second factors, and whether they have a password.
func (s *server) renderAccount(w http.ResponseWriter, r *http.Request, data map[string]any) {
	ctx := r.Context()
	p, _ := principalFrom(ctx)
	has, err := s.hasPassword(ctx, p.User.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	if data["Tokens"], err = s.listTokens(ctx, p.User.ID, ""); err != nil {
		pageErr(w, err)
		return
	}
	if data["Identities"], err = s.identities(ctx, p.User.ID); err != nil {
		pageErr(w, err)
		return
	}
	data["GitHub"] = s.github != nil
	if data["Factors"], err = s.factorsOf(ctx, p.User.ID); err != nil {
		pageErr(w, err)
		return
	}
	_, _, data["PasskeysHere"] = webauthnRP(s.dashboardURL, r)
	data["Recent"] = needRecent(p, time.Now()) == nil
	def, most := tokenLifetimes()
	data["Title"], data["HasPassword"] = "Account", has
	data["TokenDays"], data["TokenMaxDays"] = int(def.Hours()/24), int(most.Hours()/24)
	s.render(w, r, accountPage, data)
}

// actionUpdateProfile saves the account page's name form.
func (s *server) actionUpdateProfile(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	err := s.setName(r.Context(), p.User, r.FormValue("name"))
	done(w, r, "/account", err, "Saved.")
}

// actionChangePassword changes or sets the password from the account page, keeping
// the current dashboard session and signing out the others. It takes a recent sign-in.
func (s *server) actionChangePassword(w http.ResponseWriter, r *http.Request) {
	if !s.needRecentPage(w, r) {
		return
	}
	p, _ := principalFrom(r.Context())
	err := s.changePassword(r.Context(), p.User, r.FormValue("current"), r.FormValue("password"), requestSession(r), "")
	if err == nil {
		s.auditAs(r, p.User, "", "account.password_changed", p.User.Email, http.StatusOK, nil)
	}
	done(w, r, "/account", err, "Password changed. You're signed out everywhere else, and your API tokens are revoked.")
}

// accountPage is the account page's template.
var accountPage = page(accountHTML)

// accountHTML is the account page: profile, password and API tokens.
//
//go:embed web/account.html
var accountHTML string
