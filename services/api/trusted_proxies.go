// Proxies in front of the API other than the edge router (which proves itself with
// EDGE_SECRET): a tunnel or load balancer on this machine or network that appends the
// client's address to X-Forwarded-For. Their addresses go in TRUSTED_PROXIES (CIDRs or
// addresses, comma-separated; the edge reads the same setting). Without it, every
// request through such a proxy looks like it comes from the proxy, so the per-address
// limits can't tell its clients apart (auth_limits.go skips them for loopback).

package main

import (
	"net"
	"os"
	"strconv"
	"strings"
)

// trustedProxies are the networks whose X-Forwarded-For is believed (TRUSTED_PROXIES).
var trustedProxies = parseProxies(os.Getenv("TRUSTED_PROXIES"))

// parseProxies parses a comma-separated list of CIDRs and addresses, skipping anything
// else.
func parseProxies(list string) []*net.IPNet {
	var nets []*net.IPNet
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
			nets = append(nets, n)
		}
	}
	return nets
}

// inNets reports whether ip is in one of nets.
func inNets(nets []*net.IPNet, ip net.IP) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// proxiedClient is, for a request from peer when peer is one of proxies, the client the
// X-Forwarded-For headers xff name: the last address that isn't itself a proxy. ok is
// false for anyone else, or headers that name no client.
func proxiedClient(proxies []*net.IPNet, peer string, xff []string) (string, bool) {
	if p := net.ParseIP(peer); p == nil || !inNets(proxies, p) {
		return "", false
	}
	var entries []string
	for _, h := range xff {
		entries = append(entries, strings.Split(h, ",")...)
	}
	for i := len(entries) - 1; i >= 0; i-- {
		ip := net.ParseIP(strings.TrimSpace(entries[i]))
		if ip == nil {
			return "", false // a proxy wouldn't write this: don't guess past it
		}
		if !inNets(proxies, ip) {
			return ip.String(), true
		}
	}
	return "", false
}
