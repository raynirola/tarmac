// Restoring a database to a point in time: a new database, recovered from the source's
// newest base backup before the target and its log up to the target. Its first start
// recovers (archiveSpec in pitr.go configures it; startEngine waits for it), reading the
// source's archive with a read-only account of its own (pitr_storage.go); then, in the
// same start, it's restarted without the source's settings (restartRecovered) and
// archives on its own.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"tarmac/api/engines"
)

// recovery is how a database being restored starts the first time.
type recovery struct {
	from   map[string]string // the source's archive environment
	backup string
	target time.Time
}

// finishRecovery waits for a restored database to replay up to its target and promote.
func (s *server) finishRecovery(ctx context.Context, svc Service, container string) error {
	pit, _ := pointInTime(svc)
	if err := waitFor(ctx, container, pit.Recovered(svc.Credentials), recoveryTimeout); err != nil {
		return fmt.Errorf("recovering: %w", err)
	}
	if err := runInContainer(ctx, container, pit.FinishRecovery(svc.Credentials)); err != nil {
		return err
	}
	s.recoveries.Delete(svc.ID)
	if _, err := s.db.Exec(ctx, `UPDATE services SET restoring = false WHERE id = $1`, svc.ID); err != nil {
		return err
	}
	// It no longer reads the source's archive: its account goes now (the container's
	// copy of it stops working), and restartRecovered restarts it without the settings.
	if err := s.removeArchiveAccount(ctx, svc.ID, roleRestore); err != nil {
		slog.Warn("deleting a restore's account on its source archive", "service", svc.Name, "err", err)
	}
	return nil
}

// restorePITR makes a new database in env, called name, holding src's data as it was
// at target. It returns once the new database is provisioning; recovery runs after.
func (s *server) restorePITR(ctx context.Context, src Service, target time.Time, env Environment, name string) (Service, error) {
	pit, err := checkPITRRestore(src, target)
	if err != nil {
		return Service{}, err
	}
	if name == "" {
		name = src.Name + "-" + target.UTC().Format("0102-1504")
	}
	if err := checkName("service", name); err != nil {
		return Service{}, err
	}
	archive, err := s.archiveEnv(ctx, src)
	if err != nil {
		return Service{}, err
	}
	s.shipRecentLog(ctx, src, pit)
	base, err := s.restoreBaseBackup(ctx, src, archive, target)
	if err != nil {
		return Service{}, err
	}
	svc, err := s.createService(ctx, env, Service{Name: name, Type: src.Type, Engine: src.Engine, Version: src.Version,
		Status: svcProvisioning, Credentials: src.Credentials}) // the restored data has the source's users and passwords
	if errors.Is(err, errExists) {
		return svc, conflictf("%s/%s already has a service named %s; pass another name", env.project.Name, env.Name, name)
	}
	if err != nil {
		return svc, err
	}
	if _, err := s.db.Exec(ctx, `UPDATE services SET pitr = true, pitr_since = now(), restoring = true WHERE id = $1`, svc.ID); err != nil {
		return svc, err
	}
	// It reads the source's archive with a read-only account of its own, not the source's.
	from, err := s.sourceArchiveEnv(ctx, src, svc.ID)
	if err != nil {
		s.setServiceState(ctx, svc.ID, svcFailed, publicError(err))
		s.abandonRecovery(ctx, svc.ID)
		return svc, err
	}
	s.recoveries.Store(svc.ID, recovery{from: from, backup: base.Name, target: target})
	go s.provisionRestored(svc.ID)
	return s.serviceByID(ctx, svc.ID)
}

// checkPITRRestore refuses a restore of src to target that can't be: its engine has no
// point-in-time restore, it isn't on, or target is in the future.
func checkPITRRestore(src Service, target time.Time) (engines.PointInTime, error) {
	pit, ok := pointInTime(src)
	switch {
	case !ok:
		return nil, badRequestf("%s databases don't support point-in-time restore yet", src.Engine)
	case !src.PITR:
		return nil, conflictf("point-in-time restore isn't on for %s; turn it on with tarmac db pitr %s on", src.Name, src.Name)
	case target.After(time.Now()):
		return nil, badRequestf("%s is in the future", target.UTC().Format(time.RFC3339))
	}
	return pit, nil
}

// shipRecentLog has a running src archive the log written so far, and waits up to about
// 30 seconds for it to arrive, so recent moments are restorable. It's best effort.
func (s *server) shipRecentLog(ctx context.Context, src Service, pit engines.PointInTime) {
	if src.Status != svcReady || src.Container == "" {
		return
	}
	switched := time.Now().UTC()
	if err := runInContainer(ctx, src.Container, [][]string{pit.SwitchLog(src.Credentials)}); err == nil {
		for range 30 {
			if st, err := s.pitrStatus(ctx, src); err == nil && st.Latest != nil && !st.Latest.Before(switched) {
				break
			}
			time.Sleep(time.Second)
		}
	}
}

// restoreBaseBackup is the newest of src's base backups finished by target: where a
// restore to target starts. It fails if there's none.
func (s *server) restoreBaseBackup(ctx context.Context, src Service, archive map[string]string, target time.Time) (*BaseBackup, error) {
	backups, err := s.baseBackups(ctx, src, archive)
	if err != nil {
		return nil, err
	}
	var base *BaseBackup
	for i := range backups {
		if !backups[i].Finished.After(target) {
			base = &backups[i]
		}
	}
	if base == nil {
		if len(backups) == 0 {
			return nil, conflictf("%s has no base backup yet; the first is taken when point-in-time restore is turned on", src.Name)
		}
		return nil, badRequestf("the earliest moment %s can be restored to is %s", src.Name, backups[0].Finished.Format(time.RFC3339))
	}
	return base, nil
}

// provisionRestored provisions a restored database (recovering it, then restarting it
// without the source archive's settings: startEngine), then takes its first base backup
// of its own. If it doesn't get there, its read-only account on the source archive goes
// now: a failed restore isn't tried again. It runs in the background.
func (s *server) provisionRestored(id string) {
	ctx := context.Background()
	s.provisionEngine(id, opRestore, "")
	fresh, err := s.serviceByID(ctx, id)
	if err != nil || fresh.Status != svcReady {
		s.abandonRecovery(ctx, id)
		return
	}
	if err := s.takeBaseBackup(ctx, fresh); err != nil {
		slog.Warn("first base backup of a restored database", "service", fresh.Name, "err", err)
	}
}

// abandonRecovery forgets a restore that didn't finish and deletes its read-only account
// on the source archive (the sweep tries again if that fails).
func (s *server) abandonRecovery(ctx context.Context, id string) {
	s.recoveries.Delete(id)
	if err := s.removeArchiveAccount(ctx, id, roleRestore); err != nil {
		slog.Warn("deleting a failed restore's account on its source archive", "service", id, "err", err)
	}
}

// parseRestoreTime takes RFC 3339 ("2026-11-04T08:39:09Z") or "2026-11-04 08:39[:09]"
// (UTC unless the time has an offset).
func parseRestoreTime(v string) (time.Time, error) {
	v = strings.TrimSpace(v)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, badRequestf(`give the time as "2026-11-04 08:39:09" (UTC) or RFC 3339`)
}

// handleRestorePITR takes {"time", "environment"?, "name"?} and returns the new database.
func (s *server) handleRestorePITR(w http.ResponseWriter, r *http.Request) {
	var req struct{ Time, Environment, Name string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	target, err := parseRestoreTime(req.Time)
	var src Service
	if err == nil {
		src, err = s.pathService(r)
	}
	env := src.env
	if err == nil && req.Environment != "" && req.Environment != src.env.Name {
		if env, err = s.getEnvironment(r.Context(), src.env.project, req.Environment); errors.Is(err, errNotFound) {
			err = notFoundf("%s has no environment named %s", src.env.project.Name, req.Environment)
		}
		if err == nil {
			err = s.needCopyFrom(r.Context(), src.env)
		}
	}
	var svc Service
	if err == nil {
		svc, err = s.restorePITR(context.WithoutCancel(r.Context()), src, target, env, req.Name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	auditNote(r.Context(), "to", target.Format(time.RFC3339))
	auditNote(r.Context(), "into", env.Name+"/"+svc.Name)
	svc, _ = s.describe(r.Context(), svc, false)
	writeJSON(w, http.StatusAccepted, svc)
}
