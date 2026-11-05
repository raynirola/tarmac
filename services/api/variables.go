package main

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"tarmac/api/engines"
)

var (
	envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// ${{service.VAR}} reads another service's variable in the same environment;
	// ${{shared.VAR}} reads a project-wide one.
	refPattern = regexp.MustCompile(`\$\{\{\s*([a-z0-9-]+)\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)
)

// maxRefDepth bounds chains of references between services, which also stops cycles.
const maxRefDepth = 3

// serviceEnv resolves a service's environment. Later sources win:
// project (shared) → environment → linked services → the service's own → platform.
// Then ${{...}} references in values are resolved; failures are reported per variable.
func (s *server) serviceEnv(ctx context.Context, svc Service) ([]EnvVar, error) {
	return s.resolveEnv(ctx, svc, 0)
}

func (s *server) resolveEnv(ctx context.Context, svc Service, depth int) ([]EnvVar, error) {
	byKey := map[string]EnvVar{}
	add := func(vars map[string]string, source string) {
		for k, v := range vars {
			byKey[k] = EnvVar{Key: k, Value: v, Source: source}
		}
	}
	for _, scope := range []struct{ col, id, source string }{
		{scopeProject, svc.env.project.ID, "project"},
		{scopeEnvironment, svc.env.ID, "environment"},
	} {
		vars, err := s.variables(ctx, scope.col, scope.id)
		if err != nil {
			return nil, err
		}
		add(vars, scope.source)
	}
	links, err := s.links(ctx, svc)
	if err != nil {
		return nil, err
	}
	for _, l := range links {
		add(linkEnv(l.target, l.Prefix), "link:"+l.Target)
	}
	own, err := s.variables(ctx, scopeService, svc.ID)
	if err != nil {
		return nil, err
	}
	add(own, "service")

	platform := map[string]string{
		"PORT":                strconv.Itoa(svc.listenPort()),
		"TARMAC_PROJECT":      svc.env.project.Name,
		"TARMAC_ENVIRONMENT":  svc.env.Name,
		"TARMAC_SERVICE":      svc.Name,
		"TARMAC_PRIVATE_HOST": svc.Name,
	}
	if svc.Domain != "" {
		platform["TARMAC_PUBLIC_URL"] = s.appURL(svc.Domain)
	}
	add(platform, "platform")

	env := make([]EnvVar, 0, len(byKey))
	for _, k := range slices.Sorted(maps.Keys(byKey)) {
		v := byKey[k]
		if refPattern.MatchString(v.Value) {
			v.Raw = v.Value
			v.Value = refPattern.ReplaceAllStringFunc(v.Raw, func(ref string) string {
				m := refPattern.FindStringSubmatch(ref)
				val, problem := s.refValue(ctx, svc, m[1], m[2], depth)
				if problem != "" && v.Problem == "" {
					v.Problem = ref + ": " + problem
				}
				return val
			})
		}
		env = append(env, v)
	}
	return env, nil
}

// refValue resolves ${{name.key}} for svc: a project-wide variable for "shared", else a
// variable of the service called name in svc's environment. Engine-backed services
// offer the variables they'd inject when linked, so no link is needed to reference them.
func (s *server) refValue(ctx context.Context, svc Service, name, key string, depth int) (string, string) {
	if name == "shared" {
		vars, err := s.variables(ctx, scopeProject, svc.env.project.ID)
		if err != nil {
			return "", err.Error()
		}
		if v, ok := vars[key]; ok {
			return v, ""
		}
		return "", "no shared variable " + key
	}
	if name == svc.Name {
		return "", "a service can't reference its own variables"
	}
	target, err := s.getService(ctx, svc.env, name)
	if err != nil {
		return "", fmt.Sprintf("no service named %s in %s", name, svc.env.Name)
	}
	if target.engineBacked() {
		if v, ok := linkEnv(target, "")[key]; ok {
			return v, ""
		}
		return "", fmt.Sprintf("%s doesn't provide %s", name, key)
	}
	if depth >= maxRefDepth {
		return "", "references nest too deeply (or form a cycle)"
	}
	env, err := s.resolveEnv(ctx, target, depth+1)
	if err != nil {
		return "", err.Error()
	}
	for _, v := range env {
		if v.Key == key {
			if v.Problem != "" {
				return "", v.Problem
			}
			return v.Value, ""
		}
	}
	return "", fmt.Sprintf("%s has no variable %s", name, key)
}

// linkEnv is what an engine-backed service injects into a service linked to it.
// Services reach it on their environment's private network by its name.
func linkEnv(target Service, prefix string) map[string]string {
	e, ok := engines.Get(target.Engine)
	if !ok {
		return nil
	}
	port := e.Container(target.Version, target.Credentials).Port
	env := e.AppEnv(target.Credentials, target.Name, port)
	if rep, ok := e.(engines.Replicable); ok && target.ReadReplicas > 0 {
		maps.Copy(env, rep.ReplicaEnv(target.Credentials, replicaHost(target), port))
	}
	if pool, ok := e.(engines.Poolable); ok && poolingOn(target) {
		maps.Copy(env, pool.PoolerEnv(target.Credentials, poolerHost(target), port))
	}
	if prefix == "" {
		return env
	}
	prefixed := make(map[string]string, len(env))
	for k, v := range env {
		prefixed[prefix+"_"+k] = v
	}
	return prefixed
}

// handleGetVariables lists a scope's variables. For a service that's everything it
// gets, with sources; for a project or environment, just the ones set there.
func (s *server) handleGetVariables(scope string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := need(r.Context(), roleDeveloper); err != nil { // values are secrets
			writeErr(w, err)
			return
		}
		if scope == scopeService {
			svc, err := s.pathService(r)
			if err != nil {
				writeErr(w, err)
				return
			}
			env, err := s.serviceEnv(r.Context(), svc)
			if err != nil {
				writeErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, env)
			return
		}
		id, source, err := s.pathScope(r, scope)
		if err != nil {
			writeErr(w, err)
			return
		}
		vars, err := s.variables(r.Context(), scope, id)
		if err != nil {
			writeErr(w, err)
			return
		}
		env := []EnvVar{}
		for _, k := range slices.Sorted(maps.Keys(vars)) {
			env = append(env, EnvVar{Key: k, Value: vars[k], Source: source})
		}
		writeJSON(w, http.StatusOK, env)
	}
}

// pathScope resolves the project or environment a variables request is about.
func (s *server) pathScope(r *http.Request, scope string) (id, source string, err error) {
	if scope == scopeProject {
		p, err := s.pathProject(r)
		return p.ID, "project", err
	}
	e, err := s.pathEnv(r)
	return e.ID, "environment", err
}

// handleUpdateVariables applies {"set": {...}, "unset": [...]} to a scope, then redeploys
// every live app and worker the change reaches, and returns those deployments.
func (s *server) handleUpdateVariables(scope string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Set   map[string]string `json:"set"`
			Unset []string          `json:"unset"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, err)
			return
		}
		if err := checkVariables(req.Set, req.Unset); err != nil {
			writeErr(w, err)
			return
		}
		ctx := context.WithoutCancel(r.Context())

		var id string
		var affected []Service
		var err error
		switch scope {
		case scopeProject:
			var p Project
			if p, err = s.pathProject(r); err == nil {
				id = p.ID
				for _, e := range p.Environments {
					var svcs []Service
					if svcs, err = s.listServices(ctx, e); err != nil {
						break
					}
					affected = append(affected, svcs...)
				}
			}
		case scopeEnvironment:
			var e Environment
			if e, err = s.pathEnv(r); err == nil {
				id = e.ID
				affected, err = s.listServices(ctx, e)
			}
		default:
			var svc Service
			if svc, err = s.pathService(r); err == nil {
				id, affected = svc.ID, []Service{svc}
			}
		}
		if err == nil {
			err = s.updateVariables(ctx, scope, id, req.Set, req.Unset)
		}
		if err != nil {
			writeErr(w, err)
			return
		}

		changed := append(slices.Sorted(maps.Keys(req.Set)), prefixAll("-", req.Unset)...)
		auditNote(ctx, "variables", changed) // names only
		reason := "variables changed (" + strings.Join(changed, ", ") + ")"
		deployments := []*Deployment{}
		for _, svc := range affected {
			if svc.engineBacked() {
				continue
			}
			d, err := s.release(ctx, svc, reason)
			if err != nil {
				writeErr(w, err)
				return
			}
			if d != nil {
				deployments = append(deployments, d)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"deployments": deployments})
	}
}

func checkVariables(set map[string]string, unset []string) error {
	if len(set) == 0 && len(unset) == 0 {
		return badRequestf("nothing to change")
	}
	for k := range set {
		if err := checkVariableKey(k); err != nil {
			return err
		}
	}
	for _, k := range unset {
		if err := checkVariableKey(k); err != nil {
			return err
		}
	}
	return nil
}

func checkVariableKey(k string) error {
	if !envKeyPattern.MatchString(k) {
		return badRequestf("%q isn't a valid variable name (letters, digits and _, not starting with a digit)", k)
	}
	if k == "PORT" || strings.HasPrefix(k, "TARMAC_") {
		return badRequestf("%s is set by the platform", k)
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
// values don't show up in process listings. An env file holds one line per variable,
// so values with newlines (a private key, a certificate) stay out of it: dockerCmd
// passes those as -e KEY, with the value in the docker client's own environment.
func writeEnvFile(env map[string]string) (path string, cleanup func(), err error) {
	f, err := os.CreateTemp("", "tarmac-env-*")
	if err != nil {
		return "", nil, err
	}
	multiline := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		if strings.ContainsAny(env[k], "\r\n") {
			multiline[k] = env[k]
			continue
		}
		fmt.Fprintf(f, "%s=%s\n", k, env[k])
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", nil, err
	}
	if len(multiline) > 0 {
		multilineEnv.Store(f.Name(), multiline)
	}
	return f.Name(), func() { multilineEnv.Delete(f.Name()); os.Remove(f.Name()) }, nil
}

// multilineEnv holds, per env file, the values it can't: env file path → key → value.
var multilineEnv sync.Map

// withMultilineEnv adds -e KEY after each --env-file whose file left values out, and
// returns those values as environment entries for the docker client to pass on.
func withMultilineEnv(args []string) ([]string, []string) {
	var env []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "--env-file" {
			continue
		}
		m, ok := multilineEnv.Load(args[i+1])
		if !ok {
			continue
		}
		vals := m.(map[string]string)
		extra := make([]string, 0, 2*len(vals))
		for _, k := range slices.Sorted(maps.Keys(vals)) {
			extra, env = append(extra, "-e", k), append(env, k+"="+vals[k])
		}
		args = slices.Insert(slices.Clone(args), i+2, extra...)
		i += 1 + len(extra)
	}
	return args, env
}
