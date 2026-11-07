// Long-lived connections: realtime streams, dashboard terminals, `tarmac shell` and
// database tunnels. Each is authorized when it opens, then kept to that: it's rechecked
// once registered, every TARMAC_LIVE_RECHECK (30s by default) and right away when its
// user is signed out,
// removed from a workspace, given another role or has a token revoked, and closed once
// its session or token is gone or expired, or its user is no longer a member with the
// role it needs. Streams also recheck before each subscription. A user may hold
// TARMAC_STREAM_MAX_CONNECTIONS streams at once (20 by default).

package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// liveKind is what a long-lived connection is.
type liveKind string

// The kinds of long-lived connection.
const (
	liveStream liveKind = "stream"
	liveShell  liveKind = "shell" // a dashboard terminal or `tarmac shell`
	liveTunnel liveKind = "tunnel"
)

// The answers that close a long-lived connection, as its user sees them.
var (
	errLiveSignedOut = &apiError{http.StatusUnauthorized, "you were signed out; sign in again"}
	errLiveRemoved   = &apiError{http.StatusForbidden, "you're no longer a member of this workspace"}
	errLiveRole      = &apiError{http.StatusForbidden, "your role in this workspace changed; reopen this to continue"}
)

// liveConn is an open long-lived connection: whose it is, what credential and
// membership it was opened with, the role it needs, and how to close it.
type liveConn struct {
	kind      liveKind
	user      string
	workspace string
	tokenID   string // the API token it was opened with, or ""
	session   string // the dashboard session's hash, or ""
	scope     tokenScope
	need      role
	cancel    context.CancelCauseFunc
	poke      chan struct{} // asks for a recheck now
	mu        sync.Mutex    // guards checked
	checked   time.Time     // when it last passed a recheck
}

// liveState is what a recheck reads: whether the connection's session or token still
// stands (exists, unexpired), and its user's role in its workspace ("" if not a member).
type liveState struct {
	Credential bool
	Role       string
}

// liveVerdict is nil while state still allows c, or the reason to close it.
func liveVerdict(c *liveConn, state liveState) error {
	r, member := roleNames[state.Role]
	switch {
	case !state.Credential:
		return errLiveSignedOut
	case !member:
		return errLiveRemoved
	case c.scope.capRole(r) < c.need:
		return errLiveRole
	}
	return nil
}

// liveRegistry is every open long-lived connection, by user, with how many of each kind
// a user may hold (0 for no limit). It's safe for concurrent use; a nil one holds
// nothing.
type liveRegistry struct {
	mu     sync.Mutex
	byUser map[string]map[*liveConn]bool
	limits map[liveKind]int
	// read reads a connection's state; nil reads it from the database (liveStateOf).
	read func(context.Context, *liveConn) (liveState, error)
}

// newLiveRegistry makes a registry whose stream limit is TARMAC_STREAM_MAX_CONNECTIONS
// (20 by default).
func newLiveRegistry() *liveRegistry {
	n, err := strconv.Atoi(env("TARMAC_STREAM_MAX_CONNECTIONS", "20"))
	if err != nil || n < 1 {
		n = 20
	}
	return &liveRegistry{byUser: map[string]map[*liveConn]bool{}, limits: map[liveKind]int{liveStream: n}}
}

// errTooManyLive refuses a connection over its user's limit.
var errTooManyLive = &apiError{http.StatusTooManyRequests, "too many open live views; close some tabs and try again"}

// add registers c, unless its user already holds their limit of its kind.
func (l *liveRegistry) add(c *liveConn) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if limit := l.limits[c.kind]; limit > 0 {
		n := 0
		for o := range l.byUser[c.user] {
			if o.kind == c.kind {
				n++
			}
		}
		if n >= limit {
			return errTooManyLive
		}
	}
	if l.byUser[c.user] == nil {
		l.byUser[c.user] = map[*liveConn]bool{}
	}
	l.byUser[c.user][c] = true
	return nil
}

// remove unregisters c.
func (l *liveRegistry) remove(c *liveConn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.byUser[c.user], c)
	if len(l.byUser[c.user]) == 0 {
		delete(l.byUser, c.user)
	}
}

// pokeUser asks every connection of userID to recheck now.
func (l *liveRegistry) pokeUser(userID string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for c := range l.byUser[userID] {
		select {
		case c.poke <- struct{}{}:
		default: // a recheck is already due
		}
	}
}

// revoked rechecks, now, the long-lived connections of a user whose credentials or
// memberships just changed. Call it after the change is committed.
func (s *server) revoked(userID string) {
	s.live.pokeUser(userID)
}

// liveRecheck is how often an open connection is rechecked: TARMAC_LIVE_RECHECK, a Go
// duration (30s by default, at least 1s).
func liveRecheck() time.Duration {
	d, err := time.ParseDuration(env("TARMAC_LIVE_RECHECK", "30s"))
	if err != nil || d < time.Second {
		return 30 * time.Second
	}
	return d
}

// openLive registers a long-lived connection of kind for the request ctx belongs to,
// needing role need in its workspace, and watches it until ctx ends. The context it
// returns is cancelled, with the reason as its cause, once the connection is no longer
// allowed; release unregisters it and stops watching. It fails over the user's limit.
//
// The first recheck runs as soon as the connection is registered, and it counts as
// never checked (so its first use rechecks too): a revocation committed after the
// request was authorized but before the connection was registered had nothing to poke,
// and is seen by that first read instead.
func (s *server) openLive(ctx context.Context, kind liveKind, need role) (*liveConn, context.Context, func(), error) {
	p, _ := principalFrom(ctx)
	ctx, cancel := context.WithCancelCause(ctx)
	c := &liveConn{kind: kind, user: p.User.ID, workspace: p.Workspace.ID, tokenID: p.TokenID, session: p.Session,
		scope: p.Scope, need: need, cancel: cancel, poke: make(chan struct{}, 1)}
	if s.live == nil {
		return c, ctx, func() { cancel(nil) }, nil
	}
	if err := s.live.add(c); err != nil {
		cancel(err)
		return nil, nil, nil, err
	}
	c.poke <- struct{}{} // recheck now; nothing else can have poked it yet
	go s.watchLive(ctx, c)
	return c, ctx, func() { s.live.remove(c); cancel(nil) }, nil
}

// watchLive rechecks c every liveRecheck and whenever it's poked, until ctx ends or a
// recheck closes it.
func (s *server) watchLive(ctx context.Context, c *liveConn) {
	t := time.NewTicker(liveRecheck())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-c.poke:
		}
		if s.recheckLive(ctx, c) != nil {
			return
		}
	}
}

// recheckLive reads c's state and closes c (cancelling its context with the reason) if
// it's no longer allowed, returning the reason. A recheck that can't read the state
// leaves c open: the next one tries again.
func (s *server) recheckLive(ctx context.Context, c *liveConn) error {
	read := s.liveStateOf
	if s.live != nil && s.live.read != nil {
		read = s.live.read
	}
	state, err := read(ctx, c)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("rechecking a live connection", "user", c.user, "kind", c.kind, "err", err)
		}
		return nil
	}
	if err := liveVerdict(c, state); err != nil {
		c.cancel(err)
		return err
	}
	c.mu.Lock()
	c.checked = time.Now()
	c.mu.Unlock()
	return nil
}

// recheckBeforeUse rechecks c unless it passed within the last second (so a burst of
// subscriptions costs one query), returning why it's closed, if it is.
func (s *server) recheckBeforeUse(ctx context.Context, c *liveConn) error {
	c.mu.Lock()
	fresh := time.Since(c.checked) < time.Second
	c.mu.Unlock()
	if fresh {
		return context.Cause(ctx)
	}
	if err := s.recheckLive(ctx, c); err != nil {
		return err
	}
	return context.Cause(ctx)
}

// liveStateSQL reads, for user $1, whether their API token $3 (or, without one, their
// session with hash $4) still stands, unexpired, and their role in workspace $2: none
// if they're not a member or it's suspended (whose members have no access, as
// workspacesFor shows).
const liveStateSQL = `SELECT
	CASE WHEN $3 <> '' THEN EXISTS (SELECT 1 FROM api_tokens WHERE id = $3 AND user_id = $1 AND expires_at > now())
	     ELSE EXISTS (SELECT 1 FROM sessions WHERE token_hash = $4 AND user_id = $1 AND expires_at > now()) END,
	COALESCE((SELECT m.role FROM memberships m JOIN workspaces w ON w.id = m.workspace_id
		WHERE m.workspace_id = $2 AND m.user_id = $1 AND w.suspended_at IS NULL), '')`

// liveStateOf reads whether c's session or token still stands and its user's role in
// its workspace. A user who no longer exists has neither.
func (s *server) liveStateOf(ctx context.Context, c *liveConn) (liveState, error) {
	return readLiveState(ctx, s.db, c)
}

// readLiveState reads c's state from db (liveStateSQL).
func readLiveState(ctx context.Context, db querier, c *liveConn) (liveState, error) {
	var st liveState
	err := db.QueryRow(ctx, liveStateSQL, c.user, c.workspace, c.tokenID, c.session).Scan(&st.Credential, &st.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		return liveState{}, nil
	}
	return st, err
}

// liveCloseReason is what to tell the user when ctx, a long-lived connection's, ended
// because it was closed (liveVerdict), or "" when it ended for any other reason.
func liveCloseReason(ctx context.Context) string {
	var ae *apiError
	if errors.As(context.Cause(ctx), &ae) {
		return ae.Error()
	}
	return ""
}
