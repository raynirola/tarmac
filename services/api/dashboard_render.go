// Rendering dashboard pages: every page is the shared layout (web/templates/layout.html,
// with its inline stylesheet and script) plus the page's own templates, executed with
// the signed-in user's header. The functions templates call are here; the formatting
// they do is in dashboard_format.go. Templates are embedded by web_embed.go.

package main

import (
	"errors"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The layout every page is drawn in, and its inline stylesheet and script, which it
// includes as the templates "layout.css" and "layout.js".
var (
	layoutHTML = dashboardFile("templates/layout.html")
	layoutCSS  = dashboardFile("templates/layout.css")
	layoutJS   = dashboardFile("templates/layout.js")
)

// The dashboard's pages, parsed at start. The sign-in and workspace pages are in
// dashboard_auth.go.
var (
	homePage       = page(dashboardFile("templates/home.html"))
	projectPage    = page(dashboardFile("templates/project.html"))
	envPage        = page(dashboardFile("templates/environment.html"))
	servicePage    = page(dashboardFile("templates/service.html"))
	deploymentPage = page(dashboardFile("templates/deployment.html"))
	runPage        = page(dashboardFile("templates/run.html"))
	opPage         = page(dashboardFile("templates/op.html"))
	newServicePage = page(dashboardFile("templates/new_service.html"))
	errorPage      = page(dashboardFile("templates/error.html"))
)

// dashboardFuncs are the functions page templates call.
func dashboardFuncs() template.FuncMap {
	return template.FuncMap{
		"faultText": faultSummary, "faultRef": errorRef,
		"pureRef": func(v string) bool { m := refPattern.FindStringIndex(v); return m != nil && m[0] == 0 && m[1] == len(v) },
		"list": func(v ...string) []string { return v }, "icon": serviceIcon, "ago": ago, "inProgress": inProgress,
		"duration": duration, "num": num, "bytes": humanBytes, "dbytes": decimalBytes, "varSource": varSource,
		"sleepText": sleepText, "atoi": func(v string) int { n, _ := strconv.Atoi(v); return n },
		"gb":  func(mb int) float64 { return float64(mb) / 1000 },
		"utc": func(t time.Time) string { return t.UTC().Format("Jan 2 15:04 UTC") }, "join": strings.Join,
		"host": func(u string) string { return strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://") },
		"dict": func(kv ...any) map[string]any { // arguments for a sub-template
			m := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i].(string)] = kv[i+1]
			}
			return m
		}}
}

// page parses a page's templates (content, which defines "content" and may define
// "crumbs") over the layout. It panics if they don't parse, at start.
func page(content string) *template.Template {
	// Separate parses, so a page's "crumbs" can replace the layout's default.
	layout := template.Must(template.New("").Funcs(dashboardFuncs()).Parse(layoutHTML))
	template.Must(layout.New("layout.css").Parse(layoutCSS))
	template.Must(layout.New("layout.js").Parse(layoutJS))
	return template.Must(layout.Parse(content))
}

// pageErr draws the error page with err's status: an API error's own, 404 for
// errNotFound, otherwise 500.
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
// they're in and a switcher. It adds Me, CanEdit, CanAdmin, Flash and FormErr to data.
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

// render draws page t with data and nothing added, for pages shown signed out. A
// template error becomes a 500 with its message.
func render(w http.ResponseWriter, t *template.Template, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.ExecuteTemplate(w, "layout", data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
