// The deployment and job run pages, under their service, with their logs: a
// deployment's split into its build and deploy phases. Older links to them redirect.

package main

import (
	"bytes"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

// pageScoped shows a deployment or a job run under its service, at
// /p/{project}/{env}/{service}/{id}; a stale path redirects to the current one.
func (s *server) pageScoped(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	d, err := s.getDeployment(r.Context(), id)
	if err == nil {
		if to := deploymentURL(d); to != r.URL.Path {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		s.showDeployment(w, r, d)
		return
	}
	if !errors.Is(err, errNotFound) {
		pageErr(w, err)
		return
	}
	if o, err := s.getOp(r.Context(), id); err == nil {
		if to := opURL(o); to != r.URL.Path {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		s.showOp(w, r, o)
		return
	} else if !errors.Is(err, errNotFound) {
		pageErr(w, err)
		return
	}
	run, err := s.getRun(r.Context(), id)
	if errors.Is(err, errNotFound) {
		err = notFoundf("no deployment or run %s", id)
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	if to := runURL(run); to != r.URL.Path {
		http.Redirect(w, r, to, http.StatusFound)
		return
	}
	s.showRun(w, r, run)
}

// pageDeployment and pageRun keep older links (notifications, commit statuses) working.
func (s *server) pageDeployment(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDeployment(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		err = notFoundf("no deployment %s", r.PathValue("id"))
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, deploymentURL(d), http.StatusFound)
}

// showDeployment draws deployment d's page: its build and deploy logs, the output of
// its first container while it's live or in progress, and where it can be promoted.
func (s *server) showDeployment(w http.ResponseWriter, r *http.Request, d Deployment) {
	log, err := readFrom(s.logPath(d.ID), 0)
	if err != nil {
		pageErr(w, err)
		return
	}
	runtime := ""
	if d.Container != "" && (d.Status == statusLive || inProgress(d.Status)) {
		var out bytes.Buffer
		if runner.Logs(r.Context(), d.Container, 100, false, &out) == nil {
			runtime = strings.TrimSpace(out.String())
		}
	}
	var others []string
	if p, err := s.getProject(r.Context(), d.Project); err == nil {
		for _, e := range p.Environments {
			if e.Name != d.Environment {
				others = append(others, e.Name)
			}
		}
	}
	shown := redactLog(string(log))
	build, deploy := splitDeployLog(shown)
	hasBuild := build != "" && (buildStarted.MatchString(build) || (inProgress(d.Status) && deploy == ""))
	if !hasBuild { // a redeploy, rollback or image: nothing was built
		build, deploy = "", shown
	}
	s.render(w, r, deploymentPage, map[string]any{
		"Title": d.Service + " · " + d.ID, "Refresh": inProgress(d.Status), "Topics": "deployment:" + d.ID + " deploy-logs:" + d.ID, "D": d, "PromoteTo": others, "CanApprove": need(r.Context(), roleAdmin) == nil,
		"Log": string(log), "BuildLog": terminalText(build), "DeployLog": terminalText(deploy), "HasBuild": hasBuild, "Runtime": terminalText(runtime),
	})
}

// deployStarted matches the first line of a deployment's deploy phase: the marker written
// once the image is ready, or, in logs from before it, the first step that only deploys do.
var deployStarted = regexp.MustCompile(`(?m)^==> (deploying |reusing image |restoring image |copying |copied the image |pulling |running pre-deploy|the service has volumes|starting (app|worker|cron) |scheduled job ready)`)

// buildStarted matches a log that built something.
var buildStarted = regexp.MustCompile(`(?m)^==> (building|no Dockerfile found)`)

// terminalText shows output as a terminal would: a carriage return goes back to the
// start of the line, so only what follows the last one shows (progress bars). Browsers
// would otherwise read a lone \r in a page as a line break. The log viewer does the
// same for streamed text.
func terminalText(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		l = strings.TrimRight(l, "\r")
		lines[i] = l[strings.LastIndexByte(l, '\r')+1:]
	}
	return strings.Join(lines, "\n")
}

// splitDeployLog splits a deployment's log where its deploy phase starts: the build
// before, the deploy from there on (empty while it's still building).
func splitDeployLog(log string) (build, deploy string) {
	if loc := deployStarted.FindStringIndex(log); loc != nil {
		return log[:loc[0]], log[loc[0]:]
	}
	return log, ""
}

// pageRun redirects a job run's older link to its page under its service.
func (s *server) pageRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.getRun(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		err = notFoundf("no run %s", r.PathValue("id"))
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, runURL(run), http.StatusFound)
}

// showRun draws job run run's page, with its log.
func (s *server) showRun(w http.ResponseWriter, r *http.Request, run Run) {
	log, err := readFrom(s.runLogPath(run.ID), 0)
	if err != nil {
		pageErr(w, err)
		return
	}
	s.render(w, r, runPage, map[string]any{"Title": run.Service + " · run " + run.ID, "Refresh": run.Status == runRunning, "Topics": "run:" + run.ID + " run-logs:" + run.ID, "Run": run, "Log": string(log), "LogText": terminalText(redactLog(string(log)))})
}

// showOp draws the page of one of a database's deployments, with its log.
func (s *server) showOp(w http.ResponseWriter, r *http.Request, o ServiceOp) {
	raw, err := readFrom(s.logPath(o.ID), 0)
	if err != nil {
		pageErr(w, err)
		return
	}
	s.render(w, r, opPage, map[string]any{"Title": o.Service + " · " + strings.ToLower(o.Title()), "Topics": "op:" + o.ID + " op-logs:" + o.ID,
		"Op": o, "Log": legacyOpText(redactLog(string(raw))), "Offset": len(raw)})
}
