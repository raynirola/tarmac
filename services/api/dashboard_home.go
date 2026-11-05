package main

// The projects page: how the workspace is doing over the last day (traffic, errors,
// deploys, what needs attention), each project's health and latest deploy, and the
// newest deployments anywhere.

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type homeProject struct {
	Project          Project
	URL, URLLabel    string // the default environment's first live app
	State, StateMsg  string // ok, busy, bad or none, and why
	Requests, Errors int    // over the last 24 hours
	RequestsText     string
	ErrorText        string
	ErrorsBad        bool
	Trend            template.HTML
	Last             *Deployment   // the newest deployment of any of its services
	Icon             template.HTML // its main service's: the public app, else any
	series           []float64
}

func (s *server) pageHome(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projects, err := s.listProjects(ctx)
	if err != nil {
		pageErr(w, err)
		return
	}
	rows := make([]homeProject, len(projects))
	owner := map[string]int{} // service ID → its project's row
	svcIcons := map[string]template.HTML{}
	failing := 0
	for i, p := range projects {
		row := homeProject{Project: p, State: "none", StateMsg: "No services yet", series: make([]float64, 24)}
		var total, running, bad, busy int
		for _, e := range p.Environments {
			svcs, err := s.describeAll(ctx, e)
			if err != nil {
				pageErr(w, err)
				return
			}
			for _, svc := range svcs {
				svcIcons[svc.ID] = serviceIcon(svc)
				if row.Icon == "" || (e.IsDefault && svc.Type == typeApp && svc.URL != "" && svc.Live != nil && row.URL == "") {
					row.Icon = serviceIcon(svc)
				}
				total++
				if svc.Live != nil || svc.Status == svcReady {
					running++
				}
				owner[svc.ID] = i
				switch {
				case svc.Status == svcFailed:
					bad++
				case inProgress(svc.Status) || svc.Status == svcProvisioning:
					busy++
				}
				if row.URL == "" && e.IsDefault && svc.URL != "" && svc.Live != nil {
					row.URL = svc.URL
					row.URLLabel = strings.TrimPrefix(strings.TrimPrefix(svc.URL, "https://"), "http://")
				}
				if l := svc.Latest; l != nil && (row.Last == nil || l.CreatedAt.After(row.Last.CreatedAt)) {
					row.Last = l
				}
			}
		}
		switch {
		case bad > 0:
			row.State, row.StateMsg = "bad", fmt.Sprintf("%d failing", bad)
		case busy > 0:
			row.State, row.StateMsg = "busy", fmt.Sprintf("%d in progress", busy)
		case total > 0 && running == total:
			row.State, row.StateMsg = "ok", fmt.Sprintf("%d running", total)
		case total > 0:
			row.State, row.StateMsg = "ok", fmt.Sprintf("%d of %d running", running, total)
		}
		failing += bad
		rows[i] = row
	}

	// Traffic by hour over the last 24 hours, from the edge router's access logs.
	from := time.Now().UTC().Truncate(time.Hour).Add(-23 * time.Hour)
	points := make([]MetricPoint, 24)
	for i := range points {
		points[i].T = from.Add(time.Duration(i) * time.Hour).Unix()
	}
	all := make([]float64, 24)
	var requests, errors int
	trafficErr := s.chQuery(ctx, `SELECT service_id s, toUnixTimestamp(toStartOfHour(ts)) t, count() n, countIf(status >= 500) e
		FROM access_logs WHERE ts >= fromUnixTimestamp({from:UInt32}) GROUP BY s, t`,
		map[string]string{"from": strconv.FormatInt(from.Unix(), 10)}, func(line []byte) error {
			var v struct {
				S    string
				T    int64
				N, E int
			}
			if err := json.Unmarshal(line, &v); err != nil {
				return err
			}
			i, ok := owner[v.S]
			slot := int((v.T - from.Unix()) / 3600)
			if !ok || slot < 0 || slot > 23 {
				return nil // another workspace's service, or a partial hour
			}
			rows[i].series[slot] += float64(v.N)
			rows[i].Requests += v.N
			rows[i].Errors += v.E
			all[slot] += float64(v.N)
			requests, errors = requests+v.N, errors+v.E
			return nil
		})
	perHour := func(v float64) string { return compact(int(v)) + " requests" }
	for i := range rows {
		row := &rows[i]
		row.RequestsText, row.ErrorText = "–", "–"
		if trafficErr == nil {
			row.RequestsText, row.ErrorText = compact(row.Requests), percent(row.Errors, row.Requests)
			row.ErrorsBad = row.Errors > 0
			row.Trend = chart(chartSpec{Label: "Requests", Over: "the last 24 hours", Static: true}, points, row.series, perHour) // the card is the link
		}
	}

	var deploys, failedDeploys, awaiting int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE d.created_at > now() - interval '24 hours'),
			count(*) FILTER (WHERE d.created_at > now() - interval '24 hours' AND d.status = $2),
			count(*) FILTER (WHERE d.status = $3)`+deploymentFrom+` WHERE p.workspace_id = $1`,
		wsFrom(ctx), statusFailed, statusAwaiting).Scan(&deploys, &failedDeploys, &awaiting); err != nil {
		pageErr(w, err)
		return
	}
	recent, err := s.collectDeployments(s.db.Query(ctx,
		`SELECT `+deploymentCols+deploymentFrom+` WHERE p.workspace_id = $1 ORDER BY d.created_at DESC LIMIT 8`, wsFrom(ctx)))
	if err != nil {
		pageErr(w, err)
		return
	}
	var topics []string
	for _, d := range recent {
		topics = append(topics, "deployment:"+d.ID)
	}

	data := map[string]any{"Title": "Projects", "Rows": rows, "Recent": recent, "Icons": svcIcons, "Topics": strings.Join(topics, " "),
		"Deploys": deploys, "FailedDeploys": failedDeploys, "Failing": failing, "Awaiting": awaiting, "Attention": failing + awaiting,
		"Requests": "–", "ErrorRate": "–", "Errors": 0}
	if trafficErr == nil {
		data["Requests"], data["ErrorRate"], data["Errors"] = compact(requests), percent(errors, requests), errors
		data["Trend"] = sparkline("Requests", "the last 24 hours", points, all, perHour)
	}
	data["Checks"], data["Healthy"] = s.health(ctx)
	s.render(w, r, homePage, data)
}

// compact writes 1234 as 1.2k and 1234567 as 1.2M.
func compact(n int) string {
	switch {
	case n >= 1_000_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e6), ".0") + "M"
	case n >= 1000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e3), ".0") + "k"
	}
	return strconv.Itoa(n)
}

func percent(part, whole int) string {
	if whole == 0 {
		return "0%"
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(part)*100/float64(whole)), ".0") + "%"
}

const homeHTML = `{{define "content"}}
<div class="section-head"><h1>Projects{{if not .Healthy}} <span class="badge failed">platform degraded</span>{{end}}</h1>
  <div class="head-actions">{{if .Rows}}<div class="seg" role="group" aria-label="View">
    <button type="button" data-view="grid" aria-pressed="true" title="Grid"><svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true"><rect x="2" y="2" width="5" height="5" rx="1"/><rect x="9" y="2" width="5" height="5" rx="1"/><rect x="2" y="9" width="5" height="5" rx="1"/><rect x="9" y="9" width="5" height="5" rx="1"/></svg></button>
    <button type="button" data-view="list" aria-pressed="false" title="List"><svg width="16" height="16" viewBox="0 0 16 16" aria-hidden="true"><rect x="2" y="3" width="12" height="2" rx="1"/><rect x="2" y="7" width="12" height="2" rx="1"/><rect x="2" y="11" width="12" height="2" rx="1"/></svg></button></div>{{end}}
  {{if .CanEdit}}<button type="button" class="primary" data-modal="new-project">New project</button>{{end}}</div></div>
{{if .Rows}}
<div class="tiles stats">
  <div class="tile"><div class="label">Requests · 24h</div><div class="value">{{.Requests}}</div>{{.Trend}}</div>
  <div class="tile"><div class="label">Error rate · 24h</div><div class="value{{if .Errors}} bad{{end}}">{{.ErrorRate}}</div><div class="sub">{{.Errors}} server errors (5xx)</div></div>
  <div class="tile"><div class="label">Deploys · 24h</div><div class="value">{{.Deploys}}</div><div class="sub{{if .FailedDeploys}} bad{{end}}">{{if .FailedDeploys}}{{.FailedDeploys}} failed{{else}}none failed{{end}}</div></div>
  <div class="tile"><div class="label">Needs attention</div><div class="value{{if .Attention}} bad{{end}}">{{.Attention}}</div>
    <div class="sub">{{if .Attention}}{{.Failing}} failing · {{.Awaiting}} awaiting approval{{else}}All clear{{end}}</div></div>
</div>
<div class="pgrid">
<div class="pgrid-head" aria-hidden="true"><span>Project</span><span>Requests · 24h</span><span></span></div>
{{range .Rows}}<div class="pcard">
  <div class="pcard-head">{{with .Icon}}{{.}}{{else}}<span class="svc-icon blank"></span>{{end}}
    <div class="pcard-title"><a class="pcard-name" href="/p/{{.Project.Name}}">{{.Project.Name}}</a>
      <span class="pcard-sub"><span class="dot {{.State}}" aria-hidden="true"></span>{{.StateMsg}}{{with .URLLabel}} · {{.}}{{end}}</span></div>
    {{if .URL}}<a class="pcard-open" href="{{.URL}}" target="_blank" rel="noopener" title="Open {{.URLLabel}}" aria-label="Open {{.URLLabel}}"><svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" aria-hidden="true"><path d="M6 3H3.5A.5.5 0 0 0 3 3.5v9a.5.5 0 0 0 .5.5h9a.5.5 0 0 0 .5-.5V10M9 3h4v4M13 3 7.5 8.5"/></svg></a>{{end}}</div>
  <div class="pcard-trend">{{.Trend}}</div>
  <div class="pcard-stats"><span><strong>{{.RequestsText}}</strong> requests</span><span{{if .ErrorsBad}} class="bad"{{end}}><strong>{{.ErrorText}}</strong> errors</span>
    <span class="pcard-when">{{with .Last}}{{if eq .Status "failed"}}<span class="dot bad" aria-hidden="true"></span>deploy failed {{else}}deployed {{end}}{{ago .CreatedAt}}{{else}}not deployed{{end}}</span></div>
</div>{{end}}</div>
<script>{ // grid or list, remembered in this browser
  const grid = document.querySelector(".pgrid"), buttons = document.querySelectorAll("[data-view]");
  const set = (view) => {
    grid.classList.toggle("list", view === "list");
    for (const b of buttons) b.setAttribute("aria-pressed", b.dataset.view === view);
    try { localStorage.setItem("tarmac:projects-view", view); } catch {}
  };
  let saved = "grid";
  try { saved = localStorage.getItem("tarmac:projects-view") || "grid"; } catch {}
  set(saved);
  for (const b of buttons) b.addEventListener("click", () => set(b.dataset.view));
}</script>
{{with .Recent}}<h2>Recent deployments</h2>
<div class="card"><table class="recent">{{range .}}<tr>
  <td><span class="badge {{.Status}}" data-deployment="{{.ID}}">{{.Status}}</span></td>
  <td><a class="svc-name" href="/p/{{.Project}}/{{.Environment}}/{{.Service}}/{{.ID}}">{{index $.Icons .ServiceID}}<span>{{.Project}} <span class="muted">/</span> {{.Environment}} <span class="muted">/</span> <strong>{{.Service}}</strong></span></a></td>
  <td class="what muted">{{with .Git}}<code>{{.Short}}</code> {{.Message}}{{else}}{{.Trigger}}{{end}}</td>
  <td class="muted num">{{ago .CreatedAt}}</td></tr>{{end}}
</table></div>{{end}}
{{else}}
<div class="card empty">
  <p><strong>No projects yet.</strong> Create one with New project, then add an app and deploy it from GitHub, a Git repository, an image or the CLI.</p>
  <p class="muted">Or, from any app folder: <code>tarmac deploy</code></p>
</div>
{{end}}
{{if .CanEdit}}<dialog class="modal" id="new-project" aria-labelledby="new-project-title"><form class="form" method="post" action="/projects">
  <h2 id="new-project-title">New project</h2>
  <label>Name<input name="name" required autocomplete="off" placeholder="shop" pattern="[a-z0-9]([a-z0-9\-]{0,38}[a-z0-9])?" title="lowercase letters, digits and dashes"></label>
  <label>First environment<input name="environment" placeholder="production" pattern="[a-z0-9]([a-z0-9\-]{0,38}[a-z0-9])?" title="lowercase letters, digits and dashes"></label>
  <p class="hint">Each environment has its own services, variables and private network.</p>
  {{template "modal-actions" "Create project"}}</form></dialog>{{end}}
{{if not .Healthy}}<h2>Platform checks</h2><div class="card"><table>{{range $k, $v := .Checks}}<tr><td>{{$k}}</td><td class="wrap">{{$v}}</td></tr>{{end}}</table></div>{{end}}
{{end}}`
