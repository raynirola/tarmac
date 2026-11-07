// Suspended workspaces: those an account built before its address's owner recovered it
// (verify.go, leaveWorkspaces). Nobody is a member, and nothing in them runs: a sweep
// stops their services (containers stopped, routes removed), and nothing starts them
// again. Deploys (GitHub pushes and previews among them), job runs, backups, wake-ups,
// the autoscaler, failover and domain checks all skip them. The platform's operators
// list them, and restore one to an owner (its services start again) or delete it with
// everything in it.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// suspensionSweepEvery is how often suspended workspaces still running are stopped.
const suspensionSweepEvery = time.Minute

// errSuspended refuses work in a suspended workspace.
var errSuspended = conflictf("this workspace is suspended")

// errSuspensionBusy refuses restoring or deleting a suspended workspace while a sweep,
// or another restore or delete, is under way.
var errSuspensionBusy = conflictf("suspended workspaces are being stopped right now; try again in a minute")

// activeServiceSQL is a condition on a services row aliased s: its workspace isn't
// suspended. Background work lists services with it.
const activeServiceSQL = `NOT EXISTS (SELECT 1 FROM environments sus_e JOIN projects sus_p ON sus_p.id = sus_e.project_id
	JOIN workspaces sus_w ON sus_w.id = sus_p.workspace_id WHERE sus_e.id = s.environment_id AND sus_w.suspended_at IS NOT NULL)`

// SuspendedWorkspace is a suspended workspace, as operators list it.
type SuspendedWorkspace struct {
	ID          string     `json:"id"`
	Slug        string     `json:"slug"`
	Name        string     `json:"name"`
	SuspendedAt time.Time  `json:"suspended_at"`
	StoppedAt   *time.Time `json:"stopped_at,omitempty"` // when its services were stopped
	Projects    int        `json:"projects"`
	Services    int        `json:"services"`
}

// refuseSuspended fails with errSuspended if workspace wsID is suspended.
func (s *server) refuseSuspended(ctx context.Context, wsID string) error {
	var suspended bool
	err := s.db.QueryRow(ctx, `SELECT suspended_at IS NOT NULL FROM workspaces WHERE id = $1`, wsID).Scan(&suspended)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // deleted meanwhile: whatever it was for fails on its own
	}
	if err == nil && suspended {
		err = errSuspended
	}
	return err
}

// runSuspensionSweep stops suspended workspaces that still run something, every
// suspensionSweepEvery, for as long as the API runs.
func (s *server) runSuspensionSweep() {
	for {
		s.stopSuspendedWorkspaces()
		time.Sleep(suspensionSweepEvery)
	}
}

// stopSuspendedWorkspaces stops the services of every suspended workspace not stopped
// since it was suspended. One that fails is tried again by the next sweep. Then it
// stops what runs anyway in suspended workspaces already stopped (stopStrays).
func (s *server) stopSuspendedWorkspaces() {
	s.suspensionSweep.Lock()
	defer s.suspensionSweep.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	rows, err := s.db.Query(ctx, `SELECT id FROM workspaces
		WHERE suspended_at IS NOT NULL AND (stopped_at IS NULL OR stopped_at < suspended_at)`)
	if err != nil {
		slog.Error("listing suspended workspaces", "err", err)
		return
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		slog.Error("listing suspended workspaces", "err", err)
		return
	}
	for _, id := range ids {
		started := time.Now()
		n, err := s.stopWorkspace(ctx, id)
		if err != nil {
			slog.Error("stopping a suspended workspace", "workspace", id, "err", err)
			continue
		}
		if _, err := s.db.Exec(ctx, `UPDATE workspaces SET stopped_at = $2 WHERE id = $1 AND suspended_at IS NOT NULL`, id, started); err != nil {
			slog.Error("stopping a suspended workspace", "workspace", id, "err", err)
			continue
		}
		s.auditSystem(id, "workspace.stopped", id, map[string]any{"services": n})
		slog.Info("stopped a suspended workspace", "workspace", id, "services", n)
	}
	s.stopStrays(ctx)
}

// stopStrays stops the services of suspended workspaces that run something anyway: work
// that passed its suspension check just before the suspension (a database operation, a
// scheduled run, a read replica or pooler) may have started a container after the
// workspace was stopped. Each node that's up is asked once for its running service
// containers; one that's down is asked by a later sweep.
func (s *server) stopStrays(ctx context.Context) {
	suspended, err := s.suspendedServices(ctx)
	if err != nil {
		slog.Error("listing suspended workspaces' services", "err", err)
		return
	}
	if len(suspended) == 0 {
		return
	}
	var running []InstanceInfo
	for _, n := range fleet.all() {
		if !n.up.Load() {
			continue
		}
		list, err := runner.List(withNode(ctx, n), "tarmac.service", false)
		if err != nil {
			slog.Warn("listing running services", "node", n.ID, "err", err)
			continue
		}
		running = append(running, list...)
	}
	for _, id := range strayServices(running, suspended) {
		svc, err := s.serviceByID(ctx, id)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err == nil {
			err = s.stopService(ctx, svc)
		}
		if err != nil {
			slog.Error("stopping a suspended workspace's service", "workspace", suspended[id], "service", id, "err", err)
			continue
		}
		s.auditSystem(suspended[id], "workspace.stopped", suspended[id], map[string]any{"services": 1, "late": true})
		slog.Warn("stopped a suspended workspace's service that was running", "workspace", suspended[id], "service", id)
	}
}

// suspendedServices is the workspace of every service in a suspended workspace, by
// service ID.
func (s *server) suspendedServices(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.Query(ctx, `SELECT s.id, p.workspace_id FROM services s JOIN environments e ON e.id = s.environment_id
		JOIN projects p ON p.id = e.project_id JOIN workspaces w ON w.id = p.workspace_id WHERE w.suspended_at IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	var id, ws string
	_, err = pgx.ForEachRow(rows, []any{&id, &ws}, func() error {
		out[id] = ws
		return nil
	})
	return out, err
}

// strayServices lists, sorted and once each, the services in suspended (a service's
// workspace, by its ID) that running instances belong to.
func strayServices(running []InstanceInfo, suspended map[string]string) []string {
	var ids []string
	for _, in := range running {
		if id := in.Labels["tarmac.service"]; suspended[id] != "" {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// workspaceServiceIDs is the IDs of every service in workspace wsID.
func (s *server) workspaceServiceIDs(ctx context.Context, wsID string) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT s.id FROM services s JOIN environments e ON e.id = s.environment_id
		JOIN projects p ON p.id = e.project_id WHERE p.workspace_id = $1 ORDER BY s.created_at`, wsID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// stopWorkspace stops every service of workspace wsID (stopService), answering how many.
func (s *server) stopWorkspace(ctx context.Context, wsID string) (int, error) {
	ids, err := s.workspaceServiceIDs(ctx, wsID)
	if err != nil {
		return 0, err
	}
	var errs []error
	for _, id := range ids {
		svc, err := s.serviceByID(ctx, id)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err == nil {
			err = s.stopService(ctx, svc)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
		}
	}
	return len(ids), errors.Join(errs...)
}

// stopService stops what svc runs, keeping its data: in-flight deploys are cancelled,
// its routes removed and its containers stopped on every node. Stopped containers stay
// stopped across restarts (unless-stopped); restoring the workspace starts them afresh.
// Routes that can't be removed don't keep its containers running.
func (s *server) stopService(ctx context.Context, svc Service) error {
	var routesErr error
	if !svc.engineBacked() {
		s.cancelServiceDeploys(svc.ID)
		unlock, err := s.lockService(ctx, svc.ID)
		if err != nil {
			return err
		}
		defer unlock()
		routesErr = s.deleteRoutes(ctx, svc)
	}
	return errors.Join(routesErr, stopServiceContainers(ctx, svc.ID))
}

// stopServiceContainers stops every running container of service svcID, on every node:
// replicas, job runs, a database's server, replicas and pooler. A node that isn't up
// might still run one, so that's an error, for the next sweep, once the others are done.
func stopServiceContainers(ctx context.Context, svcID string) error {
	return onEveryNode(ctx, func(nctx context.Context) error {
		list, err := runner.List(nctx, "tarmac.service="+svcID, false)
		if err != nil || len(list) == 0 {
			return err
		}
		return runner.Stop(nctx, stopGrace*time.Second, instanceNames(list)...)
	})
}

// onEveryNode runs fn on every node that's up, with ctx sent there, and then reports
// the nodes it failed on and those that weren't up, which might still run something:
// one node down or failing doesn't keep the others from being reached.
func onEveryNode(ctx context.Context, fn func(context.Context) error) error {
	var errs []error
	for _, n := range fleet.all() {
		if !n.up.Load() {
			errs = append(errs, fmt.Errorf("node %s isn't reachable", n.ID))
			continue
		}
		if err := fn(withNode(ctx, n)); err != nil {
			errs = append(errs, fmt.Errorf("node %s: %w", n.ID, err))
		}
	}
	return errors.Join(errs...)
}

// instanceNames is the names of instances list.
func instanceNames(list []InstanceInfo) []string {
	names := make([]string, 0, len(list))
	for _, in := range list {
		names = append(names, in.Name)
	}
	return names
}

// suspendedWorkspaces lists the suspended workspaces, the latest suspended first.
func (s *server) suspendedWorkspaces(ctx context.Context) ([]SuspendedWorkspace, error) {
	rows, err := s.db.Query(ctx, `SELECT w.id, w.slug, w.name, w.suspended_at, w.stopped_at,
			(SELECT count(*) FROM projects p WHERE p.workspace_id = w.id),
			(SELECT count(*) FROM services s JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id WHERE p.workspace_id = w.id)
		FROM workspaces w WHERE w.suspended_at IS NOT NULL ORDER BY w.suspended_at DESC`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (SuspendedWorkspace, error) {
		var w SuspendedWorkspace
		return w, r.Scan(&w.ID, &w.Slug, &w.Name, &w.SuspendedAt, &w.StoppedAt, &w.Projects, &w.Services)
	})
}

// suspendedWorkspace finds a suspended workspace by ID or slug.
func (s *server) suspendedWorkspace(ctx context.Context, ref string) (SuspendedWorkspace, error) {
	all, err := s.suspendedWorkspaces(ctx)
	if err != nil {
		return SuspendedWorkspace{}, err
	}
	for _, w := range all {
		if w.ID == ref || w.Slug == ref {
			return w, nil
		}
	}
	return SuspendedWorkspace{}, notFoundf("no suspended workspace %s", ref)
}

// restoreWorkspace lifts workspace ref's suspension and makes the confirmed account
// with email owner its owner. Its services start again in the background.
func (s *server) restoreWorkspace(ctx context.Context, ref, owner string) (SuspendedWorkspace, error) {
	// Not while a sweep is stopping it, which would stop what this starts, nor while it's
	// being deleted; and without waiting out a long sweep.
	if !s.suspensionSweep.TryLock() {
		return SuspendedWorkspace{}, errSuspensionBusy
	}
	defer s.suspensionSweep.Unlock()
	w, err := s.suspendedWorkspace(ctx, ref)
	if err != nil {
		return w, err
	}
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var userID string
		err := tx.QueryRow(ctx, `SELECT id FROM users WHERE email = $1 AND email_verified`,
			strings.ToLower(strings.TrimSpace(owner))).Scan(&userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return badRequestf("no account with a confirmed email %s", owner)
		}
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE workspaces SET suspended_at = NULL, stopped_at = NULL WHERE id = $1 AND suspended_at IS NOT NULL`, w.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return notFoundf("no suspended workspace %s", ref)
		}
		_, err = tx.Exec(ctx, `INSERT INTO memberships (workspace_id, user_id, role) VALUES ($1, $2, 'owner')
			ON CONFLICT (workspace_id, user_id) DO UPDATE SET role = 'owner'`, w.ID, userID)
		return err
	})
	if err != nil {
		return w, err
	}
	// Its previews kept the secrets they copied from protected environments while it was
	// suspended: those go first (dropPreviewSecrets), and a preview that still holds them
	// isn't started again.
	s.dropPreviewSecrets()
	s.startWorkspaceAgain(context.WithoutCancel(ctx), w.ID)
	return w, nil
}

// startWorkspaceAgain starts a restored workspace's services in the background: its
// databases on their data, then its apps and workers from what was live, unchanged.
// Scheduled jobs need nothing; their next run starts as usual. Apps in previews not yet
// cleared of copied secrets stay stopped: their clean-up release starts them.
func (s *server) startWorkspaceAgain(ctx context.Context, wsID string) {
	ids, err := s.workspaceServiceIDs(ctx, wsID)
	if err != nil {
		slog.Error("starting a restored workspace", "workspace", wsID, "err", err)
		return
	}
	unchecked, err := s.uncheckedPreviews(ctx)
	if err != nil {
		slog.Error("starting a restored workspace", "workspace", wsID, "err", err)
		return
	}
	var apps []Service
	for _, id := range ids {
		svc, err := s.serviceByID(ctx, id)
		if err != nil {
			continue
		}
		if !svc.engineBacked() {
			apps = append(apps, svc)
			continue
		}
		if svc.Status == svcReady || svc.Status == svcFailed {
			if err := s.reprovisionEngine(ctx, svc, opRestart, "the workspace was restored"); err != nil {
				slog.Warn("starting a restored workspace's database", "service", svc.Name, "err", err)
			}
		}
	}
	for _, svc := range apps {
		if svc.Type == typeCron || unchecked[svc.env.ID] {
			continue
		}
		if _, err := s.liveDeployment(ctx, svc.ID); err != nil {
			continue // nothing was live
		}
		if _, err := s.startDeployment(ctx, svc, triggerMaintenance, "", deployPlan{Live: true, Reason: "the workspace was restored"}); err != nil {
			slog.Warn("starting a restored workspace's service", "service", svc.Name, "err", err)
		}
	}
}

// deleteSuspendedWorkspace tears down everything in suspended workspace ref, protected
// environments too, and deletes it; its data key goes with it, so what it stored
// elsewhere can't be read any more.
func (s *server) deleteSuspendedWorkspace(ctx context.Context, ref string) (SuspendedWorkspace, error) {
	// Not while it's being restored, which would leave a restored workspace emptied.
	if !s.suspensionSweep.TryLock() {
		return SuspendedWorkspace{}, errSuspensionBusy
	}
	defer s.suspensionSweep.Unlock()
	w, err := s.suspendedWorkspace(ctx, ref)
	if err != nil {
		return w, err
	}
	wctx := withWorkspace(ctx, w.ID)
	projects, err := s.workspaceProjects(wctx, w.ID)
	if err != nil {
		return w, err
	}
	for _, p := range projects {
		for _, e := range p.Environments {
			if err := s.teardownEnvironment(wctx, e); err != nil {
				return w, err
			}
		}
		if err := s.deleteProjectRow(ctx, p.ID); err != nil {
			return w, err
		}
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM workspaces WHERE id = $1 AND suspended_at IS NOT NULL`, w.ID)
	if err == nil && tag.RowsAffected() == 0 {
		err = notFoundf("no suspended workspace %s", ref)
	}
	return w, err
}

// workspaceProjects is workspace wsID's projects with their environments, for
// background work in it (ctx acts in wsID).
func (s *server) workspaceProjects(ctx context.Context, wsID string) ([]Project, error) {
	rows, err := s.db.Query(ctx, `SELECT slug FROM projects WHERE workspace_id = $1`, wsID)
	if err != nil {
		return nil, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	var out []Project
	for _, n := range names {
		p, err := s.getProject(ctx, n)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// handleSuspendedWorkspaces lists the suspended workspaces, for operators.
func (s *server) handleSuspendedWorkspaces(w http.ResponseWriter, r *http.Request) {
	err := s.needOperator(r.Context())
	out := []SuspendedWorkspace{}
	if err == nil {
		out, err = s.suspendedWorkspaces(r.Context())
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// restoreRequest names the account a restored workspace's owner is.
type restoreRequest struct {
	Owner string `json:"owner"` // a confirmed account's email
}

// handleRestoreWorkspace restores a suspended workspace to {"owner"}, for operators.
func (s *server) handleRestoreWorkspace(w http.ResponseWriter, r *http.Request) {
	var req restoreRequest
	err := s.needOperator(r.Context())
	if err == nil {
		err = decodeJSON(r, &req)
	}
	var ws SuspendedWorkspace
	if err == nil {
		ws, err = s.restoreWorkspace(r.Context(), r.PathValue("workspace"), req.Owner)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	auditNote(r.Context(), "owner", strings.ToLower(strings.TrimSpace(req.Owner)))
	auditNote(r.Context(), "workspace", ws.ID)
	writeJSON(w, http.StatusOK, ws)
}

// handleDeleteSuspendedWorkspace deletes a suspended workspace with everything in it,
// for operators.
func (s *server) handleDeleteSuspendedWorkspace(w http.ResponseWriter, r *http.Request) {
	err := s.needOperator(r.Context())
	var ws SuspendedWorkspace
	if err == nil {
		ws, err = s.deleteSuspendedWorkspace(context.WithoutCancel(r.Context()), r.PathValue("workspace"))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	auditNote(r.Context(), "workspace", ws.ID)
	w.WriteHeader(http.StatusNoContent)
}
