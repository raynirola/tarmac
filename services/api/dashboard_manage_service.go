// Dashboard forms for services: create and delete them, and change their settings,
// variables, links, volumes, replicas, domains and alerts, or restore a backup into
// one. They run the JSON API's handlers through viaAPI (dashboard_manage.go).

package main

import (
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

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
	req := map[string]any{}
	for k, v := range body {
		req[k] = v
	}
	if p, ok := enginePresets[r.FormValue("preset")]; ok && !runsCode(kind) {
		req["cpu_limit"], req["memory_limit_mb"], req["backup_retention"] = p.CPU, p.MemoryMB, p.Backups
	}
	var svc Service
	back := pathURL(r) + "/services/new?kind=" + url.QueryEscape(kind)
	if r.FormValue("from") == "modal" {
		back = pathURL(r)
	}
	if err := s.viaAPI(r, s.handleCreateService, req, &svc); err != nil {
		done(w, r, back, err, "")
		return
	}
	// From the add-resource dialog: its variables, as references, become the
	// environment's, so every service can use them (and any can reference others).
	var added, kept []string
	if !runsCode(kind) && (len(r.Form["env"]) > 0 || len(r.Form["rec"]) > 0) {
		var err error
		if added, kept, err = s.addEnvReferences(r, svc.Name, r.Form["env"], r.Form["rec"]); err != nil {
			done(w, r, pathURL(r), err, "")
			return
		}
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
	if svc.Engine != "" && r.FormValue("from") == "modal" {
		msg = svc.Name + " is provisioning."
		if len(added) > 0 {
			msg += fmt.Sprintf(" Added %d variables to %s; services get them on their next deploy.", len(added), r.PathValue("env"))
		}
		if len(kept) > 0 {
			msg += " Already set, so left as they were: " + strings.Join(kept, ", ") + "."
		}
		done(w, r, pathURL(r), nil, msg)
		return
	}
	if svc.Engine != "" {
		msg = "Creating " + svc.Name + "; it's ready in a few seconds."
		if l := r.FormValue("link"); l != "" {
			msg += " " + l + " gets its variables once it is."
		}
	}
	to := pathURL(r) + "/" + svc.Name
	if runsCode(kind) {
		to, msg = to+"#deploy", "Created "+svc.Name+". Pick where its code comes from."
	}
	done(w, r, to, nil, msg)
}

// enginePreset is a starting size offered when adding a database, cache, queue or
// bucket from an environment's page.
type enginePreset struct {
	CPU      float64
	MemoryMB int
	Backups  int // daily backups kept
}

// enginePresets are the sizes the add-resource dialog offers, by name.
var enginePresets = map[string]enginePreset{
	"dev":   {CPU: 0.5, MemoryMB: 512, Backups: 1},
	"prod":  {CPU: 1, MemoryMB: 2048, Backups: 7},
	"scale": {CPU: 4, MemoryMB: 16384, Backups: 14},
}

// addEnvReferences sets environment-wide variables for a new engine-backed service
// called name: each key in keys as a reference to its own (${{name.KEY}}), and each
// KEY=value in recs as is. Keys the environment already has are kept, and listed.
// Nothing redeploys: services pick them up on their next deploy, once it's ready.
func (s *server) addEnvReferences(r *http.Request, name string, keys, recs []string) (added, kept []string, err error) {
	e, err := s.pathEnv(r)
	if err != nil {
		return nil, nil, err
	}
	have, err := s.variables(r.Context(), scopeEnvironment, e.ID)
	if err != nil {
		return nil, nil, err
	}
	set := map[string]string{}
	for _, k := range keys {
		set[k] = "${{" + name + "." + k + "}}"
	}
	for _, kv := range recs {
		if k, v, ok := strings.Cut(kv, "="); ok {
			set[k] = v
		}
	}
	for _, k := range slices.Sorted(maps.Keys(set)) {
		if _, ok := have[k]; ok {
			kept = append(kept, k)
			delete(set, k)
		} else {
			added = append(added, k)
		}
	}
	if len(set) == 0 {
		return added, kept, nil
	}
	if err := checkVariables(set, nil); err != nil {
		return nil, nil, err
	}
	return added, kept, s.updateVariables(r.Context(), scopeEnvironment, e.ID, set, nil)
}

// actionDeleteService deletes a service and returns to its environment.
func (s *server) actionDeleteService(w http.ResponseWriter, r *http.Request) {
	if err := s.viaAPI(r, s.handleDeleteService, nil, nil); err != nil {
		done(w, r, pathURL(r), err, "")
		return
	}
	done(w, r, envURL(r.PathValue("project"), r.PathValue("env")), nil, "Deleted "+r.PathValue("service")+".")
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

// actionAddVolume adds a volume to a service, mounted from its next deploy.
func (s *server) actionAddVolume(w http.ResponseWriter, r *http.Request) {
	mb, err := formSizeMB(r.FormValue("size_gb"))
	if err == nil {
		err = s.viaAPI(r, s.handleAddVolume, map[string]any{"path": strings.TrimSpace(r.FormValue("path")),
			"name": strings.TrimSpace(r.FormValue("name")), "size_mb": mb}, nil)
	}
	done(w, r, pathURL(r)+"#volumes", err, "Volume added; it's mounted from the next deploy.")
}

// actionScale sets how many replicas a service runs.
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

// actionUpdateVolume changes a volume's size limit.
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

// actionAddDomain adds a custom hostname to an app.
func (s *server) actionAddDomain(w http.ResponseWriter, r *http.Request) {
	err := s.viaAPI(r, s.handleAddDomain, map[string]string{"hostname": strings.TrimSpace(r.FormValue("hostname"))}, nil)
	done(w, r, pathURL(r)+"#domains", err, "Domain added.")
}

// actionAddAlert adds an alert rule: a metric over a threshold for a window of minutes,
// optionally posted to a webhook.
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

// actionRestoreBackup restores a backup into the form's service and environment, and
// returns to the form's page.
func (s *server) actionRestoreBackup(w http.ResponseWriter, r *http.Request) {
	var res struct{ Into string }
	err := s.viaAPI(r, s.handleRestore, map[string]string{"environment": r.FormValue("environment"),
		"service": strings.TrimSpace(r.FormValue("service"))}, &res)
	done(w, r, backTo(r, "/")+"#backups", err, "Restored backup "+r.PathValue("id")+" into "+res.Into+".")
}
