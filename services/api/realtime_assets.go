// The dashboard's live updates (realtime.go): a page lists the topics it shows in
// <body data-topics>, marks status badges with data-deployment / data-service / data-run,
// and log blocks with data-log (and data-offset, the bytes already rendered). Without
// WebSockets, pages that would change reload every few seconds instead (data-live).
// The script that does this is web/static/live.js (liveJS, in web_embed.go).

package main

import (
	"io"
	"net/http"
)

// handleLiveJS serves the live-update script, uncached so a new version applies at
// once.
func handleLiveJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	io.WriteString(w, liveJS)
}
