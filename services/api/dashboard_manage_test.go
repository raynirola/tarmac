// Tests for the dashboard forms (dashboard_manage*.go) and for the pages rendering for
// editors and viewers alike.

package main

import (
	"bytes"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tarmac/api/engines"
)

// TestParseDotenv checks the dashboard's .env parser: comments, export prefixes,
// quotes, empty values, and line numbers in errors.
func TestParseDotenv(t *testing.T) {
	got, err := parseDotenv("# comment\n\nexport A=1\nB = \"two words\"\nC='x=y'\nD=\n")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"A": "1", "B": "two words", "C": "x=y", "D": ""}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if _, err := parseDotenv("A=1\nnot a pair"); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("want a line 2 error, got %v", err)
	}
}

// A folder with no files in it is refused, not deployed empty.
func TestTarDirRefusesEmptyFolders(t *testing.T) {
	if _, err := tarDir(t.TempDir(), t.TempDir()); err == nil {
		t.Fatal("an empty folder was packed")
	}
}

// TestCloneRepoNeedsHTTPS checks that cloning refuses anything but https URLs, and refs
// that look like git options.
func TestCloneRepoNeedsHTTPS(t *testing.T) {
	for _, u := range []string{"file:///etc", "/etc", "ssh://git@github.com/a/b", "git@github.com:a/b"} {
		if _, err := cloneRepo(t.Context(), u, "", t.TempDir()); err == nil {
			t.Errorf("%s was accepted", u)
		}
	}
	if _, err := cloneRepo(t.Context(), "https://github.com/a/b", "--upload-pack=x", t.TempDir()); err == nil {
		t.Error("a ref that looks like a flag was accepted")
	}
}

// The pages render for an editor and a viewer: html/template only reports escaping
// problems when a template first runs.
func TestManagePagesRender(t *testing.T) {
	now := time.Now()
	env := Environment{Name: "production", IsDefault: true}
	staging := Environment{Name: "staging", ExpiresAt: &now}
	p := Project{Name: "shop", Environments: []Environment{env, staging}}
	live := &Deployment{ID: "d1", Status: statusLive, HasSource: true, CreatedAt: now}
	app := Service{Name: "web", Type: typeApp, Status: statusLive, Project: "shop", Environment: "production", URL: "http://shop.localhost",
		Live: live, Latest: live, Domains: []string{"shop.localhost"}, Pending: []CustomDomain{domainView("www.example.com", "tarmac-abc", false)},
		Volumes: []Volume{{Path: "/data", CreatedAt: now}}, Replicas: 2, HealthcheckPath: "/up"}
	db := Service{Name: "db", Type: "database", Engine: "postgres", Status: svcReady, Project: "shop", Environment: "production",
		UsedBy: []string{"web"}, ReadReplicas: 1, BackupSchedule: "0 3 * * *", BackupRetention: 7, ConnURL: "postgres://u:secret@127.0.0.1:5432/db",
		Settings: map[string]string{"max_connections": "100"}, SettingDefs: []engines.Setting{{Key: "max_connections", Default: "100"}, {Key: "mode", Choices: []string{"a", "b"}}}}
	vars := []kv{{Key: "API_KEY", Value: "it's \"quoted\"", Shown: true}, {Key: "EMPTY", Shown: true}, {Key: "TOKEN", Secret: true}}
	for _, edit := range []bool{true, false} {
		pages := map[string]struct {
			tmpl interface {
				ExecuteTemplate(io.Writer, string, any) error
			}
			data map[string]any
		}{
			"home": {homePage, map[string]any{"Rows": []any{}, "Healthy": true}},
			"env": {envPage, map[string]any{"Project": p, "Env": env, "Services": []Service{app, db}, "Shared": vars, "EnvVars": vars,
				"Engines": engineChoices(), "Apps": []string{"web"}}},
			"env (preview)": {envPage, map[string]any{"Project": p, "Env": staging}},
			"app": {servicePage, map[string]any{"Svc": app, "OwnVars": vars, "Env": []EnvVar{{Key: "A", Value: "1", Raw: "${{db.X}}", Source: "service"}},
				"Deployments": []Deployment{*live}, "GitHub": true,
				"Alerts": []AlertRule{{ID: "a1", Metric: "cpu", Threshold: 80, WindowMinutes: 5, State: "ok"}}}},
			"cron": {servicePage, map[string]any{"Svc": Service{Name: "nightly", Type: typeCron, Schedule: "0 3 * * *", Project: "shop", Environment: "production"}}},
			"database": {servicePage, map[string]any{"Svc": db, "CanBackup": true, "MaskedURL": "postgres://u:••••••@127.0.0.1:5432/db",
				"Backups": []Backup{{ID: "b1", Status: "completed", StartedAt: now}}, "Environments": p.Environments,
				"Injects": []string{"DATABASE_URL"}, "Uses": []engineUse{{Service: app, Keys: []string{"DATABASE_URL"}, From: []string{"environment"}}},
				"Vars": engineVars("db", []string{"DATABASE_URL", "DB_HOST", "PGHOST", "DATABASE_READ_URL"}, map[string]string{"DB_HOST": "db"}, map[string]string{"DATABASE_URL": "${{db.DATABASE_URL}}"}), "ShowValues": true}},
		}
		live.Project, live.Environment, live.Service = "shop", "production", "web"
		live.Git = &GitCommit{Repo: "acme/shop", SHA: "8c78e9f0aa", Branch: "main", Message: "remove route", Author: "ray"}
		pages["env"].data["Recent"] = []Deployment{*live}
		envOverview([]Service{app, db}, []Volume{{Name: "data", Service: "db", UsedBytes: 1 << 20}}, pages["env"].data)
		pages["env (preview)"].data["Services"] = []Service{}
		envOverview(nil, nil, pages["env (preview)"].data)
		pages["home"].data["Rows"] = []homeProject{{Project: p, Env: "production", App: "web", Repo: "acme/shop", Branch: "main", State: "ok", Last: live}}
		pages["home"].data["Recent"] = []Deployment{*live}
		pages["home"].data["Icons"] = map[string]template.HTML{}
		pages["deployment"] = struct {
			tmpl interface {
				ExecuteTemplate(io.Writer, string, any) error
			}
			data map[string]any
		}{deploymentPage, map[string]any{"D": *live, "HasBuild": true, "BuildLog": "==> building\nok\n", "DeployLog": "==> deploying\n", "PromoteTo": []string{"staging"}, "CanApprove": true, "Log": ""}}
		for name, pg := range pages {
			pg.data["CanEdit"], pg.data["CanAdmin"], pg.data["FormErr"], pg.data["Flash"] = edit, edit, "bad <input>", "saved"
			var out bytes.Buffer
			if err := pg.tmpl.ExecuteTemplate(&out, "layout", pg.data); err != nil {
				t.Errorf("%s (edit %v): %v", name, edit, err)
				continue
			}
			html := out.String()
			if strings.Contains(html, "bad <input>") {
				t.Errorf("%s: the error message isn't escaped", name)
			}
			if !edit && (strings.Contains(html, "/variables\"") || strings.Contains(html, "/settings\"") || strings.Contains(html, "/verify\"")) {
				t.Errorf("%s: a viewer sees forms that change things", name)
			}
		}
	}
}

// TestViewersDontSeeValues checks that variable values are blanked for viewers.
func TestViewersDontSeeValues(t *testing.T) {
	if got := visibleVars(map[string]string{"A": "secret"}, nil, false); got[0].Value != "" || got[0].Shown {
		t.Errorf("a viewer got %q", got[0].Value)
	}
	if got := visibleVars(map[string]string{"A": "a", "B": "b"}, map[string]bool{"B": true}, true); got[0].Value != "a" || got[1].Value != "" || !got[1].Secret {
		t.Errorf("a developer should see A's value and not secret B's: %+v", got)
	}
}

// TestViaAPI checks that a dashboard form action reaches the JSON API handler with the
// path values and form fields it expects.
func TestViaAPI(t *testing.T) {
	s := &server{}
	r := httptest.NewRequest("POST", "/p/shop/production/web/links", strings.NewReader("prefix=X"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("project", "shop")
	r.SetPathValue("service", "web")
	r.ParseForm()
	var got struct{ Service, Project, Target string }
	echo := func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Target string }
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]string{"service": r.PathValue("service"), "project": r.PathValue("project"), "target": req.Target})
	}
	if err := s.viaAPI(r, echo, map[string]string{"target": "db"}, &got, "service", "worker"); err != nil {
		t.Fatal(err)
	}
	if got.Service != "worker" || got.Project != "shop" || got.Target != "db" {
		t.Errorf("got %+v", got)
	}
	fail := func(w http.ResponseWriter, r *http.Request) { writeErr(w, conflictf("db is still provisioning")) }
	var ae *apiError
	if err := s.viaAPI(r, fail, nil, nil); !errors.As(err, &ae) || ae.status != http.StatusConflict || ae.msg != "db is still provisioning" {
		t.Errorf("got %v", err)
	}
}

// TestFormVariables checks reading key/value pairs from a form: blank keys skipped, a
// repeated key's last value wins.
func TestFormVariables(t *testing.T) {
	r := httptest.NewRequest("POST", "/", strings.NewReader("key=A&value=1&secret=1&key=&value=ignored&secret=&key=B&value=two+words&secret=1&key=A&value=3&secret="))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	got, secret, err := formVariables(r)
	if err != nil || len(got) != 2 || got["A"] != "3" || got["B"] != "two words" {
		t.Fatalf("formVariables = %v, %v", got, err)
	}
	if len(secret) != 1 || secret[0] != "B" { // A's last row isn't secret
		t.Errorf("secret = %v, want [B]", secret)
	}
}
