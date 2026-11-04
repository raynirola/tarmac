package main

// The signed-in user's own settings: their name and password. API tokens are theirs too,
// and are listed with them on the dashboard's account page.

import (
	"context"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

func (s *server) setName(ctx context.Context, userID, name string) error {
	name = strings.TrimSpace(name)
	if len(name) > 100 {
		return badRequestf("names are at most 100 characters")
	}
	_, err := s.db.Exec(ctx, `UPDATE users SET name = $2 WHERE id = $1`, userID, name)
	return err
}

func (s *server) hasPassword(ctx context.Context, userID string) (bool, error) {
	var has bool
	err := s.db.QueryRow(ctx, `SELECT password_hash IS NOT NULL AND password_hash <> '' FROM users WHERE id = $1`, userID).Scan(&has)
	return has, err
}

// changePassword checks the current password (unless the account has none, like one made
// with GitHub), and signs out the user's dashboard sessions other than keepSession (a
// session token; empty signs out all of them). API tokens keep working.
func (s *server) changePassword(ctx context.Context, userID, current, password, keepSession string) error {
	if len(password) < minPasswordLen {
		return badRequestf("passwords are at least %d characters", minPasswordLen)
	}
	var hash string
	if err := s.db.QueryRow(ctx, `SELECT COALESCE(password_hash, '') FROM users WHERE id = $1`, userID).Scan(&hash); err != nil {
		return err
	}
	if hash != "" && bcrypt.CompareHashAndPassword([]byte(hash), []byte(current)) != nil {
		return badRequestf("the current password isn't right")
	}
	newHash, err := bcrypt.GenerateFromPassword([]byte(password), 12)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE id = $1`, userID, string(newHash)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1 AND token_hash <> $2`, userID, hashSecret(keepSession))
		return err
	})
}

// handleUpdateMe takes {"name"}.
func (s *server) handleUpdateMe(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	var req struct{ Name string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.setName(r.Context(), p.User.ID, req.Name); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleChangePassword takes {"current_password", "password"}; it signs out every
// dashboard session.
func (s *server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	var req struct {
		Current  string `json:"current_password"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.changePassword(r.Context(), p.User.ID, req.Current, req.Password, ""); err != nil {
		writeErr(w, err)
		return
	}
	s.auditAs(r, p.User, "", "account.password_changed", p.User.Email, http.StatusOK, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) pageAccount(w http.ResponseWriter, r *http.Request) {
	s.renderAccount(w, r, map[string]any{})
}

func (s *server) renderAccount(w http.ResponseWriter, r *http.Request, data map[string]any) {
	ctx := r.Context()
	p, _ := principalFrom(ctx)
	has, err := s.hasPassword(ctx, p.User.ID)
	if err != nil {
		pageErr(w, err)
		return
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
	data["Title"], data["HasPassword"] = "Account", has
	s.render(w, r, accountPage, data)
}

func (s *server) actionUpdateProfile(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	err := s.setName(r.Context(), p.User.ID, r.FormValue("name"))
	done(w, r, "/account", err, "Saved.")
}

func (s *server) actionChangePassword(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	keep := ""
	if c, err := r.Cookie(sessionCookie); err == nil {
		keep = c.Value
	}
	err := s.changePassword(r.Context(), p.User.ID, r.FormValue("current"), r.FormValue("password"), keep)
	if err == nil {
		s.auditAs(r, p.User, "", "account.password_changed", p.User.Email, http.StatusOK, nil)
	}
	done(w, r, "/account", err, "Password changed. Your other dashboard sessions are signed out.")
}

var accountPage = page(accountHTML)

const accountHTML = `{{define "crumbs"}}<span class="sep">/</span><span>Account</span>{{end}}
{{define "content"}}
<h1>Account</h1>
{{with .NewToken}}<p class="flash">New API token "{{$.NewTokenName}}". Copy it now; it isn't shown again:<br><code>{{.}}</code><br>Use it as <code>TARMAC_TOKEN</code> in CI.</p>{{end}}
<h2>Profile</h2>
<div class="card rows">
<form class="row" method="post" action="/account/profile">
  <div class="what"><strong>Name</strong><span>Shown to your teammates.</span></div>
  <div class="how"><input name="name" value="{{.Me.User.Name}}" aria-label="Name" autocomplete="name" placeholder="Your name"><button>Save</button></div></form>
<div class="row"><div class="what"><strong>Email</strong><span>{{.Me.User.Email}}</span></div></div>
<div class="row"><div class="what"><strong>Password</strong><span>{{if .HasPassword}}Changing it signs out your other dashboard sessions.{{else}}You sign in with GitHub. Set a password to sign in with your email too.{{end}}</span></div>
  <div class="how"><button type="button" data-modal="password">{{if .HasPassword}}Change password{{else}}Set a password{{end}}</button></div></div>
</div>
<dialog class="modal" id="password" aria-labelledby="password-title"><form class="form" method="post" action="/account/password">
  <h2 id="password-title">{{if .HasPassword}}Change password{{else}}Set a password{{end}}</h2>
  <input type="hidden" name="username" value="{{.Me.User.Email}}" autocomplete="username">
  {{if .HasPassword}}<label>Current password<input name="current" type="password" autocomplete="current-password" required></label>{{end}}
  <label>New password (10+ characters)<input name="password" type="password" autocomplete="new-password" minlength="10" required></label>
  <p class="hint">Your other dashboard sessions are signed out. API tokens keep working.</p>
  {{template "modal-actions" "Save password"}}</form></dialog>
<div class="section-head"><h2 id="tokens">API tokens</h2><button type="button" data-modal="new-token">Create token</button></div>
{{if .Tokens}}<div class="card"><table><tr><th>Token</th><th>Created</th><th>Last used</th><th></th></tr>
{{range .Tokens}}<tr><td>{{.Name}} <code class="muted">{{.ID}}</code></td><td class="muted">{{ago .CreatedAt}}</td><td class="muted">{{with .LastUsedAt}}{{ago .}}{{else}}never{{end}}</td>
<td class="end"><details class="menu row-menu"><summary class="kebab" aria-label="Actions for {{.Name}}">⋯</summary><div class="menu-body">
  <form method="post" action="/account/tokens/{{.ID}}/revoke" onsubmit="return confirm('Revoke ' + {{.Name}} + '? Anything using it stops working.')"><button class="link bad">Revoke</button></form></div></details></td></tr>{{end}}
</table></div>{{else}}<p class="muted">No tokens yet. Create one for CI, or sign in from a terminal with <code>tarmac login</code>.</p>{{end}}
<dialog class="modal" id="new-token" aria-labelledby="new-token-title"><form class="form" method="post" action="/account/tokens">
  <h2 id="new-token-title">Create an API token</h2>
  <label>Name<input name="name" placeholder="e.g. github-actions"></label>
  <p class="hint">It acts as you. It's shown once, right after.</p>
  {{template "modal-actions" "Create token"}}</form></dialog>
{{end}}`
