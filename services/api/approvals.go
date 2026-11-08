// Protected environments and preview environments.
//
// In a protected environment, every deployment (uploads, redeploys, rollbacks,
// promotions, and the redeploys that variable changes trigger) except maintenance
// restarts and secret clean-ups (skipsApproval) waits as awaiting_approval until a
// workspace admin approves it, and nothing
// in it can be deleted until it's unprotected; only an admin copies its data or secret
// values elsewhere (mayCopyFrom). Deployments to a pull request preview of
// a protected environment wait the same way (needsApproval).
//
// Preview environments expire: a reaper deletes them, with everything in them, once
// their expiry passes. The same reaper clears out other expired records.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
)

// awaitApproval parks a deployment until it's approved, saving what it would run.
func (s *server) awaitApproval(ctx context.Context, d Deployment, svc Service, plan deployPlan) error {
	sealed, err := s.keys.sealJSON(ctx, d.WorkspaceID, kindPlan, plan)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, `UPDATE deployments SET status = $2, plan = $3, updated_at = now() WHERE id = $1`,
		d.ID, statusAwaiting, sealed); err != nil {
		return err
	}
	s.notifyDeployment(ctx, d, "deploy.awaiting_approval",
		fmt.Sprintf("deployment %s (%s, by %s) is waiting for approval", d.ID, d.Trigger, actor(ctx)), map[string]any{"requested_by": actor(ctx)})
	why := svc.env.Name + " is protected"
	if !svc.env.Protected {
		why = svc.env.Name + " is a preview of a protected environment"
	}
	return s.appendLog(d.ID, fmt.Sprintf("==> %s: waiting for approval (tarmac approve %s, or the dashboard)\n", why, d.ID))
}

// needsApproval reports whether deployments to e wait for an admin's approval: e is
// protected, or it's a pull request preview of an environment that is. Whoever can push
// a branch can open a pull request, so a preview mustn't get around its base's approval.
func (s *server) needsApproval(ctx context.Context, e Environment) (bool, error) {
	if e.Protected {
		return true, nil
	}
	return s.previewOfProtected(ctx, e)
}

// previewOfProtected says whether e is a pull request preview of a protected environment.
func (s *server) previewOfProtected(ctx context.Context, e Environment) (bool, error) {
	var gated bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pr_previews x JOIN environments b ON b.id = x.base_env_id
		WHERE x.environment_id = $1 AND b.protected)`, e.ID).Scan(&gated)
	return gated, err
}

// appendLog appends line to deployment id's log, streaming it to the log's subscribers.
func (s *server) appendLog(id, line string) error {
	f, err := createLog(s.deployLogPath(id))
	if err != nil {
		return err
	}
	_, err = s.liveLog(f, deployLogSubject(id)).Write([]byte(line))
	return errors.Join(err, f.Close())
}

// approve starts an awaiting deployment. The status update is conditional, so a
// deployment can't be approved (or rejected) twice.
func (s *server) approve(ctx context.Context, id string) (Deployment, error) {
	if err := s.checkApprover(ctx, id); err != nil {
		return Deployment{}, err
	}
	var raw []byte
	err := s.db.QueryRow(ctx,
		`UPDATE deployments d SET status = $2, approved_at = now(), plan = NULL, updated_at = now()
		 FROM (SELECT id, plan FROM deployments WHERE id = $1 AND status = $3 FOR UPDATE) old
		 WHERE d.id = old.id RETURNING old.plan`, id, statusQueued, statusAwaiting).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return Deployment{}, conflictf("%s isn't awaiting approval", id)
	}
	if err != nil {
		return Deployment{}, err
	}
	d, err := s.getDeployment(ctx, id)
	if err != nil {
		return d, err
	}
	var plan deployPlan
	if err := s.keys.openJSON(ctx, d.WorkspaceID, kindPlan, raw, &plan); err != nil {
		return d, err
	}
	s.appendLog(id, "==> approved\n")
	s.notifyDeployment(ctx, d, "deploy.approved", fmt.Sprintf("%s approved deployment %s", actor(ctx), id), map[string]any{"by": actor(ctx)})
	s.launch(d, d.ServiceID, plan)
	return d, nil
}

// reject turns down an awaiting deployment, for admins, and removes the source it would
// have built. Like approve, it can't act on a deployment twice.
func (s *server) reject(ctx context.Context, id string) error {
	if err := s.checkApprover(ctx, id); err != nil {
		return err
	}
	var raw []byte
	err := s.db.QueryRow(ctx,
		`UPDATE deployments d SET status = $2, error = 'rejected', plan = NULL, updated_at = now()
		 FROM (SELECT id, plan FROM deployments WHERE id = $1 AND status = $3 FOR UPDATE) old
		 WHERE d.id = old.id RETURNING old.plan`, id, statusRejected, statusAwaiting).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return conflictf("%s isn't awaiting approval", id)
	}
	if err != nil {
		return err
	}
	if d, err := s.getDeployment(ctx, id); err == nil {
		var plan deployPlan
		if s.keys.openJSON(ctx, d.WorkspaceID, kindPlan, raw, &plan) == nil && plan.Src != "" {
			os.RemoveAll(plan.Src)
		}
		s.notifyDeployment(ctx, d, "deploy.rejected", fmt.Sprintf("%s rejected deployment %s", actor(ctx), id), map[string]any{"by": actor(ctx)})
	}
	return s.appendLog(id, "==> rejected\n")
}

// checkApprover lets admins approve or reject deployments in their workspace.
func (s *server) checkApprover(ctx context.Context, id string) error {
	if _, err := s.getDeployment(ctx, id); errors.Is(err, errNotFound) {
		return notFoundf("no deployment %s", id)
	} else if err != nil {
		return err
	}
	return need(ctx, roleAdmin)
}

// awaitingApprovals lists a project's deployments waiting for approval.
func (s *server) awaitingApprovals(ctx context.Context, projectID string) ([]Deployment, error) {
	return s.collectDeployments(s.db.Query(ctx,
		`SELECT `+deploymentCols+deploymentFrom+` WHERE p.id = $1 AND d.status = $2 ORDER BY d.created_at`, projectID, statusAwaiting))
}

// handleApprove approves the deployment in the path and returns it.
func (s *server) handleApprove(w http.ResponseWriter, r *http.Request) {
	d, err := s.approve(context.WithoutCancel(r.Context()), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// handleReject rejects the deployment in the path.
func (s *server) handleReject(w http.ResponseWriter, r *http.Request) {
	if err := s.reject(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleListApprovals lists the project's deployments waiting for approval.
func (s *server) handleListApprovals(w http.ResponseWriter, r *http.Request) {
	p, err := s.pathProject(r)
	var ds []Deployment
	if err == nil {
		ds, err = s.awaitingApprovals(r.Context(), p.ID)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ds)
}

// mayCopyFrom says whether the caller may copy e's secrets or data somewhere else: when
// e's deployments wait for an admin's approval (needsApproval), only an admin may, or a
// copy in an unprotected environment would get around that.
func (s *server) mayCopyFrom(ctx context.Context, e Environment) (bool, error) {
	gated, err := s.needsApproval(ctx, e)
	if err != nil || !gated {
		return err == nil, err
	}
	return need(ctx, roleAdmin) == nil, nil
}

// needCopyFrom fails with a 403 error unless the caller may copy e's data elsewhere
// (mayCopyFrom).
func (s *server) needCopyFrom(ctx context.Context, e Environment) error {
	ok, err := s.mayCopyFrom(ctx, e)
	if err == nil && !ok {
		err = &apiError{http.StatusForbidden, e.Name + " is protected; copying its data elsewhere takes an admin"}
	}
	return err
}

// refuseIfProtected stops destructive changes in protected environments.
func refuseIfProtected(e Environment, what string) error {
	if e.Protected {
		return conflictf("%s is protected; unprotect it first to %s (tarmac env unprotect %s)", e.Name, what, e.Name)
	}
	return nil
}

// parseTTL reads a preview lifetime like "48h" or "3d".
func parseTTL(ttl string) (*time.Time, error) {
	if ttl == "" {
		return nil, nil
	}
	var d time.Duration
	var err error
	if n, ok := cutSuffixInt(ttl, "d"); ok {
		d = time.Duration(n) * 24 * time.Hour
	} else if d, err = time.ParseDuration(ttl); err != nil {
		return nil, badRequestf("lifetimes look like 30m, 48h or 7d (got %q)", ttl)
	}
	if d < time.Minute || d > 90*24*time.Hour {
		return nil, badRequestf("lifetimes are 1 minute to 90 days")
	}
	t := time.Now().Add(d).UTC()
	return &t, nil
}

// cutSuffixInt reads s as a positive number followed by suffix, e.g. "3d" with "d".
func cutSuffixInt(s, suffix string) (int, bool) {
	if len(s) <= len(suffix) || s[len(s)-len(suffix):] != suffix {
		return 0, false
	}
	var n int
	_, err := fmt.Sscanf(s[:len(s)-len(suffix)], "%d", &n)
	return n, err == nil && n > 0
}

// runReaper deletes expired preview environments, old source archives, used or expired
// password reset links, what unfinished sign-ins left (reapSignIns), month-old
// notification deliveries, week-old GitHub delivery IDs and unfinished GitHub sign-ins,
// and expires invitations whose sender may no longer send them, every minute. Protected
// environments are kept.
func (s *server) runReaper() {
	for range time.Tick(time.Minute) {
		ctx := context.Background()
		s.expireSources(ctx)
		s.db.Exec(ctx, `DELETE FROM password_resets WHERE expires_at < now() - interval '1 day'`)
		if err := reapSignIns(ctx, s.db); err != nil {
			slog.Error("reaping sign-ins", "err", err)
		}
		s.db.Exec(ctx, `DELETE FROM notification_deliveries WHERE at < now() - interval '30 days'`)
		s.db.Exec(ctx, `DELETE FROM github_deliveries WHERE received_at < now() - interval '7 days'`)
		s.expireOAuthStates()
		s.db.Exec(ctx, expireStaleInvitations)
		rows, err := s.db.Query(ctx,
			`SELECT p.workspace_id, p.slug, e.slug FROM environments e JOIN projects p ON p.id = e.project_id
			 WHERE e.expires_at < now() AND NOT e.protected AND NOT e.is_default`)
		if err != nil {
			slog.Error("listing expired environments", "err", err)
			continue
		}
		type pe struct{ ws, project, env string }
		expired, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (pe, error) {
			var x pe
			return x, row.Scan(&x.ws, &x.project, &x.env)
		})
		if err != nil {
			slog.Error("listing expired environments", "err", err)
			continue
		}
		for _, x := range expired {
			ctx := withWorkspace(ctx, x.ws)
			p, err := s.getProject(ctx, x.project)
			if err == nil {
				var e Environment
				if e, err = s.getEnvironment(ctx, p, x.env); err == nil {
					if err = s.teardownEnvironment(ctx, e); err == nil {
						err = s.deleteEnvironmentRow(ctx, e.ID)
					}
				}
			}
			if err != nil {
				slog.Error("deleting expired environment", "project", x.project, "env", x.env, "err", err)
				continue
			}
			slog.Info("deleted expired preview environment", "project", x.project, "env", x.env)
			s.auditSystem(x.ws, "environment.expire", x.project+"/"+x.env, nil)
		}
	}
}

// expireSources is the source-archive lifecycle: archives older than SOURCE_RETENTION
// (default 30 days) are deleted, unless a live or waiting deployment, or a recent one,
// still uses them. Their deployments can't be rebuilt or promoted afterwards.
func (s *server) expireSources(ctx context.Context) {
	rows, err := s.db.Query(ctx,
		`SELECT DISTINCT d.source_key FROM deployments d WHERE d.source_key <> '' AND d.created_at < now() - $1::interval
		 AND NOT EXISTS (SELECT 1 FROM deployments x WHERE x.source_key = d.source_key
			AND (x.status IN ('live', 'awaiting_approval', 'queued', 'building', 'deploying') OR x.created_at >= now() - $1::interval))`,
		s.sourceRetention.String())
	if err != nil {
		slog.Error("listing old source archives", "err", err)
		return
	}
	keys, _ := pgx.CollectRows(rows, pgx.RowTo[string])
	for _, key := range keys {
		if err := s.store.delete(ctx, sourcesBucket, key); err != nil {
			slog.Warn("deleting source archive", "key", key, "err", err)
			continue
		}
		s.db.Exec(ctx, `UPDATE deployments SET source_key = '' WHERE source_key = $1`, key)
		slog.Info("expired source archive", "key", key)
	}
}
