// Database backups. Engines that implement engines.Backuper can be backed up on demand
// or on a schedule (UTC cron), to the tarmac-backups bucket in the platform's object
// storage, and restored into the same database or another of the same engine, e.g. a
// production backup into a preview environment. Scheduled backups beyond the service's
// retention are deleted, oldest first.

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"tarmac/api/engines"
)

// Backup statuses, and how long a backup or restore may take.
const (
	backupRunning   = "running"
	backupCompleted = "completed"
	backupFailed    = "failed"
	restoreTimeout  = 15 * time.Minute
)

// Backup is one backup of a database: how it was started, how it went, and where its
// file is in the backups bucket.
type Backup struct {
	ID         string     `json:"id"`
	ServiceID  string     `json:"service_id"`
	Trigger    string     `json:"trigger"`
	Status     string     `json:"status"`
	ObjectKey  string     `json:"-"`
	SizeBytes  int64      `json:"size_bytes"`
	Error      string     `json:"error,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// backupCols are the backups table's columns, in scanBackup's order.
const backupCols = `id, service_id, trigger, status, object_key, size_bytes, error, started_at, finished_at`

// scanBackup reads a Backup from a row of backupCols; no row is errNotFound.
func scanBackup(row pgx.Row) (Backup, error) {
	var b Backup
	err := row.Scan(&b.ID, &b.ServiceID, &b.Trigger, &b.Status, &b.ObjectKey, &b.SizeBytes, &b.Error, &b.StartedAt, &b.FinishedAt)
	return b, notFound(err)
}

// getBackup finds a backup by ID; other workspaces' are not found.
func (s *server) getBackup(ctx context.Context, id string) (Backup, error) {
	b, err := scanBackup(s.db.QueryRow(ctx, `SELECT `+backupCols+` FROM backups WHERE id = $1`, id))
	if err == nil {
		_, err = s.serviceByID(ctx, b.ServiceID) // checks the workspace
	}
	return b, err
}

// listBackups lists a database's 50 newest backups, newest first.
func (s *server) listBackups(ctx context.Context, serviceID string) ([]Backup, error) {
	rows, err := s.db.Query(ctx, `SELECT `+backupCols+` FROM backups WHERE service_id = $1 ORDER BY started_at DESC LIMIT 50`, serviceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Backup, error) { return scanBackup(row) })
}

// backuper is svc's engine as an engines.Backuper; it refuses services that can't be
// backed up.
func backuper(svc Service) (engines.Backuper, error) {
	e, ok := engines.Get(svc.Engine)
	if !ok {
		return nil, badRequestf("%s is a %s; only databases have backups", svc.Name, svc.Type)
	}
	b, ok := e.(engines.Backuper)
	if !ok {
		return nil, badRequestf("%s (%s) doesn't support backups yet", svc.Name, svc.Engine)
	}
	return b, nil
}

// startBackup backs a database up in the background. Backups of one database don't overlap.
func (s *server) startBackup(ctx context.Context, svc Service, trigger string) (Backup, error) {
	if _, err := backuper(svc); err != nil {
		return Backup{}, err
	}
	if svc.Status != svcReady {
		return Backup{}, conflictf("%s is %s", svc.Name, svc.Status)
	}
	id := "bak_" + newID()
	tag, err := s.db.Exec(ctx,
		`INSERT INTO backups (id, service_id, trigger, status) SELECT $1, $2, $3, 'running'
		 WHERE NOT EXISTS (SELECT 1 FROM backups WHERE service_id = $2 AND status = 'running')`, id, svc.ID, trigger)
	if err == nil && tag.RowsAffected() == 0 {
		err = conflictf("a backup of %s is already running", svc.Name)
	}
	if err != nil {
		return Backup{}, err
	}
	go s.runBackup(id, svc)
	return s.getBackup(ctx, id)
}

// runBackup takes backup id of svc and records how it went: pruning old scheduled
// backups after a success, sending a backup.failed event after a failure.
func (s *server) runBackup(id string, svc Service) {
	ctx, cancel := context.WithTimeout(context.Background(), restoreTimeout)
	defer cancel()
	b, _ := backuper(svc)
	key := fmt.Sprintf("%s/%s.%s", svc.ID, id, b.BackupExtension())
	size, err := s.dumpTo(ctx, svc, b, key)
	status, msg := backupCompleted, ""
	if err != nil {
		status, msg, key = backupFailed, publicError(infra(err)), ""
		slog.Warn("backup failed", "service", svc.Name, "err", err)
	}
	if _, err := s.db.Exec(context.Background(),
		`UPDATE backups SET status = $2, error = $3, object_key = $4, size_bytes = $5, finished_at = now() WHERE id = $1`,
		id, status, msg, key, size); err != nil {
		slog.Error("recording backup", "backup", id, "err", err)
	}
	if status == backupCompleted {
		s.pruneBackups(context.Background(), svc)
	} else {
		s.emit(s.serviceEvent(svc, "backup.failed", fmt.Sprintf("backup %s failed: %s", id, msg),
			fmt.Sprintf("/p/%s/%s/%s", svc.env.project.Name, svc.env.Name, svc.Name), map[string]any{"backup": id, "error": msg}))
	}
}

// dumpTo runs the engine's backup command and uploads its output.
func (s *server) dumpTo(ctx context.Context, svc Service, b engines.Backuper, key string) (int64, error) {
	f, err := os.CreateTemp(filepath.Join(s.dataDir, "builds"), "backup-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(f.Name())
	var stderr bytes.Buffer
	backup := b.BackupCommand(svc.Credentials)
	for attempt := 0; ; attempt++ { // a dropped link to the node: wait for it, start over
		stderr.Reset()
		f.Truncate(0)
		f.Seek(0, io.SeekStart)
		cmd := runner.ExecCommand(ctx, svc.Container, backup, ExecOpts{})
		cmd.Stdout, cmd.Stderr = f, &stderr
		err = cmd.Run()
		if err == nil || attempt == 2 || !isNodeConnError(stderr.String()) || !waitForNode(ctx, nodeOfCmd(ctx, []string{"exec", svc.Container}), nodeWait) {
			break
		}
		slog.Warn("a node's link dropped during a backup; starting it over", "service", svc.Name)
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return 0, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return s.putSealed(ctx, svc.env.project.WorkspaceID, backupsBucket, key, f.Name())
}

// restoreBackup replaces target's data with backup b. It's synchronous.
func (s *server) restoreBackup(ctx context.Context, b Backup, target Service) error {
	src, err := s.serviceByID(ctx, b.ServiceID)
	if err != nil {
		return err
	}
	switch {
	case b.Status != backupCompleted:
		return conflictf("backup %s is %s", b.ID, b.Status)
	case target.Engine != src.Engine:
		return badRequestf("%s is %s and the backup is %s; restore into a database of the same engine", target.Name, target.Engine, src.Engine)
	case target.Status != svcReady:
		return conflictf("%s is %s", target.Name, target.Status)
	}
	if err := need(ctx, roleAdmin); err != nil {
		return err
	}
	if err := refuseIfProtected(target.env, "restore over its data"); err != nil {
		return err
	}
	eng, _ := backuper(target)
	ctx, cancel := context.WithTimeout(ctx, restoreTimeout)
	defer cancel()
	rc, err := s.getOpened(ctx, src.env.project.WorkspaceID, backupsBucket, b.ObjectKey)
	if err != nil {
		return &apiError{http.StatusInternalServerError, platformFault("opening backup " + b.ID + ": " + err.Error())}
	}
	defer rc.Close()
	var out bytes.Buffer
	cmd := runner.ExecCommand(ctx, target.Container, eng.RestoreCommand(target.Credentials), ExecOpts{Stdin: true})
	cmd.Stdin, cmd.Stdout, cmd.Stderr = rc, io.Discard, &out
	if err := cmd.Run(); err != nil {
		return &apiError{http.StatusInternalServerError, platformFault(fmt.Sprintf("restoring backup %s into %s: %v: %s", b.ID, target.ID, err, strings.TrimSpace(out.String())))}
	}
	slog.Info("restored backup", "backup", b.ID, "into", target.ID)
	return nil
}

// pruneBackups keeps the newest BackupRetention scheduled backups. Manual ones stay.
func (s *server) pruneBackups(ctx context.Context, svc Service) {
	rows, err := s.db.Query(ctx,
		`SELECT id, object_key FROM backups WHERE service_id = $1 AND trigger = 'schedule' AND status = 'completed'
		 ORDER BY started_at DESC OFFSET $2`, svc.ID, max(svc.BackupRetention, 1))
	if err != nil {
		return
	}
	var id, key string
	pgx.ForEachRow(rows, []any{&id, &key}, func() error {
		if err := s.store.delete(ctx, backupsBucket, key); err == nil {
			s.db.Exec(ctx, `DELETE FROM backups WHERE id = $1`, id)
		}
		return nil
	})
}

// deleteServiceBackups removes a database's backup files when the database goes.
func (s *server) deleteServiceBackups(ctx context.Context, svc Service) {
	backups, _ := s.listBackups(ctx, svc.ID)
	for _, b := range backups {
		if b.ObjectKey != "" {
			s.store.delete(ctx, backupsBucket, b.ObjectKey)
		}
	}
}

// startDueBackups starts the scheduled backups due at minute `at`, outside suspended
// workspaces.
func (s *server) startDueBackups(ctx context.Context, at time.Time) {
	rows, err := s.db.Query(ctx, `SELECT s.id FROM services s WHERE s.backup_schedule <> '' AND s.status = 'ready' AND `+activeServiceSQL)
	if err != nil {
		slog.Error("listing scheduled backups", "err", err)
		return
	}
	ids, _ := pgx.CollectRows(rows, pgx.RowTo[string])
	for _, id := range ids {
		svc, err := s.serviceByID(ctx, id)
		if err != nil {
			continue
		}
		if next := nextRun(svc.BackupSchedule, at.Add(-time.Second)); next != nil && next.Equal(at) {
			if _, err := s.startBackup(ctx, svc, "schedule"); err != nil {
				slog.Warn("skipping scheduled backup", "service", svc.Name, "err", err)
			}
		}
	}
}

// failInterruptedBackups marks backups left running by a previous API process failed.
func (s *server) failInterruptedBackups(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `UPDATE backups SET status = 'failed', error = 'interrupted before it finished; take another backup', finished_at = now()
		WHERE status = 'running'`)
	return err
}

// --- handlers

// handleListBackups lists the database's newest backups.
func (s *server) handleListBackups(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var bs []Backup
	if err == nil {
		bs, err = s.listBackups(r.Context(), svc.ID)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, bs)
}

// handleStartBackup starts a manual backup and returns it, running.
func (s *server) handleStartBackup(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var b Backup
	if err == nil {
		b, err = s.startBackup(context.WithoutCancel(r.Context()), svc, "manual")
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, b)
}

// handleGetBackup returns backup {id}.
func (s *server) handleGetBackup(w http.ResponseWriter, r *http.Request) {
	b, err := s.getBackup(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		err = notFoundf("no backup %s", r.PathValue("id"))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

// handleRestore restores a backup into {"environment"?, "service"?} of the same project,
// by default the database it came from.
func (s *server) handleRestore(w http.ResponseWriter, r *http.Request) {
	var req struct{ Environment, Service string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	b, err := s.getBackup(ctx, r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		err = notFoundf("no backup %s", r.PathValue("id"))
	}
	var target Service
	if err == nil {
		target, err = s.serviceByID(ctx, b.ServiceID)
	}
	if err == nil && (req.Environment != "" || req.Service != "") {
		env, name := target.env, target.Name
		if req.Environment != "" {
			if env, err = s.getEnvironment(ctx, target.env.project, req.Environment); errors.Is(err, errNotFound) {
				err = notFoundf("%s has no environment named %s", target.env.project.Name, req.Environment)
			}
		}
		if req.Service != "" {
			name = req.Service
		}
		if err == nil {
			if target, err = s.getService(ctx, env, name); errors.Is(err, errNotFound) {
				err = notFoundf("%s has no service named %s", env.Name, name)
			}
		}
	}
	if err == nil {
		err = s.restoreBackup(ctx, b, target)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"restored": b.ID, "into": target.env.Name + "/" + target.Name})
}
