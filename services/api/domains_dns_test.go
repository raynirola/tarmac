// Tests of how TXT challenges are looked up: which resolvers, and that they must agree.

package main

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// TestParseResolvers checks DOMAIN_DNS_RESOLVERS: DNS over TLS on port 853 unless
// given, the certificate checked against the host (name or IP), and bad lists refused.
func TestParseResolvers(t *testing.T) {
	got, err := parseResolvers(" 1.1.1.1, dns.google:8853 ,2606:4700:4700::1111,[2001:4860:4860::8888]:853,")
	if err != nil {
		t.Fatal(err)
	}
	want := []dotResolver{
		{"1.1.1.1:853", "1.1.1.1", nil},
		{"dns.google:8853", "dns.google", nil},
		{"[2606:4700:4700::1111]:853", "2606:4700:4700::1111", nil},
		{"[2001:4860:4860::8888]:853", "2001:4860:4860::8888", nil},
	}
	if !slices.Equal(got, want) {
		t.Errorf("parseResolvers = %v, want %v", got, want)
	}
	for _, bad := range []string{"", " , ", "https://dns.google/dns-query", "dns.google:", "dns.google:853:1", "dns_google", "-dns.google", "dns..google"} {
		if _, err := parseResolvers(bad); err == nil {
			t.Errorf("parseResolvers(%q) should fail", bad)
		}
	}
	if len(mustChallengeLookups(defaultChallengeResolvers)) != 2 {
		t.Error("two public resolvers by default")
	}
}

// TestChallengeAgreement checks that every resolver must see the token: one that's
// spoofed, down or behind can't verify a domain on its own.
func TestChallengeAgreement(t *testing.T) {
	old := challengeLookups
	defer func() { challengeLookups = old }()
	sees := func(records ...string) txtLookup {
		return func(context.Context, string) ([]string, error) { return records, nil }
	}
	fails := func(context.Context, string) ([]string, error) { return nil, errors.New("timeout") }
	ctx := context.Background()
	for name, c := range map[string]struct {
		lookups []txtLookup
		want    bool
	}{
		"all see it":      {[]txtLookup{sees("tarmac-abc"), sees("x", "tarmac-abc")}, true},
		"one disagrees":   {[]txtLookup{sees("tarmac-abc"), sees("tarmac-old")}, false},
		"one fails":       {[]txtLookup{sees("tarmac-abc"), fails}, false},
		"no resolvers":    {nil, false},
		"single resolver": {[]txtLookup{sees("tarmac-abc")}, true},
	} {
		challengeLookups = c.lookups
		if got := hasChallenge(ctx, "www.example.com", "tarmac-abc"); got != c.want {
			t.Errorf("%s: hasChallenge = %v, want %v", name, got, c.want)
		}
	}
}
