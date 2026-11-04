package main

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"neocloud/api/engines"
)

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

// multipartFile makes a FileHeader the way ParseMultipartForm does.
func multipartFile(t *testing.T, field, name string, content []byte) *multipart.FileHeader {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	w, _ := mw.CreateFormFile(field, name)
	w.Write(content)
	mw.Close()
	form, err := multipart.NewReader(&body, mw.Boundary()).ReadForm(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	return form.File[field][0]
}

func TestUnpackZipStripsTheWrappingFolder(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range []string{"repo-main/package.json", "repo-main/src/index.js", "__MACOSX/._package.json"} {
		w, _ := zw.Create(name)
		io.WriteString(w, "x")
	}
	zw.Close()
	dst := t.TempDir()
	root, err := unpackUpload(multipartFile(t, "archive", "repo-main.zip", buf.Bytes()), dst)
	if err != nil {
		t.Fatal(err)
	}
	if root != filepath.Join(dst, "repo-main") {
		t.Fatalf("root = %s", root)
	}
	archive, err := tarDir(root, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := extractArchive(archive, out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "src", "index.js")); err != nil {
		t.Errorf("repacked archive is missing src/index.js: %v", err)
	}
}

func TestUnpackZipRefusesEscapes(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("../evil.txt")
	io.WriteString(w, "x")
	zw.Close()
	if _, err := unpackUpload(multipartFile(t, "archive", "a.zip", buf.Bytes()), t.TempDir()); err == nil {
		t.Fatal("a zip entry outside the folder was accepted")
	}
}

func TestWriteUploadedFiles(t *testing.T) {
	f := multipartFile(t, "files", "index.js", []byte("hi"))
	dst := t.TempDir()
	if err := writeUploadedFiles(dst, `["src/index.js"]`, []*multipart.FileHeader{f}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "src", "index.js")); string(b) != "hi" {
		t.Errorf("got %q", b)
	}
	for _, manifest := range []string{`["../x"]`, `["a", "b"]`, `not json`} {
		if err := writeUploadedFiles(t.TempDir(), manifest, []*multipart.FileHeader{f}); err == nil {
			t.Errorf("manifest %s was accepted", manifest)
		}
	}
}

func TestTarDirRefusesEmptyFolders(t *testing.T) {
	if _, err := tarDir(t.TempDir(), t.TempDir()); err == nil {
		t.Fatal("an empty folder was packed")
	}
}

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

func TestLinkChoices(t *testing.T) {
	web := Service{Name: "web", Type: typeApp, Links: []Link{{Target: "db"}}}
	all := []Service{web, {Name: "db", Engine: "postgres"}, {Name: "cache", Engine: "valkey"}, {Name: "worker", Type: typeWorker}}
	if got := linkChoices(web, all); !slices.Equal(got, []string{"cache"}) {
		t.Errorf("app: %v", got)
	}
	db := Service{Name: "db", Engine: "postgres", LinkedBy: []string{"web"}}
	if got := linkChoices(db, all); !slices.Equal(got, []string{"worker"}) {
		t.Errorf("database: %v", got)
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
		Live: live, Latest: live, Links: []Link{{Target: "db", Engine: "postgres", Prefix: "MAIN"}}, Domains: []string{"shop.localhost"},
		Volumes: []Volume{{Path: "/data", CreatedAt: now}}, Replicas: 2, HealthcheckPath: "/up"}
	db := Service{Name: "db", Type: "database", Engine: "postgres", Status: svcReady, Project: "shop", Environment: "production",
		LinkedBy: []string{"web"}, ReadReplicas: 1, BackupSchedule: "0 3 * * *", BackupRetention: 7, ConnURL: "postgres://u:secret@127.0.0.1:5432/db",
		Settings: map[string]string{"max_connections": "100"}, SettingDefs: []engines.Setting{{Key: "max_connections", Default: "100"}, {Key: "mode", Choices: []string{"a", "b"}}}}
	vars := []kv{{"API_KEY", "it's \"quoted\""}, {"EMPTY", ""}}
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
				"LinkChoices": []string{"cache"}, "Deployments": []Deployment{*live}, "GitHub": true,
				"Alerts": []AlertRule{{ID: "a1", Metric: "cpu", Threshold: 80, WindowMinutes: 5, State: "ok"}}}},
			"cron": {servicePage, map[string]any{"Svc": Service{Name: "nightly", Type: typeCron, Schedule: "0 3 * * *", Project: "shop", Environment: "production"}}},
			"database": {servicePage, map[string]any{"Svc": db, "CanBackup": true, "MaskedURL": "postgres://u:••••••@127.0.0.1:5432/db",
				"Backups": []Backup{{ID: "b1", Status: "completed", StartedAt: now}}, "Environments": p.Environments,
				"Injects": []string{"DATABASE_URL"}, "LinkChoices": []string{"worker"}}},
		}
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
			if !edit && (strings.Contains(html, "/variables\"") || strings.Contains(html, "/settings\"")) {
				t.Errorf("%s: a viewer sees forms that change things", name)
			}
		}
	}
}

func TestViewersDontSeeValues(t *testing.T) {
	if got := visibleVars(map[string]string{"A": "secret"}, false); got[0].Value != "" {
		t.Errorf("got %q", got[0].Value)
	}
}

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
