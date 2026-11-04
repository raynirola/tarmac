package main

// Deploying from GitHub. A service linked to a repository and branch deploys on every
// push to it, reporting a commit status back. Linked services with previews on get a
// preview environment per pull request into that branch: pr-<number>, cloned from the
// service's environment, redeployed on each push to the PR, and deleted when it closes.
// One comment on the pull request lists the previews. Pull requests from forks don't get
// previews, since a preview inherits the project's variables.

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	previewTTL      = 7 * 24 * time.Hour // refreshed by every push to the pull request
	webhookMaxBytes = 25 << 20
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
}

func (c GitCommit) Short() string {
	if len(c.SHA) > 7 {
		return c.SHA[:7]
	}
	return c.SHA
}

func (c GitCommit) URL() string { return "https://github.com/" + c.Repo + "/commit/" + c.SHA }

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 120 {
		s = s[:117] + "..."
	}
	return s
}

// RepoLink is a service's repository and branch.
type RepoLink struct {
	Repo         string    `json:"repo"`
	Branch       string    `json:"branch"`
	RootDir      string    `json:"root_dir,omitempty"`
	Previews     bool      `json:"previews"`
	Installation int64     `json:"installation"`
	CreatedAt    time.Time `json:"created_at"`
	repoID       int64
}

func (s *server) repoLink(ctx context.Context, serviceID string) (*RepoLink, error) {
	var l RepoLink
	err := s.db.QueryRow(ctx, `SELECT repo, branch, root_dir, previews, installation_id, created_at, repo_id FROM service_repos WHERE service_id = $1`,
		serviceID).Scan(&l.Repo, &l.Branch, &l.RootDir, &l.Previews, &l.Installation, &l.CreatedAt, &l.repoID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &l, err
}

// --- source

// prepareSource downloads a commit, keeps it as the deployment's source archive and
// unpacks rootDir of it for the build. It returns the build directory and archive key.
func (s *server) prepareSource(ctx context.Context, c GitCommit, rootDir string) (src, key string, err error) {
	builds := filepath.Join(s.dataDir, "builds")
	download := filepath.Join(builds, "github-"+newID()+".tar.gz")
	defer os.Remove(download)
	if err := s.github.tarball(ctx, c.Installation, c.Repo, c.SHA, download); err != nil {
		return "", "", fmt.Errorf("downloading %s at %s: %w", c.Repo, c.Short(), err)
	}
	tmp := filepath.Join(builds, "github-"+newID())
	defer os.RemoveAll(tmp)
	if err := extractArchive(download, tmp); err != nil {
		return "", "", fmt.Errorf("unpacking %s: %w", c.Repo, err)
	}
	// GitHub's tarballs hold one directory, owner-repo-sha/.
	entries, err := os.ReadDir(tmp)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		return "", "", fmt.Errorf("unexpected tarball layout from GitHub")
	}
	dir := filepath.Join(tmp, entries[0].Name())
	if rootDir != "" {
		dir = filepath.Join(dir, filepath.FromSlash(rootDir)) // rootDir is checked by cleanRootDir
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			return "", "", fmt.Errorf("%s has no directory %s at %s", c.Repo, rootDir, c.Short())
		}
	}
	archive := filepath.Join(builds, "source-"+newID()+".tar.gz")
	defer os.Remove(archive)
	if err := archiveDir(dir, archive); err != nil {
		return "", "", err
	}
	src = filepath.Join(builds, newID())
	if err := os.Rename(dir, src); err != nil {
		return "", "", err
	}
	key = "sources/" + newID() + ".tar.gz"
	if _, err := s.store.putFile(ctx, sourcesBucket, key, archive); err != nil {
		slog.Warn("keeping source archive; this deployment can't be rebuilt or promoted", "err", err)
		key = ""
	}
	return src, key, nil
}

// cleanRootDir validates a subdirectory to build from: relative, inside the repository.
func cleanRootDir(dir string) (string, error) {
	dir = strings.Trim(strings.TrimSpace(dir), "/")
	if dir == "" || dir == "." {
		return "", nil
	}
	clean := path.Clean(dir)
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(dir, "\\") {
		return "", badRequestf("the directory must be inside the repository, e.g. apps/web")
	}
	return clean, nil
}

// archiveDir writes dir as a gzipped tarball with paths relative to it, the format
// uploads use, so the deployment can be rebuilt and promoted. Symlinks are skipped, as
// the extractor skips them.
func archiveDir(dir, dst string) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			return nil
		}
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		h.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			h.Name += "/"
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		_, err = io.Copy(tw, in)
		return errors.Join(err, in.Close())
	})
	return errors.Join(err, tw.Close(), gz.Close(), f.Close())
}

// deployCommit builds and deploys a commit to a service.
func (s *server) deployCommit(ctx context.Context, svc Service, c GitCommit, rootDir, reason string) (*Deployment, error) {
	src, key, err := s.prepareSource(ctx, c, rootDir)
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

// failedCommit reports a commit that couldn't even start deploying.
func (s *server) failedCommit(ctx context.Context, svc Service, c GitCommit, err error) {
	slog.Warn("deploying from GitHub", "service", svc.Name, "repo", c.Repo, "sha", c.Short(), "err", err)
	s.github.setStatus(context.WithoutCancel(ctx), c.Installation, c.Repo, c.SHA, "error",
		fmt.Sprintf("%s/p/%s/%s/%s", s.dashboardURL, svc.env.project.Name, svc.env.Name, svc.Name), err.Error(), statusContext(svc))
}

func statusContext(svc Service) string {
	return fmt.Sprintf("neocloud/%s/%s/%s", svc.env.project.Name, svc.env.Name, svc.Name)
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
		target := s.dashboardURL + "/deployments/" + d.ID
		state, desc := "pending", ""
		switch event {
		case "deploy.started":
			desc = "building and deploying"
		case "deploy.awaiting_approval":
			desc = svc.env.Name + " is protected: waiting for approval"
		case "deploy.approved":
			desc = "approved; building and deploying"
		case "deploy.succeeded":
			state, desc = "success", "deployed"
			if d.URL != "" {
				state, desc, target = "success", "live at "+d.URL, d.URL
			}
		case "deploy.failed":
			state, desc = "failure", firstLine(d.Error)
		case "deploy.rejected":
			state, desc = "error", "rejected"
		default:
			return
		}
		if err := s.github.setStatus(ctx, d.Git.Installation, d.Git.Repo, d.Git.SHA, state, target, desc, statusContext(svc)); err != nil {
			slog.Warn("reporting a commit status", "deployment", d.ID, "err", err)
		}
	}()
}

// --- webhooks

func validSignature(secret string, body []byte, header string) bool {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(header))
}

// handleGitHubWebhook takes GitHub's webhook deliveries. They're verified against the
// webhook secret, acted on once each, and handled in the background (GitHub wants an
// answer within 10 seconds).
func (s *server) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	if s.github == nil {
		writeErr(w, notFoundf("GitHub isn't configured"))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, webhookMaxBytes))
	if err != nil {
		writeErr(w, badRequestf("reading the delivery: %v", err))
		return
	}
	if !validSignature(s.github.webhookSecret, body, r.Header.Get("X-Hub-Signature-256")) {
		writeErr(w, &apiError{http.StatusUnauthorized, "bad signature"})
		return
	}
	event, delivery := r.Header.Get("X-GitHub-Event"), r.Header.Get("X-GitHub-Delivery")
	if delivery != "" {
		tag, err := s.db.Exec(r.Context(), `INSERT INTO github_deliveries (id, event) VALUES ($1, $2) ON CONFLICT DO NOTHING`, delivery, event)
		if err != nil {
			writeErr(w, err)
			return
		}
		if tag.RowsAffected() == 0 {
			writeJSON(w, http.StatusOK, map[string]string{"status": "already handled"})
			return
		}
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		var err error
		switch event {
		case "push":
			err = s.onPush(ctx, body)
		case "pull_request":
			err = s.onPullRequest(ctx, body)
		case "installation":
			err = s.onInstallation(ctx, body)
		}
		if err != nil {
			slog.Warn("GitHub webhook", "event", event, "delivery", delivery, "err", err)
		}
	}()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

type pushEvent struct {
	Ref          string `json:"ref"`
	After        string `json:"after"`
	Deleted      bool   `json:"deleted"`
	Repository   ghRepo `json:"repository"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
	HeadCommit *struct {
		Message string `json:"message"`
		Author  struct {
			Name     string `json:"name"`
			Username string `json:"username"`
		} `json:"author"`
	} `json:"head_commit"`
	Pusher struct {
		Name string `json:"name"`
	} `json:"pusher"`
}

// linkedServices are the services linked to a repository's branch, through an installation.
func (s *server) linkedServices(ctx context.Context, installation, repoID int64, branch string, previewsOnly bool) ([]Service, []RepoLink, error) {
	rows, err := s.db.Query(ctx, `SELECT sr.service_id, sr.root_dir FROM service_repos sr
		WHERE sr.installation_id = $1 AND sr.repo_id = $2 AND sr.branch = $3 AND (sr.previews OR NOT $4)`, installation, repoID, branch, previewsOnly)
	if err != nil {
		return nil, nil, err
	}
	type row struct{ id, dir string }
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.id, &x.dir)
	})
	if err != nil {
		return nil, nil, err
	}
	var svcs []Service
	var links []RepoLink
	for _, x := range found {
		svc, err := s.serviceByID(ctx, x.id)
		if err != nil {
			return nil, nil, err
		}
		svcs, links = append(svcs, svc), append(links, RepoLink{RootDir: x.dir})
	}
	return svcs, links, nil
}

func (s *server) onPush(ctx context.Context, body []byte) error {
	var ev pushEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return err
	}
	branch, ok := strings.CutPrefix(ev.Ref, "refs/heads/")
	if !ok || ev.Deleted || strings.Trim(ev.After, "0") == "" {
		return nil // tags and deleted branches don't deploy
	}
	svcs, links, err := s.linkedServices(ctx, ev.Installation.ID, ev.Repository.ID, branch, false)
	if err != nil || len(svcs) == 0 {
		return err
	}
	c := GitCommit{Repo: ev.Repository.FullName, SHA: ev.After, Branch: branch, Installation: ev.Installation.ID, Author: ev.Pusher.Name}
	if ev.HeadCommit != nil {
		c.Message = firstLine(ev.HeadCommit.Message)
		if ev.HeadCommit.Author.Username != "" {
			c.Author = ev.HeadCommit.Author.Username
		}
	}
	for i, svc := range svcs {
		ctx := withWorkspace(ctx, svc.env.project.WorkspaceID)
		reason := fmt.Sprintf("push %s to %s by %s: %s", c.Short(), branch, c.Author, c.Message)
		d, err := s.deployCommit(ctx, svc, c, links[i].RootDir, reason)
		details := map[string]any{"repo": c.Repo, "sha": c.Short(), "branch": branch, "by": c.Author}
		if d != nil {
			details["deployment"] = d.ID
		}
		if err != nil {
			details["error"] = err.Error()
		}
		s.auditSystem(svc.env.project.WorkspaceID, "github.push", fmt.Sprintf("%s/%s/%s", svc.env.project.Name, svc.env.Name, svc.Name), details)
	}
	return nil
}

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
					"**neocloud**: previews aren't built for pull requests from forks, since a preview gets the project's variables.")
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
	if err := s.cloneEnvironment(ctx, base, e); err != nil {
		return e, err
	}
	s.auditSystem(base.project.WorkspaceID, "github.preview_create", base.project.Name+"/"+name, map[string]any{"pr": pr})
	return s.environmentByID(ctx, base.project, e.ID)
}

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
	b.WriteString("**neocloud previews**\n\n")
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

// onInstallation forgets installations removed on GitHub; their links go with them.
func (s *server) onInstallation(ctx context.Context, body []byte) error {
	var ev struct {
		Action       string         `json:"action"`
		Installation ghInstallation `json:"installation"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return err
	}
	if ev.Action != "deleted" {
		return nil
	}
	var ws string
	err := s.db.QueryRow(ctx, `DELETE FROM github_installations WHERE id = $1 RETURNING workspace_id`, ev.Installation.ID).Scan(&ws)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err == nil {
		s.auditSystem(ws, "github.uninstalled", ev.Installation.Account.Login, nil)
	}
	return err
}
