package main

// Scheduled jobs. A cron service's live deployment is an image and a config snapshot;
// the scheduler runs it to completion on the service's schedule (UTC), and anyone can
// run it now. Each execution is a job run with its own log. Runs never overlap.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/robfig/cron/v3"
)

const runTimeout = time.Hour

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

func checkSchedule(expr string) error {
	if _, err := cronParser.Parse(expr); err != nil {
		return badRequestf("invalid schedule %q: %v (five fields, minute hour day month weekday, in UTC; or @hourly, @daily, ...)", expr, err)
	}
	return nil
}

func nextRun(expr string, after time.Time) *time.Time {
	sched, err := cronParser.Parse(expr)
	if err != nil {
		return nil
	}
	t := sched.Next(after)
	return &t
}

// --- store

const runCols = `r.id, r.service_id, r.deployment_id, r.trigger, r.status, r.exit_code, r.error, r.started_at, r.finished_at,
	s.slug, e.slug, p.slug, p.workspace_id`

const runFrom = ` FROM job_runs r JOIN services s ON s.id = r.service_id
	JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id`

func scanRun(row pgx.Row) (Run, error) {
	var r Run
	err := row.Scan(&r.ID, &r.ServiceID, &r.DeploymentID, &r.Trigger, &r.Status, &r.ExitCode, &r.Error, &r.StartedAt,
		&r.FinishedAt, &r.Service, &r.Environment, &r.Project, &r.WorkspaceID)
	return r, notFound(err)
}

// getRun finds a run by ID; other workspaces' are not found.
func (s *server) getRun(ctx context.Context, id string) (Run, error) {
	r, err := scanRun(s.db.QueryRow(ctx, `SELECT `+runCols+runFrom+` WHERE r.id = $1`, id))
	if err == nil {
		err = visible(ctx, r.WorkspaceID)
	}
	return r, err
}

func (s *server) listRuns(ctx context.Context, serviceID string, limit int) ([]Run, error) {
	rows, err := s.db.Query(ctx, `SELECT `+runCols+runFrom+` WHERE r.service_id = $1 ORDER BY r.started_at DESC LIMIT $2`, serviceID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Run, error) { return scanRun(row) })
}

// insertRun records a run unless one of the service's runs is still going (errExists).
func (s *server) insertRun(ctx context.Context, id, serviceID, deploymentID, trigger string) error {
	tag, err := s.db.Exec(ctx,
		`INSERT INTO job_runs (id, service_id, deployment_id, trigger, status)
		 SELECT $1, $2, $3, $4, 'running'
		 WHERE NOT EXISTS (SELECT 1 FROM job_runs WHERE service_id = $2 AND status = 'running')`,
		id, serviceID, deploymentID, trigger)
	if err == nil && tag.RowsAffected() == 0 {
		err = errExists
	}
	return err
}

func (s *server) finishRun(ctx context.Context, id, status string, exitCode *int, errMsg string) error {
	_, err := s.db.Exec(ctx,
		`UPDATE job_runs SET status = $2, exit_code = $3, error = $4, finished_at = now() WHERE id = $1`, id, status, exitCode, errMsg)
	return err
}

func (s *server) failInterruptedRuns(ctx context.Context) error {
	_, err := s.db.Exec(ctx,
		`UPDATE job_runs SET status = 'failed', error = 'interrupted: the API restarted mid-run', finished_at = now()
		 WHERE status = 'running'`)
	return err
}

// scheduledJobIDs returns the cron services that have a schedule and something live to run.
func (s *server) scheduledJobIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT s.id FROM services s WHERE s.type = 'cron' AND s.schedule <> ''
		 AND EXISTS (SELECT 1 FROM deployments d WHERE d.service_id = s.id AND d.status = 'live')`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// --- scheduling and running

// runScheduler starts the jobs due at the top of each minute. Schedules are UTC.
func (s *server) runScheduler() {
	for {
		at := time.Now().UTC().Truncate(time.Minute).Add(time.Minute)
		time.Sleep(time.Until(at))
		s.startDueJobs(context.Background(), at)
		s.startDueBackups(context.Background(), at)
	}
}

func (s *server) startDueJobs(ctx context.Context, at time.Time) {
	ids, err := s.scheduledJobIDs(ctx)
	if err != nil {
		slog.Error("listing scheduled jobs", "err", err)
		return
	}
	for _, id := range ids {
		svc, err := s.serviceByID(ctx, id)
		if err != nil {
			slog.Error("loading scheduled job", "service", id, "err", err)
			continue
		}
		if next := nextRun(svc.Schedule, at.Add(-time.Second)); next == nil || !next.Equal(at) {
			continue
		}
		var ae *apiError
		if _, err := s.startRun(ctx, svc, "schedule"); errors.As(err, &ae) && ae.status == http.StatusConflict {
			slog.Warn("skipping scheduled run", "service", id, "reason", ae.msg)
		} else if err != nil {
			slog.Error("starting scheduled run", "service", id, "err", err)
		}
	}
}

// startRun runs a job's live deployment once, in the background.
func (s *server) startRun(ctx context.Context, svc Service, trigger string) (Run, error) {
	if svc.Type != typeCron {
		return Run{}, badRequestf("%s is a %s; only scheduled jobs (cron services) have runs", svc.Name, svc.Type)
	}
	live, err := s.liveDeployment(ctx, svc.ID)
	if errors.Is(err, errNotFound) {
		return Run{}, conflictf("%s isn't deployed yet; deploy it first", svc.Name)
	}
	if err != nil {
		return Run{}, err
	}
	id := newID()
	if err := s.insertRun(ctx, id, svc.ID, live.ID, trigger); errors.Is(err, errExists) {
		return Run{}, conflictf("%s's previous run is still going; runs don't overlap", svc.Name)
	} else if err != nil {
		return Run{}, err
	}
	run, err := s.getRun(ctx, id)
	if err != nil {
		return run, err
	}
	go s.executeRun(run, svc, live)
	return run, nil
}

func (s *server) runLogPath(id string) string {
	return filepath.Join(s.dataDir, "logs", "run-"+id+".log")
}

func (s *server) executeRun(run Run, svc Service, d Deployment) {
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()
	bg := context.WithoutCancel(ctx)

	status, errMsg := runSucceeded, ""
	var exitCode *int
	f, err := os.OpenFile(s.runLogPath(run.ID), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err == nil {
		defer f.Close()
		err = s.runJob(ctx, run, svc, d, deployLog{s.liveLog(f, runLogSubject(run.ID))})
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code := exit.ExitCode()
			exitCode = &code
		} else if err == nil {
			zero := 0
			exitCode = &zero
		}
	}
	if err != nil {
		status, errMsg = runFailed, err.Error()
		if ctx.Err() != nil {
			errMsg = fmt.Sprintf("timed out after %s", runTimeout)
		}
	}
	if f != nil {
		deployLog{s.liveLog(f, runLogSubject(run.ID))}.step("run %s: %s", status, orNone(errMsg))
	}
	if err := s.finishRun(bg, run.ID, status, exitCode, errMsg); err != nil {
		slog.Error("recording run result", "run", run.ID, "err", err)
	}
	if status == runFailed {
		s.emit(s.serviceEvent(svc, "job.failed", fmt.Sprintf("run %s (%s) failed: %s", run.ID, run.Trigger, errMsg), "/runs/"+run.ID,
			map[string]any{"run": run.ID, "trigger": run.Trigger, "exit_code": exitCode, "error": errMsg}))
	}
}

func orNone(s string) string {
	if s == "" {
		return "exit code 0"
	}
	return s
}

// runJob runs the deployment's image to completion with its snapshot config.
func (s *server) runJob(ctx context.Context, run Run, svc Service, d Deployment, log deployLog) error {
	envFile, cleanup, err := writeEnvFile(d.Config.Variables)
	if err != nil {
		return err
	}
	defer cleanup()
	placement, err := s.placeReplicas(ctx, svc, 1)
	if err != nil {
		return err
	}
	ctx = withNode(ctx, placement[0])
	vols, err := s.prepareVolumes(ctx, svc)
	if err != nil {
		return err
	}
	if err := ensureEnvNetwork(ctx, svc.env); err != nil {
		return err
	}
	if err := ensureImage(ctx, placement[0], d.Image, log); err != nil {
		return err
	}
	s.db.Exec(ctx, `UPDATE job_runs SET node_id = $2 WHERE id = $1`, run.ID, placement[0].ID)
	name := "neo-" + svc.ID + "-run-" + run.ID
	args := append([]string{"run", "--rm", "--name", name, "--memory", "512m", "--cpus", "1"},
		containerArgs(svc, envFile, vols, "neo.run="+run.ID)...)
	cmd := []string{d.Image}
	what := "the image's default command"
	if d.Config.StartCommand != "" {
		args = append(args, "--entrypoint", "/bin/sh")
		cmd = append(cmd, "-c", d.Config.StartCommand)
		what = d.Config.StartCommand
	}
	log.step("running %s (deployment %s, %s trigger)", what, d.ID, run.Trigger)
	err = docker(ctx, log, append(args, cmd...)...)
	if ctx.Err() != nil {
		docker(context.WithoutCancel(ctx), io.Discard, "rm", "-f", name)
	}
	return err
}

// --- handlers

func (s *server) handleStartRun(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var run Run
	if err == nil {
		run, err = s.startRun(context.WithoutCancel(r.Context()), svc, "manual")
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, run)
}

func (s *server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var runs []Run
	if err == nil {
		runs, err = s.listRuns(r.Context(), svc.ID, 50)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, runs)
}

func (s *server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.getRun(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		err = notFoundf("no run %s", r.PathValue("id"))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// handleRunLogs works like handleDeploymentLogs: status first, then the log from ?offset=.
func (s *server) handleRunLogs(w http.ResponseWriter, r *http.Request) {
	run, err := s.getRun(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		err = notFoundf("no run %s", r.PathValue("id"))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	chunk, err := readFrom(s.runLogPath(run.ID), offset)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Run-Status", run.Status)
	w.Header().Set("X-Next-Offset", strconv.FormatInt(offset+int64(len(chunk)), 10))
	w.Write(chunk)
}
