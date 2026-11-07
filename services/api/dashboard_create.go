// The new-service page: tiles for what runs your code, a logo grid of managed engines
// (one radio group, so either kind of choice replaces the other), the details that
// kind takes, and a bar that sums up the choice and creates it. Without JavaScript
// every field shows and the form still works. Its template is
// web/templates/new_service.html; creating the service is actionCreateService.

package main

import (
	"html/template"
	"maps"
	"net/http"
	"slices"
	"strings"

	"tarmac/api/engines"
)

// engineChoice is an engine on the new-service form.
type engineChoice struct {
	Type, Name, Category string
	Versions             []string
	VarKeys              []string // what linking it injects, e.g. DATABASE_URL
}

// engineChoices lists every engine, in the order engines.All gives them.
func engineChoices() []engineChoice {
	var out []engineChoice
	for _, e := range engines.All() {
		c := e.NewCredentials(e.Type())
		keys := slices.Sorted(maps.Keys(e.AppEnv(c, e.Type(), e.Container(e.Versions()[0], c).Port)))
		out = append(out, engineChoice{Type: e.Type(), Name: e.Name(), Category: e.Category(), Versions: e.Versions(), VarKeys: keys})
	}
	return out
}

// Short is the name a tile has room for: "SeaweedFS" for "S3-compatible object storage (SeaweedFS)",
// "Valkey" for "Valkey (Redis-compatible)".
func (e engineChoice) Short() string {
	name, paren, ok := strings.Cut(e.Name, " (")
	if ok && strings.Contains(strings.ToLower(name), "storage") {
		return strings.TrimSuffix(paren, ")")
	}
	return name
}

// Blurb says what the engine is for, under its name.
func (e engineChoice) Blurb() string {
	if _, paren, ok := strings.Cut(e.Name, " ("); ok && !strings.Contains(strings.ToLower(e.Name), "storage") {
		return strings.TrimSuffix(paren, ")")
	}
	if b, ok := map[string]string{"mongodb": "Document database"}[e.Type]; ok {
		return b
	}
	return map[string]string{"database": "SQL database", "cache": "In-memory key-value", "queue": "Message broker", "storage": "S3-compatible buckets"}[e.Category]
}

// Icon is a logo URL, or a lettered data: URL that html/template would otherwise refuse.
func (e engineChoice) Icon() template.URL { return template.URL(iconURL(e.Type)) }

// engineCategories are the managed tabs on the new-service page, in order, with the ones
// no engine offers left out.
func engineCategories(choices []engineChoice) [][2]string {
	var out [][2]string
	for _, c := range [][2]string{{"database", "Databases"}, {"cache", "Caches"}, {"queue", "Queues"}, {"storage", "Storage"}} {
		if slices.ContainsFunc(choices, func(e engineChoice) bool { return e.Category == c[0] }) {
			out = append(out, c)
		}
	}
	return out
}

// codeKind is a service that runs your code, as a tile on the new-service page.
type codeKind struct {
	Value, Name, Blurb string
	Icon               template.HTML
}

// codeKinds are the tiles for services that run your code, in order.
var codeKinds = []codeKind{
	{"app", "App", "Serves HTTP and gets a URL", template.HTML(`<svg class="ico" viewBox="0 0 20 20" fill="none" stroke="currentColor" stroke-width="1.6" aria-hidden="true"><circle cx="10" cy="10" r="7.25"/><path d="M2.75 10h14.5M10 2.75c2 2 3 4.4 3 7.25s-1 5.25-3 7.25c-2-2-3-4.4-3-7.25s1-5.25 3-7.25z"/></svg>`)},
	{"worker", "Worker", "Runs in the background, no URL", template.HTML(`<svg class="ico" viewBox="0 0 20 20" fill="none" stroke="currentColor" stroke-width="1.6" aria-hidden="true"><rect x="4.75" y="4.75" width="10.5" height="10.5" rx="1.5"/><rect x="8" y="8" width="4" height="4" rx=".5"/><path d="M8 2v2.75M12 2v2.75M8 15.25V18M12 15.25V18M2 8h2.75M2 12h2.75M15.25 8H18M15.25 12H18"/></svg>`)},
	{"cron", "Scheduled job", "Runs to completion on a cron schedule", template.HTML(`<svg class="ico" viewBox="0 0 20 20" fill="none" stroke="currentColor" stroke-width="1.6" aria-hidden="true"><circle cx="10" cy="10.5" r="6.75"/><path d="M10 6.75v3.75l2.5 1.5M7.5 2.25h5"/></svg>`)},
}

// pageNewService is the full-page form for adding a service to an environment: what
// kind (your code, or a managed engine), then its details. ?kind= preselects one.
func (s *server) pageNewService(w http.ResponseWriter, r *http.Request) {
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
	choices := engineChoices()
	kind := r.URL.Query().Get("kind")
	if !runsCode(kind) && !slices.ContainsFunc(choices, func(c engineChoice) bool { return c.Type == kind }) {
		kind = "app"
	}
	s.render(w, r, newServicePage, map[string]any{
		"Title": "New service · " + p.Name + " · " + e.Name, "Project": p, "Env": e, "Kind": kind,
		"CodeKinds": codeKinds, "Engines": choices, "Categories": engineCategories(choices), "Apps": codeServiceNames(svcs), "Link": r.URL.Query().Get("link"),
	})
}
