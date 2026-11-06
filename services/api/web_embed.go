// The dashboard's web files, embedded in the binary: page templates and the layout's
// inline stylesheet and script under web/templates (parsed in dashboard_render.go), and
// the scripts served under /assets/ from web/static.

package main

import "embed"

// dashboardFiles holds everything under web/templates and web/static.
//
//go:embed web/templates web/static
var dashboardFiles embed.FS

// dashboardFile returns the embedded file at name, relative to web/. It panics when the
// file isn't embedded, so a missing template stops the server at start, as a template
// that doesn't parse does.
func dashboardFile(name string) string {
	b, err := dashboardFiles.ReadFile("web/" + name)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// The scripts served under /assets/, exactly as sent.
var (
	// dashboardJS enhances pages that work without it: the new-service form, log
	// viewers, chart hover and layout switches. Served at /assets/dashboard.js.
	dashboardJS = dashboardFile("static/dashboard.js")
	// liveJS keeps pages up to date over WebSockets (realtime_assets.go). Served at
	// /assets/live.js.
	liveJS = dashboardFile("static/live.js")
)
