// Deploying from the browser: a public Git repository's branch or tag, cloned and
// packed here (git_clone.go), or a prebuilt image. GitHub deploys go through the linked
// repository (dashboard_actions.go).

package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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
	p, _ := principalFrom(r.Context())
	release, err := gitCloneSlots.take(wsFrom(r.Context()), p.User.ID)
	if err != nil {
		done(w, r, pathURL(r)+"?src=git#deploy", err, "")
		return
	}
	defer release()
	ctx := context.WithoutCancel(r.Context())
	stage, err := os.MkdirTemp(filepath.Join(s.dataDir, "builds"), "stage-*")
	if err != nil {
		done(w, r, back, err, "")
		return
	}
	defer os.RemoveAll(stage)
	reason, archive, err := cloneRepo(ctx, gitURL, strings.TrimSpace(r.FormValue("git_ref")), stage, s.gitClone)
	auditNote(r.Context(), "source", reason)
	var d *Deployment
	if err == nil {
		d, err = s.deployArchive(ctx, svc, archive, reason)
	}
	if err != nil {
		done(w, r, pathURL(r)+"?src=git#deploy", err, "")
		return
	}
	http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
}
