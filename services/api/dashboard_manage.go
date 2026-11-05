package main

// Dashboard forms for everything the CLI changes: projects, environments, services and
// their settings, variables, databases, links, volumes, domains, alerts, and deploying
// source from the browser. Forms run the JSON API's own handlers (viaAPI), so both share
// validation, permissions and side effects; the audit log records the dashboard route.

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"tarmac/api/engines"
)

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
	mux.HandleFunc(svc+"/links", s.actionLink)
	mux.HandleFunc(svc+"/links/{target}/remove", s.simpleAction(s.handleUnlink, "Unlinked."))
	mux.HandleFunc(svc+"/volumes", s.actionAddVolume)
	mux.HandleFunc(svc+"/volumes/remove", s.simpleAction(s.handleRemoveVolume, "Volume removed; its data is deleted."))
	mux.HandleFunc(svc+"/volumes/update", s.actionUpdateVolume)
	mux.HandleFunc(svc+"/scale", s.actionScale)
	mux.HandleFunc(svc+"/domains", s.actionAddDomain)
	mux.HandleFunc(svc+"/domains/{hostname}/remove", s.simpleAction(s.handleRemoveDomain, "Domain removed."))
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

func (a *apiResponse) Header() http.Header { return a.header }

func (a *apiResponse) WriteHeader(code int) {
	if a.status == 0 {
		a.status = code
	}
}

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
		q.Set("error", err.Error())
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

func envURL(project, env string) string { return "/p/" + project + "/" + env }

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

// --- projects and environments

func (s *server) actionCreateProject(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	err := s.viaAPI(r, s.handleCreateProject, map[string]string{"name": name, "environment": strings.TrimSpace(r.FormValue("environment"))}, nil)
	if err != nil {
		done(w, r, "/", err, "")
		return
	}
	http.Redirect(w, r, "/p/"+name, http.StatusSeeOther)
}

func (s *server) actionDeleteProject(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("project")
	var err error
	if strings.TrimSpace(r.FormValue("confirm")) != name {
		err = badRequestf("type the project's name, %s, to delete it", name)
	} else {
		err = s.viaAPI(r, s.handleDeleteProject, nil, nil)
	}
	if err != nil {
		done(w, r, backTo(r, "/p/"+name), err, "")
		return
	}
	done(w, r, "/", nil, "Deleted "+name+" and everything in it.")
}

func (s *server) actionRenameProject(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if err := s.viaAPI(r, s.handleUpdateProject, map[string]string{"name": name}, nil); err != nil {
		done(w, r, "/p/"+r.PathValue("project")+"#config", err, "")
		return
	}
	done(w, r, "/p/"+name+"#config", nil, "Renamed. Its apps' URLs follow.")
}

func (s *server) actionCreateEnvironment(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("project")
	body := map[string]any{"name": strings.TrimSpace(r.FormValue("name")), "from": r.FormValue("from"),
		"ttl": strings.TrimSpace(r.FormValue("ttl")), "default": r.FormValue("default") != ""}
	var e Environment
	if err := s.viaAPI(r, s.handleCreateEnvironment, body, &e); err != nil {
		done(w, r, backTo(r, "/p/"+project), err, "")
		return
	}
	msg := "Created " + e.Name + "."
	if from := r.FormValue("from"); from != "" {
		msg = "Cloned " + from + " into " + e.Name + ": services, variables and links, with fresh databases. Deploy its apps to start them."
	}
	done(w, r, envURL(project, e.Name), nil, msg)
}

// actionUpdateEnvironment changes whichever of name, default, ttl and protected the form sends.
func (s *server) actionUpdateEnvironment(w http.ResponseWriter, r *http.Request) {
	parseForm(r)
	body := map[string]any{}
	if r.PostForm.Has("name") {
		body["name"] = strings.TrimSpace(r.PostFormValue("name"))
	}
	if r.PostForm.Has("default") {
		body["default"] = true
	}
	if r.PostForm.Has("ttl") {
		body["ttl"] = strings.TrimSpace(r.PostFormValue("ttl"))
	}
	if r.PostForm.Has("protected") {
		body["protected"] = r.PostFormValue("protected") == "1"
	}
	var e Environment
	if err := s.viaAPI(r, s.handleUpdateEnvironment, body, &e); err != nil {
		done(w, r, pathURL(r), err, "")
		return
	}
	done(w, r, backTo(r, envURL(r.PathValue("project"), e.Name)), nil, "Saved.")
}

func (s *server) actionDeleteEnvironment(w http.ResponseWriter, r *http.Request) {
	project, env := r.PathValue("project"), r.PathValue("env")
	if r.FormValue("project") == "1" { // opted in, deleting the project's only environment
		if err := s.viaAPI(r, s.handleDeleteProject, nil, nil); err != nil {
			done(w, r, envURL(project, env), err, "")
			return
		}
		done(w, r, "/", nil, "Deleted "+project+" and everything in it.")
		return
	}
	if err := s.viaAPI(r, s.handleDeleteEnvironment, nil, nil); err != nil {
		done(w, r, envURL(project, env), err, "")
		return
	}
	done(w, r, "/p/"+project, nil, "Deleted "+env+" and everything in it.")
}

// --- services

// actionCreateService creates an app, worker or scheduled job, or (kind = an engine) a
// database, cache, queue or bucket.
func (s *server) actionCreateService(w http.ResponseWriter, r *http.Request) {
	kind, name := r.FormValue("kind"), strings.TrimSpace(r.FormValue("name"))
	var body map[string]string
	if runsCode(kind) {
		body = map[string]string{"name": name, "type": kind, "start_command": strings.TrimSpace(r.FormValue("start_command")),
			"schedule": strings.TrimSpace(r.FormValue("schedule")), "healthcheck_path": strings.TrimSpace(r.FormValue("healthcheck_path"))}
	} else {
		body = map[string]string{"engine": kind, "name": name, "version": r.FormValue("version"), "link": r.FormValue("link"),
			"prefix": strings.TrimSpace(r.FormValue("prefix"))}
	}
	var svc Service
	if err := s.viaAPI(r, s.handleCreateService, body, &svc); err != nil {
		done(w, r, pathURL(r)+"/services/new?kind="+url.QueryEscape(kind), err, "")
		return
	}
	if p := strings.TrimSpace(r.FormValue("volume_path")); p != "" && runsCode(kind) {
		mb, err := formSizeMB(r.FormValue("volume_size_gb"))
		if err == nil {
			err = s.addVolume(r.Context(), svc, p, "", mb)
		}
		if err != nil {
			done(w, r, pathURL(r)+"/"+svc.Name+"#volumes", err, "")
			return
		}
	}
	msg := "Created " + svc.Name + ". Deploy its code below."
	if svc.Engine != "" {
		msg = "Creating " + svc.Name + "; it's ready in a few seconds."
		if l := r.FormValue("link"); l != "" {
			msg += " " + l + " gets its variables once it is."
		}
	}
	done(w, r, pathURL(r)+"/"+svc.Name, nil, msg)
}

func (s *server) actionDeleteService(w http.ResponseWriter, r *http.Request) {
	if err := s.viaAPI(r, s.handleDeleteService, nil, nil); err != nil {
		done(w, r, pathURL(r), err, "")
		return
	}
	done(w, r, envURL(r.PathValue("project"), r.PathValue("env")), nil, "Deleted "+r.PathValue("service")+".")
}

// actionServiceSettings saves whichever settings the form sends; with redeploy=1 it then
// redeploys, so start commands, healthchecks and replicas take effect now.
func (s *server) actionServiceSettings(w http.ResponseWriter, r *http.Request) {
	frag := "#settings"
	if r.FormValue("section") == "scaling" { // the Scaling section's forms
		frag = "#scaling"
	}
	svc, err := s.pathService(r)
	if err == nil {
		svc, err = s.describe(r.Context(), svc, false)
	}
	if err != nil {
		done(w, r, pathURL(r), err, "")
		return
	}
	parseForm(r)
	str := func(key string) *string {
		if !r.PostForm.Has(key) {
			return nil
		}
		v := strings.TrimSpace(r.PostFormValue(key))
		return &v
	}
	num := func(key string) *int {
		v := str(key)
		if v == nil || *v == "" {
			return nil
		}
		n, perr := strconv.Atoi(*v)
		if perr != nil {
			err = badRequestf("%s: a whole number, please", strings.ReplaceAll(key, "_", " "))
		}
		return &n
	}
	set := serviceSettings{StartCommand: str("start_command"), PreDeploy: str("pre_deploy"), Schedule: str("schedule"),
		HealthcheckPath: str("healthcheck_path"), BackupSchedule: str("backup_schedule"),
		Replicas: num("replicas"), BackupRetention: num("backup_retention"), ReadReplicas: num("read_replicas"),
		SleepAfter: num("sleep_after_s")}
	if r.PostForm.Has("autoscale_form") { // the Scaling section: off sets max to 0
		zero := 0
		if r.PostFormValue("autoscale") == "1" {
			set.MinReplicas, set.MaxReplicas, set.TargetCPU = num("min_replicas"), num("max_replicas"), num("target_cpu")
			if r.PostForm.Has("target_rps") {
				set.TargetRPS = num("target_rps")
				if set.TargetRPS == nil {
					set.TargetRPS = &zero // emptied: stop scaling on requests
				}
			}
		} else {
			set.MaxReplicas = &zero
		}
	}
	if r.PostForm.Has("cpu_limit") { // empty resets to the default
		v, perr := strconv.ParseFloat(cmpOr(strings.TrimSpace(r.PostFormValue("cpu_limit")), "0"), 64)
		if perr != nil {
			err = badRequestf("CPU: a number of cores, like 0.5 or 2")
		}
		set.CPULimit = &v
	}
	if r.PostForm.Has("memory_limit_mb") {
		v, perr := strconv.Atoi(cmpOr(strings.TrimSpace(r.PostFormValue("memory_limit_mb")), "0"))
		if perr != nil {
			err = badRequestf("memory: a whole number of MB")
		}
		set.MemoryLimitMB = &v
	}
	if r.PostForm.Has("failover") {
		v := r.PostFormValue("failover") == "1"
		set.Failover = &v
	}
	for k, v := range r.PostForm {
		if key, ok := strings.CutPrefix(k, "setting."); ok && strings.TrimSpace(v[0]) != svc.Settings[key] {
			if set.Settings == nil {
				set.Settings = map[string]string{}
			}
			set.Settings[key] = strings.TrimSpace(v[0])
		}
	}
	if err == nil && reflect.ValueOf(set).IsZero() {
		err = badRequestf("nothing to change")
	}
	if err == nil {
		err = s.viaAPI(r, s.handleUpdateService, set, nil)
	}
	if err != nil {
		done(w, r, pathURL(r)+frag, err, "")
		return
	}
	if r.PostFormValue("redeploy") == "1" && svc.Live != nil {
		d, err := s.redeploy(context.WithoutCancel(r.Context()), svc)
		if err != nil {
			done(w, r, pathURL(r)+frag, err, "")
			return
		}
		http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
		return
	}
	msg := "Saved."
	if frag == "#scaling" {
		msg = "Saved; it applies to what's running now."
	} else if runsCode(svc.Type) && svc.Live != nil {
		msg = "Saved. Schedules apply now; everything else applies from the next deploy."
	}
	done(w, r, pathURL(r)+frag, nil, msg)
}

// actionVariables sets variables pasted as KEY=value lines (a .env file works) and
// unsets those named in "unset", then redeploys what's live and affected.
func (s *server) actionVariables(scope string) http.HandlerFunc {
	h := s.handleUpdateVariables(scope)
	return func(w http.ResponseWriter, r *http.Request) {
		back := backTo(r, pathURL(r)) + "#variables"
		set, err := formVariables(r)
		var res struct {
			Deployments []Deployment `json:"deployments"`
		}
		if err == nil {
			err = s.viaAPI(r, h, map[string]any{"set": set, "unset": r.Form["unset"]}, &res)
		}
		msg := "Saved; it applies from the next deploy."
		if n := len(res.Deployments); n == 1 {
			msg = "Saved. Redeploying " + res.Deployments[0].Service + " with the new values."
		} else if n > 1 {
			msg = fmt.Sprintf("Saved. Redeploying %d services with the new values.", n)
		}
		done(w, r, back, err, msg)
	}
}

// formVariables reads the variables a form sets: rows of key and value fields (the add
// modal sends several, the update modal one), and a .env text in "set", for scripts.
// Rows with no name are skipped; a later row wins over an earlier one.
func formVariables(r *http.Request) (map[string]string, error) {
	set, err := parseDotenv(r.FormValue("set"))
	if err != nil {
		return nil, err
	}
	keys, values := r.Form["key"], r.Form["value"]
	for i, key := range keys {
		if key = strings.TrimSpace(key); key == "" {
			continue
		}
		value := ""
		if i < len(values) {
			value = values[i] // as typed
		}
		set[key] = value
	}
	return set, nil
}

// parseDotenv reads KEY=value lines, skipping blanks, comments and "export ".
func parseDotenv(text string) (map[string]string, error) {
	vars := map[string]string{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok {
			return nil, badRequestf("line %d: use KEY=value", i+1)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		vars[strings.TrimSpace(key)] = value
	}
	return vars, nil
}

// actionLink links a database to a service. From an app's page, "target" names the
// database; from a database's page, "service" names the app.
func (s *server) actionLink(w http.ResponseWriter, r *http.Request) {
	prefix := strings.TrimSpace(r.FormValue("prefix"))
	var err error
	var msg string
	if app := r.FormValue("service"); app != "" {
		err = s.viaAPI(r, s.handleLink, map[string]string{"target": r.PathValue("service"), "prefix": prefix}, nil, "service", app)
		msg = "Linked to " + app + "; it redeploys with the variables if it's live."
	} else {
		err = s.viaAPI(r, s.handleLink, map[string]string{"target": r.FormValue("target"), "prefix": prefix}, nil)
		msg = "Linked " + r.FormValue("target") + "; this service redeploys with its variables if it's live."
	}
	done(w, r, pathURL(r)+"#links", err, msg)
}

func (s *server) actionAddVolume(w http.ResponseWriter, r *http.Request) {
	mb, err := formSizeMB(r.FormValue("size_gb"))
	if err == nil {
		err = s.viaAPI(r, s.handleAddVolume, map[string]any{"path": strings.TrimSpace(r.FormValue("path")),
			"name": strings.TrimSpace(r.FormValue("name")), "size_mb": mb}, nil)
	}
	done(w, r, pathURL(r)+"#volumes", err, "Volume added; it's mounted from the next deploy.")
}

func (s *server) actionScale(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(strings.TrimSpace(r.FormValue("replicas")))
	if err != nil {
		err = badRequestf("replicas: a whole number, please")
	}
	if err == nil {
		err = s.viaAPI(r, s.handleScale, map[string]int{"replicas": n}, nil)
	}
	done(w, r, pathURL(r)+"#scaling", err, fmt.Sprintf("Scaling to %d replicas.", n))
}

func (s *server) actionUpdateVolume(w http.ResponseWriter, r *http.Request) {
	mb, err := formSizeMB(r.FormValue("size_gb"))
	if err == nil {
		err = s.viaAPI(r, s.handleUpdateVolume, map[string]any{"name": strings.TrimSpace(r.FormValue("name")), "size_mb": mb}, nil)
	}
	done(w, r, pathURL(r)+"#volumes", err, "Volume saved.")
}

// formSizeMB reads a size in GB from a form, like 5 or 0.5, as MB; empty is 0 (the default).
func formSizeMB(gb string) (int, error) {
	if gb = strings.TrimSpace(gb); gb == "" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(gb, 64)
	if err != nil || f <= 0 {
		return 0, badRequestf("a size is a number of GB, like 5 or 0.5")
	}
	return int(math.Round(f * 1000)), nil
}

func (s *server) actionAddDomain(w http.ResponseWriter, r *http.Request) {
	err := s.viaAPI(r, s.handleAddDomain, map[string]string{"hostname": strings.TrimSpace(r.FormValue("hostname"))}, nil)
	done(w, r, pathURL(r)+"#domains", err, "Domain added.")
}

func (s *server) actionAddAlert(w http.ResponseWriter, r *http.Request) {
	threshold, err := strconv.ParseFloat(strings.TrimSpace(r.FormValue("threshold")), 64)
	if err != nil {
		err = badRequestf("the threshold is a number, e.g. 5")
	}
	window, _ := strconv.Atoi(r.FormValue("window_minutes"))
	if err == nil {
		err = s.viaAPI(r, s.handleAddAlert, map[string]any{"metric": r.FormValue("metric"), "threshold": threshold,
			"window_minutes": window, "webhook_url": strings.TrimSpace(r.FormValue("webhook_url"))}, nil)
	}
	done(w, r, pathURL(r)+"#alerts", err, "Alert added.")
}

func (s *server) actionRestoreBackup(w http.ResponseWriter, r *http.Request) {
	var res struct{ Into string }
	err := s.viaAPI(r, s.handleRestore, map[string]string{"environment": r.FormValue("environment"),
		"service": strings.TrimSpace(r.FormValue("service"))}, &res)
	done(w, r, backTo(r, "/")+"#backups", err, "Restored backup "+r.PathValue("id")+" into "+res.Into+".")
}

func (s *server) actionRenameWorkspace(w http.ResponseWriter, r *http.Request) {
	err := s.viaAPI(r, s.handleUpdateWorkspace, map[string]string{"name": r.FormValue("name")}, nil)
	done(w, r, "/workspace", err, "Renamed.")
}

// --- deploying from the browser

// actionDeploy deploys from the dashboard: a public Git repository's branch or tag, or
// a prebuilt image from a registry. (GitHub deploys go through the linked repository.)
func (s *server) actionDeploy(w http.ResponseWriter, r *http.Request) {
	back := pathURL(r) + "#deploy"
	svc, err := s.pathService(r)
	if err == nil && svc.engineBacked() {
		err = badRequestf("%s is a %s; only apps, workers and jobs are deployed from source", svc.Name, svc.Type)
	}
	if err != nil {
		done(w, r, back, err, "")
		return
	}
	if image := strings.TrimSpace(r.FormValue("image")); image != "" {
		var d Deployment
		if err := s.viaAPI(r, s.handleDeployImage, map[string]string{"image": image}, &d); err != nil {
			done(w, r, pathURL(r)+"?src=image#deploy", err, "")
			return
		}
		http.Redirect(w, r, deploymentURL(d), http.StatusSeeOther)
		return
	}
	gitURL := strings.TrimSpace(r.FormValue("git_url"))
	if gitURL == "" {
		done(w, r, pathURL(r)+"?src=git#deploy", badRequestf("enter a Git repository URL or an image to deploy"), "")
		return
	}
	ctx := context.WithoutCancel(r.Context())
	stage, err := os.MkdirTemp(filepath.Join(s.dataDir, "builds"), "stage-*")
	if err != nil {
		done(w, r, back, err, "")
		return
	}
	defer os.RemoveAll(stage)
	reason, err := cloneRepo(ctx, gitURL, strings.TrimSpace(r.FormValue("git_ref")), stage)
	auditNote(r.Context(), "source", reason)
	var archive string
	if err == nil {
		archive, err = tarDir(stage, filepath.Join(s.dataDir, "builds"))
	}
	var d *Deployment
	if err == nil {
		defer os.Remove(archive)
		d, err = s.deployArchive(ctx, svc, archive, reason)
	}
	if err != nil {
		done(w, r, pathURL(r)+"?src=git#deploy", err, "")
		return
	}
	http.Redirect(w, r, deploymentURL(*d), http.StatusSeeOther)
}

// cloneRepo shallow-clones a public HTTPS repository's branch or tag (default: its
// default branch) into dst, without its .git directory. It returns a description of
// the source with any credentials in the URL redacted.
func cloneRepo(ctx context.Context, rawURL, ref, dst string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", badRequestf("Git URLs start with https://, e.g. https://github.com/owner/repo")
	}
	if strings.HasPrefix(ref, "-") {
		return "", badRequestf("%q isn't a branch or tag", ref)
	}
	what := "cloned " + u.Redacted()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	// HTTPS only, also for redirects and submodules: no file://, ssh or ext:: transports.
	args := []string{"-c", "credential.helper=", "-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "clone", "--depth", "1", "--single-branch", "--no-tags"}
	if ref != "" {
		args, what = append(args, "--branch", ref), what+" at "+ref
	}
	cmd := exec.CommandContext(ctx, "git", append(args, "--", rawURL, dst)...)
	// Public repositories only: the host's git config and credential helpers (its
	// keychain, its insteadOf rewrites) must never apply to a workspace's clone.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "SSH_ASKPASS=true",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GCM_INTERACTIVE=never")
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(strings.ReplaceAll(string(out), rawURL, u.Redacted()))
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			msg = "timed out after 5 minutes"
		}
		return what, badRequestf("git clone failed: %s", cmp.Or(msg, err.Error()))
	}
	return what, os.RemoveAll(filepath.Join(dst, ".git"))
}

// tarDir packs dir's regular files into a new .tar.gz in tmpDir and returns its path.
func tarDir(dir, tmpDir string) (string, error) {
	f, err := os.CreateTemp(tmpDir, "upload-*.tar.gz")
	if err != nil {
		return "", err
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	count := 0
	err = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() && e.Name() == ".git" {
			return filepath.SkipDir
		}
		if !e.Type().IsRegular() {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		h.Name, h.Uname, h.Gname = filepath.ToSlash(rel), "", ""
		src, err := os.Open(p)
		if err != nil {
			return err
		}
		defer src.Close()
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		count++
		_, err = io.Copy(tw, src)
		return err
	})
	err = errors.Join(err, tw.Close(), gz.Close(), f.Close())
	if err == nil && count == 0 {
		err = badRequestf("there are no files to deploy")
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// --- page data

// engineChoice is an engine on the new-service form.
type engineChoice struct {
	Type, Name, Category string
	Versions             []string
}

func engineChoices() []engineChoice {
	var out []engineChoice
	for _, e := range engines.All() {
		out = append(out, engineChoice{Type: e.Type(), Name: e.Name(), Category: e.Category(), Versions: e.Versions()})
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
	var apps []string // for linking a new database
	for _, svc := range svcs {
		if runsCode(svc.Type) {
			apps = append(apps, svc.Name)
		}
	}
	choices := engineChoices()
	kind := r.URL.Query().Get("kind")
	if !runsCode(kind) && !slices.ContainsFunc(choices, func(c engineChoice) bool { return c.Type == kind }) {
		kind = "app"
	}
	s.render(w, r, newServicePage, map[string]any{
		"Title": "New service · " + p.Name + " · " + e.Name, "Project": p, "Env": e, "Kind": kind,
		"CodeKinds": codeKinds, "Engines": choices, "Categories": engineCategories(choices), "Apps": apps, "Link": r.URL.Query().Get("link"),
	})
}

// kv is a variable as the dashboard shows it; Value is empty for viewers.
type kv struct{ Key, Value string }

func visibleVars(vars map[string]string, show bool) []kv {
	var out []kv
	for _, k := range sortedKeys(vars) {
		v := ""
		if show {
			v = vars[k]
		}
		out = append(out, kv{k, v})
	}
	return out
}

// linkChoices lists the services in svc's environment it could be linked with: for an
// app, databases it isn't linked to; for a database, apps not linked to it.
func linkChoices(svc Service, all []Service) []string {
	linked := map[string]bool{}
	for _, l := range svc.Links {
		linked[l.Target] = true
	}
	for _, u := range svc.LinkedBy {
		linked[u] = true
	}
	var out []string
	for _, o := range all {
		if o.Name != svc.Name && !linked[o.Name] && o.engineBacked() != svc.engineBacked() {
			out = append(out, o.Name)
		}
	}
	slices.Sort(out)
	return out
}

// dashboardJS enhances pages that work without it: the new-service form, log viewers,
// chart hover and layout switches.
const dashboardJS = `"use strict";
(() => {
  // A form's message shows once: drop it from the URL, so refreshes don't repeat it.
  const here = new URL(location.href);
  if (here.searchParams.has("flash") || here.searchParams.has("error")) {
    here.searchParams.delete("flash");
    here.searchParams.delete("error");
    history.replaceState(null, "", here);
  }

  // The new-service page: show the fields for the chosen kind, fill an engine's versions,
  // sum the choice up in the bar, and filter engines by category.
  const create = document.getElementById("create-service");
  if (create) {
    const form = create, version = form.elements.version, summary = form.querySelector("[data-summary]");
    let last = "";
    const sync = () => {
      const input = form.querySelector("input[name=kind]:checked");
      if (!input) return;
      const k = input.value, code = ["app", "worker", "cron"].includes(k);
      if (k !== last) {
        last = k;
        for (const el of form.querySelectorAll("[data-for]")) {
          const f = el.dataset.for;
          el.hidden = !(f === k || (f === "code" && code) || (f === "engine" && !code));
        }
        const versions = (input.dataset.versions || "").split(",").filter(Boolean);
        version.replaceChildren(new Option("latest (" + (versions[0] || "default") + ")", ""), ...versions.map(v => new Option(v, v)));
        form.elements.name.placeholder = { app: "web", worker: "worker", cron: "nightly" }[k] || k;
      }
      summary.textContent = input.dataset.label + (code ? "" : " " + (version.value || version.options[0].text.replace(/^latest \((.*)\)$/, "$1")));
    };
    form.addEventListener("change", sync);
    sync();
    const cats = form.querySelectorAll("[data-cat]");
    for (const tab of cats) tab.addEventListener("click", (e) => {
      e.preventDefault();
      for (const t of cats) t.classList.toggle("on", t === tab);
      for (const tile of form.querySelectorAll("[data-category]")) tile.hidden = tab.dataset.cat !== "" && tile.dataset.category !== tab.dataset.cat;
    });
  }

  // Log viewer: wraps each pre.log in a panel with a toolbar (filter, wrap, follow, copy,
  // download) and splits its text into lines, also as live.js appends to it: numbered,
  // ANSI codes dropped, timestamps dimmed, errors and warnings marked.
  const ansi = /\x1b\[[0-9;?]*[ -\/]*[@-~]/g;
  const stamp = /^\s*(\[?\d{4}-\d{2}-\d{2}[T ][\d:.,]+(Z|[+-]\d{2}:?\d{2})?\]?|\[?\d{2}:\d{2}:\d{2}(\.\d+)?\]?|[A-Z][a-z]{2} \d{1,2} \d{2}:\d{2}:\d{2})\s+/;
  const levelOf = (t) =>
    /\b(error|fatal|panic|exception|traceback|failed|failure|uncaught)\b|^\s*ERR\b/i.test(t) ? "error" :
    /\b(warn|warning|deprecated)\b/i.test(t) ? "warn" : /^(==>|✓|✔)/.test(t) ? "step" : "";
  const raw = new WeakMap(), full = new WeakMap(); // a line's message text (for highlighting), and all of it
  const fill = (msg, text, q) => {
    msg.replaceChildren();
    if (!q) return msg.append(text);
    const lower = text.toLowerCase();
    let at = 0;
    for (let i = lower.indexOf(q); i >= 0; i = lower.indexOf(q, at)) {
      msg.append(text.slice(at, i), Object.assign(document.createElement("mark"), { textContent: text.slice(i, i + q.length) }));
      at = i + q.length;
    }
    msg.append(text.slice(at));
  };
  // A deployment's log streams into its Build panel; from the first deploy step on, lines
  // move to the Deploy panel (data-split-to). Same steps as splitDeployLog in Go.
  const deployStep = /^==> (deploying |reusing image |restoring image |copying |copied the image |pulling |running pre-deploy|the service has volumes|starting (app|worker|cron) |scheduled job ready)/;
  const viewers = new Map(), kept = new WeakSet(); // kept: build lines that stay
  const route = (pre) => {
    const target = document.getElementById(pre.dataset.splitTo);
    if (!target) return;
    let moving = pre.dataset.splitDone === "1", moved = false;
    for (const ln of [...pre.querySelectorAll(".ln")]) {
      if (kept.has(ln)) continue;
      if (!moving && deployStep.test(full.get(ln) ?? ln.textContent)) { moving = true; pre.dataset.splitDone = "1"; }
      if (moving) { target.append(ln); moved = true; } else kept.add(ln);
    }
    if (moved) { viewers.get(target)?.refresh(); viewers.get(pre)?.refresh(); }
  };
  for (const pre of document.querySelectorAll("pre.log")) {
    // Live: a service's output always streams; a deploy's or run's only while it's in progress.
    const live = (!!pre.dataset.log && (pre.dataset.log.startsWith("service-logs:") || document.body.dataset.live === "1")) || pre.dataset.livePart === "1";
    const newest = pre.dataset.order === "newest";
    const view = Object.assign(document.createElement("div"), { className: "logview" });
    const bar = Object.assign(document.createElement("div"), { className: "logbar" });
    const meta = Object.assign(document.createElement("span"), { className: "logmeta" });
    const title = Object.assign(document.createElement("strong"), { textContent: pre.dataset.title || "Output" });
    const count = document.createElement("span");
    meta.append(title, count);
    const liveTag = Object.assign(document.createElement("span"), { className: "live", textContent: "Live" });
    if (live) meta.append(liveTag);
    const filter = Object.assign(document.createElement("input"), { type: "search", placeholder: "Filter lines", ariaLabel: "Filter lines" });
    const button = (label, pressed) => {
      const b = Object.assign(document.createElement("button"), { type: "button", textContent: label });
      if (pressed != null) b.setAttribute("aria-pressed", pressed);
      return b;
    };
    const wrap = button("Wrap", true), follow = live ? button("Follow", true) : null, copy = button("Copy"), save = button("Download");
    bar.append(meta, filter, wrap, ...(follow ? [follow] : []), copy, save);
    const none = Object.assign(document.createElement("div"), { className: "lognone", hidden: true });
    const jump = Object.assign(button("↓ Latest"), { className: "logjump", hidden: true });
    pre.before(view);
    view.append(bar, pre, none, jump);
    if (!newest) pre.classList.add("numbered");

    let open = null; // the last line, while its newline hasn't arrived
    const lines = () => pre.querySelectorAll(".ln");
    const q = () => filter.value.trim().toLowerCase();
    const show = (ln) => {
      const text = raw.get(ln) ?? ln.textContent, match = !q() || text.toLowerCase().includes(q());
      ln.hidden = !match;
      const msg = ln.querySelector(".msg");
      if (msg) fill(msg, raw.get(ln) ?? msg.textContent, match ? q() : "");
    };
    const tally = () => {
      const all = lines().length, shown = q() ? [...lines()].filter((l) => !l.hidden).length : all;
      count.textContent = q() ? shown + " of " + all + " lines" : all + (all === 1 ? " line" : " lines");
      none.textContent = q() ? "No lines match." : pre.dataset.empty || "No output yet.";
      none.hidden = q() ? !(all && !shown) : all > 0;
      pre.hidden = !all;
      if (pre.dataset.splitDone) liveTag.remove(); // the build is over; the deploy panel streams now
    };
    const render = (ln, text) => {
      text = text.replace(ansi, "").replace(/\r+$/, "");
      if (text.includes("\r")) text = text.slice(text.lastIndexOf("\r") + 1); // a terminal's carriage return
      full.set(ln, text);
      ln.replaceChildren();
      const ts = text.match(stamp);
      if (ts) ln.append(Object.assign(document.createElement("span"), { className: "ts", textContent: ts[0].trim() }));
      const body = ts ? text.slice(ts[0].length) : text;
      const msg = Object.assign(document.createElement("span"), { className: "msg" });
      ln.append(msg);
      raw.set(ln, body);
      const level = levelOf(body);
      if (level) ln.dataset.level = level; else delete ln.dataset.level;
      show(ln);
    };
    const add = (text) => { // text arriving in order; may end mid-line
      if (open && !open.isConnected) open = null;
      if (open) text = (full.get(open) ?? "") + text, open.remove(), open = null;
      const parts = text.split("\n");
      const tail = parts.pop(); // "" when the text ended with a newline
      const frag = document.createDocumentFragment();
      for (const t of parts) { const ln = Object.assign(document.createElement("span"), { className: "ln" }); render(ln, t); frag.append(ln); }
      if (tail) { open = Object.assign(document.createElement("span"), { className: "ln" }); render(open, tail); frag.append(open); }
      return frag;
    };
    // Server-rendered lines (search results) are already split; plain text gets split here.
    for (const ln of pre.querySelectorAll(".ln")) {
      const msg = ln.querySelector(".msg");
      if (msg) { raw.set(ln, msg.textContent); const level = levelOf(msg.textContent); if (level) ln.dataset.level = level; }
    }
    if (!pre.querySelector(".ln")) { const text = pre.textContent; pre.textContent = ""; pre.append(add(text)); }
    if (!pre.dataset.offset) open = null; // a snapshot's last line is whole; only byte-offset streams resume mid-line
    tally();
    if (!newest) pre.scrollTop = pre.scrollHeight;

    const atBottom = () => pre.scrollHeight - pre.scrollTop - pre.clientHeight < 40;
    new MutationObserver((records) => {
      let added = false;
      for (const r of records) for (const node of r.addedNodes) {
        if (node.nodeType !== Node.TEXT_NODE) continue;
        const text = node.data;
        node.replaceWith(add(text));
        added = true;
      }
      if (!added) return;
      if (pre.dataset.splitTo) route(pre);
      tally();
      if (follow && follow.getAttribute("aria-pressed") === "true") pre.scrollTop = pre.scrollHeight;
      else if (live) jump.hidden = false;
    }).observe(pre, { childList: true });
    pre.addEventListener("scroll", () => {
      if (!follow) return;
      const bottom = atBottom();
      follow.setAttribute("aria-pressed", bottom);
      if (bottom) jump.hidden = true;
    }, { passive: true });
    viewers.set(pre, { refresh: () => {
      tally();
      if (!follow || follow.getAttribute("aria-pressed") === "true") pre.scrollTop = pre.scrollHeight;
    } });
    jump.addEventListener("click", () => { pre.scrollTop = pre.scrollHeight; follow?.setAttribute("aria-pressed", true); jump.hidden = true; });
    follow?.addEventListener("click", () => {
      const on = follow.getAttribute("aria-pressed") !== "true";
      follow.setAttribute("aria-pressed", on);
      if (on) { pre.scrollTop = pre.scrollHeight; jump.hidden = true; }
    });
    wrap.addEventListener("click", () => wrap.setAttribute("aria-pressed", !pre.classList.toggle("nowrap")));
    filter.addEventListener("input", () => { for (const ln of lines()) show(ln); tally(); });
    filter.addEventListener("keydown", (e) => { if (e.key === "Escape") { filter.value = ""; filter.dispatchEvent(new Event("input")); } });
    const lineText = (l) => full.get(l) ?? [...l.children].map((c) => c.textContent).join("  ");
    const text = () => [...lines()].filter((l) => !l.hidden).map(lineText).join("\n");
    copy.addEventListener("click", () => navigator.clipboard?.writeText(text()).then(() => {
      copy.textContent = "Copied"; setTimeout(() => (copy.textContent = "Copy"), 1200);
    }));
    save.addEventListener("click", () => {
      const a = Object.assign(document.createElement("a"), {
        href: URL.createObjectURL(new Blob([text() + "\n"], { type: "text/plain" })),
        download: (pre.dataset.log || pre.dataset.title || "logs").replace(/[^a-z0-9_-]+/gi, "-").toLowerCase() + ".txt",
      });
      a.click();
      setTimeout(() => URL.revokeObjectURL(a.href), 1000);
    });
  }

  // The server split what was there already: those build lines stay; later ones route.
  for (const pre of document.querySelectorAll("pre.log[data-split-to]")) {
    if (pre.dataset.splitDone === "1") for (const ln of pre.querySelectorAll(".ln")) kept.add(ln);
    else route(pre);
  }

  // Charts: a crosshair snaps to the nearest point, with a dot on the line and a tooltip
  // (value first, then time). Arrow keys step through points when a chart has focus.
  for (const plot of document.querySelectorAll(".plot[data-ys]")) {
    const ys = plot.dataset.ys.split(",").map((y) => y === "-" ? NaN : Number(y)), tips = JSON.parse(plot.dataset.tips), n = ys.length;
    const el = (tag, cls) => Object.assign(document.createElement(tag), { className: cls });
    const cross = el("span", "cross"), dot = el("span", "hdot"), tip = el("div", "tip"), value = el("strong", ""), at = el("span", "");
    tip.append(value, at);
    plot.append(cross, dot, tip);
    let i = -1;
    const show = (to) => {
      i = Math.max(0, Math.min(n - 1, to));
      const x = i * 100 / (n - 1);
      cross.style.left = dot.style.left = tip.style.left = x + "%";
      dot.style.top = ys[i] + "%";
      dot.hidden = Number.isNaN(ys[i]);
      value.textContent = tips[i][1];
      at.textContent = tips[i][0];
      plot.classList.add("hover");
      const w = plot.clientWidth, half = tip.offsetWidth / 2, px = x / 100 * w;
      tip.classList.toggle("l", px < half);
      tip.classList.toggle("r", px > w - half);
    };
    const hide = () => { plot.classList.remove("hover"); i = -1; };
    plot.addEventListener("pointermove", (e) => {
      const r = plot.getBoundingClientRect();
      show(Math.round((e.clientX - r.left) / r.width * (n - 1)));
    });
    plot.addEventListener("pointerleave", hide);
    plot.addEventListener("focus", () => show(n - 1));
    plot.addEventListener("blur", hide);
    plot.addEventListener("keydown", (e) => {
      if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
      e.preventDefault();
      show((i < 0 ? n - 1 : i) + (e.key === "ArrowLeft" ? -1 : 1));
    });
  }

  // Add-variables modals: add and remove rows; pasting a .env (KEY=value lines) into a
  // name field, or several such lines into a value field, fills a row per variable, like
  // Vercel. Quoted values may span lines; "export " and comments are skipped.
  const dotenv = (text) => {
    const out = [], lines = text.replace(/\r\n?/g, "\n").split("\n");
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i].trim();
      if (!line || line.startsWith("#")) continue;
      const m = line.replace(/^export\s+/, "").match(/^([A-Za-z_][A-Za-z0-9_.-]*)\s*=\s*(.*)$/);
      if (!m) return null; // not a .env: paste it as is
      let value = m[2];
      const q = value[0];
      if ((q === '"' || q === "'") && !(value.length > 1 && value.endsWith(q))) {
        while (++i < lines.length) { // a quoted value over several lines
          value += "\n" + lines[i];
          if (lines[i].trimEnd().endsWith(q)) break;
        }
        value = value.trimEnd();
      }
      if ((q === '"' || q === "'") && value.length > 1 && value.endsWith(q)) {
        value = value.slice(1, -1);
        if (q === '"') value = value.replace(/\\n/g, "\n").replace(/\\"/g, '"');
      } else value = value.replace(/\s+#.*$/, ""); // an inline comment
      out.push([m[1], value]);
    }
    return out.length ? out : null;
  };
  for (const rows of document.querySelectorAll("[data-kv-rows]")) {
    const proto = rows.querySelector(".kv-row").cloneNode(true);
    const blank = () => { const r = proto.cloneNode(true); for (const i of r.querySelectorAll("input, textarea")) i.value = ""; return r; };
    const add = (after) => { const r = blank(); after ? after.after(r) : rows.append(r); return r; };
    rows.closest("form").querySelector("[data-kv-add]")?.addEventListener("click", () => add().querySelector("input").focus());
    // Enter in a value saves, like an input; Shift+Enter adds a line.
    rows.addEventListener("keydown", (e) => { if (e.key === "Enter" && !e.shiftKey && e.target.matches("textarea")) { e.preventDefault(); e.target.form.requestSubmit(); } });
    rows.addEventListener("click", (e) => {
      const b = e.target.closest("[data-kv-remove]");
      if (b && rows.querySelectorAll(".kv-row").length > 1) b.closest(".kv-row").remove();
    });
    rows.addEventListener("paste", (e) => {
      const input = e.target.closest("input, textarea");
      if (!input) return;
      const text = e.clipboardData?.getData("text") || "";
      const isValue = input.name === "value";
      if (isValue ? text.trim().split(/\r?\n/).filter((l) => l.trim() && !l.trim().startsWith("#")).length < 2 : !text.includes("=")) return;
      const pairs = dotenv(text);
      if (!pairs) return;
      e.preventDefault();
      let row = input.closest(".kv-row");
      for (const [i, [k, v]] of pairs.entries()) {
        if (i > 0) { // the next empty row, or a new one
          let next = row.nextElementSibling;
          while (next && next.querySelector("[name=key]").value) next = next.nextElementSibling;
          row = next || add();
        }
        row.querySelector("[name=key]").value = k;
        row.querySelector("[name=value]").value = v;
        row.classList.remove("flash-in"); void row.offsetWidth; row.classList.add("flash-in");
      }
      row.querySelector("[name=value]").focus();
    });
    rows.closest("dialog")?.addEventListener("close", () => { // start fresh next time
      for (const r of [...rows.querySelectorAll(".kv-row")].slice(1)) r.remove();
      for (const i of rows.querySelectorAll("input, textarea")) i.value = "";
    });
  }

  // Switches remembered per browser: <input data-remember="key">.
  for (const input of document.querySelectorAll("input[data-remember]")) {
    const key = "tarmac:" + input.dataset.remember;
    try { input.checked = localStorage.getItem(key) === "1"; } catch {}
    input.addEventListener("change", () => { try { localStorage.setItem(key, input.checked ? "1" : "0"); } catch {} });
  }

  // Grid or list: [data-views=key] buttons switch [data-view-target=key], remembered per browser.
  for (const seg of document.querySelectorAll("[data-views]")) {
    const key = seg.dataset.views, target = document.querySelector('[data-view-target="' + key + '"]');
    if (!target) continue;
    const buttons = seg.querySelectorAll("[data-view]");
    const set = (view) => {
      target.classList.toggle("list", view === "list");
      for (const b of buttons) b.setAttribute("aria-pressed", b.dataset.view === view);
      try { localStorage.setItem("tarmac:" + key + "-view", view); } catch {}
    };
    let saved = "grid";
    try { saved = localStorage.getItem("tarmac:" + key + "-view") || "grid"; } catch {}
    set(saved);
    for (const b of buttons) b.addEventListener("click", () => set(b.dataset.view));
  }

})();
`
