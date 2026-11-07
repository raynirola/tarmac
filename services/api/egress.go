// Each node's network policy: what the containers on it (apps, workers, job runs, build
// steps, databases) may reach outside their own networks. Without one, a container
// could reach whatever its host can: in the home lab, the Mac's loopback through
// Lima's host gateway (the control plane's Postgres, NATS, registry, KMS...), the SSH
// host's relays, other nodes' published ports, cloud metadata.
//
// The policy is iptables rules on the node, put in place by a short-lived privileged
// helper container (the host's own iptables, through chroot, so they match the
// firewall backend Docker uses) and re-applied when a node comes back and every few
// minutes, so a rebooted node gets them again. They are idempotent: their chains are
// replaced in one iptables-restore transaction. A container may not start a
// connection to:
//
//   - the node's own addresses: its services, its loopback relays, any port it
//     publishes for another tenant (TARMAC-INPUT, and DNAT'd traffic in DOCKER-USER);
//   - the networks the node itself sits on, and its gateways (the host gateway, the
//     SSH host's relays, the other nodes);
//   - link-local addresses (169.254.0.0/16, cloud metadata), every node's address and
//     the relays' hosts, and anything in TARMAC_EGRESS_DENY.
//
// What stays allowed: replies, DNS to the node's resolvers, the image mirrors for
// builders (on the default bridge), and, from the storage network only, the storage
// relay (storage_relay.go), which is how databases reach object storage for point-in-
// time archives. Everything else (the internet, other hosts on the LAN) is unchanged.
// If the policy can't be applied it's logged and shown in the health check and the
// nodes list; nothing else stops.

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// How often the policy is re-applied, how long one application may take, and the
// image of the helper that applies it (alpine: busybox's chroot and sh).
const (
	networkPolicyEvery   = 5 * time.Minute
	networkPolicyTimeout = 2 * time.Minute
	nodeHelperImage      = registryRelayImage
)

// containerIfaces are the host interfaces container traffic arrives on: the default
// bridge, user-defined bridges (environments', the storage network) and the gateway
// bridge overlay networks leave a host through.
var containerIfaces = []string{"docker0", "br-+", "docker_gwbridge"}

// egressPolicy is what a node's policy is made from, beyond what the node finds out
// about itself (its networks, gateways and resolvers) when it's applied.
type egressPolicy struct {
	Deny        []string // addresses and CIDRs containers may not reach
	MirrorPorts []int    // ports builders reach the image mirrors on, on the default bridge's gateway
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

// script is the shell script that puts the policy in place on a node, run as root in
// the host's namespaces. It finds the node's own networks, gateways and resolvers,
// replaces the TARMAC-* chains in one iptables-restore, and makes sure INPUT and
// DOCKER-USER (FORWARD where Docker made none) jump to them.
func (p egressPolicy) script() string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	w("set -eu")
	w("PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	w(`for t in iptables iptables-restore ip awk; do command -v "$t" >/dev/null || { echo "$t isn't installed" >&2; exit 3; }; done`)
	// The networks the host itself is on (not containers'), its gateways and its resolvers.
	w(`nets=$(ip -4 route show scope link proto kernel | awk '{d=""; for(i=1;i<NF;i++) if($i=="dev") d=$(i+1); if(d!="" && d!="lo" && d!="docker0" && d!="docker_gwbridge" && d!~/^(br-|veth|vx-)/) print $1}')`)
	w(`gws=$(ip -4 route show default | awk '{for(i=1;i<NF;i++) if($i=="via") print $(i+1)}')`)
	w(`dns=$(cat /etc/resolv.conf /run/systemd/resolve/resolv.conf 2>/dev/null | awk '$1=="nameserver" && $2~/^[0-9.]+$/ && $2!~/^127\./ {print $2}' | sort -u)`)
	w("deny=%q", strings.Join(p.Deny, " "))
	w("rules=$(")
	w("echo '*filter'")
	for _, c := range []string{"TARMAC-FORWARD", "TARMAC-FORWARD-CTR", "TARMAC-INPUT", "TARMAC-INPUT-CTR"} {
		w("echo ':%s - [0:0]'", c)
	}
	// Forwarded: replies pass; new connections from containers are checked.
	w("echo '-A TARMAC-FORWARD -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN'")
	for _, i := range containerIfaces {
		w("echo '-A TARMAC-FORWARD -i %s -j TARMAC-FORWARD-CTR'", i)
	}
	w(`for d in $dns; do echo "-A TARMAC-FORWARD-CTR -d $d -p udp --dport 53 -j RETURN"; echo "-A TARMAC-FORWARD-CTR -d $d -p tcp --dport 53 -j RETURN"; done`)
	for _, port := range p.MirrorPorts {
		w("echo '-A TARMAC-FORWARD-CTR -i docker0 -p tcp -m conntrack --ctstate DNAT --ctorigdstport %d -j RETURN'", port)
	}
	// A port published on any of the node's addresses, reached from a container.
	w("echo '-A TARMAC-FORWARD-CTR -m conntrack --ctstate DNAT -j REJECT'")
	w(`for d in $deny $nets $gws; do echo "-A TARMAC-FORWARD-CTR -d $d -j REJECT"; done`)
	// To the node itself: DNS, the storage relay (from the storage network) and the
	// mirrors (from the default bridge) only.
	w("echo '-A TARMAC-INPUT -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN'")
	for _, i := range containerIfaces {
		w("echo '-A TARMAC-INPUT -i %s -j TARMAC-INPUT-CTR'", i)
	}
	w("echo '-A TARMAC-INPUT-CTR -p udp --dport 53 -j RETURN'")
	w("echo '-A TARMAC-INPUT-CTR -p tcp --dport 53 -j RETURN'")
	if p.StoragePort > 0 {
		w("echo '-A TARMAC-INPUT-CTR -i %s -p tcp --dport %d -j RETURN'", storageBridge, p.StoragePort)
	}
	for _, port := range p.MirrorPorts {
		w("echo '-A TARMAC-INPUT-CTR -i docker0 -p tcp --dport %d -j RETURN'", port)
	}
	w("echo '-A TARMAC-INPUT-CTR -j REJECT'")
	w("echo COMMIT")
	w(")")
	w(`printf '%%s\n' "$rules" | iptables-restore -w --noflush 2>/dev/null || printf '%%s\n' "$rules" | iptables-restore --noflush`)
	// The jumps: DOCKER-USER runs before Docker's own rules accept container traffic.
	w(`fwd=DOCKER-USER; iptables -w -n -L DOCKER-USER >/dev/null 2>&1 || { fwd=FORWARD; echo "no DOCKER-USER chain; using FORWARD" >&2; }`)
	w(`iptables -w -C "$fwd" -j TARMAC-FORWARD 2>/dev/null || iptables -w -I "$fwd" 1 -j TARMAC-FORWARD`)
	w(`iptables -w -C INPUT -j TARMAC-INPUT 2>/dev/null || iptables -w -I INPUT 1 -j TARMAC-INPUT`)
	w(`echo "in place: denied $(echo $deny $nets $gws | wc -w) destinations"`)
	return b.String()
}

// applyNetworkPolicy puts node n's policy in place, through a helper container with the
// host's network and root filesystem.
func applyNetworkPolicy(ctx context.Context, n *node) error {
	script := fleet.egressPolicyFor(n).script()
	out, err := dockerOutput(withNode(ctx, n), "run", "--rm", "--privileged", "--network", "host",
		"-v", "/:/host", "--label", "tarmac.helper=network-policy", "--entrypoint", "chroot",
		nodeHelperImage, "/host", "/bin/sh", "-c", script)
	if err != nil {
		return fmt.Errorf("%s", lastLine(err.Error()))
	}
	slog.Debug("network policy applied", "node", n.ID, "result", lastLine(out))
	return nil
}

// policyState is a node's network policy as last applied: when, and why it failed.
type policyState struct {
	At  time.Time
	Err string
}

// networkPolicies tracks each node's policy, and takes requests to apply one now.
type networkPolicies struct {
	mu    sync.Mutex
	state map[string]policyState // node ID → last attempt
	kicks chan string            // node IDs to apply now
}

// nodePolicies is every node's network policy. runNetworkPolicy applies them.
var nodePolicies = &networkPolicies{state: map[string]policyState{}, kicks: make(chan string, 32)}

// networkPolicyOff says the operator turned the policy off (TARMAC_NETWORK_POLICY=off).
func networkPolicyOff() bool { return strings.EqualFold(os.Getenv("TARMAC_NETWORK_POLICY"), "off") }

// kick asks for node id's policy to be applied now (a node that came back may have
// rebooted, losing it); it never blocks.
func (p *networkPolicies) kick(id string) {
	select {
	case p.kicks <- id:
	default:
	}
}

// record notes an attempt on node id, logging when the policy goes in or fails.
func (p *networkPolicies) record(id string, err error) {
	p.mu.Lock()
	prev, seen := p.state[id]
	st := policyState{At: time.Now()}
	if err != nil {
		st.Err = err.Error()
	}
	p.state[id] = st
	p.mu.Unlock()
	switch {
	case err != nil:
		slog.Error("couldn't put a node's network policy in place: its containers can reach the node and the platform", "node", id, "err", err)
	case !seen || prev.Err != "":
		slog.Info("network policy in place", "node", id)
	}
}

// status is node id's policy for operators: "ok", or what's wrong.
func (p *networkPolicies) status(id string) string {
	if networkPolicyOff() {
		return "off (TARMAC_NETWORK_POLICY=off): containers can reach the node and the platform"
	}
	p.mu.Lock()
	st, ok := p.state[id]
	p.mu.Unlock()
	switch {
	case !ok:
		return "not in place yet"
	case st.Err != "":
		return "not in place: " + st.Err
	}
	return "ok"
}

// apply applies node n's policy now, recording how it went.
func (p *networkPolicies) apply(n *node) {
	ctx, cancel := context.WithTimeout(context.Background(), networkPolicyTimeout)
	defer cancel()
	p.record(n.ID, applyNetworkPolicy(ctx, n))
}

// runNetworkPolicy applies every reachable node's policy now and every
// networkPolicyEvery, and a node's whenever it's kicked, for as long as the API runs.
// One goroutine does it all, so a node's policy is never applied twice at once.
func (s *server) runNetworkPolicy() {
	if networkPolicyOff() {
		slog.Warn("TARMAC_NETWORK_POLICY=off: containers on the nodes can reach the nodes and the platform's services")
		return
	}
	all := func() {
		for _, n := range fleet.all() {
			if n.up.Load() {
				nodePolicies.apply(n)
			}
		}
	}
	all()
	tick := time.NewTicker(networkPolicyEvery)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			all()
		case id := <-nodePolicies.kicks:
			if n := fleet.node(id); n.ID == id && n.up.Load() {
				nodePolicies.apply(n)
			}
		}
	}
}
