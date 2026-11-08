// A service's page. What it shows depends on the service: a database, cache, queue or
// bucket gets backups, point-in-time restore and its engine's stats; an app, worker or
// job gets deployments, variables and runs; every service gets logs, metrics and alerts.
// Lookups that leave this machine (the database's container, the nodes, ClickHouse,
// GitHub) run at once, through lookups (dashboard.go).

package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tarmac/api/engines"
)

// pageService shows a service, at /p/{project}/{env}/{service}.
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
		"Topics": "service:" + svc.ID + " service-logs:" + svc.ID, "SvcPath": "/p/" + svc.Project + "/" + svc.Environment + "/" + svc.Name}
	if svc.Latest != nil && svc.Latest.Status == statusFailed { // where an app's failure is explained
		data["FaultLog"] = deploymentURL(*svc.Latest)
	}
	s.servicePageNeighbours(r, svc, data)
	// What the page shows from the database's container, the nodes, ClickHouse and GitHub
	// is fetched at once: each lookup is a round trip, often to another machine.
	var look lookups
	logsFrom := svc.Container
	if svc.engineBacked() {
		err = s.servicePageEngine(r, svc, data, &look)
	} else {
		logsFrom, err = s.servicePageCode(r, svc, data)
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	s.servicePageTelemetry(r, svc, logsFrom, data, &look)
	data["DeploySrc"] = r.URL.Query().Get("src") // the deploy modal's source, e.g. after an error
	s.servicePageGitHub(r, svc, data, &look)
	s.servicePageLogSearch(r, svc, data)
	if token := r.URL.Query().Get("console"); token != "" {
		if out, ok := s.consoleOut.LoadAndDelete(token); ok {
			data["Console"] = out
		}
	}
	look.Wait(data)
	s.render(w, r, servicePage, data)
}

// servicePageNeighbours adds its project's environments, and the ones that have a service of the same name, so switching
// environment in the header lands on this service there. Failed lookups leave them out.
func (s *server) servicePageNeighbours(r *http.Request, svc Service, data map[string]any) {
	p, err := s.getProject(r.Context(), svc.Project)
	if err != nil {
		return
	}
	data["Environments"] = p.Environments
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

// servicePageEngine adds what an engine-backed service's page shows: backups,
// point-in-time restore, how to connect, newer major versions, data left by upgrades,
// and the engine's own stats. It fails only when backups can't be listed, before
// starting any lookup.
func (s *server) servicePageEngine(r *http.Request, svc Service, data map[string]any, look *lookups) error {
	data["Refresh"] = svc.Status == svcProvisioning
	if ops, err := s.listOps(r.Context(), svc.ID, 30); err == nil {
		data["Ops"] = ops
		if len(ops) > 0 {
			data["LatestOp"] = ops[0]
			if ops[0].Status == opFailed {
				data["FaultLog"] = opURL(ops[0])
			}
		}
	}
	if err := s.servicePageBackups(r, svc, data); err != nil {
		return err
	}
	if e, ok := engines.Get(svc.Engine); ok {
		data["MaskedURL"] = maskPassword(svc.ConnURL, svc.Credentials[engines.PasswordKey(e)])
	}
	s.servicePagePITR(r, svc, data, look)
	if uses, err := s.usesOf(r.Context(), svc); err == nil {
		data["Uses"] = uses
	}
	if envVars, err := s.variables(r.Context(), scopeEnvironment, svc.env.ID); err == nil {
		var values map[string]string
		if canReadValues(r) {
			values = engineEnv(svc)
		}
		data["Vars"], data["ShowValues"] = engineVars(svc.Name, engineKeys(svc), values, envVars), values != nil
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
		data["EngineName"] = e.Name()
	}
	data["Majors"] = newerMajors(svc)
	look.Go(func(d map[string]any) { d["OldData"] = oldDataVolumes(r.Context(), svc) })
	s.servicePageKV(r, svc, data, look)
	s.servicePageSQLStats(r, svc, look)
	return nil
}

// servicePageBackups adds the service's backups when its engine can take them, and
// refreshes the page while one is running.
func (s *server) servicePageBackups(r *http.Request, svc Service, data map[string]any) error {
	if _, err := backuper(svc); err != nil {
		return nil
	}
	backups, err := s.listBackups(r.Context(), svc.ID)
	if err != nil {
		return err
	}
	data["Backups"], data["CanBackup"] = backups, true
	for _, b := range backups {
		if b.Status == backupRunning {
			data["Refresh"] = true
		}
	}
	return nil
}

// servicePagePITR adds point-in-time restore when the engine offers it and, when it's
// on, starts looking up how far back it reaches.
func (s *server) servicePagePITR(r *http.Request, svc Service, data map[string]any, look *lookups) {
	if _, ok := pointInTime(svc); !ok {
		return
	}
	data["CanPITR"] = true
	if !svc.PITR {
		return
	}
	look.Go(func(d map[string]any) {
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		if st, err := s.pitrStatus(ctx, svc); err == nil {
			d["PITR"] = st
		} else {
			d["PITRErr"] = lookupErr(err, "how far back it can restore")
		}
	})
	data["RestoreDefault"] = time.Now().UTC().Add(-10 * time.Minute).Format("2006-01-02T15:04")
}

// servicePageKV starts the lookups for a ready cache with a command line: its stats
// and, for developers, a page of keys matching ?match= from ?cursor= and the value of
// ?key=. They share a 5-second deadline.
func (s *server) servicePageKV(r *http.Request, svc Service, data map[string]any, look *lookups) {
	e, ok := engines.Get(svc.Engine)
	if !ok || e.Category() != "cache" || svc.Status != svcReady {
		return
	}
	if _, ok := e.(engines.CommandLine); !ok {
		return
	}
	ctx := look.Timeout(r.Context(), 5*time.Second)
	look.Go(func(d map[string]any) {
		if st, err := s.keyValueStats(ctx, svc); err == nil {
			d["KV"] = st
		} else {
			d["KVErr"] = lookupErr(err, "its stats")
		}
	})
	data["KVEngine"] = true
	if need(r.Context(), roleDeveloper) != nil { // keys and values are data
		return
	}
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
				d["FormErr"] = lookupErr(err, "that key")
			}
		})
	}
}

// servicePageSQLStats starts the lookups for a ready MySQL or Postgres database's
// stats, and Postgres's extensions, each with an 8-second deadline.
func (s *server) servicePageSQLStats(r *http.Request, svc Service, look *lookups) {
	if svc.Engine == "mysql" && svc.Status == svcReady {
		look.Go(func(d map[string]any) {
			ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			defer cancel()
			if st, err := s.mysqlStats(ctx, svc); err == nil {
				d["MY"] = st
			} else {
				d["MYErr"] = lookupErr(err, "its stats")
			}
		})
	}
	if svc.Engine == "postgres" && svc.Status == svcReady {
		ctx := look.Timeout(r.Context(), 8*time.Second)
		look.Go(func(d map[string]any) {
			if st, err := s.postgresStats(ctx, svc); err == nil {
				d["PG"] = st
			} else {
				d["PGErr"] = lookupErr(err, "its stats")
			}
		})
		look.Go(func(d map[string]any) {
			if exts, err := s.postgresExtensions(ctx, svc); err == nil {
				d["Extensions"] = exts
			}
		})
	}
}

// servicePageCode adds what an app, worker or job's page shows: its deployments,
// variables and, for a job, its runs. It returns the container whose logs the page
// shows: the live deployment's, or none.
func (s *server) servicePageCode(r *http.Request, svc Service, data map[string]any) (logsFrom string, err error) {
	deps, err := s.listDeployments(r.Context(), svc.ID, 20)
	if err != nil {
		return "", err
	}
	data["Deployments"] = deps
	if err := s.servicePageVariables(r, svc, data); err != nil {
		return "", err
	}
	data["Refresh"] = svc.Latest != nil && inProgress(svc.Latest.Status)
	if svc.Type == typeCron {
		runs, err := s.listRuns(r.Context(), svc.ID, 20)
		if err != nil {
			return "", err
		}
		data["Runs"] = runs
		for _, run := range runs {
			if run.Status == runRunning {
				data["Refresh"] = true
			}
		}
	}
	if svc.Live != nil {
		return svc.Live.Container, nil
	}
	return "", nil
}

// servicePageVariables adds the variables svc gets, with their values for developers
// and above, except secret ones: its own (OwnVars), all of them (Env), and those it gets
// from elsewhere (Inherited).
func (s *server) servicePageVariables(r *http.Request, svc Service, data map[string]any) error {
	env, err := s.serviceEnv(r.Context(), svc)
	if err != nil {
		return err
	}
	own, err := s.variables(r.Context(), scopeService, svc.ID)
	if err != nil {
		return err
	}
	secret, err := s.secretVariables(r.Context(), scopeService, svc.ID)
	if err != nil {
		return err
	}
	show := canReadValues(r)
	for i := range hideSecrets(env) {
		if !show {
			env[i].Value, env[i].Raw = "", ""
		}
	}
	data["Env"], data["OwnVars"], data["ShowValues"] = env, visibleVars(own, secret, show), show
	var inherited []EnvVar // what it gets from elsewhere: shared, environment, links, platform
	for _, v := range env {
		if v.Source != "service" {
			inherited = append(inherited, v)
		}
	}
	data["Inherited"] = inherited
	return nil
}

// servicePageTelemetry starts the lookups for the latest lines of logsFrom's output
// (none when empty), metrics over ?range=, how much disk a database's data takes, an
// app's latest requests, and the alert rules. Metrics and network logs come from
// ClickHouse; the page works without them.
func (s *server) servicePageTelemetry(r *http.Request, svc Service, logsFrom string, data map[string]any, look *lookups) {
	if logsFrom != "" {
		look.Go(func(d map[string]any) {
			var out bytes.Buffer
			if runner.Logs(r.Context(), logsFrom, 100, false, &out) == nil { // not "no such container"
				d["Logs"] = terminalText(strings.TrimSpace(out.String()))
			}
		})
	}
	rng := metricRangeFor(r.URL.Query().Get("range"))
	data["Range"], data["Ranges"] = rng, metricRanges
	look.Go(func(d map[string]any) {
		if points, err := s.metricSeries(r.Context(), svc.ID, rng.Span, rng.Step); err == nil {
			d["Tiles"] = metricTiles(svc.Type == typeApp, points, rng)
		}
	})
	servicePageDisk(r, svc, look)
	if svc.Type == typeApp {
		look.Go(func(d map[string]any) {
			if reqs, err := s.requestLogs(r.Context(), svc.ID, "", 25); err == nil {
				d["Requests"] = reqs
			}
		})
	}
	look.Go(func(d map[string]any) {
		if rules, err := s.alertRules(r.Context(), svc.ID); err == nil {
			maskAlertHooks(r.Context(), rules)
			d["Alerts"] = rules
		}
	})
}

// servicePageDisk starts measuring how much of the disk an engine-backed service's data
// takes, in its container, within 3 seconds.
func servicePageDisk(r *http.Request, svc Service, look *lookups) {
	if !svc.engineBacked() || svc.Container == "" {
		return
	}
	e, ok := engines.Get(svc.Engine)
	if !ok {
		return
	}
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

// servicePageGitHub adds whether svc can be linked to a GitHub repository and, while it
// isn't, starts listing the workspace's repositories as suggestions.
func (s *server) servicePageGitHub(r *http.Request, svc Service, data map[string]any, look *lookups) {
	if s.github == nil || !runsCode(svc.Type) {
		return
	}
	data["GitHub"] = true
	ins, err := s.installations(r.Context(), svc.env.project.WorkspaceID)
	if err != nil || len(ins) == 0 {
		return
	}
	data["CanLink"] = true
	if svc.Repo == nil { // suggestions only: don't hold the page up if GitHub is slow
		look.Go(func(d map[string]any) {
			ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
			defer cancel()
			d["Repos"], _ = s.workspaceRepos(ctx, svc.env.project.WorkspaceID)
		})
	}
}

// servicePageLogSearch searches svc's logs in ClickHouse when the page asks to:
// ?logs=1&q=...&since=6h&stream=stderr. It runs while the lookups do.
func (s *server) servicePageLogSearch(r *http.Request, svc Service, data map[string]any) {
	if r.URL.Query().Get("logs") == "" {
		return
	}
	q, err := parseLogQuery(r)
	if err == nil {
		var next time.Time
		data["LogResults"], next, err = s.searchLogs(r.Context(), []Service{svc}, q)
		data["LogMore"] = !next.IsZero()
	}
	data["LogQuery"], data["LogSince"], data["LogStream"], data["Searched"] = q.Text, r.URL.Query().Get("since"), q.Stream, true
	if err != nil {
		data["LogErr"] = userMessage(logsErr(err))
	}
}

// lookupErr is a failed lookup for the service page, as a user may see it: an API
// error's own message, otherwise (the database didn't answer, or something on tarmac's
// side failed) a plain note that what couldn't be loaded, with the error logged.
func lookupErr(err error, what string) string {
	var ae *apiError
	if errors.As(err, &ae) || errors.Is(err, errNotFound) {
		return userMessage(err)
	}
	slog.Warn("a service page lookup failed", "what", what, "err", err)
	return "Couldn't load " + what + " right now; try again in a moment."
}
