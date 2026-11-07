// Dashboard buttons that act on a service or a deployment: restart, redeploy, rebuild,
// run a job or a console command, roll back, approve, promote, cancel, back up,
// point-in-time restore, and link a GitHub repository. Each calls the domain function
// and redirects to the page that shows the result. Forms that edit configuration are
// in dashboard_manage*.go.

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// actionRestart starts a service again (restartService) and returns to its page.
func (s *server) actionRestart(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err == nil {
		_, err = s.restartService(context.WithoutCancel(r.Context()), svc)
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/p/%s/%s/%s", svc.env.project.Name, svc.env.Name, svc.Name), http.StatusSeeOther)
}

// actionRedeploy runs the live image again with the current configuration and shows
// the new deployment.
func (s *server) actionRedeploy(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var d *Deployment
	if err == nil {
		d, err = s.redeploy(context.WithoutCancel(r.Context()), svc)
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
}

// actionRun starts a scheduled job now and shows the run.
func (s *server) actionRun(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var run Run
	if err == nil {
		run, err = s.startRun(context.WithoutCancel(r.Context()), svc, "manual")
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, runURL(run), http.StatusSeeOther)
}

// consoleResult is shown once on the service page after a dashboard console command.
type consoleResult struct {
	Command string
	Output  string
	Exit    int
	Err     string
}

// actionConsole runs a command in a service's container and returns to its page with
// the output, kept for a minute under a one-time token.
func (s *server) actionConsole(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err != nil {
		pageErr(w, err)
		return
	}
	command := strings.TrimSpace(r.FormValue("command"))
	auditNote(r.Context(), "command", commandName(command))
	res := consoleResult{Command: command}
	if command != "" {
		out, exit, err := s.execCommand(r.Context(), svc, command)
		res.Output, res.Exit = out, exit
		if err != nil {
			res.Err = err.Error()
		}
	}
	token := newID()
	s.consoleOut.Store(token, res)
	time.AfterFunc(time.Minute, func() { s.consoleOut.Delete(token) })
	http.Redirect(w, r, fmt.Sprintf("/p/%s/%s/%s?console=%s#console", svc.env.project.Name, svc.env.Name, svc.Name, token), http.StatusSeeOther)
}

// actionRollback rolls back to a deployment and shows the new one.
func (s *server) actionRollback(w http.ResponseWriter, r *http.Request) {
	d, err := s.rollback(context.WithoutCancel(r.Context()), r.PathValue("id"))
	if err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
}

// actionApprove starts a deployment awaiting approval and returns to it.
func (s *server) actionApprove(w http.ResponseWriter, r *http.Request) {
	if _, err := s.approve(context.WithoutCancel(r.Context()), r.PathValue("id")); err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, "/deployments/"+r.PathValue("id"), http.StatusSeeOther)
}

// actionReject rejects a deployment waiting for approval and returns to it.
func (s *server) actionReject(w http.ResponseWriter, r *http.Request) {
	if err := s.reject(r.Context(), r.PathValue("id")); err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, "/deployments/"+r.PathValue("id"), http.StatusSeeOther)
}

// actionPromote rebuilds a deployment's source in another environment and shows the
// new deployment.
func (s *server) actionPromote(w http.ResponseWriter, r *http.Request) {
	d, err := s.promote(context.WithoutCancel(r.Context()), r.PathValue("id"), r.FormValue("environment"))
	if err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
}

// actionRebuild rebuilds the live deployment's source with the service's current
// configuration and shows the new deployment.
func (s *server) actionRebuild(w http.ResponseWriter, r *http.Request) {
	ctx := context.WithoutCancel(r.Context())
	svc, err := s.pathService(r)
	var live Deployment
	if err == nil {
		live, err = s.liveDeployment(ctx, svc.ID)
	}
	var d *Deployment
	if err == nil {
		d, err = s.rebuildFrom(ctx, live, svc, "rebuild", "rebuilding the source of deployment "+live.ID+" with the current configuration")
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
}

// actionBackup starts a backup of a database and returns to its backups.
func (s *server) actionBackup(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err == nil {
		_, err = s.startBackup(context.WithoutCancel(r.Context()), svc, "manual")
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/p/%s/%s/%s#backups", svc.env.project.Name, svc.env.Name, svc.Name), http.StatusSeeOther)
}

// actionLinkRepo links a service to a GitHub repository and shows the deployment of
// its latest commit; if that deploy fails, the link stays and the page says why.
func (s *server) actionLinkRepo(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err != nil {
		pageErr(w, err)
		return
	}
	link, d, err := s.linkRepo(context.WithoutCancel(r.Context()), svc,
		linkRequest{Repo: r.FormValue("repo"), Branch: r.FormValue("branch"), Dir: r.FormValue("dir"), Previews: r.FormValue("previews") != "",
			WaitForCI: r.FormValue("wait_for_ci") != ""})
	if link != nil {
		auditNote(r.Context(), "repo", link.Repo)
		auditNote(r.Context(), "branch", link.Branch)
	}
	if err != nil && link == nil {
		pageErr(w, err)
		return
	}
	if d != nil {
		http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
		return
	}
	flash := "Linked to " + link.Repo + "."
	if err != nil {
		flash += " Deploying its latest commit failed: " + publicError(err)
	}
	http.Redirect(w, r, fmt.Sprintf("/p/%s/%s/%s?flash=%s", svc.env.project.Name, svc.env.Name, svc.Name, url.QueryEscape(flash)), http.StatusSeeOther)
}

// actionDeployRef deploys a branch, tag or commit of a service's linked repository.
func (s *server) actionDeployRef(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var d *Deployment
	if err == nil {
		d, err = s.deployRef(context.WithoutCancel(r.Context()), svc, r.FormValue("ref"))
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	auditNote(r.Context(), "ref", r.FormValue("ref"))
	http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
}

// actionUnlinkRepo unlinks a service from its GitHub repository.
func (s *server) actionUnlinkRepo(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err == nil {
		err = s.unlinkRepo(r.Context(), svc)
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/p/%s/%s/%s", svc.env.project.Name, svc.env.Name, svc.Name), http.StatusSeeOther)
}

// actionSetPITR turns a database's point-in-time restore on (enabled=1) or off.
func (s *server) actionSetPITR(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	on := r.FormValue("enabled") == "1"
	if err == nil {
		err = s.setPITR(context.WithoutCancel(r.Context()), svc, on)
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	auditNote(r.Context(), "enabled", on)
	http.Redirect(w, r, fmt.Sprintf("/p/%s/%s/%s#pitr", svc.env.project.Name, svc.env.Name, svc.Name), http.StatusSeeOther)
}

// actionRestorePITR makes a new database holding this one's data as it was at the
// form's time, and shows it.
func (s *server) actionRestorePITR(w http.ResponseWriter, r *http.Request) {
	src, err := s.pathService(r)
	target, terr := parseRestoreTime(r.FormValue("time"))
	if err == nil {
		err = terr
	}
	var svc Service
	if err == nil {
		svc, err = s.restorePITR(context.WithoutCancel(r.Context()), src, target, src.env, strings.TrimSpace(r.FormValue("name")))
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	auditNote(r.Context(), "to", target.Format(time.RFC3339))
	auditNote(r.Context(), "into", svc.Name)
	http.Redirect(w, r, fmt.Sprintf("/p/%s/%s/%s", src.env.project.Name, src.env.Name, svc.Name), http.StatusSeeOther)
}

// actionCancel cancels a deployment in progress and returns to it.
func (s *server) actionCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.cancelDeployment(r.Context(), id); err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, "/deployments/"+id+"?flash="+url.QueryEscape("Cancelling..."), http.StatusSeeOther)
}
