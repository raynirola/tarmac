// The audit log: every change, by whom, through what, and whether it worked. Routes are
// registered through router, which wraps each handler with authentication (protect) and,
// for anything but reads, an audit entry. Handlers can attach details with auditNote;
// they never attach secrets (variable values are recorded by name only).

package main

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// router registers handlers with authentication and auditing.
type router struct {
	mux      *http.ServeMux
	s        *server
	patterns []string // every route, for the OpenAPI document
}

// HandleFunc registers h for pattern, wrapped with rate limiting, authentication and auditing, and
// records the pattern for the OpenAPI document. Responses aren't stored by browsers or
// proxies (noStore) unless h says otherwise.
func (rt *router) HandleFunc(pattern string, h http.HandlerFunc) {
	rt.patterns = append(rt.patterns, pattern)
	rt.s.apiPatterns = rt.patterns
	rt.mux.HandleFunc(pattern, noStore(rt.s.throttle(pattern, rt.s.protect(pattern, rt.s.audited(pattern, h)))))
}

// noStore marks h's responses Cache-Control: no-store before h runs, so even one that
// writes its status first carries it: pages and answers show API tokens,
// authenticators' secrets, recovery codes and what one account sees. A handler serving
// something cacheable (an icon, a script) sets its own.
func noStore(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		h(w, r)
	}
}

// auditActions are readable names for changes, by route; anything missing is logged by
// its route.
var auditActions = map[string]string{
	"POST /v1/projects/{project}/environments/{env}/services/{service}/password/rotate": "service.password_rotate",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/upgrade":         "service.upgrade",
	"POST /account/password":                                                                 "account.password",
	"POST /account/tokens":                                                                   "token.create",
	"POST /account/github/{subject}/remove":                                                  "account.github_unlink",
	"POST /account/github/confirm":                                                           "account.github_confirmed",
	"POST /v1/projects":                                                                      "project.create",
	"DELETE /v1/projects/{project}":                                                          "project.delete",
	"PATCH /v1/projects/{project}/variables":                                                 "variables.set_shared",
	"POST /v1/projects/{project}/environments":                                               "environment.create",
	"PATCH /v1/projects/{project}/environments/{env}":                                        "environment.update",
	"DELETE /v1/projects/{project}/environments/{env}":                                       "environment.delete",
	"PATCH /v1/projects/{project}/environments/{env}/variables":                              "variables.set_environment",
	"POST /v1/projects/{project}/environments/{env}/services":                                "service.create",
	"PATCH /v1/projects/{project}/environments/{env}/services/{service}":                     "service.update",
	"DELETE /v1/projects/{project}/environments/{env}/services/{service}":                    "service.delete",
	"PATCH /v1/projects/{project}/environments/{env}/services/{service}/variables":           "variables.set",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/deployments":          "deploy",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/restart":              "service.restart",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/redeploy":             "deployment.redeploy",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/deploy-image":         "deploy.image",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/scale":                "service.scale",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/rebuild":              "deployment.rebuild",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/runs":                 "job.run",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/volumes":              "volume.add",
	"DELETE /v1/projects/{project}/environments/{env}/services/{service}/volumes":            "volume.remove",
	"PATCH /v1/projects/{project}/environments/{env}/services/{service}/volumes":             "volume.update",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/domains":              "domain.add",
	"DELETE /v1/projects/{project}/environments/{env}/services/{service}/domains/{hostname}": "domain.remove",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/alerts":               "alert.add",
	"DELETE /v1/projects/{project}/environments/{env}/services/{service}/alerts/{id}":        "alert.remove",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/backups":              "backup.create",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/shell":                "shell.open",
	"POST /v1/deployments/{id}/cancel":                                                       "deployment.cancel",
	"POST /v1/deployments/{id}/rollback":                                                     "deployment.rollback",
	"POST /v1/deployments/{id}/approve":                                                      "deployment.approve",
	"POST /v1/deployments/{id}/reject":                                                       "deployment.reject",
	"POST /v1/deployments/{id}/promote":                                                      "deployment.promote",
	"PUT /v1/projects/{project}/environments/{env}/services/{service}/pitr":                  "pitr.set",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/pitr/restore":         "pitr.restore",
	"POST /v1/backups/{id}/restore":                                                          "backup.restore",
	"POST /v1/workspaces":                                                                    "workspace.create",
	"PATCH /v1/workspace":                                                                    "workspace.update",
	"POST /v1/workspace/invitations":                                                         "member.invite",
	"DELETE /v1/workspace/invitations/{id}":                                                  "member.invite_revoke",
	"PATCH /v1/workspace/members/{member}":                                                   "member.role",
	"DELETE /v1/workspace/members/{member}":                                                  "member.remove",
	"POST /v1/invitations/accept":                                                            "member.join",
	"POST /v1/workspace/notifications":                                                       "notifications.add",
	"DELETE /v1/workspace/notifications/{id}":                                                "notifications.remove",
	"POST /v1/workspace/notifications/{id}/test":                                             "notifications.test",
	"DELETE /v1/github/installations/{id}":                                                   "github.disconnect",
	"PUT /v1/projects/{project}/environments/{env}/services/{service}/github":                "github.link",
	"POST /v1/projects/{project}/environments/{env}/services/{service}/github/deploy":        "github.deploy",
	"DELETE /v1/projects/{project}/environments/{env}/services/{service}/github":             "github.unlink",
	"POST /v1/tokens":        "token.create",
	"DELETE /v1/tokens/{id}": "token.revoke",
	"POST /v1/auth/logout":   "account.logout",

	// Second factors (dashboard_2fa.go, cli_approval.go)
	"POST /account/confirm":                  "account.confirm",
	"POST /account/2fa/totp":                 "account.2fa_totp_setup",
	"POST /account/2fa/totp/confirm":         "account.2fa_enrolled",
	"POST /account/2fa/totp/{id}/remove":     "account.2fa_removed",
	"POST /account/2fa/passkeys":             "account.2fa_enrolled",
	"POST /account/2fa/passkeys/{id}/remove": "account.2fa_removed",
	"POST /account/2fa/recovery":             "account.recovery_codes_regenerated",
	"POST /cli/approve":                      "account.cli_approved",
	"POST /v1/operator/reset-2fa":            "account.2fa_reset",

	// Operators
	"POST /v1/suspended-workspaces/{workspace}/restore": "workspace.restore",
	"DELETE /v1/suspended-workspaces/{workspace}":       "workspace.delete",
	// Dashboard actions
	"POST /p/{project}/{env}/{service}/restart":                   "service.restart",
	"POST /p/{project}/{env}/{service}/redeploy":                  "deployment.redeploy",
	"POST /p/{project}/{env}/{service}/rebuild":                   "deployment.rebuild",
	"POST /p/{project}/{env}/{service}/run":                       "job.run",
	"POST /p/{project}/{env}/{service}/console":                   "console.exec",
	"POST /p/{project}/{env}/{service}/pitr":                      "pitr.set",
	"POST /p/{project}/{env}/{service}/pitr/restore":              "pitr.restore",
	"POST /p/{project}/{env}/{service}/backup":                    "backup.create",
	"POST /deployments/{id}/cancel":                               "deployment.cancel",
	"POST /deployments/{id}/rollback":                             "deployment.rollback",
	"POST /deployments/{id}/approve":                              "deployment.approve",
	"POST /deployments/{id}/reject":                               "deployment.reject",
	"POST /deployments/{id}/promote":                              "deployment.promote",
	"POST /workspace/invite":                                      "member.invite",
	"POST /workspace/members/{member}/role":                       "member.role",
	"POST /workspace/members/{member}/remove":                     "member.remove",
	"POST /workspace/tokens":                                      "token.create",
	"POST /workspace/tokens/{id}/revoke":                          "token.revoke",
	"POST /invite/{token}":                                        "member.join",
	"POST /logout":                                                "account.logout",
	"POST /workspace/switch":                                      "workspace.switch",
	"POST /github/connect/{nonce}":                                "github.connect",
	"POST /workspace/github/{id}/disconnect":                      "github.disconnect",
	"POST /p/{project}/{env}/{service}/github":                    "github.link",
	"POST /p/{project}/{env}/{service}/github/deploy":             "github.deploy",
	"POST /p/{project}/{env}/{service}/github/unlink":             "github.unlink",
	"POST /workspace/notifications":                               "notifications.add",
	"POST /workspace/notifications/{id}/test":                     "notifications.test",
	"POST /workspace/notifications/{id}/remove":                   "notifications.remove",
	"POST /projects":                                              "project.create",
	"POST /p/{project}/delete":                                    "project.delete",
	"POST /p/{project}/variables":                                 "variables.set_shared",
	"POST /p/{project}/environments":                              "environment.create",
	"POST /p/{project}/{env}/settings":                            "environment.update",
	"POST /p/{project}/{env}/delete":                              "environment.delete",
	"POST /p/{project}/{env}/variables":                           "variables.set_environment",
	"POST /p/{project}/{env}/services":                            "service.create",
	"POST /p/{project}/{env}/{service}/deploy":                    "deploy",
	"POST /p/{project}/{env}/{service}/settings":                  "service.update",
	"POST /p/{project}/{env}/{service}/delete":                    "service.delete",
	"POST /p/{project}/{env}/{service}/variables":                 "variables.set",
	"POST /p/{project}/{env}/{service}/volumes":                   "volume.add",
	"POST /p/{project}/{env}/{service}/volumes/remove":            "volume.remove",
	"POST /p/{project}/{env}/{service}/volumes/update":            "volume.update",
	"POST /p/{project}/{env}/{service}/scale":                     "service.scale",
	"POST /p/{project}/{env}/{service}/domains":                   "domain.add",
	"POST /p/{project}/{env}/{service}/domains/{hostname}/remove": "domain.remove",
	"POST /p/{project}/{env}/{service}/alerts":                    "alert.add",
	"POST /p/{project}/{env}/{service}/alerts/{id}/remove":        "alert.remove",
	"POST /backups/{id}/restore":                                  "backup.restore",
	"POST /workspace/rename":                                      "workspace.update",
	"POST /workspace/invitations/{id}/revoke":                     "member.invite_revoke",
}

// wildcard matches a route pattern's {wildcards}.
var wildcard = regexp.MustCompile(`\{([a-z]+)(\.\.\.)?\}`)

// auditEntry collects the details a request's handler attaches to its audit entry.
type auditEntry struct{ details map[string]any }

// auditNote attaches a detail to the request's audit entry. Never pass secrets.
func auditNote(ctx context.Context, key string, value any) {
	if e, ok := ctx.Value(auditKey).(*auditEntry); ok {
		e.details[key] = value
	}
}

// knownPrograms are the programs commandName names. Anything else may be a secret
// pasted as a command, or a path or URL holding one, so it isn't recorded.
var knownPrograms = wordSet(`
	sh bash zsh ash dash fish
	psql pg_dump pg_restore pg_dumpall pg_isready mysql mysqldump mysqladmin mariadb mariadb-dump
	redis-cli valkey-cli mongosh mongo mongodump mongorestore sqlite3 clickhouse clickhouse-client
	node npm npx yarn pnpm bun deno tsx ts-node python pip uv poetry ruby gem bundle bundler rails rake irb
	php artisan composer go java cargo dotnet perl elixir mix iex erl manage.py django-admin flask
	gunicorn uvicorn celery puma sidekiq supervisorctl
	curl wget nc ping dig nslookup host
	ls cat cd pwd echo env printenv export ps top htop df du free tail head less more grep find which
	whoami id uname date sleep kill pkill rm cp mv mkdir touch chmod chown ln tar gzip gunzip unzip
	vi vim nano sed awk sort uniq wc xargs stat file true false exit git make`)

// wordSet is the set of the space-separated words in s.
func wordSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// commandName is what the audit log records of a console or shell command: the name of
// the program it runs, skipping leading VAR=value assignments and any directory, when
// that's a well-known program (knownPrograms, maybe with a version, as in python3.12),
// or "" otherwise. The rest of a command can hold secrets (connection URLs, tokens), and
// every member can read the audit log.
func commandName(command string) string {
	for _, word := range strings.Fields(command) {
		if strings.Contains(word, "=") {
			continue
		}
		word = word[strings.LastIndexByte(word, '/')+1:]
		base := strings.TrimRight(word, "0123456789.")
		if knownPrograms[word] || knownPrograms[base] && len(word)-len(base) <= 5 {
			return word
		}
		return ""
	}
	return ""
}

// cleanCommandNote holds an audit entry's recorded command to what commandName keeps
// now, for entries written under looser rules: it's the program's name, or gone.
func cleanCommandNote(details map[string]any) {
	v, ok := details["command"]
	if !ok {
		return
	}
	if c, _ := v.(string); commandName(c) != "" {
		details["command"] = commandName(c)
	} else {
		delete(details, "command")
	}
}

// statusRecorder remembers the status a handler wrote.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

// WriteHeader records code and writes it.
func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Unwrap is the wrapped ResponseWriter, for http.ResponseController.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// audited records changes made through a route. Reads aren't logged; neither are the
// public sign-in routes and a pending sign-in's (they log themselves, failures in
// summary), nor the first request of a passkey ceremony, which changes nothing.
func (s *server) audited(pattern string, h http.HandlerFunc) http.HandlerFunc {
	method, _, _ := strings.Cut(pattern, " ")
	if method == http.MethodGet || method == http.MethodHead || publicRoutes[pattern] || pendingRoutes[pattern] && pattern != "POST /logout" ||
		strings.HasSuffix(pattern, "/options") {
		return h
	}
	return func(w http.ResponseWriter, r *http.Request) {
		entry := &auditEntry{details: map[string]any{}}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		h(rec, r.WithContext(context.WithValue(r.Context(), auditKey, entry)))
		p, _ := principalFrom(r.Context())
		s.writeAudit(r, p.User, wsFrom(r.Context()), p.Via, auditAction(pattern), auditTarget(pattern, r), rec.status, entry.details)
	}
}

// auditAction is a route's readable action name: from auditActions, else made from
// the route (POST .../services/{service}/password/rotate is service.password_rotate).
// Entries written before a route had a name hold the route, so listing runs them
// through here too.
func auditAction(pattern string) string {
	if a, ok := auditActions[pattern]; ok {
		return a
	}
	method, path, ok := strings.Cut(pattern, " ")
	if !ok {
		return pattern // already a name
	}
	var segs []string
	for _, s := range strings.Split(path, "/") {
		if s != "" && s != "v1" {
			segs = append(segs, s)
		}
	}
	last := -1
	for i, s := range segs {
		if strings.HasPrefix(s, "{") {
			last = i
		}
	}
	noun, tail := "", []string(nil)
	switch {
	case last > 0:
		noun, tail = strings.TrimSuffix(segs[last-1], "s"), segs[last+1:]
	case len(segs) > 0:
		noun, tail = strings.TrimSuffix(segs[0], "s"), segs[1:]
	default:
		return pattern
	}
	verb := strings.ReplaceAll(strings.Join(tail, "_"), "-", "_")
	if verb == "" {
		verb = map[string]string{http.MethodDelete: "delete", http.MethodPost: "create"}[method]
		if verb == "" {
			verb = "update"
		}
	}
	return noun + "." + verb
}

// auditTarget names what a request acted on, from its path: shop/production/web, a deployment ID...
func auditTarget(pattern string, r *http.Request) string {
	var parts []string
	for _, m := range wildcard.FindAllStringSubmatch(pattern, -1) {
		if m[1] == "token" || m[1] == "nonce" { // invitation and connection links are secrets
			parts = append(parts, "(link)")
			continue
		}
		parts = append(parts, r.PathValue(m[1]))
	}
	if q := r.URL.Query().Get("path"); q != "" { // volume removal
		parts = append(parts, q)
	}
	return strings.Join(parts, "/")
}

// writeAudit records one audit entry; an empty user is "system". Failing to write it
// isn't reported.
func (s *server) writeAudit(r *http.Request, u User, wsID, via, action, target string, status int, details map[string]any) {
	ip := ""
	if r != nil {
		ip = clientIP(r)
	}
	actor := u.Email
	if actor == "" {
		actor = "system"
	}
	var ws, uid *string
	if wsID != "" {
		ws = &wsID
	}
	if u.ID != "" {
		uid = &u.ID
	}
	if details == nil {
		details = map[string]any{}
	}
	s.db.Exec(context.Background(),
		`INSERT INTO audit_log (workspace_id, actor_id, actor, via, action, target, status, details, ip) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		ws, uid, actor, via, action, target, status, details, ip)
}

// auditAs logs an event outside the router's wrapping, e.g. sign-ins.
func (s *server) auditAs(r *http.Request, u User, wsID, action, target string, status int, details map[string]any) {
	via := "api"
	if strings.HasPrefix(r.UserAgent(), "tarmac-cli") {
		via = "cli"
	} else if !strings.HasPrefix(r.URL.Path, "/v1/") {
		via = "dashboard"
	}
	s.writeAudit(r, u, wsID, via, action, target, status, details)
}

// auditSystem logs something the platform did on its own.
func (s *server) auditSystem(wsID, action, target string, details map[string]any) {
	s.writeAudit(nil, User{}, wsID, "system", action, target, http.StatusOK, details)
}

// AuditEvent is an audit log entry, as listed.
type AuditEvent struct {
	ID      int64          `json:"id"`
	Actor   string         `json:"actor"`
	Via     string         `json:"via"`
	Action  string         `json:"action"`
	Target  string         `json:"target"`
	Status  int            `json:"status"`
	Details map[string]any `json:"details,omitempty"`
	IP      string         `json:"ip,omitempty"`
	At      time.Time      `json:"at"`
}

// auditEvents lists a workspace's latest audit entries, newest first, up to limit;
// with project, only those about it.
func (s *server) auditEvents(ctx context.Context, wsID, project string, limit int) ([]AuditEvent, error) {
	query := `SELECT id, actor, via, action, target, status, details, ip, at FROM audit_log WHERE workspace_id = $1`
	args := []any{wsID, limit}
	if project != "" {
		query += ` AND (target = $3 OR target LIKE $3 || '/%')`
		args = append(args, project)
	}
	rows, err := s.db.Query(ctx, query+` ORDER BY at DESC LIMIT $2`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (AuditEvent, error) {
		var e AuditEvent
		err := row.Scan(&e.ID, &e.Actor, &e.Via, &e.Action, &e.Target, &e.Status, &e.Details, &e.IP, &e.At)
		e.Action = auditAction(e.Action)
		cleanCommandNote(e.Details)
		return e, err
	})
}

// handleAudit lists the workspace's audit log: ?limit= (1 to 1000) entries, ?project=
// to narrow it.
func (s *server) handleAudit(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := s.auditEvents(r.Context(), wsFrom(r.Context()), r.URL.Query().Get("project"), min(max(limit, 1), 1000))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, events)
}
