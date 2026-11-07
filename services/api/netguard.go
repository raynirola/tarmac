// Which addresses the platform's outbound requests may reach on a tenant's behalf:
// webhooks, Git clones and image registries go to the public internet only, never to
// loopback, private networks, link-local (cloud metadata), carrier-grade NAT or other
// special-use ranges, also when one is wrapped in an IPv6 address. Connections are
// checked when they're dialled (publicDialer), after DNS, so a name that resolves to a
// private address, or changes to one between a check and the connection, is refused.

package main

import (
	"errors"
	"net"
	"net/netip"
	"syscall"
	"time"
)

// nonPublicPrefixes are address ranges beyond netip's own classes that aren't the
// public internet: this network, carrier-grade NAT (and Tailscale), IETF protocol
// assignments, the 6to4 relay anycast, benchmarking, documentation, reserved, and the
// IPv6 IPv4-compatible, discard, local-use NAT64, IETF protocol (Teredo, ORCHID),
// documentation and SRv6 prefixes.
var nonPublicPrefixes = func() []netip.Prefix {
	var ps []netip.Prefix
	for _, s := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"::/96", "100::/64", "64:ff9b:1::/48", "2001::/23", "2001:db8::/32", "3fff::/20", "5f00::/16", "fec0::/10"} {
		ps = append(ps, netip.MustParsePrefix(s))
	}
	return ps
}()

// nat64Prefix is the well-known NAT64 prefix, whose addresses carry an IPv4 one in
// their last four bytes; sixToFourPrefix (6to4) carries one in bytes 2 to 5.
var (
	nat64Prefix     = netip.MustParsePrefix("64:ff9b::/96")
	sixToFourPrefix = netip.MustParsePrefix("2002::/16")
)

// embeddedIPv4 is the IPv4 address an IPv6 one stands for (IPv4-mapped, NAT64 or
// 6to4), or ip itself.
func embeddedIPv4(ip netip.Addr) netip.Addr {
	ip = ip.Unmap()
	b := ip.As16()
	switch {
	case nat64Prefix.Contains(ip):
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	case sixToFourPrefix.Contains(ip):
		return netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]})
	}
	return ip
}

// publicAddr reports whether an address is on the public internet: not loopback,
// private, link-local (cloud metadata), carrier-grade NAT, multicast, unspecified or
// reserved, also when wrapped in IPv6.
func publicAddr(ip netip.Addr) bool {
	ip = embeddedIPv4(ip)
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return false
	}
	if ip.Is4() && ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// errNotPublic refuses a connection to an address that isn't on the public internet.
var errNotPublic = errors.New("not a public internet address")

// dialPublicOnly is a net.Dialer Control function that refuses connections to
// addresses that aren't public (publicAddr).
func dialPublicOnly(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !publicAddr(ip) {
		return &net.AddrError{Err: errNotPublic.Error(), Addr: host}
	}
	return nil
}

// publicDialer dials only public addresses, giving up on a connection after timeout.
func publicDialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{Timeout: timeout, Control: dialPublicOnly}
}

// refusedNotPublic reports whether err is a connection dialPublicOnly refused.
func refusedNotPublic(err error) bool {
	var ae *net.AddrError
	return errors.As(err, &ae) && ae.Err == errNotPublic.Error()
}
