// A database's deployments: each time tarmac starts, restarts, reconfigures, upgrades,
// restores or fails over an engine-backed service, it records what it did (a ServiceOp)
// with a step-by-step log, as an app's deployment has. The log is written through the
// context (opStep), so the code that starts a database reports its stages without
// knowing whether anyone records them; outside an operation the steps go nowhere.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// What an operation did.
const (
	opCreate   = "create"
	opRestart  = "restart"
	opSettings = "settings"
	opUpgrade  = "upgrade"
	opRestore  = "restore"
	opFailover = "failover"
	opResume   = "resume"
)

// How an operation ended, or that it hasn't yet.
const (
	opRunning   = "running"
	opSucceeded = "succeeded"
	opFailed    = "failed"
)

// ServiceOp is one deployment of an engine-backed service: what tarmac did to it, why,
// and how it went. Its log is at logPath(ID).
type ServiceOp struct {
	ID          string     `json:"id"`
	ServiceID   string     `json:"service_id"`
	Kind        string     `json:"kind"` // create, restart, settings, upgrade, restore, failover, resume
	Reason      string     `json:"reason,omitempty"`
	Status      string     `json:"status"` // running, succeeded, failed
	Error       string     `json:"error,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	Service     string     `json:"service"`
	Environment string     `json:"environment"`
	Project     string     `json:"project"`
	WorkspaceID string     `json:"-"`
}

// Title says what the operation did, for its row and page: "Created", "Restarted".
func (o ServiceOp) Title() string {
	if t, ok := map[string]string{opCreate: "Created", opRestart: "Restarted", opSettings: "Applied settings",
		opUpgrade: "Upgraded", opRestore: "Restored", opFailover: "Failed over", opResume: "Resumed"}[o.Kind]; ok {
		return t
	}
	return o.Kind
}

// BadgeStatus is the status as the dashboard's badges and rings know it.
func (o ServiceOp) BadgeStatus() string {
	return map[string]string{opRunning: "deploying", opSucceeded: "live", opFailed: "failed"}[o.Status]
}

// opURL is an operation's dashboard page, under its service.
func opURL(o ServiceOp) string {
	return "/p/" + o.Project + "/" + o.Environment + "/" + o.Service + "/" + o.ID
}

// opLogSubject is the NATS subject of an operation's log.
func opLogSubject(id string) string { return "tarmac.logs.op." + id }

// --- writing the log

// opLogKey is the context key under which an operation in progress keeps its log.
type opLogKey struct{}

// opLog is an operation's log; writes from its goroutines are serialized.
type opLog struct {
	mu   sync.Mutex
	w    deployLog
	last string // the latest step, so a repeat of it isn't written again
}

// opStep writes a "==> " line, a stage of the operation, to the log of the operation ctx
// belongs to, if any.
func opStep(ctx context.Context, format string, args ...any) {
	if l, ok := ctx.Value(opLogKey{}).(*opLog); ok {
		l.mu.Lock()
		defer l.mu.Unlock()
		if step := fmt.Sprintf(format, args...); step != l.last {
			l.last = step
			l.w.step("%s", step)
		}
	}
}

// opNote writes a plain line, detail under the current stage, to the operation's log.
func opNote(ctx context.Context, format string, args ...any) {
	if l, ok := ctx.Value(opLogKey{}).(*opLog); ok {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.last = ""
		fmt.Fprintf(l.w, format+"\n", args...)
	}
}

// opFault is a failure as an operation's log shows it: short, with the reference to the
// full error in the server log if it's tarmac's own. It logs a new reference for an
// error that doesn't carry one yet.
func opFault(err error) string {
	msg := publicError(err)
	if ref := errorRef(msg); ref != "" {
		return "a problem on tarmac's side, not in your app (" + ref + ")"
	}
	return msg
}

// inOp reports whether ctx belongs to an operation being recorded.
func inOp(ctx context.Context) bool {
	_, ok := ctx.Value(opLogKey{}).(*opLog)
	return ok
}

// beginOp records an operation on service id and returns a context that carries its log,
// and finish, which records how it ended (err nil is success) and closes the log. Inside
// another operation it records nothing new: the outer one's log gets the steps. If it
// can't be recorded, the work goes ahead unrecorded.
func (s *server) beginOp(ctx context.Context, serviceID, kind, reason string) (context.Context, func(error)) {
	if inOp(ctx) {
		return ctx, func(error) {}
	}
	id := newID()
	if _, err := s.db.Exec(ctx, `INSERT INTO service_ops (id, service_id, kind, reason, status) VALUES ($1, $2, $3, $4, $5)`,
		id, serviceID, kind, reason, opRunning); err != nil {
		slog.Error("recording a database's deployment", "service", serviceID, "kind", kind, "err", err)
		return ctx, func(error) {}
	}
	os.MkdirAll(filepath.Dir(s.logPath(id)), 0o755)
	f, err := os.OpenFile(s.logPath(id), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		slog.Error("opening a database deployment's log", "op", id, "err", err)
		s.finishOp(ctx, id, err)
		return ctx, func(error) {}
	}
	l := &opLog{w: deployLog{s.liveLog(f, opLogSubject(id))}}
	octx := context.WithValue(ctx, opLogKey{}, l)
	var once sync.Once
	return octx, func(err error) {
		once.Do(func() {
			if err != nil {
				err = errors.New(publicError(err)) // one reference for the log, the record and the service
				opStep(octx, "failed: %s", opFault(err))
			} else {
				opStep(octx, "done")
			}
			s.finishOp(context.WithoutCancel(ctx), id, err)
			l.mu.Lock()
			f.Close()
			l.mu.Unlock()
		})
	}
}

// finishOp records how operation id ended.
func (s *server) finishOp(ctx context.Context, id string, err error) {
	status, msg := opSucceeded, ""
	if err != nil {
		status, msg = opFailed, publicError(err)
	}
	if _, dbErr := s.db.Exec(ctx, `UPDATE service_ops SET status = $2, error = $3, finished_at = now() WHERE id = $1`,
		id, status, msg); dbErr != nil {
		slog.Error("recording how a database's deployment ended", "op", id, "err", dbErr)
	}
}

// failInterruptedOps fails the operations still marked running, which an API restart cut
// off; it's called at start-up, before databases that were starting are resumed (in
// operations of their own).
func (s *server) failInterruptedOps(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `UPDATE service_ops SET status = $1, error = 'interrupted before it finished', finished_at = now()
		WHERE status = $2`, opFailed, opRunning)
	return err
}

// --- reading them

// opCols are the columns scanOp reads, from opFrom's tables.
const opCols = `o.id, o.service_id, o.kind, o.reason, o.status, o.error, o.started_at, o.finished_at,
	s.slug, e.slug, p.slug, p.workspace_id`

// opFrom joins an operation to its service, environment and project.
const opFrom = ` FROM service_ops o JOIN services s ON s.id = o.service_id
	JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id`

// scanOp reads an operation selected with opCols; no row is errNotFound.
func scanOp(row pgx.Row) (ServiceOp, error) {
	var o ServiceOp
	err := row.Scan(&o.ID, &o.ServiceID, &o.Kind, &o.Reason, &o.Status, &o.Error, &o.StartedAt, &o.FinishedAt,
		&o.Service, &o.Environment, &o.Project, &o.WorkspaceID)
	o.Error = legacyOpText(o.Error)
	return o, notFound(err)
}

// getOp finds an operation by ID; other workspaces' are not found.
func (s *server) getOp(ctx context.Context, id string) (ServiceOp, error) {
	o, err := scanOp(s.db.QueryRow(ctx, `SELECT `+opCols+opFrom+` WHERE o.id = $1`, id))
	if err == nil {
		err = visible(ctx, o.WorkspaceID)
	}
	return o, err
}

// listOps lists a service's latest operations, newest first.
func (s *server) listOps(ctx context.Context, serviceID string, limit int) ([]ServiceOp, error) {
	rows, err := s.db.Query(ctx, `SELECT `+opCols+opFrom+` WHERE o.service_id = $1 ORDER BY o.started_at DESC LIMIT $2`, serviceID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ServiceOp, error) { return scanOp(row) })
}

// opLogText is operation id's log as a user may see it.
func (s *server) opLogText(id string) (string, error) {
	b, err := readFrom(s.logPath(id), 0)
	return legacyOpText(redactLog(string(b))), err
}

// legacyImage is the image a log line named before logs left it out.
var legacyImage = regexp.MustCompile(` \(image [^)]*\)`)

// legacyOpText rewrites what operations recorded before their wording became
// user-safe: the image tarmac runs, its own restarts, and its machines.
func legacyOpText(s string) string {
	s = legacyImage.ReplaceAllString(s, "")
	return strings.NewReplacer(
		"lost touch with the server it runs on; waiting for it to come back", "waiting to start",
		"interrupted: tarmac restarted while this was running", "interrupted before it finished",
		"container started", "started",
	).Replace(s)
}

// --- API

// handleListOps lists an engine-backed service's deployments, newest first.
func (s *server) handleListOps(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !svc.engineBacked() {
		writeErr(w, badRequestf("%s runs your code: its deployments are at .../services/%s/deployments", svc.Name, svc.Name))
		return
	}
	ops, err := s.listOps(r.Context(), svc.ID, 50)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ops)
}

// handleGetOp returns one of a database's deployments.
func (s *server) handleGetOp(w http.ResponseWriter, r *http.Request) {
	o, err := s.getOp(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

// handleOpLogs returns a database deployment's log, as plain text.
func (s *server) handleOpLogs(w http.ResponseWriter, r *http.Request) {
	o, err := s.getOp(r.Context(), r.PathValue("id"))
	var log string
	if err == nil {
		log, err = s.opLogText(o.ID)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, log)
}
