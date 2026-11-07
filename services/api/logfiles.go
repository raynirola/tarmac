// Log files of deployments, database operations and job runs, under DATA_DIR/logs.
//
// Each kind has its own directory (logs/deploy, logs/op, logs/run), keyed by the
// record's ID, which for records made since is newLogID's 96 bits. Logs of older
// records, with 10-character IDs, stay where they were (logs/<id>.log and
// logs/run-<id>.log) and are still read there. A sweep deletes the logs whose record is
// gone (with its service, environment, project or workspace) and those older than
// LOG_RETENTION, except a live or unfinished deployment's, and then a workspace's
// oldest past LOG_WORKSPACE_MAX in all.

package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Kinds of log, each with its own directory under logs/.
const (
	logDeploy = "deploy" // a deployment's build and deploy
	logOp     = "op"     // a database's operation (service_ops)
	logRun    = "run"    // a job run
)

// legacyIDLen is the length of the IDs newID makes, which records with logs had
// before newLogID.
const legacyIDLen = 10

// logSweepEvery is how often old and orphaned logs, and those past their workspace's
// quota, are deleted.
const logSweepEvery = 10 * time.Minute

// logOrphanGrace keeps a log whose record isn't found for this long after it was last
// written, in case the record is still being made.
const logOrphanGrace = 10 * time.Minute

// newLogID is a random 24-character hex ID (96 bits), for records with a log file:
// long enough that a new record never meets an old record's log.
func newLogID() string {
	b := make([]byte, 12)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// logFile is where the log of kind for record id is kept under dataDir.
func logFile(dataDir, kind, id string) string {
	if len(id) == legacyIDLen {
		if kind == logRun {
			return filepath.Join(dataDir, "logs", "run-"+id+".log")
		}
		return filepath.Join(dataDir, "logs", id+".log")
	}
	return filepath.Join(dataDir, "logs", kind, id+".log")
}

// deployLogPath is where deployment id's build-and-deploy log is kept.
func (s *server) deployLogPath(id string) string { return logFile(s.dataDir, logDeploy, id) }

// opLogPath is where database operation id's log is kept.
func (s *server) opLogPath(id string) string { return logFile(s.dataDir, logOp, id) }

// runLogPath is where job run id's log is kept.
func (s *server) runLogPath(id string) string { return logFile(s.dataDir, logRun, id) }

// createLog makes path's directory and opens the log for appending.
func createLog(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
}

// logEntry is a log file found by a sweep.
type logEntry struct {
	path     string
	id       string
	modified time.Time
	size     int64
}

// logRecord says whether a log's record still exists, the workspace it's in ("" if
// that can't be told), and, for a deployment, whether its log must be kept whatever its
// age (it's live or unfinished).
type logRecord struct {
	exists, keep bool
	workspace    string
}

// keptLog is a log a sweep kept, with its record.
type keptLog struct {
	logEntry
	rec logRecord
}

// overQuota picks the logs to delete so that no workspace keeps more than quota bytes:
// each workspace keeps its newest up to quota, and those its records say to keep.
func overQuota(logs []keptLog, quota int64) []logEntry {
	byWorkspace := map[string][]keptLog{}
	for _, l := range logs {
		if l.rec.workspace != "" {
			byWorkspace[l.rec.workspace] = append(byWorkspace[l.rec.workspace], l)
		}
	}
	var out []logEntry
	for _, ws := range byWorkspace {
		slices.SortFunc(ws, func(a, b keptLog) int { return b.modified.Compare(a.modified) }) // newest first
		var used int64
		for _, l := range ws {
			if used += l.size; used > quota && !l.rec.keep {
				out = append(out, l.logEntry)
			}
		}
	}
	return out
}

// expiredLog says whether a sweep deletes log e, given its record: once the record is
// gone (after logOrphanGrace), or once it's older than retention and not kept.
func expiredLog(e logEntry, rec logRecord, now time.Time, retention time.Duration) bool {
	age := now.Sub(e.modified)
	if !rec.exists {
		return age > logOrphanGrace
	}
	return !rec.keep && retention > 0 && age > retention
}

// parseLogRetention reads LOG_RETENTION: a duration of at least a day, or 0 to keep
// logs as long as their records.
func parseLogRetention(v string) (time.Duration, error) {
	d, err := time.ParseDuration(v)
	if err == nil && d != 0 && d < 24*time.Hour {
		err = fmt.Errorf("%q is less than a day (0 keeps logs as long as their deployments)", v)
	}
	return d, err
}

// runLogSweeper deletes old and orphaned logs at start-up and then every
// logSweepEvery.
func (s *server) runLogSweeper() {
	for {
		s.sweepLogs(context.Background())
		time.Sleep(logSweepEvery)
	}
}

// sweepLogs deletes the logs expiredLog picks, in each kind's directory and among the
// older logs at the top of logs/, and then those overQuota picks of the rest.
func (s *server) sweepLogs(ctx context.Context) {
	root := filepath.Join(s.dataDir, "logs")
	var kept []keptLog
	for _, kind := range []string{logDeploy, logOp, logRun} {
		kept = append(kept, s.sweepLogEntries(ctx, kind, listLogs(filepath.Join(root, kind), ""))...)
	}
	kept = append(kept, s.sweepLogEntries(ctx, logRun, listLogs(root, "run-"))...)
	var older []logEntry // deployments' and operations' logs shared a namespace
	for _, e := range listLogs(root, "") {
		if !strings.HasPrefix(e.id, "run-") {
			older = append(older, e)
		}
	}
	kept = append(kept, s.sweepLogEntries(ctx, "", older)...)
	for _, e := range overQuota(kept, logWorkspaceMax()) {
		removeLog(e.path)
	}
}

// listLogs lists the .log files directly in dir whose names start with prefix, with
// their IDs (the name less prefix and .log).
func listLogs(dir, prefix string) []logEntry {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("listing logs", "dir", dir, "err", err)
		}
		return nil
	}
	var out []logEntry
	for _, de := range entries {
		name := de.Name()
		if !de.Type().IsRegular() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".log") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		out = append(out, logEntry{path: filepath.Join(dir, name), id: strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".log"),
			modified: info.ModTime(), size: info.Size()})
	}
	return out
}

// sweepLogEntries deletes the entries of kind ("" for an older log that may be a
// deployment's or an operation's) that expiredLog picks, looking their records up in
// batches, and returns the rest with their records.
func (s *server) sweepLogEntries(ctx context.Context, kind string, entries []logEntry) []keptLog {
	const batch = 1000
	now := time.Now()
	var kept []keptLog
	for start := 0; start < len(entries); start += batch {
		chunk := entries[start:min(start+batch, len(entries))]
		ids := make([]string, len(chunk))
		for i, e := range chunk {
			ids[i] = e.id
		}
		recs, err := s.logRecords(ctx, kind, ids)
		if err != nil {
			slog.Warn("looking up logs' records", "kind", kind, "err", err)
			return kept
		}
		for _, e := range chunk {
			if expiredLog(e, recs[e.id], now, s.logRetention) {
				removeLog(e.path)
			} else {
				kept = append(kept, keptLog{e, recs[e.id]})
			}
		}
	}
	return kept
}

// removeLog deletes the log at path, if it's there.
func removeLog(path string) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		slog.Warn("deleting a log", "path", path, "err", err)
	}
}

// logRecordsWorkspace finds a record's workspace from its service_id, for
// logRecordsQuery; "" if any step is gone.
const logRecordsWorkspace = ` LEFT JOIN services sv ON sv.id = r.service_id LEFT JOIN environments e ON e.id = sv.environment_id
	LEFT JOIN projects p ON p.id = e.project_id WHERE r.id = ANY($1)`

// logRecordsQuery finds the records of a kind of log among $1's IDs: whether each is
// kept regardless of age, and its workspace.
var logRecordsQuery = map[string]string{
	logDeploy: `SELECT r.id, r.status IN ('live', 'awaiting_approval', 'queued', 'building', 'deploying'), coalesce(p.workspace_id, '') FROM deployments r` + logRecordsWorkspace,
	logOp:     `SELECT r.id, false, coalesce(p.workspace_id, '') FROM service_ops r` + logRecordsWorkspace,
	logRun:    `SELECT r.id, false, coalesce(p.workspace_id, '') FROM job_runs r` + logRecordsWorkspace,
	"": `SELECT r.id, r.status IN ('live', 'awaiting_approval', 'queued', 'building', 'deploying'), coalesce(p.workspace_id, '') FROM deployments r` + logRecordsWorkspace + `
		UNION ALL SELECT r.id, false, coalesce(p.workspace_id, '') FROM service_ops r` + logRecordsWorkspace,
}

// logRecords looks up the records of logs of kind with ids.
func (s *server) logRecords(ctx context.Context, kind string, ids []string) (map[string]logRecord, error) {
	rows, err := s.db.Query(ctx, logRecordsQuery[kind], ids)
	if err != nil {
		return nil, err
	}
	recs := map[string]logRecord{}
	var id, ws string
	var keep bool
	_, err = pgx.ForEachRow(rows, []any{&id, &keep, &ws}, func() error {
		r := recs[id]
		recs[id] = logRecord{exists: true, keep: r.keep || keep, workspace: cmp.Or(r.workspace, ws)}
		return nil
	})
	return recs, err
}

// Which services' logs logsOf finds: those of a service, of an environment, or of a
// project, by its ID.
const (
	logsOfService     = `sv.id = $1`
	logsOfEnvironment = `sv.environment_id = $1`
	logsOfProject     = `sv.environment_id IN (SELECT id FROM environments WHERE project_id = $1)`
)

// logsOf lists the log files of the deployments, operations and runs of the services
// that services (a logsOf* condition) picks for id. Callers delete them once those
// records are deleted (removeLogFiles); the sweep catches any they miss.
func (s *server) logsOf(ctx context.Context, services, id string) []string {
	rows, err := s.db.Query(ctx, `SELECT 'deploy', d.id FROM deployments d JOIN services sv ON sv.id = d.service_id WHERE `+services+`
		UNION ALL SELECT 'op', o.id FROM service_ops o JOIN services sv ON sv.id = o.service_id WHERE `+services+`
		UNION ALL SELECT 'run', r.id FROM job_runs r JOIN services sv ON sv.id = r.service_id WHERE `+services, id)
	if err != nil {
		slog.Warn("listing logs to delete", "id", id, "err", err)
		return nil
	}
	var paths []string
	var kind, rid string
	if _, err := pgx.ForEachRow(rows, []any{&kind, &rid}, func() error {
		paths = append(paths, logFile(s.dataDir, kind, rid))
		return nil
	}); err != nil {
		slog.Warn("listing logs to delete", "id", id, "err", err)
	}
	return paths
}

// removeLogFiles deletes the log files at paths.
func removeLogFiles(paths []string) {
	for _, p := range paths {
		removeLog(p)
	}
}
