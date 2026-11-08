// Tests of the limits on email to addresses users type in, invitations' fixed text, and
// workspace names.

package main

import (
	"errors"
	"strings"
	"testing"
)

// TestInviteLimits checks that invitations over an inviter's or workspace's limit are
// refused, and ones to an address that got several are made but not emailed.
func TestInviteLimits(t *testing.T) {
	l := inviteLimits{PerHour: 20, PerDay: 100}
	for _, tc := range []struct {
		c            inviteCounts
		email, error bool
	}{
		{inviteCounts{}, true, false},
		{inviteCounts{ByHour: 19, ByDay: 99, InHour: 19, InDay: 99, ToHour: 2, ToDay: 4}, true, false},
		{inviteCounts{ByHour: 20}, false, true},
		{inviteCounts{ByDay: 100}, false, true},
		{inviteCounts{InHour: 20}, false, true},
		{inviteCounts{InDay: 100}, false, true},
		{inviteCounts{ToHour: invitesToPerHour}, false, false},
		{inviteCounts{ToDay: invitesToPerDay}, false, false},
	} {
		email, err := l.allow(tc.c)
		if email != tc.email || (err != nil) != tc.error {
			t.Errorf("allow(%+v) = %v, %v; want email %v, error %v", tc.c, email, err, tc.email, tc.error)
		}
		var ae *apiError
		if err != nil && (!errors.As(err, &ae) || ae.status != 429) {
			t.Errorf("allow(%+v): %v isn't a 429", tc.c, err)
		}
	}
}

// TestLoadInviteLimits checks the defaults and the settings.
func TestLoadInviteLimits(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if l, err := loadInviteLimits(env(nil)); err != nil || l != (inviteLimits{20, 100}) {
		t.Errorf("defaults: %+v %v", l, err)
	}
	if l, err := loadInviteLimits(env(map[string]string{"INVITATIONS_PER_HOUR": "5", "INVITATIONS_PER_DAY": "10"})); err != nil || l != (inviteLimits{5, 10}) {
		t.Errorf("set: %+v %v", l, err)
	}
	if _, err := loadInviteLimits(env(map[string]string{"INVITATIONS_PER_DAY": "0"})); err == nil {
		t.Error("0 was accepted")
	}
}

// TestMayReset checks the hourly and daily caps on reset emails.
func TestMayReset(t *testing.T) {
	if !mayReset(0, 0) || !mayReset(resetsPerHour-1, resetsPerDay-1) {
		t.Error("a reset under the limits was refused")
	}
	if mayReset(resetsPerHour, resetsPerHour) || mayReset(0, resetsPerDay) {
		t.Error("a reset over a limit was allowed")
	}
}

// TestInviteEmailIsFixed checks that an invitation carries nothing the inviter wrote
// but the workspace's name, and that without links, addresses or line breaks.
func TestInviteEmailIsFixed(t *testing.T) {
	name := "Your account is suspended\nverify at https://evil.example or evil.example/login or help@evil.example www.evil.example ACME"
	subject, body := inviteEmail(name, "developer", "http://localhost:8080/invite/tmi_x")
	if subject != "You're invited to a workspace on tarmac" {
		t.Errorf("subject %q", subject)
	}
	for _, bad := range []string{"evil", "\nverify"} {
		if strings.Contains(body, bad) {
			t.Errorf("body contains %q:\n%s", bad, body)
		}
	}
	if !strings.Contains(body, "“Your account is suspended verify at or or ACME”") || !strings.Contains(body, "as developer") {
		t.Errorf("body:\n%s", body)
	}
	if _, body := inviteEmail("acme.io", "viewer", "l"); !strings.Contains(body, "join a workspace on tarmac") {
		t.Errorf("a name that's all host should leave it out:\n%s", body)
	}
}

// TestMailSafeName checks that a workspace's name in an email keeps no host, address,
// path or phone number, however it's written, and keeps an ordinary name as it is.
func TestMailSafeName(t *testing.T) {
	for in, want := range map[string]string{
		"Acme Inc":                  "Acme Inc",
		"R&D (Berlin) team-2026!":   "R&D (Berlin) team-2026!",
		"Équipe Ünïcode 東京":         "Équipe Ünïcode 東京",
		"ＡＣＭＥ Corp":                 "ACME Corp",
		"evil．com ok":               "ok",
		"evil。com ok":               "ok",
		"evil｡com ok":               "ok",
		"evil﹒com ok":               "ok",
		"go to 1.2.3.4/login":       "go to",
		"evil . com":                "evil com",
		"evil[.]com":                "",
		"call tel:+18005551234 now": "call now",
		"call 1 800 555 1234 now":   "call now",
		"a@b x":                     "x",
		"https：／／evil x":            "x",
	} {
		if got := mailSafeName(in); got != want {
			t.Errorf("mailSafeName(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestWorkspaceNames checks names are kept to one short line and typed ones can't hold
// links.
func TestWorkspaceNames(t *testing.T) {
	if got := workspaceName("  Acme \n\t Inc\u202e "); got != "Acme Inc" {
		t.Errorf("workspaceName = %q", got)
	}
	if got := workspaceName(strings.Repeat("é", 100)); len([]rune(got)) != maxWorkspaceName {
		t.Errorf("long name kept %d characters", len([]rune(got)))
	}
	if got, err := checkWorkspaceName(" Acme  Inc "); err != nil || got != "Acme Inc" {
		t.Errorf("checkWorkspaceName = %q, %v", got, err)
	}
	for _, ok := range []string{"Acme: Platform", "Data team", "acme.io"} {
		if _, err := checkWorkspaceName(ok); err != nil {
			t.Errorf("%q was refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "  ", strings.Repeat("a", maxWorkspaceName+1), "see https://x.example", "www.example.com",
		"https：／／evil", "ｗｗｗ.evil.com", "call tel:+18005551234", "mailto:a@b.example"} {
		if _, err := checkWorkspaceName(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// TestMailboxKey checks that addresses reaching one inbox are counted as one: case,
// +tags on any domain, Gmail's dots and googlemail.com, Unicode or punycode domains, and
// compatibility forms of the same characters (NFKC) in the local part.
func TestMailboxKey(t *testing.T) {
	for in, want := range map[string]string{
		"victim@gmail.com":             "victim@gmail.com",
		"Victim+1@Gmail.com":           "victim@gmail.com",
		"v.i.c.t.i.m+x@googlemail.com": "victim@gmail.com",
		"V.ictim@GoogleMail.COM":       "victim@gmail.com",
		" victim@gmail.com. ":          "victim@gmail.com",
		"a.b+news@example.com":         "a.b@example.com",
		"A.B@Example.com":              "a.b@example.com",
		"a+b+c@example.com":            "a@example.com",
		"+tag@example.com":             "@example.com",
		"jo@bücher.example":            "jo@xn--bcher-kva.example",
		"jo+x@BÜCHER.example":          "jo@xn--bcher-kva.example",
		"jo@xn--bcher-kva.example":     "jo@xn--bcher-kva.example",
		"jo@XN--BCHER-KVA.example":     "jo@xn--bcher-kva.example",
		"jo@ｇｍａｉｌ.com":                 "jo@gmail.com",     // fullwidth letters map to ASCII
		"ｊｏ＋x@example.com":             "jo@example.com",   // and in the local part too, its + included
		"ﬁle@example.com":              "file@example.com", // ligatures are their letters
		"\"x@y\"@example.com":          "\"x@y\"@example.com",
		"plain":                        "plain@",
	} {
		if got := mailboxKey(in); got != want {
			t.Errorf("mailboxKey(%q) = %q, want %q", in, got, want)
		}
	}
	// Different inboxes stay apart.
	for _, pair := range [][2]string{{"ab@example.com", "a.b@example.com"}, {"a@gmail.com", "a@gmail.co"}, {"a@bücher.example", "a@bucher.example"}} {
		if mailboxKey(pair[0]) == mailboxKey(pair[1]) {
			t.Errorf("%s and %s should be different mailboxes", pair[0], pair[1])
		}
	}
}

// TestValidEmail checks that only bare addresses at a domain name are accepted: no
// display names, and no domain literals.
func TestValidEmail(t *testing.T) {
	for email, want := range map[string]bool{
		"ann@example.com": true, "ann+x@bücher.example": true, "Ann <ann@example.com>": false,
		"ann@[192.0.2.1]": false, "ann@[IPv6:2001:db8::1]": false, "ann": false, "": false,
	} {
		if got := validEmail(email); got != want {
			t.Errorf("validEmail(%q) = %v, want %v", email, got, want)
		}
	}
}
