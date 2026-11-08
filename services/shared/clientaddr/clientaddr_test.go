package clientaddr

import (
	"net"
	"testing"
)

// TestDefaults checks the default grouping: IPv4 by address and /24, IPv6 by /56 and /48.
func TestDefaults(t *testing.T) {
	g, err := FromEnv(func(string) string { return "" })
	if err != nil || g != (Grouping{56, 48}) {
		t.Fatalf("FromEnv() = %v, %v", g, err)
	}
	for _, tc := range []struct{ ip, client, network string }{
		{"203.0.113.7", "203.0.113.7", "203.0.113.0/24"},
		{"::ffff:203.0.113.7", "203.0.113.7", "203.0.113.0/24"},
		{"2001:db8:1:2:3:4:5:6", "2001:db8:1::/56", "2001:db8:1::/48"},
		{"2001:db8:1:ff:ffff::1", "2001:db8:1::/56", "2001:db8:1::/48"},
		{"2001:db8:1:100::1", "2001:db8:1:100::/56", "2001:db8:1::/48"},
		{"2001:db8:2::1", "2001:db8:2::/56", "2001:db8:2::/48"},
	} {
		ip := net.ParseIP(tc.ip)
		if got := g.Client(ip); got != tc.client {
			t.Errorf("Client(%s) = %s, want %s", tc.ip, got, tc.client)
		}
		if got := g.Network(ip); got != tc.network {
			t.Errorf("Network(%s) = %s, want %s", tc.ip, got, tc.network)
		}
		if got := g.ClientOf(tc.ip); got != tc.client {
			t.Errorf("ClientOf(%s) = %s, want %s", tc.ip, got, tc.client)
		}
	}
	if got := g.ClientOf("not an address"); got != "not an address" {
		t.Errorf("ClientOf(junk) = %q", got)
	}
}

// TestFromEnv checks configured prefixes, and that bad ones are refused for the defaults.
func TestFromEnv(t *testing.T) {
	for _, tc := range []struct {
		client, network string
		want            Grouping
		err             bool
	}{
		{"64", "", Grouping{64, 48}, false},
		{"64", "56", Grouping{64, 56}, false},
		{"40", "", Grouping{40, 40}, false},
		{"128", "128", Grouping{128, 128}, false},
		{"56", "60", Grouping{56, 48}, true},
		{"20", "", Grouping{56, 48}, true},
		{"x", "", Grouping{56, 48}, true},
		{"", "8", Grouping{56, 48}, true},
	} {
		env := map[string]string{"CLIENT_IPV6_PREFIX": tc.client, "NETWORK_IPV6_PREFIX": tc.network}
		g, err := FromEnv(func(k string) string { return env[k] })
		if g != tc.want || (err != nil) != tc.err {
			t.Errorf("%q/%q: %v, %v; want %v, error %v", tc.client, tc.network, g, err, tc.want, tc.err)
		}
	}
	g := Grouping{64, 48}
	if got := g.Client(net.ParseIP("2001:db8:1:2:3::1")); got != "2001:db8:1:2::/64" {
		t.Errorf("Client with /64 = %s", got)
	}
}
