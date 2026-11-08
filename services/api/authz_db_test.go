// Tests of who may do what against a real Postgres, skipped without one: invitations,
// protected environments, clusters, and the log files that go with deleted records.
// Run them with a database the tests may create schemas in:
//
//	TARMAC_TEST_DATABASE_URL=postgres://tarmac@localhost:5432/tarmactest go test -run DB .

package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// testServer is a server on a fresh, migrated schema of TARMAC_TEST_DATABASE_URL,
// dropped when the test ends. Mail is off and nothing reaches Docker or NATS.
func testServer(t *testing.T) *server {
	t.Helper()
	url := os.Getenv("TARMAC_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TARMAC_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := "t_" + strings.ToLower(newID())
	if _, err := admin.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec(context.Background(), `DROP SCHEMA `+schema+` CASCADE`) })
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	master := make([]byte, 32)
	rand.Read(master)
	keys := &keyring{db: db, current: "k1", masters: map[string][]byte{"k1": master}, deks: map[string][]byte{}}
	prev := vault
	vault = keys // services' credentials are opened with it as they're read
	t.Cleanup(func() { vault = prev })
	return &server{db: db, dataDir: t.TempDir(), appsDomain: "apps.test", dashboardURL: "http://dash.test",
		keys: keys, mail: mailer{addr: "off"},
		invites: inviteLimits{PerHour: 20, PerDay: 100}, otherMails: newWindowLimiter(otherMailsPerIP, time.Hour), verifyMails: newWindowLimiter(verifyMailsPerIP, time.Hour),
		live: newLiveRegistry(), hub: &streamHub{topics: map[string]map[*streamClient]bool{}}}
}

// testUser makes a confirmed account for email.
func testUser(t *testing.T, s *server, email string) User {
	t.Helper()
	u, err := s.createUser(context.Background(), newAccount{Email: email, Name: email, Verified: true})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// testMember adds u to w as r.
func testMember(t *testing.T, s *server, w Workspace, u User, r string) {
	t.Helper()
	if _, err := s.db.Exec(context.Background(), `INSERT INTO memberships (workspace_id, user_id, role) VALUES ($1, $2, $3)`, w.ID, u.ID, r); err != nil {
		t.Fatal(err)
	}
}

// signedIn is a request context of u in w as r.
func signedIn(u User, w Workspace, r role) context.Context {
	return context.WithValue(context.Background(), principalKey, principal{User: u, Workspace: w, Role: r, Via: "api"})
}

// roleIn is u's role in w, or "" if they're not a member.
func roleIn(t *testing.T, s *server, w Workspace, u User) string {
	t.Helper()
	var r string
	s.db.QueryRow(context.Background(), `SELECT role FROM memberships WHERE workspace_id = $1 AND user_id = $2`, w.ID, u.ID).Scan(&r)
	return r
}

// statusOf is the HTTP status err answers with.
func statusOf(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.status
	}
	if err == nil {
		return http.StatusOK
	}
	return http.StatusInternalServerError
}

// call runs handler h for a request in ctx with body and path values, and returns the
// response.
func call(ctx context.Context, h http.HandlerFunc, method, target, body string, path map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body)).WithContext(ctx)
	for k, v := range path {
		r.SetPathValue(k, v)
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

// TestInvitationsDB checks who may invite whom, that an invitation never changes an
// existing member's role, and that invitations stop working, and are expired, once
// their sender may no longer send them, on every path that reads them.
func TestInvitationsDB(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	owner, admin := testUser(t, s, "owner@x.test"), testUser(t, s, "admin@x.test")
	w, err := s.createWorkspace(ctx, owner, "Acme")
	if err != nil {
		t.Fatal(err)
	}
	testMember(t, s, w, admin, "admin")
	asOwner, asAdmin := signedIn(owner, w, roleOwner), signedIn(admin, w, roleAdmin)

	if w := call(asAdmin, s.handleInvite, "POST", "/", `{"email": "new@x.test", "role": "admin"}`, nil); w.Code != http.StatusForbidden {
		t.Errorf("an admin inviting an admin: %d %s", w.Code, w.Body)
	}
	if w := call(asAdmin, s.handleInvite, "POST", "/", `{"email": "new@x.test", "role": "developer"}`, nil); w.Code != http.StatusCreated {
		t.Errorf("an admin inviting a developer: %d %s", w.Code, w.Body)
	}
	if _, err := s.invite(asOwner, "", "ADMIN@x.test", "viewer"); statusOf(err) != http.StatusConflict {
		t.Errorf("inviting a member: %v, want a 409", err)
	}

	// Whoever becomes a member before accepting keeps their role.
	inv, err := s.invite(asOwner, "", "later@x.test", "viewer")
	if err != nil {
		t.Fatal(err)
	}
	later := testUser(t, s, "later@x.test")
	testMember(t, s, w, later, "owner")
	if got, err := s.acceptInvitation(ctx, later, inv.Token); err != nil || got.Role != "owner" || roleIn(t, s, w, later) != "owner" {
		t.Errorf("accepting as an owner: %+v, %v; role now %q", got, err, roleIn(t, s, w, later))
	}

	// The admin's invitation stops working once they're demoted, and is expired.
	inv, err = s.invite(asAdmin, "", "dev@x.test", "developer")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.setRole(asOwner, admin.ID, "developer"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pendingInvitation(ctx, inv.Token); statusOf(err) != http.StatusNotFound {
		t.Errorf("signing up with a demoted admin's invitation: %v, want a 404", err)
	}
	dev := testUser(t, s, "dev@x.test")
	if _, err := s.acceptInvitation(ctx, dev, inv.Token); statusOf(err) != http.StatusNotFound || roleIn(t, s, w, dev) != "" {
		t.Errorf("accepting a demoted admin's invitation: %v, role %q", err, roleIn(t, s, w, dev))
	}
	if list, _ := s.invitations(ctx, w.ID); len(list) != 0 {
		t.Errorf("pending invitations after the demotion: %+v", list)
	}
	if pendingRows(t, s, "dev@x.test") != 0 {
		t.Error("the demoted admin's invitation is still pending")
	}
}

// pendingRows counts the unexpired, unaccepted invitations to email, working or not.
func pendingRows(t *testing.T, s *server, email string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(context.Background(), `SELECT count(*) FROM invitations WHERE email = $1 AND accepted_at IS NULL AND expires_at > now()`,
		email).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestStaleInvitationsDB checks that invitations whose sender lost the right to send
// them, however that happened, neither let anyone sign up with GitHub on an invite-only
// install nor stay pending: account recovery and the reaper expire them.
func TestStaleInvitationsDB(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	t.Setenv("TARMAC_SIGNUP", "invite")
	owner, impostor := testUser(t, s, "owner@x.test"), testUser(t, s, "victim@x.test")
	w, err := s.createWorkspace(ctx, owner, "Acme")
	if err != nil {
		t.Fatal(err)
	}
	testMember(t, s, w, impostor, "admin")
	asImpostor := signedIn(impostor, w, roleAdmin)
	for _, email := range []string{"alt1@x.test", "alt2@x.test"} {
		if _, err := s.invite(asImpostor, "", email, "developer"); err != nil {
			t.Fatal(err)
		}
	}
	live, err := s.invite(signedIn(owner, w, roleOwner), "", "friend@x.test", "viewer")
	if err != nil {
		t.Fatal(err)
	}

	// Removed some way that doesn't expire what they sent: the invitations stop working.
	if _, err := s.db.Exec(ctx, `DELETE FROM memberships WHERE user_id = $1`, impostor.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.githubSignUp(ctx, ghUser{ID: 1, Login: "alt1", Email: "alt1@x.test"}); statusOf(err) != http.StatusForbidden {
		t.Errorf("GitHub signup with a removed member's invitation: %v, want a 403", err)
	}
	if _, err := s.db.Exec(ctx, expireStaleInvitations); err != nil {
		t.Fatal(err)
	}
	if n := pendingRows(t, s, "alt2@x.test"); n != 0 {
		t.Errorf("the reaper left %d stale invitations pending", n)
	}
	if pendingRows(t, s, "friend@x.test") != 1 {
		t.Error("the reaper expired a working invitation")
	}

	// A working one still lets its invitee sign up with GitHub, into the workspace.
	friend, err := s.githubSignUp(ctx, ghUser{ID: 2, Login: "friend", Email: "friend@x.test"})
	if err != nil || roleIn(t, s, w, friend) != "viewer" {
		t.Errorf("GitHub signup with %s's invitation: %v, role %q", live.Email, err, roleIn(t, s, w, friend))
	}
}

// TestRecoveryExpiresSentInvitationsDB checks that taking an account back from whoever
// made it expires the invitations it sent to workspaces that keep other members.
func TestRecoveryExpiresSentInvitationsDB(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	owner := testUser(t, s, "owner@x.test")
	w, err := s.createWorkspace(ctx, owner, "Acme")
	if err != nil {
		t.Fatal(err)
	}
	impostor := testUser(t, s, "victim@x.test")
	testMember(t, s, w, impostor, "admin")
	if _, err := s.invite(signedIn(impostor, w, roleAdmin), "", "alt@x.test", "developer"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.invite(signedIn(owner, w, roleOwner), "", "friend@x.test", "developer"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE users SET recoverable = true WHERE id = $1`, impostor.ID); err != nil {
		t.Fatal(err)
	}
	if err := leaveWorkspaces(ctx, s.db, impostor); err != nil {
		t.Fatal(err)
	}
	if pendingRows(t, s, "alt@x.test") != 0 || pendingRows(t, s, "friend@x.test") != 1 {
		t.Errorf("after recovery: %d of the recovered account's invitations and %d of the owner's are pending, want 0 and 1",
			pendingRows(t, s, "alt@x.test"), pendingRows(t, s, "friend@x.test"))
	}
	var suspended bool
	s.db.QueryRow(ctx, `SELECT suspended_at IS NOT NULL FROM workspaces WHERE id = $1`, w.ID).Scan(&suspended)
	if suspended {
		t.Error("a workspace with other members was suspended")
	}
}

// protectedFixture is a workspace with a project shop whose production environment is
// protected and whose staging one isn't, each with an app web; production's has a
// volume, and secret and plain variables at both scopes.
type protectedFixture struct {
	s                    *server
	ws                   Workspace
	owner, admin, dev    User
	project              Project
	production           Environment
	web                  Service
	asAdmin, asDeveloper context.Context
	asOwner, asOperator  context.Context
}

// newProtectedFixture sets up protectedFixture.
func newProtectedFixture(t *testing.T) protectedFixture {
	t.Helper()
	s := testServer(t)
	f := protectedFixture{s: s, owner: testUser(t, s, "owner@x.test"), admin: testUser(t, s, "admin@x.test"), dev: testUser(t, s, "dev@x.test")}
	var err error
	if f.ws, err = s.createWorkspace(context.Background(), f.owner, "Acme"); err != nil {
		t.Fatal(err)
	}
	testMember(t, s, f.ws, f.admin, "admin")
	testMember(t, s, f.ws, f.dev, "developer")
	f.asOwner, f.asAdmin, f.asDeveloper = signedIn(f.owner, f.ws, roleOwner), signedIn(f.admin, f.ws, roleAdmin), signedIn(f.dev, f.ws, roleDeveloper)
	op := testUser(t, s, "ops@x.test")
	testMember(t, s, f.ws, op, "developer")
	if _, err := s.db.Exec(context.Background(), `UPDATE users SET operator = true WHERE id = $1`, op.ID); err != nil {
		t.Fatal(err)
	}
	f.asOperator = signedIn(op, f.ws, roleDeveloper)
	ctx := f.asOwner
	if f.project, err = s.createProject(ctx, "shop", "production"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(ctx, `UPDATE environments SET protected = true WHERE project_id = $1`, f.project.ID); err != nil {
		t.Fatal(err)
	}
	if f.project, err = s.getProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.createEnvironment(ctx, f.project, "staging"); err != nil {
		t.Fatal(err)
	}
	if f.production, err = s.getEnvironment(ctx, f.project, "production"); err != nil || !f.production.Protected {
		t.Fatalf("production: %+v, %v", f.production, err)
	}
	if f.web, err = s.createService(ctx, f.production, Service{Name: "web", Type: typeApp}); err != nil {
		t.Fatal(err)
	}
	if err := s.insertVolume(ctx, f.web.ID, "/data", "data", 0); err != nil {
		t.Fatal(err)
	}
	secret := map[string]bool{"API_KEY": true}
	for scope, id := range map[string]string{scopeEnvironment: f.production.ID, scopeService: f.web.ID} {
		if err := s.updateVariablesSecret(ctx, scope, id, map[string]string{"API_KEY": "sk_live_1", "LOG_LEVEL": "info"}, secret, nil); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// path is the path values of f's web service, in env.
func (f protectedFixture) path(env string) map[string]string {
	return map[string]string{"project": "shop", "env": env, "service": "web"}
}

// TestProtectedEnvironmentDB checks that a developer can't copy a protected
// environment's data or secrets elsewhere, and that nobody removes its data through the
// API while it's protected.
func TestProtectedEnvironmentDB(t *testing.T) {
	f := newProtectedFixture(t)
	s := f.s
	body := `{"time": "` + time.Now().Add(-time.Minute).UTC().Format(time.RFC3339) + `", "environment": "staging"}`
	if w := call(f.asDeveloper, s.handleRestorePITR, "POST", "/", body, f.path("production")); w.Code != http.StatusForbidden {
		t.Errorf("a developer restoring a protected database into staging: %d %s", w.Code, w.Body)
	}
	if err := s.needCopyFrom(f.asAdmin, f.production); err != nil {
		t.Errorf("an admin may copy a protected environment's data: %v", err)
	}

	for who, ctx := range map[string]context.Context{"developer": f.asDeveloper, "admin": f.asAdmin} {
		copyName := "copy-" + who
		if _, err := s.newEnvironment(ctx, f.project, createEnvRequest{Name: copyName, From: "production"}); err != nil {
			t.Fatalf("%s cloning production: %v", who, err)
		}
		e, err := s.getEnvironment(ctx, f.project, copyName)
		if err != nil {
			t.Fatal(err)
		}
		web, err := s.getService(ctx, e, "web")
		if err != nil {
			t.Fatal(err)
		}
		for scope, id := range map[string]string{scopeEnvironment: e.ID, scopeService: web.ID} {
			vars, err := s.variables(ctx, scope, id)
			if err != nil {
				t.Fatal(err)
			}
			if _, has := vars["API_KEY"]; has != (who == "admin") || vars["LOG_LEVEL"] != "info" {
				t.Errorf("a %s's clone of production has %s variables %v", who, scope, vars)
			}
		}
	}
	if _, err := s.newEnvironment(f.asDeveloper, f.project, createEnvRequest{Name: "with-data", From: "production", Data: true}); statusOf(err) != http.StatusForbidden {
		t.Errorf("a developer cloning production's data: %v, want a 403", err)
	}

	if w := call(f.asAdmin, s.handleRemoveVolume, "DELETE", "/?path=/data", "", f.path("production")); w.Code != http.StatusConflict {
		t.Errorf("removing a protected environment's volume: %d %s", w.Code, w.Body)
	}
	var vols int
	if err := s.db.QueryRow(f.asAdmin, `SELECT count(*) FROM volumes WHERE service_id = $1`, f.web.ID).Scan(&vols); err != nil || vols != 1 {
		t.Errorf("volumes after the refused removal: %d, %v", vols, err)
	}
	if w := call(f.asOwner, s.handleDeleteOldData, "DELETE", "/", "", f.path("production")); w.Code != http.StatusConflict {
		t.Errorf("deleting a protected environment's old data: %d %s", w.Code, w.Body)
	}
}

// TestClusterChoiceDB checks that only the platform's operators place an environment on
// a cluster, and see where environments run.
func TestClusterChoiceDB(t *testing.T) {
	f := newProtectedFixture(t)
	s := f.s
	project := map[string]string{"project": "shop"}
	if w := call(f.asOwner, s.handleCreateEnvironment, "POST", "/", `{"name": "eu", "cluster": "`+localNode+`"}`, project); w.Code != http.StatusForbidden {
		t.Errorf("an owner choosing a cluster: %d %s", w.Code, w.Body)
	}
	if _, err := s.getEnvironment(f.asOwner, f.project, "eu"); !errors.Is(err, errNotFound) {
		t.Errorf("the refused environment exists: %v", err)
	}
	if w := call(f.asOperator, s.handleCreateEnvironment, "POST", "/", `{"name": "eu", "cluster": "`+localNode+`"}`, project); w.Code != http.StatusCreated {
		t.Fatalf("an operator choosing a cluster: %d %s", w.Code, w.Body)
	}
	for who, ctx := range map[string]context.Context{"owner": f.asOwner, "operator": f.asOperator} {
		w := call(ctx, s.handleGetEnvironment, "GET", "/", "", map[string]string{"project": "shop", "env": "eu"})
		var e Environment
		json.Unmarshal(w.Body.Bytes(), &e)
		if w.Code != http.StatusOK || (e.Cluster != "") != (who == "operator") {
			t.Errorf("the %s sees the environment's cluster as %q (%d)", who, e.Cluster, w.Code)
		}
	}
}

// TestLogFilesDB checks that deleting a service deletes its logs and no one else's, and
// that the sweep deletes orphaned and old logs but keeps a live deployment's.
func TestLogFilesDB(t *testing.T) {
	f := newProtectedFixture(t)
	s := f.s
	ctx := f.asOwner
	staging, err := s.getEnvironment(ctx, f.project, "staging")
	if err != nil {
		t.Fatal(err)
	}
	api, err := s.createService(ctx, staging, Service{Name: "api", Type: typeApp})
	if err != nil {
		t.Fatal(err)
	}
	logsOf := func(svc Service) []string {
		d, err := s.createDeployment(ctx, svc, "manual", "", "")
		if err != nil {
			t.Fatal(err)
		}
		op, run := newLogID(), newLogID()
		if _, err := s.db.Exec(ctx, `INSERT INTO service_ops (id, service_id, kind, status) VALUES ($1, $2, 'restart', 'succeeded')`, op, svc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(ctx, `INSERT INTO job_runs (id, service_id, deployment_id, trigger, status) VALUES ($1, $2, $3, 'manual', 'succeeded')`,
			run, svc.ID, d.ID); err != nil {
			t.Fatal(err)
		}
		paths := []string{s.deployLogPath(d.ID), s.opLogPath(op), s.runLogPath(run)}
		for _, p := range paths {
			writeLogAt(t, p, time.Now())
		}
		return paths
	}
	webLogs, apiLogs := logsOf(f.web), logsOf(api)
	if err := s.deleteServiceRow(ctx, f.web.ID); err != nil {
		t.Fatal(err)
	}
	for _, p := range webLogs {
		if exists(p) {
			t.Errorf("%s outlived its service", p)
		}
	}
	for _, p := range apiLogs {
		if !exists(p) {
			t.Errorf("deleting another service deleted %s", p)
		}
	}

	// The sweep: orphans after the grace period, and old logs unless they're a live
	// deployment's.
	s.logRetention = 48 * time.Hour
	old, recent := time.Now().Add(-72*time.Hour), time.Now().Add(-time.Minute)
	orphanOld, orphanNew := s.deployLogPath(newLogID()), s.runLogPath(newLogID())
	writeLogAt(t, orphanOld, time.Now().Add(-2*logOrphanGrace))
	writeLogAt(t, orphanNew, recent)
	live, err := s.createDeployment(ctx, api, "manual", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE deployments SET status = 'live' WHERE id = $1`, live.ID); err != nil {
		t.Fatal(err)
	}
	writeLogAt(t, s.deployLogPath(live.ID), old)
	finished := apiLogs[0] // a queued deployment's: made old, and finished
	if _, err := s.db.Exec(ctx, `UPDATE deployments SET status = 'superseded' WHERE service_id = $1 AND id <> $2`, api.ID, live.ID); err != nil {
		t.Fatal(err)
	}
	writeLogAt(t, finished, old)
	s.sweepLogs(context.Background())
	for p, want := range map[string]bool{orphanOld: false, orphanNew: true, s.deployLogPath(live.ID): true, finished: false, apiLogs[1]: true} {
		if exists(p) != want {
			t.Errorf("after the sweep, %s exists: %v, want %v", p, exists(p), want)
		}
	}
}

// writeLogAt writes a log at path, last modified at mod.
func writeLogAt(t *testing.T, path string, mod time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

// exists reports whether there's a file at path.
func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
