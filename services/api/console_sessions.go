// How long shells live and how many are open: `tarmac shell` and the dashboard's
// terminal each hold a docker exec process (and a pty) on the API host, so each user and
// workspace gets a few at once, and the host a bounded number in all (runtime_caps.go);
// `tarmac db connect`'s tunnels, which each hold connections on the API host, are
// counted the same way. A shell ends when its client goes or stops reading, when an
// interactive one is idle too long, when it reaches its time limit, or when the caller's
// access is revoked (live.go).

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// shellLimits counts the open shells (or tunnels: what it says) per user, per
// workspace and in all.
type shellLimits struct {
	mu           sync.Mutex
	what         string // "shells", for the messages
	users        map[string]int64
	workspaces   map[string]int64
	total        int64
	perUser      func() int64
	perWorkspace func() int64
	perHost      func() int64
}

// newShellLimits counts what (a plural noun) with these limits.
func newShellLimits(what string, perUser, perWorkspace, perHost func() int64) *shellLimits {
	return &shellLimits{what: what, users: map[string]int64{}, workspaces: map[string]int64{},
		perUser: perUser, perWorkspace: perWorkspace, perHost: perHost}
}

// shells and tunnels are the platform's shellLimits for shells and terminals, and for
// database tunnels.
var (
	shells   = newShellLimits("shells", shellsPerUser, shellsPerWorkspace, shellsMax)
	commands = newShellLimits("commands", shellsPerUser, shellsPerWorkspace, commandsMax)
	tunnels  = newShellLimits("database connections", tunnelsPerUser, tunnelsPerWorkspace, tunnelsMax)
)

// open takes a place for the request's principal, or fails with Too Many Requests when
// the user, the workspace or the host has as many open as it may. release frees the
// place; calling it more than once is fine.
func (l *shellLimits) open(ctx context.Context) (release func(), err error) {
	p, _ := principalFrom(ctx)
	return l.take(p.User.ID, p.Workspace.ID)
}

// take is open for a user and workspace by ID.
func (l *shellLimits) take(user, workspace string) (release func(), err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n := l.perUser(); l.users[user] >= n {
		return nil, &apiError{http.StatusTooManyRequests, fmt.Sprintf("you have %d %s open, the most at once; close one and try again", n, l.what)}
	}
	if n := l.perWorkspace(); l.workspaces[workspace] >= n {
		return nil, &apiError{http.StatusTooManyRequests, fmt.Sprintf("this workspace has %d %s open, the most at once; close one and try again", n, l.what)}
	}
	if l.total >= l.perHost() || l.crowded(workspace) {
		return nil, &apiError{http.StatusServiceUnavailable, fmt.Sprintf("too many %s are open right now; try again in a few minutes", l.what)}
	}
	l.users[user]++
	l.workspaces[workspace]++
	l.total++
	var once sync.Once
	return func() { once.Do(func() { l.give(user, workspace) }) }, nil
}

// crowded reports whether, with the host's places three quarters taken, workspace
// already holds its fair share (a quarter of what it may hold, or of the host's places
// if fewer): the last places are
// kept for workspaces using few, so a handful of busy ones can't take them all. The
// caller holds l.mu.
func (l *shellLimits) crowded(workspace string) bool {
	return l.total*4 >= l.perHost()*3 && l.workspaces[workspace]*4 >= max(min(l.perWorkspace(), l.perHost()), 4)
}

// give frees a user's and workspace's place, forgetting counts that reach zero.
func (l *shellLimits) give(user, workspace string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total--
	if l.users[user]--; l.users[user] <= 0 {
		delete(l.users, user)
	}
	if l.workspaces[workspace]--; l.workspaces[workspace] <= 0 {
		delete(l.workspaces, workspace)
	}
}

// Why a shell was ended by the platform rather than by either side.
var (
	errShellIdle    = errors.New("shell idle")
	errShellTooLong = errors.New("shell reached its time limit")
)

// shellSession is the lifetime of one shell: a context that ends when the shell should
// (cancel it when either side goes), and when it last saw input or output.
type shellSession struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	last   atomic.Int64 // unix nanoseconds
	idle   time.Duration
	limit  time.Duration
}

// newShellSession starts an interactive shell's lifetime: at most shellMaxDuration,
// ended sooner by shellIdleTimeout without input or output. Call end when the shell is
// done.
func newShellSession() *shellSession { return newShellSessionIn(context.Background(), true) }

// newShellSessionIn is newShellSession for a shell that also ends when live does: live
// is the shell's long-lived connection context (openLive), which is closed, with the
// reason as its cause, when the caller's access is revoked. Unless watchIdle, the shell
// doesn't end for being idle; its client still has to read what it's sent within the
// idle time (clientWriter).
func newShellSessionIn(live context.Context, watchIdle bool) *shellSession {
	limit := shellMaxDuration()
	timed, stop := context.WithTimeoutCause(live, limit, errShellTooLong)
	ctx, cancel := context.WithCancelCause(timed)
	ss := &shellSession{ctx: ctx, idle: shellIdleTimeout(), limit: limit,
		cancel: func(cause error) { cancel(cause); stop() }}
	ss.touch()
	if watchIdle {
		go ss.watchIdle()
	}
	return ss
}

// touch records activity now.
func (ss *shellSession) touch() { ss.last.Store(time.Now().UnixNano()) }

// idleAt reports whether the session has been idle too long at now.
func (ss *shellSession) idleAt(now time.Time) bool {
	return now.Sub(time.Unix(0, ss.last.Load())) >= ss.idle
}

// watchIdle ends the session once it's idle too long, checking a few times per idle
// period, until it ends.
func (ss *shellSession) watchIdle() {
	tick := time.NewTicker(min(max(ss.idle/4, time.Second), time.Minute))
	defer tick.Stop()
	for {
		select {
		case <-ss.ctx.Done():
			return
		case now := <-tick.C:
			if ss.idleAt(now) {
				ss.cancel(errShellIdle)
				return
			}
		}
	}
}

// end ends the session, if nothing has yet.
func (ss *shellSession) end() { ss.cancel(nil) }

// endNote is why the platform ended the session, for the user (it timed out, or the
// caller's access was revoked), or "" if it didn't.
func (ss *shellSession) endNote() string {
	switch context.Cause(ss.ctx) {
	case errShellIdle:
		return "closed after " + shortDuration(ss.idle) + " without activity"
	case errShellTooLong:
		return "closed after " + shortDuration(ss.limit) + ", the longest a shell stays open"
	}
	return liveCloseReason(ss.ctx) // the caller's access was revoked, or ""
}

// revoked reports whether the session ended because the caller's access was revoked.
func (ss *shellSession) revoked() bool { return liveCloseReason(ss.ctx) != "" }

// shortDuration writes d without trailing zero units: 1h, 30m, 1h30m.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// activeWriter is a writer whose writes count as the session's activity.
type activeWriter struct {
	w  io.Writer
	ss *shellSession
}

// Write writes p and records activity.
func (a activeWriter) Write(p []byte) (int, error) {
	a.ss.touch()
	return a.w.Write(p)
}

// clientWriter is the session's output to its client on conn: each write counts as
// activity and must finish within the session's idle time, and one that fails or
// doesn't (a client that stopped reading) ends the session.
func (ss *shellSession) clientWriter(conn net.Conn) io.Writer {
	return clientWriter{conn, ss}
}

// clientWriter is shellSession.clientWriter's writer.
type clientWriter struct {
	conn net.Conn
	ss   *shellSession
}

// Write writes p to the client within the idle time, ending the session if it can't.
func (c clientWriter) Write(p []byte) (int, error) {
	c.ss.touch()
	c.conn.SetWriteDeadline(time.Now().Add(c.ss.idle))
	n, err := c.conn.Write(p)
	if err != nil {
		c.ss.end()
	}
	return n, err
}
