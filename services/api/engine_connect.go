// Connecting to a database from outside the platform, for `tarmac db connect`: its URL
// for a locally forwarded host and port, and a raw TCP tunnel to its port, wherever it
// runs.

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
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
		"user": svc.Credentials["user"], "database": svc.Credentials["database"]})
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
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	upstream, err := nodeDialer(ctx, "tcp", hostPortAddr(fleet.node(svc.NodeID), svc.HostPort))
	cancel()
	if err != nil {
		writeErr(w, fmt.Errorf("reaching %s: %w", svc.Name, err))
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
	done := make(chan struct{}, 2)
	go func() { io.Copy(upstream, buf); done <- struct{}{} }()
	go func() { io.Copy(conn, upstream); done <- struct{}{} }()
	<-done // either side closing ends the tunnel
}
