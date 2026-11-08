// Probing that each node's network policy (egress.go) holds, not only that its rules
// are there: rules can be in place and still not stop anything (another firewall
// backend, a Docker rule accepting first, a chain nobody jumps to). After each apply
// and each check, a short-lived container on the node tries to open TCP connections to
// a sample of what the policy denies: the node's own addresses (on a port a listener
// of the probe's holds open there, and SSH's), the container's own gateway, the node's
// gateways, the relays and cloud metadata. It does so from a network made for the
// probe and from Docker's default bridge. Any connection that opens means the policy
// doesn't hold, and the node's status says so. The probe also tries one destination
// containers may reach (TARMAC_NETWORK_PROBE_ALLOWED, 1.1.1.1:443 by default), so a
// probe that can't reach anything isn't taken for a policy that works; if the node
// itself can't reach it either (no internet), that part is skipped.
// TARMAC_NETWORK_PROBE=off turns the probe off (the status says so).

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// How long a node's probe may take, and the label on everything it makes.
const (
	networkProbeTimeout = 45 * time.Second
	probeLabel          = "tarmac.helper=network-probe"
)

// probePorts are the ports the probe tries on the node's gateways: SSH, the web, and
// Postgres (what the home lab's host gateway forwards to on the Mac).
var probePorts = []int{22, 80, 443, 5432}

// probeGateway stands, in a target, for the probe container's own gateway (the node's
// address on its network), which only the container knows.
const probeGateway = "gateway"

// metadataIPv4 is the cloud metadata service's address.
const metadataIPv4 = "169.254.169.254"

// networkProbeOff says the operator turned the probe off (TARMAC_NETWORK_PROBE=off).
func networkProbeOff() bool { return strings.EqualFold(os.Getenv("TARMAC_NETWORK_PROBE"), "off") }

// probeAllowed is the destination containers should reach, as host:port, or "" if
// none is to be tried (TARMAC_NETWORK_PROBE_ALLOWED=off, or not an IP address and port).
func probeAllowed() string {
	v := strings.TrimSpace(env("TARMAC_NETWORK_PROBE_ALLOWED", "1.1.1.1:443"))
	if t, ok := probeTarget(v); ok {
		return t
	}
	if !strings.EqualFold(v, "off") {
		probeAllowedWarning.Do(func() {
			slog.Warn("TARMAC_NETWORK_PROBE_ALLOWED isn't an IP address and port; the network probe tries nothing containers may reach", "value", v)
		})
	}
	return ""
}

// probeAllowedWarning says once that TARMAC_NETWORK_PROBE_ALLOWED is unusable.
var probeAllowedWarning sync.Once

// probeTarget is host:port as the probe takes it (an IPv6 host in brackets), if host
// is an IP address and port a port.
func probeTarget(hostport string) (string, bool) {
	host, port, err := net.SplitHostPort(hostport)
	p, perr := strconv.Atoi(port)
	ip := net.ParseIP(host)
	if err != nil || perr != nil || p <= 0 || p > 65535 || ip == nil {
		return "", false
	}
	return net.JoinHostPort(ip.String(), strconv.Itoa(p)), true
}

// probeFound is what a node's policy script found out about it (policyTargets): its
// own addresses and its gateways.
type probeFound struct{ locals, gateways []string }

// probeFoundIn reads probeFound from a policy script's output, keeping only IP
// addresses.
func probeFoundIn(out string) probeFound {
	var f probeFound
	for _, line := range strings.Split(out, "\n") {
		key, rest, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || key != "locals" && key != "gateways" {
			continue
		}
		for _, a := range strings.Fields(rest) {
			if ip := net.ParseIP(a); ip != nil {
				if key == "locals" {
					f.locals = append(f.locals, ip.String())
				} else {
					f.gateways = append(f.gateways, ip.String())
				}
			}
		}
	}
	return f
}

// probeTargets are the destinations, as host:port, a container on a node must not
// reach: the node's own addresses (found, and its configured address) on listen, the
// probe's listener there, and on SSH's port; the container's gateway likewise; the
// node's gateways on probePorts (not link-local ones, which need an interface to name);
// the relays (host:port); and cloud metadata.
func probeTargets(address string, found probeFound, relays []string, listen int) []string {
	var out []string
	add := func(host string, ports ...int) {
		for _, p := range ports {
			if host == probeGateway {
				out = append(out, probeGateway+":"+strconv.Itoa(p))
			} else if t, ok := probeTarget(net.JoinHostPort(host, strconv.Itoa(p))); ok {
				out = append(out, t)
			}
		}
	}
	locals := append(slices.Clone(found.locals), address)
	if len(locals) > 6 { // a sample: a node with many addresses is probed on a few
		locals = append(locals[:5], address)
	}
	for _, l := range locals {
		add(l, listen, 22)
	}
	add(probeGateway, listen, 22)
	for _, g := range found.gateways {
		if ip := net.ParseIP(g); ip != nil && !ip.IsLinkLocalUnicast() {
			add(g, probePorts...)
		}
	}
	for _, r := range relays {
		if t, ok := probeTarget(r); ok {
			out = append(out, t)
		}
	}
	add(metadataIPv4, 80)
	slices.Sort(out)
	return slices.Compact(out)
}

// probeScript runs in the probe's container, with the targets as its arguments and the
// destination it should reach in $ALLOWED: it tries each at once, with a short timeout,
// printing "reached <target>" for each that opened and "allowed <target>" if the
// allowed one did, then "probed" once all are done.
const probeScript = `gw=$(ip route 2>/dev/null | awk '$1=="default" {print $3; exit}')
for t in "$@"; do
  case "$t" in ` + probeGateway + `:*) [ -n "$gw" ] || continue; t="$gw:${t#` + probeGateway + `:}";; esac
  (socat -u /dev/null "TCP:$t,connect-timeout=2" >/dev/null 2>&1 && echo "reached $t") &
done
if [ -n "${ALLOWED:-}" ]; then
  (socat -u /dev/null "TCP:$ALLOWED,connect-timeout=4" >/dev/null 2>&1 && echo "allowed $ALLOWED") &
fi
wait
echo probed
`

// probeListenScript holds a port open on every one of the node's addresses ($1), for a
// minute at most, accepting connections and closing them.
const probeListenScript = `if [ -e /proc/net/if_inet6 ]; then timeout 60 socat "TCP6-LISTEN:$1,ipv6only=0,fork,reuseaddr" /dev/null 2>/dev/null; fi
exec timeout 60 socat "TCP4-LISTEN:$1,fork,reuseaddr" /dev/null
`

// probeResult is what one probe container's output says.
type probeResult struct {
	reached []string
	allowed bool
	done    bool
}

// parseProbe reads probeScript's output.
func parseProbe(out string) probeResult {
	var r probeResult
	for _, line := range strings.Split(out, "\n") {
		switch f := strings.Fields(line); {
		case len(f) == 2 && f[0] == "reached":
			r.reached = append(r.reached, f[1])
		case len(f) == 2 && f[0] == "allowed":
			r.allowed = true
		case len(f) == 1 && f[0] == "probed":
			r.done = true
		}
	}
	return r
}

// probeDocker runs the probe's docker commands; tests replace it.
var probeDocker = dockerOutput

// probeReachability probes node n's policy with what its script found out about it,
// returning what a container could reach that it shouldn't, or why it couldn't tell.
// Everything it makes on the node goes when it's done (and any a probe cut short left
// behind, the next time).
func probeReachability(ctx context.Context, n *node, found probeFound) error {
	ctx = withNode(ctx, n)
	cleanupProbes(ctx)
	id := strings.ToLower(randomKey(10, true))
	network, listener := "tarmac-probe-"+id, "tarmac-probe-listen-"+id
	if _, err := probeDocker(ctx, "network", "create", "--label", probeLabel, network); err != nil {
		return fmt.Errorf("the reachability probe couldn't make its network: %s", lastLine(err.Error()))
	}
	defer probeDocker(context.WithoutCancel(ctx), "network", "rm", network)
	port := 20000 + rand.IntN(40000)
	if _, err := probeDocker(ctx, "run", "-d", "--rm", "--name", listener, "--network", "host", "--label", probeLabel,
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--entrypoint", "sh", helperImage(),
		"-c", probeListenScript, "sh", strconv.Itoa(port)); err != nil {
		return fmt.Errorf("the reachability probe couldn't start its listener: %s", lastLine(err.Error()))
	}
	defer probeDocker(context.WithoutCancel(ctx), "rm", "-f", listener)
	if err := waitForListener(ctx, listener, port); err != nil {
		return err
	}
	targets := probeTargets(n.Address, found, []string{fleet.cfg.Relay.Listen, fleet.cfg.Relay.Registry}, port)
	allowed := probeAllowed()
	var reached []string
	reachedAllowed := false
	for _, on := range []string{network, "bridge"} {
		r, err := runProbe(ctx, on, allowed, targets)
		if err != nil {
			return err
		}
		from := "a new network"
		if on == "bridge" {
			from = "Docker's default bridge"
		}
		for _, t := range r.reached {
			reached = append(reached, t+" (from "+from+")")
		}
		reachedAllowed = reachedAllowed || r.allowed
	}
	if len(reached) > 0 {
		return fmt.Errorf("a container reached %s, which the policy denies", strings.Join(reached, ", "))
	}
	if allowed != "" && !reachedAllowed {
		// Only if the node itself reaches it is a container that can't telling.
		if r, err := runProbe(ctx, "host", allowed, nil); err == nil && r.allowed {
			return fmt.Errorf("a container couldn't reach %s though the node can, so the probe proves nothing (or the policy cuts containers off the internet)", allowed)
		}
	}
	return nil
}

// runProbe runs probeScript in a container on network, unprivileged.
func runProbe(ctx context.Context, network, allowed string, targets []string) (probeResult, error) {
	args := []string{"run", "--rm", "--network", network, "--label", probeLabel, "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--read-only", "-e", "ALLOWED=" + allowed, "--entrypoint", "sh",
		helperImage(), "-c", probeScript, "sh"}
	out, err := probeDocker(ctx, append(args, targets...)...)
	if err != nil {
		return probeResult{}, fmt.Errorf("the reachability probe couldn't run on %s: %s", network, lastLine(err.Error()))
	}
	r := parseProbe(out)
	if !r.done {
		return r, fmt.Errorf("the reachability probe on %s didn't finish: %s", network, lastLine(out))
	}
	return r, nil
}

// waitForListener waits, a few seconds at most, for the probe's listener to take
// connections on port, so a target on it that refuses means the policy refused it.
func waitForListener(ctx context.Context, listener string, port int) error {
	for range 10 {
		if _, err := probeDocker(ctx, "exec", listener, "socat", "-u", "/dev/null", "TCP4:127.0.0.1:"+strconv.Itoa(port)+",connect-timeout=1"); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return errors.New("the reachability probe's listener didn't start")
}

// cleanupProbes removes what earlier probes on the context's node left behind.
func cleanupProbes(ctx context.Context) {
	if ids, err := probeDocker(ctx, "ps", "-aq", "--filter", "label="+probeLabel); err == nil && strings.TrimSpace(ids) != "" {
		probeDocker(ctx, append([]string{"rm", "-f"}, strings.Fields(ids)...)...)
	}
	probeDocker(ctx, "network", "prune", "-f", "--filter", "label="+probeLabel)
}
