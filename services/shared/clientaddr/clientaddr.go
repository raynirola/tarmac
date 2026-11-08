// Package clientaddr says which client and network an address belongs to, for limits
// counted per client. The API and the edge both use it, so a client counts as the same
// one in both.
//
// An IPv4 client is its address and its network the /24 around it. An IPv6 client is
// the prefix its provider hands out (CLIENT_IPV6_PREFIX bits, default 56: a home or
// office usually gets at least a /56 and can pick any address in it), and its network
// is a wider prefix (NETWORK_IPV6_PREFIX bits, default 48). An IPv4 address written as
// IPv6 (::ffff:192.0.2.1) is the IPv4 address.
package clientaddr

import (
	"fmt"
	"net"
	"os"
	"strconv"
)

// The default prefix lengths, and the IPv4 network's.
const (
	DefaultClientBits = 56
	DefaultNetBits    = 48
	ipv4NetBits       = 24
)

// Grouping is how addresses are grouped into clients and networks.
type Grouping struct {
	ClientBits int // an IPv6 client's prefix length
	NetBits    int // an IPv6 network's, at most ClientBits
}

// FromEnv reads CLIENT_IPV6_PREFIX and NETWORK_IPV6_PREFIX through getenv. A client
// prefix is 32 to 128 bits, a network one 16 bits to the client's. Anything else is an
// error, with the defaults in its place.
func FromEnv(getenv func(string) string) (Grouping, error) {
	g := Grouping{ClientBits: DefaultClientBits, NetBits: DefaultNetBits}
	client, err := prefix(getenv, "CLIENT_IPV6_PREFIX", DefaultClientBits, 32, 128)
	if err != nil {
		return g, err
	}
	net, err := prefix(getenv, "NETWORK_IPV6_PREFIX", min(DefaultNetBits, client), 16, client)
	if err != nil {
		return g, err
	}
	return Grouping{ClientBits: client, NetBits: net}, nil
}

// prefix is the prefix length in key, from lo to hi bits, or fallback when it's unset.
func prefix(getenv func(string) string, key string, fallback, lo, hi int) (int, error) {
	v := getenv(key)
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return fallback, fmt.Errorf("%s=%q isn't a prefix length from %d to %d", key, v, lo, hi)
	}
	return n, nil
}

// Default is the grouping from the environment, or the defaults if it's wrong (Err).
var Default, Err = FromEnv(os.Getenv)

// Client is the client ip is counted as: an IPv4 address, or an IPv6 prefix such as
// 2001:db8:0:100::/56.
func (g Grouping) Client(ip net.IP) string {
	if ip4 := ip.To4(); ip4 != nil {
		return ip4.String()
	}
	return mask(ip, g.ClientBits)
}

// Network is the network ip's neighbours share: an IPv4 /24, or an IPv6 prefix of
// NetBits.
func (g Grouping) Network(ip net.IP) string {
	if ip4 := ip.To4(); ip4 != nil {
		return ip4.Mask(net.CIDRMask(ipv4NetBits, 32)).String() + "/" + strconv.Itoa(ipv4NetBits)
	}
	return mask(ip, g.NetBits)
}

// ClientOf is Client of the address in s, or s itself if it isn't one.
func (g Grouping) ClientOf(s string) string {
	if ip := net.ParseIP(s); ip != nil {
		return g.Client(ip)
	}
	return s
}

// mask is the IPv6 prefix of bits around ip, as prefix/bits.
func mask(ip net.IP, bits int) string {
	if ip.To16() == nil {
		return ip.String()
	}
	return ip.Mask(net.CIDRMask(bits, 128)).String() + "/" + strconv.Itoa(bits)
}
