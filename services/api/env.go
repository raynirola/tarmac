package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"neocloud/api/engines"
)

var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// EnvVar is one variable an app's containers get, and where it came from.
type EnvVar struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Source string `json:"source"` // "app", "database:<name>" or "platform"
}

// appEnv returns an app's environment: variables from attached databases, then the
// app's own variables (which override them), then PORT, which the platform owns.
func (s *server) appEnv(ctx context.Context, project string) ([]EnvVar, error) {
	byKey := map[string]EnvVar{}
	atts, err := s.attachments(ctx, project)
	if err != nil {
		return nil, err
	}
	for _, a := range atts {
		for k, v := range attachmentEnv(a.db, a.Prefix) {
			byKey[k] = EnvVar{k, v, "database:" + a.Database}
		}
	}
	vars, err := s.envVars(ctx, project)
	if err != nil {
		return nil, err
	}
	for k, v := range vars {
		byKey[k] = EnvVar{k, v, "app"}
	}
	byKey["PORT"] = EnvVar{"PORT", strconv.Itoa(appPort), "platform"}

	env := make([]EnvVar, 0, len(byKey))
	for _, v := range byKey {
		env = append(env, v)
	}
	sort.Slice(env, func(i, j int) bool { return env[i].Key < env[j].Key })
	return env, nil
}

// attachmentEnv is what a database injects into an app it's attached to.
// Apps reach it on their private network by its name.
func attachmentEnv(d Database, prefix string) map[string]string {
	e, ok := engines.Get(d.Engine)
	if !ok {
		return nil
	}
	env := e.AppEnv(d.Credentials, d.Name, e.Container(d.Version, d.Credentials).Port)
	if prefix == "" {
		return env
	}
	prefixed := make(map[string]string, len(env))
	for k, v := range env {
		prefixed[prefix+"_"+k] = v
	}
	return prefixed
}

// release redeploys an app's live image so a config change takes effect. It returns
// nil if nothing is live yet; the app's next deploy picks the change up.
func (s *server) release(ctx context.Context, project, reason string) (*Deployment, error) {
	if _, err := s.liveDeployment(ctx, project); errors.Is(err, errNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	d, err := s.createDeployment(ctx, project, newID())
	if err != nil {
		return nil, err
	}
	go s.runDeployment(d, "", reason)
	return &d, nil
}

func (s *server) handleGetEnv(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if exists, err := s.projectExists(r.Context(), name); err != nil {
		writeErr(w, err)
		return
	} else if !exists {
		writeErr(w, notFoundf("no app named %s", name))
		return
	}
	env, err := s.appEnv(r.Context(), name)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, env)
}

// handleUpdateEnv applies {"set": {...}, "unset": [...]} and redeploys the app if it's live.
func (s *server) handleUpdateEnv(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !namePattern.MatchString(name) {
		writeErr(w, badRequestf("invalid app name %q", name))
		return
	}
	var req struct {
		Set   map[string]string `json:"set"`
		Unset []string          `json:"unset"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, badRequestf("invalid JSON: %v", err))
		return
	}
	for k, v := range req.Set {
		if err := checkEnvKey(k); err != nil {
			writeErr(w, err)
			return
		}
		if strings.ContainsAny(v, "\r\n") {
			writeErr(w, badRequestf("%s: values can't contain newlines yet", k))
			return
		}
	}
	for _, k := range req.Unset {
		if err := checkEnvKey(k); err != nil {
			writeErr(w, err)
			return
		}
	}
	if len(req.Set) == 0 && len(req.Unset) == 0 {
		writeErr(w, badRequestf("nothing to change"))
		return
	}

	ctx := r.Context()
	if err := s.ensureProject(ctx, name); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.updateEnv(ctx, name, req.Set, req.Unset); err != nil {
		writeErr(w, err)
		return
	}
	changed := append(slices.Sorted(maps.Keys(req.Set)), prefixAll("-", req.Unset)...)
	reason := "environment changed (" + strings.Join(changed, ", ") + ")"
	d, err := s.release(context.WithoutCancel(ctx), name, reason)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deployment": d})
}

func checkEnvKey(k string) error {
	if !envKeyPattern.MatchString(k) {
		return badRequestf("%q isn't a valid variable name (letters, digits and _, not starting with a digit)", k)
	}
	if k == "PORT" {
		return badRequestf("PORT is set by the platform")
	}
	return nil
}

func prefixAll(prefix string, ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = prefix + s
	}
	return out
}

// writeEnvFile writes env to a private temp file for `docker run --env-file`, so
// values don't show up in process listings.
func writeEnvFile(env map[string]string) (path string, cleanup func(), err error) {
	f, err := os.CreateTemp("", "neo-env-*")
	if err != nil {
		return "", nil, err
	}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		fmt.Fprintf(f, "%s=%s\n", k, env[k])
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", nil, err
	}
	return f.Name(), func() { os.Remove(f.Name()) }, nil
}

// apiError is an error with an HTTP status and a message safe to show users.
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

func badRequestf(format string, args ...any) error {
	return &apiError{http.StatusBadRequest, fmt.Sprintf(format, args...)}
}

func notFoundf(format string, args ...any) error {
	return &apiError{http.StatusNotFound, fmt.Sprintf(format, args...)}
}

func conflictf(format string, args ...any) error {
	return &apiError{http.StatusConflict, fmt.Sprintf(format, args...)}
}

func writeErr(w http.ResponseWriter, err error) {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		httpError(w, ae.status, ae.msg)
	case errors.Is(err, errNotFound):
		httpError(w, http.StatusNotFound, "not found")
	default:
		httpError(w, http.StatusInternalServerError, err.Error())
	}
}
