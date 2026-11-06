package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"maps"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"tarmac/api/engines"
)

func (s *server) dashboardRoutes(mux *router) {
	s.dashboardAuthRoutes(mux)
	s.manageRoutes(mux)
	mux.HandleFunc("GET /{$}", s.pageHome)
	mux.HandleFunc("GET /p/{project}", s.pageProject)
	mux.HandleFunc("GET /p/{project}/{env}", s.pageEnvironment)
	mux.HandleFunc("GET /p/{project}/{env}/{service}", s.pageService)
	mux.HandleFunc("GET /p/{project}/{env}/{service}/favicon", s.handleFavicon)
	mux.HandleFunc("GET /p/{project}/{env}/{service}/{id}", s.pageScoped)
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
	mux.HandleFunc("POST /p/{project}/{env}/{service}/vacuum", s.actionVacuum)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/keys", s.actionSetKey)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/keys/delete", s.actionDeleteKey)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/upgrade", s.actionUpgrade)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/old-data/delete", s.actionDeleteOldData)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/extensions", s.actionExtension)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/password/rotate", s.actionRotatePassword)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/pitr/restore", s.actionRestorePITR)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/github", s.actionLinkRepo)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/github/unlink", s.actionUnlinkRepo)
	mux.HandleFunc("POST /p/{project}/{env}/{service}/github/deploy", s.actionDeployRef)
}

func (s *server) pageProject(w http.ResponseWriter, r *http.Request) {
	p, err := s.pathProject(r)
	if err != nil {
		pageErr(w, err)
		return
	}
	type envRow struct {
		Env            Environment
		Services, Live int
	}
	var envs []envRow
	var all []Service // for the metrics
	protected := false
	for _, e := range p.Environments {
		svcs, err := s.describeAll(r.Context(), e)
		if err != nil {
			pageErr(w, err)
			return
		}
		all = append(all, svcs...)
		row := envRow{Env: e, Services: len(svcs)}
		for _, svc := range svcs {
			if svc.Live != nil || svc.Status == svcReady {
				row.Live++
			}
		}
		envs, protected = append(envs, row), protected || e.Protected
	}
	shared, err := s.variables(r.Context(), scopeProject, p.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	approvals, err := s.awaitingApprovals(r.Context(), p.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	data := map[string]any{"Title": p.Name, "Project": p, "Envs": envs, "AnyProtected": protected,
		"Shared": visibleVars(shared, false), "Approvals": approvals}
	s.projectStats(r, p, all, len(approvals), data)
	s.render(w, r, projectPage, data)
}

// projectStats is how the project did over the last 24 hours: requests by hour (with
// errors), deploys (and how many failed), and what needs attention. Without ClickHouse
// the traffic numbers show as dashes.
func (s *server) projectStats(r *http.Request, p Project, all []Service, awaiting int, data map[string]any) {
	ctx := r.Context()
	failing := 0
	ids := make([]string, 0, len(all))
	for _, svc := range all {
		ids = append(ids, svc.ID)
		if svc.Status == svcFailed {
			failing++
		}
	}
	data["Requests"], data["ErrorRate"], data["Errors"] = "–", "–", 0
	if len(ids) > 0 {
		if points, err := s.metricSeriesFor(ctx, ids, 24*time.Hour, time.Hour); err == nil {
			requests, errors := 0, 0
			series := make([]float64, len(points))
			for i, pt := range points {
				requests, errors, series[i] = requests+pt.Requests, errors+pt.Errors, float64(pt.Requests)
			}
			data["Requests"], data["ErrorRate"], data["Errors"] = compact(requests), percent(errors, requests), errors
			data["Trend"] = sparkline("Requests", "the last 24 hours", points, series, func(v float64) string { return compact(int(v)) + " requests" })
		}
	}
	var deploys, failed int
	s.db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE d.created_at > now() - interval '24 hours'),
			count(*) FILTER (WHERE d.created_at > now() - interval '24 hours' AND d.status = $2)`+deploymentFrom+` WHERE p.id = $1`,
		p.ID, statusFailed).Scan(&deploys, &failed)
	data["Deploys"], data["FailedDeploys"], data["Failing"], data["Awaiting"], data["Attention"] = deploys, failed, failing, awaiting, failing+awaiting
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
	envVars, err := s.variables(r.Context(), scopeEnvironment, e.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	refresh := false
	for _, svc := range svcs {
		refresh = refresh || inProgress(svc.Status) || svc.Status == svcProvisioning
	}
	all, err := s.awaitingApprovals(r.Context(), p.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	var approvals []Deployment // the project page lists every environment's
	for _, d := range all {
		if d.Environment == e.Name {
			approvals = append(approvals, d)
		}
	}
	var apps []string // for linking a new database
	for _, svc := range svcs {
		if runsCode(svc.Type) {
			apps = append(apps, svc.Name)
		}
	}
	vols, err := s.envVolumes(r.Context(), e.ID, svcs)
	if err != nil {
		pageErr(w, err)
		return
	}
	s.render(w, r, envPage, map[string]any{
		"Title": p.Name + " · " + e.Name, "Refresh": refresh, "Topics": "environment:" + e.ID, "Project": p, "Env": e, "Services": svcs,
		"EnvVars": visibleVars(envVars, false), "Approvals": approvals,
		"Engines": engineChoices(), "Apps": apps, "Volumes": vols,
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
		// Switching environment in the header lands on this service there, where it exists.
		in := map[string]bool{}
		if rows, err := s.db.Query(r.Context(), `SELECT e.slug FROM services s JOIN environments e ON e.id = s.environment_id
			WHERE e.project_id = $1 AND s.slug = $2`, p.ID, svc.Name); err == nil {
			for rows.Next() {
				var name string
				if rows.Scan(&name) == nil {
					in[name] = true
				}
			}
			rows.Close()
		}
		data["AlsoIn"] = in
	}
	// What the page shows from the database's container, the nodes, ClickHouse and GitHub
	// is fetched at once: each lookup is a round trip, often to another machine.
	var look lookups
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
				look.Go(func(d map[string]any) {
					ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
					defer cancel()
					if st, err := s.pitrStatus(ctx, svc); err == nil {
						d["PITR"] = st
					} else {
						d["PITRErr"] = err.Error()
					}
				})
				data["RestoreDefault"] = time.Now().UTC().Add(-10 * time.Minute).Format("2006-01-02T15:04")
			}
		}
		if e, ok := engines.Get(svc.Engine); ok {
			injects := sortedKeys(e.AppEnv(svc.Credentials, svc.Name, 0))
			data["Injects"], data["RefKey"] = injects, ""
			for _, k := range injects { // what the Connect panel suggests referencing
				if strings.HasSuffix(k, "_URL") && !strings.Contains(k, "READ") {
					data["RefKey"] = k
					break
				}
			}
		}
		data["Majors"] = newerMajors(svc)
		look.Go(func(d map[string]any) { d["OldData"] = oldDataVolumes(r.Context(), svc) })
		if e, ok := engines.Get(svc.Engine); ok {
			data["EngineName"] = e.Name()
		}
		if e, ok := engines.Get(svc.Engine); ok && e.Category() == "cache" && svc.Status == svcReady {
			if _, ok := e.(engines.CommandLine); ok {
				ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
				defer cancel()
				look.Go(func(d map[string]any) {
					if st, err := s.keyValueStats(ctx, svc); err == nil {
						d["KV"] = st
					} else {
						d["KVErr"] = err.Error()
					}
				})
				data["KVEngine"] = true
				if need(r.Context(), roleDeveloper) == nil { // keys and values are data
					q := r.URL.Query()
					data["KVMatch"], data["KVCursor"] = q.Get("match"), q.Get("cursor")
					look.Go(func(d map[string]any) {
						if page, err := s.scanKeys(ctx, svc, q.Get("match"), q.Get("cursor"), 100); err == nil {
							d["KVKeys"] = page
						}
					})
					if key := q.Get("key"); key != "" {
						look.Go(func(d map[string]any) {
							if v, err := s.readKey(ctx, svc, key); err == nil {
								d["KVValue"] = v
							} else {
								d["FormErr"] = err.Error()
							}
						})
					}
				}
			}
		}
		if svc.Engine == "mysql" && svc.Status == svcReady {
			look.Go(func(d map[string]any) {
				ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
				defer cancel()
				if st, err := s.mysqlStats(ctx, svc); err == nil {
					d["MY"] = st
				} else {
					d["MYErr"] = err.Error()
				}
			})
		}
		if svc.Engine == "postgres" && svc.Status == svcReady {
			ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			defer cancel()
			look.Go(func(d map[string]any) {
				if st, err := s.postgresStats(ctx, svc); err == nil {
					d["PG"] = st
				} else {
					d["PGErr"] = err.Error()
				}
			})
			look.Go(func(d map[string]any) {
				if exts, err := s.postgresExtensions(ctx, svc); err == nil {
					d["Extensions"] = exts
				}
			})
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
		for i := range env { // values are write-only in the dashboard
			env[i].Value, env[i].Raw = "", ""
		}
		data["Deployments"], data["Env"], data["OwnVars"] = deps, env, visibleVars(own, false)
		var inherited []EnvVar // what it gets from elsewhere: shared, environment, links, platform
		for _, v := range env {
			if v.Source != "service" {
				inherited = append(inherited, v)
			}
		}
		data["Inherited"] = inherited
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
		look.Go(func(d map[string]any) {
			var out bytes.Buffer
			if runner.Logs(r.Context(), logsFrom, 100, false, &out) == nil { // not "no such container"
				d["Logs"] = terminalText(strings.TrimSpace(out.String()))
			}
		})
	}
	// Metrics and network logs come from ClickHouse; the page works without them.
	rng := metricRanges[0]
	for _, m := range metricRanges {
		if m.Key == r.URL.Query().Get("range") {
			rng = m
		}
	}
	data["Range"], data["Ranges"] = rng, metricRanges
	look.Go(func(d map[string]any) {
		if points, err := s.metricSeries(r.Context(), svc.ID, rng.Span, rng.Step); err == nil {
			d["Tiles"] = metricTiles(svc.Type == typeApp, points, rng)
		}
	})
	if svc.engineBacked() && svc.Container != "" { // how much of the disk its data takes
		if e, ok := engines.Get(svc.Engine); ok {
			look.Go(func(d map[string]any) {
				ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
				defer cancel()
				if out, err := runner.ExecOutput(ctx, svc.Container, []string{"du", "-sk", e.Container(svc.Version, svc.Credentials).DataDir}); err == nil {
					if kb, err := strconv.ParseInt(strings.Fields(out)[0], 10, 64); err == nil {
						d["Disk"] = humanBytes(kb * 1024)
					}
				}
			})
		}
	}
	if svc.Type == typeApp {
		look.Go(func(d map[string]any) {
			if reqs, err := s.requestLogs(r.Context(), svc.ID, "", 25); err == nil {
				d["Requests"] = reqs
			}
		})
	}
	look.Go(func(d map[string]any) {
		if rules, err := s.alertRules(r.Context(), svc.ID); err == nil {
			d["Alerts"] = rules
		}
	})
	data["DeploySrc"] = r.URL.Query().Get("src") // the deploy modal's source, e.g. after an error
	if s.github != nil && runsCode(svc.Type) {
		data["GitHub"] = true
		if ins, err := s.installations(r.Context(), svc.env.project.WorkspaceID); err == nil && len(ins) > 0 {
			data["CanLink"] = true
			if svc.Repo == nil { // suggestions only: don't hold the page up if GitHub is slow
				look.Go(func(d map[string]any) {
					ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
					defer cancel()
					d["Repos"], _ = s.workspaceRepos(ctx, svc.env.project.WorkspaceID)
				})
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
	look.Wait(data)
	s.render(w, r, servicePage, data)
}

func deploymentURL(d Deployment) string {
	return "/p/" + d.Project + "/" + d.Environment + "/" + d.Service + "/" + d.ID
}

func runURL(run Run) string {
	return "/p/" + run.Project + "/" + run.Environment + "/" + run.Service + "/" + run.ID
}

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
	build, deploy := splitDeployLog(string(log))
	hasBuild := build != "" && (buildStarted.MatchString(build) || (inProgress(d.Status) && deploy == ""))
	if !hasBuild { // a redeploy, rollback or image: nothing was built
		build, deploy = "", string(log)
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
	http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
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
	http.Redirect(w, r, runURL(run), http.StatusSeeOther)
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

// tile is one metric: its latest complete step as a headline, and the range's history.
type tile struct {
	Label, Value, Note string
	Avg, Peak          string // over the range, beside the value
	Chart              template.HTML
}

// metricRange is a span of history the metrics show, in points of one step each.
type metricRange struct {
	Key, Label, Over string
	Span, Step       time.Duration
}

var metricRanges = []metricRange{
	{"1h", "1h", "the last hour", time.Hour, time.Minute},
	{"6h", "6h", "the last 6 hours", 6 * time.Hour, 5 * time.Minute},
	{"1d", "1d", "the last day", 24 * time.Hour, 15 * time.Minute},
	{"7d", "7d", "the last 7 days", 7 * 24 * time.Hour, 2 * time.Hour},
}

// metricTiles charts each metric; the HTTP ones only when an app is among the services.
func metricTiles(http bool, points []MetricPoint, rng metricRange) []tile {
	perMin := rng.Step.Minutes() // requests and errors are totals per step; show them per minute
	series := []struct {
		label, unit string
		get         func(MetricPoint) float64
		format      func(float64) string
		http        bool
		missing     func(MetricPoint) bool // a gap, not a zero
	}{
		{"CPU", "%", func(p MetricPoint) float64 { return p.CPU }, func(v float64) string { return fmtSmall(v, 0.1, "%.1f%%") }, false, unsampled},
		{"Memory", " MB", func(p MetricPoint) float64 { return p.MemoryMB }, func(v float64) string { return fmt.Sprintf("%.0f MB", v) }, false, unsampled},
		{"Requests / min", "", func(p MetricPoint) float64 { return float64(p.Requests) / perMin }, func(v float64) string { return fmtSmall(v, 0.01, "") }, true, nil},
		{"p95 latency", " ms", func(p MetricPoint) float64 { return p.P95MS }, func(v float64) string { return fmt.Sprintf("%.0f ms", v) }, true,
			func(p MetricPoint) bool { return p.Requests == 0 }},
		{"5xx / min", "", func(p MetricPoint) float64 { return float64(p.Errors) / perMin }, func(v float64) string { return fmtSmall(v, 0.01, "") }, true, nil},
	}
	if len(points) > 2 {
		points = points[:len(points)-1] // the current step is still filling up
	}
	var tiles []tile
	for _, m := range series {
		if m.http && !http {
			continue
		}
		values, missing := make([]float64, len(points)), make([]bool, len(points))
		for i, p := range points {
			values[i], missing[i] = m.get(p), m.missing != nil && m.missing(p)
		}
		t := tile{Label: m.label, Value: "–"}
		if st, ok := summarize(values, missing); ok {
			t.Value, t.Avg, t.Peak = m.format(st.latest), m.format(st.avg), m.format(st.peak)
		}
		t.Chart = chart(chartSpec{Label: m.label, Over: rng.Over, Unit: m.unit, Full: true, Missing: missing}, points, values, m.format)
		tiles = append(tiles, t)
	}
	return tiles
}

// sparkline is a compact chart: no axes, for project cards and summary tiles.
func sparkline(label, over string, points []MetricPoint, values []float64, format func(float64) string) template.HTML {
	return chart(chartSpec{Label: label, Over: over}, points, values, format)
}

func unsampled(p MetricPoint) bool { return !p.Sampled }

type chartSpec struct {
	Label, Over, Unit string
	Full              bool   // with gridlines and axes
	Static            bool   // no hover or focus, e.g. inside a card that's a link
	Missing           []bool // steps with no data: gaps in the line, not zeros
}

type seriesStats struct{ latest, avg, peak float64 }

// summarize reads the points that have data; ok is false when none do.
func summarize(values []float64, missing []bool) (st seriesStats, ok bool) {
	n, sum := 0, 0.0
	for i, v := range values {
		if missing != nil && missing[i] {
			continue
		}
		n, sum, st.latest, st.peak = n+1, sum+v, v, max(st.peak, v)
	}
	if n == 0 {
		return st, false
	}
	st.avg = sum / float64(n)
	return st, true
}

// chart draws one metric over time: a 2px line over a 10% wash of the same hue, an end
// dot on the latest value and, when Full, hairline gridlines at clean ticks with a y
// axis on the right and times below. One series, so the tile's title names it and
// there's no legend. The SVG stretches to its box (coordinates are percentages), so
// text, dots and the hover layer are HTML on top and never distort; dashboard.js
// adds a crosshair and tooltip from data-ys and data-tips, on hover and arrow keys.
func chart(spec chartSpec, points []MetricPoint, values []float64, format func(float64) string) template.HTML {
	n := len(values)
	if n < 2 || len(points) != n {
		return ""
	}
	gap := func(i int) bool { return spec.Missing != nil && spec.Missing[i] }
	st, any := summarize(values, spec.Missing)
	peak := st.peak
	ceil := niceCeil(peak)
	if !spec.Full {
		ceil = max(peak, 1e-9) * 1.08 // fill the height, with room for the stroke
		if peak == 0 {
			ceil = 1
		}
	}
	x := func(i int) float64 { return float64(i) * 100 / float64(n-1) }
	y := func(v float64) float64 { return 100 - v/ceil*100 }
	layout := "15:04"
	if points[n-1].T-points[0].T > 86400 {
		layout = "Jan 2 15:04"
	}
	when := func(i int) string { return time.Unix(points[i].T, 0).UTC().Format(layout) }
	// The line and its fill break at gaps: one smooth subpath per run of points with
	// data (a run of one draws as a dot, from the round cap).
	var line, area strings.Builder
	ys := make([]string, n)
	tips := make([][2]string, n)
	last := -1
	var run [][2]float64
	flush := func() {
		if len(run) == 0 {
			return
		}
		curve := monotone(run)
		line.WriteString(curve)
		if len(run) == 1 {
			fmt.Fprintf(&line, "L%.2f,%.2f ", run[0][0], run[0][1])
		}
		fmt.Fprintf(&area, "%sL%.2f,100 L%.2f,100 Z ", curve, run[len(run)-1][0], run[0][0])
		run = run[:0]
	}
	for i, v := range values {
		if gap(i) {
			ys[i], tips[i] = "-", [2]string{when(i) + " UTC", "No data"}
			flush()
			continue
		}
		run = append(run, [2]float64{x(i), y(v)})
		ys[i] = strconv.FormatFloat(y(v), 'f', 2, 64)
		tips[i] = [2]string{when(i) + " UTC", format(v)}
		last = i
	}
	flush()
	tipJSON, _ := json.Marshal(tips)
	esc := template.HTMLEscapeString
	label := fmt.Sprintf("%s over %s: no data", spec.Label, spec.Over)
	if any {
		label = fmt.Sprintf("%s over %s: latest %s, average %s, peak %s", spec.Label, spec.Over, format(st.latest), format(st.avg), format(peak))
	}

	var b strings.Builder
	class := "chart compact"
	if spec.Full {
		class = "chart"
	}
	if spec.Static {
		fmt.Fprintf(&b, `<div class="%s"><div class="plot static" role="img" aria-label="%s">`, class, esc(label))
	} else {
		fmt.Fprintf(&b, `<div class="%s"><div class="plot" tabindex="0" role="img" aria-label="%s" data-ys="%s" data-tips="%s">`,
			class, esc(label), strings.Join(ys, ","), esc(string(tipJSON)))
	}
	b.WriteString(`<svg viewBox="0 0 100 100" preserveAspectRatio="none" aria-hidden="true">`)
	if spec.Full {
		for _, gy := range []float64{0, 50, 100} {
			fmt.Fprintf(&b, `<line class="grid" x1="0" x2="100" y1="%g" y2="%g"/>`, gy, gy)
		}
	}
	fmt.Fprintf(&b, `<path class="area" d="%s"/><path class="line" d="%s"/></svg>`, area.String(), line.String())
	if last >= 0 {
		fmt.Fprintf(&b, `<span class="end" style="left:%g%%;top:%s%%"></span>`, x(last), ys[last])
	}
	b.WriteString(`</div>`)
	if spec.Full {
		b.WriteString(`<div class="yaxis" aria-hidden="true">`)
		for _, t := range []float64{ceil, ceil / 2, 0} {
			fmt.Fprintf(&b, `<span style="top:%g%%">%s</span>`, y(t), esc(fmtNum(t)+spec.Unit))
		}
		b.WriteString(`</div><div class="xaxis" aria-hidden="true">`)
		for k, i := range []int{0, (n - 1) / 3, 2 * (n - 1) / 3, n - 1} {
			fmt.Fprintf(&b, `<span class="x%d" style="left:%g%%">%s</span>`, k, x(i), esc(when(i)))
		}
		b.WriteString(`</div>`)
	}
	b.WriteString(`</div>`)
	return template.HTML(b.String())
}

// monotone is a smooth SVG path through points (x increasing) that never overshoots
// them, so a quiet zero stays at zero next to a spike: Fritsch-Carlson tangents, as
// cubic Béziers with control points a third of the way along each segment.
func monotone(pts [][2]float64) string {
	var b strings.Builder
	fmt.Fprintf(&b, "M%.2f,%.2f ", pts[0][0], pts[0][1])
	n := len(pts)
	if n < 2 {
		return b.String()
	}
	slope := make([]float64, n-1) // of each segment
	for i := range slope {
		slope[i] = (pts[i+1][1] - pts[i][1]) / (pts[i+1][0] - pts[i][0])
	}
	tangent := make([]float64, n)
	tangent[0], tangent[n-1] = slope[0], slope[n-2]
	for i := 1; i < n-1; i++ {
		a, c := slope[i-1], slope[i]
		if a*c <= 0 {
			continue // a peak, trough or flat: level off
		}
		h0, h1 := pts[i][0]-pts[i-1][0], pts[i+1][0]-pts[i][0]
		p := (a*h1 + c*h0) / (h0 + h1)
		tangent[i] = math.Copysign(min(math.Abs(a), math.Abs(c), math.Abs(p)/2)*2, a)
	}
	for i := 0; i < n-1; i++ {
		dx := (pts[i+1][0] - pts[i][0]) / 3
		fmt.Fprintf(&b, "C%.2f,%.2f %.2f,%.2f %.2f,%.2f ", pts[i][0]+dx, pts[i][1]+tangent[i]*dx,
			pts[i+1][0]-dx, pts[i+1][1]-tangent[i+1]*dx, pts[i+1][0], pts[i+1][1])
	}
	return b.String()
}

// niceCeil rounds a peak up to a clean axis top (1, 2, 3, 4, 5, 6 or 8 times a power of
// ten), so ticks at it, half of it and zero read as round numbers.
func niceCeil(v float64) float64 {
	if v <= 0 {
		return 1
	}
	exp := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 2, 3, 4, 5, 6, 8, 10} {
		if v <= m*exp*(1+1e-9) {
			return m * exp
		}
	}
	return 10 * exp
}

// fmtNum writes a number with up to three significant digits: 0.04, 1.5, 120, 12.9k.
func fmtNum(v float64) string {
	switch {
	case v >= 1e6:
		return strconv.FormatFloat(roundSig(v/1e6, 3), 'f', -1, 64) + "M"
	case v >= 1e3:
		return strconv.FormatFloat(roundSig(v/1e3, 3), 'f', -1, 64) + "k"
	}
	return strconv.FormatFloat(roundSig(v, 3), 'f', -1, 64)
}

// fmtSmall shows a value under floor as "<floor" (an average of 0.00563 requests a
// minute reads as "<0.01"), otherwise with layout, or fmtNum when layout is empty.
func fmtSmall(v, floor float64, layout string) string {
	unit := ""
	if strings.HasSuffix(layout, "%%") {
		unit = "%"
	}
	if v > 0 && v < floor {
		return "<" + strconv.FormatFloat(floor, 'f', -1, 64) + unit
	}
	if layout == "" {
		return fmtNum(v)
	}
	return fmt.Sprintf(layout, v)
}

func roundSig(v float64, digits int) float64 {
	if v == 0 {
		return 0
	}
	p := math.Pow(10, float64(digits)-math.Ceil(math.Log10(math.Abs(v))))
	return math.Round(v*p) / p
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
	http.Redirect(w, r, runURL(run), http.StatusFound)
}

func (s *server) showRun(w http.ResponseWriter, r *http.Request, run Run) {
	log, err := readFrom(s.runLogPath(run.ID), 0)
	if err != nil {
		pageErr(w, err)
		return
	}
	s.render(w, r, runPage, map[string]any{"Title": run.Service + " · run " + run.ID, "Refresh": run.Status == runRunning, "Topics": "run:" + run.ID + " run-logs:" + run.ID, "Run": run, "Log": string(log), "LogText": terminalText(string(log))})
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
	http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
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
	http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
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
	http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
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
		http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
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
	http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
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

// sleepText writes a sleep delay in seconds as people say it: 5 minutes, 1 hour.
func sleepText(sec int) string {
	switch d := time.Duration(sec) * time.Second; {
	case d%time.Hour == 0:
		if d == time.Hour {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%d minutes", d/time.Minute)
	}
	return fmt.Sprintf("%d seconds", sec)
}

// varSource names where a variable comes from, for its chip: shared, the environment's
// name, a linked service's name, or tarmac for platform variables.
func varSource(source, env string) string {
	switch {
	case source == "project":
		return "shared"
	case source == "environment":
		return env
	case source == "platform":
		return "tarmac"
	case strings.HasPrefix(source, "link:"):
		return strings.TrimPrefix(source, "link:")
	}
	return source
}

// decimalBytes writes sizes in powers of 1000, like volume limits and Docker: 52.4 MB.
func decimalBytes(n int64) string {
	switch {
	case n >= 1e12:
		return fmt.Sprintf("%.2f TB", float64(n)/1e12)
	case n >= 1e9:
		return fmt.Sprintf("%.2f GB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.0f kB", float64(n)/1e3)
	}
	return fmt.Sprintf("%d B", n)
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
	funcs := template.FuncMap{"list": func(v ...string) []string { return v }, "icon": serviceIcon, "ago": ago, "inProgress": inProgress, "duration": duration, "num": num, "bytes": humanBytes, "dbytes": decimalBytes, "varSource": varSource, "sleepText": sleepText, "atoi": func(v string) int { n, _ := strconv.Atoi(v); return n }, "gb": func(mb int) float64 { return float64(mb) / 1000 },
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
	projectPage    = page(projectHTML)
	envPage        = page(envHTML)
	servicePage    = page(serviceHTML)
	deploymentPage = page(deploymentHTML)
	runPage        = page(runHTML)
	newServicePage = page(newServiceHTML)
	errorPage      = page(`{{define "content"}}<h1>Something's wrong</h1><p class="err">{{.Err}}</p><p><a href="/">← Projects</a></p>{{end}}`)
)

const layoutHTML = `{{define "layout"}}<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
{{if .Refresh}}<noscript><meta http-equiv="refresh" content="2"></noscript>{{end}}
<title>{{.Title}} · tarmac</title>
<link rel="preconnect" href="https://fonts.googleapis.com"><link rel="preconnect" href="https://fonts.gstatic.com" crossorigin>
<link rel="stylesheet" href="https://fonts.googleapis.com/css2?family=Inter:wght@400;500;600&display=swap">
<style>
  /* Design language: cool grey page, white hairline panels with a 1px drop, 6px corners,
     indigo selection rings, mono uppercase chips, black primary actions. */
  :root { --bg: #f2f5f9; --fg: #0b0c0e; --mid: #5f6268; --muted: #85878b; --line: #e3e7ec; --card: #fff; --subtle: #f7f9fc;
          --ok: #13803b; --ok-bg: #e7f7ec; --bad: #c42b2b; --bad-bg: #fdecec;
          --busy: #9a5b00; --busy-bg: #fff4e0; --link: #4c3ff0; --tab: #eef1f5; --series-1: #5b4eff;
          --accent: #5b4eff; --accent-bg: #f1f0ff; --r: 6px; --drop: 0 1px 0 rgb(0 0 0 / .05);
          --mono: ui-monospace, SFMono-Regular, "SF Mono", Menlo, monospace; color-scheme: light; }
  @media (prefers-color-scheme: dark) {
    :root { --bg: #0a0b0d; --fg: #f3f4f6; --mid: #b4b7bd; --muted: #8a8e96; --line: #24272d; --card: #121418; --subtle: #171a1f;
            --ok: #4ade80; --ok-bg: #0c2a18; --bad: #f87171; --bad-bg: #3a1214;
            --busy: #fbbf24; --busy-bg: #33230a; --link: #a49dff; --tab: #1d2026; --series-1: #8279ff;
            --accent: #7b70ff; --accent-bg: #1c1a3a; --drop: 0 1px 0 rgb(0 0 0 / .4); color-scheme: dark; }
  }
  * { box-sizing: border-box; }
  body { margin: 0; background: var(--bg); color: var(--fg); font: 14px/1.5 Inter, ui-sans-serif, system-ui, -apple-system, sans-serif;
    font-feature-settings: "cv11", "ss01"; -webkit-font-smoothing: antialiased; }
  header { border-bottom: 1px solid var(--line); background: var(--card); }
  header > div, main { max-width: 66rem; margin: 0 auto; padding: 0 1rem; }
  header > div { display: flex; align-items: center; justify-content: space-between; height: 3.25rem; gap: 1rem; }
  .crumbs { display: flex; align-items: center; gap: .4rem; min-width: 0; overflow-x: auto; scrollbar-width: none; white-space: nowrap; font-size: 14px; }
  .crumbs a { color: var(--mid); text-decoration: none; } .crumbs a:hover { color: var(--fg); }
  .crumbs > span:last-child:not(.sep) { color: var(--fg); font-weight: 500; }
  .crumbs .sep { color: var(--muted); opacity: .6; font-size: 14px; }
  .crumbs .brand { display: inline-flex; align-items: center; gap: .5rem; font-weight: 600; color: var(--fg); letter-spacing: -.01em; }
  .logo { width: 1.25rem; height: 1.25rem; border-radius: 5px; flex: none; background: linear-gradient(135deg, var(--fg) 0 55%, var(--accent) 55%); }
  .crumbs form { margin: 0; }
  .crumbs select { border: 0; height: 2rem; padding: 0 1.5rem 0 .5rem; border-radius: var(--r); font-weight: 500; font-size: 14px; color: var(--fg); cursor: pointer; appearance: none; -webkit-appearance: none;
    background: transparent url("data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' width='10' height='10' viewBox='0 0 10 10'%3E%3Cpath d='M2 4l3 3 3-3' fill='none' stroke='%2371717a' stroke-width='1.5'/%3E%3C/svg%3E") no-repeat right .45rem center; }
  .crumbs select { field-sizing: content; box-shadow: none; }
  .crumbs select:hover { background-color: var(--tab); }
  .me { display: flex; align-items: center; gap: 1rem; font-size: .9rem; flex: none; }
  details.menu { position: relative; } details.menu > summary { list-style: none; cursor: pointer; } details.menu > summary::-webkit-details-marker { display: none; }
  .avatar { width: 2rem; height: 2rem; border-radius: 50%; background: var(--fg); color: var(--bg); display: grid; place-items: center; font-weight: 600; font-size: .8rem; text-transform: uppercase; }
  .menu-body { position: absolute; right: 0; top: calc(100% + .45rem); min-width: 15rem; background: var(--card); border: 1px solid var(--line); border-radius: var(--r);
    box-shadow: 0 1px 0 rgb(0 0 0 / .04), 0 12px 32px rgb(15 20 30 / .12); padding: .3rem; z-index: 10; }
  .menu-body p { margin: 0 0 .3rem; padding: .5rem .6rem .6rem; border-bottom: 1px solid var(--line); font-size: 13px; overflow-wrap: anywhere; }
  .menu-body a, .menu-body button.link { display: block; width: 100%; text-align: left; padding: .4rem .6rem; border-radius: 4px; color: var(--fg); text-decoration: none; font-size: 13px; }
  .menu-body a:hover, .menu-body button.link:hover { background: var(--tab); text-decoration: none; }
  .menu-body form { margin: 0; }
  .pill { display: inline-block; margin-left: .3rem; padding: 0 .4rem; border-radius: 4px; box-shadow: inset 0 0 0 1px var(--line); background: var(--subtle);
    font: 500 10px/1.7 var(--mono); text-transform: uppercase; letter-spacing: .04em; color: var(--mid); vertical-align: 1px; }
  .pill.owner { background: var(--fg); box-shadow: none; color: var(--bg); }
  main { padding-top: 1.75rem; padding-bottom: 3rem; }
  h1 { font-size: 1.375rem; font-weight: 600; letter-spacing: -.015em; margin: 0 0 1rem; display: flex; gap: .6rem; align-items: center; flex-wrap: wrap; }
  h2 { font-size: 1rem; font-weight: 500; margin: 2rem 0 .6rem; }
  a { color: var(--link); text-underline-offset: 2px; }
  .card { background: var(--card); border: 1px solid var(--line); border-radius: var(--r); box-shadow: var(--drop); overflow-x: auto; }
  table { border-collapse: collapse; width: 100%; }
  th, td { text-align: left; padding: .65rem 1rem; border-bottom: 1px solid var(--line); white-space: nowrap; }
  th { font: 500 10.5px/1.4 var(--mono); text-transform: uppercase; letter-spacing: .05em; color: var(--muted); background: var(--subtle); }
  tr:last-child td { border-bottom: 0; }
  tr:has(td):hover > td { background: color-mix(in srgb, var(--subtle) 70%, transparent); }
  td a { color: var(--fg); text-decoration: none; } td a:hover { text-decoration: underline; }
  td.wrap { white-space: normal; } .err { color: var(--bad); font-size: 13px; }
  .muted { color: var(--muted); }
  /* Chips: mono, uppercase, inset hairline. */
  .badge { display: inline-flex; align-items: center; gap: .35rem; padding: 0 .45rem; border-radius: 4px; font: 500 10.5px/1.75 var(--mono);
           text-transform: uppercase; letter-spacing: .04em; background: var(--subtle); color: var(--mid); box-shadow: inset 0 0 0 1px var(--line); }
  .badge.live, .badge.ready, .badge.succeeded { background: var(--ok-bg); color: var(--ok); box-shadow: inset 0 0 0 1px color-mix(in srgb, var(--ok) 22%, transparent); }
  .badge.live::before, .badge.ready::before, .badge.building::before, .badge.deploying::before, .badge.provisioning::before, .badge.running::before {
    content: ""; width: 5px; height: 5px; border-radius: 50%; background: currentColor; }
  .badge.building::before, .badge.deploying::before, .badge.provisioning::before, .badge.running::before { animation: pulse 1.2s ease-in-out infinite; }
  @keyframes pulse { 50% { opacity: .25; } }
  .tiles { display: grid; grid-template-columns: repeat(auto-fill, minmax(11rem, 1fr)); gap: .6rem; }
  .tile { background: var(--card); border: 1px solid var(--line); border-radius: var(--r); box-shadow: var(--drop); padding: .8rem 1rem .6rem; }
  .tile .label { color: var(--muted); font: 500 10.5px/1.6 var(--mono); text-transform: uppercase; letter-spacing: .05em; }
  .tile .value { font-size: 1.375rem; font-weight: 600; letter-spacing: -.01em; }
  /* Charts: one series in the accent, a 10% wash under a 2px line, hairline grid, HTML text and hover on top. */
  .chart { display: grid; grid-template-columns: minmax(0, 1fr) 3.25rem; column-gap: .6rem; margin-top: .9rem; }
  .chart.compact { display: block; margin-top: .45rem; }
  .plot { position: relative; height: 7.5rem; cursor: crosshair; touch-action: pan-y; border-radius: 2px; }
  .chart.compact .plot { height: 44px; }
  .plot:focus-visible { outline-offset: 4px; }
  .plot svg { position: absolute; inset: 0; width: 100%; height: 100%; display: block; overflow: visible; }
  .plot .line { fill: none; stroke: var(--series-1); stroke-width: 2; stroke-linejoin: round; stroke-linecap: round; vector-effect: non-scaling-stroke; }
  .plot .area { fill: var(--series-1); fill-opacity: .1; }
  .plot .grid { stroke: var(--line); stroke-width: 1; vector-effect: non-scaling-stroke; shape-rendering: crispEdges; }
  .plot .end, .plot .hdot { position: absolute; width: 8px; height: 8px; margin: -4px 0 0 -4px; border-radius: 50%; background: var(--series-1);
    box-shadow: 0 0 0 2px var(--card); pointer-events: none; }
  .plot .cross { position: absolute; top: 0; bottom: 0; width: 1px; margin-left: -.5px; background: color-mix(in srgb, var(--fg) 30%, transparent); pointer-events: none; }
  .plot .cross, .plot .hdot, .plot .tip { display: none; }
  .plot.hover .cross, .plot.hover .hdot { display: block; } .plot.hover .end { visibility: hidden; }
  .plot .tip { position: absolute; bottom: calc(100% + 8px); z-index: 3; flex-direction: column; padding: .35rem .6rem; border-radius: 5px; pointer-events: none;
    background: var(--fg); color: var(--bg); white-space: nowrap; box-shadow: 0 6px 20px rgb(0 0 0 / .18); transform: translateX(-50%); }
  .plot.hover .tip { display: flex; }
  .plot .tip.l { transform: none; } .plot .tip.r { transform: translateX(-100%); }
  .plot .tip strong { font-size: 13px; font-weight: 600; } .plot .tip span { font: 10.5px/1.5 var(--mono); opacity: .7; }
  .yaxis { position: relative; font: 10.5px/1 var(--mono); color: var(--muted); font-variant-numeric: tabular-nums; }
  .yaxis span { position: absolute; left: 0; transform: translateY(-50%); white-space: nowrap; }
  .xaxis { position: relative; height: 1.1rem; margin-top: .4rem; font: 10.5px/1 var(--mono); color: var(--muted); }
  .xaxis span { position: absolute; top: 0; transform: translateX(-50%); white-space: nowrap; }
  .xaxis .x0 { transform: none; } .xaxis .x3 { transform: translateX(-100%); }
  .tiles.metrics { grid-template-columns: repeat(auto-fill, minmax(19rem, 1fr)); gap: .75rem; }
  .tiles.metrics .tile { padding: 1rem 1.1rem .8rem; }
  .tile-head { display: flex; justify-content: space-between; align-items: flex-start; gap: 1rem; }
  .range-stats { display: grid; grid-template-columns: auto auto; gap: .1rem .6rem; padding: .15rem 0 0; margin: 0; font-size: 12px; text-align: right; }
  .range-stats dt { color: var(--muted); font: 10.5px/1.6 var(--mono); text-transform: uppercase; letter-spacing: .05em; }
  .range-stats dd { margin: 0; color: var(--mid); }
  .console input { flex: 1; font: 13px var(--mono); padding: .4rem .6rem;
                   border: 1px solid var(--line); border-radius: var(--r); background: var(--card); color: var(--fg); }
  .badge.failed { background: var(--bad-bg); color: var(--bad); box-shadow: inset 0 0 0 1px color-mix(in srgb, var(--bad) 22%, transparent); }
  .badge.awaiting_approval { background: var(--busy-bg); color: var(--busy); box-shadow: inset 0 0 0 1px var(--busy); }
  .badge.queued, .badge.building, .badge.deploying, .badge.provisioning, .badge.running { background: var(--busy-bg); color: var(--busy);
    box-shadow: inset 0 0 0 1px color-mix(in srgb, var(--busy) 22%, transparent); }
  .type { display: inline-block; font: 500 10.5px/1.75 var(--mono); text-transform: uppercase; letter-spacing: .04em; color: var(--mid);
    background: var(--subtle); box-shadow: inset 0 0 0 1px var(--line); border-radius: 4px; padding: 0 .45rem; }
  .tabs { display: flex; gap: .4rem; flex-wrap: wrap; margin: 0 0 1.2rem; }
  .tabs a { padding: .3rem .8rem; border-radius: var(--r); text-decoration: none; color: var(--fg); background: var(--tab); font-size: 13px; }
  .tabs a.on { background: var(--fg); color: var(--bg); }
  dl { display: grid; grid-template-columns: max-content 1fr; gap: .5rem 1.5rem; margin: 0; padding: 1rem; }
  dt { color: var(--muted); } dd { margin: 0; overflow-wrap: anywhere; }
  pre { background: var(--card); border: 1px solid var(--line); border-radius: var(--r); padding: .9rem 1rem; overflow: auto;
        font: 12.5px/1.6 var(--mono); }
  pre.log { max-height: 32rem; white-space: pre-wrap; word-break: break-word; background: #0b0c0f; color: #d6d9df; border-color: #0b0c0f; }
  code { font: 12.5px var(--mono); }
  .actions { display: flex; gap: .5rem; flex-wrap: wrap; margin: 0 0 1.25rem; }
  .actions form { margin: 0; }
  button, a.button { font: inherit; font-size: 13.5px; font-weight: 500; padding: 0 .9rem; border-radius: var(--r); border: 1px solid var(--line);
           background: var(--card); color: var(--fg); cursor: pointer; box-shadow: var(--drop); }
  a.button { display: inline-flex; align-items: center; gap: .4rem; height: 2.25rem; text-decoration: none; white-space: nowrap; }
  button.primary, a.button.primary { background: var(--fg); color: var(--bg); border-color: transparent; }
  .empty { text-align: center; padding: 2.5rem 1rem; } .empty pre { display: inline-block; text-align: left; }
  button.link { border: 0; background: none; padding: 0; color: var(--link); cursor: pointer; font-size: 13.5px; font-weight: 400; box-shadow: none; }
  .auth { max-width: 24rem; margin: 3rem auto; padding: 1.5rem 1.5rem 1.75rem; background: var(--card); border: 1px solid var(--line); border-radius: var(--r); box-shadow: var(--drop); }
  .auth h1 { margin-bottom: 1.25rem; }
  .auth input { width: 100%; margin: .3rem 0 .9rem; padding: .5rem .7rem; font: inherit;
    border: 1px solid var(--line); border-radius: var(--r); background: var(--card); color: var(--fg); }
  .auth label { font-size: 13px; font-weight: 500; color: var(--fg); } .auth button { width: 100%; }
  .auth form + form { margin-top: .5rem; }
  .flash { background: var(--accent-bg); color: var(--fg); padding: .6rem 1rem; border-radius: var(--r); margin-bottom: 1.25rem; font-size: 13.5px;
    box-shadow: inset 0 0 0 1px color-mix(in srgb, var(--accent) 25%, transparent); }
  .flash.bad { background: var(--bad-bg); color: var(--bad); box-shadow: inset 0 0 0 1px color-mix(in srgb, var(--bad) 25%, transparent); }
  [hidden] { display: none !important; }
  input:not([type=checkbox]):not([type=radio]):not([type=file]), select, textarea { font: inherit; font-size: 13.5px; padding: .4rem .7rem;
    border: 1px solid var(--line); border-radius: var(--r); background: var(--card); color: var(--fg); min-width: 0; box-shadow: var(--drop);
    transition: border-color .12s, box-shadow .12s; }
  input:not([type=checkbox]):not([type=radio]):not([type=file]):focus, select:focus, textarea:focus { outline: none; border-color: var(--accent);
    box-shadow: 0 0 0 3px color-mix(in srgb, var(--accent) 18%, transparent); }
  input[type=checkbox], input[type=radio] { accent-color: var(--accent); }
  input[type=file] { font: inherit; font-size: 13px; max-width: 100%; }
  textarea { width: 100%; min-height: 5.5rem; font: 12.5px/1.6 var(--mono); resize: vertical; }
  .form { padding: 1rem; display: flex; flex-wrap: wrap; gap: .75rem; align-items: flex-end; margin: 0; }
  .card > .form + .form, .card > table + .form, .card > p + .form { border-top: 1px solid var(--line); }
  .form label { display: flex; flex-direction: column; gap: .3rem; font-size: 12.5px; font-weight: 500; color: var(--mid); }
  .form label.check { flex-direction: row; align-items: center; gap: .45rem; font-size: 13.5px; font-weight: 400; color: var(--fg); padding-bottom: .45rem; }
  .form .grow { flex: 1 1 14rem; } .form .full { flex-basis: 100%; }
  .form .hint { flex-basis: 100%; margin: 0; font-size: 13px; color: var(--muted); }
  .card > p.pad { margin: 0; padding: .85rem 1rem; }
  details.panel { background: var(--card); border: 1px solid var(--line); border-radius: var(--r); box-shadow: var(--drop); margin: .6rem 0 1rem; }
  details.panel > summary { cursor: pointer; padding: .6rem 1rem; font-weight: 500; font-size: 13.5px; }
  details.panel[open] > summary { border-bottom: 1px solid var(--line); }
  details.reveal { display: inline; } details.reveal > summary { cursor: pointer; color: var(--muted); display: inline; list-style: none; }
  details.reveal > summary::-webkit-details-marker { display: none; } details.reveal[open] > summary { display: none; }
  button.danger { color: var(--bad); border-color: var(--bad); }
  button:disabled { opacity: .55; cursor: progress; }
  td.end { text-align: right; width: 1%; }
  h3 { font-size: .9rem; margin: 1.2rem 0 .5rem; color: var(--muted); font-weight: 500; }
  /* Controls share one height, so a row of them lines up. */
  input:not([type=checkbox]):not([type=radio]):not([type=file]), select, button:not(.link) { height: 2.25rem; }
  button:not(.link):not(:disabled):hover, a.button:hover { background: var(--subtle); border-color: color-mix(in srgb, var(--fg) 18%, var(--line)); }
  button.primary:not(:disabled):hover, a.button.primary:hover { background: var(--fg); border-color: transparent; opacity: .86; }
  button.danger:not(:disabled):hover { background: var(--bad-bg); }
  button.link:hover { text-decoration: underline; }
  :focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
  header { position: sticky; top: 0; z-index: 5; }
  h2[id], details[id] { scroll-margin-top: 4.5rem; }
  h1 .type, h1 .badge { font-weight: 500; }
  .badge { white-space: nowrap; } .badge:empty { display: none; }
  .badge.cancelled, .badge.rejected, .badge.superseded, .badge.not_deployed { background: var(--tab); }
  th.num, td.num { text-align: right; font-variant-numeric: tabular-nums; }
  .card.scroll { max-height: 28rem; overflow: auto; }
  .card.scroll th { position: sticky; top: 0; background: var(--card); box-shadow: inset 0 -1px var(--line); z-index: 1; }
  .card + .card { margin-top: .8rem; }
  .card > .pad { margin: 0; padding: .8rem .9rem; } .card > .pad + .pad, .card > dl + .pad, .card > .pad + .form, .card > dl + .form { border-top: 1px solid var(--line); }
  tr.total td { position: sticky; bottom: 0; background: var(--card); font-weight: 600; box-shadow: inset 0 1px var(--line); }
  fieldset.events { border: 0; padding: 0; margin: 0; display: flex; flex-wrap: wrap; gap: .1rem 1.1rem; }
  fieldset.events legend { font-size: .8rem; color: var(--muted); padding: 0; margin-bottom: .35rem; }
  fieldset.events label.check { padding-bottom: 0; } fieldset.events code { font-size: 12px; color: var(--fg); }
  table.kv td:first-child { width: 1%; padding-right: 2rem; }
  .rows > .row { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: .6rem 1.5rem; padding: .85rem .9rem; margin: 0; }
  .rows > .row + .row { border-top: 1px solid var(--line); } .rows > p.row { display: block; }
  .row .what { flex: 1 1 16rem; min-width: 0; } .row .what strong { display: block; font-weight: 600; font-size: .92rem; }
  .row .what span { color: var(--muted); font-size: .85rem; }
  .row .how { display: flex; gap: .5rem; align-items: center; } .row .how input { width: 14rem; max-width: 100%; }
  .card.danger { border-color: color-mix(in srgb, var(--bad) 35%, var(--line)); }
  dialog.modal { border: 1px solid var(--line); border-radius: var(--r); padding: 0; width: min(30rem, calc(100vw - 2rem)); background: var(--card); color: var(--fg);
    box-shadow: 0 1px 0 rgb(0 0 0 / .04), 0 24px 64px rgb(15 20 30 / .22); }
  dialog.modal::backdrop { background: rgb(12 16 24 / .35); backdrop-filter: blur(2px); }
  dialog.modal .form { padding: 1.1rem 1.2rem 1.2rem; gap: .8rem; }
  dialog.modal > .form + .form { border-top: 1px solid var(--line); }
  dialog.modal h2 { flex-basis: 100%; margin: 0 0 .2rem; font-size: 1.05rem; }
  dialog.modal > h2 { margin: 0; padding: 1.1rem 1.2rem 0; }
  dialog.modal .form label:not(.check) { flex-basis: 100%; } dialog.modal label.check { padding-bottom: 0; }
  dialog.modal .form > button { margin-left: auto; }
  dialog.modal > .hint { margin: 0; padding: 0 1.2rem 1rem; font-size: .85rem; color: var(--muted); }
  .modal-actions { flex-basis: 100%; display: flex; justify-content: flex-end; gap: .5rem; margin-top: .3rem; }
  dialog.modal > .modal-actions { padding: 0 1.2rem 1.1rem; margin: 0; }
  dialog.modal.wide { width: min(36rem, calc(100vw - 2rem)); }
  .section-head { display: flex; align-items: center; justify-content: space-between; gap: 1rem; margin: 2rem 0 .6rem; }
  .section-head > h2, .section-head > h3, .section-head > h1 { margin: 0; }
  .section-head:has(> h1) { margin: 0 0 1rem; } .section-head:has(> h3) { margin: 1.2rem 0 .5rem; }
  .section-head button { height: 2rem; font-size: .85rem; }
  form.title-edit { display: inline-flex; margin: 0; }
  form.title-edit input.title:not([type=hidden]) { font: inherit; letter-spacing: inherit; color: var(--fg); height: auto; padding: 0 .3rem; margin-left: -.3rem;
    border: 1px solid transparent; border-radius: 6px; background: transparent; field-sizing: content; box-sizing: content-box; min-width: 4ch; max-width: 100%; }
  form.title-edit input.title:hover { border-color: var(--line); }
  form.title-edit input.title:focus { border-color: var(--link); background: var(--card); outline: none; }
  /* Underline tabs: the active one gets a 1px ink line over the hairline. */
  .tabbar { display: flex; gap: 1.25rem; box-shadow: inset 0 -1px var(--line); margin: 0 0 1.5rem; overflow-x: auto; scrollbar-width: none; }
  .tabbar a { padding: .5rem .25rem .5rem 0; color: var(--mid); text-decoration: none; white-space: nowrap; font-size: 14px; }
  .tabbar a:hover { color: var(--fg); } .tabbar a.on { color: var(--fg); box-shadow: inset 0 -1px var(--fg); }
  section.tab > :first-child, section.tab > .section-head:first-child { margin-top: 0; }
  .kebab { width: 2rem; height: 2rem; display: grid; place-items: center; border-radius: var(--r); color: var(--muted); font-size: 1.15rem; line-height: 1; }
  .kebab:hover, details.menu[open] > .kebab { background: var(--tab); color: var(--fg); }
  .row-menu .menu-body { min-width: 11rem; }
  .menu-body button.link.bad { color: var(--bad); }
  .section-head .row-menu { margin-left: auto; }
  .stats { grid-template-columns: repeat(4, minmax(0, 1fr)); margin-bottom: 1.4rem; }
  .tile .sub { font-size: .8rem; color: var(--muted); margin-top: .15rem; }
  .tile .value.bad, .tile .sub.bad { color: var(--bad); }
  .dot { width: .55rem; height: .55rem; border-radius: 50%; background: var(--line); flex: none; }
  .svc-icon.blank { display: inline-block; background: var(--tab); }
  .dot.ok { background: var(--ok); } .dot.busy { background: var(--busy); } .dot.bad { background: var(--bad); }
  .head-actions { display: flex; align-items: center; gap: .5rem; }
  .seg { display: inline-flex; gap: 2px; padding: 2px; border: 1px solid var(--line); border-radius: var(--r); background: var(--card); }
  .seg button { width: 2rem; height: calc(2.25rem - 6px); padding: 0; border: 0; border-radius: 6px; background: transparent; color: var(--muted); display: grid; place-items: center; }
  .seg a { display: grid; place-items: center; min-width: 2.2rem; height: calc(2rem - 6px); padding: 0 .5rem; border-radius: 6px; color: var(--muted); text-decoration: none; font-size: .82rem; }
  .seg a:hover { color: var(--fg); } .seg a[aria-current] { background: var(--tab); color: var(--fg); font-weight: 500; }
  .seg button svg { fill: currentColor; } .seg button[aria-pressed=true] { background: var(--tab); color: var(--fg); }
  .tile .value .of { font-size: .9rem; font-weight: 400; color: var(--muted); }
  .stats.three { grid-template-columns: repeat(3, minmax(0, 1fr)); margin-bottom: .8rem; }
  .copyline { display: flex; align-items: center; gap: .6rem; margin: .35rem 0 .6rem; padding: .45rem .6rem; background: var(--tab); border-radius: var(--r); }
  .copyline code { flex: 1; min-width: 0; overflow-x: auto; white-space: nowrap; }
  dialog.modal .form .full > strong { display: block; margin-bottom: .2rem; }
  .extlist { max-height: 22rem; overflow: auto; border: 1px solid var(--line); border-radius: var(--r); }
  .extrow { display: flex; align-items: center; gap: .8rem; margin: 0; padding: .55rem .7rem; font-size: .86rem; }
  .extrow + .extrow { border-top: 1px solid var(--line); } .extrow > div { flex: 1; min-width: 0; } .extrow button { height: 2rem; }
  .terminal { height: 26rem; padding: .5rem; background: #0b0b0f; border-radius: var(--r); overflow: hidden; }
  .terminal.full { position: fixed; inset: 0; z-index: 50; height: auto; border-radius: 0; padding: .8rem; }
  .terminal .xterm { height: 100%; }
  body.term-full [data-term-full] { position: fixed; top: .7rem; right: 1rem; z-index: 51; }
  table.recent td.what { max-width: 26rem; overflow: hidden; text-overflow: ellipsis; }
  table.recent a { text-decoration: none; color: var(--fg); } table.recent a:hover { text-decoration: underline; }
  @media (max-width: 760px) { .stats { grid-template-columns: repeat(2, minmax(0, 1fr)); } }
  .svc-icon { width: 1.3rem; height: 1.3rem; flex: none; padding: 2px; border: 1px solid var(--line); border-radius: 6px;
    background: #fff; object-fit: contain; vertical-align: middle; } /* white: dark logos stay visible in dark mode */
  h1 .svc-icon { width: 2rem; height: 2rem; padding: 3px; border-radius: var(--r); }
  a.svc-name { display: inline-flex; align-items: center; gap: .55rem; }
  .chips { display: flex; flex-wrap: wrap; gap: .3rem; }
  .chips code { background: var(--tab); border-radius: 5px; padding: .05rem .4rem; font-size: 12px; }
  .toc { display: flex; flex-wrap: wrap; gap: .2rem 1rem; font-size: .85rem; margin: 0 0 1.2rem; }
  .toc a { color: var(--muted); text-decoration: none; } .toc a:hover { color: var(--fg); text-decoration: underline; }
  .form > .hint { align-self: center; }
  .form .inline { flex-direction: row; align-items: center; gap: .5rem; font-size: .88rem; }
  .actions .muted { align-self: center; font-size: .88rem; }
  @media (max-width: 640px) {
    .crumbs .brand .wide { display: none; }
    .crumbs select { max-width: 9rem; text-overflow: ellipsis; }
    main { padding-top: 1rem; } h1 { font-size: 1.3rem; } h2 { margin-top: 1.6rem; }
    dl { grid-template-columns: 1fr; gap: 0; } dt { margin-top: .5rem; font-size: .82rem; } dt:first-child { margin-top: 0; }
    th, td { padding: .5rem .7rem; }
    .auth { margin: 1.5rem auto; }
    .console { flex-wrap: wrap; } .console input { flex-basis: 100%; }
  }
  .seg { border-radius: var(--r); box-shadow: var(--drop); } .seg button { box-shadow: none; border-radius: 4px; } .seg a { border-radius: 4px; }
  .seg button:not(:disabled):hover { background: var(--tab); border: 0; }
  /* Panels: a section with its heading inside. */
  .panel { background: var(--card); border: 1px solid var(--line); border-radius: var(--r); box-shadow: var(--drop); padding: 1rem 1.5rem 1.5rem; margin-top: .75rem; }
  .panel > h2 { margin: 0; font-size: 16px; font-weight: 500; }
  .panel > .sub { margin: .15rem 0 1rem; color: var(--muted); font-size: 13px; }
  .panel > .tabbar { margin-bottom: 1.25rem; }
  /* Choice tiles: radios dressed as cards; the chosen one gets an indigo ring inside a white one. */
  .choices { display: grid; gap: .75rem; grid-template-columns: repeat(auto-fit, minmax(14rem, 1fr)); }
  .choices.logos { grid-template-columns: repeat(auto-fill, minmax(9rem, 1fr)); }
  .choice { position: relative; display: flex; gap: .75rem; align-items: flex-start; padding: 1rem 1.5rem; min-width: 0; cursor: pointer;
    background: var(--card); border: 1px solid var(--line); border-radius: var(--r); box-shadow: var(--drop); transition: border-color .12s, background-color .12s; }
  .choice:hover { border-color: color-mix(in srgb, var(--fg) 22%, var(--line)); }
  .choice > input { position: absolute; opacity: 0; pointer-events: none; }
  .choice:has(> input:checked) { background: var(--subtle); border-color: transparent;
    box-shadow: inset 0 0 0 2px var(--accent), inset 0 0 0 4px var(--card), var(--drop); }
  .choice:has(> input:focus-visible) { outline: 2px solid var(--accent); outline-offset: 2px; }
  .choice .ico { width: 1.15rem; height: 1.15rem; flex: none; margin-top: .2rem; }
  .choice strong { display: block; font-size: 15px; font-weight: 500; line-height: 1.4; }
  .choice .d { display: block; margin-top: .15rem; color: var(--muted); font-size: 13px; line-height: 1.4; }
  .choices.logos .choice { flex-direction: column; align-items: center; text-align: center; gap: .55rem; padding: 1.1rem .75rem 1rem; }
  .choices.logos .choice img { width: 2.25rem; height: 2.25rem; object-fit: contain; border-radius: 6px; }
  .choices.logos .choice strong { font-size: 13.5px; }
  .choices.logos .choice .d { font-size: 12px; }
  .fields { display: grid; grid-template-columns: repeat(auto-fill, minmax(18rem, 1fr)); gap: 1.1rem 1.5rem; }
  .field { display: flex; flex-direction: column; gap: .35rem; min-width: 0; font-size: 13px; font-weight: 500; }
  .field small { color: var(--muted); font-size: 12px; font-weight: 400; }
  /* The sticky bar that sums a create form up and submits it. */
  body:has(.actionbar) main { padding-bottom: 7rem; }
  .actionbar { position: fixed; left: 0; right: 0; bottom: 0; z-index: 6; background: color-mix(in srgb, var(--card) 94%, transparent);
    backdrop-filter: saturate(1.4) blur(10px); border-top: 1px solid var(--line); }
  .actionbar > div { max-width: 66rem; margin: 0 auto; padding: .75rem 1rem; display: flex; align-items: center; gap: .6rem; }
  .actionbar .summary { flex: 1; min-width: 0; display: flex; align-items: center; gap: .45rem; overflow: hidden; white-space: nowrap; font-size: 14px; color: var(--mid); }
  .actionbar .summary .sep { color: var(--muted); opacity: .6; }
  .actionbar .summary strong { color: var(--fg); font-weight: 600; overflow: hidden; text-overflow: ellipsis; }
  .actionbar button.primary { height: 2.5rem; padding: 0 1.1rem; font-size: 15px; }
  .actionbar a.button { height: 2.5rem; }
  @media (max-width: 760px) {
    .actionbar .summary { visibility: hidden; }
    .choices.kinds { grid-template-columns: 1fr; }
    .panel { padding: 1rem; }
  }
  /* Project cards: name and state, one smooth trend, three quiet numbers. The whole card
     opens the project; only the small arrow opens the app. */
  .pgrid { display: grid; grid-template-columns: repeat(auto-fill, minmax(18rem, 1fr)); gap: .75rem; }
  .pcard { position: relative; display: flex; flex-direction: column; min-width: 0; padding: 1rem 1.1rem .9rem;
    background: var(--card); border: 1px solid var(--line); border-radius: var(--r); box-shadow: var(--drop); transition: border-color .15s, box-shadow .15s; }
  .pcard:hover { border-color: color-mix(in srgb, var(--fg) 20%, var(--line)); box-shadow: 0 1px 0 rgb(0 0 0 / .04), 0 6px 20px rgb(15 20 30 / .06); }
  .pcard-head { display: flex; align-items: center; gap: .65rem; min-width: 0; }
  .pcard-head .svc-icon { width: 2rem; height: 2rem; padding: 4px; border-radius: 7px; }
  .pcard-title { flex: 1; min-width: 0; display: flex; flex-direction: column; }
  .pcard-name { font-size: 15px; font-weight: 600; color: var(--fg); text-decoration: none; line-height: 1.3; }
  .pcard-name::after { content: ""; position: absolute; inset: 0; z-index: 1; border-radius: var(--r); }
  .pcard-name:focus-visible { outline: none; } .pcard:has(.pcard-name:focus-visible) { outline: 2px solid var(--accent); outline-offset: 2px; }
  .pcard-sub { display: flex; align-items: center; gap: .35rem; font-size: 12.5px; color: var(--muted); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
  .pcard-sub .dot { width: 6px; height: 6px; }
  .pcard-open { position: relative; z-index: 2; flex: none; display: grid; place-items: center; width: 1.9rem; height: 1.9rem; border-radius: var(--r); color: var(--muted); }
  .pcard-open:hover { background: var(--tab); color: var(--fg); }
  .pcard-trend { margin: .9rem -.1rem .1rem; } .pcard-trend .plot { height: 46px; }
  .pcard-stats { display: flex; align-items: center; gap: .9rem; margin-top: .6rem; font-size: 12.5px; color: var(--muted); white-space: nowrap; }
  .pcard-stats strong { color: var(--fg); font-weight: 600; }
  .pcard-stats .bad, .pcard-stats .bad strong { color: var(--bad); }
  .pcard-when { margin-left: auto; display: inline-flex; align-items: center; gap: .35rem; overflow: hidden; text-overflow: ellipsis; }
  .pcard-when .dot { width: 6px; height: 6px; }
  .pgrid-head { display: none; }
  .pgrid.list { grid-template-columns: 1fr; gap: 0; background: var(--card); border: 1px solid var(--line); border-radius: var(--r); box-shadow: var(--drop); overflow: hidden; }
  .pgrid.list .pgrid-head, .pgrid.list .pcard { display: grid; grid-template-columns: minmax(14rem, 1.3fr) minmax(10rem, 1fr) minmax(17rem, 1.1fr); align-items: center; gap: 1.5rem; }
  .pgrid.list .pgrid-head { padding: .5rem 1.1rem; font: 500 10.5px/1.6 var(--mono); text-transform: uppercase; letter-spacing: .05em; color: var(--muted);
    background: var(--subtle); border-bottom: 1px solid var(--line); }
  .pgrid.list .pcard { padding: .7rem 1.1rem; border: 0; border-radius: 0; box-shadow: none; }
  .pgrid.list .pcard + .pcard { border-top: 1px solid var(--line); }
  .pgrid.list .pcard:hover { background: var(--subtle); }
  .pgrid.list .pcard-name::after { border-radius: 0; }
  .pgrid.list .pcard-trend { margin: 0; } .pgrid.list .pcard-trend .plot { height: 26px; } .pgrid.list .pcard-trend .chart { margin-top: 0; }
  .pgrid.list .pcard-stats { margin: 0; }
  @media (max-width: 760px) {
    .pgrid.list .pgrid-head { display: none; }
    .pgrid.list .pcard { grid-template-columns: 1fr; row-gap: .4rem; } .pgrid.list .pcard-trend { display: none; }
  }
  /* Filters: one row above what they scope. */
  .filters { display: flex; flex-wrap: wrap; align-items: center; gap: .5rem; margin: 0 0 .6rem; }
  .filters .spacer { flex: 1; }
  .filters .seg a { height: calc(2.25rem - 6px); }
  .filters select { max-width: 14rem; }
  p.scope { margin: 0 0 1rem; font-size: 13px; color: var(--muted); }
  /* Metrics as a list: one wide chart per row, its numbers beside it. */
  .tiles.metrics.list { grid-template-columns: 1fr; }
  .tiles.metrics.list .tile { display: grid; grid-template-columns: 12rem minmax(0, 1fr); gap: 0 1.75rem; align-items: center; padding: 1rem 1.25rem; }
  .tiles.metrics.list .tile-head { flex-direction: column; gap: .6rem; }
  .tiles.metrics.list .range-stats { text-align: left; }
  .tiles.metrics.list .chart { margin-top: 0; } .tiles.metrics.list .plot { height: 6.5rem; }
  @media (max-width: 760px) { .tiles.metrics.list .tile { grid-template-columns: 1fr; } .tiles.metrics.list .chart { margin-top: .8rem; } }
  .plot .area { fill: url(#chart-fill); fill-opacity: 1; }
  .chart-defs .s0 { stop-color: var(--series-1); stop-opacity: .26; } .chart-defs .s1 { stop-color: var(--series-1); stop-opacity: 0; }
  .plot.static { cursor: inherit; }
  /* Log viewer: a dark panel with a toolbar; lines get numbers, dim timestamps, and a red or amber edge for errors and warnings. */
  .logview { position: relative; margin: 0 0 .6rem; background: #0b0c0f; border: 1px solid #1c1f25; border-radius: var(--r); box-shadow: var(--drop); overflow: hidden; color-scheme: dark; }
  .logbar { display: flex; flex-wrap: wrap; align-items: center; gap: .4rem; padding: .45rem .5rem .45rem .9rem; background: #111318; border-bottom: 1px solid #1c1f25; }
  .logmeta { margin-right: auto; display: flex; align-items: center; gap: .5rem; min-width: 0; font: 11px/1.4 var(--mono); color: #8a8f98; white-space: nowrap; }
  .logmeta strong { color: #e6e8eb; font-weight: 500; font-family: Inter, ui-sans-serif, system-ui, sans-serif; font-size: 12.5px; }
  .logmeta .live { display: inline-flex; align-items: center; gap: .35rem; color: #4ade80; text-transform: uppercase; letter-spacing: .05em; font-size: 10px; }
  .logmeta .live::before { content: ""; width: 6px; height: 6px; border-radius: 50%; background: currentColor; animation: pulse 1.6s ease-in-out infinite; }
  .logview .logbar input[type=search]:not([type=checkbox]) { width: 13rem; height: 1.9rem; padding: 0 .6rem; font: 12px var(--mono); background: #0b0c0f; color: #e6e8eb; border-color: #262a31; box-shadow: none; }
  .logview .logbar input[type=search]:not([type=checkbox]):focus { border-color: var(--accent); box-shadow: 0 0 0 3px rgb(123 112 255 / .25); }
  .logbar button { height: 1.9rem; padding: 0 .6rem; font-size: 12px; font-weight: 500; background: transparent; color: #b4b8bf; border-color: #262a31; box-shadow: none; }
  .logbar button:not(.link):not(:disabled):hover { background: #1a1d23; border-color: #353a43; color: #fff; }
  .logbar button[aria-pressed=true] { background: #1f232a; color: #fff; border-color: #3a3f48; }
  .logview pre.log { margin: 0; padding: .55rem 0; max-height: 34rem; background: transparent; border: 0; border-radius: 0; color: #d6d9df; font: 12px/1.65 var(--mono); }
  pre.log.nowrap { white-space: pre; }
  pre.log .ln { display: block; padding: 0 1rem; min-height: 1.65em; }
  pre.log.numbered { counter-reset: ln; } pre.log.numbered .ln { position: relative; counter-increment: ln; padding-left: 3.75rem; }
  pre.log.numbered .ln::before { content: counter(ln); position: absolute; left: 0; width: 2.75rem; text-align: right; color: #464b54; user-select: none; }
  pre.log .ln:hover { background: #13161b; }
  pre.log .ts { color: #6b7280; margin-right: .8rem; } pre.log .src { color: #9d96ff; margin-right: .8rem; }
  pre.log .ln.stderr .src { color: #f0a0a0; }
  pre.log .ln[data-level=error] { background: rgb(248 113 113 / .07); color: #fca5a5; box-shadow: inset 2px 0 #f87171; }
  pre.log .ln[data-level=warn] { background: rgb(251 191 36 / .06); color: #fcd34d; box-shadow: inset 2px 0 #fbbf24; }
  pre.log .ln[data-level=step] { color: #fff; font-weight: 600; }
  pre.log mark { background: rgb(250 204 21 / .3); color: #fff; border-radius: 2px; }
  .lognone { padding: 1.5rem 1rem; text-align: center; font: 12px var(--mono); color: #8a8f98; }
  .logjump { position: absolute; right: 1rem; bottom: 1rem; height: 1.9rem; padding: 0 .75rem; font-size: 12px; background: var(--accent); color: #fff; border: 0; border-radius: 999px;
    box-shadow: 0 4px 14px rgb(0 0 0 / .35); }
  .logview:not(.enhanced) + p.muted, .logview + p.muted { margin-top: .4rem; font-size: 12.5px; }
  .logsearch input[type=search] { flex: 1 1 20rem; }
  .method { display: inline-block; min-width: 3.2rem; font: 600 10.5px/1.75 var(--mono); letter-spacing: .03em; color: var(--mid); }
  /* The deploy modal: a source picker over one pane per source (CSS only). */
  dialog.modal.deploy-modal { width: min(44rem, calc(100vw - 2rem)); }
  dialog.modal .modal-head { padding: 1.2rem 1.4rem .2rem; } dialog.modal .modal-head h2 { margin: 0 0 .3rem; font-size: 1.05rem; }
  dialog.modal .modal-head .hint { margin: 0; font-size: 13px; color: var(--muted); }
  .deploy-src { padding: .9rem 1.4rem 1.3rem; }
  .choices.src { grid-template-columns: repeat(4, minmax(0, 1fr)); gap: .6rem; }
  .choices.src .choice { flex-direction: row; align-items: center; gap: .6rem; padding: .8rem .95rem; }
  .choices.src .choice strong { font-size: 13.5px; } .choices.src .choice .d { font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .choices.src .choice .ico { margin: 0; }
  .deploy-src .pane { display: none; margin-top: 1rem; padding-top: 1rem; border-top: 1px solid var(--line); }
  .deploy-src:has(input[value=github]:checked) [data-pane=github], .deploy-src:has(input[value=git]:checked) [data-pane=git],
  .deploy-src:has(input[value=image]:checked) [data-pane=image], .deploy-src:has(input[value=cli]:checked) [data-pane=cli] { display: block; }
  .deploy-src .pane .form { padding: 0; }
  .deploy-src .pane > .hint { margin: 0 0 .9rem; font-size: 13px; color: var(--muted); }
  .deploy-src .pane > .modal-actions { margin-top: .4rem; }
  .repo-line { font-size: 13.5px; }
  @media (max-width: 640px) { .choices.src { grid-template-columns: repeat(2, minmax(0, 1fr)); } }
  /* Volume usage: a thin meter (accent, amber from 75%, red from 90%) and the amount. */
  .usage { display: flex; align-items: center; gap: .65rem; min-width: 0; }
  .meter { flex: 1 1 7rem; max-width: 12rem; height: 6px; border-radius: 999px; background: color-mix(in srgb, var(--accent) 14%, var(--tab)); overflow: hidden; }
  .meter > span { display: block; height: 100%; min-width: 2px; border-radius: inherit; background: var(--accent); }
  .usage.warn .meter { background: color-mix(in srgb, var(--busy) 16%, var(--tab)); } .usage.warn .meter > span { background: var(--busy); }
  .usage.full .meter { background: color-mix(in srgb, var(--bad) 16%, var(--tab)); } .usage.full .meter > span { background: var(--bad); }
  .usage .amount { font-size: 12.5px; white-space: nowrap; font-variant-numeric: tabular-nums; }
  td.usage-cell { width: 40%; }
  dd.vol-list > div { display: flex; flex-wrap: wrap; align-items: center; gap: .3rem .5rem; } dd.vol-list > div + div { margin-top: .35rem; }
  dd.vol-list .usage { flex: 1 1 14rem; margin-left: .5rem; }
  .vols-note { margin-top: .5rem !important; }
  /* A deployment's configuration: label column, values, variable names in columns. */
  .card.cfg { overflow: visible; }
  .cfg-row { display: grid; grid-template-columns: 11rem minmax(0, 1fr); gap: 1rem; padding: .8rem 1rem; align-items: baseline; }
  .cfg-row + .cfg-row { border-top: 1px solid var(--line); }
  .cfg-k { color: var(--muted); font-size: 13px; display: inline-flex; align-items: center; gap: .45rem; }
  .cfg-k .count { font: 500 10.5px/1.6 var(--mono); padding: 0 .4rem; border-radius: 4px; background: var(--subtle); box-shadow: inset 0 0 0 1px var(--line); color: var(--mid); }
  .cfg-v { min-width: 0; overflow-wrap: anywhere; }
  ul.varnames { list-style: none; margin: 0; padding: 0; columns: 3 12rem; column-gap: 1.5rem; font: 12.5px/1.9 var(--mono); }
  ul.varnames li { break-inside: avoid; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .cfg-foot { margin: 0; padding: .7rem 1rem; border-top: 1px solid var(--line); background: var(--subtle); font-size: 12.5px; color: var(--muted); border-radius: 0 0 var(--r) var(--r); }
  @media (max-width: 640px) { .cfg-row { grid-template-columns: 1fr; gap: .3rem; } }
  /* Variables with an Inherited switch: inherited rows join the same table (CSS only). */
  .switch { display: inline-flex; align-items: center; gap: .5rem; font-size: 13px; color: var(--mid); cursor: pointer; user-select: none; }
  .switch input { position: absolute; opacity: 0; width: 1px; height: 1px; }
  .switch .track { position: relative; width: 1.9rem; height: 1.1rem; border-radius: 999px; background: var(--line); transition: background .15s; flex: none; }
  .switch .track::after { content: ""; position: absolute; top: 2px; left: 2px; width: calc(1.1rem - 4px); height: calc(1.1rem - 4px); border-radius: 50%;
    background: var(--card); box-shadow: 0 1px 2px rgb(0 0 0 / .25); transition: transform .15s; }
  .switch input:checked + .track { background: var(--accent); } .switch input:checked + .track::after { transform: translateX(.8rem); }
  .switch input:focus-visible + .track { outline: 2px solid var(--accent); outline-offset: 2px; }
  .switch .count { font: 500 10.5px/1.6 var(--mono); padding: 0 .4rem; border-radius: 4px; background: var(--subtle); box-shadow: inset 0 0 0 1px var(--line); }
  table.vars tr.inherited { display: none; } table.vars tr.inherited code { color: var(--mid); }
  table.vars .src { width: 1%; white-space: nowrap; } table.vars .src, table.vars .end:empty { display: none; }
  .vars-block:has(.switch input:checked) table.vars tr.inherited { display: table-row; }
  .vars-block:has(.switch input:checked) table.vars .src { display: table-cell; }
  .vars-block:has(.switch input:checked) table.vars tr.own-empty { display: none; }
  /* Add-variables modal: rows of name and value; a pasted .env fills them in. */
  .kv-rows { display: flex; flex-direction: column; gap: .45rem; max-height: 22rem; overflow-y: auto; padding: 2px; margin: -2px; }
  .kv-head, .kv-row { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1.4fr) 2rem; gap: .45rem; align-items: center; }
  .kv-head { font-size: 12.5px; font-weight: 500; color: var(--mid); }
  .kv-row input:not([type=checkbox]), .kv-row textarea { width: 100%; font-family: var(--mono); font-size: 12.5px; }
  .kv-row textarea { min-height: 2.25rem; height: auto; max-height: 9rem; padding: .5rem .7rem; line-height: 1.35; resize: none; field-sizing: content; }
  .kv-row { align-items: start; } .kv-head { align-items: center; }
  .kv-remove { width: 2rem; padding: 0; border-color: transparent !important; background: transparent !important; box-shadow: none; color: var(--muted); font-size: 1.1rem; }
  .kv-remove:hover { color: var(--bad); }
  .kv-rows:has(.kv-row:only-of-type) .kv-remove { visibility: hidden; }
  .kv-more { display: flex; align-items: center; justify-content: space-between; gap: 1rem; flex-wrap: wrap; }
  .kv-more .hint { margin: 0; font-size: 12.5px; color: var(--muted); }
  .kv-row.flash-in input, .kv-row.flash-in textarea { animation: kvin .6s ease-out; }
  @keyframes kvin { from { background: var(--accent-bg); } }
  /* Scaling: rows of controls; stacked rows put their fields under the description. */
  .rows > .row.stack { flex-direction: column; align-items: stretch; gap: .8rem; } .rows > .row.stack > .what { flex: none; }
  .row .how.wide { flex-wrap: wrap; gap: .75rem 1rem; align-items: flex-end; }
  .row .how input.narrow, .row .how input.narrow:not([type=checkbox]) { width: 5.5rem; }
  fieldset.autoscale-fields { border: 0; padding: 0; margin: 0; display: flex; flex-wrap: wrap; gap: .75rem 1rem; align-items: flex-end; min-width: 0; }
  fieldset.autoscale-fields label { display: flex; flex-direction: column; gap: .3rem; font-size: 12.5px; font-weight: 500; color: var(--mid); }
  .unit { display: inline-flex; align-items: center; gap: .4rem; font-weight: 400; color: var(--muted); }
  .row .how.wide .switch { align-self: center; margin-right: .5rem; }
  .row.stack:has(input[name=autoscale]:not(:checked)) .autoscale-fields { opacity: .45; pointer-events: none; }
  code.mount-sub { display: none; }
  @media (max-width: 640px) {
    table.volumes .mount { display: none; } table.volumes code.mount-sub { display: block; margin-top: .15rem; font-size: 11.5px; color: var(--muted); }
    table.volumes td { white-space: normal; } td.usage-cell { width: auto; min-width: 7.5rem; }
    td.usage-cell .usage { flex-direction: column; align-items: stretch; gap: .35rem; } td.usage-cell .meter { flex: none; width: 100%; max-width: none; }
  }
</style>
</head>
<body{{if .Topics}} data-topics="{{.Topics}}"{{end}}{{if .Refresh}} data-live="1"{{end}}>
<svg class="chart-defs" width="0" height="0" style="position:absolute" aria-hidden="true" focusable="false"><defs><linearGradient id="chart-fill" x1="0" y1="0" x2="0" y2="1"><stop offset="0" class="s0"/><stop offset="1" class="s1"/></linearGradient></defs></svg>
<header><div>
<nav class="crumbs" aria-label="Breadcrumb"><a class="brand" href="/"><span class="logo"></span><span class="wide">tarmac</span></a>
{{with .Me}}<span class="sep">/</span><form method="post" action="/workspace/switch"><select name="slug" onchange="this.form.submit()" aria-label="Workspace">
    {{range .Workspaces}}<option value="{{.Slug}}"{{if eq .ID $.Me.Workspace.ID}} selected{{end}}>{{.Name}}</option>{{end}}
    <option value="+new">+ New workspace</option></select></form>{{end}}{{template "crumbs" .}}</nav>
{{with .Me}}<div class="me">
  <details class="menu"><summary class="avatar" aria-label="Account menu" title="{{.User.Email}}">{{with .User.Name}}{{slice . 0 1}}{{else}}{{slice $.Me.User.Email 0 1}}{{end}}</summary>
  <div class="menu-body"><p><strong>{{or .User.Name .User.Email}}</strong> <span class="pill {{.Role}}" title="Your role in {{.Workspace.Name}}">{{.Role}}</span>{{if .User.Name}}<br><span class="muted">{{.User.Email}}</span>{{end}}</p>
    <a href="/account">Account settings</a><a href="/workspace">Workspace settings</a>
    <form method="post" action="/logout"><button class="link">Sign out</button></form></div></details>
</div>{{end}}</div></header>
<main>{{with .FormErr}}<div class="flash bad" role="alert">{{.}}</div>{{end}}{{with .Flash}}<div class="flash" role="status">{{.}}</div>{{end}}
{{template "content" .}}</main>
<script>for (const el of document.querySelectorAll("pre.log:not([data-order=newest])")) el.scrollTop = el.scrollHeight;
const openTarget = () => {
  const t = location.hash && document.getElementById(location.hash.slice(1));
  if (t && t.tagName === "DETAILS") t.open = true;
  if (t && t.tagName === "DIALOG" && !t.open) t.showModal();
};
// Inline titles: Enter or leaving the field saves a change; Escape undoes it.
for (const t of document.querySelectorAll("form.title-edit input.title")) {
  t.addEventListener("keydown", (e) => { if (e.key === "Escape") { t.value = t.defaultValue; t.blur(); } });
  t.addEventListener("blur", () => { if (t.value.trim() && t.value !== t.defaultValue) t.form.requestSubmit(); else t.value = t.defaultValue; });
}
// Buttons that open a modal (data-modal="its id", data-key fills its key) and close it (data-close).
document.addEventListener("click", (e) => {
  const open = e.target.closest("[data-modal]"), close = e.target.closest("[data-close]");
  if (open) {
    const d = document.getElementById(open.dataset.modal);
    if (d && open.dataset.key) {
      d.querySelector("[name=key]").value = open.dataset.key;
      for (const el of d.querySelectorAll("[data-key-label]")) el.textContent = open.dataset.key;
    }
    open.closest("details.menu")?.removeAttribute("open");
    d?.showModal();
  }
  if (close) close.closest("dialog")?.close();
});
// Copy buttons (data-copy="text") and list filters (data-filter="#list": hides rows that don't match).
document.addEventListener("click", (e) => {
  const b = e.target.closest("[data-copy]");
  if (!b) return;
  navigator.clipboard?.writeText(b.dataset.copy).then(() => { const was = b.textContent; b.textContent = "Copied"; setTimeout(() => (b.textContent = was), 1200); });
});
for (const input of document.querySelectorAll("[data-filter]")) input.addEventListener("input", () => {
  const q = input.value.trim().toLowerCase();
  for (const row of document.querySelector(input.dataset.filter).children) row.hidden = q !== "" && !row.textContent.toLowerCase().includes(q);
});
// The terminal: xterm.js (loaded when first opened) on the service's /terminal WebSocket.
const termBox = document.querySelector("[data-terminal]");
if (termBox) {
  const openBtn = document.querySelector("[data-term-open]"), fullBtn = document.querySelector("[data-term-full]");
  const load = (tag, attrs) => new Promise((ok, fail) => { const el = Object.assign(document.createElement(tag), attrs); el.onload = ok; el.onerror = fail; document.head.append(el); });
  let term, fit, ws;
  const connect = () => {
    ws = new WebSocket((location.protocol === "https:" ? "wss://" : "ws://") + location.host + termBox.dataset.terminal);
    ws.binaryType = "arraybuffer";
    const size = () => ws.readyState === 1 && ws.send(JSON.stringify({ cols: term.cols, rows: term.rows }));
    ws.onopen = () => { fit.fit(); size(); term.focus(); openBtn.textContent = "Reconnect"; };
    ws.onmessage = (e) => term.write(new Uint8Array(e.data));
    ws.onclose = (e) => term.write("\r\n\x1b[90m[" + (e.reason || "disconnected") + "]\x1b[0m\r\n");
    term.onResize(size);
  };
  openBtn.addEventListener("click", async () => {
    if (!term) {
      openBtn.disabled = true;
      await load("link", { rel: "stylesheet", href: "https://cdn.jsdelivr.net/npm/@xterm/xterm@5.5.0/css/xterm.css" });
      await load("script", { src: "https://cdn.jsdelivr.net/npm/@xterm/xterm@5.5.0/lib/xterm.js" });
      await load("script", { src: "https://cdn.jsdelivr.net/npm/@xterm/addon-fit@0.10.0/lib/addon-fit.js" });
      openBtn.disabled = false;
      termBox.hidden = false; fullBtn.hidden = false;
      term = new Terminal({ cursorBlink: true, fontSize: 13, fontFamily: "ui-monospace, SFMono-Regular, Menlo, monospace", theme: { background: "#0b0b0f" } });
      fit = new FitAddon.FitAddon();
      term.loadAddon(fit);
      term.open(termBox);
      term.onData((d) => ws && ws.readyState === 1 && ws.send(new TextEncoder().encode(d)));
      addEventListener("resize", () => fit.fit());
    } else if (ws) ws.close();
    connect();
  });
  fullBtn.addEventListener("click", () => {
    const full = termBox.classList.toggle("full");
    document.body.classList.toggle("term-full", full);
    fullBtn.textContent = full ? "Exit full screen" : "Full screen";
    fit.fit(); term.focus();
  });
}
// Menus float above the page (cards would clip them), and close on scroll.
for (const m of document.querySelectorAll("details.menu")) m.addEventListener("toggle", () => {
  if (!m.open) return;
  const body = m.querySelector(".menu-body"), r = m.querySelector("summary").getBoundingClientRect();
  Object.assign(body.style, { position: "fixed", left: "auto", right: (innerWidth - r.right) + "px", top: (r.bottom + 6) + "px" });
  const h = body.getBoundingClientRect().height;
  if (r.bottom + 6 + h > innerHeight) body.style.top = Math.max(6, r.top - 6 - h) + "px";
});
document.addEventListener("scroll", () => { for (const m of document.querySelectorAll("details.menu[open]")) m.open = false; }, { capture: true, passive: true });
// Tabs: one section at a time. A #fragment names a tab (data-tab, so the browser does not jump to it) or something inside one; the last tab is remembered per page.
const bar = document.querySelector(".tabbar"), tabs = [...document.querySelectorAll("section.tab")];
if (bar && tabs.length) {
  const key = "tab:" + location.pathname;
  const show = (id) => {
    const target = id && document.getElementById(id); // something inside a tab, e.g. #variables
    let tab = target ? target.closest("section.tab") : tabs.find((t) => t.dataset.tab === id);
    if (!tab) { let saved = null; try { saved = sessionStorage.getItem(key); } catch {} tab = tabs.find((t) => t.dataset.tab === saved) || tabs[0]; }
    for (const t of tabs) t.hidden = t !== tab;
    for (const a of bar.querySelectorAll("a")) a.classList.toggle("on", a.getAttribute("href") === "#" + tab.dataset.tab);
    for (const el of tab.querySelectorAll("pre.log:not([data-order=newest])")) el.scrollTop = el.scrollHeight;
    try { sessionStorage.setItem(key, tab.dataset.tab); } catch {}
    if (target && tab && target.tagName !== "DIALOG") target.scrollIntoView();
  };
  bar.addEventListener("click", (e) => {
    const a = e.target.closest("a");
    if (!a) return;
    e.preventDefault();
    history.replaceState(null, "", a.getAttribute("href"));
    show(a.getAttribute("href").slice(1));
  });
  addEventListener("hashchange", () => show(location.hash.slice(1)));
  show(location.hash.slice(1));
}
for (const d of document.querySelectorAll("dialog[data-autoshow]")) { // e.g. a key's value
  d.showModal();
  d.addEventListener("close", () => { const u = new URL(location.href); u.searchParams.delete("key"); history.replaceState(null, "", u); });
}
for (const d of document.querySelectorAll("dialog.modal")) {
  d.addEventListener("close", () => { if (location.hash === "#" + d.id) history.replaceState(null, "", location.pathname + location.search); });
  d.addEventListener("click", (e) => { if (e.target === d) d.close(); }); // the backdrop
}
openTarget(); addEventListener("hashchange", openTarget);
document.addEventListener("click", (e) => { for (const m of document.querySelectorAll("details.menu[open]")) if (!m.contains(e.target)) m.open = false; });</script>
<script src="/assets/dashboard.js" defer></script>
<script src="/assets/live.js" defer></script>
</body>
</html>{{end}}
{{define "crumbs"}}{{end}}
{{define "meter"}}{{if lt .UsedBytes 0}}<span class="muted">{{if .SizeMB}}not measured yet · {{.Size}}{{else}}not measured yet{{end}}</span>{{else}}<div class="usage{{if ge .UsedPct 90.0}} full{{else if ge .UsedPct 75.0}} warn{{end}}">
  {{if .SizeMB}}<div class="meter" role="meter" aria-valuemin="0" aria-valuemax="100" aria-valuenow="{{printf "%.0f" .UsedPct}}" aria-label="{{.Name}} usage"><span style="width:{{printf "%.1f" .UsedPct}}%"></span></div>{{end}}
  <span class="amount">{{dbytes .UsedBytes}}{{if .SizeMB}} <span class="muted">of {{.Size}}</span>{{end}}</span></div>{{end}}{{end}}
{{define "modal-actions"}}<div class="modal-actions"><button type="button" data-close>Cancel</button><button class="primary">{{.}}</button></div>{{end}}
{{define "vars"}}<div class="vars-block">
<div class="section-head">{{if eq .Level "h2"}}<h2 id="variables">{{.Title}}</h2>{{else}}<h3>{{.Title}}</h3>{{end}}
  <div class="head-actions">{{with .Inherited}}<label class="switch" title="Also list what it gets from shared, environment and linked services, and from tarmac">
    <input type="checkbox" role="switch" data-remember="vars-inherited"><span class="track" aria-hidden="true"></span>Inherited <span class="count">{{len .}}</span></label>{{end}}
  {{if .Edit}}<button type="button" data-modal="{{.ID}}">Add variable</button>{{end}}</div></div>
<div class="card">{{if or .Vars .Inherited}}<table class="kv vars">
{{range .Vars}}<tr><td><code>{{.Key}}</code></td><td class="muted">••••••</td>{{if $.Inherited}}<td class="src"><span class="type">{{$.What}}</span></td>{{end}}
  {{if $.Edit}}<td class="end"><details class="menu row-menu"><summary class="kebab" aria-label="Actions for {{.Key}}">⋯</summary><div class="menu-body">
    <button type="button" class="link" data-modal="{{$.ID}}-update" data-key="{{.Key}}">Update value</button>
    <form method="post" action="{{$.Action}}" onsubmit="return confirm('Remove ' + {{.Key}} + '? Live services that use it redeploy.')">
    <input type="hidden" name="unset" value="{{.Key}}"><input type="hidden" name="back" value="{{$.Back}}"><button class="link bad">Remove</button></form></div></details></td>{{end}}</tr>{{end}}
{{if not .Vars}}<tr class="own-empty"><td colspan="4" class="muted">No {{.What}} variables yet.{{if .Inherited}} Turn on Inherited to see the {{len .Inherited}} it gets from elsewhere.{{end}}</td></tr>{{end}}
{{range .Inherited}}<tr class="inherited"><td><code>{{.Key}}</code></td><td class="muted">{{if .Problem}}<span class="err">{{.Problem}}</span>{{else}}••••••{{end}}</td>
  <td class="src"><span class="type">{{varSource .Source $.EnvName}}</span></td>{{if $.Edit}}<td class="end"></td>{{end}}</tr>{{end}}
</table>{{else}}<p class="pad muted">No {{.What}} variables yet.</p>{{end}}</div></div>
{{if .Edit}}<dialog class="modal wide" id="{{.ID}}" aria-labelledby="{{.ID}}-title"><form class="form" method="post" action="{{.Action}}"><input type="hidden" name="back" value="{{.Back}}">
  <h2 id="{{.ID}}-title">Add {{.What}} variables</h2>
  <div class="full kv-rows" data-kv-rows>
    <div class="kv-head" aria-hidden="true"><span>Name</span><span>Value</span><span></span></div>
    <div class="kv-row"><input name="key" placeholder="e.g. API_KEY" aria-label="Name" autocomplete="off" spellcheck="false"><textarea name="value" rows="1" placeholder="value" aria-label="Value" autocomplete="off" spellcheck="false"></textarea><button type="button" class="kv-remove" aria-label="Remove this variable" title="Remove" data-kv-remove>×</button></div>
  </div>
  <div class="full kv-more"><button type="button" class="link" data-kv-add>+ Add another</button><span class="hint">Paste a <code>.env</code> file into any field to fill them all in.</span></div>
  <p class="hint">Values are write-only: once saved they can be replaced, not read back. Live services that use them redeploy.</p>
  {{template "modal-actions" "Save"}}</form></dialog>
<dialog class="modal wide" id="{{.ID}}-update" aria-labelledby="{{.ID}}-update-title"><form class="form" method="post" action="{{.Action}}"><input type="hidden" name="back" value="{{.Back}}"><input type="hidden" name="key">
  <h2 id="{{.ID}}-update-title">Update <code data-key-label></code></h2>
  <label>New value<input name="value" required spellcheck="false" autocomplete="off"></label>
  <p class="hint">The current value can't be shown. Live services that use it redeploy.</p>
  {{template "modal-actions" "Update"}}</form></dialog>{{end}}{{end}}`

const projectHTML = `{{define "crumbs"}}<span class="sep">/</span><span>{{.Project.Name}}</span>{{end}}
{{define "content"}}{{$p := .Project.Name}}
<h1>{{$p}}</h1>
<div class="tiles stats">
  <div class="tile"><div class="label">Requests · 24h</div><div class="value">{{.Requests}}</div>{{.Trend}}</div>
  <div class="tile"><div class="label">Error rate · 24h</div><div class="value{{if .Errors}} bad{{end}}">{{.ErrorRate}}</div><div class="sub">{{.Errors}} server errors (5xx)</div></div>
  <div class="tile"><div class="label">Deploys · 24h</div><div class="value">{{.Deploys}}</div><div class="sub{{if .FailedDeploys}} bad{{end}}">{{if .FailedDeploys}}{{.FailedDeploys}} failed{{else}}none failed{{end}}</div></div>
  <div class="tile"><div class="label">Needs attention</div><div class="value{{if .Attention}} bad{{end}}">{{.Attention}}</div>
    <div class="sub">{{if .Attention}}{{.Failing}} failing · {{.Awaiting}} awaiting approval{{else}}All clear{{end}}</div></div>
</div>
<nav class="tabbar" aria-label="Sections"><a href="#environments">Environments</a><a href="#shared">Shared variables</a>{{if .CanEdit}}<a href="#config">Settings</a>{{end}}</nav>
<section class="tab" data-tab="environments">
{{if .Approvals}}<h2>Awaiting approval</h2><div class="card"><table>
<tr><th>Deployment</th><th>Environment</th><th>Service</th><th>Trigger</th><th>Requested</th></tr>
{{range .Approvals}}<tr><td><a href="/p/{{$p}}/{{.Environment}}/{{.Service}}/{{.ID}}"><code>{{.ID}}</code></a></td><td>{{.Environment}}</td><td>{{.Service}}</td><td class="muted">{{.Trigger}}</td><td class="muted">{{ago .CreatedAt}}</td></tr>{{end}}
</table></div>{{end}}
<div class="section-head"><h2>Environments</h2>{{if .CanEdit}}<button type="button" class="primary" data-modal="new-environment">New environment</button>{{end}}</div>
{{if .Envs}}<div class="card"><table>
<tr><th>Environment</th><th class="num">Services</th><th class="num">Running</th><th>Created</th>{{if .CanEdit}}<th></th>{{end}}</tr>
{{range .Envs}}<tr><td><a href="/p/{{$p}}/{{.Env.Name}}"><strong>{{.Env.Name}}</strong></a>{{if .Env.IsDefault}} <span class="badge">default</span>{{end}}{{if .Env.Protected}} <span class="badge awaiting_approval">protected</span>{{end}}{{with .Env.ExpiresAt}} <span class="badge" title="Deleted {{utc .}}">preview</span>{{end}}</td>
  <td class="num">{{.Services}}</td><td class="num">{{.Live}}</td><td class="muted">{{ago .Env.CreatedAt}}</td>
  {{if $.CanEdit}}<td class="end"><details class="menu row-menu"><summary class="kebab" aria-label="Actions for {{.Env.Name}}">⋯</summary><div class="menu-body">
    <a href="/p/{{$p}}/{{.Env.Name}}#config">Settings</a>
    {{if and (not .Env.IsDefault) (not .Env.ExpiresAt)}}<form method="post" action="/p/{{$p}}/{{.Env.Name}}/settings"><input type="hidden" name="default" value="1"><input type="hidden" name="back" value="/p/{{$p}}"><button class="link">Make default</button></form>{{end}}
    {{if and $.CanAdmin (not .Env.Protected)}}<form method="post" action="/p/{{$p}}/{{.Env.Name}}/delete" onsubmit="return confirm('Delete ' + {{.Env.Name}} + '? Every service in it stops, and its databases and volumes are deleted.')"><button class="link bad">Delete</button></form>{{end}}
  </div></details></td>{{end}}</tr>{{end}}
</table></div>
{{else}}<div class="card empty"><p class="muted">No environments yet.{{if .CanEdit}} Create one with New environment; the first becomes the default.{{end}}</p></div>{{end}}
<p class="muted">Each environment has its own services, variables and private network; the default one's apps get the short URLs.</p>
{{if .CanEdit}}<dialog class="modal" id="new-environment" aria-labelledby="new-environment-title">
<form class="form" method="post" action="/p/{{$p}}/environments"><input type="hidden" name="back" value="/p/{{$p}}">
  <h2 id="new-environment-title">New environment</h2>
  <label class="full">Name<input name="name" required autocomplete="off" placeholder="staging" pattern="[a-z0-9]([a-z0-9\-]{0,38}[a-z0-9])?" title="lowercase letters, digits and dashes"></label>
  <label class="grow">Start from<select name="from"><option value="">nothing (empty)</option>{{range .Project.Environments}}<option value="{{.Name}}">a copy of {{.Name}}</option>{{end}}</select></label>
  <label class="grow">Delete it after<select name="ttl"><option value="">never</option><option value="24h">1 day</option><option value="48h">2 days</option><option value="7d">7 days</option></select></label>
  <label class="check full"><input type="checkbox" name="default" value="1"> make it the default</label>
  <p class="hint">A copy gets the services, variables and links, with empty databases. One with a lifetime is deleted with everything in it.</p>
  {{template "modal-actions" "Create environment"}}
</form></dialog>{{end}}
</section>
<section class="tab" data-tab="shared">
{{template "vars" (dict "Vars" .Shared "Edit" .CanEdit "Action" (printf "/p/%s/variables" $p) "Back" (printf "/p/%s#shared" $p) "What" "shared"
  "ID" "shared-vars" "Level" "h2" "Title" "Shared variables")}}
<p class="muted">Every service in every environment of {{$p}} gets these; an environment's or a service's own variables win.</p>
</section>
{{if .CanEdit}}<section class="tab" data-tab="config">
<h2>Settings</h2>
<div class="card rows">
<form class="row" method="post" action="/p/{{$p}}/settings">
  <div class="what"><strong>Name</strong><span>Its apps' URLs follow it; <code>TARMAC_PROJECT</code> changes on each service's next deploy.</span></div>
  <div class="how"><input name="name" value="{{$p}}" required aria-label="Project name" pattern="[a-z0-9]([a-z0-9\-]{0,38}[a-z0-9])?" title="lowercase letters, digits and dashes"><button>Rename</button></div></form>
{{if gt (len .Envs) 1}}<form class="row" method="post" onsubmit="this.action = '/p/' + {{$p}} + '/' + this.elements.env.value + '/settings'">
  <input type="hidden" name="default" value="1"><input type="hidden" name="back" value="/p/{{$p}}#config">
  <div class="what"><strong>Default environment</strong><span>Its apps get the short URLs, and the CLI uses it when <code>-e</code> is left out.</span></div>
  <div class="how"><select name="env" aria-label="Default environment">{{range .Project.Environments}}{{if not .ExpiresAt}}<option{{if .IsDefault}} selected{{end}}>{{.Name}}</option>{{end}}{{end}}</select><button>Save</button></div></form>{{end}}
</div>
{{if .CanAdmin}}<h2>Danger zone</h2>
<div class="card rows danger">{{if .AnyProtected}}<p class="row muted">Turn off protection on every environment to delete {{$p}}.</p>{{else}}
<form class="row" method="post" action="/p/{{$p}}/delete" onsubmit="const v = prompt('Type ' + {{$p}} + ' to delete the project and every environment in it.'); if (v === null) return false; this.elements.confirm.value = v; return true">
  <input type="hidden" name="back" value="/p/{{$p}}#config"><input type="hidden" name="confirm">
  <div class="what"><strong>Delete {{$p}}</strong><span>Every environment, and everything in them.</span></div>
  <div class="how"><button class="danger">Delete project</button></div></form>{{end}}
</div>{{end}}
</section>{{end}}
{{end}}`

const envHTML = `{{define "crumbs"}}<span class="sep">/</span><a href="/p/{{.Project.Name}}">{{.Project.Name}}</a><span class="sep">/</span><select aria-label="Environment" onchange="const to = this.value; this.selectedIndex = [...this.options].findIndex((o) => o.defaultSelected); location.href = to">
  {{range .Project.Environments}}<option value="/p/{{$.Project.Name}}/{{.Name}}"{{if eq .Name $.Env.Name}} selected{{end}}>{{.Name}}</option>{{end}}
  {{if .CanEdit}}<option value="/p/{{.Project.Name}}#new-environment">+ New environment</option>{{end}}</select>{{end}}
{{define "content"}}{{$base := printf "/p/%s/%s" .Project.Name .Env.Name}}
<h1>{{.Env.Name}}{{if .Env.IsDefault}} <span class="badge">default</span>{{end}}{{if .Env.Protected}} <span class="badge awaiting_approval">protected</span>{{end}}{{if .Env.ExpiresAt}} <span class="badge">preview</span>{{end}}</h1>
{{if .Env.Protected}}<p class="flash">🔒 Protected: deployments here wait for an admin's approval, and nothing can be deleted.</p>{{end}}
{{with .Env.ExpiresAt}}<p class="flash">⏳ Preview environment: deleted with everything in it {{utc .}}. Change that under Settings.</p>{{end}}
<nav class="tabbar" aria-label="Sections"><a href="#services">Services</a><a href="#volumes">Volumes</a><a href="#vars">Variables</a>{{if .CanEdit}}<a href="#config">Settings</a>{{end}}</nav>
<section class="tab" data-tab="services">
{{if .Approvals}}<h2>Awaiting approval</h2><div class="card"><table>
<tr><th>Deployment</th><th>Service</th><th>Trigger</th><th>Requested</th></tr>
{{range .Approvals}}<tr><td><a href="/p/{{$.Project.Name}}/{{.Environment}}/{{.Service}}/{{.ID}}"><code>{{.ID}}</code></a></td><td>{{.Service}}</td><td class="muted">{{.Trigger}}</td><td class="muted">{{ago .CreatedAt}}</td></tr>{{end}}
</table></div>{{end}}
<div class="section-head"><h2>Services</h2>{{if .CanEdit}}<a class="button primary" href="{{$base}}/services/new">New service</a>{{end}}</div>
{{if .Services}}
<div class="card"><table>
<tr><th>Service</th><th>Type</th><th>Status</th><th>URL / private address</th><th class="num">Last deploy</th></tr>
{{range .Services}}<tr>
  <td><a class="svc-name" href="/p/{{$.Project.Name}}/{{$.Env.Name}}/{{.Name}}">{{icon .}}<strong>{{.Name}}</strong></a></td>
  <td><span class="type">{{.Type}}{{if .Engine}} · {{.Engine}} {{.Version}}{{end}}</span></td>
  <td><span class="badge {{.Status}}" data-service="{{.ID}}">{{.Status}}</span></td>
  <td>{{if and .URL .Live}}<a href="{{.URL}}" target="_blank">{{.URL}} ↗</a>{{else if .Schedule}}<code class="muted">{{.Schedule}}</code> <span class="muted">UTC</span>{{else}}<code class="muted">{{.PrivateHost}}</code>{{end}}</td>
  <td class="muted num">{{with .Latest}}{{ago .CreatedAt}}{{else}}–{{end}}</td>
</tr>{{end}}
</table></div>
{{else}}<div class="card empty"><p class="muted">No services in {{.Env.Name}} yet.{{if .CanEdit}} Add an app or a database with New service.{{end}}</p></div>{{end}}
</section>
<section class="tab" data-tab="volumes">
<h2 id="env-volumes">Volumes</h2>
{{if .Volumes}}<div class="card"><table class="volumes"><tr><th>Volume</th><th>Service</th><th class="mount">Mounted at</th><th>Usage</th></tr>
{{range .Volumes}}<tr><td><strong>{{.Name}}</strong>{{if not .SizeMB}} <span class="type">managed</span>{{end}}<code class="mount-sub">{{.Path}}</code></td>
  <td><a class="svc-name" href="/p/{{$.Project.Name}}/{{$.Env.Name}}/{{.Service}}{{if .SizeMB}}#volumes{{end}}">{{.Service}}</a></td>
  <td class="mount"><code>{{.Path}}</code></td><td class="usage-cell">{{template "meter" .}}</td></tr>{{end}}</table></div>
<p class="muted">Apps, workers and jobs get volumes from their Settings, or when they're created; databases, caches and queues keep their data on volumes their engine manages. Usage is measured every few minutes, and on every pass once a volume is 75% full.</p>
{{else}}<div class="card empty"><p class="muted">No volumes in {{.Env.Name}}. Add one to a service for files that should outlive a deploy, like uploads or SQLite databases.</p></div>{{end}}
</section>
<section class="tab" data-tab="vars">
{{template "vars" (dict "Vars" .EnvVars "Edit" .CanEdit "Action" (print $base "/variables") "Back" $base "What" (print .Env.Name)
  "ID" "env-vars" "Level" "h2" "Title" "Variables")}}
<p class="muted">Every service in {{.Env.Name}} gets these, after the project's <a href="/p/{{.Project.Name}}#shared">shared variables</a>; a service's own win.</p>
</section>
{{if .CanEdit}}<section class="tab" data-tab="config">
<h2 id="settings">Settings</h2>
<div class="card rows">
<form class="row" method="post" action="{{$base}}/settings">
  <div class="what"><strong>Name</strong><span>Its apps' URLs follow it.</span></div>
  <div class="how"><input name="name" value="{{.Env.Name}}" required aria-label="Environment name" pattern="[a-z0-9]([a-z0-9\-]{0,38}[a-z0-9])?" title="lowercase letters, digits and dashes"><button>Rename</button></div></form>
{{if not .Env.IsDefault}}<form class="row" method="post" action="{{$base}}/settings">
  <div class="what"><strong>Lifetime</strong><span>{{with .Env.ExpiresAt}}Deleted {{utc .}}.{{else}}Permanent.{{end}}</span></div>
  <div class="how"><select name="ttl" aria-label="Lifetime"><option value="">permanent</option><option value="24h">delete in 1 day</option><option value="48h">delete in 2 days</option><option value="7d">delete in 7 days</option></select><button>Set</button></div></form>{{end}}
{{if .CanAdmin}}<form class="row" method="post" action="{{$base}}/settings"><input type="hidden" name="protected" value="{{if .Env.Protected}}0{{else}}1{{end}}">
  <div class="what"><strong>Protection</strong><span>{{if .Env.Protected}}On: deploys wait for an admin's approval, and deletes are refused.{{else}}Off. Turn it on to make deploys wait for an admin's approval.{{end}}</span></div>
  <div class="how"><button>{{if .Env.Protected}}Turn off{{else}}Turn on{{end}}</button></div></form>{{end}}
</div>
{{if .CanAdmin}}<h2 id="danger">Danger zone</h2>
<div class="card rows danger">{{if .Env.Protected}}<p class="row muted">Turn off protection to delete {{.Env.Name}}.</p>
{{else if le (len .Project.Environments) 1}}<div class="row">
  <div class="what"><strong>Delete {{.Env.Name}}</strong><span>With its services, databases and volumes. It's {{.Project.Name}}'s only environment.</span></div>
  <div class="how"><button type="button" class="danger" data-modal="delete-env">Delete environment</button></div></div>
<dialog class="modal" id="delete-env" aria-labelledby="delete-env-title"><form class="form" method="post" action="{{$base}}/delete">
  <h2 id="delete-env-title">Delete {{.Env.Name}}?</h2>
  <p class="hint">Every service in it stops, and its databases and volumes are deleted. {{.Project.Name}} is left with no environments until you create one.</p>
  <label class="check full"><input type="checkbox" name="project" value="1"> Also delete the project {{.Project.Name}}</label>
  <div class="modal-actions"><button type="button" data-close>Cancel</button><button class="danger">Delete</button></div>
</form></dialog>
{{else}}<form class="row" method="post" action="{{$base}}/delete" onsubmit="return confirm('Delete ' + {{.Env.Name}} + '? Every service in it stops, and its databases and volumes are deleted.')">
  <div class="what"><strong>Delete {{.Env.Name}}</strong><span>With its services, databases and volumes.{{if .Env.IsDefault}} The oldest other environment becomes the default.{{end}}</span></div>
  <div class="how"><button class="danger">Delete environment</button></div></form>{{end}}
</div>{{end}}</section>{{end}}
{{end}}`

const serviceHTML = `{{define "crumbs"}}<span class="sep">/</span><a href="/p/{{.Svc.Project}}">{{.Svc.Project}}</a><span class="sep">/</span>{{if .Environments}}<select aria-label="Environment" onchange="const to = this.value; this.selectedIndex = [...this.options].findIndex((o) => o.defaultSelected); location.href = to">
  {{range .Environments}}<option value="/p/{{$.Svc.Project}}/{{.Name}}{{if and $.AlsoIn (index $.AlsoIn .Name)}}/{{$.Svc.Name}}{{end}}"{{if eq .Name $.Svc.Environment}} selected{{end}}>{{.Name}}</option>{{end}}
  {{if .CanEdit}}<option value="/p/{{.Svc.Project}}#new-environment">+ New environment</option>{{end}}</select>
  {{else}}<a href="/p/{{.Svc.Project}}/{{.Svc.Environment}}">{{.Svc.Environment}}</a>{{end}}<span class="sep">/</span><span>{{.Svc.Name}}</span>{{end}}
{{define "content"}}{{$svc := printf "/p/%s/%s/%s" .Svc.Project .Svc.Environment .Svc.Name}}
<h1>{{icon .Svc}}{{.Svc.Name}} <span class="type">{{.Svc.Type}}{{if .Svc.Engine}} · {{.Svc.Engine}} {{.Svc.Version}}{{end}}</span> <span class="badge {{.Svc.Status}}" data-service="{{.Svc.ID}}"{{if .Svc.Engine}} data-reload="1"{{end}}>{{.Svc.Status}}</span></h1>
{{if .Svc.Error}}<p class="{{if eq .Svc.Status "provisioning"}}muted{{else}}err{{end}}">{{.Svc.Error}}</p>{{end}}
{{range .Svc.Volumes}}{{if ge .UsedPct 90.0}}<p class="flash bad">Volume {{.Name}} is {{printf "%.0f" .UsedPct}}% full ({{dbytes .UsedBytes}} of {{.Size}}). Raise its limit under Settings, or clear some space.</p>{{end}}{{end}}
{{if and .Svc.Engine (ne .Svc.Status "provisioning")}}<div class="actions"><button type="button" data-modal="connect">Connect</button><form method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/restart"><button{{if eq .Svc.Status "failed"}} class="primary"{{end}} title="{{if eq .Svc.Status "failed"}}Starts it again on its data{{else}}Recreates its container on the same data (a few seconds' outage){{end}}">Restart</button></form></div>{{end}}
{{if not .Svc.Engine}}<div class="actions">
  {{if .CanEdit}}<button type="button" data-modal="deploy"{{if not .Svc.Live}} class="primary"{{end}}>{{if .Svc.Live}}Deploy new code{{else}}Deploy{{end}}</button>{{end}}
  {{if and .Svc.Live (eq .Svc.Type "cron")}}<form method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/run"><button class="primary">Run now</button></form>{{end}}
  {{if .Svc.Live}}<form method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/redeploy"><button{{if ne .Svc.Type "cron"}} class="primary"{{end}}>Redeploy</button></form>{{end}}
  {{if and .Svc.Live .Svc.Live.HasSource}}<form method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/rebuild"><button>Rebuild</button></form>{{end}}
</div>{{end}}
<nav class="tabbar" aria-label="Sections"><a href="#overview">Overview</a>{{if .KVKeys}}<a href="#keys">Data</a>{{end}}{{if or (eq .Svc.Engine "postgres") .KV .KVErr .MY .MYErr}}<a href="#stats">Stats</a>{{end}}{{if not .Svc.Engine}}<a href="#vars">Variables</a>{{end}}{{if or .CanPITR .CanBackup}}<a href="#data">Backups</a>{{end}}<a href="#config">Settings</a><a href="#output">Logs</a></nav>
{{if .Svc.Engine}}<dialog class="modal wide" id="connect" aria-labelledby="connect-title"><h2 id="connect-title">Connect to {{.Svc.Name}}</h2>
<div class="form"><div class="full"><strong>From a service in {{.Svc.Environment}}</strong>
  <p class="hint">Link them, under Used by, to give a service every variable{{with .Injects}} ({{len .}}){{end}}; or reference one in its variables:</p>
  {{with .RefKey}}<div class="copyline"><code>${{"{{"}}{{$.Svc.Name}}.{{.}}}}</code><button type="button" class="link" data-copy="${{"{{"}}{{$.Svc.Name}}.{{.}}}}">Copy</button></div>{{end}}
  <p class="hint">Inside {{.Svc.Environment}} it's at <code>{{.Svc.PrivateHost}}</code>, on its private network only.</p></div></div>
<div class="form"><div class="full"><strong>From your machine</strong>
  <p class="hint">An encrypted tunnel through tarmac, with no public port. This opens {{if eq .Svc.Engine "postgres"}}psql{{else}}a local port{{end}}:</p>
  <div class="copyline"><code>tarmac db connect {{.Svc.Name}} -p {{.Svc.Project}} -e {{.Svc.Environment}}</code><button type="button" class="link" data-copy="tarmac db connect {{.Svc.Name}} -p {{.Svc.Project}} -e {{.Svc.Environment}}">Copy</button></div>
  <p class="hint">For a GUI client like TablePlus, DBeaver or pgAdmin, keep a tunnel open on a local port and connect to the URL it prints:</p>
  <div class="copyline"><code>tarmac db connect {{.Svc.Name}} -p {{.Svc.Project}} -e {{.Svc.Environment}} --tunnel</code><button type="button" class="link" data-copy="tarmac db connect {{.Svc.Name}} -p {{.Svc.Project}} -e {{.Svc.Environment}} --tunnel">Copy</button></div>
  {{with .MaskedURL}}<p class="hint">Or directly, on this computer: <code>{{.}}</code></p>{{end}}</div></div>
<div class="modal-actions"><button type="button" data-close>Close</button></div></dialog>{{end}}
{{if and (not .Svc.Engine) .CanEdit}}{{$src := or .DeploySrc (and .GitHub "github") "git"}}<dialog class="modal deploy-modal" id="deploy" aria-labelledby="deploy-title">
<div class="modal-head"><h2 id="deploy-title">Deploy {{.Svc.Name}}</h2>
  <p class="hint">Built with its Dockerfile, or detected: Node, Python, PHP, Go, Ruby and more. Traffic switches once the new version answers.</p>
  {{with .Svc.Volumes}}<p class="hint vols-note">Keeps {{range $i, $v := .}}{{if $i}}, {{end}}<strong>{{$v.Name}}</strong> at <code>{{$v.Path}}</code>{{end}}: the old version stops before the new one starts, so there's a short outage. <a href="#volumes" data-close>Manage volumes</a></p>{{end}}</div>
<div class="deploy-src">
  <div class="choices src" role="radiogroup" aria-label="Source">
    <label class="choice"><input type="radio" name="src" value="github"{{if eq $src "github"}} checked{{end}}>
      <svg class="ico" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M8 .2a8 8 0 0 0-2.5 15.6c.4 0 .5-.2.5-.4v-1.5c-2.2.5-2.7-1-2.7-1-.4-.9-.9-1.2-.9-1.2-.7-.5.1-.5.1-.5.8.1 1.2.8 1.2.8.7 1.3 1.9.9 2.3.7.1-.5.3-.9.5-1.1-1.8-.2-3.6-.9-3.6-4 0-.9.3-1.6.8-2.1-.1-.2-.4-1 .1-2.1 0 0 .7-.2 2.2.8a7.5 7.5 0 0 1 4 0c1.5-1 2.2-.8 2.2-.8.4 1.1.2 1.9.1 2.1.5.6.8 1.3.8 2.1 0 3.1-1.9 3.7-3.6 3.9.3.3.5.8.5 1.5v2.2c0 .2.1.5.6.4A8 8 0 0 0 8 .2z"/></svg>
      <strong>GitHub</strong></label>
    <label class="choice"><input type="radio" name="src" value="git"{{if eq $src "git"}} checked{{end}}>
      <svg class="ico" viewBox="0 0 20 20" fill="none" stroke="currentColor" stroke-width="1.6" aria-hidden="true"><circle cx="6" cy="5" r="2"/><circle cx="6" cy="15" r="2"/><circle cx="14" cy="8" r="2"/><path d="M6 7v6M14 10c0 3-4 2.5-7 4"/></svg>
      <strong>Git repository</strong></label>
    <label class="choice"><input type="radio" name="src" value="image"{{if eq $src "image"}} checked{{end}}>
      <svg class="ico" viewBox="0 0 20 20" fill="none" stroke="currentColor" stroke-width="1.6" aria-hidden="true"><path d="M10 2.5 17 6v8l-7 3.5L3 14V6z"/><path d="M3 6l7 3.5L17 6M10 9.5v8"/></svg>
      <strong>Docker image</strong></label>
    <label class="choice"><input type="radio" name="src" value="cli"{{if eq $src "cli"}} checked{{end}}>
      <svg class="ico" viewBox="0 0 20 20" fill="none" stroke="currentColor" stroke-width="1.6" aria-hidden="true"><rect x="2.75" y="3.75" width="14.5" height="12.5" rx="1.5"/><path d="M6 8l2.5 2L6 12M10.5 12.5H14"/></svg>
      <strong>CLI</strong></label>
  </div>

  <div class="pane" data-pane="github">
  {{if not .GitHub}}<p class="hint">GitHub isn't set up on this tarmac. An operator adds a GitHub App in its settings; until then, deploy from a Git URL, an image or the CLI.</p>
  {{else if .Svc.Repo}}{{with .Svc.Repo}}<form class="form" method="post" action="{{$svc}}/github/deploy">
    <div class="full repo-line"><span class="muted">Linked to</span> <a href="https://github.com/{{.Repo}}" target="_blank" rel="noopener">{{.Repo}}</a>{{with .RootDir}} <span class="muted">/{{.}}</span>{{end}} <span class="muted">· every push to</span> <code>{{.Branch}}</code> <span class="muted">deploys</span></div>
    <label class="full">Branch, tag or commit<input name="ref" placeholder="the latest commit on {{.Branch}}" spellcheck="false" autocomplete="off"></label>
    <div class="modal-actions"><button type="button" data-close>Cancel</button><button class="primary">Deploy from GitHub</button></div></form>{{end}}
  {{else if $.CanLink}}<form class="form" method="post" action="{{$svc}}/github">
    <label class="full">Repository<input name="repo" list="deploy-repos" placeholder="owner/repo" required spellcheck="false" autocomplete="off"></label>
    <datalist id="deploy-repos">{{range $.Repos}}<option value="{{.FullName}}">{{end}}</datalist>
    <label class="grow">Branch<input name="branch" placeholder="its default branch" spellcheck="false"></label>
    <label class="grow">Subdirectory<input name="dir" placeholder="e.g. apps/web" spellcheck="false"></label>
    <label class="check full"><input type="checkbox" name="previews" value="1"> A preview environment for each pull request</label>
    <label class="check full"><input type="checkbox" name="wait_for_ci" value="1"> Wait for CI checks to pass before deploying</label>
    <p class="hint">Links the repository, deploys the branch now, then on every push to it.</p>
    <div class="modal-actions"><button type="button" data-close>Cancel</button><button class="primary">Link and deploy</button></div></form>
  {{else}}<p class="hint">Connect your GitHub account to the workspace first; then pick a repository here.</p>
    <div class="modal-actions"><button type="button" data-close>Cancel</button><a class="button primary" href="/workspace#github">Connect GitHub</a></div>{{end}}
  </div>

  <div class="pane" data-pane="git"><form class="form" method="post" action="{{$svc}}/deploy">
    <label class="full">Repository URL<input name="git_url" type="url" required placeholder="https://github.com/owner/repo" spellcheck="false" autocomplete="off"></label>
    <label class="full">Branch or tag<input name="git_ref" placeholder="its default branch" spellcheck="false" autocomplete="off"></label>
    <p class="hint">A one-off deploy of a public repository, cloned over HTTPS. For private ones and deploys on push, use GitHub.</p>
    <div class="modal-actions"><button type="button" data-close>Cancel</button><button class="primary">Clone and deploy</button></div></form></div>

  <div class="pane" data-pane="image"><form class="form" method="post" action="{{$svc}}/deploy">
    <label class="full">Image<input name="image" required placeholder="nginx:1.27 or ghcr.io/acme/web:1.4" spellcheck="false" autocomplete="off"></label>
    <p class="hint">Public images only; each node pulls it. It should listen on <code>$PORT</code>, or set the port it uses under Settings.</p>
    <div class="modal-actions"><button type="button" data-close>Cancel</button><button class="primary">Deploy image</button></div></form></div>

  <div class="pane" data-pane="cli"><div class="form">
    <div class="full"><p class="hint">From your app's folder. It uploads the folder, honoring <code>.gitignore</code>, and streams the build:</p>
      <div class="copyline"><code>tarmac deploy -p {{.Svc.Project}} -e {{.Svc.Environment}} -s {{.Svc.Name}}</code><button type="button" class="link" data-copy="tarmac deploy -p {{.Svc.Project}} -e {{.Svc.Environment}} -s {{.Svc.Name}}">Copy</button></div>
      <p class="hint">Or link the folder once, then just run <code>tarmac deploy</code>:</p>
      <div class="copyline"><code>tarmac link -p {{.Svc.Project}} -e {{.Svc.Environment}} -s {{.Svc.Name}}</code><button type="button" class="link" data-copy="tarmac link -p {{.Svc.Project}} -e {{.Svc.Environment}} -s {{.Svc.Name}}">Copy</button></div>
      <p class="hint">In CI, set <code>TARMAC_TOKEN</code> to a token from your account settings.</p></div>
    <div class="modal-actions"><button type="button" data-close>Done</button></div></div></div>
</div>
</dialog>{{end}}
<section class="tab" data-tab="overview">
<div class="card"><dl>
  {{if .Svc.URL}}<dt>Public URL</dt><dd>{{if .Svc.Live}}<a href="{{.Svc.URL}}" target="_blank">{{.Svc.URL}}</a>{{else}}<span class="muted">{{.Svc.URL}} (not live)</span>{{end}}</dd>{{end}}
  {{if .Svc.Domains}}<dt>Custom domains</dt><dd>{{range $i, $d := .Svc.Domains}}{{if $i}}, {{end}}{{if $.Svc.Live}}<a href="https://{{$d}}" target="_blank">{{$d}}</a>{{else}}{{$d}}{{end}}{{end}}</dd>{{end}}
  <dt>Private address</dt><dd><code>{{.Svc.PrivateHost}}</code></dd>
  {{with .Disk}}<dt>Disk</dt><dd>{{.}} <span class="muted">of data, on its volume</span></dd>{{end}}
  {{with .Svc.RunsOn}}<dt>Runs on</dt><dd>{{range $i, $n := .}}{{if $i}}, {{end}}<code>{{$n}}</code>{{end}}</dd>{{end}}
  {{if gt .Svc.Replicas 1}}<dt>Replicas</dt><dd>{{.Svc.Replicas}}</dd>{{end}}
  {{if .MaskedURL}}<dt>From your Mac</dt><dd><code>{{.MaskedURL}}</code>{{with .Svc.ConnURL}}<br><details class="reveal"><summary>show the full URL</summary><code>{{.}}</code></details>{{end}}</dd>{{end}}
  {{if .Svc.Schedule}}<dt>Schedule</dt><dd><code>{{.Svc.Schedule}}</code> (UTC){{with .Svc.NextRun}} · next run {{utc .}}{{end}}</dd>{{end}}
  {{if .Svc.StartCommand}}<dt>{{if eq .Svc.Type "cron"}}Command{{else}}Start command{{end}}</dt><dd><code>{{.Svc.StartCommand}}</code></dd>{{end}}
  {{if .Svc.HealthcheckPath}}<dt>Healthcheck</dt><dd><code>{{.Svc.HealthcheckPath}}</code></dd>{{end}}
  {{if .Svc.Volumes}}<dt>Volumes</dt><dd class="vol-list">{{range .Svc.Volumes}}<div><strong>{{.Name}}</strong> <span class="muted">at</span> <code>{{.Path}}</code> {{template "meter" .}}</div>{{end}}</dd>{{end}}
  {{if .Svc.PreDeploy}}<dt>Pre-deploy</dt><dd><code>{{.Svc.PreDeploy}}</code></dd>{{end}}
  {{if .Svc.Links}}<dt>Linked to</dt><dd>{{range $i, $l := .Svc.Links}}{{if $i}}, {{end}}<a href="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$l.Target}}">{{$l.Target}}</a>{{if $l.Prefix}} <span class="muted">({{$l.Prefix}}_*)</span>{{end}}{{end}}</dd>{{end}}
  {{if .Svc.Engine}}<dt>Used by</dt><dd>{{range $i, $u := .Svc.LinkedBy}}{{if $i}}, {{end}}<a href="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$u}}">{{$u}}</a>{{else}}<span class="muted">nothing linked yet</span>{{end}}</dd>{{end}}
</dl></div>
{{if .Runs}}
<h2 id="runs">Runs</h2>
<div class="card scroll"><table>
<tr><th>Run</th><th>Status</th><th>Trigger</th><th>Started</th><th class="num">Duration</th><th class="num">Exit</th></tr>
{{range .Runs}}<tr>
  <td><a href="{{$svc}}/{{.ID}}"><code>{{.ID}}</code></a></td>
  <td><span class="badge {{if eq .Status "succeeded"}}live{{else if eq .Status "running"}}building{{else}}failed{{end}}">{{.Status}}</span></td>
  <td class="muted">{{.Trigger}}</td><td class="muted">{{ago .StartedAt}}</td>
  <td class="muted num">{{duration .StartedAt .FinishedAt}}</td><td class="muted num">{{with .ExitCode}}{{.}}{{end}}</td>
</tr>{{end}}
</table></div>
{{else if and .Svc.Live (eq .Svc.Type "cron")}}<h2 id="runs">Runs</h2><p class="muted">No runs yet.{{with .Svc.NextRun}} The first is due {{utc .}}.{{end}}</p>{{end}}
{{if .Deployments}}
<h2 id="deployments">Deployments</h2>
<div class="card scroll"><table>
<tr><th>Deployment</th><th>Status</th><th>Trigger</th><th>Created</th><th></th></tr>
{{range .Deployments}}<tr>
  <td><a href="{{$svc}}/{{.ID}}"><code>{{.ID}}</code></a></td>
  <td><span class="badge {{.Status}}" data-deployment="{{.ID}}">{{.Status}}</span></td>
  <td class="muted">{{.Trigger}}{{if .RollbackOf}} of {{.RollbackOf}}{{end}}</td>
  <td class="muted">{{ago .CreatedAt}}</td>
  <td class="wrap err">{{if ne .Error .Status}}{{.Error}}{{end}}</td>
</tr>{{end}}
</table></div>
{{end}}
{{if .Tiles}}<div class="section-head"><h2 id="metrics">Metrics <span class="muted" style="font-weight:400">· {{.Range.Over}}{{if not .Svc.Engine}}, all replicas{{end}}</span></h2>
  <div class="head-actions"><div class="seg" role="group" aria-label="Time range">{{range .Ranges}}<a href="?range={{.Key}}#overview"{{if eq .Key $.Range.Key}} aria-current="true"{{end}}>{{.Label}}</a>{{end}}</div>
  <div class="seg" role="group" aria-label="Layout" data-views="metrics">
    <button type="button" data-view="grid" aria-pressed="true" title="Grid"><svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true"><rect x="2" y="2" width="5" height="5" rx="1"/><rect x="9" y="2" width="5" height="5" rx="1"/><rect x="2" y="9" width="5" height="5" rx="1"/><rect x="9" y="9" width="5" height="5" rx="1"/></svg></button>
    <button type="button" data-view="list" aria-pressed="false" title="List"><svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true"><rect x="2" y="3" width="12" height="2" rx="1"/><rect x="2" y="7" width="12" height="2" rx="1"/><rect x="2" y="11" width="12" height="2" rx="1"/></svg></button></div></div></div>
<div class="tiles metrics" data-view-target="metrics">{{range .Tiles}}<div class="tile">
  <div class="tile-head"><div><div class="label">{{.Label}}</div><div class="value">{{.Value}}</div></div>
    {{if .Peak}}<dl class="range-stats"><dt>avg</dt><dd>{{.Avg}}</dd><dt>peak</dt><dd>{{.Peak}}</dd></dl>{{end}}</div>
  {{.Chart}}</div>{{end}}</div>{{end}}
{{if .Svc.Engine}}<div class="section-head"><h2 id="links">Used by</h2>{{if and .CanEdit .LinkChoices}}<button type="button" data-modal="link-app">Link a service</button>{{end}}</div>
<div class="card">{{if .Svc.LinkedBy}}<table>{{range .Svc.LinkedBy}}<tr><td><a href="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{.}}">{{.}}</a></td>
  {{if $.CanEdit}}<td class="end"><details class="menu row-menu"><summary class="kebab" aria-label="Actions">⋯</summary><div class="menu-body"><form method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{.}}/links/{{$.Svc.Name}}/remove" onsubmit="return confirm('Unlink ' + {{.}} + '? It loses the variables and redeploys if it\'s live.')"><input type="hidden" name="back" value="{{$svc}}"><button class="link bad">Unlink</button></form></div></details></td>{{end}}</tr>{{end}}</table>
{{else}}<p class="pad muted">No service is linked yet.</p>{{end}}
{{with .Injects}}<div class="pad"><p class="muted" style="margin:0 0 .4rem">Linked services get</p><div class="chips">{{range .}}<code>{{.}}</code>{{end}}</div></div>{{end}}
</div>{{if and .CanEdit .LinkChoices}}<dialog class="modal" id="link-app" aria-labelledby="link-app-title"><form class="form" method="post" action="{{$svc}}/links">
  <h2 id="link-app-title">Give {{.Svc.Name}}'s variables to a service</h2>
  <label>Service<select name="service">{{range .LinkChoices}}<option>{{.}}</option>{{end}}</select></label>
  <label>Variable prefix (optional)<input name="prefix" placeholder="e.g. CACHE"></label>
  <p class="hint">It redeploys with the connection variables if it's live.</p>
  {{template "modal-actions" "Link"}}</form></dialog>{{end}}{{end}}
</section>
{{if or .MY .MYErr}}<section class="tab" data-tab="stats">
{{with .MYErr}}<p class="err">{{.}}</p>{{end}}
{{with .MY}}
<div class="tiles stats">
  <div class="tile"><div class="label">Connections</div><div class="value">{{.Connected}} <span class="of">/ {{.MaxConnections}}</span></div>
    <div class="sub">{{.Running}} running{{if .Aborted}} · <span class="bad">{{.Aborted}} failed to connect</span>{{end}}</div></div>
  <div class="tile"><div class="label">Buffer pool hit rate</div><div class="value">{{.HitRate}}</div><div class="sub">reads served from {{bytes .BufferPool}} of memory</div></div>
  <div class="tile"><div class="label">Throughput</div><div class="value">{{.QPS}} <span class="of">queries/s</span></div><div class="sub">{{.Questions}} since it started</div></div>
  <div class="tile"><div class="label">Database</div><div class="value">{{bytes .Size}}</div><div class="sub">{{len .Tables}} table{{if ne (len .Tables) 1}}s{{end}} · <span{{if .Slow}} class="bad"{{end}}>{{.Slow}} slow queries</span></div></div>
</div>
<h2>Statements</h2>
{{if .Queries}}<div class="card scroll"><table><tr><th>Statement</th><th class="num">Calls</th><th class="num">Total</th><th class="num">Mean</th><th class="num">Rows</th></tr>
{{range .Queries}}<tr><td class="wrap"><code>{{.Query}}</code></td><td class="num">{{.Calls}}</td><td class="num muted">{{num .TotalMS}} ms</td><td class="num muted">{{num .MeanMS}} ms</td><td class="num muted">{{.Rows}}</td></tr>{{end}}
</table></div><p class="muted">The 10 statements that took the most time in total, from performance_schema.</p>
{{else}}<div class="card"><p class="pad muted">No statements recorded yet.</p></div>{{end}}
<h2>Tables</h2>
{{if .Tables}}<div class="card scroll"><table><tr><th>Table</th><th class="num">Rows (about)</th><th class="num">Data</th><th class="num">Indexes</th><th>Engine</th></tr>
{{range .Tables}}<tr><td><code>{{.Name}}</code></td><td class="num">{{.Rows}}</td><td class="num muted">{{bytes .Data}}</td><td class="num muted">{{bytes .Indexes}}</td><td class="muted">{{.Engine}}</td></tr>{{end}}
</table></div>{{else}}<div class="card"><p class="pad muted">No tables yet.</p></div>{{end}}
<p class="muted">{{$.EngineName}} {{.Version}}, up {{.UptimeText}}.</p>
{{end}}
</section>{{end}}
{{if or .KV .KVErr}}<section class="tab" data-tab="stats">
{{with .KVErr}}<p class="err">{{.}}</p>{{end}}
{{with .KV}}
<div class="tiles stats">
  <div class="tile"><div class="label">Memory</div><div class="value">{{bytes .UsedMemory}}{{with .MemoryPct}} <span class="of">{{.}} of {{bytes $.KV.MaxMemory}}</span>{{end}}</div>
    <div class="sub">peak {{bytes .PeakMemory}} · {{bytes .RSS}} resident{{if not .MaxMemory}} · no limit{{end}}</div></div>
  <div class="tile"><div class="label">Keys</div><div class="value">{{.Keys}}</div><div class="sub">{{.Expired}} expired · <span{{if .Evicted}} class="bad"{{end}}>{{.Evicted}} evicted</span></div></div>
  <div class="tile"><div class="label">Hit rate</div><div class="value">{{.HitRate}}</div><div class="sub">{{.Hits}} hits · {{.Misses}} misses</div></div>
  <div class="tile"><div class="label">Throughput</div><div class="value">{{.OpsPerSec}} <span class="of">ops/s</span></div><div class="sub">{{.Commands}} commands since it started</div></div>
</div>
<div class="tiles stats">
  <div class="tile"><div class="label">Clients</div><div class="value">{{.Clients}}</div><div class="sub">{{.Blocked}} blocked · <span{{if .Rejected}} class="bad"{{end}}>{{.Rejected}} rejected</span> · {{.Conns}} total</div></div>
  <div class="tile"><div class="label">Slow log</div><div class="value">{{.SlowLog}}</div><div class="sub">commands slower than 10 ms</div></div>
  <div class="tile"><div class="label">At the memory limit</div><div class="value" style="font-size:1rem;padding:.25rem 0">{{.Policy}}</div><div class="sub">fragmentation {{printf "%.2f" .Fragmentation}}</div></div>
  <div class="tile"><div class="label">Persistence</div><div class="value{{if or (not .LastSaveOK) (and .AOF (not .LastAOFWrite))}} bad{{end}}" style="font-size:1rem;padding:.25rem 0">{{if .AOF}}append-only log{{else}}snapshots{{end}}</div>
    <div class="sub">{{if not .LastSave.IsZero}}last snapshot {{ago .LastSave}}{{end}}{{if .ChangesSinceSave}} · {{.ChangesSinceSave}} changes since{{end}}{{if not .LastSaveOK}} · last snapshot failed{{end}}</div></div>
</div>
{{with .Keyspaces}}<h2>Keyspace</h2><div class="card"><table><tr><th>Database</th><th class="num">Keys</th><th class="num">Expiring</th><th class="num">Average TTL</th></tr>
{{range .}}<tr><td><code>{{.Name}}</code></td><td class="num">{{.Keys}}</td><td class="num muted">{{.Expiring}}</td><td class="num muted">{{if .AvgTTL}}{{.AvgTTL.Round 1000000000}}{{else}}–{{end}}</td></tr>{{end}}</table></div>{{end}}
{{with .CommandStats}}<h2>Commands</h2><div class="card scroll"><table><tr><th>Command</th><th class="num">Calls</th><th class="num">Average</th><th class="num">Total time</th></tr>
{{range .}}<tr><td><code>{{.Name}}</code></td><td class="num">{{.Calls}}</td><td class="num muted">{{printf "%.1f" .PerCall}} µs</td><td class="num muted">{{.Total}}</td></tr>{{end}}</table></div>
<p class="muted">Since {{$.EngineName}} {{$.KV.Version}} started, {{$.KV.UptimeText}} ago; most total time first.</p>{{end}}
{{end}}
</section>{{end}}
{{with .KVKeys}}<section class="tab" data-tab="keys">
<form class="actions console" method="get" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}#keys">
  <input name="match" value="{{$.KVMatch}}" placeholder="keys matching a pattern, e.g. user:* or *session*" autocomplete="off" spellcheck="false"><button>Filter</button></form>
<div class="section-head"><h2>Keys{{with $.KVMatch}} matching <code>{{.}}</code>{{end}}</h2>{{if $.CanEdit}}<button type="button" data-modal="add-key">Add key</button>{{end}}</div>
{{if .Keys}}<div class="card"><table><tr><th>Key</th><th>Type</th><th class="num">Size</th><th class="num">TTL</th><th></th></tr>
{{range .Keys}}<tr><td class="wrap"><a href="?match={{$.KVMatch}}&key={{.Key}}#keys"><code>{{.Key}}</code></a></td><td><span class="type">{{.Type}}</span></td>
  <td class="num muted">{{.SizeText}}</td><td class="num muted">{{if lt .TTL 0}}–{{else}}{{.TTL}}s{{end}}</td>
  <td class="end"><details class="menu row-menu"><summary class="kebab" aria-label="Actions for {{.Key}}">⋯</summary><div class="menu-body">
    <a href="?match={{$.KVMatch}}&key={{.Key}}#keys">View</a>
    {{if $.CanEdit}}<form method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/keys/delete" onsubmit="return confirm('Delete ' + {{.Key}} + '?')"><input type="hidden" name="key" value="{{.Key}}"><button class="link bad">Delete</button></form>{{end}}</div></details></td></tr>{{end}}
</table></div>{{else}}<div class="card"><p class="pad muted">No keys{{with $.KVMatch}} match <code>{{.}}</code>{{end}}.</p></div>{{end}}
<p class="muted">{{len .Keys}} key{{if ne (len .Keys) 1}}s{{end}} shown, scanned without blocking the server.
  {{if $.KVCursor}}<a href="?match={{$.KVMatch}}#keys">First page</a>{{end}}{{if ne .Cursor "0"}} <a href="?match={{$.KVMatch}}&cursor={{.Cursor}}#keys">Next page</a>{{end}}</p>
{{if $.CanEdit}}<dialog class="modal wide" id="add-key" aria-labelledby="add-key-title"><form class="form" method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/keys">
  <h2 id="add-key-title">Add or replace a key</h2>
  <label>Key<input name="key" required autocomplete="off" spellcheck="false" placeholder="e.g. feature:checkout"></label>
  <label>Value<textarea name="value" rows="4" spellcheck="false"></textarea></label>
  <label>Expires after (seconds, optional)<input name="ttl" type="number" min="0" placeholder="never"></label>
  <p class="hint">A string value; an existing key of any type is replaced.</p>
  {{template "modal-actions" "Save"}}</form></dialog>{{end}}
{{with $.KVValue}}<dialog class="modal wide" id="key-value" data-autoshow aria-labelledby="key-value-title"><h2 id="key-value-title"><code>{{.Key}}</code></h2>
<div class="form"><p class="hint full">{{.Type}}{{if ge .TTL 0}} · expires in {{.TTL}}s{{else}} · no expiry{{end}}</p>
{{if eq .Type "string"}}<pre class="log full" style="max-height:20rem;margin:0">{{.Value}}</pre>
{{else if .Pairs}}<div class="card full scroll" style="max-height:20rem"><table class="kv">{{range .Pairs}}<tr><td><code>{{index . 0}}</code></td><td class="wrap muted">{{index . 1}}</td></tr>{{end}}</table></div>
{{else}}<div class="card full scroll" style="max-height:20rem"><table>{{range .Items}}<tr><td class="wrap"><code>{{.}}</code></td></tr>{{else}}<tr><td class="muted">empty</td></tr>{{end}}</table></div>{{end}}
<p class="hint full">Large values show their first part (64 KB, or 200 items).</p></div>
<div class="modal-actions">{{if $.CanEdit}}<form method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/keys/delete" onsubmit="return confirm('Delete this key?')" style="margin:0 auto 0 0"><input type="hidden" name="key" value="{{.Key}}"><button class="danger">Delete</button></form>{{end}}
  <button type="button" data-close>Close</button></div></dialog>{{end}}
</section>{{end}}
{{if eq .Svc.Engine "postgres"}}<section class="tab" data-tab="stats">
{{with .PGErr}}<p class="err">{{.}}</p>{{end}}
{{if not .PG}}{{if not .PGErr}}<p class="muted">Stats appear once {{.Svc.Name}} is ready.</p>{{end}}{{end}}
{{with .PG}}
<div class="tiles stats">
  <div class="tile"><div class="label">Connections</div><div class="value">{{.Connections.Total}} <span class="of">/ {{.Connections.Max}}</span></div>
    <div class="sub">{{.Connections.Active}} active · {{.Connections.Idle}} idle{{if .Connections.IdleTxn}} · <span class="bad">{{.Connections.IdleTxn}} idle in transaction</span>{{end}}</div></div>
  <div class="tile"><div class="label">Cache hit</div><div class="value">{{.CacheHitText}}</div><div class="sub">reads served from memory</div></div>
  <div class="tile"><div class="label">Database</div><div class="value">{{bytes .Size.Database}}</div>
    <div class="sub">{{bytes .Size.Tables}} tables · {{bytes .Size.Indexes}} indexes · {{bytes .System}} system</div></div>
  <div class="tile"><div class="label">Write-ahead log</div><div class="value">{{bytes .Size.WAL}}</div><div class="sub">recent changes, kept for recovery</div></div>
</div>
<div class="section-head"><h2 id="queries">Query statistics</h2>{{if and $.CanEdit (not .QueryStats)}}<form method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/settings"><input type="hidden" name="setting.query_stats" value="on"><button class="primary">Enable</button></form>{{end}}</div>
{{if .QueryStats}}{{if .Queries}}<div class="card scroll"><table><tr><th>Query</th><th class="num">Calls</th><th class="num">Total</th><th class="num">Mean</th><th class="num">Rows</th></tr>
{{range .Queries}}<tr><td class="wrap"><code>{{.Query}}</code></td><td class="num">{{.Calls}}</td><td class="num muted">{{num .TotalMS}} ms</td><td class="num muted">{{num .MeanMS}} ms</td><td class="num muted">{{.Rows}}</td></tr>{{end}}
</table></div><p class="muted">The 10 queries that took the most time in total, since the database last started.</p>
{{else}}<div class="card"><p class="pad muted">No queries recorded yet.</p></div>{{end}}
{{else}}<div class="card"><p class="pad muted">Turn on <code>pg_stat_statements</code> to see the slowest and most frequent queries. The database restarts once (a few seconds).</p></div>{{end}}
<h2>Tables</h2>
{{if .Tables}}<div class="card scroll"><table><tr><th>Table</th><th class="num">Rows</th><th class="num">Data</th><th class="num">Indexes</th><th class="num">Seq scans</th><th class="num">Index scans</th></tr>
{{range .Tables}}<tr><td><code>{{.Qualified}}</code></td><td class="num">{{.Rows}}</td><td class="num muted">{{bytes .Data}}</td><td class="num muted">{{bytes .Indexes}}</td><td class="num muted">{{.SeqScan}}</td><td class="num muted">{{.IdxScan}}</td></tr>{{end}}
</table></div>{{else}}<div class="card"><p class="pad muted">No tables yet.</p></div>{{end}}
<div class="section-head"><h2 id="vacuum">Vacuum health</h2>{{if $.CanEdit}}<form method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/vacuum"><button>Vacuum all</button></form>{{end}}</div>
<div class="tiles stats three">
  <div class="tile"><div class="label">Dead rows</div><div class="value">{{.DeadRows}}</div><div class="sub">left by updates and deletes</div></div>
  <div class="tile"><div class="label">Tables needing a vacuum</div><div class="value{{if .Bloated}} bad{{end}}">{{.Bloated}}</div><div class="sub">over 20% dead rows</div></div>
  <div class="tile"><div class="label">Freeze risk</div><div class="value{{if .FreezeRisk}} bad{{end}}">{{.FreezeRisk}}</div><div class="sub">tables near transaction ID wraparound</div></div>
</div>
{{with .ByDead}}<div class="card scroll"><table><tr><th>Table</th><th class="num">Dead rows</th><th class="num">Dead</th><th>Last vacuum</th><th class="num">XID age</th>{{if $.CanEdit}}<th></th>{{end}}</tr>
{{range .}}<tr><td><code>{{.Qualified}}</code>{{if .Bloated}} <span class="badge failed">needs vacuum</span>{{end}}</td><td class="num">{{.Dead}}</td><td class="num muted">{{printf "%.1f" .DeadPct}}%</td>
<td class="muted">{{with .Vacuumed}}{{ago .}}{{else}}never{{end}}</td><td class="num muted">{{.XIDAge}}</td>
{{if $.CanEdit}}<td class="end"><details class="menu row-menu"><summary class="kebab" aria-label="Actions for {{.Qualified}}">⋯</summary><div class="menu-body">
  <form method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/vacuum"><input type="hidden" name="table" value="{{.Qualified}}"><button class="link">Vacuum {{.Name}}</button></form></div></details></td>{{end}}</tr>{{end}}
</table></div>{{else}}<p class="muted">No dead rows: nothing to vacuum.</p>{{end}}
<h2 id="indexes">Unused indexes</h2>
{{if .UnusedIndexes}}<div class="card scroll"><table><tr><th>Index</th><th>Table</th><th class="num">Size</th></tr>
{{range .UnusedIndexes}}<tr><td><code>{{.Name}}</code></td><td class="muted">{{.Table}}</td><td class="num muted">{{bytes .Size}}</td></tr>{{end}}
</table></div><p class="muted">Never scanned since statistics were last reset: candidates for removal, as each one slows writes. Primary keys and unique indexes aren't listed.</p>
{{else}}<div class="card"><p class="pad muted">Every index has been used.</p></div>{{end}}
{{end}}
</section>{{end}}
{{if not .Svc.Engine}}<section class="tab" data-tab="vars">
{{template "vars" (dict "Vars" .OwnVars "Edit" .CanEdit "Action" (print $svc "/variables") "Back" $svc "What" "service"
  "ID" "service-vars" "Level" "h2" "Title" "Variables" "Inherited" .Inherited "EnvName" .Svc.Environment)}}
<div class="section-head"><h2 id="links">Databases and caches</h2>{{if and .CanEdit .LinkChoices}}<button type="button" data-modal="link-db">Link</button>{{end}}</div>
<div class="card">{{if .Svc.Links}}<table class="kv">{{range .Svc.Links}}<tr><td><a href="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{.Target}}">{{.Target}}</a></td>
  <td class="muted">{{.Engine}}{{if .Prefix}} · variables prefixed {{.Prefix}}_{{end}}</td>
  {{if $.CanEdit}}<td class="end"><details class="menu row-menu"><summary class="kebab" aria-label="Actions">⋯</summary><div class="menu-body"><form method="post" action="{{$svc}}/links/{{.Target}}/remove" onsubmit="return confirm('Unlink ' + {{.Target}} + '? This service loses its variables and redeploys if it\'s live.')"><button class="link bad">Unlink</button></form></div></details></td>{{end}}</tr>{{end}}</table>
{{else}}<p class="pad muted">Nothing linked. Linking a database gives this service its connection variables (<code>DATABASE_URL</code>, <code>REDIS_URL</code>, Laravel's <code>DB_*</code>...).</p>{{end}}
{{if and .CanEdit (not .LinkChoices)}}<p class="pad muted" style="border-top:1px solid var(--line)">Create a database on the <a href="/p/{{.Svc.Project}}/{{.Svc.Environment}}/services/new?kind=postgres&amp;link={{.Svc.Name}}">{{.Svc.Environment}} page</a> to link it here.</p>{{end}}</div>
{{if and .CanEdit .LinkChoices}}<dialog class="modal" id="link-db" aria-labelledby="link-db-title"><form class="form" method="post" action="{{$svc}}/links">
  <h2 id="link-db-title">Link a database or cache</h2>
  <label>Service<select name="target">{{range .LinkChoices}}<option>{{.}}</option>{{end}}</select></label>
  <label>Variable prefix (optional)<input name="prefix" placeholder="e.g. CACHE"></label>
  <p class="hint">{{.Svc.Name}} gets its connection variables, and redeploys if it's live.</p>
  {{template "modal-actions" "Link"}}</form></dialog>{{end}}
</section>{{end}}
{{if or .CanPITR .CanBackup}}<section class="tab" data-tab="data">
{{if .CanPITR}}<h2 id="pitr">Point-in-time restore</h2>
<div class="card">{{if .Svc.PITR}}{{with .PITR}}<dl>
  <dt>Archiving</dt><dd>{{if .Provisioning}}restarting to archive the log…{{else}}{{.Archived}} log segments shipped{{with .Latest}}, the last {{ago .}}{{end}}{{if .Failed}} <span class="err">· {{.Failed}} failed</span>{{end}}{{end}}</dd>
  <dt>Restorable</dt><dd>{{with .Earliest}}any moment from {{utc .}} to now{{else}}not yet: waiting for the first base backup{{end}}</dd>
  <dt>Base backups</dt><dd>{{len .BaseBackups}} <span class="muted">(daily; a week is kept)</span></dd>
</dl>
{{if .Earliest}}<form class="form" method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/pitr/restore">
  <label>Restore to (UTC)<input type="datetime-local" name="time" value="{{$.RestoreDefault}}" step="1" required></label>
  <label class="grow">New database name (optional)<input name="name" placeholder="{{$.Svc.Name}}-MMDD-HHMM"></label><button class="primary">Restore into a new database</button>
  <p class="hint">The restore is a new database in this environment; {{$.Svc.Name}} keeps running unchanged. Link it to a service once it looks right.</p></form>{{end}}
{{else}}<p class="pad err">{{.PITRErr}}</p>{{end}}
<form class="form" method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/pitr" onsubmit="return confirm('Turn off point-in-time restore? Its archive is deleted.')"><input type="hidden" name="enabled" value="0"><button class="link">Turn off point-in-time restore</button></form>
{{else}}<p class="pad">Archive the log continuously, so this database can be restored to any moment of the last week (to within a minute), not just its backups.</p>
<form class="form" method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/pitr"><input type="hidden" name="enabled" value="1"><button class="primary">Turn on point-in-time restore</button>
  <p class="hint" style="flex-basis:auto">The database restarts once (a few seconds) to start archiving.</p></form>{{end}}</div>
{{end}}
{{if .CanBackup}}<h2 id="backups">Backups</h2>
<div class="actions"><form method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/backup"><button class="primary">Back up now</button></form>
  {{if and .CanAdmin .Backups}}<button type="button" data-modal="restore-backup">Restore into another database</button>{{end}}</div>
{{if .CanEdit}}<form class="card form" method="post" action="{{$svc}}/settings" style="margin-bottom:.8rem">
  <label class="grow">Backup schedule (UTC, cron syntax; empty for none)<input name="backup_schedule" value="{{.Svc.BackupSchedule}}" placeholder="0 3 * * *"></label>
  <label>Keep the newest<input name="backup_retention" type="number" min="1" max="100" value="{{or .Svc.BackupRetention 7}}" style="width:6rem"></label><button>Save schedule</button></form>
{{else}}<p class="muted">{{if .Svc.BackupSchedule}}Scheduled <code>{{.Svc.BackupSchedule}}</code> (UTC), keeping the newest {{.Svc.BackupRetention}}.{{else}}No schedule.{{end}}</p>{{end}}
{{if .Backups}}<div class="card scroll"><table><tr><th>Backup</th><th>Status</th><th>Trigger</th><th class="num">Size</th><th>Started</th><th></th><th></th></tr>
{{range .Backups}}<tr><td><code>{{.ID}}</code></td><td><span class="badge {{if eq .Status "completed"}}live{{else if eq .Status "running"}}building{{else}}failed{{end}}">{{.Status}}</span></td>
<td class="muted">{{.Trigger}}</td><td class="muted num">{{bytes .SizeBytes}}</td><td class="muted">{{ago .StartedAt}}</td><td class="wrap err">{{.Error}}</td>
<td class="end">{{if and $.CanAdmin (eq .Status "completed")}}<details class="menu row-menu"><summary class="kebab" aria-label="Actions">⋯</summary><div class="menu-body"><form method="post" action="/backups/{{.ID}}/restore" style="margin:0" onsubmit="return confirm('Replace ' + {{$.Svc.Name}} + '\'s data with this backup? Everything written since is lost.')"><input type="hidden" name="back" value="{{$svc}}"><button class="link">Restore this backup</button></form></div></details>{{end}}</td></tr>{{end}}
</table></div>
{{if .CanAdmin}}<dialog class="modal" id="restore-backup" aria-labelledby="restore-backup-title"><form class="form" method="post" id="restore-into" onsubmit="this.action = '/backups/' + this.elements.backup.value + '/restore'; return confirm('Replace that database\'s data with this backup?')">
  <h2 id="restore-backup-title">Restore into another database</h2>
  <input type="hidden" name="back" value="{{$svc}}">
  <label>Backup<select name="backup">{{range .Backups}}{{if eq .Status "completed"}}<option value="{{.ID}}">{{.ID}} · {{ago .StartedAt}}</option>{{end}}{{end}}</select></label>
  <label>Environment<select name="environment">{{range .Environments}}<option{{if eq .Name $.Svc.Environment}} selected{{end}}>{{.Name}}</option>{{end}}</select></label>
  <label>Database<input name="service" value="{{.Svc.Name}}" required></label>
  <p class="hint">E.g. production's data into staging's database. The target is overwritten; it must be the same engine.</p>
  {{template "modal-actions" "Restore"}}</form></dialog>{{end}}{{end}}{{end}}
</section>{{end}}
<section class="tab" data-tab="config">
{{if not .CanEdit}}<p class="muted">Read-only: changing these needs developer access.</p>{{end}}
{{if not .Svc.Engine}}{{if .CanEdit}}<h2 id="settings">Runtime</h2>
<form class="card form" method="post" action="{{$svc}}/settings">
  {{if eq .Svc.Type "cron"}}<label>Schedule (UTC)<input name="schedule" value="{{.Svc.Schedule}}" required placeholder="0 3 * * *"></label>{{end}}
  <label class="grow">{{if eq .Svc.Type "cron"}}Command{{else}}Start command{{end}}<input name="start_command" value="{{.Svc.StartCommand}}" placeholder="detected from the code"></label>
  <label class="full">Pre-deploy command<input name="pre_deploy" value="{{.Svc.PreDeploy}}" placeholder="runs once before traffic switches, e.g. php artisan migrate --force"></label>
  {{if eq .Svc.Type "app"}}<label>Healthcheck path<input name="healthcheck_path" value="{{.Svc.HealthcheckPath}}" placeholder="/up"></label>{{end}}
  <button class="primary">Save</button>{{if .Svc.Live}}<button name="redeploy" value="1">Save and redeploy</button>{{end}}
  <p class="hint">{{if eq .Svc.Type "cron"}}A new schedule applies at once; the rest from the next deploy.{{else}}Changes apply from the next deploy.{{end}}</p>
</form>{{end}}{{end}}
{{if .Svc.SettingDefs}}<h2 id="settings">Configuration</h2>
{{if .CanEdit}}<form class="card" method="post" action="{{$svc}}/settings">{{else}}<div class="card">{{end}}<table><tr><th>Setting</th><th>Value</th><th>Meaning</th></tr>
{{range .Svc.SettingDefs}}{{$v := index $.Svc.Settings .Key}}<tr><td><code>{{.Key}}</code></td>
<td>{{if not $.CanEdit}}<code>{{$v}}</code>{{else if .Choices}}<select name="setting.{{.Key}}">{{range .Choices}}<option{{if eq . $v}} selected{{end}}>{{.}}</option>{{end}}</select>{{else}}<input name="setting.{{.Key}}" value="{{$v}}" style="width:9rem">{{end}}</td>
<td class="muted wrap">{{.Description}} <span class="muted">(default <code>{{.Default}}</code>)</span></td></tr>{{end}}
</table>{{if .CanEdit}}<div class="form"><button class="primary">Save settings</button><p class="hint" style="flex-basis:auto">They apply right away, without a restart where the engine allows.</p></div></form>{{else}}</div>{{end}}{{end}}
{{if .Svc.Engine}}<h2 id="version">Version</h2>
<div class="card rows">
<div class="row"><div class="what"><strong>{{.EngineName}} {{with .PG}}{{.Version}}{{else}}{{.Svc.Version}}{{end}}</strong>
  <span>Minor updates, with bug and security fixes, restart it on the newest {{.Svc.Version}} image with the same data: a few seconds' outage.</span></div>
  {{if .CanAdmin}}<form class="how" method="post" action="{{$svc}}/upgrade"><input type="hidden" name="version" value="{{.EngineName}} {{.Svc.Version}}"><button>Check for an update</button></form>{{end}}</div>
{{range .Majors}}<div class="row"><div class="what"><strong>Upgrade to {{$.EngineName}} {{.}}</strong>
  <span>{{if eq $.Svc.Engine "postgres"}}Copies everything into a new {{.}} server and switches to it. Writes pause during the copy (reads keep working); the {{$.Svc.Version}} data is kept until you delete it.{{if $.Svc.PITR}} Turn off point-in-time restore first.{{end}}{{else}}Restarts it on {{.}} with the same data, which {{.}} reads as is: a few seconds' outage. There's no going back to {{$.Svc.Version}}.{{end}}</span></div>
  {{if $.CanAdmin}}<form class="how" method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/upgrade" onsubmit="return confirm('Upgrade ' + {{$.Svc.Name}} + ' to ' + {{$.EngineName}} + ' ' + {{.}} + '? Writes pause while the data is copied.')"><input type="hidden" name="to" value="{{.}}"><input type="hidden" name="engine" value="{{$.EngineName}}"><button{{if $.Svc.PITR}} disabled{{end}}>Upgrade</button></form>{{end}}</div>{{end}}
{{with .OldData}}<div class="row"><div class="what"><strong>Previous data</strong><span>Left by an upgrade or a failover, in case you need it back: <code>{{join . ", "}}</code>.</span></div>
  {{if $.CanAdmin}}<form class="how" method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/old-data/delete" onsubmit="return confirm('Delete the previous data for good?')"><button class="danger">Delete</button></form>{{end}}</div>{{end}}
</div>{{end}}
{{if or (eq .Svc.Engine "mysql") (eq .Svc.Engine "mongodb")}}<h2 id="credentials">Credentials</h2>
<div class="card rows">
<div class="row"><div class="what"><strong>User</strong><span><code>{{index .Svc.Credentials "user"}}</code> on database <code>{{index .Svc.Credentials "database"}}</code></span></div></div>
<div class="row"><div class="what"><strong>Password</strong><span>Regenerating it changes it live and redeploys linked services with the new one; connections already open keep working.</span></div>
  {{if .CanAdmin}}<form class="how" method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/password/rotate" onsubmit="return confirm('Give ' + {{.Svc.Name}} + ' a new password? Linked services redeploy with it.')"><button>Regenerate</button></form>{{end}}</div></div>{{end}}
{{if .KVEngine}}<h2 id="credentials">Credentials</h2>
<div class="card rows"><div class="row"><div class="what"><strong>Password</strong><span>Regenerating it restarts {{.Svc.Name}} with the new one (a few seconds) and redeploys linked services with it.</span></div>
  {{if .CanAdmin}}<form class="how" method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/password/rotate" onsubmit="return confirm('Give ' + {{.Svc.Name}} + ' a new password? It restarts, and linked services redeploy.')"><button>Regenerate</button></form>{{end}}</div></div>{{end}}
{{if eq .Svc.Engine "postgres"}}<h2 id="credentials">Credentials</h2>
<div class="card rows">
<div class="row"><div class="what"><strong>User</strong><span><code>{{index .Svc.Credentials "user"}}</code> on database <code>{{index .Svc.Credentials "database"}}</code></span></div></div>
<div class="row"><div class="what"><strong>Password</strong><span>Regenerating it redeploys linked services with the new one; connections already open keep working until they close.</span></div>
  {{if .CanAdmin}}<form class="how" method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/password/rotate" onsubmit="return confirm('Give ' + {{.Svc.Name}} + ' a new password? Linked services redeploy with it.')"><button>Regenerate</button></form>{{end}}</div>
</div>
{{with .Extensions}}<div class="section-head"><h2 id="extensions">Extensions</h2>{{if $.CanEdit}}<button type="button" data-modal="add-extension">Add extension</button>{{end}}</div>
<div class="card"><table class="kv">{{range .}}{{if .Installed}}<tr><td><code>{{.Name}}</code></td><td class="muted wrap">{{.Comment}} <span class="muted">· v{{.Installed}}</span></td>
  {{if $.CanEdit}}<td class="end">{{if ne .Name "plpgsql"}}<details class="menu row-menu"><summary class="kebab" aria-label="Actions for {{.Name}}">⋯</summary><div class="menu-body">
    <form method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/extensions" onsubmit="return confirm('Uninstall ' + {{.Name}} + '? Anything that uses it stops working.')"><input type="hidden" name="name" value="{{.Name}}"><input type="hidden" name="remove" value="1"><button class="link bad">Uninstall</button></form></div></details>{{end}}</td>{{end}}</tr>{{end}}{{end}}</table></div>
{{if $.CanEdit}}<dialog class="modal wide" id="add-extension" aria-labelledby="add-extension-title"><h2 id="add-extension-title">Add an extension</h2>
<div class="form"><input type="search" placeholder="Search extensions" aria-label="Search extensions" data-filter="#extension-list" class="full" autocomplete="off">
<div class="extlist full" id="extension-list">{{range .}}{{if not .Installed}}<form class="extrow" method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/extensions"><input type="hidden" name="name" value="{{.Name}}">
  <div><code>{{.Name}}</code> <span class="muted">v{{.Version}}</span><br><span class="muted">{{.Comment}}</span></div><button>Install</button></form>{{end}}{{end}}</div></div>
<div class="modal-actions"><button type="button" data-close>Close</button></div></dialog>{{end}}{{end}}
{{end}}
{{if eq .Svc.Engine "postgres"}}<h2 id="replicas">Read replicas</h2>
<div class="card"><p class="pad">{{if .Svc.ReadReplicas}}{{.Svc.ReadReplicas}} streaming at <code>{{.Svc.Name}}-replica</code>; linked services get <code>DATABASE_READ_URL</code> and <code>DB_READ_HOST</code>.{{else}}<span class="muted">None. Hot standbys take read queries off the primary.</span>{{end}}</p>
{{if .CanEdit}}<form class="form" method="post" action="{{$svc}}/settings"><label>Replicas<input name="read_replicas" type="number" min="0" max="5" value="{{.Svc.ReadReplicas}}" style="width:6rem"></label><button>Save</button></form>{{end}}
{{if .CanEdit}}<form class="form" method="post" action="{{$svc}}/settings"><input type="hidden" name="failover" value="{{if .Svc.Failover}}0{{else}}1{{end}}">
  <p class="hint" style="flex-basis:auto;margin:0;flex:1"><strong style="color:var(--fg)">Automatic failover: {{if .Svc.Failover}}on{{else}}off{{end}}.</strong>
  {{if .Svc.Failover}}If {{.Svc.Name}} stops answering for 30 seconds, a replica is promoted in its place; linked services reconnect to it by the same name.{{else}}Promote a replica when {{.Svc.Name}} stops answering.{{if not .Svc.ReadReplicas}} Needs a replica.{{end}}{{end}}</p>
  <button{{if and (not .Svc.Failover) (not .Svc.ReadReplicas)}} disabled{{end}}>{{if .Svc.Failover}}Turn off{{else}}Turn on{{end}}</button></form>{{end}}</div>{{end}}
{{if .GitHub}}<div class="section-head"><h2 id="github">GitHub</h2>{{if and (not .Svc.Repo) .CanLink}}<button type="button" data-modal="link-repo">Link repository</button>{{end}}
  {{if and .Svc.Repo .CanEdit}}<details class="menu row-menu"><summary class="kebab" aria-label="GitHub actions">⋯</summary><div class="menu-body">
    <form method="post" action="{{$svc}}/github/unlink" onsubmit="return confirm('Unlink ' + {{.Svc.Repo.Repo}} + '? Pushes stop deploying this service.')"><button class="link bad">Unlink {{.Svc.Repo.Repo}}</button></form></div></details>{{end}}</div>
{{with .Svc.Repo}}<div class="card"><dl>
  <dt>Repository</dt><dd><a href="https://github.com/{{.Repo}}" target="_blank">{{.Repo}}</a>{{with .RootDir}} <span class="muted">/{{.}}</span>{{end}}</dd>
  <dt>Deploys</dt><dd>every push to <code>{{.Branch}}</code></dd>
  <dt>Previews</dt><dd>{{if .Previews}}a preview environment for each pull request into <code>{{.Branch}}</code>{{else}}<span class="muted">off</span>{{end}}</dd>
  {{if .WaitForCI}}<dt>CI</dt><dd>pushes deploy once the commit's checks pass</dd>{{end}}
</dl><form class="form" method="post" action="/p/{{$.Svc.Project}}/{{$.Svc.Environment}}/{{$.Svc.Name}}/github/deploy">
  <label class="grow">Deploy a branch, tag or commit<input name="ref" placeholder="default: the latest commit on {{.Branch}}" spellcheck="false"></label><button>Deploy from GitHub</button>
  <p class="hint">Skip a push with <code>[skip deploy]</code> in the commit message.</p></form></div>
{{else}}{{if .CanLink}}<div class="card"><p class="pad muted">Not linked. Link a repository to deploy {{.Svc.Name}} on every push.</p></div>
<dialog class="modal" id="link-repo" aria-labelledby="link-repo-title"><form class="form" method="post" action="/p/{{.Svc.Project}}/{{.Svc.Environment}}/{{.Svc.Name}}/github">
  <h2 id="link-repo-title">Link a GitHub repository</h2>
  <label>Repository<input name="repo" list="repos" placeholder="owner/repo" required spellcheck="false"></label>
  <datalist id="repos">{{range .Repos}}<option value="{{.FullName}}">{{end}}</datalist>
  <label>Branch<input name="branch" placeholder="its default branch"></label><label>Subdirectory (optional)<input name="dir" placeholder="e.g. apps/web"></label>
  <label class="check"><input type="checkbox" name="previews" value="1"> a preview environment for each pull request</label>
  <label class="check"><input type="checkbox" name="wait_for_ci" value="1"> wait for CI to pass</label>
  <p class="hint">Deploys the branch now, then on every push to it.</p>
  {{template "modal-actions" "Link and deploy"}}</form></dialog>
{{else}}<p class="muted">Connect GitHub on the <a href="/workspace#github">workspace page</a> to deploy this service on every push.</p>{{end}}{{end}}
{{end}}
{{if not .Svc.Engine}}<div class="section-head"><h2 id="volumes">Volumes</h2>{{if .CanEdit}}<button type="button" data-modal="add-volume">Add volume</button>{{end}}</div>
<div class="card">{{if .Svc.Volumes}}<table class="volumes"><tr><th>Volume</th><th class="mount">Mounted at</th><th>Usage</th>{{if $.CanEdit}}<th></th>{{end}}</tr>
{{range .Svc.Volumes}}<tr><td><strong>{{.Name}}</strong><code class="mount-sub">{{.Path}}</code></td><td class="mount"><code>{{.Path}}</code></td><td class="usage-cell">{{template "meter" .}}</td>
  {{if $.CanEdit}}<td class="end"><details class="menu row-menu"><summary class="kebab" aria-label="Actions for {{.Name}}">⋯</summary><div class="menu-body">
    <button type="button" class="link" data-modal="edit-{{.ID}}">Rename or resize</button>
    <form method="post" action="{{$svc}}/volumes/remove?path={{.Path}}" onsubmit="return confirm('Remove ' + {{.Name}} + '? Its data is deleted, and ' + {{$.Svc.Name}} + ' redeploys without it.')"><button class="link bad">Remove</button></form></div></details>
  <dialog class="modal" id="edit-{{.ID}}" aria-labelledby="edit-{{.ID}}-title"><form class="form" method="post" action="{{$svc}}/volumes/update?path={{.Path}}">
    <h2 id="edit-{{.ID}}-title">{{.Name}}</h2>
    <label class="full">Name<input name="name" value="{{.Name}}" required pattern="[a-z0-9]([a-z0-9\-]{0,61}[a-z0-9])?" title="lowercase letters, digits and dashes" spellcheck="false"></label>
    <label class="full">Size limit (GB)<input name="size_gb" type="number" min="0.1" max="1000" step="0.1" value="{{printf "%g" (gb .SizeMB)}}" required></label>
    <p class="hint">Mounted at <code>{{.Path}}</code>. Neither change touches the data or needs a deploy. The limit is soft: tarmac warns from 90% full.</p>
    {{template "modal-actions" "Save"}}</form></dialog></td>{{end}}</tr>{{end}}</table>
{{else}}<p class="pad muted">No volumes: the filesystem resets on every deploy. Add one for uploads, SQLite files or anything else that should stay.</p>{{end}}
</div>{{if .CanEdit}}<dialog class="modal" id="add-volume" aria-labelledby="add-volume-title"><form class="form" method="post" action="{{$svc}}/volumes">
  <h2 id="add-volume-title">Add a volume</h2>
  <label class="full">Mount path<input name="path" required placeholder="/data" spellcheck="false" autocomplete="off"></label>
  <label class="grow">Name<input name="name" placeholder="{{.Svc.Name}}-data" pattern="[a-z0-9]([a-z0-9\-]{0,61}[a-z0-9])?" title="lowercase letters, digits and dashes" spellcheck="false" autocomplete="off"></label>
  <label class="grow">Size limit<select name="size_gb">{{range (list "1" "5" "10" "25" "50" "100")}}<option value="{{.}}"{{if eq . "5"}} selected{{end}}>{{.}} GB</option>{{end}}</select></label>
  <p class="hint">Mounted from the next deploy. Services with volumes run one replica, with a short outage on each deploy. The limit is soft: tarmac warns from 90% full.</p>
  {{template "modal-actions" "Add volume"}}</form></dialog>{{end}}{{end}}
{{if not .Svc.Engine}}{{if eq .Svc.Type "app"}}<div class="section-head"><h2 id="domains">Custom domains</h2>{{if .CanEdit}}<button type="button" data-modal="add-domain">Add domain</button>{{end}}</div>
<div class="card">{{if .Svc.Domains}}<table>{{range .Svc.Domains}}<tr><td><a href="https://{{.}}" target="_blank">{{.}}</a></td>
  {{if $.CanEdit}}<td class="end"><details class="menu row-menu"><summary class="kebab" aria-label="Actions">⋯</summary><div class="menu-body"><form method="post" action="{{$svc}}/domains/{{.}}/remove" onsubmit="return confirm('Remove ' + {{.}} + '?')"><button class="link bad">Remove</button></form></div></details></td>{{end}}</tr>{{end}}</table>
{{else}}<p class="pad muted">None besides {{with .Svc.URL}}<code>{{.}}</code>{{else}}its generated URL{{end}}.</p>{{end}}
</div>{{if .CanEdit}}<dialog class="modal" id="add-domain" aria-labelledby="add-domain-title"><form class="form" method="post" action="{{$svc}}/domains">
  <h2 id="add-domain-title">Add a domain</h2>
  <label>Hostname<input name="hostname" required placeholder="shop.localhost or www.example.com"></label>
  <p class="hint">Any <code>*.localhost</code> name works with no DNS setup; others need a DNS record pointing here. Served over HTTPS too.</p>
  {{template "modal-actions" "Add domain"}}</form></dialog>{{end}}{{end}}{{end}}
<div class="section-head"><h2 id="scaling">Scaling</h2>{{if .Svc.Sleeping}}<span class="badge">asleep</span>{{end}}</div>
{{$scales := or (eq .Svc.Type "app") (eq .Svc.Type "worker")}}{{$auto := gt .Svc.MaxReplicas 0}}
{{if not .CanEdit}}<div class="card rows scaling">
  {{if $scales}}<p class="row"><span class="what"><strong>Replicas</strong><span>{{or .Svc.Replicas 1}} running{{if $auto}}, autoscaling between {{or .Svc.MinReplicas 1}} and {{.Svc.MaxReplicas}} at {{or .Svc.TargetCPU 70}}% CPU{{if .Svc.TargetRPS}} or {{.Svc.TargetRPS}} requests/s{{end}}{{end}}.</span></span></p>{{end}}
  {{if eq .Svc.Type "app"}}<p class="row"><span class="what"><strong>Sleep when idle</strong><span>{{if .Svc.SleepAfter}}After {{sleepText .Svc.SleepAfter}} without requests.{{else}}Never.{{end}}</span></span></p>{{end}}
  <p class="row"><span class="what"><strong>Resources</strong><span>{{.Svc.LimitsText}}{{if not .Svc.Engine}}, for each replica{{end}}.</span></span></p>
</div>{{else}}
<div class="card rows scaling">
{{if $scales}}<form class="row" method="post" action="{{$svc}}/scale">
  <div class="what"><strong>Replicas</strong><span>{{if $auto}}Autoscaling sets them now: {{or .Svc.Replicas 1}} running, between {{or .Svc.MinReplicas 1}} and {{.Svc.MaxReplicas}}.{{else}}Containers running {{.Svc.Name}}, with requests spread across them. Changes apply at once{{if .Svc.Volumes}}; services with volumes run one{{end}}.{{end}}</span></div>
  <div class="how"><input name="replicas" type="number" min="1" max="10" value="{{or .Svc.Replicas 1}}" aria-label="Replicas" class="narrow"{{if or $auto (not $.CanEdit) .Svc.Volumes}} disabled{{end}}>{{if .CanEdit}}<button{{if or $auto .Svc.Volumes}} disabled{{end}}>Scale</button>{{end}}</div></form>
<form class="row stack" method="post" action="{{$svc}}/settings"><input type="hidden" name="section" value="scaling"><input type="hidden" name="autoscale_form" value="1">
  <div class="what"><strong>Autoscaling</strong><span>Adds replicas within a minute when they're busy; removes one at a time after five quiet minutes.</span></div>
  <div class="how wide">
    <label class="switch"><input type="checkbox" name="autoscale" value="1" role="switch"{{if $auto}} checked{{end}}{{if not $.CanEdit}} disabled{{end}}><span class="track" aria-hidden="true"></span>On</label>
    <fieldset class="autoscale-fields"{{if not $.CanEdit}} disabled{{end}}>
      <label>Min<input name="min_replicas" type="number" min="1" max="10" value="{{or .Svc.MinReplicas 1}}" class="narrow"></label>
      <label>Max<input name="max_replicas" type="number" min="1" max="10" value="{{or .Svc.MaxReplicas 3}}" class="narrow"></label>
      <label>CPU target<span class="unit"><input name="target_cpu" type="number" min="10" max="95" value="{{or .Svc.TargetCPU 70}}" class="narrow">%</span></label>
      {{if eq .Svc.Type "app"}}<label>Requests/s per replica<input name="target_rps" type="number" min="0" value="{{if .Svc.TargetRPS}}{{.Svc.TargetRPS}}{{end}}" placeholder="off" class="narrow"></label>{{end}}
    </fieldset>
    {{if .CanEdit}}<button>Save</button>{{end}}</div></form>
{{end}}
{{if eq .Svc.Type "app"}}<form class="row" method="post" action="{{$svc}}/settings"><input type="hidden" name="section" value="scaling">
  <div class="what"><strong>Sleep when idle</strong><span>{{if .Svc.SleepAfter}}Stops after {{sleepText .Svc.SleepAfter}} without requests; the next request wakes it, usually in under a second.{{else}}Off: it runs all the time. Sleeping saves resources for apps that are rarely used.{{end}}</span></div>
  <div class="how"><select name="sleep_after_s" aria-label="Sleep after"{{if not $.CanEdit}} disabled{{end}}>
    {{range (list "0" "300" "600" "1800" "3600")}}<option value="{{.}}"{{if eq . (printf "%d" $.Svc.SleepAfter)}} selected{{end}}>{{if eq . "0"}}Never{{else}}after {{sleepText (atoi .)}}{{end}}</option>{{end}}</select>{{if .CanEdit}}<button>Save</button>{{end}}</div></form>{{end}}
<form class="row stack" method="post" action="{{$svc}}/settings"><input type="hidden" name="section" value="scaling">
  <div class="what"><strong>Resources</strong><span>Now {{.Svc.LimitsText}}{{if not .Svc.Engine}}, for each replica{{end}}. Changes apply to running containers at once; empty is the default{{if .Svc.Engine}} (no limit){{end}}.</span></div>
  <div class="how wide"><fieldset class="autoscale-fields"{{if not $.CanEdit}} disabled{{end}}>
    <label>CPU<span class="unit"><input name="cpu_limit" type="number" step="0.1" min="0" max="16" value="{{if .Svc.CPULimit}}{{.Svc.CPULimit}}{{end}}" placeholder="{{if .Svc.Engine}}no limit{{else}}1{{end}}" class="narrow">vCPU</span></label>
    <label>Memory<span class="unit"><input name="memory_limit_mb" type="number" step="64" min="0" max="65536" value="{{if .Svc.MemoryLimitMB}}{{.Svc.MemoryLimitMB}}{{end}}" placeholder="{{if .Svc.Engine}}no limit{{else}}512{{end}}" class="narrow">MB</span></label></fieldset>
    {{if .CanEdit}}<button>Save</button>{{end}}</div></form>
</div>{{end}}
{{if or .Alerts .CanEdit}}<div class="section-head"><h2 id="alerts">Alerts</h2>{{if .CanEdit}}<button type="button" data-modal="add-alert">Add alert</button>{{end}}</div>
<div class="card">{{if .Alerts}}<table><tr><th>Rule</th><th>State</th><th>Last value</th><th>Changed</th>{{if .CanEdit}}<th></th>{{end}}</tr>
{{range .Alerts}}<tr><td><code>{{.Metric}} &gt; {{.Threshold}}</code> <span class="muted">{{.Unit}}, over {{.WindowMinutes}}m</span></td>
<td><span class="badge {{if eq .State "firing"}}failed{{else}}live{{end}}">{{.State}}</span></td>
<td class="muted">{{num .LastValue}}</td><td class="muted">{{ago .ChangedAt}}</td>
{{if $.CanEdit}}<td class="end"><details class="menu row-menu"><summary class="kebab" aria-label="Actions">⋯</summary><div class="menu-body"><form method="post" action="{{$svc}}/alerts/{{.ID}}/remove"><button class="link bad">Remove</button></form></div></details></td>{{end}}</tr>{{end}}
</table>{{else}}<p class="pad muted">No alerts.</p>{{end}}
</div>{{if .CanEdit}}<dialog class="modal" id="add-alert" aria-labelledby="add-alert-title"><form class="form" method="post" action="{{$svc}}/alerts">
  <h2 id="add-alert-title">Add an alert</h2>
  <label>When<select name="metric">{{if eq .Svc.Type "app"}}<option value="error_rate">5xx rate (%)</option><option value="latency_p95">p95 latency (ms)</option>{{end}}<option value="cpu">CPU (%)</option><option value="memory">memory (% of limit)</option></select></label>
  <label>is above<input name="threshold" type="number" step="any" min="0" required placeholder="5"></label>
  <label>for (minutes)<input name="window_minutes" type="number" min="1" max="60" value="5"></label>
  <label>Notify (optional)<input name="webhook_url" type="url" placeholder="https://hooks.slack.com/services/..."></label>
  <p class="hint">Changes also go to the workspace's <a href="/workspace#notifications">notification channels</a>.</p>
  {{template "modal-actions" "Add alert"}}</form></dialog>{{end}}{{end}}
{{if or (and .CanEdit (not .Svc.Engine)) .CanAdmin}}<h2 id="delete">Danger zone</h2>
<div class="card rows danger"><form class="row" method="post" action="{{$svc}}/delete" onsubmit="return confirm('Delete ' + {{.Svc.Name}} + '?{{if .Svc.Engine}} Its data and backups are deleted.{{else}} It stops serving, and its volumes are deleted.{{end}}')">
  <div class="what"><strong>Delete {{.Svc.Name}}</strong><span>{{if .Svc.Engine}}With its data and backups. Unlink it from every service first.{{else}}It stops serving; its volumes are deleted.{{end}}</span></div>
  <div class="how"><button class="danger">Delete service</button></div></form></div>{{end}}
</section>
<section class="tab" data-tab="output">
{{$here := printf "/p/%s/%s/%s" .Svc.Project .Svc.Environment .Svc.Name}}<h2 id="logs">Logs</h2>
<form class="filters logsearch" method="get" action="{{$here}}#logs">
  <input type="hidden" name="logs" value="1">
  <input type="search" name="q" placeholder="Search every deployment's output, e.g. error or a request ID" value="{{.LogQuery}}" aria-label="Search logs">
  <select name="since" aria-label="Since">
    {{$since := or .LogSince "1h"}}{{range $v := (list "15m" "1h" "6h" "1d" "7d")}}<option value="{{$v}}"{{if eq $v $since}} selected{{end}}>Last {{$v}}</option>{{end}}</select>
  <select name="stream" aria-label="Stream">
    <option value="">stdout + stderr</option><option{{if eq .LogStream "stdout"}} selected{{end}}>stdout</option><option{{if eq .LogStream "stderr"}} selected{{end}}>stderr</option></select>
  <button class="primary">Search</button>{{if .Searched}}<a class="button" href="{{$here}}#logs">Back to live</a>{{end}}</form>
{{if .Searched}}{{if .LogErr}}<p class="flash bad">{{.LogErr}}</p>{{else if .LogResults}}<pre class="log" data-order="newest" data-title="Search results · newest first">{{range .LogResults}}<span class="ln{{if eq .Stream "stderr"}} stderr{{end}}"><span class="ts">{{.TS.Format "Jan 02 15:04:05"}}</span><span class="src">{{with .Deployment}}{{.}}{{else}}{{.Container}}{{end}}</span><span class="msg">{{.Line}}</span></span>{{end}}</pre>
<p class="muted">Up to 200 lines from the last 7 days. Times are UTC.</p>
{{else}}<div class="card empty"><p class="muted">No lines match{{with .LogQuery}} “{{.}}”{{end}} in the last {{or .LogSince "1h"}}.</p></div>{{end}}
{{else if .Logs}}<pre class="log" data-log="service-logs:{{.Svc.ID}}" data-title="Live output · last 100 lines">{{.Logs}}</pre>
{{else}}<div class="card empty"><p class="muted">No output yet.</p></div>{{end}}
{{if .Requests}}<h2 id="requests">Network logs <span class="muted" style="font-weight:400">· latest requests</span></h2>
<div class="card scroll"><table><tr><th>Time (UTC)</th><th>Request</th><th>Status</th><th class="num">Duration</th><th>Host</th><th>Replica</th></tr>
{{range .Requests}}<tr><td class="muted"><code>{{slice .TS 11 19}}</code></td><td><span class="method">{{.Method}}</span> <code>{{.Path}}</code></td>
<td><span class="badge {{if ge .Status 500}}failed{{else if ge .Status 400}}building{{else}}live{{end}}">{{.Status}}</span></td>
<td class="muted num">{{printf "%.1f" .DurationMS}} ms</td><td class="muted">{{if .TLS}}https://{{end}}{{.Host}}</td><td class="muted"><code>{{.Upstream}}</code></td></tr>{{end}}
</table></div>{{end}}
{{if or .Svc.Live .Svc.Engine}}<div class="section-head"><h2 id="console">Terminal</h2>{{if .CanEdit}}<div class="head-actions">
  <button type="button" data-term-full hidden>Full screen</button><button type="button" class="primary" data-term-open>Open a shell</button></div>{{end}}</div>
{{if .CanEdit}}<div class="terminal" data-terminal="/v1/projects/{{.Svc.Project}}/environments/{{.Svc.Environment}}/services/{{.Svc.Name}}/terminal" hidden></div>{{end}}
<p class="muted">A shell inside {{.Svc.Name}}{{if not .Svc.Engine}}'s first replica{{end}}{{if .CanEdit}}{{else}} (needs developer access){{end}}. From your terminal: <code>tarmac shell -p {{.Svc.Project}} -e {{.Svc.Environment}} -s {{.Svc.Name}}</code></p>{{end}}
</section>
{{end}}`

const runHTML = `{{define "crumbs"}}<span class="sep">/</span><a href="/p/{{.Run.Project}}">{{.Run.Project}}</a><span class="sep">/</span><a href="/p/{{.Run.Project}}/{{.Run.Environment}}">{{.Run.Environment}}</a><span class="sep">/</span><a href="/p/{{.Run.Project}}/{{.Run.Environment}}/{{.Run.Service}}">{{.Run.Service}}</a><span class="sep">/</span><span>{{.Run.ID}}</span>{{end}}
{{define "content"}}
<h1>Run <code>{{.Run.ID}}</code> <span class="badge {{if eq .Run.Status "succeeded"}}live{{else if eq .Run.Status "running"}}building{{else}}failed{{end}}" data-run="{{.Run.ID}}" data-reload="1">{{.Run.Status}}</span></h1>
{{if .Run.Error}}<p class="err">{{.Run.Error}}</p>{{end}}
<div class="card"><dl>
  <dt>Job</dt><dd><a href="/p/{{.Run.Project}}/{{.Run.Environment}}/{{.Run.Service}}">{{.Run.Service}}</a></dd>
  <dt>Trigger</dt><dd>{{.Run.Trigger}}</dd>
  <dt>Deployment</dt><dd><a href="/p/{{.Run.Project}}/{{.Run.Environment}}/{{.Run.Service}}/{{.Run.DeploymentID}}"><code>{{.Run.DeploymentID}}</code></a></dd>
  <dt>Started</dt><dd>{{utc .Run.StartedAt}} · {{duration .Run.StartedAt .Run.FinishedAt}}</dd>
  {{with .Run.ExitCode}}<dt>Exit code</dt><dd>{{.}}</dd>{{end}}
</dl></div>
<h2>Output</h2>
<pre class="log" data-log="run-logs:{{.Run.ID}}" data-offset="{{len .Log}}" data-title="Run output">{{or .LogText "Starting..."}}</pre>
{{end}}`

const deploymentHTML = `{{define "crumbs"}}<span class="sep">/</span><a href="/p/{{.D.Project}}">{{.D.Project}}</a><span class="sep">/</span><a href="/p/{{.D.Project}}/{{.D.Environment}}">{{.D.Environment}}</a><span class="sep">/</span><a href="/p/{{.D.Project}}/{{.D.Environment}}/{{.D.Service}}">{{.D.Service}}</a><span class="sep">/</span><span>{{.D.ID}}</span>{{end}}
{{define "content"}}
<h1>Deployment <code>{{.D.ID}}</code> <span class="badge {{.D.Status}}" data-deployment="{{.D.ID}}" data-reload="1">{{.D.Status}}</span></h1>
<div class="actions">
  {{if and (eq .D.Status "awaiting_approval") .CanApprove}}<form method="post" action="/deployments/{{.D.ID}}/approve"><button class="primary">Approve and deploy</button></form>
  <form method="post" action="/deployments/{{.D.ID}}/reject"><button>Reject</button></form>{{end}}
  {{if inProgress .D.Status}}<form method="post" action="/deployments/{{.D.ID}}/cancel"><button>Cancel</button></form>{{end}}
  {{if and .D.HasSource .PromoteTo (eq .D.Status "live")}}<form method="post" action="/deployments/{{.D.ID}}/promote" class="actions" style="margin:0">
    <button>Promote to</button><select name="environment" aria-label="Environment">{{range .PromoteTo}}<option>{{.}}</option>{{end}}</select></form>{{end}}
  {{if eq .D.Status "live"}}<form method="post" action="/p/{{.D.Project}}/{{.D.Environment}}/{{.D.Service}}/redeploy"><button>Redeploy</button></form>{{end}}
  {{if and .D.Image .D.ConfigVars (not .D.ImagePruned) (ne .D.Status "live") (not (inProgress .D.Status))}}<form method="post" action="/deployments/{{.D.ID}}/rollback"><button class="primary">Roll back to this</button></form>{{end}}
</div>
{{if and .D.Error (ne .D.Error .D.Status)}}<p class="err">{{.D.Error}}</p>{{end}}
<div class="card"><dl>
  <dt>Service</dt><dd>{{.D.Service}} <span class="type">{{.D.ServiceType}}</span></dd>
  {{if and .D.URL (eq .D.Status "live")}}<dt>URL</dt><dd><a href="{{.D.URL}}" target="_blank">{{.D.URL}}</a></dd>{{end}}
  {{with .D.Git}}<dt>Commit</dt><dd><a href="{{.URL}}" target="_blank"><code>{{.Short}}</code></a> {{.Message}} <span class="muted">· {{.Repo}}{{if .PR}} #{{.PR}}{{else}} {{.Branch}}{{end}}{{with .Author}} · {{.}}{{end}}</span></dd>{{end}}
  <dt>Trigger</dt><dd>{{.D.Trigger}}{{if .D.RollbackOf}} of <a href="/p/{{.D.Project}}/{{.D.Environment}}/{{.D.Service}}/{{.D.RollbackOf}}">{{.D.RollbackOf}}</a>{{end}}{{if .D.PromotedFrom}} from <a href="/deployments/{{.D.PromotedFrom}}">{{.D.PromotedFrom}}</a>{{end}}{{with .D.ApprovedAt}} · approved {{ago .}}{{end}}{{if .D.Reason}} <span class="muted">· {{.D.Reason}}</span>{{end}}</dd>
  <dt>Started</dt><dd>{{ago .D.CreatedAt}}</dd>
  {{if .D.Image}}<dt>Image</dt><dd><code>{{.D.Image}}</code></dd>{{end}}
</dl></div>
<div class="section-head"><h2>Configuration</h2><span class="muted">what this deployment ran with</span></div>
<div class="card cfg">
  <div class="cfg-row"><span class="cfg-k">Start command</span><span class="cfg-v">{{with .D.StartCmd}}<code>{{.}}</code>{{else}}<span class="muted">the image's own</span>{{end}}</span></div>
  {{with .D.PreDeploy}}<div class="cfg-row"><span class="cfg-k">Pre-deploy</span><span class="cfg-v"><code>{{.}}</code></span></div>{{end}}
  <div class="cfg-row"><span class="cfg-k">Variables{{with .D.ConfigVars}} <span class="count">{{len .}}</span>{{end}}</span>
    <span class="cfg-v">{{with .D.ConfigVars}}<ul class="varnames">{{range .}}<li>{{.}}</li>{{end}}</ul>{{else}}<span class="muted">not resolved yet</span>{{end}}</span></div>
  <p class="cfg-foot">Values are kept sealed with the deployment. Rolling back restores this image with exactly this configuration.</p>
</div>
<h2 id="logs">Logs</h2>
{{if .HasBuild}}<pre class="log" data-log="deploy-logs:{{.D.ID}}" data-offset="{{len .Log}}" data-title="Build" data-split-to="deploy-log"{{if .DeployLog}} data-split-done="1"{{end}}>{{or .BuildLog "Waiting to start..."}}</pre>
<pre class="log" id="deploy-log" data-title="Deploy" data-empty="Starts once the build is done."{{if inProgress .D.Status}} data-live-part="1"{{end}}>{{.DeployLog}}</pre>
{{else}}<pre class="log" data-log="deploy-logs:{{.D.ID}}" data-offset="{{len .Log}}" data-title="Deploy">{{or .DeployLog "Waiting to start..."}}</pre>{{end}}
{{if .Runtime}}<h2>Runtime logs</h2><pre class="log" data-title="Runtime output">{{.Runtime}}</pre>{{end}}
{{end}}`

// lookups runs a page's independent lookups at once. Each fills its own map, merged
// into the page's data once all are done, so none of them writes to it concurrently.
type lookups struct {
	wg      sync.WaitGroup
	mu      sync.Mutex
	results []map[string]any
}

func (l *lookups) Go(fn func(d map[string]any)) {
	d := map[string]any{}
	l.mu.Lock()
	l.results = append(l.results, d)
	l.mu.Unlock()
	l.wg.Go(func() { fn(d) })
}

// Wait waits for every lookup and adds what they found to data.
func (l *lookups) Wait(data map[string]any) {
	l.wg.Wait()
	for _, d := range l.results {
		maps.Copy(data, d)
	}
}
