// Point-in-time restore's base backups: listing them from the archive, taking one (and
// dropping those beyond pitrKeep), and taking each archiving database's daily one.
// Archiving itself is set up in pitr.go.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// BaseBackup is one base backup in a database's archive: a restore starts from the
// newest one before its target.
type BaseBackup struct {
	Name     string    `json:"name"`
	Finished time.Time `json:"finished"`
}

// baseBackups lists the base backups in the archive archive describes, oldest first;
// none (and no error) for an archive without any.
func (s *server) baseBackups(ctx context.Context, svc Service, archive map[string]string) ([]BaseBackup, error) {
	pit, _ := pointInTime(svc)
	out, err := s.withArchiver(ctx, svc, archive, pit.ListBackups())
	if err != nil {
		if errors.Is(err, errNoBaseBackups) {
			return nil, nil
		}
		return nil, err
	}
	var raw []struct {
		Name     string    `json:"backup_name"`
		Finished time.Time `json:"finish_time"`
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("reading the base backup list: %w", err)
	}
	backups := make([]BaseBackup, len(raw))
	for i, b := range raw {
		backups[i] = BaseBackup{b.Name, b.Finished.UTC()}
	}
	sort.Slice(backups, func(i, j int) bool { return backups[i].Finished.Before(backups[j].Finished) })
	return backups, nil
}

// takeBaseBackup backs a database up and drops base backups beyond the retention.
func (s *server) takeBaseBackup(ctx context.Context, svc Service) error {
	mu, _ := pitrLocks.LoadOrStore(svc.ID, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	pit, _ := pointInTime(svc)
	var out bytes.Buffer
	if err := runner.Exec(ctx, svc.Container, pit.BaseBackup(), &out, ExecOpts{User: pit.ArchiverUser()}); err != nil {
		return fmt.Errorf("base backup: %w: %s", err, lastLine(out.String()))
	}
	if _, err := s.db.Exec(ctx, `UPDATE services SET pitr_base_backup_at = now() WHERE id = $1`, svc.ID); err != nil {
		return err
	}
	if err := runner.Exec(ctx, svc.Container, pit.Retain(pitrKeep), &out, ExecOpts{User: pit.ArchiverUser()}); err != nil {
		slog.Warn("pruning old base backups", "service", svc.Name, "err", err)
	}
	return nil
}

// runPITRBackups takes each archiving database's daily base backup, outside suspended
// workspaces. It never returns.
func (s *server) runPITRBackups() {
	for range time.Tick(10 * time.Minute) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		rows, err := s.db.Query(ctx, `SELECT s.id FROM services s WHERE s.pitr AND s.status = 'ready' AND s.container <> ''
			AND (s.pitr_base_backup_at IS NULL OR s.pitr_base_backup_at < now() - $1::interval) AND `+activeServiceSQL, pitrBackupEvery.String())
		var ids []string
		if err == nil {
			var id string
			for rows.Next() {
				rows.Scan(&id)
				ids = append(ids, id)
			}
			rows.Close()
		}
		for _, id := range ids {
			svc, err := s.serviceByID(ctx, id)
			if err == nil {
				err = s.takeBaseBackup(ctx, svc)
			}
			if err != nil {
				slog.Warn("daily base backup", "service", id, "err", err)
			}
		}
		cancel()
	}
}
