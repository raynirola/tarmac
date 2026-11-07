// Who a connection or request comes from, for the caps in caps.go and the addresses
// passed on to apps and the dashboard. A client is counted by its IPv4 address or its
// IPv6 /56 (a home or office usually has at least that much), and also with its
// neighbours: the IPv4 /24 or IPv6 /48 around it.
//
// A proxy in front of the edge on the same machine or network (a tunnel, a load
// balancer) makes every client look like the proxy. Its addresses go in TRUSTED_PROXIES
// (e.g. 127.0.0.1/32 for a tunnel on this machine): the edge then takes the client from
// the X-Forwarded-For the proxy appends to. Loopback and trusted proxies that don't name
// a client are counted together under one cap of their own, half of everything, so they
// can never take all of the edge.

package main

import (
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strconv"
	"strings"
)

// trustedProxies are the proxies whose X-Forwarded-For is believed (TRUSTED_PROXIES).
var trustedProxies = parseProxies(os.Getenv("TRUSTED_PROXIES"))

// proxies is a list of networks proxies are in.
type proxies []*net.IPNet

// parseProxies parses a comma-separated list of CIDRs and addresses, skipping anything
// else.
func parseProxies(list string) proxies {
	var p proxies
	for _, s := range strings.Split(list, ",") {
		s = strings.TrimSpace(s)
		if ip := net.ParseIP(s); ip != nil { // a single address
			bits := 128
			if ip.To4() != nil {
				bits = 32
			}
			s += "/" + strconv.Itoa(bits)
		}
		if _, n, err := net.ParseCIDR(s); err == nil {
			p = append(p, n)
		}
	}
	return p
}

// trusts reports whether ip is one of the proxies.
func (p proxies) trusts(ip net.IP) bool {
	for _, n := range p {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// peerIP is the address at the other end of a connection, nil if it can't be told.
func peerIP(addr string) net.IP {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	return net.ParseIP(host)
}

// forwardedClient is, for a request from one of the proxies, the client it names: the
// last address in X-Forwarded-For that isn't itself one of them. ok is false for a
// request from anyone else or a header that names no client.
func (p proxies) forwardedClient(r *http.Request) (client net.IP, ok bool) {
	if peer := peerIP(r.RemoteAddr); peer == nil || !p.trusts(peer) {
		return nil, false
	}
	var entries []string
	for _, h := range r.Header.Values("X-Forwarded-For") {
		entries = append(entries, strings.Split(h, ",")...)
	}
	for i := len(entries) - 1; i >= 0; i-- {
		ip := net.ParseIP(strings.TrimSpace(entries[i]))
		if ip == nil {
			return nil, false // a proxy wouldn't write this: don't guess past it
		}
		if !p.trusts(ip) {
			return ip, true
		}
	}
	return nil, false
}

// clientIP is the address a request comes from: the client a trusted proxy names, else
// the connection's own.
func clientIP(r *http.Request) net.IP {
	if ip, ok := trustedProxies.forwardedClient(r); ok {
		return ip
	}
	return peerIP(r.RemoteAddr)
}

// setForwarded sets the X-Forwarded headers of a proxied request. X-Forwarded-For is
// the client alone, as the edge tells it (clientIP): for a request through a trusted
// proxy, the client it named rather than the proxy. Nothing else the client sent in it
// is passed on.
func setForwarded(r *httputil.ProxyRequest) {
	r.SetXForwarded()
	if ip, ok := trustedProxies.forwardedClient(r.In); ok {
		r.Out.Header.Set("X-Forwarded-For", ip.String())
	}
}

// Prefix lengths clients are counted by.
const (
	ipv6ClientBits = 56 // one client
	ipv4NetBits    = 24 // a client's neighbours
	ipv6NetBits    = 48
)

// capKey is one count a connection or request goes under, and its cap.
type capKey struct {
	key string
	max int
}

// clientCaps are the caps of one kind of thing (connections or requests): in all, from
// one client, from its network, and from loopback and proxies together.
type clientCaps struct {
	all, perClient, perNet, proxies int
}

// newClientCaps is the caps for total in all and perClient from one client: a network
// holds four clients' worth, and neither a network nor the proxies more than half.
func newClientCaps(total, perClient int) clientCaps {
	half := max(total/2, 1)
	perClient = min(perClient, half)
	return clientCaps{all: total, perClient: perClient, perNet: min(4*perClient, half), proxies: half}
}

// keys are the counts something from ip goes under. Loopback, proxies and anything
// without an address share the proxies' count.
func (c clientCaps) keys(ip net.IP) []capKey {
	all := capKey{"*", c.all}
	if ip == nil || ip.IsLoopback() || trustedProxies.trusts(ip) {
		return []capKey{all, {"proxies", c.proxies}}
	}
	return []capKey{all, {"ip " + clientKey(ip), c.perClient}, {"net " + netKey(ip), c.perNet}}
}

// clientKey is the address a client is counted as: its IPv4 address or IPv6 /56.
func clientKey(ip net.IP) string {
	if ip4 := ip.To4(); ip4 != nil {
		return ip4.String()
	}
	return ip.Mask(net.CIDRMask(ipv6ClientBits, 128)).String() + "/56"
}

// netKey is the network a client's neighbours share: its IPv4 /24 or IPv6 /48.
func netKey(ip net.IP) string {
	if ip4 := ip.To4(); ip4 != nil {
		return ip4.Mask(net.CIDRMask(ipv4NetBits, 32)).String() + "/24"
	}
	return ip.Mask(net.CIDRMask(ipv6NetBits, 128)).String() + "/48"
}

// counts is how many are open under each key.
type counts map[string]int

// full is the first of keys already at its cap, if any.
func (c counts) full(keys []capKey) (capKey, bool) {
	for _, k := range keys {
		if c[k.key] >= k.max {
			return k, true
		}
	}
	return capKey{}, false
}

// add counts n more (or fewer) under each of keys, forgetting keys that reach zero.
func (c counts) add(keys []capKey, n int) {
	for _, k := range keys {
		if c[k.key] += n; c[k.key] <= 0 {
			delete(c, k.key)
		}
	}
}
