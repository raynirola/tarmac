// Variables: what a service's environment resolves to (shared, environment, linked
// and its own variables, then the platform's, with ${{...}} references between
// services), the variables API, and env files that carry variables to containers
// without putting them on a command line. Their storage is in store_variables.go.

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

// envKeyPattern is what variable names look like; refPattern matches a reference.
var (
	envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// ${{service.VAR}} reads another service's variable in the same environment;
	// ${{shared.VAR}} reads a project-wide one.
	refPattern = regexp.MustCompile(`\$\{\{\s*([a-z0-9-]+)\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)
)

// errUnreadable is a reference's problem when the variables it reads couldn't be read.
const errUnreadable = "couldn't be read right now; try again in a moment"

// maxRefDepth bounds chains of references between services, which also stops cycles.
const maxRefDepth = 3

// serviceEnv resolves a service's environment. Later sources win:
// project (shared) → environment → linked services → the service's own → platform.
// Then ${{...}} references in values are resolved; failures are reported per variable.
func (s *server) serviceEnv(ctx context.Context, svc Service) ([]EnvVar, error) {
	return s.resolveEnv(ctx, svc, 0)
}

// resolveEnv is serviceEnv for a service reached through depth references.
func (s *server) resolveEnv(ctx context.Context, svc Service, depth int) ([]EnvVar, error) {
	byKey, err := s.envSources(ctx, svc)
	if err != nil {
		return nil, err
	}
	env := make([]EnvVar, 0, len(byKey))
	for _, k := range slices.Sorted(maps.Keys(byKey)) {
		v := byKey[k]
		if refPattern.MatchString(v.Value) {
			v.Raw = v.Value
			v.Value = refPattern.ReplaceAllStringFunc(v.Raw, func(ref string) string {
				m := refPattern.FindStringSubmatch(ref)
				val, problem, secret := s.refValue(ctx, svc, m[1], m[2], depth)
				if problem != "" && v.Problem == "" {
					v.Problem = ref + ": " + problem
				}
				v.Secret = v.Secret || secret // what references a secret is hidden with it
				return val
			})
		}
		env = append(env, v)
	}
	return env, nil
}

// envSources merges a service's variables by key, later sources winning: project
// (shared) → environment → the service's own → platform. References
// are left as they are. A preview of a protected environment gets no secret shared
// variables (withholdsSharedSecrets).
func (s *server) envSources(ctx context.Context, svc Service) (map[string]EnvVar, error) {
	byKey := map[string]EnvVar{}
	add := func(vars map[string]string, secret map[string]bool, source string) {
		for k, v := range vars {
			byKey[k] = EnvVar{Key: k, Value: v, Source: source, Secret: secret[k]}
		}
	}
	for _, scope := range []struct{ col, id, source string }{
		{scopeProject, svc.env.project.ID, "project"},
		{scopeEnvironment, svc.env.ID, "environment"},
		{scopeService, svc.ID, "service"},
	} {
		vars, err := s.variables(ctx, scope.col, scope.id)
		if err != nil {
			return nil, err
		}
		secret, err := s.secretVariables(ctx, scope.col, scope.id)
		if err != nil {
			return nil, err
		}
		if scope.col == scopeProject && len(secret) > 0 {
			if vars, err = s.withoutSharedSecrets(ctx, svc.env, vars, secret); err != nil {
				return nil, err
			}
		}
		add(vars, secret, scope.source)
	}
	add(s.platformEnv(svc), nil, "platform")
	return byKey, nil
}

// errSharedSecretWithheld is why a preview of a protected environment can't reference
// a secret shared variable.
const errSharedSecretWithheld = "secret shared variables aren't given to previews of a protected environment"

// withholdsSharedSecrets says whether environment e gets no secret shared variables: it
// is a pull request preview of a protected environment, which anyone who can push a
// branch can deploy to.
func (s *server) withholdsSharedSecrets(ctx context.Context, e Environment) (bool, error) {
	return s.previewOfProtected(ctx, e)
}

// withoutSharedSecrets is the project's variables vars less its secret ones, by secret,
// if environment e withholds them (withholdsSharedSecrets); else vars.
func (s *server) withoutSharedSecrets(ctx context.Context, e Environment, vars map[string]string, secret map[string]bool) (map[string]string, error) {
	withheld, err := s.withholdsSharedSecrets(ctx, e)
	if err != nil || !withheld {
		return vars, err
	}
	return notSecret(vars, secret), nil
}

// notSecret is vars less the keys secret marks.
func notSecret(vars map[string]string, secret map[string]bool) map[string]string {
	out := make(map[string]string, len(vars))
	for k, v := range vars {
		if !secret[k] {
			out[k] = v
		}
	}
	return out
}

// hideSecrets blanks the values of secret variables, for showing them.
func hideSecrets(env []EnvVar) []EnvVar {
	for i := range env {
		if env[i].Secret {
			env[i].Value, env[i].Raw = "", ""
		}
	}
	return env
}

// platformEnv is what the platform sets for every service: its port, names, private
// host and, for an app with a domain, its public URL.
func (s *server) platformEnv(svc Service) map[string]string {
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
	return platform
}

// refValue resolves ${{name.key}} for svc: a project-wide variable for "shared", else a
// variable of the service called name in svc's environment. Engine-backed services
// offer the variables they'd inject when linked, so no link is needed to reference them.
// It returns the value, what's wrong if it can't be resolved, and whether the value is
// secret (so what references it is hidden too).
func (s *server) refValue(ctx context.Context, svc Service, name, key string, depth int) (string, string, bool) {
	if name == "shared" {
		vars, err := s.variables(ctx, scopeProject, svc.env.project.ID)
		if err != nil {
			return "", errUnreadable, false
		}
		secret, err := s.secretVariables(ctx, scopeProject, svc.env.project.ID)
		if err != nil {
			return "", errUnreadable, false
		}
		if v, ok := vars[key]; ok {
			if secret[key] {
				if withheld, err := s.withholdsSharedSecrets(ctx, svc.env); err != nil {
					return "", errUnreadable, false
				} else if withheld {
					return "", errSharedSecretWithheld, false
				}
			}
			return v, "", secret[key]
		}
		return "", "no shared variable " + key, false
	}
	if name == svc.Name {
		return "", "a service can't reference its own variables", false
	}
	target, err := s.getService(ctx, svc.env, name)
	if err != nil {
		return "", fmt.Sprintf("no service named %s in %s", name, svc.env.Name), false
	}
	if target.engineBacked() {
		if v, ok := engineEnv(target)[key]; ok {
			return v, "", false
		}
		return "", fmt.Sprintf("%s doesn't provide %s", name, key), false
	}
	if depth >= maxRefDepth {
		return "", "references nest too deeply (or form a cycle)", false
	}
	env, err := s.resolveEnv(ctx, target, depth+1)
	if err != nil {
		return "", errUnreadable, false
	}
	for _, v := range env {
		if v.Key == key {
			if v.Problem != "" {
				return "", v.Problem, v.Secret
			}
			return v.Value, "", v.Secret
		}
	}
	return "", fmt.Sprintf("%s has no variable %s", name, key), false
}

// engineEnv is what an engine-backed service offers for reference: its connection
// variables, and its read replicas' and pooler's when it has them. Services reach it
// on their environment's private network by its name.
func engineEnv(target Service) map[string]string {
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
	return env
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
			writeJSON(w, http.StatusOK, hideSecrets(env))
			return
		}
		id, source, err := s.pathScope(r, scope)
		if err != nil {
			writeErr(w, err)
			return
		}
		vars, err := s.variables(r.Context(), scope, id)
		var secret map[string]bool
		if err == nil {
			secret, err = s.secretVariables(r.Context(), scope, id)
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		env := []EnvVar{}
		for _, k := range slices.Sorted(maps.Keys(vars)) {
			env = append(env, EnvVar{Key: k, Value: vars[k], Source: source, Secret: secret[k]})
		}
		writeJSON(w, http.StatusOK, hideSecrets(env))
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
		var req variablesRequest
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, err)
			return
		}
		if err := checkVariables(req.Set, req.Unset); err != nil {
			writeErr(w, err)
			return
		}

		ctx := context.WithoutCancel(r.Context())
		id, affected, err := s.variablesTarget(ctx, r, scope)
		var secret map[string]bool
		if err == nil {
			secret, err = s.secretFlags(ctx, scope, id, req)
		}
		if err == nil {
			err = s.updateVariablesSecret(ctx, scope, id, req.Set, secret, req.Unset)
		}
		if err != nil {
			writeErr(w, err)
			return
		}

		changed := append(slices.Sorted(maps.Keys(req.Set)), prefixAll("-", req.Unset)...)
		auditNote(ctx, "variables", changed) // names only
		deployments, err := s.releaseAffected(ctx, affected, "variables changed ("+strings.Join(changed, ", ")+")")
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deployments": deployments})
	}
}

// secretFlags decides which of the variables a request sets are secret: those it names in
// Secret, and those already secret that it doesn't name in NotSecret, so setting a secret
// again (a rotated key) keeps it hidden unless asked otherwise.
func (s *server) secretFlags(ctx context.Context, scope, id string, req variablesRequest) (map[string]bool, error) {
	secret := map[string]bool{}
	for _, k := range append(slices.Clone(req.Secret), req.NotSecret...) {
		if _, ok := req.Set[k]; !ok {
			return nil, badRequestf("%s isn't among the variables set", k)
		}
	}
	for _, k := range req.Secret {
		if slices.Contains(req.NotSecret, k) {
			return nil, badRequestf("%s can't be both secret and not", k)
		}
		secret[k] = true
	}
	if len(req.Set) > len(req.Secret) {
		was, err := s.secretVariables(ctx, scope, id)
		if err != nil {
			return nil, err
		}
		for k := range req.Set {
			if was[k] && !slices.Contains(req.NotSecret, k) {
				secret[k] = true
			}
		}
	}
	return secret, nil
}

// variablesTarget resolves the scope a variables request changes: the ID of its project,
// environment or service, and the services the change reaches.
func (s *server) variablesTarget(ctx context.Context, r *http.Request, scope string) (id string, affected []Service, err error) {
	switch scope {
	case scopeProject:
		p, err := s.pathProject(r)
		if err != nil {
			return "", nil, err
		}
		for _, e := range p.Environments {
			svcs, err := s.listServices(ctx, e)
			if err != nil {
				return p.ID, affected, err
			}
			affected = append(affected, svcs...)
		}
		return p.ID, affected, nil
	case scopeEnvironment:
		e, err := s.pathEnv(r)
		if err != nil {
			return "", nil, err
		}
		affected, err = s.listServices(ctx, e)
		return e.ID, affected, err
	default:
		svc, err := s.pathService(r)
		if err != nil {
			return "", nil, err
		}
		return svc.ID, []Service{svc}, nil
	}
}

// releaseAffected redeploys, for reason, each of svcs that runs code and has a live
// deployment, and returns the deployments started. It stops at the first failure.
func (s *server) releaseAffected(ctx context.Context, svcs []Service, reason string) ([]*Deployment, error) {
	deployments := []*Deployment{}
	for _, svc := range svcs {
		if svc.engineBacked() {
			continue
		}
		d, err := s.release(ctx, svc, reason)
		if err != nil {
			return deployments, err
		}
		if d != nil {
			deployments = append(deployments, d)
		}
	}
	return deployments, nil
}

// checkVariables validates a variables change: something to change, and only names
// users may set.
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

// checkVariableKey fails with a 400 error unless k is a valid variable name that the
// platform doesn't set itself (PORT, TARMAC_*).
func checkVariableKey(k string) error {
	if !envKeyPattern.MatchString(k) {
		return badRequestf("%q isn't a valid variable name (letters, digits and _, not starting with a digit)", k)
	}
	if k == "PORT" || strings.HasPrefix(k, "TARMAC_") {
		return badRequestf("%s is set by the platform", k)
	}
	return nil
}

// prefixAll is ss with prefix before each string.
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
// passes those as -e KEY, with the value in the docker client's own environment, and
// the Engine API runtime reads them from multilineEnv (runtime_engine.go).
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
// returns those values as environment entries for the docker client to pass on (or,
// under a name the client reads itself, passes them in place: passEnv).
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
			flags, kv := passEnv(k, vals[k])
			extra = append(extra, flags...)
			if kv != "" {
				env = append(env, kv)
			}
		}
		args = slices.Insert(slices.Clone(args), i+2, extra...)
		i += 1 + len(extra)
	}
	return args, env
}
