// The server-rendered dashboard's routes, its links to deployments and runs, and the
// helper pages use to fetch independent data at once. The pages themselves are in
// dashboard_<page>.go, their forms in dashboard_actions.go and dashboard_manage*.go,
// sign-in in dashboard_auth.go, and rendering in dashboard_render.go.

package main

import (
	"context"
	"maps"
	"sync"
	"time"
)

// dashboardRoutes registers the dashboard's pages, forms and assets on mux.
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

// deploymentURL is a deployment's page, under its service.
func deploymentURL(d Deployment) string {
	return "/p/" + d.Project + "/" + d.Environment + "/" + d.Service + "/" + d.ID
}

// runURL is a job run's page, under its service.
func runURL(run Run) string {
	return "/p/" + run.Project + "/" + run.Environment + "/" + run.Service + "/" + run.ID
}

// lookups runs a page's independent lookups at once. Each fills its own map, merged
// into the page's data once all are done, so none of them writes to it concurrently.
type lookups struct {
	wg      sync.WaitGroup
	mu      sync.Mutex
	results []map[string]any
	cancels []context.CancelFunc
}

// Go starts fn in its own goroutine with a map of its own to fill.
func (l *lookups) Go(fn func(d map[string]any)) {
	d := map[string]any{}
	l.mu.Lock()
	l.results = append(l.results, d)
	l.mu.Unlock()
	l.wg.Go(func() { fn(d) })
}

// Timeout is a context for lookups that share a deadline: it ends after d, or once
// Wait has returned, whichever is first.
func (l *lookups) Timeout(parent context.Context, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(parent, d)
	l.mu.Lock()
	l.cancels = append(l.cancels, cancel)
	l.mu.Unlock()
	return ctx
}

// Wait waits for every lookup and adds what they found to data.
func (l *lookups) Wait(data map[string]any) {
	l.wg.Wait()
	for _, cancel := range l.cancels {
		cancel()
	}
	for _, d := range l.results {
		maps.Copy(data, d)
	}
}
