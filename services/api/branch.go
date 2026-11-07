// Branching databases: cloning an environment with its data (`tarmac env clone production
// qa --data`, `tarmac preview pr-42 --from staging --data`) gives each database a copy of
// its source's data as it is now, streamed from the source's dump straight into the new
// database (no detour through object storage). Engines with backups support it
// (Postgres, MySQL); others start empty, as without --data.

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
)

// branchTimeout bounds copying one database's data into its clone.
const branchTimeout = time.Hour

// copyBranchData copies a cloned database's source data into it, if it was cloned with
// data, while it still shows as provisioning. A failure leaves it empty, with the error
// on it, rather than half-made.
func (s *server) copyBranchData(ctx context.Context, dstID string) {
	var srcID *string
	if err := s.db.QueryRow(ctx, `SELECT branch_from FROM services WHERE id = $1`, dstID).Scan(&srcID); err != nil || srcID == nil {
		return
	}
	defer s.db.Exec(context.Background(), `UPDATE services SET branch_from = NULL WHERE id = $1`, dstID)
	ctx, cancel := context.WithTimeout(ctx, branchTimeout)
	defer cancel()
	dst, err := s.serviceByID(ctx, dstID)
	if err != nil {
		return
	}
	src, err := s.serviceByID(ctx, *srcID)
	if err != nil {
		s.branchProblem(dst, "its source database is gone")
		return
	}
	if _, err := backuper(src); err != nil {
		return // this engine starts empty
	}
	if src.Status != svcReady {
		s.branchProblem(dst, src.Name+" in "+src.env.Name+" was "+src.Status)
		return
	}
	s.setServiceState(ctx, dst.ID, svcProvisioning, "copying data from "+src.env.Name)
	start := time.Now()
	if err := copyData(ctx, src, dst); err != nil {
		slog.Warn("branching a database", "from", src.ID, "to", dst.ID, "err", err)
		s.branchProblem(dst, "couldn't copy it from "+src.env.Name)
		return
	}
	slog.Info("branched a database", "service", dst.Name, "from", src.env.Name, "in", time.Since(start).Round(time.Millisecond))
	s.auditSystem(dst.env.project.WorkspaceID, "database.branch", dst.env.project.Name+"/"+dst.env.Name+"/"+dst.Name,
		map[string]any{"from": src.env.Name})
}

// branchProblem notes, on the database, why its data wasn't copied. Provisioning goes on
// to mark it ready (empty), keeping the message.
func (s *server) branchProblem(dst Service, why string) {
	s.branchErrors.Store(dst.ID, "data not copied: "+why)
}

// copyData pipes src's dump into dst's restore, each run in its database's container on
// its own node.
func copyData(ctx context.Context, src, dst Service) error {
	sb, err := backuper(src)
	if err != nil {
		return err
	}
	db, err := backuper(dst)
	if err != nil {
		return err
	}
	dump := runner.ExecCommand(withNode(ctx, fleet.nodeOf(src.Container)), src.Container, sb.BackupCommand(src.Credentials), ExecOpts{})
	restore := runner.ExecCommand(withNode(ctx, fleet.nodeOf(dst.Container)), dst.Container, db.RestoreCommand(dst.Credentials), ExecOpts{Stdin: true})
	out, err := dump.StdoutPipe()
	if err != nil {
		return err
	}
	var dumpErr, restoreErr bytes.Buffer
	dump.Stderr, restore.Stdin, restore.Stdout, restore.Stderr = &dumpErr, out, io.Discard, &restoreErr
	if err := dump.Start(); err != nil {
		return err
	}
	rerr := restore.Run()
	if rerr != nil {
		dump.Process.Kill()
	}
	derr := dump.Wait()
	switch {
	case derr != nil && rerr == nil:
		return fmt.Errorf("dumping %s: %w: %s", src.Name, derr, lastLine(dumpErr.String()))
	case rerr != nil:
		return errors.Join(fmt.Errorf("restoring: %w: %s", rerr, lastLine(strings.TrimSpace(restoreErr.String()+dumpErr.String()))))
	}
	return nil
}
