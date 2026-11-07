// Reaching across nodes: environments' private networks (a bridge here, an overlay in a
// Swarm cluster), and the platform reaching apps' published ports on any node, through
// the tunnel's SOCKS proxy (socks.go) for remote ones.

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// ensureEnvNetwork makes an environment's private network: a bridge on the local host,
// or an attachable overlay (created on a manager) in a Swarm cluster.
func ensureEnvNetwork(ctx context.Context, env Environment) error {
	c := fleet.clusters[env.Cluster]
	if c == nil {
		slog.Error("environment's cluster isn't configured", "environment", env.ID, "cluster", env.Cluster)
		return fmt.Errorf("environment %s can't run services right now; try again in a few minutes", env.Name)
	}
	name := envNetwork(env)
	if !c.overlay() {
		return ensureNetwork(withNode(ctx, fleet.node(localNode)), name)
	}
	return runner.EnsureClusterNetwork(withNode(ctx, fleet.node(c.Manager)), name)
}

// hostPortAddr is where a published port on a node is reached from here.
func hostPortAddr(n *node, port int) string {
	if n.remote() {
		return net.JoinHostPort(n.Address, fmt.Sprint(port))
	}
	return net.JoinHostPort("127.0.0.1", fmt.Sprint(port))
}

// publishIP is the address a node publishes app ports on: loopback here; on a remote
// node, its address on the SSH host's VM network, which the SOCKS proxy reaches. The
// node's network policy (egress.go) keeps containers, on that node or any other, from
// reaching them there.
func publishIP(n *node) string {
	if n.remote() {
		return n.Address
	}
	return "127.0.0.1"
}

// nodeDialer dials published ports, through the SOCKS proxy for remote nodes.
func nodeDialer(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, _ := net.SplitHostPort(addr)
	for _, n := range fleet.remoteNodes() {
		if n.Address == host && fleet.cfg.Socks != "" {
			return socksDial(ctx, fleet.cfg.Socks, addr)
		}
	}
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

// nodeHTTP is an HTTP client for apps' published ports on any node, for health checks:
// 2-second timeout, redirects not followed.
var nodeHTTP = &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DialContext: nodeDialer},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
