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
	"os"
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
	return net.JoinHostPort(publishIP(n), fmt.Sprint(port))
}

// publishIP is the address a node publishes app ports on: a loopback address here
// (localPublishIP); on a remote node, its address on the SSH host's VM network, which
// the SOCKS proxy reaches. The node's network policy (egress.go) keeps containers, on
// that node or any other, from reaching them there.
func publishIP(n *node) string {
	if n.remote() {
		return n.Address
	}
	return localPublishIP
}

// localPublishIP is the loopback address apps' and databases' ports are published on
// here (TARMAC_PUBLISH_IP, default 127.0.0.1). Browsers send localhost names, the
// dashboard's tarmac.localhost among them, to 127.0.0.1 and ::1, and cookies ignore
// ports, so a page an app serves there gets the dashboard's cookie. Another address,
// like 127.0.0.2, keeps them apart (on macOS it needs a loopback alias, and the VM has
// to forward it). Either way, dashboard sessions are bound to the host and scheme they
// were made on (lan_access.go), so a cookie an app sees can't be used from elsewhere.
var localPublishIP = publishAddress(os.Getenv("TARMAC_PUBLISH_IP"))

// publishAddress is the local publish address v names: an IPv4 loopback address, or
// 127.0.0.1 when v is unset or isn't one (apps' ports must never face the network).
func publishAddress(v string) string {
	if v == "" {
		return "127.0.0.1"
	}
	ip := net.ParseIP(v)
	if ip == nil || ip.To4() == nil || !ip.IsLoopback() {
		slog.Error("TARMAC_PUBLISH_IP must be an IPv4 loopback address, like 127.0.0.2; using 127.0.0.1", "value", v)
		return "127.0.0.1"
	}
	return ip.String()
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
