package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// asRole is a request context signed in with role r.
func asRole(r role) context.Context {
	return context.WithValue(context.Background(), principalKey, principal{Role: r, Workspace: Workspace{Slug: "ws"}})
}

func TestInviteRole(t *testing.T) {
	for r, want := range map[role]role{roleViewer: roleAdmin, roleDeveloper: roleAdmin, roleAdmin: roleOwner, roleOwner: roleOwner} {
		if got := inviteRole(r); got != want {
			t.Errorf("inviteRole(%v) = %v, want %v", r, got, want)
		}
	}
	if need(asRole(roleAdmin), inviteRole(roleAdmin)) == nil {
		t.Error("an admin may invite an admin")
	}
	if need(asRole(roleAdmin), inviteRole(roleDeveloper)) != nil {
		t.Error("an admin may not invite a developer")
	}
}

func TestCommandName(t *testing.T) {
	for in, want := range map[string]string{
		"":       "",
		"ls -la": "ls",
		"  psql postgres://app:S3cret@db/app -c x":         "psql",
		"/usr/bin/curl -H 'Authorization: Bearer x'":       "curl",
		"STRIPE_KEY=sk_live_123 node app.js":               "node",
		"A=1 B=2 ./bin/rails db:migrate":                   "rails",
		"export STRIPE_KEY=sk_live_123":                    "export",
		"TOKEN=abc":                                        "",
		"sk_live_123:secret do":                            "",
		"'psql' x":                                         "",
		"echo$(cat /etc/passwd)":                           "",
		"python3.12 manage.py migrate":                     "python3.12",
		"https://hooks.example/services/T0/B0/SECRETTOKEN": "",
		"./secrets/sk_live_123":                            "",
		`X=a\ hunter2 psql`:                                "",
		"ghp_abcdefghijklmnopqrstuvwxyz0123456789":         "",
		"psql123456789":                                    "",
		"mycustombinary --flag":                            "",
	} {
		if got := commandName(in); got != want {
			t.Errorf("commandName(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestCleanCommandNote checks that listing the audit log shows no more of an older
// entry's command than commandName keeps now.
func TestCleanCommandNote(t *testing.T) {
	for in, want := range map[any]any{
		"psql":                   "psql",
		"/usr/bin/psql":          "psql",
		"SECRETTOKEN":            nil,
		"sk_live_123":            nil,
		"":                       nil,
		42:                       nil,
		"STRIPE=x node app.js":   "node",
		"hunter2":                nil,
		"./bin/rails db:migrate": "rails",
	} {
		d := map[string]any{"command": in, "service": "web"}
		cleanCommandNote(d)
		if got, ok := d["command"]; got != want || (want == nil && ok) {
			t.Errorf("cleanCommandNote(%v) left %v", in, d)
		}
		if d["service"] != "web" {
			t.Errorf("cleanCommandNote dropped other details: %v", d)
		}
	}
	cleanCommandNote(nil) // entries without details
}

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{
		"":                      "/",
		"/":                     "/",
		"/p/shop/production":    "/p/shop/production",
		"/p/shop?tab=logs#x":    "/p/shop?tab=logs#x",
		"/%2F/evil.example":     "/%2F/evil.example", // stays a path in browsers
		"//evil.example":        "/",
		"/\t/evil.example":      "/",
		"/\n/evil.example":      "/",
		"/\r/evil.example":      "/",
		"/\x00/evil.example":    "/",
		"/\x7f/evil.example":    "/",
		"/\\evil.example":       "/",
		"\\\\evil.example":      "/",
		"/ /evil.example":       "/",
		"https://evil.example/": "/",
		"javascript:alert(1)":   "/",
		"evil.example":          "/",
		"/é/evil.example":       "/",
		"/%zz":                  "/",
		"\t//evil.example":      "/",
		"/foo /evil.example":    "/",
	} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMaskAlertHooks(t *testing.T) {
	hook := "https://hooks.slack.com/services/T0/B0/secret"
	for r, want := range map[role]string{roleViewer: "https://hooks.slack.com/…", roleDeveloper: "https://hooks.slack.com/…", roleAdmin: hook} {
		rules := []AlertRule{{WebhookURL: hook}, {}}
		maskAlertHooks(asRole(r), rules)
		if rules[0].WebhookURL != want || rules[1].WebhookURL != "" {
			t.Errorf("as %v: %q, %q; want %q, \"\"", r, rules[0].WebhookURL, rules[1].WebhookURL, want)
		}
	}
	rules := []AlertRule{{WebhookURL: "https://example.com?token=secret"}}
	maskAlertHooks(asRole(roleViewer), rules)
	if rules[0].WebhookURL != "https://example.com" {
		t.Errorf("query kept: %q", rules[0].WebhookURL)
	}
}

func TestLogFile(t *testing.T) {
	for _, c := range []struct{ kind, id, want string }{
		{logDeploy, "0123456789", "d/logs/0123456789.log"},
		{logOp, "0123456789", "d/logs/0123456789.log"},
		{logRun, "0123456789", "d/logs/run-0123456789.log"},
		{logDeploy, "0123456789abcdef01234567", "d/logs/deploy/0123456789abcdef01234567.log"},
		{logOp, "0123456789abcdef01234567", "d/logs/op/0123456789abcdef01234567.log"},
		{logRun, "0123456789abcdef01234567", "d/logs/run/0123456789abcdef01234567.log"},
	} {
		if got := logFile("d", c.kind, c.id); got != filepath.FromSlash(c.want) {
			t.Errorf("logFile(%s, %s) = %s, want %s", c.kind, c.id, got, c.want)
		}
	}
	if id := newLogID(); len(id) != 24 || len(id) == legacyIDLen || id == newLogID() {
		t.Errorf("newLogID() = %q", id)
	}
}

func TestExpiredLog(t *testing.T) {
	now := time.Now()
	retention := 90 * 24 * time.Hour
	at := func(ago time.Duration) logEntry { return logEntry{modified: now.Add(-ago)} }
	for _, c := range []struct {
		name string
		e    logEntry
		rec  logRecord
		ret  time.Duration
		want bool
	}{
		{"orphan", at(time.Hour), logRecord{}, retention, true},
		{"orphan being made", at(time.Minute), logRecord{}, retention, false},
		{"recent", at(time.Hour), logRecord{exists: true}, retention, false},
		{"old", at(retention + time.Hour), logRecord{exists: true}, retention, true},
		{"old but live", at(retention + time.Hour), logRecord{exists: true, keep: true}, retention, false},
		{"old, retention off", at(retention + time.Hour), logRecord{exists: true}, 0, false},
		{"orphan, retention off", at(time.Hour), logRecord{}, 0, true},
	} {
		if got := expiredLog(c.e, c.rec, now, c.ret); got != c.want {
			t.Errorf("%s: expiredLog = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestParseLogRetention(t *testing.T) {
	for in, ok := range map[string]bool{"2160h": true, "24h": true, "0": true, "0s": true, "1h": false, "-24h": false, "90d": false} {
		if _, err := parseLogRetention(in); (err == nil) != ok {
			t.Errorf("parseLogRetention(%q): %v", in, err)
		}
	}
}

func TestListLogs(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"0123456789.log", "run-abcdef0123.log", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.Mkdir(filepath.Join(dir, logDeploy), 0o755)
	got := map[string]bool{}
	for _, e := range listLogs(dir, "") {
		got[e.id] = true
	}
	if len(got) != 2 || !got["0123456789"] || !got["run-abcdef0123"] {
		t.Errorf("listLogs(dir, \"\") ids = %v", got)
	}
	runs := listLogs(dir, "run-")
	if len(runs) != 1 || runs[0].id != "abcdef0123" {
		t.Errorf("listLogs(dir, \"run-\") = %v", runs)
	}
	if listLogs(filepath.Join(dir, "missing"), "") != nil {
		t.Error("a missing directory has logs")
	}
}
