// Deploying from the browser: a public Git repository's branch or tag, cloned and
// packed here, or a prebuilt image. GitHub deploys go through the linked repository
// (dashboard_actions.go).

package main

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// actionDeploy deploys from the dashboard: a public Git repository's branch or tag, or
// a prebuilt image from a registry. (GitHub deploys go through the linked repository.)
func (s *server) actionDeploy(w http.ResponseWriter, r *http.Request) {
	back := pathURL(r) + "#deploy"
	svc, err := s.pathService(r)
	if err == nil && svc.engineBacked() {
		err = badRequestf("%s is a %s; only apps, workers and jobs are deployed from source", svc.Name, svc.Type)
	}
	if err != nil {
		done(w, r, back, err, "")
		return
	}
	if image := strings.TrimSpace(r.FormValue("image")); image != "" {
		var d Deployment
		if err := s.viaAPI(r, s.handleDeployImage, map[string]string{"image": image}, &d); err != nil {
			done(w, r, pathURL(r)+"?src=image#deploy", err, "")
			return
		}
		http.Redirect(w, r, deploymentURL(d), http.StatusSeeOther)
		return
	}
	gitURL := strings.TrimSpace(r.FormValue("git_url"))
	if gitURL == "" {
		done(w, r, pathURL(r)+"?src=git#deploy", badRequestf("enter a Git repository URL or an image to deploy"), "")
		return
	}
	ctx := context.WithoutCancel(r.Context())
	stage, err := os.MkdirTemp(filepath.Join(s.dataDir, "builds"), "stage-*")
	if err != nil {
		done(w, r, back, err, "")
		return
	}
	defer os.RemoveAll(stage)
	reason, err := cloneRepo(ctx, gitURL, strings.TrimSpace(r.FormValue("git_ref")), stage)
	auditNote(r.Context(), "source", reason)
	var archive string
	if err == nil {
		archive, err = tarDir(stage, filepath.Join(s.dataDir, "builds"))
	}
	var d *Deployment
	if err == nil {
		defer os.Remove(archive)
		d, err = s.deployArchive(ctx, svc, archive, reason)
	}
	if err != nil {
		done(w, r, pathURL(r)+"?src=git#deploy", err, "")
		return
	}
	http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
}

// cloneRepo shallow-clones a public HTTPS repository's branch or tag (default: its
// default branch) into dst, without its .git directory. It returns a description of
// the source with any credentials in the URL redacted.
func cloneRepo(ctx context.Context, rawURL, ref, dst string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", badRequestf("Git URLs start with https://, e.g. https://github.com/owner/repo")
	}
	if strings.HasPrefix(ref, "-") {
		return "", badRequestf("%q isn't a branch or tag", ref)
	}
	what := "cloned " + u.Redacted()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	// HTTPS only, also for redirects and submodules: no file://, ssh or ext:: transports.
	args := []string{"-c", "credential.helper=", "-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "clone", "--depth", "1", "--single-branch", "--no-tags"}
	if ref != "" {
		args, what = append(args, "--branch", ref), what+" at "+ref
	}
	cmd := exec.CommandContext(ctx, "git", append(args, "--", rawURL, dst)...)
	// Public repositories only: the host's git config and credential helpers (its
	// keychain, its insteadOf rewrites) must never apply to a workspace's clone.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "SSH_ASKPASS=true",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GCM_INTERACTIVE=never")
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(strings.ReplaceAll(string(out), rawURL, u.Redacted()))
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			msg = "timed out after 5 minutes"
		}
		return what, badRequestf("git clone failed: %s", cmp.Or(msg, err.Error()))
	}
	return what, os.RemoveAll(filepath.Join(dst, ".git"))
}

// tarDir packs dir's regular files into a new .tar.gz in tmpDir and returns its path.
func tarDir(dir, tmpDir string) (string, error) {
	f, err := os.CreateTemp(tmpDir, "upload-*.tar.gz")
	if err != nil {
		return "", err
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	count := 0
	err = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() && e.Name() == ".git" {
			return filepath.SkipDir
		}
		if !e.Type().IsRegular() {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		h.Name, h.Uname, h.Gname = filepath.ToSlash(rel), "", ""
		src, err := os.Open(p)
		if err != nil {
			return err
		}
		defer src.Close()
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		count++
		_, err = io.Copy(tw, src)
		return err
	})
	err = errors.Join(err, tw.Close(), gz.Close(), f.Close())
	if err == nil && count == 0 {
		err = badRequestf("there are no files to deploy")
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
