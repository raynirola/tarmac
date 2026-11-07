// Deploying a commit from GitHub, and reporting a deployment's progress back to it as a
// commit status and a GitHub Deployment. A service linked to a repository and branch
// (github_link.go) deploys on every push to it (github_webhook.go), optionally once CI
// passes (github_ci.go); pull requests get previews (github_preview.go).

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

// GitCommit is what a deployment from GitHub was built from.
type GitCommit struct {
	Repo         string `json:"repo"`
	SHA          string `json:"sha"`
	Branch       string `json:"branch,omitempty"`
	Message      string `json:"message,omitempty"` // first line
	Author       string `json:"author,omitempty"`
	PR           int    `json:"pr,omitempty"`
	Installation int64  `json:"installation"`
	Deployment   int64  `json:"github_deployment,omitempty"` // GitHub's record of it, for the "View deployment" button
}

// skipDeploy reports whether a commit message asks not to deploy it.
func skipDeploy(message string) bool {
	m := strings.ToLower(message)
	for _, marker := range []string{"[skip deploy]", "[deploy skip]", "[no deploy]", "[skip ci]", "[ci skip]"} {
		if strings.Contains(m, marker) {
			return true
		}
	}
	return false
}

// Short is the commit's abbreviated SHA.
func (c GitCommit) Short() string {
	if len(c.SHA) > 7 {
		return c.SHA[:7]
	}
	return c.SHA
}

// URL is the commit's page on GitHub.
func (c GitCommit) URL() string { return "https://github.com/" + c.Repo + "/commit/" + c.SHA }

// firstLine is s's first line, trimmed and cut to 120 characters.
func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 120 {
		s = s[:117] + "..."
	}
	return s
}

// githubEnvironment names a service's environment on GitHub, e.g. shop/production/web.
func githubEnvironment(svc Service) string {
	return fmt.Sprintf("%s/%s/%s", svc.env.project.Name, svc.env.Name, svc.Name)
}

// deployCommit builds and deploys a commit to a service. A commit isn't touched through
// an installation another workspace has, nor a private one through an installation no
// admin has confirmed (checkGitSource).
func (s *server) deployCommit(ctx context.Context, svc Service, c GitCommit, rootDir, reason string) (*Deployment, error) {
	if err := s.refuseSuspended(ctx, svc.env.project.WorkspaceID); err != nil {
		return nil, err
	}
	if err := s.checkGitSource(ctx, svc.env.project.WorkspaceID, c); err != nil {
		slog.Warn("deploying from GitHub", "service", svc.Name, "repo", c.Repo, "sha", c.Short(), "err", err)
		return nil, err
	}
	id, err := s.github.createDeployment(ctx, c.Installation, c.Repo, c.SHA, githubEnvironment(svc), firstLine(reason),
		svc.env.ExpiresAt != nil, svc.env.IsDefault)
	if err != nil {
		slog.Warn("creating a GitHub deployment; deploying without one", "repo", c.Repo, "err", err)
	}
	c.Deployment = id
	src, key, err := s.prepareSource(ctx, svc.env.project.WorkspaceID, c, rootDir)
	if err != nil {
		s.failedCommit(ctx, svc, c, err)
		return nil, err
	}
	d, err := s.startDeployment(ctx, svc, "github", "", deployPlan{Src: src, SourceKey: key, Reason: reason, Git: &c})
	if err != nil {
		os.RemoveAll(src)
		s.failedCommit(ctx, svc, c, err)
		return nil, err
	}
	return d, nil
}

// errInstallationElsewhere refuses a commit reached through a GitHub installation that
// isn't connected to the workspace deploying it.
var errInstallationElsewhere = &apiError{http.StatusForbidden, "this GitHub connection isn't part of this workspace any more; connect it again from the workspace page"}

// checkGitSource fails unless commit c may be built in workspace wsID: its installation
// is connected to wsID, and usable for its repository (checkRepoUse). It's checked
// when a commit is fetched and again when its deployment runs, which may be later.
func (s *server) checkGitSource(ctx context.Context, wsID string, c GitCommit) error {
	var bound bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM github_installations WHERE id = $1 AND workspace_id = $2)`,
		c.Installation, wsID).Scan(&bound); err != nil {
		return err
	}
	if !bound {
		return errInstallationElsewhere
	}
	return s.checkRepoUse(ctx, c.Installation, c.Repo)
}

// failedCommit reports a commit that couldn't even start deploying.
func (s *server) failedCommit(ctx context.Context, svc Service, c GitCommit, err error) {
	slog.Warn("deploying from GitHub", "service", svc.Name, "repo", c.Repo, "sha", c.Short(), "err", err)
	ctx = context.WithoutCancel(ctx)
	page := fmt.Sprintf("%s/p/%s/%s/%s", s.dashboardURL, svc.env.project.Name, svc.env.Name, svc.Name)
	msg := publicError(err) // GitHub shows it to anyone who can see the commit
	s.github.setStatus(ctx, c.Installation, c.Repo, c.SHA, "error", page, msg, statusContext(svc))
	if c.Deployment != 0 {
		s.github.deploymentStatus(ctx, c.Installation, c.Repo, c.Deployment, "error", "", page, msg)
	}
}

// statusContext names the service's commit statuses, e.g. tarmac/shop/production/web.
func statusContext(svc Service) string {
	return fmt.Sprintf("tarmac/%s/%s/%s", svc.env.project.Name, svc.env.Name, svc.Name)
}

// reportToGitHub mirrors a deployment's progress onto its commit, if it came from GitHub.
func (s *server) reportToGitHub(ctx context.Context, d Deployment, event string) {
	if s.github == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		d, err := s.getDeployment(ctx, d.ID)
		if err != nil || d.Git == nil {
			return
		}
		svc, err := s.serviceByID(ctx, d.ServiceID)
		if err != nil {
			return
		}
		logURL := s.dashboardURL + "/deployments/" + d.ID
		target, envURL := logURL, ""
		state, ghState, desc := "pending", "in_progress", ""
		switch event {
		case "deploy.started":
			desc = "building and deploying"
		case "deploy.awaiting_approval":
			ghState, desc = "queued", "waiting for approval"
			if svc.env.Protected {
				desc = svc.env.Name + " is protected: waiting for approval"
			}
		case "deploy.approved":
			desc = "approved; building and deploying"
		case "deploy.succeeded":
			state, ghState, desc = "success", "success", "deployed"
			if d.URL != "" {
				desc, target, envURL = "live at "+d.URL, d.URL, d.URL
			}
		case "deploy.failed":
			state, ghState, desc = "failure", "failure", firstLine(d.Error)
		case "deploy.superseded":
			// A newer push to the branch carries this commit too.
			state, ghState, desc = "success", "inactive", "skipped: a newer commit was deployed instead"
		case "deploy.rejected":
			state, ghState, desc = "error", "error", "rejected"
		default:
			return
		}
		g := d.Git
		if err := s.github.setStatus(ctx, g.Installation, g.Repo, g.SHA, state, target, desc, statusContext(svc)); err != nil {
			slog.Warn("reporting a commit status", "deployment", d.ID, "err", err)
		}
		if g.Deployment != 0 {
			if err := s.github.deploymentStatus(ctx, g.Installation, g.Repo, g.Deployment, ghState, envURL, logURL, desc); err != nil {
				slog.Warn("reporting a GitHub deployment status", "deployment", d.ID, "err", err)
			}
		}
	}()
}
