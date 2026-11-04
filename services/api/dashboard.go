package main

import (
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"time"
)

func (s *server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	projects, err := s.listProjects(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	checks, healthy := s.health(r.Context())
	refresh := false
	for _, p := range projects {
		if l := p.Latest(); l != nil && inProgress(l.Status) {
			refresh = true
		}
	}
	render(w, homePage, map[string]any{
		"Title": "Apps", "Refresh": refresh, "Projects": projects, "Healthy": healthy, "Checks": checks,
	})
}

func (s *server) handleAppPage(w http.ResponseWriter, r *http.Request) {
	p, err := s.getProject(r.Context(), r.PathValue("name"), 20)
	if errors.Is(err, errNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	logs := ""
	if p.Live != nil {
		logs, _ = dockerOutput(r.Context(), "logs", "--tail", "100", p.Live.Container)
	}
	l := p.Latest()
	render(w, appPage, map[string]any{
		"Title": p.Name, "Refresh": l != nil && inProgress(l.Status), "Project": p, "Logs": logs,
	})
}

func (s *server) handleDeploymentPage(w http.ResponseWriter, r *http.Request) {
	d, err := s.getDeployment(r.Context(), r.PathValue("id"))
	if errors.Is(err, errNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	log, err := readFrom(s.logPath(d.ID), 0)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	render(w, deploymentPage, map[string]any{
		"Title": d.Project + " · " + d.ID, "Refresh": inProgress(d.Status), "D": d, "Log": string(log),
	})
}

func render(w http.ResponseWriter, t *template.Template, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.ExecuteTemplate(w, "layout", data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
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
	return template.Must(template.New("").Funcs(template.FuncMap{"ago": ago}).Parse(layoutHTML + content))
}

var (
	homePage       = page(homeHTML)
	appPage        = page(appHTML)
	deploymentPage = page(deploymentHTML)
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
          --busy: #a16207; --busy-bg: #fef9c3; --link: #4338ca; }
  @media (prefers-color-scheme: dark) {
    :root { --bg: #09090b; --fg: #f4f4f5; --muted: #a1a1aa; --line: #27272a; --card: #18181b;
            --ok: #4ade80; --ok-bg: #052e16; --bad: #f87171; --bad-bg: #450a0a;
            --busy: #facc15; --busy-bg: #422006; --link: #a5b4fc; }
  }
  * { box-sizing: border-box; }
  body { margin: 0; background: var(--bg); color: var(--fg); font: 15px/1.5 system-ui, -apple-system, sans-serif; }
  header { border-bottom: 1px solid var(--line); background: var(--card); }
  header div, main { max-width: 64rem; margin: 0 auto; padding: 0 1rem; }
  header div { display: flex; align-items: center; justify-content: space-between; height: 3.25rem; }
  .brand { font-weight: 700; color: var(--fg); text-decoration: none; letter-spacing: -.01em; }
  main { padding-top: 1.5rem; padding-bottom: 3rem; }
  h1 { font-size: 1.5rem; margin: 0 0 1rem; display: flex; gap: .6rem; align-items: center; flex-wrap: wrap; }
  h2 { font-size: 1rem; margin: 2rem 0 .6rem; }
  a { color: var(--link); }
  .card { background: var(--card); border: 1px solid var(--line); border-radius: 10px; overflow-x: auto; }
  table { border-collapse: collapse; width: 100%; }
  th, td { text-align: left; padding: .6rem .9rem; border-bottom: 1px solid var(--line); white-space: nowrap; }
  th { font-weight: 500; color: var(--muted); font-size: .8rem; }
  tr:last-child td { border-bottom: 0; }
  td.err { white-space: normal; color: var(--bad); font-size: .85rem; }
  .muted { color: var(--muted); }
  .badge { display: inline-block; padding: .05rem .5rem; border-radius: 999px; font-size: .78rem; font-weight: 600;
           background: var(--line); color: var(--muted); }
  .badge.live { background: var(--ok-bg); color: var(--ok); }
  .badge.failed { background: var(--bad-bg); color: var(--bad); }
  .badge.queued, .badge.building, .badge.deploying { background: var(--busy-bg); color: var(--busy); }
  .health { font-size: .85rem; } .health.ok { color: var(--ok); } .health.bad { color: var(--bad); }
  pre { background: var(--card); border: 1px solid var(--line); border-radius: 10px; padding: .9rem; overflow: auto;
        font: 12.5px/1.5 ui-monospace, SFMono-Regular, Menlo, monospace; }
  pre.log { max-height: 32rem; white-space: pre-wrap; word-break: break-word; }
  .empty { text-align: center; padding: 2.5rem 1rem; }
  .empty pre { display: inline-block; text-align: left; }
  code { font: 13px ui-monospace, SFMono-Regular, Menlo, monospace; }
</style>
</head>
<body>
<header><div><a class="brand" href="/">neocloud</a><span class="muted">local</span></div></header>
<main>{{template "content" .}}</main>
<script>for (const el of document.querySelectorAll("pre.log")) el.scrollTop = el.scrollHeight;</script>
</body>
</html>{{end}}`

const homeHTML = `{{define "content"}}
<h1>Apps <span class="health {{if .Healthy}}ok{{else}}bad{{end}}">● {{if .Healthy}}platform healthy{{else}}platform degraded{{end}}</span></h1>
{{if .Projects}}
<div class="card"><table>
<tr><th>App</th><th>Status</th><th>URL</th><th>Last deploy</th></tr>
{{range .Projects}}<tr>
  <td><a href="/apps/{{.Name}}"><strong>{{.Name}}</strong></a></td>
  <td>{{with .Latest}}<span class="badge {{.Status}}">{{.Status}}</span>{{end}}</td>
  <td>{{if .Live}}<a href="{{.URL}}" target="_blank">{{.URL}}</a>{{else}}<span class="muted">not live</span>{{end}}</td>
  <td class="muted">{{with .Latest}}{{ago .CreatedAt}}{{end}}</td>
</tr>{{end}}
</table></div>
{{else}}
<div class="card empty">
  <p><strong>No apps yet.</strong> From any project folder, run:</p>
  <pre>neo deploy</pre>
  <p class="muted">Uses your Dockerfile if there is one, otherwise detects the language (Node, Python, PHP/Laravel, Go, Ruby, ...).</p>
</div>
{{end}}
{{if not .Healthy}}<h2>Platform checks</h2><div class="card"><table>{{range $k, $v := .Checks}}<tr><td>{{$k}}</td><td>{{$v}}</td></tr>{{end}}</table></div>{{end}}
{{end}}`

const appHTML = `{{define "content"}}
<p><a href="/">← Apps</a></p>
<h1>{{.Project.Name}}</h1>
<p>{{if .Project.Live}}<a href="{{.Project.URL}}" target="_blank">{{.Project.URL}}</a>{{else}}<span class="muted">Not live yet</span>{{end}}</p>
<h2>Deployments</h2>
<div class="card"><table>
<tr><th>Deployment</th><th>Status</th><th>Created</th><th></th></tr>
{{range .Project.Deployments}}<tr>
  <td><a href="/deployments/{{.ID}}"><code>{{.ID}}</code></a></td>
  <td><span class="badge {{.Status}}">{{.Status}}</span></td>
  <td class="muted">{{ago .CreatedAt}}</td>
  <td class="err">{{.Error}}</td>
</tr>{{end}}
</table></div>
{{if .Project.Live}}<h2>App logs</h2><pre class="log">{{or .Logs "(no output yet)"}}</pre>{{end}}
<h2>Redeploy</h2>
<pre>neo deploy --name {{.Project.Name}}</pre>
{{end}}`

const deploymentHTML = `{{define "content"}}
<p><a href="/apps/{{.D.Project}}">← {{.D.Project}}</a></p>
<h1>Deployment <code>{{.D.ID}}</code> <span class="badge {{.D.Status}}">{{.D.Status}}</span></h1>
{{if eq .D.Status "live"}}<p><a href="{{.D.URL}}" target="_blank">{{.D.URL}}</a></p>{{end}}
<p class="muted">Started {{ago .D.CreatedAt}}{{if .D.Image}} · image <code>{{.D.Image}}</code>{{end}}</p>
<h2>Build and deploy log</h2>
<pre class="log">{{or .Log "Waiting for the build to start..."}}</pre>
{{end}}`
