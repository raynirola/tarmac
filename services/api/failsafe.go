// Fail-safe deploys. A deploy should fail only because of the app (it doesn't build,
// crashes, or never answers HTTP), never because of the platform. So:
//
//   - One API at a time: a second one used to "recover" the first one's in-flight deploys
//     at start-up (removing their containers) and take over the SSH tunnel's sockets. An
//     advisory lock in Postgres, taken before anything else, keeps it out.
//   - Deploys survive restarts: each in-flight deployment's plan is saved, and at start-up
//     interrupted ones are resumed (source re-extracted from its archive if need be)
//     instead of failed. A deploy that keeps getting interrupted fails after maxResumes.
//   - Platform hiccups are retried: copying an image to a node, a container that vanished
//     or a docker command that didn't reach the node (infraError) are retried a few times,
//     on a fresh placement, before the deploy gives up.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Fail-safe settings: the advisory lock's key, and how many times a deployment is
// resumed and its containers started before it fails.
const (
	instanceLockKey = 0x7461726d6163 // "tarmac"
	maxResumes      = 3              // restarts a deployment survives before it's failed
	startAttempts   = 3              // tries at starting a deployment's containers
)

// holdInstanceLock takes a session-level advisory lock and keeps its connection for the
// life of the process. A previous API that's still shutting down gets a moment to go.
func holdInstanceLock(ctx context.Context, db *pgxpool.Pool) error {
	deadline := time.Now().Add(15 * time.Second)
	for {
		conn, err := db.Acquire(ctx)
		if err != nil {
			return err
		}
		var ok bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, instanceLockKey).Scan(&ok); err != nil {
			conn.Release()
			return err
		}
		if ok {
			// Hijacked, so the pool never hands this connection (and its lock) to anyone else.
			c := conn.Hijack()
			go func() {
				// If the connection drops (Postgres restarted), the lock goes with it: exit
				// rather than run unguarded; a supervisor or `just dev` starts us again.
				for range time.Tick(10 * time.Second) {
					pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					err := c.Ping(pctx)
					cancel()
					if err != nil {
						fatal("lost the single-instance lock's database connection", err)
					}
				}
			}()
			return nil
		}
		conn.Release()
		if time.Now().After(deadline) {
			return errors.New("another tarmac-api is already running against this database; stop it first (pkill -f tarmac-api)")
		}
		slog.Warn("another tarmac-api holds the instance lock; waiting for it to stop")
		time.Sleep(time.Second)
	}
}

// savePlan records what an in-flight deployment runs, so a restart can resume it.
func (s *server) savePlan(ctx context.Context, d Deployment, plan deployPlan) {
	sealed, err := s.keys.sealJSON(ctx, d.WorkspaceID, kindPlan, plan)
	if err == nil {
		_, err = s.db.Exec(ctx, `UPDATE deployments SET plan = $2 WHERE id = $1`, d.ID, sealed)
	}
	if err != nil {
		slog.Warn("saving deployment plan; it can't be resumed after a restart", "id", d.ID, "err", err)
	}
}

// clearPlan forgets a deployment's saved plan once it's no longer needed; a deployment
// awaiting approval keeps it.
func (s *server) clearPlan(ctx context.Context, id string) {
	s.db.Exec(ctx, `UPDATE deployments SET plan = NULL WHERE id = $1 AND status NOT IN ($2)`, id, statusAwaiting)
}

// resumeInterrupted restarts deploys that were in flight when the API stopped, from the
// top: their half-started containers are removed first, and the routes are reconciled to
// the live deployments right after this (main.go), so the previous version serves until
// the resumed one is healthy.
func (s *server) resumeInterrupted(ctx context.Context) error {
	rows, err := s.db.Query(ctx,
		`SELECT d.id, d.plan FROM deployments d WHERE d.status IN ($1, $2, $3) ORDER BY d.created_at`,
		statusQueued, statusBuilding, statusDeploying)
	if err != nil {
		return err
	}
	type pending struct {
		id   string
		plan []byte
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pending, error) {
		var p pending
		return p, r.Scan(&p.id, &p.plan)
	})
	if err != nil {
		return err
	}
	defer s.sweepOrphans(ctx)
	for _, p := range list {
		removeDeploymentContainers(ctx, p.id)
		if err := s.resumeOne(ctx, p.id, p.plan); err != nil {
			slog.Warn("couldn't resume an interrupted deployment", "id", p.id, "err", err)
			msg := publicMessage("interrupted: the API restarted mid-deploy, and it couldn't be resumed: " + err.Error())
			s.appendLog(p.id, "==> deploy failed: "+msg+"\n")
			if err := s.setStatus(ctx, p.id, statusFailed, msg); err != nil {
				return err
			}
			if d, err := s.getDeployment(ctx, p.id); err == nil {
				s.notifyDeployment(ctx, d, "deploy.failed", fmt.Sprintf("deploy %s failed: %s", d.ID, msg), map[string]any{"error": msg})
			}
		}
	}
	return nil
}

// resumeOne restarts interrupted deployment id from its saved plan (raw, sealed),
// re-extracting its source if it's gone. It fails if there's no plan, the plan can't
// be read, or the deployment has been interrupted maxResumes times.
func (s *server) resumeOne(ctx context.Context, id string, raw []byte) error {
	if raw == nil {
		return errors.New("it started before deploys could be resumed")
	}
	d, err := s.getDeployment(ctx, id)
	if err != nil {
		return err
	}
	var plan deployPlan
	if err := s.keys.openJSON(ctx, d.WorkspaceID, kindPlan, raw, &plan); err != nil {
		return fmt.Errorf("reading its plan: %w", err)
	}
	if plan.Resumes >= maxResumes {
		return fmt.Errorf("it was interrupted %d times", plan.Resumes+1)
	}
	plan.Resumes++
	if plan.Src != "" {
		if _, err := os.Stat(plan.Src); err != nil {
			if plan.SourceKey == "" {
				return errors.New("its source is gone and wasn't archived")
			}
			src, err := s.restoreSource(ctx, d.WorkspaceID, plan.SourceKey)
			if err != nil {
				return err
			}
			plan.Src = src
		}
	}
	if err := s.setStatus(ctx, id, statusQueued, ""); err != nil {
		return err
	}
	s.appendLog(id, fmt.Sprintf("==> the platform restarted mid-deploy: resuming (attempt %d)\n", plan.Resumes+1))
	slog.Info("resuming an interrupted deployment", "id", id, "service", d.ServiceID)
	s.launch(d, d.ServiceID, plan)
	return nil
}

// sweepOrphans removes app and worker containers whose deployment no longer runs: a
// previous deployment whose drain a restart cut short, say. Live and in-flight
// deployments' containers stay, and so do job runs (handled with interrupted work).
func (s *server) sweepOrphans(ctx context.Context) {
	keep := map[string]bool{}
	rows, err := s.db.Query(ctx, `SELECT id FROM deployments WHERE status IN ('live', 'queued', 'building', 'deploying')`)
	if err != nil {
		return
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return
	}
	for _, id := range ids {
		keep[id] = true
	}
	onEachNode(ctx, func(nctx context.Context) {
		list, err := runner.List(nctx, "tarmac.deployment", true)
		if err != nil || len(list) == 0 {
			return
		}
		var gone []string
		for _, in := range list {
			if d := in.Labels["tarmac.deployment"]; in.Labels["tarmac.run"] == "" && d != "" && !keep[d] {
				gone = append(gone, in.Name)
			}
		}
		if len(gone) > 0 {
			slog.Info("removing containers of deployments that no longer run", "containers", gone)
			runner.Remove(nctx, gone...)
		}
	})
}

// restoreSource unpacks an archived source into a fresh build directory.
func (s *server) restoreSource(ctx context.Context, wsID, key string) (string, error) {
	rc, err := s.getOpened(ctx, wsID, sourcesBucket, key)
	if err != nil {
		return "", fmt.Errorf("fetching its source archive: %w", err)
	}
	defer rc.Close()
	src := filepath.Join(s.dataDir, "builds", newID())
	if err := extractTarGz(rc, src); err != nil {
		os.RemoveAll(src)
		return "", fmt.Errorf("unpacking its source: %w", err)
	}
	return src, nil
}

// errContainerGone: a container the deploy started isn't on its node any more.
var errContainerGone = errors.New("the container disappeared from its node")

// infraError is a failure of the platform, not the app: worth another try.
type infraError struct{ err error }

// Error is the underlying error's message.
func (e infraError) Error() string { return e.err.Error() }

// Unwrap is the underlying error.
func (e infraError) Unwrap() error { return e.err }

// infra marks err as the platform's failure, worth a retry; nil stays nil.
func infra(err error) error {
	if err == nil || isInfra(err) {
		return err
	}
	return infraError{err}
}

// isInfra reports whether err, or an error it wraps, is the platform's failure.
func isInfra(err error) bool {
	var ie infraError
	return errors.As(err, &ie)
}

// goneContainer reports whether a docker error says the container doesn't exist.
func goneContainer(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such object") || strings.Contains(msg, "no such container")
}

// retry runs fn up to attempts times, waiting longer after each failure, while ctx lasts.
func retry(ctx context.Context, attempts int, what string, fn func() error) error {
	var err error
	for i := range attempts {
		if err = fn(); err == nil || ctx.Err() != nil {
			return err
		}
		if i < attempts-1 {
			if isNodeConnError(err.Error()) { // the platform's link to a node: wait for it to return
				waitForRemoteNodes(ctx, nodeWait)
			}
			wait := time.Duration(i+1) * 3 * time.Second
			slog.Warn("retrying", "what", what, "attempt", i+2, "of", attempts, "in", wait, "err", lastLine(err.Error()))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
	}
	return err
}
