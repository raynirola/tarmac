// Each node's network policy: what the containers on it (apps, workers, job runs, build
// steps, databases) may reach outside their own networks. Without one, a container
// could reach whatever its host can: in the home lab, the Mac's loopback through
// Lima's host gateway (the control plane's Postgres, NATS, registry, KMS...), the SSH
// host's relays, other nodes' published ports, cloud metadata.
//
// The policy is iptables rules on the node, put in place by a short-lived privileged
// helper container (the host's own iptables, through nsenter, so they match the
// firewall backend Docker uses; egress_script.go). They are idempotent: their chains
// are replaced in one iptables-restore transaction. The node keeps them across a
// reboot: they're saved with a boot-time unit that restores them before Docker starts
// its containers again. The platform re-applies them when a node comes back and every
// few minutes, and checks every minute that they're still there (re-applying them if
// not). A container may not reach, even over a connection it opened before the rules
// were there:
//
//   - the node's own addresses: its services, its loopback relays, any port it
//     publishes for another tenant (TARMAC-INPUT, and DNAT'd traffic in DOCKER-USER);
//   - the networks the node itself sits on, and its gateways (the host gateway, the
//     SSH host's relays, the other nodes);
//   - link-local addresses (169.254.0.0/16, cloud metadata), every node's address and
//     the relays' hosts, and anything in TARMAC_EGRESS_DENY (outside Docker's own
//     networks, which Docker's rules govern).
//
// What stays allowed: replies to connections made to containers (the edge, the node's
// own checks; for UDP, which has no handshake, replies to whatever the node or the
// outside sent a container first), DNS to the node's resolvers, the image mirrors from
// the builders' network (builders.go), and, from the storage network only, the storage
// relay (storage_relay.go), which is how databases reach object storage for point-in-time
// archives. Everything else (the internet, other hosts on the LAN) is unchanged. If the
// policy can't be applied or goes missing, it's logged and shown to operators in the
// health check and the nodes list. TARMAC_NETWORK_POLICY=off stops the platform
// applying it; a node's boot-time unit then stays until it's removed by hand.

package main

import (
	"log/slog"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// How often the policy is re-applied and checked, how long that may take, and how
// long since it was last seen in place before a node's status says so.
const (
	networkPolicyEvery      = 5 * time.Minute
	networkPolicyCheckEvery = time.Minute
	networkPolicyTimeout    = 2 * time.Minute
	networkPolicyCheckTime  = 30 * time.Second
	networkPolicyStale      = networkPolicyEvery + networkPolicyTimeout
)

// containerIfaces are the host interfaces container traffic arrives on: the default
// bridge, user-defined bridges (environments', the storage and builders' networks) and
// the gateway bridge overlay networks leave a host through. A host's own br-* bridge
// (an uplink) is told apart when the policy is applied (dockerIfaceRE).
var containerIfaces = []string{"docker0", "br-+", "docker_gwbridge"}

// egressPolicy is what a node's policy is made from, beyond what the node finds out
// about itself (its networks, gateways and resolvers) when it's applied.
type egressPolicy struct {
	Deny        []string // addresses and CIDRs containers may not reach
	MirrorPorts []int    // ports builders reach the image mirrors on, from the builders' network
	StoragePort int      // the storage relay's port, open to the storage network only
}

// egressPolicyFor is node n's policy: link-local addresses, every node's address, the
// relays' and storage endpoints' hosts and TARMAC_EGRESS_DENY are denied; the local
// node, where builds run, lets builders reach the image mirrors.
func (f *nodeFleet) egressPolicyFor(n *node) egressPolicy {
	deny := []string{"169.254.0.0/16"}
	for _, other := range f.nodes {
		deny = append(deny, other.Address)
	}
	deny = append(deny, hostOf(f.cfg.Relay.Listen), hostOf(f.cfg.Relay.Registry))
	for _, c := range f.clusters {
		deny = append(deny, endpointHost(c.S3Endpoint))
	}
	deny = append(deny, strings.Split(os.Getenv("TARMAC_EGRESS_DENY"), ",")...)
	p := egressPolicy{Deny: denyList(deny), StoragePort: storageRelayPort}
	if !n.remote() {
		for _, key := range []string{"MIRROR_GHCR_PORT", "MIRROR_HUB_PORT"} {
			def := map[string]string{"MIRROR_GHCR_PORT": "5051", "MIRROR_HUB_PORT": "5052"}[key]
			if port, err := strconv.Atoi(env(key, def)); err == nil && port > 0 && port < 65536 {
				p.MirrorPorts = append(p.MirrorPorts, port)
			}
		}
	}
	return p
}

// denyList is entries that are IPv4 addresses or CIDRs, sorted and without repeats;
// loopback ones (which containers can't reach anyway) and anything else are dropped,
// so nothing but an address reaches the policy's script.
func denyList(entries []string) []string {
	var out []string
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if ip := net.ParseIP(e); ip != nil && ip.To4() != nil && !ip.IsLoopback() && !ip.IsUnspecified() {
			out = append(out, ip.To4().String())
		} else if ip, ipnet, err := net.ParseCIDR(e); err == nil && ip.To4() != nil && !ip.IsLoopback() {
			out = append(out, ipnet.String())
		} else if e != "" && net.ParseIP(e) == nil {
			slog.Warn("network policy: skipping an entry that isn't an IPv4 address or CIDR", "entry", e)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// endpointHost is the host of a URL such as http://192.168.64.1:18333 ("" if none).
func endpointHost(endpoint string) string {
	_, rest, ok := strings.Cut(endpoint, "://")
	if !ok {
		return ""
	}
	host, _, _ := strings.Cut(rest, "/")
	if h := hostOf(host); h != "" {
		return h
	}
	return host
}
