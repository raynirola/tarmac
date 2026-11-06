// Each node's Docker Engine API: a client per node's socket (the client itself is
// internal/dockerapi), the node a request goes to, and retrying a request over a link
// that dropped (waitForNode, nodes_wait.go). dockerRuntime's calls (runtime_*.go) all go
// through here.

package main

import (
	"context"
	"log/slog"
	"os"
	"sync"

	"tarmac/api/internal/dockerapi"
)

// engineClient is the API client for one node's Docker.
type engineClient = dockerapi.Client

// exitError is a command that ran and exited non-zero; callers read its ExitCode.
type exitError = dockerapi.ExitError

// engineClients holds a client per socket, so each keeps its connections.
var engineClients sync.Map // socket → *engineClient

// engineOf is the API client for node n's Docker, one per socket, keeping connections.
// The local node's is DOCKER_HOST's, else the default socket. Prompt requests are
// tracked for stall diagnostics (stalls.go).
func engineOf(n *node) *engineClient {
	host := n.dockerHost
	if host == "" {
		host = cmpOr(os.Getenv("DOCKER_HOST"), "unix:///var/run/docker.sock")
	}
	if c, ok := engineClients.Load(host); ok {
		return c.(*engineClient)
	}
	c, _ := engineClients.LoadOrStore(host, dockerapi.New(host, trackEngineCall))
	return c.(*engineClient)
}

// trackEngineCall tracks a Docker request in progress, for stall diagnostics.
func trackEngineCall(what string) func() { return track(what, false) }

// isLinkError says err is the connection to a node's Docker failing, not the request:
// worth waiting out.
func isLinkError(err error) bool { return dockerapi.IsLinkError(err) }

// isEngineStatus says err is a node's Docker refusing a request with that HTTP status.
func isEngineStatus(err error, status int) bool { return dockerapi.IsStatus(err, status) }

// nodeFor is the node a request goes to: the context's, else wherever the named
// containers or volumes are (the local node if none is known), as dockerCmd picks.
func nodeFor(ctx context.Context, names ...string) *node {
	if n := nodeFrom(ctx); n != nil {
		return n
	}
	return fleet.locate(names)
}

// onNode runs fn against node n's API, waiting out a dropped link and trying again, at
// most twice, as docker() does for CLI commands. A node that doesn't come back fails
// with unreachable's error.
func onNode(ctx context.Context, n *node, fn func(*engineClient) error) error {
	for attempt := 0; ; attempt++ {
		err := fn(engineOf(n))
		if err == nil || attempt == 2 || !isLinkError(err) {
			return err
		}
		if !waitForNode(ctx, n, nodeWait) {
			return unreachable(n, err)
		}
		slog.Warn("a node's link dropped mid-request; retrying", "node", n.ID, "attempt", attempt+2)
	}
}

// ping asks node n's Docker whether it answers.
func ping(ctx context.Context, n *node) error {
	return engineOf(n).Ping(ctx)
}
