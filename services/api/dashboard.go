package main

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"neocloud/api/engines"
)

func (s *server) dashboardRoutes(mux *router) {
	s.dashboardAuthRoutes(mux)
	s.manageRoutes(mux)
	mux.HandleFunc("GET /{$}", s.pageHome)
	mux.HandleFunc("GET /p/{project}", s.pageProject)
	mux.HandleFunc("GET /p/{project}/{env}", s.pageEnvironment)
	mux.HandleFunc("GET /p/{project}/{env}/{service}", s.pageService)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/redeploy", s.actionRedeploy)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/restart", s.actionRestart)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/run", s.actionRun)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/console", s.actionConsole)
	mux.HandleFunc("GET /runs/{id}", s.pageRun)
	mux.HandleFunc("GET /deployments/{id}", s.pageDeployment)
	mux.HandleFunc("POST /deployments/{id}/cancel", s.actionCancel)
	mux.HandleFunc("POST /deployments/{id}/rollback", s.actionRollback)
	mux.HandleFunc("POST /deployments/{id}/approve", s.actionApprove)
	mux.HandleFunc("POST /deployments/{id}/reject", s.actionReject)
	mux.HandleFunc("POST /deployments/{id}/promote", s.actionPromote)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/rebuild", s.actionRebuild)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/backup", s.actionBackup)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/pitr", s.actionSetPITR)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/pitr/restore", s.actionRestorePITR)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/github", s.actionLinkRepo)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/github/unlink", s.actionUnlinkRepo)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/github/deploy", s.actionDeployRef)
}

func (s *server) pageHome(w http.ResponseWriter, r *http.Request) {
	projects, err := s.listProjects(r.Context())
	if err != nil {
		pageErr(w, err)
		return
	}
	type row struct {
		Project  Project
		Services int
		Live     int
	}
	var rows []row
	for _, p := range projects {
		rw := row{Project: p}
		for _, e := range p.Environments {
			svcs, err := s.describeAll(r.Context(), e)
			if err != nil {
				pageErr(w, err)
				return
			}
			rw.Services += len(svcs)
			for _, svc := range svcs {
				if svc.Live != nil || svc.Status == svcReady {
					rw.Live++
				}
			}
		}
		rows = append(rows, rw)
	}
	checks, healthy := s.health(r.Context())
	s.render(w, r, homePage, map[string]any{"Title": "Projects", "Rows": rows, "Healthy": healthy, "Checks": checks})
}

func (s *server) pageProject(w http.ResponseWriter, r *http.Request) {
	p, err := s.pathProject(r)
	if err != nil {
		pageErr(w, err)
		return
	}
	to := "/p/" + p.Name + "/" + p.Environments[0].Name
	if r.URL.RawQuery != "" { // a form's message
		to += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *server) pageEnvironment(w http.ResponseWriter, r *http.Request) {
	e, err := s.pathEnv(r)
	if err != nil {
		pageErr(w, err)
		return
	}
	p, err := s.getProject(r.Context(), e.project.Name)
	if err != nil {
		pageErr(w, err)
		return
	}
	svcs, err := s.describeAll(r.Context(), e)
	if err != nil {
		pageErr(w, err)
		return
	}
	shared, err := s.variables(r.Context(), scopeProject, p.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	envVars, err := s.variables(r.Context(), scopeEnvironment, e.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	refresh := false
	for _, svc := range svcs {
		refresh = refresh || inProgress(svc.Status) || svc.Status == svcProvisioning
	}
	approvals, err := s.awaitingApprovals(r.Context(), p.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	var apps []string // for linking a new database
	for _, svc := range svcs {
		if runsCode(svc.Type) {
			apps = append(apps, svc.Name)
		}
	}
	show := need(r.Context(), roleDeveloper) == nil // values are secrets
	s.render(w, r, envPage, map[string]any{
		"Title": p.Name + " · " + e.Name, "Refresh": refresh, "Topics": "environment:" + e.ID, "Project": p, "Env": e, "Services": svcs,
		"Shared": visibleVars(shared, show), "EnvVars": visibleVars(envVars, show), "Approvals": approvals,
		"Engines": engineChoices(), "Apps": apps,
	})
}

func (s *server) pageService(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err == nil {
		svc, err = s.describe(r.Context(), svc, true)
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	data := map[string]any{"Title": svc.Name + " · " + svc.Project + " · " + svc.Environment, "Svc": svc,
		"Topics": "service:" + svc.ID + " service-logs:" + svc.ID}
	if all, err := s.listServices(r.Context(), svc.env); err == nil {
		data["LinkChoices"] = linkChoices(svc, all)
	}
	if p, err := s.getProject(r.Context(), svc.Project); err == nil {
		data["Environments"] = p.Environments
	}
	logsFrom := svc.Container
	if svc.engineBacked() {
		data["Refresh"] = svc.Status == svcProvisioning
		if _, err := backuper(svc); err == nil {
			backups, err := s.listBackups(r.Context(), svc.ID)
			if err != nil {
				pageErr(w, err)
				return
			}
			data["Backups"], data["CanBackup"] = backups, true
			for _, b := range backups {
				if b.Status == backupRunning {
					data["Refresh"] = true
				}
			}
		}
		data["MaskedURL"] = maskPassword(svc.ConnURL, svc.Credentials["password"])
		if _, ok := pointInTime(svc); ok {
			data["CanPITR"] = true
			if svc.PITR {
				ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
				if st, err := s.pitrStatus(ctx, svc); err == nil {
					data["PITR"] = st
				} else {
					data["PITRErr"] = err.Error()
				}
				cancel()
				data["RestoreDefault"] = time.Now().UTC().Add(-10 * time.Minute).Format("2006-01-02T15:04")
			}
		}
		if e, ok := engines.Get(svc.Engine); ok {
			data["Injects"] = sortedKeys(e.AppEnv(svc.Credentials, svc.Name, 0))
		}
	} else {
		deps, err := s.listDeployments(r.Context(), svc.ID, 20)
		if err != nil {
			pageErr(w, err)
			return
		}
		env, err := s.serviceEnv(r.Context(), svc)
		if err != nil {
			pageErr(w, err)
			return
		}
		own, err := s.variables(r.Context(), scopeService, svc.ID)
		if err != nil {
			pageErr(w, err)
			return
		}
		show := need(r.Context(), roleDeveloper) == nil
		if !show {
			for i := range env {
				env[i].Value, env[i].Raw = "", ""
			}
		}
		data["Deployments"], data["Env"], data["OwnVars"] = deps, env, visibleVars(own, show)
		data["Refresh"] = svc.Latest != nil && inProgress(svc.Latest.Status)
		if svc.Type == typeCron {
			runs, err := s.listRuns(r.Context(), svc.ID, 20)
			if err != nil {
				pageErr(w, err)
				return
			}
			data["Runs"] = runs
			for _, run := range runs {
				if run.Status == runRunning {
					data["Refresh"] = true
				}
			}
		}
		logsFrom = ""
		if svc.Live != nil {
			logsFrom = svc.Live.Container
		}
	}
	if logsFrom != "" {
		data["Logs"], _ = dockerOutput(r.Context(), "logs", "--tail", "100", logsFrom)
	}
	// Metrics and network logs come from ClickHouse; the page works without them.
	if points, err := s.metricSeries(r.Context(), svc.ID, 60); err == nil {
		data["Tiles"] = metricTiles(svc, points)
	}
	if svc.Type == typeApp {
		if reqs, err := s.requestLogs(r.Context(), svc.ID, "", 25); err == nil {
			data["Requests"] = reqs
		}
	}
	if rules, err := s.alertRules(r.Context(), svc.ID); err == nil {
		data["Alerts"] = rules
	}
	if s.github != nil && runsCode(svc.Type) {
		data["GitHub"] = true
		if ins, err := s.installations(r.Context(), svc.env.project.WorkspaceID); err == nil && len(ins) > 0 {
			data["CanLink"] = true
			if svc.Repo == nil { // suggestions only: don't hold the page up if GitHub is slow
				ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
				data["Repos"], _ = s.workspaceRepos(ctx, svc.env.project.WorkspaceID)
				cancel()
			}
		}
	}
	// Log search over ClickHouse: ?logs=1&q=...&since=6h&stream=stderr
	if r.URL.Query().Get("logs") != "" {
		q, err := parseLogQuery(r)
		if err == nil {
			data["LogResults"], err = s.searchLogs(r.Context(), []Service{svc}, q)
		}
		data["LogQuery"], data["LogSince"], data["LogStream"], data["Searched"] = q.Text, r.URL.Query().Get("since"), q.Stream, true
		if err != nil {
			data["LogErr"] = logsErr(err).Error()
		}
	}
	if token := r.URL.Query().Get("console"); token != "" {
		if out, ok := s.consoleOut.LoadAndDelete(token); ok {
			data["Console"] = out
		}
	}
	s.render(w, r, servicePage, data)
}

func (s *server) pageDeployment(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDeployment(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		err = notFoundf("no deployment %s", r.PathValue("id"))
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	log, err := readFrom(s.logPath(d.ID), 0)
	if err != nil {
		pageErr(w, err)
		return
	}
	runtime := ""
	if d.Container != "" && (d.Status == statusLive || inProgress(d.Status)) {
		runtime, _ = dockerOutput(r.Context(), "logs", "--tail", "100", d.Container)
	}
	var others []string
	if p, err := s.getProject(r.Context(), d.Project); err == nil {
		for _, e := range p.Environments {
			if e.Name != d.Environment {
				others = append(others, e.Name)
			}
		}
	}
	s.render(w, r, deploymentPage, map[string]any{
		"Title": d.Service + " · " + d.ID, "Refresh": inProgress(d.Status), "Topics": "deployment:" + d.ID + " deploy-logs:" + d.ID, "D": d, "PromoteTo": others, "CanApprove": need(r.Context(), roleAdmin) == nil,
		"Log": string(log), "Runtime": runtime,
	})
}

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
	http.Redirect(w, r, "/deployments/"+d.ID, http.StatusSeeOther)
}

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
	http.Redirect(w, r, "/runs/"+run.ID, http.StatusSeeOther)
}

// consoleResult is shown once on the service page after a dashboard console command.
type consoleResult struct {
	Command string
	Output  string
	Exit    int
	Err     string
}

func (s *server) actionConsole(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err != nil {
		pageErr(w, err)
		return
	}
	command := strings.TrimSpace(r.FormValue("command"))
	auditNote(r.Context(), "command", command)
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

// tile is one metric: its latest complete minute as a headline, and an hour of history.
type tile struct {
	Label, Value string
	Chart        template.HTML
}

func metricTiles(svc Service, points []MetricPoint) []tile {
	series := []struct {
		label  string
		get    func(MetricPoint) float64
		format func(float64) string
		http   bool
	}{
		{"CPU", func(p MetricPoint) float64 { return p.CPU }, func(v float64) string { return fmt.Sprintf("%.1f%%", v) }, false},
		{"Memory", func(p MetricPoint) float64 { return p.MemoryMB }, func(v float64) string { return fmt.Sprintf("%.0f MB", v) }, false},
		{"Requests / min", func(p MetricPoint) float64 { return float64(p.Requests) }, func(v float64) string { return fmt.Sprintf("%.0f", v) }, true},
		{"p95 latency", func(p MetricPoint) float64 { return p.P95MS }, func(v float64) string { return fmt.Sprintf("%.0f ms", v) }, true},
		{"5xx / min", func(p MetricPoint) float64 { return float64(p.Errors) }, func(v float64) string { return fmt.Sprintf("%.0f", v) }, true},
	}
	var tiles []tile
	for _, m := range series {
		if m.http && svc.Type != typeApp {
			continue
		}
		values := make([]float64, len(points))
		for i, p := range points {
			values[i] = m.get(p)
		}
		latest := 0.0
		if len(values) >= 2 {
			latest = values[len(values)-2] // the current minute is still filling up
		}
		tiles = append(tiles, tile{Label: m.label, Value: m.format(latest), Chart: sparkline(m.label, points, values, m.format)})
	}
	return tiles
}

// sparkline draws an hour of one metric as a 2px line, with a hover band and tooltip
// per minute. One series, so the tile's title names it and there's no legend.
func sparkline(label string, points []MetricPoint, values []float64, format func(float64) string) template.HTML {
	const w, h, pad = 240.0, 44.0, 3.0
	if len(values) < 2 {
		return ""
	}
	top := 0.0
	for _, v := range values {
		top = max(top, v)
	}
	if top == 0 {
		top = 1
	}
	step := w / float64(len(values)-1)
	var line, hits strings.Builder
	for i, v := range values {
		x, y := float64(i)*step, h-pad-v/top*(h-2*pad)
		fmt.Fprintf(&line, "%.1f,%.1f ", x, y)
		at := time.Unix(points[i].T, 0).UTC().Format("15:04")
		fmt.Fprintf(&hits, `<rect class="hit" x="%.1f" y="0" width="%.1f" height="%.0f"><title>%s UTC · %s</title></rect>`,
			x-step/2, step, h, at, template.HTMLEscapeString(format(v)))
	}
	return template.HTML(fmt.Sprintf(`<svg class="spark" viewBox="0 0 %.0f %.0f" preserveAspectRatio="none" role="img" aria-label="%s over the last hour">`+
		`<line class="base" x1="0" y1="%.1f" x2="%.0f" y2="%.1f"/><polyline points="%s"/>%s</svg>`,
		w, h, template.HTMLEscapeString(label), h-pad, w, h-pad, line.String(), hits.String()))
}

func (s *server) pageRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.getRun(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		err = notFoundf("no run %s", r.PathValue("id"))
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	log, err := readFrom(s.runLogPath(run.ID), 0)
	if err != nil {
		pageErr(w, err)
		return
	}
	s.render(w, r, runPage, map[string]any{"Title": run.Service + " · run " + run.ID, "Refresh": run.Status == runRunning, "Topics": "run:" + run.ID + " run-logs:" + run.ID, "Run": run, "Log": string(log)})
}

func duration(start time.Time, end *time.Time) string {
	if end == nil {
		return "running " + time.Since(start).Round(time.Second).String()
	}
	return end.Sub(start).Round(100 * time.Millisecond).String()
}

func (s *server) actionRollback(w http.ResponseWriter, r *http.Request) {
	d, err := s.rollback(context.WithoutCancel(r.Context()), r.PathValue("id"))
	if err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, "/deployments/"+d.ID, http.StatusSeeOther)
}

func (s *server) actionApprove(w http.ResponseWriter, r *http.Request) {
	if _, err := s.approve(context.WithoutCancel(r.Context()), r.PathValue("id")); err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, "/deployments/"+r.PathValue("id"), http.StatusSeeOther)
}

func (s *server) actionReject(w http.ResponseWriter, r *http.Request) {
	if err := s.reject(r.Context(), r.PathValue("id")); err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, "/deployments/"+r.PathValue("id"), http.StatusSeeOther)
}

func (s *server) actionPromote(w http.ResponseWriter, r *http.Request) {
	d, err := s.promote(context.WithoutCancel(r.Context()), r.PathValue("id"), r.FormValue("environment"))
	if err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, "/deployments/"+d.ID, http.StatusSeeOther)
}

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
	http.Redirect(w, r, "/deployments/"+d.ID, http.StatusSeeOther)
}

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
		http.Redirect(w, r, "/deployments/"+d.ID, http.StatusSeeOther)
		return
	}
	flash := "Linked to " + link.Repo + "."
	if err != nil {
		flash += " Deploying its latest commit failed: " + err.Error()
	}
	http.Redirect(w, r, fmt.Sprintf("/p/%s/%s/%s?flash=%s", svc.env.project.Name, svc.env.Name, svc.Name, url.QueryEscape(flash)), http.StatusSeeOther)
}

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
	http.Redirect(w, r, "/deployments/"+d.ID, http.StatusSeeOther)
}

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

func (s *server) actionCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.cancelDeployment(r.Context(), id); err != nil {
		pageErr(w, err)
		return
	}
	http.Redirect(w, r, "/deployments/"+id+"?flash="+url.QueryEscape("Cancelling..."), http.StatusSeeOther)
}

func pageErr(w http.ResponseWriter, err error) {
	var ae *apiError
	status := http.StatusInternalServerError
	if errors.As(err, &ae) {
		status = ae.status
	} else if errors.Is(err, errNotFound) {
		status = http.StatusNotFound
	}
	w.WriteHeader(status)
	render(w, errorPage, map[string]any{"Title": "Error", "Err": err.Error()})
}

// render draws a page with the signed-in user's header: who they are, the workspace
// they're in and a switcher.
func (s *server) render(w http.ResponseWriter, r *http.Request, t *template.Template, data map[string]any) {
	if p, ok := principalFrom(r.Context()); ok {
		workspaces, _ := s.workspacesFor(r.Context(), p.User.ID)
		data["Me"] = map[string]any{"User": p.User, "Workspace": p.Workspace, "Role": p.Role.String(), "Workspaces": workspaces}
		data["CanEdit"], data["CanAdmin"] = p.Role >= roleDeveloper, p.Role >= roleAdmin
	}
	// Messages from the form that led here.
	data["Flash"], data["FormErr"] = r.URL.Query().Get("flash"), r.URL.Query().Get("error")
	render(w, t, data)
}

func render(w http.ResponseWriter, t *template.Template, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.ExecuteTemplate(w, "layout", data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func num(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.1f", *v)
}

func maskPassword(s, password string) string {
	if password == "" {
		return s
	}
	return strings.ReplaceAll(s, password, "••••••")
}

func sortedKeys(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return t.Format("Jan 2")
	}
}

func page(content string) *template.Template {
	funcs := template.FuncMap{"list": func(v ...string) []string { return v }, "ago": ago, "inProgress": inProgress, "duration": duration, "num": num, "bytes": humanBytes,
		"utc": func(t time.Time) string { return t.UTC().Format("Jan 2 15:04 UTC") }, "join": strings.Join,
		"dict": func(kv ...any) map[string]any { // arguments for a sub-template
			m := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i].(string)] = kv[i+1]
			}
			return m
		}}
	// Separate parses, so a page's "crumbs" can replace the layout's default.
	layout := template.Must(template.New("").Funcs(funcs).Parse(layoutHTML))
	return template.Must(layout.Parse(content))
}

var (
	homePage       = page(homeHTML)
	envPage        = page(envHTML)
	servicePage    = page(serviceHTML)
	deploymentPage = page(deploymentHTML)
	runPage        = page(runHTML)
	errorPage      = page(`{{define "content"}}<h1>Something's wrong</h1><p class="err">{{.Err}}</p><p><a href="/">← Projects</a></p>{{end}}`)
)

const layoutHTML = `{{define "layout"}}<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
{{if .Refresh}}<noscript><meta http-equiv="refresh" content="2"></noscript>{{end}}
<title>{{.Title}} · neocloud</title>
<style>
  :root { --bg: #fafafa; --fg: #18181b; --muted: #71717a; --line: #e4e4e7; --card: #fff;
          --ok: #15803d; --ok-bg: #dcfce7; --bad: #b91c1c; --bad-bg: #fee2e2;
          --busy: #a16207; --busy-bg: #fef9c3; --link: #4338ca; --tab: #f4f4f5; --series-1: #2a78d6; }
  @media (prefers-color-scheme: dark) {
    :root { --bg: #09090b; --fg: #f4f4f5; --muted: #a1a1aa; --line: #27272a; --card: #18181b;
            --ok: #4ade80; --ok-bg: #052e16; --bad: #f87171; --bad-bg: #450a0a;
            --busy: #facc15; --busy-bg: #422006; --link: #a5b4fc; --tab: #27272a; --series-1: #3987e5; }
  }
  * { box-sizing: border-box; }
  body { margin: 0; background: var(--bg); color: var(--fg); font: 15px/1.5 system-ui, -apple-system, sans-serif; }
  header { border-bottom: 1px solid var(--line); background: var(--card); }
  header div, main { max-width: 64rem; margin: 0 auto; padding: 0 1rem; }
  header div { display: flex; align-items: center; justify-content: space-between; height: 3.25rem; gap: 1rem; }
  .brand { font-weight: 700; color: var(--fg); text-decoration: none; letter-spacing: -.01em; }
  .crumbs { color: var(--muted); font-size: .9rem; overflow-wrap: anywhere; } .crumbs a { color: var(--muted); }
  main { padding-top: 1.5rem; padding-bottom: 3rem; }
  h1 { font-size: 1.5rem; margin: 0 0 1rem; display: flex; gap: .6rem; align-items: center; flex-wrap: wrap; }
  h2 { font-size: 1rem; margin: 2rem 0 .6rem; }
  a { color: var(--link); }
  .card { background: var(--card); border: 1px solid var(--line); border-radius: 10px; overflow-x: auto; }
  table { border-collapse: collapse; width: 100%; }
  th, td { text-align: left; padding: .6rem .9rem; border-bottom: 1px solid var(--line); white-space: nowrap; }
  th { font-weight: 500; color: var(--muted); font-size: .8rem; }
  tr:last-child td { border-bottom: 0; }
  td.wrap { white-space: normal; } .err { color: var(--bad); font-size: .9rem; }
  .muted { color: var(--muted); }
  .badge { display: inline-block; padding: .05rem .5rem; border-radius: 999px; font-size: .78rem; font-weight: 600;
           background: var(--line); color: var(--muted); }
  .badge.live, .badge.ready { background: var(--ok-bg); color: var(--ok); }
  .tiles { display: grid; grid-template-columns: repeat(auto-fill, minmax(11rem, 1fr)); gap: .6rem; }
  .tile { background: var(--card); border: 1px solid var(--line); border-radius: 10px; padding: .7rem .8rem .5rem; }
  .tile .label { color: var(--muted); font-size: .8rem; } .tile .value { font-size: 1.25rem; font-weight: 600; }
  .spark { width: 100%; height: 44px; display: block; overflow: visible; }
  .spark polyline { fill: none; stroke: var(--series-1); stroke-width: 2; stroke-linejoin: round; stroke-linecap: round; vector-effect: non-scaling-stroke; }
  .spark .base { stroke: var(--line); stroke-width: 1; vector-effect: non-scaling-stroke; }
  .spark .hit { fill: transparent; } .spark .hit:hover { fill: var(--line); fill-opacity: .6; }
  .console input { flex: 1; font: 13px ui-monospace, SFMono-Regular, Menlo, monospace; padding: .4rem .6rem;
                   border: 1px solid var(--line); border-radius: 8px; background: var(--card); color: var(--fg); }
  .badge.failed { background: var(--bad-bg); color: var(--bad); }
  .badge.awaiting_approval { background: var(--busy-bg); color: var(--busy); outline: 1px dashed var(--busy); }
  .badge.queued, .badge.building, .badge.deploying, .badge.provisioning { background: var(--busy-bg); color: var(--busy); }
  .type { font-size: .78rem; color: var(--muted); border: 1px solid var(--line); border-radius: 6px; padding: 0 .4rem; }
  .tabs { display: flex; gap: .4rem; flex-wrap: wrap; margin: 0 0 1.2rem; }
  .tabs a { padding: .3rem .8rem; border-radius: 8px; text-decoration: none; color: var(--fg); background: var(--tab); font-size: .9rem; }
  .tabs a.on { background: var(--fg); color: var(--bg); }
  dl { display: grid; grid-template-columns: max-content 1fr; gap: .4rem 1.2rem; margin: 0; padding: .9rem; }
  dt { color: var(--muted); } dd { margin: 0; overflow-wrap: anywhere; }
  pre { background: var(--card); border: 1px solid var(--line); border-radius: 10px; padding: .9rem; overflow: auto;
        font: 12.5px/1.5 ui-monospace, SFMono-Regular, Menlo, monospace; }
  pre.log { max-height: 32rem; white-space: pre-wrap; word-break: break-word; }
  code { font: 13px ui-monospace, SFMono-Regular, Menlo, monospace; }
  .actions { display: flex; gap: .5rem; flex-wrap: wrap; margin: 0 0 1rem; }
  .actions form { margin: 0; }
  button { font: inherit; font-size: .88rem; padding: .35rem .9rem; border-radius: 8px; border: 1px solid var(--line);
           background: var(--card); color: var(--fg); cursor: pointer; }
  button.primary { background: var(--fg); color: var(--bg); border-color: var(--fg); }
  .empty { text-align: center; padding: 2.5rem 1rem; } .empty pre { display: inline-block; text-align: left; }
  .me { display: flex; gap: .6rem; align-items: center; font-size: .88rem; flex-wrap: wrap; justify-content: flex-end; }
  .me form { margin: 0; } .me select { font: inherit; padding: .2rem .4rem; border-radius: 6px; border: 1px solid var(--line); background: var(--card); color: var(--fg); }
  button.link { border: 0; background: none; padding: 0; color: var(--link); cursor: pointer; font-size: .88rem; }
  .auth { max-width: 24rem; margin: 3rem auto; } .auth input { width: 100%; margin: .2rem 0 .8rem; padding: .5rem .6rem; font: inherit;
    border: 1px solid var(--line); border-radius: 8px; background: var(--card); color: var(--fg); }
  .auth label { font-size: .88rem; color: var(--muted); } .auth button { width: 100%; padding: .55rem; }
  .flash { background: var(--busy-bg); color: var(--busy); padding: .5rem .9rem; border-radius: 8px; margin-bottom: 1rem; }
  .flash.bad { background: var(--bad-bg); color: var(--bad); }
  [hidden] { display: none !important; }
  input:not([type=checkbox]):not([type=radio]):not([type=file]), select, textarea { font: inherit; font-size: .9rem; padding: .4rem .6rem;
    border: 1px solid var(--line); border-radius: 8px; background: var(--card); color: var(--fg); min-width: 0; }
  input[type=file] { font: inherit; font-size: .88rem; max-width: 100%; }
  textarea { width: 100%; min-height: 5.5rem; font: 13px/1.5 ui-monospace, SFMono-Regular, Menlo, monospace; resize: vertical; }
  .form { padding: .9rem; display: flex; flex-wrap: wrap; gap: .7rem; align-items: flex-end; margin: 0; }
  .card > .form + .form, .card > table + .form, .card > p + .form { border-top: 1px solid var(--line); }
  .form label { display: flex; flex-direction: column; gap: .25rem; font-size: .8rem; color: var(--muted); }
  .form label.check { flex-direction: row; align-items: center; gap: .4rem; font-size: .88rem; padding-bottom: .45rem; }
  .form .grow { flex: 1 1 14rem; } .form .full { flex-basis: 100%; }
  .form .hint { flex-basis: 100%; margin: 0; font-size: .85rem; color: var(--muted); }
  .card > p.pad { margin: 0; padding: .8rem .9rem; }
  details.panel { background: var(--card); border: 1px solid var(--line); border-radius: 10px; margin: .6rem 0 1rem; }
  details.panel > summary { cursor: pointer; padding: .55rem .9rem; font-weight: 500; font-size: .92rem; }
  details.panel[open] > summary { border-bottom: 1px solid var(--line); }
  details.reveal { display: inline; } details.reveal > summary { cursor: pointer; color: var(--muted); display: inline; list-style: none; }
  details.reveal > summary::-webkit-details-marker { display: none; } details.reveal[open] > summary { display: none; }
  button.danger { color: var(--bad); border-color: var(--bad); }
  button:disabled { opacity: .55; cursor: progress; }
  td.end { text-align: right; width: 1%; }
  h3 { font-size: .9rem; margin: 1.2rem 0 .5rem; color: var(--muted); font-weight: 500; }
</style>
</head>
<body{{if .Topics}} data-topics="{{.Topics}}"{{end}}{{if .Refresh}} data-live="1"{{end}}>
<header><div><span><a class="brand" href="/">neocloud</a> <span class="crumbs">{{template "crumbs" .}}</span></span>
{{with .Me}}<span class="me">
  <form method="post" action="/workspace/switch"><select name="slug" onchange="this.form.submit()" aria-label="Workspace">
    {{range .Workspaces}}<option value="{{.Slug}}"{{if eq .ID $.Me.Workspace.ID}} selected{{end}}>{{.Name}}</option>{{end}}
    <option value="+new">+ New workspace</option></select></form>
  <a href="/workspace">{{.Role}}</a> · <span class="muted">{{.User.Email}}</span>
  <form method="post" action="/logout"><button class="link">Sign out</button></form>
</span>{{end}}</div></header>
<main>{{with .FormErr}}<div class="flash bad" role="alert">{{.}}</div>{{end}}{{with .Flash}}<div class="flash" role="status">{{.}}</div>{{end}}
{{template "content" .}}</main>
<script>for (const el of document.querySelectorAll("pre.log")) el.scrollTop = el.scrollHeight;</script>
<script src="/assets/dashboard.js" defer></script>
<script src="/assets/live.js" defer></script>
</body>
</html>{{end}}
{{define "crumbs"}}{{end}}
{{define "vars"}}<div class="card">{{if .Vars}}<table>{{range .Vars}}<tr><td><code>{{.Key}}</code></td>
  <td class="wrap">{{if .Value}}<details class="reveal"><summary>•••••• show</summary><code>{{.Value}}</code></details>{{else if $.Edit}}<span class="muted">(empty)</span>{{end}}</td>
  {{if $.Edit}}<td class="end"><form method="post" action="{{$.Action}}" style="margin:0" onsubmit="return confirm('Remove ' + {{.Key}} + '? Live services that use it redeploy.')">
    <input type="hidden" name="unset" value="{{.Key}}"><input type="hidden" name="back" value="{{$.Back}}"><button class="link">Remove</button></form></td>{{end}}</tr>{{end}}</table>
{{else}}<p class="pad muted">No {{.What}} variables yet.</p>{{end}}
{{if .Edit}}<form class="form" method="post" action="{{.Action}}"><input type="hidden" name="back" value="{{.Back}}">
  <label class="full"><span>Add or change: one <code>KEY=value</code> per line, or paste a .env file</span><textarea name="set" required spellcheck="false" placeholder="APP_ENV=production&#10;LOG_LEVEL=info"></textarea></label>
  <button class="primary">Save {{.What}} variables</button><p class="hint" style="flex-basis:auto">Live services that use them redeploy with the new values.</p></form>{{end}}</div>{{end}}`

const homeHTML = `{{define "content"}}
<h1>Projects <span class="badge {{if .Healthy}}live{{else}}failed{{end}}">{{if .Healthy}}platform healthy{{else}}platform degraded{{end}}</span></h1>
{{if .Rows}}
<div class="card"><table>
<tr><th>Project</th><th>Environments</th><th>Services</th><th>Running</th></tr>
{{range .Rows}}<tr>
  <td><a href="/p/{{.Project.Name}}"><strong>{{.Project.Name}}</strong></a></td>
  <td>{{$p := .Project.Name}}{{range $i, $e := .Project.Environments}}{{if $i}} · {{end}}<a href="/p/{{$p}}/{{$e.Name}}">{{$e.Name}}</a>{{end}}</td>
  <td>{{.Services}}</td><td>{{.Live}}</td>
</tr>{{end}}
</table></div>
{{else}}
<div class="card empty">
  <p><strong>No projects yet.</strong> Create one below, then add an app and deploy it from a folder, a Git repository or GitHub.</p>
  <p class="muted">Or, from any app folder: <code>neo deploy</code></p>
</div>
{{end}}
{{if .CanEdit}}<details class="panel" id="new-project"{{if not .Rows}} open{{end}}><summary>New project</summary>
<form class="form" method="post" action="/projects">
  <label class="grow">Name<input name="name" required autocomplete="off" placeholder="shop" pattern="[a-z0-9]([a-z0-9\-]{0,38}[a-z0-9])?" title="lowercase letters, digits and dashes"></label>
  <label>First environment<input name="environment" placeholder="production" pattern="[a-z0-9]([a-z0-9\-]{0,38}[a-z0-9])?" title="lowercase letters, digits and dashes"></label>
  <button class="primary">Create project</button>
  <p class="hint">A project holds environments (production, staging...), each with its own services, variables and private network.</p>
</form></details>{{end}}
{{if not .Healthy}}<h2>Platform checks</h2><div class="card"><table>{{range $k, $v := .Checks}}<tr><td>{{$k}}</td><td class="wrap">{{$v}}</td></tr>{{end}}</table></div>{{end}}
{{end}}`

const envHTML = `{{define "crumbs"}}<a href="/">projects</a> / {{.Project.Name}}{{end}}
{{define "content"}}{{$base := printf "/p/%s/%s" .Project.Name .Env.Name}}
<h1>{{.Project.Name}}</h1>
<nav class="tabs">{{range .Project.Environments}}<a href="/p/{{$.Project.Name}}/{{.Name}}" class="{{if eq .Name $.Env.Name}}on{{end}}">{{.Name}}{{if .IsDefault}} ★{{end}}{{if .Protected}} 🔒{{end}}{{if .ExpiresAt}} ⏳{{end}}</a>{{end}}
{{if .CanEdit}}<a href="#new-environment" onclick="document.getElementById('new-environment').open = true">+ New environment</a>{{end}}</nav>
{{if .CanEdit}}<details class="panel" id="new-environment"><summary>New environment</summary>
<form class="form" method="post" action="/p/{{.Project.Name}}/environments"><input type="hidden" name="back" value="{{$base}}">
  <label class="grow">Name<input name="name" required autocomplete="off" placeholder="staging" pattern="[a-z0-9]([a-z0-9\-]{0,38}[a-z0-9])?" title="lowercase letters, digits and dashes"></label>
  <label>Start from<select name="from"><option value="">nothing (empty)</option>{{range .Project.Environments}}<option value="{{.Name}}">a copy of {{.Name}}</option>{{end}}</select></label>
  <label>Delete it after<select name="ttl"><option value="">never</option><option value="24h">1 day</option><option value="48h">2 days</option><option value="7d">7 days</option></select></label>
  <label class="check"><input type="checkbox" name="default" value="1"> make it the default</label>
  <button class="primary">Create environment</button>
  <p class="hint">A copy gets the services, variables, volumes and links, with fresh, empty databases; deploy its apps to start them. One with a lifetime is a preview: it's deleted with everything in it, databases included.</p>
</form></details>{{end}}
<p class="muted">{{if .Env.IsDefault}}Default environment: its apps get the short URLs. {{end}}Services reach each other by name on this environment's private network.</p>
{{if .Env.Protected}}<p class="flash">🔒 Protected: deployments here wait for an admin's approval, and nothing can be deleted.</p>{{end}}
{{with .Env.ExpiresAt}}<p class="flash">⏳ Preview environment: deleted with everything in it {{utc .}}. Change that under Environment settings.</p>{{end}}
{{if .Approvals}}<h2>Awaiting approval</h2><div class="card"><table>
<tr><th>Deployment</th><th>Environment</th><th>Service</th><th>Trigger</th><th>Requested</th></tr>
{{range .Approvals}}<tr><td><a href="/deployments/{{.ID}}"><code>{{.ID}}</code></a></td><td>{{.Environment}}</td><td>{{.Service}}</td><td class="muted">{{.Trigger}}</td><td class="muted">{{ago .CreatedAt}}</td></tr>{{end}}
</table></div>{{end}}
<h2>Services</h2>
{{if .Services}}
<div class="card"><table>
<tr><th>Service</th><th>Type</th><th>Status</th><th>URL / private address</th><th>Last deploy</th></tr>
{{range .Services}}<tr>
  <td><a href="/p/{{$.Project.Name}}/{{$.Env.Name}}/{{.Name}}"><strong>{{.Name}}</strong></a></td>
  <td><span class="type">{{.Type}}{{if .Engine}} · {{.Engine}} {{.Version}}{{end}}</span></td>
  <td><span class="badge {{.Status}}" data-service="{{.ID}}">{{.Status}}</span></td>
  <td>{{if and .URL .Live}}<a href="{{.URL}}" target="_blank">{{.URL}}</a>{{else if .Schedule}}<code class="muted">{{.Schedule}}</code> <span class="muted">UTC</span>{{else}}<code class="muted">{{.PrivateHost}}</code>{{end}}</td>
  <td class="muted">{{with .Latest}}{{ago .CreatedAt}}{{end}}</td>
</tr>{{end}}
</table></div>
{{else}}<div class="card empty"><p class="muted">No services in {{.Env.Name}} yet.{{if .CanEdit}} Add an app or a database below.{{end}}</p></div>{{end}}
{{if .CanEdit}}<details class="panel" id="new-service"{{if not .Services}} open{{end}}><summary>New service</summary>
<form class="form" method="post" action="{{$base}}/services">
  <label>Kind<select name="kind" id="svc-kind">
    <optgroup label="Your code"><option value="app">App: serves HTTP and gets a URL</option><option value="worker">Worker: runs in the background</option><option value="cron">Scheduled job (cron)</option></optgroup>
    <optgroup label="Managed">{{range .Engines}}<option value="{{.Type}}" data-versions="{{join .Versions ","}}">{{.Name}} ({{.Category}})</option>{{end}}</optgroup>
  </select></label>
  <label class="grow">Name<input name="name" autocomplete="off" placeholder="web" pattern="[a-z0-9]([a-z0-9\-]{0,38}[a-z0-9])?" title="lowercase letters, digits and dashes"></label>
  <label data-for="cron">Schedule (UTC)<input name="schedule" placeholder="0 3 * * *"></label>
  <label class="grow" data-for="code">Start command (optional)<input name="start_command" placeholder="detected from the code, e.g. npm start"></label>
  <label data-for="app">Healthcheck path (optional)<input name="healthcheck_path" placeholder="/up"></label>
  <label data-for="engine" hidden>Version<select name="version"><option value="">latest</option></select></label>
  <label data-for="engine" hidden>Give its variables to<select name="link"><option value="">no service yet</option>{{range .Apps}}<option>{{.}}</option>{{end}}</select></label>
  <label data-for="engine" hidden>Variable prefix (optional)<input name="prefix" placeholder="e.g. CACHE"></label>
  <button class="primary">Create service</button>
  <p class="hint">Apps, workers and jobs are deployed next, from a folder, an archive, a Git repository or GitHub. Managed services are ready in seconds; their name defaults to the engine's.</p>
</form></details>{{end}}
<h2 id="variables">Variables</h2>
<p class="muted">Every service in {{.Env.Name}} gets the project's shared variables, then {{.Env.Name}}'s, then its own; later ones win. Values can reference others, like <code>${{"{{"}}postgres.DATABASE_URL}}</code> or <code>${{"{{"}}shared.KEY}}</code>.</p>
<h3>Shared by every environment of {{.Project.Name}}</h3>
{{template "vars" (dict "Vars" .Shared "Edit" .CanEdit "Action" (printf "/p/%s/variables" .Project.Name) "Back" $base "What" "shared")}}
<h3>{{.Env.Name}} only</h3>
{{template "vars" (dict "Vars" .EnvVars "Edit" .CanEdit "Action" (print $base "/variables") "Back" $base "What" (print .Env.Name))}}
{{if .CanEdit}}<h2 id="settings">Environment settings</h2>
<div class="card">
<form class="form" method="post" action="{{$base}}/settings">
  <label class="grow">Name<input name="name" value="{{.Env.Name}}" required pattern="[a-z0-9]([a-z0-9\-]{0,38}[a-z0-9])?" title="lowercase letters, digits and dashes"></label><button>Rename</button>
  <p class="hint">Its apps' URLs follow, without restarting anything.</p></form>
{{if not .Env.IsDefault}}<form class="form" method="post" action="{{$base}}/settings"><input type="hidden" name="default" value="1">
  <button>Make {{.Env.Name}} the default</button><p class="hint" style="flex-basis:auto">Its apps get the short URLs, and the CLI uses it when <code>-e</code> is left out.</p></form>
<form class="form" method="post" action="{{$base}}/settings">
  <label>Lifetime<select name="ttl"><option value="">permanent</option><option value="24h">delete in 1 day</option><option value="48h">delete in 2 days</option><option value="7d">delete in 7 days</option></select></label>
  <button>Set lifetime</button><p class="hint" style="flex-basis:auto">{{with .Env.ExpiresAt}}Currently deleted {{utc .}}.{{else}}Currently permanent.{{end}}</p></form>{{end}}
{{if .CanAdmin}}<form class="form" method="post" action="{{$base}}/settings">
  {{if .Env.Protected}}<input type="hidden" name="protected" value="0"><button>Unprotect</button>{{else}}<input type="hidden" name="protected" value="1"><button>Protect {{.Env.Name}}</button>{{end}}
  <p class="hint" style="flex-basis:auto">Protected environments make every deployment wait for an admin's approval, and refuse deletes and restores.</p></form>
{{if gt (len .Project.Environments) 1}}<form class="form" method="post" action="{{$base}}/delete" onsubmit="return confirm('Delete ' + {{.Env.Name}} + '? Every service in it stops, and its databases and volumes are deleted.')">
  <button class="danger">Delete {{.Env.Name}}</button><p class="hint" style="flex-basis:auto">Stops its services and deletes its databases and volumes.{{if .Env.IsDefault}} The oldest other environment becomes the default.{{end}}</p></form>{{end}}
<form class="form" method="post" action="/p/{{.Project.Name}}/delete"><input type="hidden" name="back" value="{{$base}}">
  <label class="grow">Type <strong>{{.Project.Name}}</strong> to delete the whole project<input name="confirm" required autocomplete="off"></label>
  <button class="danger">Delete project</button></form>{{end}}
</div>{{end}}
{{end}}`

const serviceHTML = `{{define "crumbs"}}<a href="/">projects</a> / <a href="/p/{{.Svc.Project}}/{{.Svc.Environment}}">{{.Svc.Project}}</a> / {{.Svc.Environment}}{{end}}
{{define "content"}}{{$svc := printf "/p/%s/%s/%s" .Svc.Project .Svc.Environment .Svc.Name}}
<h1>{{.Svc.Name}} <span class="type">{{.Svc.Type}}{{if .Svc.Engine}} · {{.Svc.Engine}} {{.Svc.Version}}{{end}}</span> <span class="badge {{.Svc.Status}}" data-service="{{.Svc.ID}}"{{if .Svc.Engine}} data-reload="1"{{end}}>{{.Svc.Status}}</span></h1>
{{if .Svc.Error}}<p class="{{if eq .Svc.Status "provisioning"}}muted{{else}}err{{end}}">{{.Svc.Error}}</p>{{end}}
{{if and .Svc.Engine (ne .Svc.Status "provisioning")}}<div class="actions"><form method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/restart"><button{{if eq .Svc.Status "failed"}} class="primary"{{end}}>Restart</button></form>
  <span class="muted">{{if eq .Svc.Status "failed"}}Starts it again on its data.{{else}}Recreates its container on the same data (a few seconds' outage).{{end}}</span></div>{{end}}
{{if not .Svc.Engine}}<div class="actions">
  {{if and .Svc.Live (eq .Svc.Type "cron")}}<form method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/run"><button class="primary">Run now</button></form>{{end}}
  {{if .Svc.Live}}<form method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/redeploy"><button{{if ne .Svc.Type "cron"}} class="primary"{{end}}>Redeploy</button></form>{{end}}
  {{if and .Svc.Live .Svc.Live.HasSource}}<form method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/rebuild"><button>Rebuild</button></form>{{end}}
</div>{{end}}
<div class="card"><dl>
  {{if .Svc.URL}}<dt>Public URL</dt><dd>{{if .Svc.Live}}<a href="{{.Svc.URL}}" target="_blank">{{.Svc.URL}}</a>{{else}}<span class="muted">{{.Svc.URL}} (not live)</span>{{end}}</dd>{{end}}
  {{if .Svc.Domains}}<dt>Custom domains</dt><dd>{{range $i, $d := .Svc.Domains}}{{if $i}}, {{end}}{{if $.Svc.Live}}<a href="https://{{$d}}" target="_blank">{{$d}}</a>{{else}}{{$d}}{{end}}{{end}}</dd>{{end}}
  {{if .Svc.URL}}<dt>HTTPS</dt><dd class="muted">every domain is also served over HTTPS; trust the local CA with <code>neo ca</code></dd>{{end}}
  <dt>Private address</dt><dd><code>{{.Svc.PrivateHost}}</code> within {{.Svc.Environment}}</dd>
  {{with .Svc.RunsOn}}<dt>Runs on</dt><dd>{{range $i, $n := .}}{{if $i}}, {{end}}<code>{{$n}}</code>{{end}}</dd>{{end}}
  {{if gt .Svc.Replicas 1}}<dt>Replicas</dt><dd>{{.Svc.Replicas}}, load-balanced by the edge router</dd>{{end}}
  {{if .MaskedURL}}<dt>From your Mac</dt><dd><code>{{.MaskedURL}}</code>{{with .Svc.ConnURL}}<br><details class="reveal"><summary>show the full URL</summary><code>{{.}}</code></details>{{end}}</dd>{{end}}
  {{if .Svc.Schedule}}<dt>Schedule</dt><dd><code>{{.Svc.Schedule}}</code> (UTC){{with .Svc.NextRun}} · next run {{utc .}}{{end}}</dd>{{end}}
  {{if .Svc.StartCommand}}<dt>{{if eq .Svc.Type "cron"}}Command{{else}}Start command{{end}}</dt><dd><code>{{.Svc.StartCommand}}</code></dd>{{end}}
  {{if .Svc.HealthcheckPath}}<dt>Healthcheck</dt><dd><code>{{.Svc.HealthcheckPath}}</code> must return 2xx/3xx</dd>{{end}}
  {{if .Svc.Volumes}}<dt>Volumes</dt><dd>{{range $i, $v := .Svc.Volumes}}{{if $i}}, {{end}}<code>{{$v.Path}}</code>{{end}}</dd>{{end}}
  {{if .Svc.PreDeploy}}<dt>Pre-deploy</dt><dd><code>{{.Svc.PreDeploy}}</code></dd>{{end}}
  {{if .Svc.Links}}<dt>Linked to</dt><dd>{{range $i, $l := .Svc.Links}}{{if $i}}, {{end}}<a href="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$l.Target}}">{{$l.Target}}</a>{{if $l.Prefix}} <span class="muted">({{$l.Prefix}}_*)</span>{{end}}{{end}}</dd>{{end}}
  {{if .Svc.Engine}}<dt>Used by</dt><dd>{{range $i, $u := .Svc.LinkedBy}}{{if $i}}, {{end}}<a href="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$u}}">{{$u}}</a>{{else}}<span class="muted">nothing linked yet</span>{{end}}</dd>{{end}}
</dl></div>
{{if and (not .Svc.Engine) .CanEdit}}<details class="panel" id="deploy"{{if not .Svc.Live}} open{{end}}><summary>{{if .Svc.Live}}Deploy new code{{else}}Deploy{{end}}</summary>
<form class="form" id="deploy-folder" method="post" enctype="multipart/form-data" action="{{$svc}}/deploy">
  <label class="grow">A folder on this computer<input type="file" name="files" webkitdirectory multiple required></label>
  <button class="primary">Upload and deploy</button>
  <p class="hint" data-status>Skips what its <code>.gitignore</code> lists (or, without one, <code>.git</code>, <code>node_modules</code>, <code>vendor</code> and <code>.env</code>). Built with its Dockerfile, or detected: Node, Python, PHP/Laravel, Go, Ruby and more.</p>
</form>
<form class="form" method="post" enctype="multipart/form-data" action="{{$svc}}/deploy">
  <label class="grow">Or an archive<input type="file" name="archive" accept=".zip,.tar.gz,.tgz" required></label>
  <button>Upload and deploy</button><p class="hint">A .zip or .tar.gz, like GitHub's "Download ZIP". Up to 512 MB.</p>
</form>
<form class="form" method="post" action="{{$svc}}/deploy">
  <label class="grow">Or a public Git repository<input name="git_url" type="url" required placeholder="https://github.com/owner/repo"></label>
  <label>Branch or tag<input name="git_ref" placeholder="default branch"></label>
  <button>Clone and deploy</button>{{if .GitHub}}<p class="hint">To deploy on every push, or from a private repository, link it under GitHub below.</p>{{end}}
</form>
<p class="pad muted" style="border-top:1px solid var(--line)">From a terminal: <code>neo deploy -p {{.Svc.Project}} -e {{.Svc.Environment}} -s {{.Svc.Name}}</code></p>
</details>{{end}}
{{if .CanPITR}}<h2 id="pitr">Point-in-time restore</h2>
<div class="card">{{if .Svc.PITR}}{{with .PITR}}<dl>
  <dt>Archiving</dt><dd>{{if .Provisioning}}restarting to archive the log…{{else}}{{.Archived}} log segments shipped{{with .Latest}}, the last {{ago .}}{{end}}{{if .Failed}} <span class="err">· {{.Failed}} failed</span>{{end}}{{end}}</dd>
  <dt>Restorable</dt><dd>{{with .Earliest}}any moment from {{utc .}} to now{{else}}not yet: waiting for the first base backup{{end}}</dd>
  <dt>Base backups</dt><dd>{{len .BaseBackups}} <span class="muted">(daily; a week is kept)</span></dd>
</dl>
{{if .Earliest}}<form class="actions console" method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/pitr/restore" style="margin:.6rem 0 0">
  <input type="datetime-local" name="time" value="{{$.RestoreDefault}}" step="1" required style="max-width:15rem"><span class="muted">UTC</span>
  <input name="name" placeholder="new database name (default {{$.Svc.Name}}-MMDD-HHMM)" style="max-width:18rem"><button class="primary">Restore into a new database</button></form>
<p class="muted">The restore is a new database in this environment; {{$.Svc.Name}} keeps running unchanged. Link it to a service once it looks right.</p>{{end}}
{{else}}<p class="err">{{.PITRErr}}</p>{{end}}
<form method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/pitr" style="margin:.4rem 0 0" onsubmit="return confirm('Turn off point-in-time restore? Its archive is deleted.')"><input type="hidden" name="enabled" value="0"><button class="link">Turn off</button></form>
{{else}}<p>Archive the log continuously, so this database can be restored to any moment of the last week (to within a minute), not just its backups.</p>
<form method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/pitr" style="margin:0"><input type="hidden" name="enabled" value="1"><button class="primary">Turn on point-in-time restore</button></form>
<p class="muted">The database restarts once (a few seconds) to start archiving.</p>{{end}}</div>
{{end}}
{{if .GitHub}}<h2>GitHub</h2>
{{with .Svc.Repo}}<div class="card"><dl>
  <dt>Repository</dt><dd><a href="https://github.com/{{.Repo}}" target="_blank">{{.Repo}}</a>{{with .RootDir}} <span class="muted">/{{.}}</span>{{end}}</dd>
  <dt>Deploys</dt><dd>every push to <code>{{.Branch}}</code></dd>
  <dt>Previews</dt><dd>{{if .Previews}}a preview environment for each pull request into <code>{{.Branch}}</code>{{else}}<span class="muted">off</span>{{end}}</dd>
  {{if .WaitForCI}}<dt>CI</dt><dd>pushes deploy once the commit's checks pass</dd>{{end}}
</dl><div class="actions" style="margin:.6rem 0 0">
  <form method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/github/deploy" class="console" style="margin:0"><input name="ref" placeholder="branch, tag or commit (default {{.Branch}})" style="max-width:18rem"><button>Deploy from GitHub</button></form>
  <form method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/github/unlink" style="margin:0"><button class="link">Unlink</button></form></div>
<p class="muted" style="margin:.4rem 0 0">Skip a push with <code>[skip deploy]</code> in the commit message.</p></div>
{{else}}{{if .CanLink}}<form class="card" method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/github" style="padding:.8rem">
  <div class="actions console" style="margin:0 0 .6rem"><input name="repo" list="repos" placeholder="owner/repo" required>
  <datalist id="repos">{{range .Repos}}<option value="{{.FullName}}">{{end}}</datalist>
  <input name="branch" placeholder="branch (default branch)" style="max-width:12rem"><input name="dir" placeholder="subdirectory (optional)" style="max-width:12rem"></div>
  <label class="muted" style="display:inline-flex;gap:.4rem;align-items:center;margin:0 1rem .6rem 0"><input type="checkbox" name="previews" value="1"> a preview environment for each pull request</label>
  <label class="muted" style="display:inline-flex;gap:.4rem;align-items:center;margin:0 1rem .6rem 0"><input type="checkbox" name="wait_for_ci" value="1"> wait for CI to pass</label>
  <button class="primary">Link and deploy</button></form>
{{else}}<p class="muted">Connect GitHub on the <a href="/workspace#github">workspace page</a> to deploy this service on every push.</p>{{end}}{{end}}
{{end}}
{{if .Runs}}
<h2>Runs</h2>
<div class="card"><table>
<tr><th>Run</th><th>Status</th><th>Trigger</th><th>Started</th><th>Duration</th><th>Exit</th></tr>
{{range .Runs}}<tr>
  <td><a href="/runs/{{.ID}}"><code>{{.ID}}</code></a></td>
  <td><span class="badge {{if eq .Status "succeeded"}}live{{else if eq .Status "running"}}building{{else}}failed{{end}}">{{.Status}}</span></td>
  <td class="muted">{{.Trigger}}</td><td class="muted">{{ago .StartedAt}}</td>
  <td class="muted">{{duration .StartedAt .FinishedAt}}</td><td class="muted">{{with .ExitCode}}{{.}}{{end}}</td>
</tr>{{end}}
</table></div>
{{else if and .Svc.Live (eq .Svc.Type "cron")}}<h2>Runs</h2><p class="muted">No runs yet.{{with .Svc.NextRun}} The first is due {{utc .}}.{{end}}</p>{{end}}
{{if .Deployments}}
<h2>Deployments</h2>
<div class="card"><table>
<tr><th>Deployment</th><th>Status</th><th>Trigger</th><th>Created</th><th></th></tr>
{{range .Deployments}}<tr>
  <td><a href="/deployments/{{.ID}}"><code>{{.ID}}</code></a></td>
  <td><span class="badge {{.Status}}" data-deployment="{{.ID}}">{{.Status}}</span></td>
  <td class="muted">{{.Trigger}}{{if .RollbackOf}} of {{.RollbackOf}}{{end}}</td>
  <td class="muted">{{ago .CreatedAt}}</td>
  <td class="wrap err">{{.Error}}</td>
</tr>{{end}}
</table></div>
{{end}}
{{if not .Svc.Engine}}<h2 id="variables">Variables</h2>
{{template "vars" (dict "Vars" .OwnVars "Edit" .CanEdit "Action" (print $svc "/variables") "Back" $svc "What" "service")}}
<p class="muted">Shared and environment-wide variables are on the <a href="/p/{{.Svc.Project}}/{{.Svc.Environment}}#variables">{{.Svc.Environment}} page</a>.
Reference other services' variables with <code>${{"{{"}}postgres.DATABASE_URL}}</code>.</p>
{{if .Env}}<details class="panel"><summary>Everything {{.Svc.Name}} gets ({{len .Env}} variables)</summary><table><tr><th>Variable</th>{{if .CanEdit}}<th>Value</th>{{end}}<th>Source</th></tr>
{{range .Env}}<tr><td><code>{{.Key}}</code></td>{{if $.CanEdit}}<td class="wrap">{{if .Raw}}<code class="muted">{{.Raw}}</code> → {{end}}{{if .Value}}<details class="reveal"><summary>•••••• show</summary><code>{{.Value}}</code></details>{{end}}</td>{{end}}
<td class="muted wrap">{{.Source}}{{if .Problem}} <span class="err">{{.Problem}}</span>{{end}}</td></tr>{{end}}
</table></details>{{end}}
{{if .CanEdit}}<h2 id="settings">Settings</h2>
<form class="card form" method="post" action="{{$svc}}/settings">
  {{if eq .Svc.Type "cron"}}<label>Schedule (UTC)<input name="schedule" value="{{.Svc.Schedule}}" required placeholder="0 3 * * *"></label>{{end}}
  <label class="grow">{{if eq .Svc.Type "cron"}}Command{{else}}Start command{{end}}<input name="start_command" value="{{.Svc.StartCommand}}" placeholder="detected from the code"></label>
  <label class="full">Pre-deploy command<input name="pre_deploy" value="{{.Svc.PreDeploy}}" placeholder="runs once before traffic switches, e.g. php artisan migrate --force"></label>
  {{if eq .Svc.Type "app"}}<label>Healthcheck path<input name="healthcheck_path" value="{{.Svc.HealthcheckPath}}" placeholder="/up"></label>{{end}}
  {{if ne .Svc.Type "cron"}}<label>Replicas<input name="replicas" type="number" min="1" max="10" value="{{or .Svc.Replicas 1}}" style="width:6rem"></label>{{end}}
  <button class="primary">Save</button>{{if .Svc.Live}}<button name="redeploy" value="1">Save and redeploy</button>{{end}}
  <p class="hint">{{if eq .Svc.Type "app"}}With a healthcheck path, a new version must return 2xx/3xx there before it gets traffic. {{end}}A new schedule applies at once; the rest from the next deploy.</p>
</form>{{end}}
<h2 id="links">Databases and caches</h2>
<div class="card">{{if .Svc.Links}}<table>{{range .Svc.Links}}<tr><td><a href="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{.Target}}">{{.Target}}</a></td>
  <td class="muted">{{.Engine}}{{if .Prefix}} · variables prefixed {{.Prefix}}_{{end}}</td>
  {{if $.CanEdit}}<td class="end"><form method="post" action="{{$svc}}/links/{{.Target}}/remove" style="margin:0" onsubmit="return confirm('Unlink ' + {{.Target}} + '? This service loses its variables and redeploys if it\'s live.')"><button class="link">Unlink</button></form></td>{{end}}</tr>{{end}}</table>
{{else}}<p class="pad muted">Nothing linked. Linking a database gives this service its connection variables (<code>DATABASE_URL</code>, <code>REDIS_URL</code>, Laravel's <code>DB_*</code>...).</p>{{end}}
{{if and .CanEdit .LinkChoices}}<form class="form" method="post" action="{{$svc}}/links">
  <label>Link<select name="target">{{range .LinkChoices}}<option>{{.}}</option>{{end}}</select></label>
  <label>Variable prefix (optional)<input name="prefix" placeholder="e.g. CACHE"></label><button>Link</button></form>
{{else if .CanEdit}}<p class="pad muted" style="border-top:1px solid var(--line)">Create a database on the <a href="/p/{{.Svc.Project}}/{{.Svc.Environment}}#new-service">{{.Svc.Environment}} page</a> to link it here.</p>{{end}}</div>
<h2 id="volumes">Volumes</h2>
<div class="card">{{if .Svc.Volumes}}<table>{{range .Svc.Volumes}}<tr><td><code>{{.Path}}</code></td><td class="muted">added {{ago .CreatedAt}}</td>
  {{if $.CanEdit}}<td class="end"><form method="post" action="{{$svc}}/volumes/remove?path={{.Path}}" style="margin:0" onsubmit="return confirm('Remove ' + {{.Path}} + '? Its data is deleted.')"><button class="link">Remove</button></form></td>{{end}}</tr>{{end}}</table>
{{else}}<p class="pad muted">No volumes: the filesystem resets on every deploy.</p>{{end}}
{{if .CanEdit}}<form class="form" method="post" action="{{$svc}}/volumes"><label class="grow">Persistent directory<input name="path" required placeholder="/data"></label><button>Add volume</button>
  <p class="hint">Mounted from the next deploy. Services with volumes run one replica and stop the old version before starting the new one (a short outage).</p></form>{{end}}</div>
{{if eq .Svc.Type "app"}}<h2 id="domains">Custom domains</h2>
<div class="card">{{if .Svc.Domains}}<table>{{range .Svc.Domains}}<tr><td><a href="https://{{.}}" target="_blank">{{.}}</a></td>
  {{if $.CanEdit}}<td class="end"><form method="post" action="{{$svc}}/domains/{{.}}/remove" style="margin:0" onsubmit="return confirm('Remove ' + {{.}} + '?')"><button class="link">Remove</button></form></td>{{end}}</tr>{{end}}</table>
{{else}}<p class="pad muted">None besides {{with .Svc.URL}}<code>{{.}}</code>{{else}}its generated URL{{end}}.</p>{{end}}
{{if .CanEdit}}<form class="form" method="post" action="{{$svc}}/domains"><label class="grow">Hostname<input name="hostname" required placeholder="shop.localhost or www.example.com"></label><button>Add domain</button>
  <p class="hint">Any <code>*.localhost</code> name works in browsers with no DNS setup; others need a DNS record pointing here. Every domain is also served over HTTPS.</p></form>{{end}}</div>{{end}}
{{end}}
{{if .Svc.SettingDefs}}<h2 id="settings">Settings</h2>
{{if .CanEdit}}<form class="card" method="post" action="{{$svc}}/settings">{{else}}<div class="card">{{end}}<table><tr><th>Setting</th><th>Value</th><th>Meaning</th></tr>
{{range .Svc.SettingDefs}}{{$v := index $.Svc.Settings .Key}}<tr><td><code>{{.Key}}</code></td>
<td>{{if not $.CanEdit}}<code>{{$v}}</code>{{else if .Choices}}<select name="setting.{{.Key}}">{{range .Choices}}<option{{if eq . $v}} selected{{end}}>{{.}}</option>{{end}}</select>{{else}}<input name="setting.{{.Key}}" value="{{$v}}" style="width:9rem">{{end}}</td>
<td class="muted wrap">{{.Description}} <span class="muted">(default <code>{{.Default}}</code>)</span></td></tr>{{end}}
</table>{{if .CanEdit}}<div class="form"><button class="primary">Save settings</button><p class="hint" style="flex-basis:auto">They apply right away, without a restart where the engine allows.</p></div></form>{{else}}</div>{{end}}{{end}}
{{if eq .Svc.Engine "postgres"}}<h2 id="replicas">Read replicas</h2>
<div class="card"><p class="pad">{{if .Svc.ReadReplicas}}{{.Svc.ReadReplicas}} streaming at <code>{{.Svc.Name}}-replica</code>; linked services get <code>DATABASE_READ_URL</code> and <code>DB_READ_HOST</code>.{{else}}<span class="muted">None. Hot standbys take read queries off the primary.</span>{{end}}</p>
{{if .CanEdit}}<form class="form" method="post" action="{{$svc}}/settings"><label>Replicas<input name="read_replicas" type="number" min="0" max="5" value="{{.Svc.ReadReplicas}}" style="width:6rem"></label><button>Save</button></form>{{end}}</div>{{end}}
{{if .CanBackup}}<h2 id="backups">Backups</h2>
<div class="actions"><form method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/backup"><button class="primary">Back up now</button></form></div>
{{if .CanEdit}}<form class="card form" method="post" action="{{$svc}}/settings" style="margin-bottom:.8rem">
  <label class="grow">Backup schedule (UTC, cron syntax; empty for none)<input name="backup_schedule" value="{{.Svc.BackupSchedule}}" placeholder="0 3 * * *"></label>
  <label>Keep the newest<input name="backup_retention" type="number" min="1" max="100" value="{{or .Svc.BackupRetention 7}}" style="width:6rem"></label><button>Save schedule</button></form>
{{else}}<p class="muted">{{if .Svc.BackupSchedule}}Scheduled <code>{{.Svc.BackupSchedule}}</code> (UTC), keeping the newest {{.Svc.BackupRetention}}.{{else}}No schedule.{{end}}</p>{{end}}
{{if .Backups}}<div class="card"><table><tr><th>Backup</th><th>Status</th><th>Trigger</th><th>Size</th><th>Started</th><th></th></tr>
{{range .Backups}}<tr><td><code>{{.ID}}</code></td><td><span class="badge {{if eq .Status "completed"}}live{{else if eq .Status "running"}}building{{else}}failed{{end}}">{{.Status}}</span></td>
<td class="muted">{{.Trigger}}</td><td class="muted">{{bytes .SizeBytes}}</td><td class="muted">{{ago .StartedAt}}</td><td class="wrap err">{{.Error}}
{{if and $.CanAdmin (eq .Status "completed")}}<form method="post" action="/backups/{{.ID}}/restore" style="margin:0" onsubmit="return confirm('Replace ' + {{$.Svc.Name}} + '\'s data with this backup? Everything written since is lost.')"><input type="hidden" name="back" value="{{$svc}}"><button class="link">Restore</button></form>{{end}}</td></tr>{{end}}
</table></div>
{{if .CanAdmin}}<details class="panel"><summary>Restore a backup into another database</summary><form class="form" method="post" id="restore-into" onsubmit="this.action = '/backups/' + this.elements.backup.value + '/restore'; return confirm('Replace that database\'s data with this backup?')">
  <input type="hidden" name="back" value="{{$svc}}">
  <label>Backup<select name="backup">{{range .Backups}}{{if eq .Status "completed"}}<option value="{{.ID}}">{{.ID}} · {{ago .StartedAt}}</option>{{end}}{{end}}</select></label>
  <label>Environment<select name="environment">{{range .Environments}}<option{{if eq .Name $.Svc.Environment}} selected{{end}}>{{.Name}}</option>{{end}}</select></label>
  <label>Database<input name="service" value="{{.Svc.Name}}" required></label><button>Restore</button>
  <p class="hint">E.g. production's data into staging's database. The target is overwritten; it must be the same engine.</p></form></details>{{end}}{{end}}{{end}}
{{if .Svc.Engine}}<h2 id="links">Used by</h2>
<div class="card">{{if .Svc.LinkedBy}}<table>{{range .Svc.LinkedBy}}<tr><td><a href="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{.}}">{{.}}</a></td>
  {{if $.CanEdit}}<td class="end"><form method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{.}}/links/{{$.Svc.Name}}/remove" style="margin:0" onsubmit="return confirm('Unlink ' + {{.}} + '? It loses the variables and redeploys if it\'s live.')"><input type="hidden" name="back" value="{{$svc}}"><button class="link">Unlink</button></form></td>{{end}}</tr>{{end}}</table>
{{else}}<p class="pad muted">No service is linked yet.</p>{{end}}
{{with .Injects}}<p class="pad" style="border-top:1px solid var(--line)"><span class="muted">Linked services get</span> {{range .}}<code>{{.}}</code> {{end}}</p>{{end}}
{{if and .CanEdit .LinkChoices}}<form class="form" method="post" action="{{$svc}}/links">
  <label>Give its variables to<select name="service">{{range .LinkChoices}}<option>{{.}}</option>{{end}}</select></label>
  <label>Variable prefix (optional)<input name="prefix" placeholder="e.g. CACHE"></label><button>Link</button></form>{{end}}</div>{{end}}
{{if .Tiles}}<h2>Metrics <span class="muted" style="font-weight:400">· last hour, all replicas</span></h2>
<div class="tiles">{{range .Tiles}}<div class="tile"><div class="label">{{.Label}}</div><div class="value">{{.Value}}</div>{{.Chart}}</div>{{end}}</div>{{end}}
{{if or .Alerts .CanEdit}}<h2 id="alerts">Alerts</h2>
<div class="card">{{if .Alerts}}<table><tr><th>Rule</th><th>State</th><th>Last value</th><th>Changed</th>{{if .CanEdit}}<th></th>{{end}}</tr>
{{range .Alerts}}<tr><td><code>{{.Metric}} &gt; {{.Threshold}}</code> <span class="muted">{{.Unit}}, over {{.WindowMinutes}}m</span></td>
<td><span class="badge {{if eq .State "firing"}}failed{{else}}live{{end}}">{{.State}}</span></td>
<td class="muted">{{num .LastValue}}</td><td class="muted">{{ago .ChangedAt}}</td>
{{if $.CanEdit}}<td class="end"><form method="post" action="{{$svc}}/alerts/{{.ID}}/remove" style="margin:0"><button class="link">Remove</button></form></td>{{end}}</tr>{{end}}
</table>{{else}}<p class="pad muted">No alerts.</p>{{end}}
{{if .CanEdit}}<form class="form" method="post" action="{{$svc}}/alerts">
  <label>When<select name="metric">{{if eq .Svc.Type "app"}}<option value="error_rate">5xx rate (%)</option><option value="latency_p95">p95 latency (ms)</option>{{end}}<option value="cpu">CPU (%)</option><option value="memory">memory (% of limit)</option></select></label>
  <label>is above<input name="threshold" type="number" step="any" min="0" required placeholder="5" style="width:6rem"></label>
  <label>for (minutes)<input name="window_minutes" type="number" min="1" max="60" value="5" style="width:5rem"></label>
  <label class="grow">notify (optional)<input name="webhook_url" type="url" placeholder="https://hooks.slack.com/services/..."></label>
  <button>Add alert</button><p class="hint">State changes also go to the workspace's <a href="/workspace#notifications">notification channels</a>.</p></form>{{end}}</div>{{end}}
{{if .Requests}}<h2>Network logs <span class="muted" style="font-weight:400">· latest requests</span></h2>
<div class="card"><table><tr><th>Time (UTC)</th><th>Request</th><th>Status</th><th>Duration</th><th>Host</th><th>Replica</th></tr>
{{range .Requests}}<tr><td class="muted">{{slice .TS 11 19}}</td><td><code>{{.Method}} {{.Path}}</code></td>
<td><span class="badge {{if ge .Status 500}}failed{{else if ge .Status 400}}building{{else}}live{{end}}">{{.Status}}</span></td>
<td class="muted">{{printf "%.1f" .DurationMS}} ms</td><td class="muted">{{if .TLS}}https://{{end}}{{.Host}}</td><td class="muted"><code>{{.Upstream}}</code></td></tr>{{end}}
</table></div>{{end}}
{{if or .Svc.Live .Svc.Engine}}<h2 id="console">Console</h2>
<form class="actions console" method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/console">
  <input name="command" placeholder="run a command, e.g. ls -la or php artisan about" value="{{with .Console}}{{.Command}}{{end}}" autocomplete="off"><button>Run</button>
</form>
{{with .Console}}<pre class="log">{{if .Err}}{{.Err}}
{{end}}{{.Output}}
[exit {{.Exit}}]</pre>{{end}}
<p class="muted">For an interactive shell: <code>neo shell -p {{.Svc.Project}} -e {{.Svc.Environment}} -s {{.Svc.Name}}</code></p>{{end}}
<h2 id="logs">Logs</h2>
<form class="actions console" method="get" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}#logs">
  <input type="hidden" name="logs" value="1"><input name="q" placeholder="search every deployment's output, e.g. error or a request ID" value="{{.LogQuery}}">
  <select name="since" style="font:inherit;border-radius:8px;border:1px solid var(--line);background:var(--card);color:var(--fg)">
    {{$since := or .LogSince "1h"}}{{range $v := (list "15m" "1h" "6h" "1d" "7d")}}<option value="{{$v}}"{{if eq $v $since}} selected{{end}}>last {{$v}}</option>{{end}}</select>
  <select name="stream" style="font:inherit;border-radius:8px;border:1px solid var(--line);background:var(--card);color:var(--fg)">
    <option value="">stdout + stderr</option><option{{if eq .LogStream "stdout"}} selected{{end}}>stdout</option><option{{if eq .LogStream "stderr"}} selected{{end}}>stderr</option></select>
  <button>Search</button></form>
{{if .Searched}}{{if .LogErr}}<p class="err">{{.LogErr}}</p>{{else if .LogResults}}<pre class="log">{{range .LogResults}}<span class="muted">{{.TS.Format "Jan 02 15:04:05"}} {{with .Deployment}}{{.}}{{else}}{{.Container}}{{end}}{{if eq .Stream "stderr"}} err{{end}}</span> {{.Line}}
{{end}}</pre><p class="muted">Newest first, up to 200 lines. Logs are kept 7 days. From the terminal: <code>neo logs --search "{{.LogQuery}}" -s {{.Svc.Name}}</code></p>
{{else}}<p class="muted">No matching lines.</p>{{end}}
{{else if .Logs}}<pre class="log" data-log="service-logs:{{.Svc.ID}}">{{.Logs}}</pre>{{end}}
{{if or (and .CanEdit (not .Svc.Engine)) .CanAdmin}}<h2 id="delete">Delete</h2>
<form class="card form" method="post" action="{{$svc}}/delete" onsubmit="return confirm('Delete ' + {{.Svc.Name}} + '?{{if .Svc.Engine}} Its data and backups are deleted.{{else}} It stops serving, and its volumes are deleted.{{end}}')">
  <button class="danger">Delete {{.Svc.Name}}</button><p class="hint" style="flex-basis:auto">{{if .Svc.Engine}}Deletes its data and backups. Unlink it from every service first.{{else}}Stops it and deletes its deployments' containers and volumes.{{end}}</p></form>{{end}}
{{end}}`

const runHTML = `{{define "crumbs"}}<a href="/">projects</a> / <a href="/p/{{.Run.Project}}/{{.Run.Environment}}">{{.Run.Project}}</a> / {{.Run.Environment}} / <a href="/p/{{.Run.Project}}/{{.Run.Environment}}/{{.Run.Service}}">{{.Run.Service}}</a>{{end}}
{{define "content"}}
<h1>Run <code>{{.Run.ID}}</code> <span class="badge {{if eq .Run.Status "succeeded"}}live{{else if eq .Run.Status "running"}}building{{else}}failed{{end}}" data-run="{{.Run.ID}}" data-reload="1">{{.Run.Status}}</span></h1>
{{if .Run.Error}}<p class="err">{{.Run.Error}}</p>{{end}}
<div class="card"><dl>
  <dt>Job</dt><dd><a href="/p/{{.Run.Project}}/{{.Run.Environment}}/{{.Run.Service}}">{{.Run.Service}}</a></dd>
  <dt>Trigger</dt><dd>{{.Run.Trigger}}</dd>
  <dt>Deployment</dt><dd><a href="/deployments/{{.Run.DeploymentID}}"><code>{{.Run.DeploymentID}}</code></a></dd>
  <dt>Started</dt><dd>{{utc .Run.StartedAt}} · {{duration .Run.StartedAt .Run.FinishedAt}}</dd>
  {{with .Run.ExitCode}}<dt>Exit code</dt><dd>{{.}}</dd>{{end}}
</dl></div>
<h2>Output</h2>
<pre class="log" data-log="run-logs:{{.Run.ID}}" data-offset="{{len .Log}}">{{or .Log "Starting..."}}</pre>
{{end}}`

const deploymentHTML = `{{define "crumbs"}}<a href="/">projects</a> / <a href="/p/{{.D.Project}}/{{.D.Environment}}">{{.D.Project}}</a> / {{.D.Environment}} / <a href="/p/{{.D.Project}}/{{.D.Environment}}/{{.D.Service}}">{{.D.Service}}</a>{{end}}
{{define "content"}}
<h1>Deployment <code>{{.D.ID}}</code> <span class="badge {{.D.Status}}" data-deployment="{{.D.ID}}" data-reload="1">{{.D.Status}}</span></h1>
<div class="actions">
  {{if and (eq .D.Status "awaiting_approval") .CanApprove}}<form method="post" action="/deployments/{{.D.ID}}/approve"><button class="primary">Approve and deploy</button></form>
  <form method="post" action="/deployments/{{.D.ID}}/reject"><button>Reject</button></form>{{end}}
  {{if inProgress .D.Status}}<form method="post" action="/deployments/{{.D.ID}}/cancel"><button>Cancel</button></form>{{end}}
  {{if and .D.HasSource .PromoteTo (eq .D.Status "live")}}<form method="post" action="/deployments/{{.D.ID}}/promote">
    <select name="environment" style="font:inherit;padding:.3rem;border-radius:8px;border:1px solid var(--line);background:var(--card);color:var(--fg)">{{range .PromoteTo}}<option>{{.}}</option>{{end}}</select>
    <button>Promote</button></form>{{end}}
  {{if eq .D.Status "live"}}<form method="post" action="/p/{{.D.Project}}/{{.D.Environment}}/{{.D.Service}}/redeploy"><button>Redeploy</button></form>{{end}}
  {{if and .D.Image .D.ConfigVars (not .D.ImagePruned) (ne .D.Status "live") (not (inProgress .D.Status))}}<form method="post" action="/deployments/{{.D.ID}}/rollback"><button class="primary">Roll back to this</button></form>{{end}}
</div>
{{if .D.Error}}<p class="err">{{.D.Error}}</p>{{end}}
<div class="card"><dl>
  <dt>Service</dt><dd>{{.D.Service}} <span class="type">{{.D.ServiceType}}</span></dd>
  {{if and .D.URL (eq .D.Status "live")}}<dt>URL</dt><dd><a href="{{.D.URL}}" target="_blank">{{.D.URL}}</a></dd>{{end}}
  {{with .D.Git}}<dt>Commit</dt><dd><a href="{{.URL}}" target="_blank"><code>{{.Short}}</code></a> {{.Message}} <span class="muted">· {{.Repo}}{{if .PR}} #{{.PR}}{{else}} {{.Branch}}{{end}}{{with .Author}} · {{.}}{{end}}</span></dd>{{end}}
  <dt>Trigger</dt><dd>{{.D.Trigger}}{{if .D.RollbackOf}} of <a href="/deployments/{{.D.RollbackOf}}">{{.D.RollbackOf}}</a>{{end}}{{if .D.PromotedFrom}} from <a href="/deployments/{{.D.PromotedFrom}}">{{.D.PromotedFrom}}</a>{{end}}{{with .D.ApprovedAt}} · approved {{ago .}}{{end}}{{if .D.Reason}} <span class="muted">· {{.D.Reason}}</span>{{end}}</dd>
  <dt>Started</dt><dd>{{ago .D.CreatedAt}}</dd>
  {{if .D.Image}}<dt>Image</dt><dd><code>{{.D.Image}}</code></dd>{{end}}
</dl></div>
<h2>Configuration snapshot</h2>
<div class="card"><dl>
  <dt>Variables</dt><dd>{{range .D.ConfigVars}}<code>{{.}}</code> {{else}}<span class="muted">not resolved yet</span>{{end}}</dd>
  {{if .D.StartCmd}}<dt>Start command</dt><dd><code>{{.D.StartCmd}}</code></dd>{{end}}
  {{if .D.PreDeploy}}<dt>Pre-deploy</dt><dd><code>{{.D.PreDeploy}}</code></dd>{{end}}
</dl></div>
<p class="muted">Rolling back restores this image with exactly this configuration.</p>
<h2>Build and deploy log</h2>
<pre class="log" data-log="deploy-logs:{{.D.ID}}" data-offset="{{len .Log}}">{{or .Log "Waiting to start..."}}</pre>
{{if .Runtime}}<h2>Runtime logs</h2><pre class="log">{{.Runtime}}</pre>{{end}}
{{end}}`
