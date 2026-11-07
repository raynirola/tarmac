// Turning point-in-time restore on and off for a database: it restarts on the same data
// with archiving on or off, then takes its first base backup or deletes its archive.

package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
)

// setPITR turns continuous archiving on or off. The database restarts on the same data
// (a few seconds' outage); turning it on also takes the first base backup, and turning
// it off deletes the archive. It returns once the restart has begun.
func (s *server) setPITR(ctx context.Context, svc Service, on bool) error {
	if _, ok := pointInTime(svc); !ok {
		return badRequestf("%s databases don't support point-in-time restore yet", svc.Engine)
	}
	if svc.Status != svcReady {
		return conflictf("%s is %s", svc.Name, svc.Status)
	}
	if svc.PITR == on {
		return nil
	}
	if !on {
		if err := need(ctx, roleAdmin); err != nil { // it deletes the archive
			return err
		}
		if err := refuseIfProtected(svc.env, "turn off point-in-time restore"); err != nil {
			return err
		}
	}
	tag, err := s.db.Exec(ctx, `UPDATE services SET pitr = $2, pitr_since = CASE WHEN $2 THEN now() END,
		pitr_base_backup_at = NULL, status = $3 WHERE id = $1 AND status = $4`, svc.ID, on, svcProvisioning, svcReady)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 { // something else started on it since it was read
		return conflictf("%s is busy; try again once it's ready", svc.Name)
	}
	go s.applyPITRChange(svc, on)
	return nil
}

// applyPITRChange restarts a database whose point-in-time restore setPITR just turned
// on or off, then takes the first base backup, or (before it's ready again, so it can't
// be turned back on meanwhile) deletes the archive and its account. If archiving can't
// start, it turns it back off. It runs in the background; failures are logged.
func (s *server) applyPITRChange(svc Service, on bool) {
	ctx := context.Background()
	if !on {
		s.restartEngineThen(ctx, svc.ID, "turning point-in-time restore off", s.deleteArchiveOf)
		return
	}
	err := s.restartEngine(ctx, svc.ID, "turning point-in-time restore on")
	if err != nil {
		// Couldn't archive (no network to build the image, say): put it back as it was.
		slog.Error("turning on point-in-time restore; turning it back off", "service", svc.Name, "err", err)
		s.db.Exec(ctx, `UPDATE services SET pitr = false, pitr_since = NULL WHERE id = $1`, svc.ID)
		if rerr := s.restartEngine(ctx, svc.ID, "point-in-time restore couldn't be turned on: turning it back off"); rerr == nil {
			s.setServiceState(ctx, svc.ID, svcReady, "point-in-time restore couldn't be turned on; try again in a few minutes")
		}
		return
	}
	if fresh, err := s.serviceByID(ctx, svc.ID); err == nil {
		if err := s.takeBaseBackup(ctx, fresh); err != nil {
			slog.Warn("first base backup", "service", svc.Name, "err", err)
		}
	}
}

// deleteArchiveOf deletes service id's archive and its account, logging a failure (the
// account is swept later).
func (s *server) deleteArchiveOf(ctx context.Context, id string) {
	svc, err := s.serviceByID(ctx, id)
	if err == nil {
		opStep(ctx, "deleting its point-in-time restore history")
		err = s.deleteArchive(ctx, svc)
	}
	if err != nil {
		slog.Warn("deleting the archive", "service", id, "err", err)
		opNote(ctx, "its history wasn't deleted: %s", opFault(err))
	}
}

// restartEngine recreates a database's container on its data, with its current settings,
// recorded as one of its deployments with reason.
func (s *server) restartEngine(ctx context.Context, id, reason string) error {
	return s.restartEngineThen(ctx, id, reason, nil)
}

// restartEngineThen is restartEngine running then, if not nil, once the container is up
// and before the database is marked ready.
func (s *server) restartEngineThen(ctx context.Context, id, reason string, then func(context.Context, string)) (err error) {
	ctx, done := s.beginOp(ctx, id, opRestart, reason)
	defer func() { done(err) }()
	svc, err := s.serviceByID(ctx, id)
	if err != nil {
		return err
	}
	if err := s.refuseSuspended(ctx, svc.env.project.WorkspaceID); err != nil {
		s.setServiceState(ctx, id, svcFailed, err.Error())
		return err
	}
	runner.Remove(ctx, engineContainer(svc))
	if err := s.startEngine(ctx, svc); err != nil {
		err = errors.New(publicError(err)) // one reference for the service, the log and the record
		s.setServiceState(ctx, id, svcFailed, err.Error())
		return err
	}
	if then != nil {
		then(ctx, id)
	}
	opStep(ctx, "ready")
	return s.setServiceState(ctx, id, svcReady, "")
}

// handleSetPITR takes {"enabled": true|false}.
func (s *server) handleSetPITR(w http.ResponseWriter, r *http.Request) {
	var req struct{ Enabled bool }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathService(r)
	if err == nil {
		err = s.setPITR(context.WithoutCancel(r.Context()), svc, req.Enabled)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	auditNote(r.Context(), "enabled", req.Enabled)
	w.WriteHeader(http.StatusAccepted)
}
