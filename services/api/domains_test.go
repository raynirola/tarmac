// Tests of custom domain checks: which hostnames are refused or reserved, which need
// proof of ownership, and how the TXT record proves it.

package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// TestNormalizeHostname checks hostname syntax: case, trailing dots, IPs and single labels.
func TestNormalizeHostname(t *testing.T) {
	for in, want := range map[string]string{
		"WWW.Example.com.": "www.example.com", " shop.localhost ": "shop.localhost",
		"1.2.3.4": "", "example": "", "a..b": "", "-a.com": "", "a b.com": "", "x.123": "",
	} {
		got, err := normalizeHostname(in)
		if (err != nil) != (want == "") || got != want {
			t.Errorf("normalizeHostname(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

// TestDomainPolicyProduction checks a real apps domain: its whole namespace and the
// platform's hostnames are reserved, private and *.localhost names are refused, and
// other names need proof.
func TestDomainPolicyProduction(t *testing.T) {
	p := domainPolicy{appsDomain: "tarmac.app", reserved: []string{"dash.tarmac.io", "tarmac.local"}}
	for host, ok := range map[string]bool{
		"www.example.com": true, "example.co.uk": true, "app.example.test": true,
		"tarmac.app": false, "web-shop.tarmac.app": false, "x.web-shop.tarmac.app": false, // generated domains, now or later
		"dash.tarmac.io": false, "api.dash.tarmac.io": false, "tarmac.local": false, // the platform's own
		"printer.local": false, "db.internal": false, "shop.localhost": false,
		"nottarmac.app": true,
	} {
		local, err := p.check(host)
		if (err == nil) != ok || local {
			t.Errorf("check(%q) = %v, %v; want ok=%v, not local", host, local, err, ok)
		}
	}
}

// TestDomainPolicyLocal checks a local setup: <name>.localhost needs no proof, but
// nothing nested under an app's domain, and real names still need proof.
func TestDomainPolicyLocal(t *testing.T) {
	p := domainPolicy{appsDomain: "localhost"}
	if local, err := p.check("shop.localhost"); err != nil || !local {
		t.Errorf("shop.localhost: %v, %v; want local", local, err)
	}
	if _, err := p.check("x.web-shop.localhost"); err == nil {
		t.Error("a name under an app's generated domain (cookie injection) must be refused")
	}
	if local, err := p.check("www.example.com"); err != nil || local {
		t.Errorf("www.example.com: %v, %v; want ok, needing proof", local, err)
	}
	sub := domainPolicy{appsDomain: "apps.localhost"}
	if _, err := sub.check("apps.localhost"); err == nil {
		t.Error("the apps domain itself is reserved")
	}
	if local, err := sub.check("shop.localhost"); err != nil || !local {
		t.Errorf("shop.localhost beside apps.localhost: %v, %v; want local", local, err)
	}
}

// TestDomainPolicyLAN checks a local-network setup (APPS_DOMAIN=tarmac.local):
// <name>.local and <name>.localhost need no proof, but not the dashboard's own name,
// names under the apps domain, or nested ones; real names still need proof.
func TestDomainPolicyLAN(t *testing.T) {
	p := domainPolicy{appsDomain: "tarmac.local", reserved: []string{"tarmac.local"}}
	for host, want := range map[string]string{
		"shop.local": "local", "shop.localhost": "local", "www.example.com": "proof",
		"tarmac.local": "refused", "web.tarmac.local": "refused", "a.shop.local": "refused", "db.internal": "refused",
	} {
		local, err := p.check(host)
		got := map[bool]string{true: "local", false: "proof"}[local]
		if err != nil {
			got = "refused"
		}
		if got != want {
			t.Errorf("check(%q) = %s (%v); want %s", host, got, err, want)
		}
	}
}

// TestPlatformHosts checks that the dashboard's names are reserved, but not localhost
// or IP addresses (which would reserve every *.localhost name).
func TestPlatformHosts(t *testing.T) {
	old := dashboardHosts
	dashboardHosts = parseHosts("tarmac.local")
	defer func() { dashboardHosts = old }()
	t.Setenv("RESERVED_HOSTNAMES", "Status.Tarmac.io")
	t.Setenv("TARMAC_API_URL", "https://api.tarmac.io")
	t.Setenv("REGISTRY_URL", "localhost:5050")
	got := platformHosts("http://localhost:8080")
	slices.Sort(got)
	if want := []string{"api.tarmac.io", "status.tarmac.io", "tarmac.local"}; !slices.Equal(got, want) {
		t.Errorf("platformHosts = %v, want %v", got, want)
	}
	if got := platformHosts("http://127.0.0.1:8080"); slices.Contains(got, "127.0.0.1") {
		t.Error("IP addresses aren't hostnames to reserve")
	}
}

// TestChallenge checks the TXT record proof: the exact token, at _tarmac-challenge.<host>.
func TestChallenge(t *testing.T) {
	old := challengeLookups
	defer func() { challengeLookups = old }()
	challengeLookups = []txtLookup{func(_ context.Context, name string) ([]string, error) {
		if name != "_tarmac-challenge.www.example.com" {
			return nil, errors.New("no such host")
		}
		return []string{"v=spf1 -all", ` "tarmac-abc" `}, nil
	}}
	ctx := context.Background()
	if !hasChallenge(ctx, "www.example.com", "tarmac-abc") {
		t.Error("the record with the token should verify")
	}
	if hasChallenge(ctx, "www.example.com", "tarmac-other") || hasChallenge(ctx, "example.com", "tarmac-abc") {
		t.Error("another claim's token, or another name's record, must not verify")
	}
	if txtHasToken([]string{""}, "") {
		t.Error("an empty token never verifies")
	}
}

// TestDomainView checks that a pending domain says which TXT record to add, and a
// verified one doesn't.
func TestDomainView(t *testing.T) {
	d := domainView("www.example.com", "tarmac-abc", false)
	if d.Verified || d.TXTName != "_tarmac-challenge.www.example.com" || d.TXTValue != "tarmac-abc" {
		t.Errorf("pending: %+v", d)
	}
	if v := domainView("www.example.com", "tarmac-abc", true); v.TXTName != "" || v.TXTValue != "" || !v.Verified {
		t.Errorf("verified: %+v", v)
	}
	if !strings.HasPrefix(newVerificationToken(), "tarmac-") || newVerificationToken() == newVerificationToken() {
		t.Error("tokens should be random")
	}
}
