// Tests of the check that keeps outbound requests to the public internet.

package main

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"
)

// TestPublicAddrSpecialUse checks the special-use ranges beyond netip's own classes,
// and IPv4 addresses wrapped in IPv6 ones.
func TestPublicAddrSpecialUse(t *testing.T) {
	for in, want := range map[string]bool{
		"100.100.100.200": false, // Alibaba metadata, in carrier-grade NAT
		"100.127.255.254": false, "100.128.0.1": true,
		"192.0.0.170": false, "192.88.99.1": false, "203.0.113.9": false, "240.0.0.1": false,
		"64:ff9b::7f00:1": false, "64:ff9b::a9fe:a9fe": false, "64:ff9b:1::a00:1": false,
		"2002:7f00:1::": false, "2002:a00:1::1": false, "2002:808:808::1": true, // 6to4
		"::7f00:1": false, "2001::1": false, "2001:db8::1": false, "3fff::1": false, "5f00::1": false,
		"fec0::1": false, "ff02::1": false, "2a00:1450:4001::200e": true,
	} {
		if got := publicAddr(netip.MustParseAddr(in)); got != want {
			t.Errorf("publicAddr(%s) = %v, want %v", in, got, want)
		}
	}
}

// TestPublicDialerRefusesPrivate checks that the dialer refuses a loopback listener at
// connect time, and that the refusal is recognised.
func TestPublicDialerRefusesPrivate(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, err = publicDialer(time.Second).DialContext(context.Background(), "tcp", ln.Addr().String())
	if err == nil || !refusedNotPublic(err) {
		t.Fatalf("dialling %s: %v, want a refusal", ln.Addr(), err)
	}
	if refusedNotPublic(context.DeadlineExceeded) {
		t.Error("another error counted as a refusal")
	}
}
