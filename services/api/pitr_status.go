// Point-in-time restore's status: whether it's on, the window a database can be restored
// to (from its oldest base backup to the last log shipped), and how archiving is going.

package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// PITRStatus is a database's point-in-time restore state and restorable window.
type PITRStatus struct {
	Enabled      bool         `json:"enabled"`
	Since        *time.Time   `json:"since,omitempty"`
	Earliest     *time.Time   `json:"earliest,omitempty"` // the first moment that can be restored
	Latest       *time.Time   `json:"latest,omitempty"`   // the last log shipped
	Archived     int          `json:"archived"`
	Failed       int          `json:"failed"`
	BaseBackups  []BaseBackup `json:"base_backups,omitempty"`
	LastBaseAt   *time.Time   `json:"last_base_backup_at,omitempty"`
	Provisioning bool         `json:"provisioning,omitempty"`
}

// pitrStatus reads svc's point-in-time restore state: from the archive's base backups
// and, while it's running, the archiver's counters. Off, it's only what's on svc.
func (s *server) pitrStatus(ctx context.Context, svc Service) (PITRStatus, error) {
	st := PITRStatus{Enabled: svc.PITR, Since: svc.PITRSince, LastBaseAt: svc.PITRBaseBackupAt, Provisioning: svc.Status == svcProvisioning}
	pit, ok := pointInTime(svc)
	if !ok || !svc.PITR {
		return st, nil
	}
	archive, err := s.archiveEnv(ctx, svc)
	if err != nil {
		return st, err
	}
	if st.BaseBackups, err = s.baseBackups(ctx, svc, archive); err != nil {
		return st, err
	}
	if len(st.BaseBackups) > 0 {
		st.Earliest = &st.BaseBackups[0].Finished
	}
	if svc.Status == svcReady && svc.Container != "" {
		out, err := runner.ExecOutput(ctx, svc.Container, pit.ArchiverStatus(svc.Credentials))
		if err == nil {
			var last string
			fmt.Sscanf(strings.ReplaceAll(out, "|", " "), "%d %d %s", &st.Archived, &st.Failed, &last)
			if t, err := time.Parse(time.RFC3339Nano, last); err == nil {
				st.Latest = &t
			}
		}
	}
	return st, nil
}

// handlePITR returns the database's PITRStatus.
func (s *server) handlePITR(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var st PITRStatus
	if err == nil {
		st, err = s.pitrStatus(r.Context(), svc)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}
