// Connecting to a database from outside the platform, for `tarmac db connect`: its URL
// for a locally forwarded host and port, and a raw TCP tunnel to its port, wherever it
// runs.

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"tarmac/api/engines"
)

// handleConnection gives the database's URL for a host and port the caller forwards,
// like tarmac db connect's tunnel: GET .../connection?host=127.0.0.1&port=5433.
func (s *server) handleConnection(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleDeveloper); err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathService(r)
	if err == nil && !svc.engineBacked() {
		err = badRequestf("%s isn't a database", svc.Name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	e, _ := engines.Get(svc.Engine)
	port, _ := strconv.Atoi(r.URL.Query().Get("port"))
	host := r.URL.Query().Get("host")
	if host == "" {
		host = "127.0.0.1"
	}
	writeJSON(w, http.StatusOK, map[string]any{"url": e.URL(svc.Credentials, host, port), "engine": svc.Engine,
		"user": svc.Credentials[engines.UserKey(e)], "database": svc.Credentials["database"]})
}

// tunnelUpgradeID is the Upgrade protocol a tunnel request asks for.
const tunnelUpgradeID = "tarmac-tunnel"

// handleTunnel turns the request into a raw TCP connection to the database's port,
// wherever it runs: tarmac db connect listens locally and opens one per client connection.
func (s *server) handleTunnel(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleDeveloper); err != nil {
		writeErr(w, err)
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), tunnelUpgradeID) {
		writeErr(w, badRequestf("this endpoint needs `Upgrade: %s`; use `tarmac db connect`", tunnelUpgradeID))
		return
	}
	svc, err := s.pathService(r)
	if err == nil && (!svc.engineBacked() || svc.HostPort == 0) {
		err = conflictf("%s isn't a running database", svc.Name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	releaseSlot, err := tunnels.open(r.Context()) // capped per user, workspace and host (console_sessions.go)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer releaseSlot()
	_, live, release, err := s.openLive(r.Context(), liveTunnel, roleDeveloper)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	upstream, err := nodeDialer(ctx, "tcp", hostPortAddr(fleet.node(svc.NodeID), svc.HostPort))
	cancel()
	if err != nil {
		slog.Warn("opening a database connection for tarmac db connect", "service", svc.ID, "err", err)
		writeErr(w, &apiError{http.StatusBadGateway, fmt.Sprintf("couldn't reach %s right now; try again in a moment", svc.Name)})
		return
	}
	defer upstream.Close()
	conn, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		writeErr(w, err)
		return
	}
	defer conn.Close()
	fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: %s\r\nConnection: Upgrade\r\n\r\n", tunnelUpgradeID)
	pipeTunnel(live, conn, buf, upstream, tunnelIdleTimeout(), tunnelMaxDuration())
}

// pipeTunnel copies between a tunnel's client (conn, whose already-buffered input is
// in in) and the database (upstream) until either side closes, live ends (the caller's
// access was revoked), nothing has gone either way for idle, a side doesn't take what
// it's sent within idle, or limit has passed. The caller closes both.
func pipeTunnel(live context.Context, conn net.Conn, in io.Reader, upstream net.Conn, idle, limit time.Duration) {
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	done := make(chan struct{}, 2)
	go func() { io.Copy(activeConn{upstream, &last, idle}, in); done <- struct{}{} }()
	go func() { io.Copy(activeConn{conn, &last, idle}, upstream); done <- struct{}{} }()
	end := time.After(limit)
	tick := time.NewTicker(max(idle/4, 10*time.Millisecond))
	defer tick.Stop()
	for {
		select { // either side closing ends the tunnel, and so does revoking the caller's access
		case <-done:
			return
		case <-live.Done():
			return
		case <-end:
			return
		case <-tick.C:
			if time.Since(time.Unix(0, last.Load())) > idle {
				return
			}
		}
	}
}

// activeConn is a tunnel side being written to: each write must finish within idle
// (a side that stops reading is cut off), and notes the time in last.
type activeConn struct {
	net.Conn
	last *atomic.Int64
	idle time.Duration
}

// Write writes p with a deadline of idle and notes the activity.
func (c activeConn) Write(p []byte) (int, error) {
	c.Conn.SetWriteDeadline(time.Now().Add(c.idle))
	n, err := c.Conn.Write(p)
	c.last.Store(time.Now().UnixNano())
	return n, err
}
