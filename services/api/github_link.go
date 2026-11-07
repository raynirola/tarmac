// Linking services to GitHub repositories: which repositories a workspace can deploy
// from, linking a service to a repository's branch (and deploying its latest commit),
// deploying a given ref, and unlinking. Deploying a commit is in github_deploy.go.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// RepoLink is a service's repository and branch.
type RepoLink struct {
	Repo         string    `json:"repo"`
	Branch       string    `json:"branch"`
	RootDir      string    `json:"root_dir,omitempty"`
	Previews     bool      `json:"previews"`
	WaitForCI    bool      `json:"wait_for_ci"`
	Installation int64     `json:"installation"`
	CreatedAt    time.Time `json:"created_at"`
	repoID       int64
}

// repoLink is the service's repository link, or nil if it has none.
func (s *server) repoLink(ctx context.Context, serviceID string) (*RepoLink, error) {
	var l RepoLink
	err := s.db.QueryRow(ctx, `SELECT repo, branch, root_dir, previews, wait_for_ci, installation_id, created_at, repo_id FROM service_repos WHERE service_id = $1`,
		serviceID).Scan(&l.Repo, &l.Branch, &l.RootDir, &l.Previews, &l.WaitForCI, &l.Installation, &l.CreatedAt, &l.repoID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &l, err
}

// Repo is a repository a workspace can deploy from.
type Repo struct {
	ghRepo
	Installation int64 `json:"installation"`
}

// workspaceRepos lists the repositories the workspace's installations can read; only
// the public ones of an installation no admin has confirmed (usableRepos). An
// installation whose repositories can't be listed is logged and skipped.
func (s *server) workspaceRepos(ctx context.Context, wsID string) ([]Repo, error) {
	ins, err := s.installations(ctx, wsID)
	if err != nil {
		return nil, err
	}
	var out []Repo
	for _, in := range ins {
		repos, err := s.github.repos(ctx, in.ID)
		if err != nil {
			slog.Warn("listing an installation's repositories", "installation", in.ID, "err", err)
			continue
		}
		for _, r := range usableRepos(repos, in.Confirmed) {
			out = append(out, Repo{r, in.ID})
		}
	}
	return out, nil
}

// linkRequest is what linking a service to a repository asks for.
type linkRequest struct {
	Repo      string `json:"repo"`        // owner/name
	Branch    string `json:"branch"`      // default: the repository's default branch
	Dir       string `json:"dir"`         // build from this subdirectory
	Previews  bool   `json:"previews"`    // pull requests into the branch get preview environments
	WaitForCI bool   `json:"wait_for_ci"` // pushes deploy once the commit's checks pass
	Deploy    *bool  `json:"deploy"`      // deploy the branch's latest commit now (default true)
}

// linkRepo links a service to a repository branch, replacing any link it had, and
// deploys the branch's latest commit unless req says not to. If linking succeeds but
// the deploy can't start, it returns the link with the error.
func (s *server) linkRepo(ctx context.Context, svc Service, req linkRequest) (*RepoLink, *Deployment, error) {
	if err := s.checkRepoLinkable(svc); err != nil {
		return nil, nil, err
	}
	full := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(req.Repo), "https://github.com/"), ".git")
	if strings.Count(full, "/") != 1 || strings.ContainsAny(full, " ?#") {
		return nil, nil, badRequestf("name the repository as owner/name")
	}
	dir, err := cleanRootDir(req.Dir)
	if err != nil {
		return nil, nil, err
	}
	repo, inst, err := s.findLinkableRepo(ctx, svc.env.project.WorkspaceID, full)
	if err != nil {
		return nil, nil, err
	}
	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		branch = repo.DefaultBranch
	}
	head, err := s.github.commit(ctx, inst, repo.FullName, branch)
	if isGitHubStatus(err, http.StatusNotFound) || isGitHubStatus(err, http.StatusUnprocessableEntity) {
		return nil, nil, notFoundf("%s has no branch %s", repo.FullName, branch)
	}
	if err != nil {
		return nil, nil, err
	}
	if err := s.saveRepoLink(ctx, svc.ID, inst, repo, branch, dir, req); err != nil {
		return nil, nil, err
	}
	link, err := s.repoLink(ctx, svc.ID)
	if err != nil || (req.Deploy != nil && !*req.Deploy) {
		return link, nil, err
	}
	c := commitOf(head, repo.FullName, branch, inst)
	d, err := s.deployCommit(ctx, svc, c, dir, fmt.Sprintf("linked to %s: deploying %s on %s: %s", repo.FullName, c.Short(), branch, c.Message))
	return link, d, err
}

// checkRepoLinkable fails unless GitHub is configured and svc may deploy from a
// repository: it runs code, and isn't in a pull request preview.
func (s *server) checkRepoLinkable(svc Service) error {
	if s.github == nil {
		return notFoundf("GitHub isn't available")
	}
	if !runsCode(svc.Type) {
		return badRequestf("%s is a %s; only apps, workers and scheduled jobs deploy from a repository", svc.Name, svc.Type)
	}
	if strings.HasPrefix(svc.env.Name, "pr-") && svc.env.ExpiresAt != nil {
		return badRequestf("%s is a pull request preview; link the environment it was made from", svc.env.Name)
	}
	return nil
}

// findLinkableRepo finds repository full (owner/name) through the first of the
// workspace's installations that can see it and may use it (repoUsable), and returns
// it with that installation.
func (s *server) findLinkableRepo(ctx context.Context, wsID, full string) (ghRepo, int64, error) {
	ins, err := s.installations(ctx, wsID)
	if err != nil {
		return ghRepo{}, 0, err
	}
	if len(ins) == 0 {
		return ghRepo{}, 0, conflictf("connect GitHub to this workspace first: %s/github/install", s.dashboardURL)
	}
	var refused error // the repository is private, seen only through unconfirmed installations
	for _, in := range ins {
		repo, err := s.github.repo(ctx, in.ID, full)
		if err != nil {
			continue
		}
		if refused = repoUsable(in.Confirmed, repo); refused == nil {
			return repo, in.ID, nil
		}
	}
	if refused != nil {
		return ghRepo{}, 0, refused
	}
	return ghRepo{}, 0, notFoundf("none of this workspace's GitHub installations can see %s; add it to the app's repositories on GitHub", full)
}

// saveRepoLink links service serviceID to repo's branch, through installation inst,
// replacing any link it had.
func (s *server) saveRepoLink(ctx context.Context, serviceID string, inst int64, repo ghRepo, branch, dir string, req linkRequest) error {
	_, err := s.db.Exec(ctx, `INSERT INTO service_repos (service_id, installation_id, repo, repo_id, branch, root_dir, previews, wait_for_ci)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT (service_id) DO UPDATE SET installation_id = EXCLUDED.installation_id,
		repo = EXCLUDED.repo, repo_id = EXCLUDED.repo_id, branch = EXCLUDED.branch, root_dir = EXCLUDED.root_dir, previews = EXCLUDED.previews,
		wait_for_ci = EXCLUDED.wait_for_ci`,
		serviceID, inst, repo.FullName, repo.ID, branch, dir, req.Previews, req.WaitForCI)
	return err
}

// commitOf is the GitCommit for head, a commit of repo read through installation inst.
// Its author is the GitHub login if the commit has one, else the git author's name.
func commitOf(head ghCommit, repo, branch string, inst int64) GitCommit {
	author := head.Commit.Author.Name
	if head.Author != nil && head.Author.Login != "" {
		author = head.Author.Login
	}
	return GitCommit{Repo: repo, SHA: head.SHA, Branch: branch, Message: firstLine(head.Commit.Message), Author: author, Installation: inst}
}

// deployRef deploys a branch, tag or commit of the service's repository now, e.g. to
// go back to an older commit, or to deploy without pushing.
func (s *server) deployRef(ctx context.Context, svc Service, ref string) (*Deployment, error) {
	link, err := s.repoLink(ctx, svc.ID)
	if err != nil {
		return nil, err
	}
	if link == nil {
		return nil, conflictf("%s isn't linked to a repository; tarmac github link owner/repo first", svc.Name)
	}
	if ref = strings.TrimSpace(ref); ref == "" {
		ref = link.Branch
	}
	if err := s.checkGitSource(ctx, svc.env.project.WorkspaceID, GitCommit{Repo: link.Repo, Installation: link.Installation}); err != nil {
		return nil, err
	}
	head, err := s.github.commit(ctx, link.Installation, link.Repo, ref)
	if isGitHubStatus(err, http.StatusNotFound) || isGitHubStatus(err, http.StatusUnprocessableEntity) {
		return nil, notFoundf("%s has no branch, tag or commit %s", link.Repo, ref)
	}
	if err != nil {
		return nil, err
	}
	branch := ""
	if ref == link.Branch {
		branch = ref
	}
	c := commitOf(head, link.Repo, branch, link.Installation)
	return s.deployCommit(ctx, svc, c, link.RootDir, fmt.Sprintf("deploying %s of %s by request (%s): %s", c.Short(), link.Repo, ref, c.Message))
}

// handleDeployRef deploys {"ref"?} (default: the linked branch's latest commit).
func (s *server) handleDeployRef(w http.ResponseWriter, r *http.Request) {
	var req struct{ Ref string }
	if r.ContentLength > 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, err)
			return
		}
	}
	svc, err := s.pathService(r)
	var d *Deployment
	if err == nil {
		d, err = s.deployRef(context.WithoutCancel(r.Context()), svc, req.Ref)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	auditNote(r.Context(), "ref", req.Ref)
	writeJSON(w, http.StatusCreated, d)
}

// unlinkRepo removes the service's repository link; not found if it has none.
func (s *server) unlinkRepo(ctx context.Context, svc Service) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM service_repos WHERE service_id = $1`, svc.ID)
	if err == nil && tag.RowsAffected() == 0 {
		err = notFoundf("%s isn't linked to a repository", svc.Name)
	}
	return err
}

// handleGitHub describes the workspace's GitHub connection.
func (s *server) handleGitHub(w http.ResponseWriter, r *http.Request) {
	if s.github == nil {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false})
		return
	}
	ins, err := s.installations(r.Context(), wsFrom(r.Context()))
	if err != nil {
		writeErr(w, err)
		return
	}
	links, err := s.workspaceLinks(r.Context(), wsFrom(r.Context()))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"configured": true, "app": s.github.slug, "connect_url": s.dashboardURL + "/github/install",
		"installations": ins, "links": links})
}

// ServiceRepo is a service's repository link, with where the service is.
type ServiceRepo struct {
	Project     string `json:"project"`
	Environment string `json:"environment"`
	Service     string `json:"service"`
	RepoLink
}

// workspaceLinks lists the repository links of the workspace's services.
func (s *server) workspaceLinks(ctx context.Context, wsID string) ([]ServiceRepo, error) {
	rows, err := s.db.Query(ctx, `SELECT p.slug, e.slug, s.slug, sr.repo, sr.branch, sr.root_dir, sr.previews, sr.installation_id, sr.created_at
		FROM service_repos sr JOIN services s ON s.id = sr.service_id JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id
		WHERE p.workspace_id = $1 ORDER BY p.slug, e.slug, s.slug`, wsID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ServiceRepo, error) {
		var x ServiceRepo
		return x, row.Scan(&x.Project, &x.Environment, &x.Service, &x.Repo, &x.Branch, &x.RootDir, &x.Previews, &x.Installation, &x.CreatedAt)
	})
}

// handleGitHubRepos lists the repositories the workspace can deploy from.
func (s *server) handleGitHubRepos(w http.ResponseWriter, r *http.Request) {
	if s.github == nil {
		writeErr(w, notFoundf("GitHub isn't available"))
		return
	}
	repos, err := s.workspaceRepos(r.Context(), wsFrom(r.Context()))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, repos)
}

// handleLinkRepo links the service to {"repo", "branch"?, "dir"?, "previews"?, "deploy"?}.
func (s *server) handleLinkRepo(w http.ResponseWriter, r *http.Request) {
	var req linkRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathOrNewService(r, "linking can create apps and workers; create scheduled jobs first")
	if err != nil {
		writeErr(w, err)
		return
	}
	link, d, err := s.linkRepo(context.WithoutCancel(r.Context()), svc, req)
	if link != nil {
		auditNote(r.Context(), "repo", link.Repo)
		auditNote(r.Context(), "branch", link.Branch)
	}
	if err != nil && link == nil {
		writeErr(w, err)
		return
	}
	resp := map[string]any{"github": link, "deployment": d}
	if err != nil {
		resp["error"] = publicError(err)
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleUnlinkRepo removes the service's repository link.
func (s *server) handleUnlinkRepo(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err == nil {
		err = s.unlinkRepo(r.Context(), svc)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
