// What the GitHub App reads from repositories (their list, commits, source tarballs)
// and writes back to them (commit statuses, pull request comments, GitHub
// Deployments), and the check suites it reads to wait for CI. The client itself is in
// github_app.go.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// --- what the platform reads from GitHub

// ghRepo is a GitHub repository.
type ghRepo struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	HTMLURL       string `json:"html_url"`
}

// ghCommit is a commit, as GitHub's commits API returns it. Author is the GitHub account
// the commit is attributed to, if any.
type ghCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Message string `json:"message"`
		Author  struct {
			Name string `json:"name"`
		} `json:"author"`
	} `json:"commit"`
	Author *struct {
		Login string `json:"login"`
	} `json:"author"`
}

// repos lists what an installation can read.
func (g *githubApp) repos(ctx context.Context, installation int64) ([]ghRepo, error) {
	token, err := g.installationToken(ctx, installation)
	if err != nil {
		return nil, err
	}
	var all []ghRepo
	for page := 1; ; page++ {
		var resp struct {
			Repositories []ghRepo `json:"repositories"`
		}
		if err := g.call(ctx, http.MethodGet, fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page), token, nil, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Repositories...)
		if len(resp.Repositories) < 100 || page == 10 {
			return all, nil
		}
	}
}

// repo reads repository fullName (owner/name) through an installation.
func (g *githubApp) repo(ctx context.Context, installation int64, fullName string) (ghRepo, error) {
	var r ghRepo
	token, err := g.installationToken(ctx, installation)
	if err == nil {
		err = g.call(ctx, http.MethodGet, "/repos/"+fullName, token, nil, &r)
	}
	return r, err
}

// commit reads the commit ref (a branch, tag or SHA) names in repository fullName.
func (g *githubApp) commit(ctx context.Context, installation int64, fullName, ref string) (ghCommit, error) {
	var c ghCommit
	token, err := g.installationToken(ctx, installation)
	if err == nil {
		err = g.call(ctx, http.MethodGet, "/repos/"+fullName+"/commits/"+url.PathEscape(ref), token, nil, &c)
	}
	return c, err
}

// tarball downloads a commit's source as a gzipped tarball into a file.
func (g *githubApp) tarball(ctx context.Context, installation int64, fullName, sha, dst string) error {
	token, err := g.installationToken(ctx, installation)
	if err != nil {
		return err
	}
	resp, err := g.request(ctx, http.MethodGet, "/repos/"+fullName+"/tarball/"+sha, token, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, maxUpload+1))
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if n > maxUpload {
		return fmt.Errorf("%s at %.7s is over %d MB", fullName, sha, maxUpload>>20)
	}
	return nil
}

// --- writing back: commit statuses and pull request comments

// setStatus sets a commit status on sha under statusContext, linking to target. The
// description is cut to GitHub's 140 characters.
func (g *githubApp) setStatus(ctx context.Context, installation int64, fullName, sha, state, target, description, statusContext string) error {
	token, err := g.installationToken(ctx, installation)
	if err != nil {
		return err
	}
	if len(description) > 140 {
		description = description[:137] + "..."
	}
	return g.call(ctx, http.MethodPost, "/repos/"+fullName+"/statuses/"+sha, token,
		map[string]string{"state": state, "target_url": target, "description": description, "context": statusContext}, nil)
}

// comment creates a pull request comment, or edits commentID; it returns the comment's ID.
func (g *githubApp) comment(ctx context.Context, installation int64, fullName string, pr int, commentID int64, body string) (int64, error) {
	token, err := g.installationToken(ctx, installation)
	if err != nil {
		return 0, err
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if commentID != 0 {
		err = g.call(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/issues/comments/%d", fullName, commentID), token, map[string]string{"body": body}, &out)
		if !isGitHubStatus(err, http.StatusNotFound) { // deleted on GitHub: post a new one
			return commentID, err
		}
	}
	err = g.call(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/issues/%d/comments", fullName, pr), token, map[string]string{"body": body}, &out)
	return out.ID, err
}

// --- GitHub Deployments: the "View deployment" button on commits and pull requests

// createDeployment records a deployment of sha to environment on GitHub. It never
// blocks on the repository's own status checks (required_contexts is empty).
func (g *githubApp) createDeployment(ctx context.Context, installation int64, fullName, sha, environment, description string, transient, production bool) (int64, error) {
	token, err := g.installationToken(ctx, installation)
	if err != nil {
		return 0, err
	}
	var out struct {
		ID int64 `json:"id"`
	}
	err = g.call(ctx, http.MethodPost, "/repos/"+fullName+"/deployments", token, map[string]any{
		"ref": sha, "environment": environment, "description": description, "auto_merge": false, "required_contexts": []string{},
		"transient_environment": transient, "production_environment": production,
	}, &out)
	return out.ID, err
}

// deploymentStatus moves a GitHub deployment along: queued, in_progress, success,
// failure, error or inactive. A success marks the environment's earlier ones inactive.
func (g *githubApp) deploymentStatus(ctx context.Context, installation int64, fullName string, id int64, state, environmentURL, logURL, description string) error {
	token, err := g.installationToken(ctx, installation)
	if err != nil {
		return err
	}
	if len(description) > 140 {
		description = description[:137] + "..."
	}
	body := map[string]any{"state": state, "log_url": logURL, "description": description, "auto_inactive": true}
	if environmentURL != "" {
		body["environment_url"] = environmentURL
	}
	return g.call(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/deployments/%d/statuses", fullName, id), token, body, nil)
}

// --- CI: the check suites on a commit

// checkSuite is one app's check suite on a commit.
type checkSuite struct {
	Status     string `json:"status"`     // queued, in_progress, completed
	Conclusion string `json:"conclusion"` // success, failure, neutral, cancelled, skipped, timed_out, action_required...
	App        struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	} `json:"app"`
	LatestCheckRuns int `json:"latest_check_runs_count"`
}

// checkSuites lists the check suites on commit sha (the first 100).
func (g *githubApp) checkSuites(ctx context.Context, installation int64, fullName, sha string) ([]checkSuite, error) {
	token, err := g.installationToken(ctx, installation)
	if err != nil {
		return nil, err
	}
	var out struct {
		CheckSuites []checkSuite `json:"check_suites"`
	}
	err = g.call(ctx, http.MethodGet, "/repos/"+fullName+"/commits/"+sha+"/check-suites?per_page=100", token, nil, &out)
	return out.CheckSuites, err
}

// ciResult sums up a commit's CI: suites from other apps that ran checks. ok and done
// are both false while any is still going.
func (g *githubApp) ciResult(suites []checkSuite) (done, ok bool, summary string) {
	var ran, failed []string
	for _, cs := range suites {
		if cs.App.Slug == g.slug || cs.LatestCheckRuns == 0 {
			continue // ours, or a suite GitHub made that nothing ran in
		}
		if cs.Status != "completed" {
			return false, false, cs.App.Name + " is still running"
		}
		ran = append(ran, cs.App.Name)
		switch cs.Conclusion {
		case "success", "neutral", "skipped":
		default:
			failed = append(failed, cs.App.Name+" "+cs.Conclusion)
		}
	}
	if len(failed) > 0 {
		return true, false, strings.Join(failed, ", ")
	}
	if len(ran) == 0 {
		return false, false, "no checks have run yet"
	}
	return true, true, strings.Join(ran, ", ") + " passed"
}
