// GitHub's webhook deliveries: verifying and de-duplicating them, and deploying the
// services linked to a branch when it's pushed to. Pull request events are handled in
// github_preview.go, check suites in github_ci.go, installations in github_install.go.

package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// webhookMaxBytes caps the size of a webhook delivery.
const webhookMaxBytes = 25 << 20

// validSignature reports whether header is the delivery body's HMAC-SHA256 under the
// webhook secret, as GitHub signs it.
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
		case "check_suite":
			err = s.onCheckSuite(ctx, body)
		}
		if err != nil {
			slog.Warn("GitHub webhook", "event", event, "delivery", delivery, "err", err)
		}
	}()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

// eventRepoUsable says whether a webhook's repository may be used through installation
// inst (repoUsable), from the event alone: a private one only through a confirmed
// installation. One that may not is logged and left alone, before anything is made
// for it or written to it.
func (s *server) eventRepoUsable(ctx context.Context, inst int64, repo ghRepo) bool {
	confirmed, err := s.installationConfirmed(ctx, inst)
	if err == nil {
		err = repoUsable(confirmed, repo)
	}
	if err != nil {
		slog.Warn("ignoring a GitHub event", "repo", repo.FullName, "installation", inst, "err", err)
		return false
	}
	return true
}

// pushEvent is the part of a push webhook the platform reads.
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

// linkedServices are the services linked to a repository's branch, through an
// installation, in the workspace the installation is connected to now; none in a
// suspended workspace.
func (s *server) linkedServices(ctx context.Context, installation, repoID int64, branch string, previewsOnly bool) ([]Service, []RepoLink, error) {
	rows, err := s.db.Query(ctx, `SELECT sr.service_id, sr.root_dir, sr.wait_for_ci FROM service_repos sr
		JOIN github_installations gi ON gi.id = sr.installation_id
		JOIN services s ON s.id = sr.service_id JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id
		WHERE sr.installation_id = $1 AND sr.repo_id = $2 AND sr.branch = $3 AND (sr.previews OR NOT $4)
		AND p.workspace_id = gi.workspace_id AND `+activeServiceSQL, installation, repoID, branch, previewsOnly)
	if err != nil {
		return nil, nil, err
	}
	type row struct {
		id, dir string
		ci      bool
	}
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.id, &x.dir, &x.ci)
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
		svcs, links = append(svcs, svc), append(links, RepoLink{RootDir: x.dir, WaitForCI: x.ci})
	}
	return svcs, links, nil
}

// onPush deploys a branch's new head commit to every service linked to the branch,
// unless its message asks not to, or the service waits for CI first. Tags and deleted
// branches are ignored, and so is a private repository reached through an unconfirmed
// installation (eventRepoUsable). Each service's outcome goes to the audit log.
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
	if !s.eventRepoUsable(ctx, ev.Installation.ID, ev.Repository) {
		return nil // no status is set on it either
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
		target := fmt.Sprintf("%s/%s/%s", svc.env.project.Name, svc.env.Name, svc.Name)
		details := map[string]any{"repo": c.Repo, "sha": c.Short(), "branch": branch, "by": c.Author}
		reason := fmt.Sprintf("push %s to %s by %s: %s", c.Short(), branch, c.Author, c.Message)
		if ev.HeadCommit != nil && skipDeploy(ev.HeadCommit.Message) {
			s.auditSystem(svc.env.project.WorkspaceID, "github.push_skipped", target, details)
			continue
		}
		if links[i].WaitForCI {
			if err := s.awaitCI(ctx, svc, c, reason); err != nil {
				details["error"] = publicError(err)
			}
			s.auditSystem(svc.env.project.WorkspaceID, "github.push_waiting_for_ci", target, details)
			continue
		}
		d, err := s.deployCommit(ctx, svc, c, links[i].RootDir, reason)
		if d != nil {
			details["deployment"] = d.ID
		}
		if err != nil {
			details["error"] = publicError(err)
		}
		s.auditSystem(svc.env.project.WorkspaceID, "github.push", target, details)
	}
	return nil
}
