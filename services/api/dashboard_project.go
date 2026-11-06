// The project and environment pages: a project's environments, shared variables,
// approvals and 24-hour totals; an environment's services, variables and volumes.

package main

import (
	"net/http"
	"time"
)

// projectEnvRow is an environment on its project's page, with how many of its
// services there are and how many are running.
type projectEnvRow struct {
	Env            Environment
	Services, Live int
}

// pageProject shows a project: its environments, shared variables, deployments
// awaiting approval and how it did over the last day.
func (s *server) pageProject(w http.ResponseWriter, r *http.Request) {
	p, err := s.pathProject(r)
	if err != nil {
		pageErr(w, err)
		return
	}
	var envs []projectEnvRow
	var all []Service // for the metrics
	protected := false
	for _, e := range p.Environments {
		svcs, err := s.describeAll(r.Context(), e)
		if err != nil {
			pageErr(w, err)
			return
		}
		all = append(all, svcs...)
		row := projectEnvRow{Env: e, Services: len(svcs)}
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

// pageEnvironment shows an environment: its services, variables, volumes and the
// deployments in it awaiting approval.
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
	vols, err := s.envVolumes(r.Context(), e.ID, svcs)
	if err != nil {
		pageErr(w, err)
		return
	}
	s.render(w, r, envPage, map[string]any{
		"Title": p.Name + " · " + e.Name, "Refresh": refresh, "Topics": "environment:" + e.ID, "Project": p, "Env": e, "Services": svcs,
		"EnvVars": visibleVars(envVars, false), "Approvals": approvals,
		"Engines": engineChoices(), "Apps": codeServiceNames(svcs), "Volumes": vols,
	})
}

// codeServiceNames lists the services among svcs that run code (apps, workers and
// jobs), for linking a new database to one.
func codeServiceNames(svcs []Service) []string {
	var apps []string
	for _, svc := range svcs {
		if runsCode(svc.Type) {
			apps = append(apps, svc.Name)
		}
	}
	return apps
}
