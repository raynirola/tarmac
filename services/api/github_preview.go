// Pull request previews. Linked services with previews on get a preview environment per
// pull request into their branch: pr-<number>, cloned from the service's environment,
// redeployed on each push to the PR, and deleted when it closes. One comment on the
// pull request lists the previews. Pull requests from forks don't get previews, since a
// preview inherits the project's variables. A preview of a protected environment gets
// its variables except the secret ones, and its deployments wait for an admin's
// approval like the protected environment's own (approvals.go). Previews made before
// that holding copies of their base's secrets lose them once, at start-up
// (dropPreviewSecrets).

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// previewTTL is how long a preview lives after the latest push to its pull request.
const previewTTL = 7 * 24 * time.Hour // refreshed by every push to the pull request

// prEvent is the part of a pull_request webhook the platform reads.
type prEvent struct {
	Action      string `json:"action"`
	Number      int    `json:"number"`
	PullRequest struct {
		Title   string `json:"title"`
		HTMLURL string `json:"html_url"`
		User    struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			SHA  string  `json:"sha"`
			Ref  string  `json:"ref"`
			Repo *ghRepo `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref  string `json:"ref"`
			Repo ghRepo `json:"repo"`
		} `json:"base"`
	} `json:"pull_request"`
	Repository   ghRepo `json:"repository"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
}

// onPullRequest deploys or deletes the previews of a pull request into a linked branch
// as it opens, gets pushed to, or closes, then updates its comment. Forks get a comment
// saying why there's no preview.
func (s *server) onPullRequest(ctx context.Context, body []byte) error {
	var ev prEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return err
	}
	pr := ev.PullRequest
	svcs, links, err := s.linkedServices(ctx, ev.Installation.ID, ev.Repository.ID, pr.Base.Ref, true)
	if err != nil || len(svcs) == 0 {
		return err
	}
	inst, repo := ev.Installation.ID, ev.Repository
	switch ev.Action {
	case "opened", "reopened", "synchronize":
		if pr.Head.Repo == nil || pr.Head.Repo.ID != repo.ID {
			if ev.Action == "opened" {
				s.prComment(ctx, inst, repo, ev.Number,
					"**tarmac**: previews aren't built for pull requests from forks, since a preview gets the project's variables.")
			}
			return nil
		}
		c := GitCommit{Repo: repo.FullName, SHA: pr.Head.SHA, Branch: pr.Head.Ref, PR: ev.Number, Installation: inst,
			Author: pr.User.Login, Message: firstLine(pr.Title)}
		for i, svc := range svcs {
			if err := s.deployPreview(ctx, svc, links[i].RootDir, repo.ID, ev.Number, c); err != nil {
				slog.Warn("pull request preview", "repo", repo.FullName, "pr", ev.Number, "service", svc.Name, "err", err)
			}
		}
	case "closed":
		for _, svc := range svcs {
			if err := s.deletePreview(ctx, svc.env, repo.ID, ev.Number); err != nil {
				slog.Warn("deleting pull request preview", "repo", repo.FullName, "pr", ev.Number, "err", err)
			}
		}
	default:
		return nil
	}
	return s.updatePRComment(ctx, inst, repo, ev.Number, ev.Action == "closed")
}

// previewFor finds or makes the pull request's preview of base, keeping it a week past
// the latest push.
func (s *server) previewFor(ctx context.Context, base Environment, repoID int64, pr int, sha string) (Environment, error) {
	expires := time.Now().Add(previewTTL)
	var envID string
	err := s.db.QueryRow(ctx, `SELECT environment_id FROM pr_previews WHERE base_env_id = $1 AND repo_id = $2 AND pr = $3`,
		base.ID, repoID, pr).Scan(&envID)
	if err == nil {
		if _, err := s.db.Exec(ctx, `UPDATE environments SET expires_at = $2 WHERE id = $1`, envID, expires); err != nil {
			return Environment{}, err
		}
		s.db.Exec(ctx, `UPDATE pr_previews SET head_sha = $2 WHERE environment_id = $1`, envID, sha)
		return s.environmentByID(ctx, base.project, envID)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Environment{}, err
	}
	name := fmt.Sprintf("pr-%d", pr)
	e, err := s.createEnvironment(ctx, base.project, name)
	if errors.Is(err, errExists) { // someone already has an environment by that name
		name += "-" + newID()[:4]
		e, err = s.createEnvironment(ctx, base.project, name)
	}
	if err != nil {
		return e, err
	}
	if _, err := s.db.Exec(ctx, `UPDATE environments SET expires_at = $2 WHERE id = $1`, e.ID, expires); err != nil {
		return e, err
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO pr_previews (environment_id, base_env_id, repo_id, pr, head_sha) VALUES ($1, $2, $3, $4, $5)`,
		e.ID, base.ID, repoID, pr, sha); err != nil {
		return e, err
	}
	if err := s.cloneEnvironmentWith(ctx, base, e, previewClone(base)); err != nil {
		return e, err
	}
	s.auditSystem(base.project.WorkspaceID, "github.preview_create", base.project.Name+"/"+name, map[string]any{"pr": pr})
	return s.environmentByID(ctx, base.project, e.ID)
}

// previewClone is what a preview copies from base: no data, and no secret variables if
// base is protected, since anyone who can push a branch can open a pull request.
func previewClone(base Environment) cloneOptions {
	return cloneOptions{secrets: !base.Protected}
}

// dropPreviewSecrets removes, once, the secret variables that previews of protected
// environments copied from them before previews stopped copying those, and redeploys
// the preview's services that had them (each redeploy waits for approval, like any in
// such a preview). Previews of unprotected environments are only marked checked. It
// runs at start-up; a preview that fails is tried again at the next.
func (s *server) dropPreviewSecrets() {
	ctx := context.Background()
	if _, err := s.db.Exec(ctx, `UPDATE pr_previews x SET secrets_checked = true FROM environments b
		WHERE b.id = x.base_env_id AND NOT b.protected AND NOT x.secrets_checked`); err != nil {
		slog.Error("checking previews for copied secrets", "err", err)
		return
	}
	rows, err := s.db.Query(ctx, `SELECT environment_id, base_env_id FROM pr_previews WHERE NOT secrets_checked`)
	if err != nil {
		slog.Error("checking previews for copied secrets", "err", err)
		return
	}
	type preview struct{ env, base string }
	previews, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (preview, error) {
		var x preview
		return x, r.Scan(&x.env, &x.base)
	})
	if err != nil {
		slog.Error("checking previews for copied secrets", "err", err)
		return
	}
	for _, x := range previews {
		if err := s.dropCopiedSecrets(ctx, x.env, x.base); err != nil {
			slog.Error("removing a protected environment's secrets from its preview", "environment", x.env, "err", err)
			continue
		}
		if _, err := s.db.Exec(ctx, `UPDATE pr_previews SET secrets_checked = true WHERE environment_id = $1`, x.env); err != nil {
			slog.Error("checking previews for copied secrets", "environment", x.env, "err", err)
		}
	}
}

// dropCopiedSecrets removes from preview environment previewID, and from its services,
// the secret variables that base environment baseID (and its service of the same name)
// has, then redeploys the preview's services that got any of them: all of them for the
// environment's own variables, otherwise those whose own variables lost some.
func (s *server) dropCopiedSecrets(ctx context.Context, previewID, baseID string) error {
	envKeys, err := s.dropSecretCopies(ctx, scopeEnvironment, baseID, previewID)
	if err != nil {
		return err
	}
	rows, err := s.db.Query(ctx, `SELECT p.id, b.id FROM services p LEFT JOIN services b ON b.environment_id = $2 AND b.slug = p.slug
		WHERE p.environment_id = $1`, previewID, baseID)
	if err != nil {
		return err
	}
	type pair struct {
		svc  string
		base *string // its namesake in the base environment, if any
	}
	pairs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pair, error) {
		var x pair
		return x, r.Scan(&x.svc, &x.base)
	})
	if err != nil {
		return err
	}
	removed := len(envKeys)
	var affected []Service
	for _, x := range pairs {
		var keys []string
		if x.base != nil {
			if keys, err = s.dropSecretCopies(ctx, scopeService, *x.base, x.svc); err != nil {
				return err
			}
		}
		removed += len(keys)
		if len(keys) == 0 && len(envKeys) == 0 {
			continue
		}
		svc, err := s.serviceByID(ctx, x.svc)
		if err != nil {
			return err
		}
		affected = append(affected, svc)
	}
	if removed == 0 {
		return nil
	}
	return s.releaseWithoutSecrets(ctx, previewID, affected, removed)
}

// releaseWithoutSecrets records that removed secret variables were taken out of preview
// environment previewID and redeploys its affected services that have something live.
func (s *server) releaseWithoutSecrets(ctx context.Context, previewID string, affected []Service, removed int) error {
	var ws, project, env string
	if err := s.db.QueryRow(ctx, `SELECT p.workspace_id, p.slug, e.slug FROM environments e JOIN projects p ON p.id = e.project_id WHERE e.id = $1`,
		previewID).Scan(&ws, &project, &env); err != nil {
		return err
	}
	s.auditSystem(ws, "github.preview_secrets_removed", project+"/"+env, map[string]any{"variables": removed})
	_, err := s.releaseAffected(withWorkspace(ctx, ws), affected, "secret variables of the protected environment it previews were removed")
	return err
}

// dropSecretCopies unsets the secret variables of scope previewID that are secret in
// scope baseID too, and returns their names.
func (s *server) dropSecretCopies(ctx context.Context, scope, baseID, previewID string) ([]string, error) {
	base, err := s.secretVariables(ctx, scope, baseID)
	if err != nil {
		return nil, err
	}
	mine, err := s.secretVariables(ctx, scope, previewID)
	if err != nil {
		return nil, err
	}
	keys := copiedSecrets(base, mine)
	if len(keys) == 0 {
		return nil, nil
	}
	return keys, s.updateVariables(ctx, scope, previewID, nil, keys)
}

// copiedSecrets lists, sorted, the secret variables of a preview that its base has as
// secrets too: the ones it copied.
func copiedSecrets(base, preview map[string]bool) []string {
	var keys []string
	for k := range preview {
		if preview[k] && base[k] {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

// environmentByID finds one of project p's environments by ID.
func (s *server) environmentByID(ctx context.Context, p Project, id string) (Environment, error) {
	var name string
	if err := s.db.QueryRow(ctx, `SELECT slug FROM environments WHERE id = $1`, id).Scan(&name); err != nil {
		return Environment{}, notFound(err)
	}
	return s.getEnvironment(ctx, p, name)
}

// deployPreview deploys the pull request's commit to svc's counterpart in its preview.
func (s *server) deployPreview(ctx context.Context, svc Service, rootDir string, repoID int64, pr int, c GitCommit) error {
	ctx = withWorkspace(ctx, svc.env.project.WorkspaceID)
	e, err := s.previewFor(ctx, svc.env, repoID, pr, c.SHA)
	if err != nil {
		return err
	}
	target, err := s.getService(ctx, e, svc.Name)
	if err != nil {
		return err
	}
	_, err = s.deployCommit(ctx, target, c, rootDir, fmt.Sprintf("pull request #%d at %s by %s: %s", pr, c.Short(), c.Author, c.Message))
	return err
}

// deletePreview deletes the pull request's preview of base, with everything in it, if
// it has one.
func (s *server) deletePreview(ctx context.Context, base Environment, repoID int64, pr int) error {
	ctx = withWorkspace(ctx, base.project.WorkspaceID)
	var envID string
	err := s.db.QueryRow(ctx, `SELECT environment_id FROM pr_previews WHERE base_env_id = $1 AND repo_id = $2 AND pr = $3`,
		base.ID, repoID, pr).Scan(&envID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	e, err := s.environmentByID(ctx, base.project, envID)
	if err != nil {
		return err
	}
	s.retireGitHubDeployments(ctx, e)
	if err := s.teardownEnvironment(ctx, e); err != nil {
		return err
	}
	if err := s.deleteEnvironmentRow(ctx, e.ID); err != nil {
		return err
	}
	s.auditSystem(base.project.WorkspaceID, "github.preview_delete", base.project.Name+"/"+e.Name, map[string]any{"pr": pr})
	return nil
}

// updatePRComment rewrites the pull request's comment to list its previews.
func (s *server) updatePRComment(ctx context.Context, inst int64, repo ghRepo, pr int, closed bool) error {
	var b strings.Builder
	b.WriteString("**tarmac previews**\n\n")
	if closed {
		b.WriteString("The pull request is closed, so its previews were deleted.\n")
		return s.prComment(ctx, inst, repo, pr, b.String())
	}
	rows, err := s.db.Query(ctx, `SELECT p.workspace_id, p.slug, e.slug FROM pr_previews x
		JOIN environments e ON e.id = x.environment_id JOIN projects p ON p.id = e.project_id
		WHERE x.repo_id = $1 AND x.pr = $2 ORDER BY p.slug, e.slug`, repo.ID, pr)
	if err != nil {
		return err
	}
	type pe struct{ ws, project, env string }
	previews, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pe, error) {
		var x pe
		return x, r.Scan(&x.ws, &x.project, &x.env)
	})
	if err != nil {
		return err
	}
	b.WriteString("| Service | URL | Environment |\n|---|---|---|\n")
	for _, x := range previews {
		ctx := withWorkspace(ctx, x.ws)
		p, err := s.getProject(ctx, x.project)
		if err != nil {
			return err
		}
		e, err := s.getEnvironment(ctx, p, x.env)
		if err != nil {
			return err
		}
		svcs, err := s.listServices(ctx, e)
		if err != nil {
			return err
		}
		for _, svc := range svcs {
			if !runsCode(svc.Type) {
				continue
			}
			link := "-"
			if svc.Type == typeApp {
				link = s.appURL(svc.Domain)
			}
			fmt.Fprintf(&b, "| %s | %s | [%s/%s](%s/p/%s/%s) |\n", svc.Name, link, x.project, x.env, s.dashboardURL, x.project, x.env)
		}
	}
	fmt.Fprintf(&b, "\nUpdated for every push; deleted when the pull request closes, or %d days after the last push. Each service's commit status shows how its deploy went.\n", int(previewTTL.Hours()/24))
	return s.prComment(ctx, inst, repo, pr, b.String())
}

// prComment writes the platform's comment on a pull request: it edits the one it made
// before, or posts one and remembers it.
func (s *server) prComment(ctx context.Context, inst int64, repo ghRepo, pr int, body string) error {
	var id int64
	s.db.QueryRow(ctx, `SELECT comment_id FROM pr_comments WHERE repo_id = $1 AND pr = $2`, repo.ID, pr).Scan(&id)
	newID, err := s.github.comment(ctx, inst, repo.FullName, pr, id, body)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO pr_comments (repo_id, pr, comment_id) VALUES ($1, $2, $3)
		ON CONFLICT (repo_id, pr) DO UPDATE SET comment_id = EXCLUDED.comment_id`, repo.ID, pr, newID)
	return err
}

// retireGitHubDeployments marks an environment's latest GitHub deployments inactive, so
// pull requests stop offering a link to a preview that's gone.
func (s *server) retireGitHubDeployments(ctx context.Context, e Environment) {
	rows, err := s.db.Query(ctx, `SELECT DISTINCT ON (d.service_id) d.git FROM deployments d JOIN services s ON s.id = d.service_id
		WHERE s.environment_id = $1 AND d.git ? 'github_deployment' ORDER BY d.service_id, d.created_at DESC`, e.ID)
	if err != nil {
		return
	}
	commits, err := pgx.CollectRows(rows, pgx.RowTo[GitCommit])
	if err != nil {
		return
	}
	for _, c := range commits {
		s.github.deploymentStatus(ctx, c.Installation, c.Repo, c.Deployment, "inactive", "", "", "preview deleted")
	}
}
