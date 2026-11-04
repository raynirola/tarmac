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

// The dashboard has no auth yet (roadmap phase 4); it's for local use.
func (s *server) dashboardRoutes(mux *router) {
	s.dashboardAuthRoutes(mux)
	mux.HandleFunc("GET /{$}", s.pageHome)
	mux.HandleFunc("GET /p/{project}", s.pageProject)
	mux.HandleFunc("GET /p/{project}/{env}", s.pageEnvironment)
	mux.HandleFunc("GET /p/{project}/{env}/{service}", s.pageService)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/redeploy", s.actionRedeploy)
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
	http.Redirect(w, r, "/p/"+p.Name+"/"+p.Environments[0].Name, http.StatusSeeOther)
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
	s.render(w, r, envPage, map[string]any{
		"Title": p.Name + " · " + e.Name, "Refresh": refresh, "Project": p, "Env": e, "Services": svcs,
		"Shared": sortedKeys(shared), "EnvVars": sortedKeys(envVars), "Approvals": approvals,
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
	data := map[string]any{"Title": svc.Name + " · " + svc.Project + " · " + svc.Environment, "Svc": svc}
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
		data["Deployments"], data["Env"] = deps, env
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
	data["Flash"] = r.URL.Query().Get("flash")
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
		"Title": d.Service + " · " + d.ID, "Refresh": inProgress(d.Status), "D": d, "PromoteTo": others, "CanApprove": need(r.Context(), roleAdmin) == nil,
		"Log": string(log), "Runtime": runtime, "Flash": r.URL.Query().Get("flash"),
	})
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
	s.render(w, r, runPage, map[string]any{"Title": run.Service + " · run " + run.ID, "Refresh": run.Status == runRunning, "Run": run, "Log": string(log)})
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
	}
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
		"utc": func(t time.Time) string { return t.UTC().Format("Jan 2 15:04 UTC") }}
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
{{if .Refresh}}<meta http-equiv="refresh" content="2">{{end}}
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
</style>
</head>
<body>
<header><div><span><a class="brand" href="/">neocloud</a> <span class="crumbs">{{template "crumbs" .}}</span></span>
{{with .Me}}<span class="me">
  <form method="post" action="/workspace/switch"><select name="slug" onchange="this.form.submit()" aria-label="Workspace">
    {{range .Workspaces}}<option value="{{.Slug}}"{{if eq .ID $.Me.Workspace.ID}} selected{{end}}>{{.Name}}</option>{{end}}
    <option value="+new">+ New workspace</option></select></form>
  <a href="/workspace">{{.Role}}</a> · <span class="muted">{{.User.Email}}</span>
  <form method="post" action="/logout"><button class="link">Sign out</button></form>
</span>{{end}}</div></header>
<main>{{template "content" .}}</main>
<script>for (const el of document.querySelectorAll("pre.log")) el.scrollTop = el.scrollHeight;</script>
</body>
</html>{{end}}
{{define "crumbs"}}{{end}}`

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
  <p><strong>No projects yet.</strong> From any app folder, run:</p>
  <pre>neo deploy</pre>
  <p class="muted">That creates a project, a production environment and a service named after the folder.</p>
</div>
{{end}}
{{if not .Healthy}}<h2>Platform checks</h2><div class="card"><table>{{range $k, $v := .Checks}}<tr><td>{{$k}}</td><td class="wrap">{{$v}}</td></tr>{{end}}</table></div>{{end}}
{{end}}`

const envHTML = `{{define "crumbs"}}<a href="/">projects</a> / {{.Project.Name}}{{end}}
{{define "content"}}
<h1>{{.Project.Name}}</h1>
<nav class="tabs">{{range .Project.Environments}}<a href="/p/{{$.Project.Name}}/{{.Name}}" class="{{if eq .Name $.Env.Name}}on{{end}}">{{.Name}}{{if .IsDefault}} ★{{end}}{{if .Protected}} 🔒{{end}}{{if .ExpiresAt}} ⏳{{end}}</a>{{end}}</nav>
<p class="muted">{{if .Env.IsDefault}}Default environment: its apps get the short URLs. {{end}}Services reach each other by name on this environment's private network.</p>
{{if .Env.Protected}}<p class="flash">🔒 Protected: deployments here wait for approval, and nothing can be deleted. <code>neo env unprotect {{.Env.Name}} -p {{.Project.Name}}</code></p>{{end}}
{{with .Env.ExpiresAt}}<p class="flash">⏳ Preview environment: deleted with everything in it {{utc .}} (<code>neo env ttl {{$.Env.Name}} 48h</code> to extend).</p>{{end}}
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
  <td><span class="badge {{.Status}}">{{.Status}}</span></td>
  <td>{{if and .URL .Live}}<a href="{{.URL}}" target="_blank">{{.URL}}</a>{{else if .Schedule}}<code class="muted">{{.Schedule}}</code> <span class="muted">UTC</span>{{else}}<code class="muted">{{.PrivateHost}}</code>{{end}}</td>
  <td class="muted">{{with .Latest}}{{ago .CreatedAt}}{{end}}</td>
</tr>{{end}}
</table></div>
{{else}}<div class="card empty"><p class="muted">No services in {{.Env.Name}} yet.</p><pre>neo deploy -p {{.Project.Name}} -e {{.Env.Name}}</pre></div>{{end}}
<h2>Variables</h2>
<div class="card"><dl>
  <dt>Shared (project)</dt><dd>{{range .Shared}}<code>{{.}}</code> {{else}}<span class="muted">none</span>{{end}}</dd>
  <dt>{{.Env.Name}}</dt><dd>{{range .EnvVars}}<code>{{.}}</code> {{else}}<span class="muted">none</span>{{end}}</dd>
</dl></div>
<p class="muted">Set them with <code>neo vars set --shared KEY=value</code> or <code>neo vars set --env-wide KEY=value</code>.</p>
<h2>Manage environments</h2>
<pre>neo env clone {{.Env.Name}} &lt;new-name&gt; -p {{.Project.Name}}    # copy services, variables, links
neo env create &lt;name&gt; -p {{.Project.Name}}                  # empty
neo env rename {{.Env.Name}} &lt;new-name&gt; -p {{.Project.Name}}
neo env default {{.Env.Name}} -p {{.Project.Name}}
neo env delete {{.Env.Name}} -p {{.Project.Name}}</pre>
{{end}}`

const serviceHTML = `{{define "crumbs"}}<a href="/">projects</a> / <a href="/p/{{.Svc.Project}}/{{.Svc.Environment}}">{{.Svc.Project}}</a> / {{.Svc.Environment}}{{end}}
{{define "content"}}
{{if .Flash}}<div class="flash">{{.Flash}}</div>{{end}}
<h1>{{.Svc.Name}} <span class="type">{{.Svc.Type}}{{if .Svc.Engine}} · {{.Svc.Engine}} {{.Svc.Version}}{{end}}</span> <span class="badge {{.Svc.Status}}">{{.Svc.Status}}</span></h1>
{{if .Svc.Error}}<p class="err">{{.Svc.Error}}</p>{{end}}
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
  {{if gt .Svc.Replicas 1}}<dt>Replicas</dt><dd>{{.Svc.Replicas}}, load-balanced by the edge router</dd>{{end}}
  {{if .MaskedURL}}<dt>From your Mac</dt><dd><code>{{.MaskedURL}}</code><br><span class="muted">full URL: <code>neo db info {{.Svc.Name}} -p {{.Svc.Project}} -e {{.Svc.Environment}}</code></span></dd>{{end}}
  {{if .Svc.Schedule}}<dt>Schedule</dt><dd><code>{{.Svc.Schedule}}</code> (UTC){{with .Svc.NextRun}} · next run {{utc .}}{{end}}</dd>{{end}}
  {{if .Svc.StartCommand}}<dt>{{if eq .Svc.Type "cron"}}Command{{else}}Start command{{end}}</dt><dd><code>{{.Svc.StartCommand}}</code></dd>{{end}}
  {{if .Svc.HealthcheckPath}}<dt>Healthcheck</dt><dd><code>{{.Svc.HealthcheckPath}}</code> must return 2xx/3xx</dd>{{end}}
  {{if .Svc.Volumes}}<dt>Volumes</dt><dd>{{range $i, $v := .Svc.Volumes}}{{if $i}}, {{end}}<code>{{$v.Path}}</code>{{end}}</dd>{{end}}
  {{if .Svc.PreDeploy}}<dt>Pre-deploy</dt><dd><code>{{.Svc.PreDeploy}}</code></dd>{{end}}
  {{if .Svc.Links}}<dt>Linked to</dt><dd>{{range $i, $l := .Svc.Links}}{{if $i}}, {{end}}<a href="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$l.Target}}">{{$l.Target}}</a>{{if $l.Prefix}} <span class="muted">({{$l.Prefix}}_*)</span>{{end}}{{end}}</dd>{{end}}
  {{if .Svc.Engine}}<dt>Used by</dt><dd>{{range $i, $u := .Svc.LinkedBy}}{{if $i}}, {{end}}<a href="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$u}}">{{$u}}</a>{{else}}<span class="muted">nothing linked yet</span>{{end}}</dd>{{end}}
</dl></div>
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
  <td><span class="badge {{.Status}}">{{.Status}}</span></td>
  <td class="muted">{{.Trigger}}{{if .RollbackOf}} of {{.RollbackOf}}{{end}}</td>
  <td class="muted">{{ago .CreatedAt}}</td>
  <td class="wrap err">{{.Error}}</td>
</tr>{{end}}
</table></div>
{{else if not .Svc.Engine}}<h2>Deploy</h2><pre>neo deploy -p {{.Svc.Project}} -e {{.Svc.Environment}} -s {{.Svc.Name}}</pre>{{end}}
{{if .Env}}<h2>Variables</h2>
<div class="card"><table><tr><th>Variable</th><th>Source</th></tr>
{{range .Env}}<tr><td><code>{{.Key}}</code>{{if .Raw}} <span class="muted">= <code>{{.Raw}}</code></span>{{end}}</td><td class="muted wrap">{{.Source}}{{if .Problem}} <span class="err">{{.Problem}}</span>{{end}}</td></tr>{{end}}
</table></div>
<p class="muted">Values are hidden here. <code>neo vars</code> shows them.</p>{{end}}
{{if .Svc.SettingDefs}}<h2>Settings</h2>
<div class="card"><table><tr><th>Setting</th><th>Value</th><th>Default</th><th>Meaning</th></tr>
{{range .Svc.SettingDefs}}<tr><td><code>{{.Key}}</code></td><td><code>{{index $.Svc.Settings .Key}}</code></td><td class="muted"><code>{{.Default}}</code></td>
<td class="muted wrap">{{.Description}}{{if .Choices}} ({{range $i, $c := .Choices}}{{if $i}}, {{end}}{{$c}}{{end}}){{end}}</td></tr>{{end}}
</table></div>
<p class="muted">Change with <code>neo db set {{.Svc.Name}} key=value -p {{.Svc.Project}} -e {{.Svc.Environment}}</code>.</p>{{end}}
{{if eq .Svc.Engine "postgres"}}<h2>Read replicas</h2>
<p>{{if .Svc.ReadReplicas}}{{.Svc.ReadReplicas}} streaming at <code>{{.Svc.Name}}-replica</code>; linked services get <code>DATABASE_READ_URL</code> and <code>DB_READ_HOST</code>.{{else}}<span class="muted">None.</span>{{end}}
<span class="muted">Change with <code>neo db replicas {{.Svc.Name}} 2</code>.</span></p>{{end}}
{{if .CanBackup}}<h2 id="backups">Backups</h2>
<div class="actions"><form method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/backup"><button class="primary">Back up now</button></form></div>
<p class="muted">{{if .Svc.BackupSchedule}}Scheduled <code>{{.Svc.BackupSchedule}}</code> (UTC), keeping the newest {{.Svc.BackupRetention}}.{{else}}No schedule: <code>neo db backup-schedule {{.Svc.Name}} "0 3 * * *"</code>{{end}}</p>
{{if .Backups}}<div class="card"><table><tr><th>Backup</th><th>Status</th><th>Trigger</th><th>Size</th><th>Started</th><th></th></tr>
{{range .Backups}}<tr><td><code>{{.ID}}</code></td><td><span class="badge {{if eq .Status "completed"}}live{{else if eq .Status "running"}}building{{else}}failed{{end}}">{{.Status}}</span></td>
<td class="muted">{{.Trigger}}</td><td class="muted">{{bytes .SizeBytes}}</td><td class="muted">{{ago .StartedAt}}</td><td class="wrap err">{{.Error}}</td></tr>{{end}}
</table></div>
<p class="muted">Restore with <code>neo db restore &lt;backup&gt;</code>; add <code>-e &lt;env&gt; --into &lt;database&gt;</code> to restore into another database.</p>{{end}}{{end}}
{{if .Injects}}<h2>Variables linked services get</h2>
<div class="card"><dl><dt>Injects</dt><dd>{{range .Injects}}<code>{{.}}</code> {{end}}</dd></dl></div>
<pre>neo db link {{.Svc.Name}} --to my-app -p {{.Svc.Project}} -e {{.Svc.Environment}}</pre>{{end}}
{{if .Tiles}}<h2>Metrics <span class="muted" style="font-weight:400">· last hour, all replicas</span></h2>
<div class="tiles">{{range .Tiles}}<div class="tile"><div class="label">{{.Label}}</div><div class="value">{{.Value}}</div>{{.Chart}}</div>{{end}}</div>{{end}}
{{if .Alerts}}<h2>Alerts</h2>
<div class="card"><table><tr><th>Rule</th><th>State</th><th>Last value</th><th>Changed</th></tr>
{{range .Alerts}}<tr><td><code>{{.Metric}} &gt; {{.Threshold}}</code> <span class="muted">{{.Unit}}, over {{.WindowMinutes}}m</span></td>
<td><span class="badge {{if eq .State "firing"}}failed{{else}}live{{end}}">{{.State}}</span></td>
<td class="muted">{{num .LastValue}}</td><td class="muted">{{ago .ChangedAt}}</td></tr>{{end}}
</table></div>{{end}}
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
{{else if .Logs}}<pre class="log">{{.Logs}}</pre>{{end}}
{{end}}`

const runHTML = `{{define "crumbs"}}<a href="/">projects</a> / <a href="/p/{{.Run.Project}}/{{.Run.Environment}}">{{.Run.Project}}</a> / {{.Run.Environment}} / <a href="/p/{{.Run.Project}}/{{.Run.Environment}}/{{.Run.Service}}">{{.Run.Service}}</a>{{end}}
{{define "content"}}
<h1>Run <code>{{.Run.ID}}</code> <span class="badge {{if eq .Run.Status "succeeded"}}live{{else if eq .Run.Status "running"}}building{{else}}failed{{end}}">{{.Run.Status}}</span></h1>
{{if .Run.Error}}<p class="err">{{.Run.Error}}</p>{{end}}
<div class="card"><dl>
  <dt>Job</dt><dd><a href="/p/{{.Run.Project}}/{{.Run.Environment}}/{{.Run.Service}}">{{.Run.Service}}</a></dd>
  <dt>Trigger</dt><dd>{{.Run.Trigger}}</dd>
  <dt>Deployment</dt><dd><a href="/deployments/{{.Run.DeploymentID}}"><code>{{.Run.DeploymentID}}</code></a></dd>
  <dt>Started</dt><dd>{{utc .Run.StartedAt}} · {{duration .Run.StartedAt .Run.FinishedAt}}</dd>
  {{with .Run.ExitCode}}<dt>Exit code</dt><dd>{{.}}</dd>{{end}}
</dl></div>
<h2>Output</h2>
<pre class="log">{{or .Log "Starting..."}}</pre>
{{end}}`

const deploymentHTML = `{{define "crumbs"}}<a href="/">projects</a> / <a href="/p/{{.D.Project}}/{{.D.Environment}}">{{.D.Project}}</a> / {{.D.Environment}} / <a href="/p/{{.D.Project}}/{{.D.Environment}}/{{.D.Service}}">{{.D.Service}}</a>{{end}}
{{define "content"}}
{{if .Flash}}<div class="flash">{{.Flash}}</div>{{end}}
<h1>Deployment <code>{{.D.ID}}</code> <span class="badge {{.D.Status}}">{{.D.Status}}</span></h1>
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
<pre class="log">{{or .Log "Waiting to start..."}}</pre>
{{if .Runtime}}<h2>Runtime logs</h2><pre class="log">{{.Runtime}}</pre>{{end}}
{{end}}`
