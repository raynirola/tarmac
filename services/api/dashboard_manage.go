// Dashboard forms for everything the CLI changes: projects, environments, services and
// their settings, variables, databases, links, volumes, domains, alerts, and deploying
// source from the browser. Forms run the JSON API's own handlers (viaAPI), so both share
// validation, permissions and side effects; the audit log records the dashboard route.
// This file has the routes and what every form shares; the forms themselves are in
// dashboard_manage_project.go, dashboard_manage_service.go and dashboard_manage_deploy.go.

package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// manageRoutes registers the dashboard's forms and serves /assets/dashboard.js.
func (s *server) manageRoutes(mux *router) {
	mux.HandleFunc("GET /assets/dashboard.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		io.WriteString(w, dashboardJS)
	})
	mux.HandleFunc("POST /projects", s.actionCreateProject)
	mux.HandleFunc("POST /p/{project}/delete", s.actionDeleteProject)
	mux.HandleFunc("POST /p/{project}/settings", s.actionRenameProject)
	mux.HandleFunc("POST /p/{project}/variables", s.actionVariables(scopeProject))
	mux.HandleFunc("POST /p/{project}/environments", s.actionCreateEnvironment)
	mux.HandleFunc("POST /p/{project}/{env}/settings", s.actionUpdateEnvironment)
	mux.HandleFunc("POST /p/{project}/{env}/delete", s.actionDeleteEnvironment)
	mux.HandleFunc("POST /p/{project}/{env}/variables", s.actionVariables(scopeEnvironment))
	mux.HandleFunc("GET /p/{project}/{env}/services/new", s.pageNewService)
	mux.HandleFunc("POST /p/{project}/{env}/services", s.actionCreateService)
	const svc = "POST /p/{project}/{env}/{service}"
	mux.HandleFunc(svc+"/deploy", s.actionDeploy)
	mux.HandleFunc(svc+"/settings", s.actionServiceSettings)
	mux.HandleFunc(svc+"/delete", s.actionDeleteService)
	mux.HandleFunc(svc+"/variables", s.actionVariables(scopeService))
	mux.HandleFunc(svc+"/volumes", s.actionAddVolume)
	mux.HandleFunc(svc+"/volumes/remove", s.simpleAction(s.handleRemoveVolume, "Volume removed; its data is deleted."))
	mux.HandleFunc(svc+"/volumes/update", s.actionUpdateVolume)
	mux.HandleFunc(svc+"/scale", s.actionScale)
	mux.HandleFunc(svc+"/domains", s.actionAddDomain)
	mux.HandleFunc(svc+"/domains/{hostname}/remove", s.simpleAction(s.handleRemoveDomain, "Domain removed."))
	mux.HandleFunc(svc+"/domains/{hostname}/verify", s.simpleAction(s.handleVerifyDomain, "Domain verified."))
	mux.HandleFunc(svc+"/alerts", s.actionAddAlert)
	mux.HandleFunc(svc+"/alerts/{id}/remove", s.simpleAction(s.handleRemoveAlert, "Alert removed."))
	mux.HandleFunc("POST /backups/{id}/restore", s.actionRestoreBackup)
	mux.HandleFunc("POST /workspace/rename", s.actionRenameWorkspace)
	mux.HandleFunc("POST /workspace/invitations/{id}/revoke", s.simpleAction(s.handleRevokeInvite, "Invitation revoked."))
}

// apiResponse records an API handler's response for viaAPI.
type apiResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

// Header is the header the handler sets.
func (a *apiResponse) Header() http.Header { return a.header }

// WriteHeader records the first status the handler sends.
func (a *apiResponse) WriteHeader(code int) {
	if a.status == 0 {
		a.status = code
	}
}

// Write records body bytes, under 200 OK unless a status was sent first.
func (a *apiResponse) Write(b []byte) (int, error) {
	a.WriteHeader(http.StatusOK)
	return a.body.Write(b)
}

// viaAPI runs a JSON API handler for a dashboard form: body is sent as its JSON request,
// out (if non-nil) receives its response, and pathValues ("service", "web", ...) override
// the form route's path values. The form's query string is passed along.
func (s *server) viaAPI(r *http.Request, h http.HandlerFunc, body, out any, pathValues ...string) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req := r.Clone(r.Context())
	req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(pathValues); i += 2 {
		req.SetPathValue(pathValues[i], pathValues[i+1])
	}
	res := &apiResponse{header: http.Header{}}
	h(res, req)
	if res.status >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		json.Unmarshal(res.body.Bytes(), &e)
		return &apiError{res.status, cmp.Or(e.Error, http.StatusText(res.status))}
	}
	if out != nil && res.body.Len() > 0 {
		return json.Unmarshal(res.body.Bytes(), out)
	}
	return nil
}

// done sends a form back to a page, with its error or a message to show there.
func done(w http.ResponseWriter, r *http.Request, to string, err error, msg string) {
	to, frag, _ := strings.Cut(to, "#")
	q := url.Values{}
	if err != nil {
		q.Set("error", publicError(err)) // internal detail becomes the plain platform message
	} else if msg != "" {
		q.Set("flash", msg)
	}
	if len(q) > 0 {
		sep := "?"
		if strings.Contains(to, "?") {
			sep = "&"
		}
		to += sep + q.Encode()
	}
	if frag != "" {
		to += "#" + frag
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// parseForm reads a form's fields into r.PostForm whether it's urlencoded or multipart.
func parseForm(r *http.Request) {
	r.ParseMultipartForm(1 << 20) // also parses urlencoded bodies
}

// backTo is where a form returns: its "back" field (a path on this site), or fallback.
func backTo(r *http.Request, fallback string) string {
	if b := r.FormValue("back"); b != "" {
		return safeNext(b)
	}
	return fallback
}

// envURL is an environment's page.
func envURL(project, env string) string { return "/p/" + project + "/" + env }

// pathURL is the page of the environment or service the request's path names.
func pathURL(r *http.Request) string {
	u := envURL(r.PathValue("project"), r.PathValue("env"))
	if svc := r.PathValue("service"); svc != "" {
		u += "/" + svc
	}
	return u
}

// simpleAction runs an API handler with no request body and returns to the form's page.
func (s *server) simpleAction(h http.HandlerFunc, msg string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		parseForm(r)
		err := s.viaAPI(r, h, nil, nil)
		done(w, r, backTo(r, pathURL(r)), err, msg)
	}
}
