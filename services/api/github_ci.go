// Waiting for CI: a linked service with wait_for_ci holds each pushed commit until its
// check suites have finished, then deploys it if they passed and drops it if not.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// awaitCI holds a commit until its checks pass. A newer push replaces a waiting one.
func (s *server) awaitCI(ctx context.Context, svc Service, c GitCommit, reason string) error {
	if _, err := s.db.Exec(ctx, `INSERT INTO pending_commits (service_id, git, reason) VALUES ($1, $2, $3)
		ON CONFLICT (service_id) DO UPDATE SET git = EXCLUDED.git, reason = EXCLUDED.reason, created_at = now()`, svc.ID, c, reason); err != nil {
		return err
	}
	return s.github.setStatus(ctx, c.Installation, c.Repo, c.SHA, "pending",
		fmt.Sprintf("%s/p/%s/%s/%s", s.dashboardURL, svc.env.project.Name, svc.env.Name, svc.Name), "waiting for CI to pass", statusContext(svc))
}

// onCheckSuite deploys waiting commits once all their checks have finished and passed,
// and drops them if any failed.
func (s *server) onCheckSuite(ctx context.Context, body []byte) error {
	var ev struct {
		Action     string `json:"action"`
		CheckSuite struct {
			HeadSHA string `json:"head_sha"`
		} `json:"check_suite"`
		Repository   ghRepo `json:"repository"`
		Installation struct {
			ID int64 `json:"id"`
		} `json:"installation"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return err
	}
	if ev.Action != "completed" {
		return nil
	}
	return s.releaseCommit(ctx, ev.Installation.ID, ev.Repository.FullName, ev.CheckSuite.HeadSHA)
}

// releaseCommit acts on the commits waiting for CI at repo's sha once their checks are
// done: deployed if they passed, reported failed if not. While checks are still going,
// it does nothing.
func (s *server) releaseCommit(ctx context.Context, installation int64, repo, sha string) error {
	rows, err := s.db.Query(ctx, `SELECT service_id FROM pending_commits WHERE git->>'sha' = $1 AND git->>'repo' = $2 AND (git->>'installation')::bigint = $3`,
		sha, repo, installation)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(ids) == 0 {
		return err
	}
	suites, err := s.github.checkSuites(ctx, installation, repo, sha)
	if err != nil {
		return err
	}
	done, ok, summary := s.github.ciResult(suites)
	if !done {
		return nil
	}
	for _, id := range ids {
		if err := s.releasePendingCommit(ctx, id, sha, ok, summary); err != nil {
			return err
		}
	}
	return nil
}

// releasePendingCommit deploys service id's commit sha, waiting for CI, if its checks
// passed (ok), or reports it failed if not. The commit is claimed first, so a second
// check_suite event can't deploy it twice; one already claimed, or whose service was
// unlinked while it waited, is left alone.
func (s *server) releasePendingCommit(ctx context.Context, id, sha string, ok bool, summary string) error {
	var c GitCommit
	var reason string
	err := s.db.QueryRow(ctx, `DELETE FROM pending_commits WHERE service_id = $1 AND git->>'sha' = $2 RETURNING git, reason`, id, sha).Scan(&c, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	svc, err := s.serviceByID(ctx, id)
	if err != nil {
		return err
	}
	ctx = withWorkspace(ctx, svc.env.project.WorkspaceID)
	target := fmt.Sprintf("%s/%s/%s", svc.env.project.Name, svc.env.Name, svc.Name)
	if !ok {
		s.github.setStatus(ctx, c.Installation, c.Repo, c.SHA, "failure",
			fmt.Sprintf("%s/p/%s", s.dashboardURL, target), "not deployed: "+summary, statusContext(svc))
		s.auditSystem(svc.env.project.WorkspaceID, "github.ci_failed", target, map[string]any{"sha": c.Short(), "checks": summary})
		return nil
	}
	link, err := s.repoLink(ctx, svc.ID)
	if err != nil || link == nil {
		return nil // unlinked while waiting
	}
	d, err := s.deployCommit(ctx, svc, c, link.RootDir, reason+" (CI: "+summary+")")
	details := map[string]any{"repo": c.Repo, "sha": c.Short(), "checks": summary}
	if d != nil {
		details["deployment"] = d.ID
	}
	if err != nil {
		details["error"] = publicError(err)
	}
	s.auditSystem(svc.env.project.WorkspaceID, "github.push", target, details)
	return nil
}
