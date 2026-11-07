// Tests for long-lived connections: when a recheck closes one, the per-user limits, and
// rechecks asked for on revocation.

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestLiveVerdict checks what closes a connection: its credential gone, its user no
// longer a member, or a role (or token scope) below what it needs.
func TestLiveVerdict(t *testing.T) {
	shell := &liveConn{kind: liveShell, need: roleDeveloper, scope: scopeFull}
	stream := &liveConn{kind: liveStream, need: roleViewer, scope: scopeFull}
	readOnly := &liveConn{kind: liveShell, need: roleDeveloper, scope: scopeRead}
	for _, c := range []struct {
		name  string
		conn  *liveConn
		state liveState
		want  error
	}{
		{"shell, still a developer", shell, liveState{true, "developer"}, nil},
		{"shell, signed out", shell, liveState{false, "developer"}, errLiveSignedOut},
		{"shell, removed", shell, liveState{true, ""}, errLiveRemoved},
		{"shell, made a viewer", shell, liveState{true, "viewer"}, errLiveRole},
		{"stream, made a viewer", stream, liveState{true, "viewer"}, nil},
		{"stream, removed", stream, liveState{true, ""}, errLiveRemoved},
		{"stream, token revoked", stream, liveState{false, "owner"}, errLiveSignedOut},
		{"read-only token's shell", readOnly, liveState{true, "owner"}, errLiveRole},
	} {
		if got := liveVerdict(c.conn, c.state); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestLiveRegistryLimits checks that a user holds at most their limit of streams, that
// other users and other kinds don't count, and that closing one frees a place.
func TestLiveRegistryLimits(t *testing.T) {
	l := &liveRegistry{byUser: map[string]map[*liveConn]bool{}, limits: map[liveKind]int{liveStream: 2}}
	conn := func(user string, kind liveKind) *liveConn {
		return &liveConn{user: user, kind: kind, poke: make(chan struct{}, 1)}
	}
	a, b := conn("usr_1", liveStream), conn("usr_1", liveStream)
	for _, c := range []*liveConn{a, b, conn("usr_1", liveShell), conn("usr_2", liveStream)} {
		if err := l.add(c); err != nil {
			t.Fatalf("adding a %s for %s: %v", c.kind, c.user, err)
		}
	}
	if err := l.add(conn("usr_1", liveStream)); !errors.Is(err, errTooManyLive) {
		t.Fatalf("a third stream: %v, want errTooManyLive", err)
	}
	l.remove(a)
	if err := l.add(conn("usr_1", liveStream)); err != nil {
		t.Errorf("a stream after closing one: %v", err)
	}
}

// TestLiveRegistryPoke checks that revoking a user asks each of their connections, and
// only theirs, to recheck, without blocking when a recheck is already due.
func TestLiveRegistryPoke(t *testing.T) {
	l := &liveRegistry{byUser: map[string]map[*liveConn]bool{}, limits: map[liveKind]int{}}
	mine := &liveConn{user: "usr_1", kind: liveStream, poke: make(chan struct{}, 1)}
	theirs := &liveConn{user: "usr_2", kind: liveStream, poke: make(chan struct{}, 1)}
	l.add(mine)
	l.add(theirs)
	l.pokeUser("usr_1")
	l.pokeUser("usr_1") // already due: doesn't block
	if len(mine.poke) != 1 || len(theirs.poke) != 0 {
		t.Errorf("pokes: mine %d, theirs %d; want 1 and 0", len(mine.poke), len(theirs.poke))
	}
	var none *liveRegistry
	none.pokeUser("usr_1") // a server without a registry (tests) ignores it
}

// TestOpenLiveLimit checks that openLive refuses a stream over the user's limit and
// that releasing one makes room.
func TestOpenLiveLimit(t *testing.T) {
	allowed := &fakeLiveState{st: liveState{true, "viewer"}}
	s := &server{live: &liveRegistry{byUser: map[string]map[*liveConn]bool{}, limits: map[liveKind]int{liveStream: 1}, read: allowed.read}}
	ctx := context.WithValue(context.Background(), principalKey, principal{User: User{ID: "usr_1"}, Workspace: Workspace{ID: "ws_1"}, Role: roleViewer})
	_, live, release, err := s.openLive(ctx, liveStream, roleViewer)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.openLive(ctx, liveStream, roleViewer); !errors.Is(err, errTooManyLive) {
		t.Fatalf("a second stream: %v, want errTooManyLive", err)
	}
	release()
	if live.Err() == nil {
		t.Error("releasing didn't end the connection's context")
	}
	_, _, release, err = s.openLive(ctx, liveStream, roleViewer)
	if err != nil {
		t.Fatalf("a stream after releasing: %v", err)
	}
	release()
}

// TestLiveCloseReason checks that a revoked connection's context tells why, and one
// that ended any other way says nothing.
func TestLiveCloseReason(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	child, stop := context.WithCancel(ctx)
	defer stop()
	cancel(errLiveRemoved)
	if got := liveCloseReason(child); got != errLiveRemoved.Error() {
		t.Errorf("revoked: %q", got)
	}
	ctx, cancel = context.WithCancelCause(context.Background())
	cancel(nil)
	if got := liveCloseReason(ctx); got != "" {
		t.Errorf("closed normally: %q", got)
	}
}

// TestShellSessionRevoked checks that a shell whose long-lived connection is closed on
// revocation ends with the reason, and one whose connection ends normally says nothing.
func TestShellSessionRevoked(t *testing.T) {
	live, cancel := context.WithCancelCause(context.Background())
	ss := newShellSessionIn(live, true)
	defer ss.end()
	cancel(errLiveRole)
	<-ss.ctx.Done()
	if !ss.revoked() || ss.endNote() != errLiveRole.Error() {
		t.Errorf("revoked: revoked() = %v, endNote() = %q", ss.revoked(), ss.endNote())
	}
	live, cancel = context.WithCancelCause(context.Background())
	ss = newShellSessionIn(live, true)
	cancel(nil)
	<-ss.ctx.Done()
	if ss.revoked() || ss.endNote() != "" {
		t.Errorf("released: revoked() = %v, endNote() = %q", ss.revoked(), ss.endNote())
	}
}

// fakeLiveState stands in for the database a recheck reads: a connection's state, which
// a test changes, and how many times it was read.
type fakeLiveState struct {
	mu    sync.Mutex
	st    liveState
	reads int
}

func (f *fakeLiveState) read(context.Context, *liveConn) (liveState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return f.st, nil
}

func (f *fakeLiveState) set(st liveState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.st = st
}

func (f *fakeLiveState) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// liveTestServer is a server whose live connections' state is f's, with no limits.
func liveTestServer(f *fakeLiveState) *server {
	return &server{live: &liveRegistry{byUser: map[string]map[*liveConn]bool{}, limits: map[liveKind]int{}, read: f.read}}
}

// liveCtx is a request context signed in as usr_1, in ws_1, with a session.
func liveCtx() context.Context {
	return context.WithValue(context.Background(), principalKey,
		principal{User: User{ID: "usr_1"}, Workspace: Workspace{ID: "ws_1"}, Session: "hash", Scope: scopeFull, Role: roleOwner})
}

// closedWith waits, far less than any periodic recheck, for ctx to end, and returns its
// cause, or nil if it didn't end.
func closedWith(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-time.After(2 * time.Second):
		return nil
	}
}

// TestOpenLiveRechecksAtOnce checks that a revocation committed after a request was
// authorized, but before its connection was registered (so nothing poked it), closes
// the connection at once, not at the next periodic recheck.
func TestOpenLiveRechecksAtOnce(t *testing.T) {
	t.Setenv("TARMAC_LIVE_RECHECK", "1h")
	f := &fakeLiveState{st: liveState{false, "owner"}} // signed out in between
	_, live, release, err := liveTestServer(f).openLive(liveCtx(), liveStream, roleViewer)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if got := closedWith(live); got != errLiveSignedOut {
		t.Errorf("closed with %v, want errLiveSignedOut", got)
	}
}

// TestRevokedClosesAtOnce checks that each kind of revocation, once its site calls
// revoked, closes an open connection right away, with the reason.
func TestRevokedClosesAtOnce(t *testing.T) {
	t.Setenv("TARMAC_LIVE_RECHECK", "1h")
	for _, c := range []struct {
		name  string
		kind  liveKind
		need  role
		after liveState
		want  error
	}{
		{"signed out (logout, password change or reset, token revoked)", liveStream, roleViewer, liveState{false, "owner"}, errLiveSignedOut},
		{"removed from the workspace", liveStream, roleViewer, liveState{true, ""}, errLiveRemoved},
		{"made a viewer, with a shell open", liveShell, roleDeveloper, liveState{true, "viewer"}, errLiveRole},
	} {
		f := &fakeLiveState{st: liveState{true, "owner"}}
		s := liveTestServer(f)
		_, live, release, err := s.openLive(liveCtx(), c.kind, c.need)
		if err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(2 * time.Second); f.readCount() == 0 && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond) // the first recheck, which passes
		}
		if live.Err() != nil {
			t.Fatalf("%s: closed before the revocation: %v", c.name, context.Cause(live))
		}
		f.set(c.after)
		s.revoked("usr_1")
		if got := closedWith(live); got != c.want {
			t.Errorf("%s: closed with %v, want %v", c.name, got, c.want)
		}
		release()
	}
}

// TestRecheckBeforeUse checks that a connection never checked yet (just opened) reads
// its state before its first use, and that one checked within the last second doesn't
// read it again.
func TestRecheckBeforeUse(t *testing.T) {
	f := &fakeLiveState{st: liveState{true, "viewer"}}
	s := liveTestServer(f)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	c := &liveConn{kind: liveStream, user: "usr_1", need: roleViewer, scope: scopeFull, cancel: cancel}
	if err := s.recheckBeforeUse(ctx, c); err != nil || f.readCount() != 1 {
		t.Fatalf("first use: %v, %d reads", err, f.readCount())
	}
	if err := s.recheckBeforeUse(ctx, c); err != nil || f.readCount() != 1 {
		t.Errorf("second use within a second: %v, %d reads", err, f.readCount())
	}
}

// TestStreamOverLimit checks how a stream over its user's limit is refused: the CLI
// gets a 429, and a browser (which can't see one) a socket closed with streamTooMany and
// why, so the page waits instead of reloading.
func TestStreamOverLimit(t *testing.T) {
	f := &fakeLiveState{st: liveState{true, "owner"}}
	s := liveTestServer(f)
	s.live.limits[liveStream] = 1
	s.live.add(&liveConn{kind: liveStream, user: "usr_1", poke: make(chan struct{}, 1)})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handleStream(w, r.WithContext(liveCtx()))
	}))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("without an Origin: %d, want 429", resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"),
		&websocket.DialOptions{HTTPHeader: http.Header{"Origin": {srv.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	_, _, err = conn.Read(ctx)
	var ce websocket.CloseError
	if !errors.As(err, &ce) || ce.Code != streamTooMany || ce.Reason != errTooManyLive.Error() {
		t.Errorf("a browser over the limit: %v, want a close with %d", err, streamTooMany)
	}
}

// fakeStateDB answers liveStateSQL with a state, recording the arguments it was given.
type fakeStateDB struct {
	args []any
	row  pgx.Row
}

func (f *fakeStateDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("unexpected Exec")
}

func (f *fakeStateDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if sql != liveStateSQL {
		return fakeRow{errors.New("unexpected query")}
	}
	f.args = args
	return f.row
}

// stateRow scans a credential flag and a role.
type stateRow struct {
	ok   bool
	role string
}

func (r stateRow) Scan(dest ...any) error {
	*dest[0].(*bool), *dest[1].(*string) = r.ok, r.role
	return nil
}

// TestReadLiveState checks what a recheck asks the database (user, workspace, token,
// session hash), that its statement only counts unexpired credentials and memberships of
// workspaces that aren't suspended, and that a user who's gone has neither.
func TestReadLiveState(t *testing.T) {
	for _, want := range []string{
		"FROM api_tokens WHERE id = $3 AND user_id = $1 AND expires_at > now()",
		"FROM sessions WHERE token_hash = $4 AND user_id = $1 AND expires_at > now()",
		"w.suspended_at IS NULL",
	} {
		if !strings.Contains(liveStateSQL, want) {
			t.Errorf("liveStateSQL lacks %q", want)
		}
	}
	db := &fakeStateDB{row: stateRow{true, "developer"}}
	c := &liveConn{user: "usr_1", workspace: "ws_1", tokenID: "tok_1"}
	st, err := readLiveState(context.Background(), db, c)
	if err != nil || st != (liveState{true, "developer"}) {
		t.Errorf("read %+v, %v", st, err)
	}
	if want := []any{"usr_1", "ws_1", "tok_1", ""}; fmt.Sprint(db.args) != fmt.Sprint(want) {
		t.Errorf("asked with %v, want %v", db.args, want)
	}
	db.row = fakeRow{pgx.ErrNoRows}
	if st, err := readLiveState(context.Background(), db, c); err != nil || st.Credential || st.Role != "" {
		t.Errorf("a user who's gone: %+v, %v", st, err)
	}
}
