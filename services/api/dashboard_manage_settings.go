// The service settings form: start command, schedule, healthcheck, backups, replicas,
// autoscaling, resource limits, failover and engine settings, each sent only when its
// field is on the form. It runs the JSON API's update handler through viaAPI
// (dashboard_manage.go).

package main

import (
	"context"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
)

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
	set, err := readServiceSettings(r.PostForm, svc.Settings)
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

// serviceSettingsForm reads optional fields from a settings form. A field that isn't
// on the form reads as nil; one that doesn't parse sets err, the last such field's.
type serviceSettingsForm struct {
	form url.Values
	err  error
}

// str is the trimmed text of field key, or nil when the form doesn't have it.
func (f *serviceSettingsForm) str(key string) *string {
	if !f.form.Has(key) {
		return nil
	}
	v := strings.TrimSpace(f.form.Get(key))
	return &v
}

// num is field key as a whole number, or nil when the form doesn't have it or it's
// empty.
func (f *serviceSettingsForm) num(key string) *int {
	v := f.str(key)
	if v == nil || *v == "" {
		return nil
	}
	n, perr := strconv.Atoi(*v)
	if perr != nil {
		f.err = badRequestf("%s: a whole number, please", strings.ReplaceAll(key, "_", " "))
	}
	return &n
}

// readServiceSettings reads the settings a form changes; current is the service's
// engine settings in effect, so only those that differ are sent. The error is the last
// field that didn't parse.
func readServiceSettings(form url.Values, current map[string]string) (serviceSettings, error) {
	f := &serviceSettingsForm{form: form}
	set := serviceSettings{StartCommand: f.str("start_command"), PreDeploy: f.str("pre_deploy"), Schedule: f.str("schedule"),
		HealthcheckPath: f.str("healthcheck_path"), BackupSchedule: f.str("backup_schedule"),
		Replicas: f.num("replicas"), BackupRetention: f.num("backup_retention"), ReadReplicas: f.num("read_replicas"),
		SleepAfter: f.num("sleep_after_s")}
	f.autoscaling(&set)
	f.limits(&set)
	for k, v := range form {
		if key, ok := strings.CutPrefix(k, "setting."); ok && strings.TrimSpace(v[0]) != current[key] {
			if set.Settings == nil {
				set.Settings = map[string]string{}
			}
			set.Settings[key] = strings.TrimSpace(v[0])
		}
	}
	return set, f.err
}

// autoscaling reads the Scaling section's autoscale form into set: its bounds and
// targets when autoscale=1, otherwise a max of 0, which turns it off.
func (f *serviceSettingsForm) autoscaling(set *serviceSettings) {
	if !f.form.Has("autoscale_form") { // the Scaling section: off sets max to 0
		return
	}
	zero := 0
	if f.form.Get("autoscale") != "1" {
		set.MaxReplicas = &zero
		return
	}
	set.MinReplicas, set.MaxReplicas, set.TargetCPU = f.num("min_replicas"), f.num("max_replicas"), f.num("target_cpu")
	if f.form.Has("target_rps") {
		set.TargetRPS = f.num("target_rps")
		if set.TargetRPS == nil {
			set.TargetRPS = &zero // emptied: stop scaling on requests
		}
	}
}

// limits reads the CPU and memory limits (empty resets each to the default) and
// failover into set.
func (f *serviceSettingsForm) limits(set *serviceSettings) {
	if f.form.Has("cpu_limit") { // empty resets to the default
		v, perr := strconv.ParseFloat(cmpOr(strings.TrimSpace(f.form.Get("cpu_limit")), "0"), 64)
		if perr != nil {
			f.err = badRequestf("CPU: a number of cores, like 0.5 or 2")
		}
		set.CPULimit = &v
	}
	if f.form.Has("memory_limit_mb") {
		v, perr := strconv.Atoi(cmpOr(strings.TrimSpace(f.form.Get("memory_limit_mb")), "0"))
		if perr != nil {
			f.err = badRequestf("memory: a whole number of MB")
		}
		set.MemoryLimitMB = &v
	}
	if f.form.Has("failover") {
		v := f.form.Get("failover") == "1"
		set.Failover = &v
	}
}
