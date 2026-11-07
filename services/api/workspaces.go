// Workspaces, members and invitations.

package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// invitationLifetime is how long an invitation link works.
const invitationLifetime = 7 * 24 * time.Hour

// Member is a member of a workspace, with their role there.
type Member struct {
	UserID    string    `json:"user_id"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"joined_at"`
}

// Invitation is a pending invitation to a workspace. Its link (Token, URL) is only
// returned when it's created.
type Invitation struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Token     string    `json:"token,omitempty"` // only when it's created
	URL       string    `json:"url,omitempty"`
	Emailed   bool      `json:"emailed,omitempty"` // a copy of the link went to Email
}

// createWorkspace makes a workspace owned by u, with a slug derived from its name.
func (s *server) createWorkspace(ctx context.Context, u User, name string) (w Workspace, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		w, err = insertWorkspace(ctx, tx, u, name)
		return err
	})
	return w, err
}

// insertWorkspace makes a workspace owned by u in tx, with a slug derived from its name.
func insertWorkspace(ctx context.Context, tx querier, u User, name string) (Workspace, error) {
	name = strings.TrimSpace(name)
	base := slugify(name)
	if base == "" {
		base = "workspace"
	}
	w := Workspace{ID: "ws_" + newID(), Name: name, Role: "owner"}
	for attempt := 0; ; attempt++ {
		w.Slug = base
		if attempt > 0 {
			w.Slug = base + "-" + newID()[:4]
		}
		tag, err := tx.Exec(ctx, `INSERT INTO workspaces (id, slug, name) VALUES ($1, $2, $3) ON CONFLICT (slug) DO NOTHING`, w.ID, w.Slug, w.Name)
		if err != nil {
			return w, err
		}
		if tag.RowsAffected() == 1 {
			break
		}
	}
	_, err := tx.Exec(ctx, `INSERT INTO memberships (workspace_id, user_id, role) VALUES ($1, $2, 'owner')`, w.ID, u.ID)
	return w, err
}

// mayCreateWorkspace checks that u may create a workspace of their own (beyond the one a
// signup gets); see workspaceAllowed.
func (s *server) mayCreateWorkspace(ctx context.Context, u User) error {
	var operator, creates bool
	if err := s.db.QueryRow(ctx, `SELECT operator, creates_workspaces FROM users WHERE id = $1`, u.ID).Scan(&operator, &creates); err != nil {
		return err
	}
	return workspaceAllowed(u, inviteOnly(), operator, creates)
}

// workspaceAllowed says whether u may create a workspace: only with a confirmed email,
// and, when signups are by invitation only, only operators and accounts allowed to
// (creates: the first account, uninvited signups from while signups were open, and
// those the operator allows). People who were only invited work in the workspaces that
// invited them, so an invitation can't be turned into a tenancy of one's own.
func workspaceAllowed(u User, inviteOnly, operator, creates bool) error {
	if err := needVerified(u); err != nil {
		return err
	}
	if inviteOnly && !operator && !creates {
		return &apiError{http.StatusForbidden, "on this install only its administrators create workspaces; ask one for a workspace, or work in the ones you're invited to"}
	}
	return nil
}

// slugify turns a name into a lowercase, dash-separated slug of up to 40 characters.
func slugify(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 40 {
		out = strings.TrimRight(out[:40], "-")
	}
	return out
}

// acceptInvitation adds u to the invitation's workspace. Invitations work once, until
// they expire, and only for the email they were sent to, once u has confirmed it.
func (s *server) acceptInvitation(ctx context.Context, u User, token string) (Workspace, error) {
	var w Workspace
	var email, roleName string
	if err := needVerified(u); err != nil {
		return w, err
	}
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var inviteID string
		err := tx.QueryRow(ctx,
			`SELECT i.id, i.email, i.role, w.id, w.slug, w.name FROM invitations i JOIN workspaces w ON w.id = i.workspace_id
			 WHERE i.token_hash = $1 AND i.accepted_at IS NULL AND i.expires_at > now() FOR UPDATE OF i`,
			hashSecret(token)).Scan(&inviteID, &email, &roleName, &w.ID, &w.Slug, &w.Name)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFoundf("that invitation doesn't exist, was used, or expired")
		}
		if err != nil {
			return err
		}
		if !strings.EqualFold(email, u.Email) {
			return &apiError{http.StatusForbidden, "that invitation is for " + email + "; sign in as them to accept it"}
		}
		if _, err := tx.Exec(ctx, `UPDATE invitations SET accepted_at = now() WHERE id = $1`, inviteID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO memberships (workspace_id, user_id, role) VALUES ($1, $2, $3)
			 ON CONFLICT (workspace_id, user_id) DO UPDATE SET role = EXCLUDED.role`, w.ID, u.ID, roleName)
		return err
	})
	w.Role = roleName
	return w, err
}

// members lists a workspace's members, earliest to join first.
func (s *server) members(ctx context.Context, wsID string) ([]Member, error) {
	rows, err := s.db.Query(ctx,
		`SELECT u.id, u.email, u.name, m.role, m.created_at FROM memberships m JOIN users u ON u.id = m.user_id
		 WHERE m.workspace_id = $1 ORDER BY m.created_at`, wsID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Member, error) {
		var m Member
		return m, row.Scan(&m.UserID, &m.Email, &m.Name, &m.Role, &m.CreatedAt)
	})
}

// invitations lists a workspace's pending invitations that haven't expired, oldest
// first.
func (s *server) invitations(ctx context.Context, wsID string) ([]Invitation, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, email, role, created_at, expires_at FROM invitations
		 WHERE workspace_id = $1 AND accepted_at IS NULL AND expires_at > now() ORDER BY created_at`, wsID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Invitation, error) {
		var i Invitation
		return i, row.Scan(&i.ID, &i.Email, &i.Role, &i.CreatedAt, &i.ExpiresAt)
	})
}

// invite creates an invitation link and emails it to the invitee. The link is also
// returned to the inviter, to pass on another way if the email doesn't arrive.
func (s *server) invite(ctx context.Context, email, roleName string) (Invitation, error) {
	p, _ := principalFrom(ctx)
	email = strings.ToLower(strings.TrimSpace(email))
	r, ok := roleNames[roleName]
	switch {
	case !validEmail(email):
		return Invitation{}, badRequestf("%q isn't an email address", email)
	case !ok:
		return Invitation{}, badRequestf("roles: viewer, developer, admin, owner")
	}
	if err := need(ctx, max(roleAdmin, r)); err != nil { // only owners can invite owners
		return Invitation{}, err
	}
	if err := needVerified(p.User); err != nil {
		return Invitation{}, err
	}
	token, hash := newSecret("tmi_")
	inv := Invitation{ID: "inv_" + newID(), Email: email, Role: roleName, ExpiresAt: time.Now().Add(invitationLifetime).UTC(),
		Token: token, URL: s.dashboardURL + "/invite/" + token}
	_, err := s.db.Exec(ctx,
		`INSERT INTO invitations (id, workspace_id, email, role, token_hash, invited_by, expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		inv.ID, p.Workspace.ID, email, roleName, hash, p.User.ID, inv.ExpiresAt)
	inv.CreatedAt = time.Now().UTC()
	if err == nil && s.mail.enabled() {
		inviter := p.User.Name
		if inviter == "" {
			inviter = p.User.Email
		}
		subject, body := inviteEmail(inviter, p.Workspace.Name, roleName, inv.URL)
		s.mail.sendAsync(email, subject, body)
		inv.Emailed = true
	}
	return inv, err
}

// setRole changes a member's role, or removes them with roleName "". Admins manage
// developers and viewers; only owners touch admins and owners; the last owner stays.
func (s *server) setRole(ctx context.Context, userID, roleName string) error {
	p, _ := principalFrom(ctx)
	var current string
	err := s.db.QueryRow(ctx, `SELECT role FROM memberships WHERE workspace_id = $1 AND user_id = $2`, p.Workspace.ID, userID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return notFoundf("no such member of %s", p.Workspace.Slug)
	}
	if err != nil {
		return err
	}
	newRole, ok := roleNames[roleName]
	if roleName != "" && !ok {
		return badRequestf("roles: viewer, developer, admin, owner")
	}
	// Anyone may leave; admins manage developers and viewers; changing an admin or owner,
	// or making someone one, takes an owner.
	if leaving := roleName == "" && userID == p.User.ID; !leaving {
		required := roleAdmin
		if roleNames[current] >= roleAdmin || newRole >= roleAdmin {
			required = roleOwner
		}
		if err := need(ctx, required); err != nil {
			return err
		}
	}
	if current == "owner" && newRole != roleOwner {
		var owners int
		if err := s.db.QueryRow(ctx, `SELECT count(*) FROM memberships WHERE workspace_id = $1 AND role = 'owner'`, p.Workspace.ID).Scan(&owners); err != nil {
			return err
		}
		if owners == 1 {
			return conflictf("that's the last owner of %s; make someone else an owner first", p.Workspace.Slug)
		}
	}
	if roleName == "" {
		_, err = s.db.Exec(ctx, `DELETE FROM memberships WHERE workspace_id = $1 AND user_id = $2`, p.Workspace.ID, userID)
	} else {
		_, err = s.db.Exec(ctx, `UPDATE memberships SET role = $3 WHERE workspace_id = $1 AND user_id = $2`, p.Workspace.ID, userID, roleName)
	}
	return err
}

// memberID resolves a member by user ID or email.
func (s *server) memberID(ctx context.Context, idOrEmail string) (string, error) {
	var id string
	err := s.db.QueryRow(ctx,
		`SELECT u.id FROM users u JOIN memberships m ON m.user_id = u.id
		 WHERE m.workspace_id = $1 AND (u.id = $2 OR u.email = lower($2))`, wsFrom(ctx), idOrEmail).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", notFoundf("%s isn't a member of this workspace", idOrEmail)
	}
	return id, err
}

// handleListWorkspaces lists the signed-in user's workspaces.
func (s *server) handleListWorkspaces(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	workspaces, err := s.workspacesFor(r.Context(), p.User.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, workspaces)
}

// handleCreateWorkspace creates a workspace {"name"} owned by the signed-in user.
func (s *server) handleCreateWorkspace(w http.ResponseWriter, r *http.Request) {
	var req struct{ Name string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeErr(w, badRequestf("name the workspace"))
		return
	}
	p, _ := principalFrom(r.Context())
	err := s.mayCreateWorkspace(r.Context(), p.User)
	var ws Workspace
	if err == nil {
		ws, err = s.createWorkspace(r.Context(), p.User, req.Name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, ws)
}

// handleUpdateWorkspace renames the current workspace {"name"}; it needs an admin.
func (s *server) handleUpdateWorkspace(w http.ResponseWriter, r *http.Request) {
	var req struct{ Name string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := need(r.Context(), roleAdmin); err != nil {
		writeErr(w, err)
		return
	}
	if _, err := s.db.Exec(r.Context(), `UPDATE workspaces SET name = $2 WHERE id = $1`, wsFrom(r.Context()), strings.TrimSpace(req.Name)); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleMembers lists the workspace's members and, for admins, its pending invitations.
func (s *server) handleMembers(w http.ResponseWriter, r *http.Request) {
	members, err := s.members(r.Context(), wsFrom(r.Context()))
	if err != nil {
		writeErr(w, err)
		return
	}
	var invites []Invitation
	if need(r.Context(), roleAdmin) == nil {
		if invites, err = s.invitations(r.Context(), wsFrom(r.Context())); err != nil {
			writeErr(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"members": members, "invitations": invites})
}

// handleInvite invites {"email", "role"} to the workspace.
func (s *server) handleInvite(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email, Role string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	inv, err := s.invite(r.Context(), req.Email, req.Role)
	if err != nil {
		writeErr(w, err)
		return
	}
	auditNote(r.Context(), "email", inv.Email)
	auditNote(r.Context(), "role", inv.Role)
	writeJSON(w, http.StatusCreated, inv)
}

// handleRevokeInvite revokes a pending invitation; it needs an admin.
func (s *server) handleRevokeInvite(w http.ResponseWriter, r *http.Request) {
	err := need(r.Context(), roleAdmin)
	if err == nil {
		tag, derr := s.db.Exec(r.Context(), `DELETE FROM invitations WHERE id = $1 AND workspace_id = $2 AND accepted_at IS NULL`,
			r.PathValue("id"), wsFrom(r.Context()))
		if err = derr; err == nil && tag.RowsAffected() == 0 {
			err = notFoundf("no pending invitation %s", r.PathValue("id"))
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAcceptInvite adds the signed-in user to the workspace of an invitation
// {"token"}.
func (s *server) handleAcceptInvite(w http.ResponseWriter, r *http.Request) {
	var req struct{ Token string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	p, _ := principalFrom(r.Context())
	ws, err := s.acceptInvitation(r.Context(), p.User, req.Token)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ws)
}

// handleSetRole changes {"role"} for a member (by user ID or email); DELETE removes them.
func (s *server) handleSetRole(w http.ResponseWriter, r *http.Request) {
	roleName := ""
	if r.Method == http.MethodPatch {
		var req struct{ Role string }
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, err)
			return
		}
		if roleName = req.Role; roleName == "" {
			writeErr(w, badRequestf("roles: viewer, developer, admin, owner"))
			return
		}
	}
	id, err := s.memberID(r.Context(), r.PathValue("member"))
	if err == nil {
		err = s.setRole(r.Context(), id, roleName)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	auditNote(r.Context(), "role", roleName)
	w.WriteHeader(http.StatusNoContent)
}
