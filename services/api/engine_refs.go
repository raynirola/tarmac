// How services use databases, caches, queues and buckets: by reference. A new
// engine-backed service adds its connection variables to its environment as
// references (DATABASE_URL=${{postgres.DATABASE_URL}}), so every service there gets
// them; any service can also reference one in its own variables. A service "uses" an
// engine when one of its variables, wherever set, references it. Those are the
// services redeployed when the engine becomes ready or what it offers changes (its
// password, replicas, pooling).

package main

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
)

// engineRef is the reference to variable key of the engine-backed service name.
func engineRef(name, key string) string { return "${{" + name + "." + key + "}}" }

// engineKeys are the variables the engine-backed service target offers, sorted.
func engineKeys(target Service) []string { return slices.Sorted(maps.Keys(engineEnv(target))) }

// addEngineReferences sets environment-wide variables in e that reference the
// engine-backed service name: one for each key in keys, which nil means all it offers.
// Keys e already has are kept, and returned as kept. Nothing redeploys.
func (s *server) addEngineReferences(ctx context.Context, e Environment, target Service, keys []string) (added, kept []string, err error) {
	if keys == nil {
		keys = engineKeys(target)
	}
	have, err := s.variables(ctx, scopeEnvironment, e.ID)
	if err != nil {
		return nil, nil, err
	}
	set := map[string]string{}
	for _, k := range keys {
		if _, ok := have[k]; ok {
			kept = append(kept, k)
		} else {
			set[k] = engineRef(target.Name, k)
			added = append(added, k)
		}
	}
	if len(set) == 0 {
		return added, kept, nil
	}
	if err := checkVariables(set, nil); err != nil {
		return nil, nil, err
	}
	return added, kept, s.updateVariables(ctx, scopeEnvironment, e.ID, set, nil)
}

// dropEngineReferences removes the environment-wide variables of e that are exactly a
// reference to the engine-backed service name, as addEngineReferences made them.
func (s *server) dropEngineReferences(ctx context.Context, e Environment, name string) error {
	have, err := s.variables(ctx, scopeEnvironment, e.ID)
	if err != nil {
		return err
	}
	var unset []string
	for k, v := range have {
		if strings.HasPrefix(v, "${{"+name+".") && strings.HasSuffix(v, "}}") && strings.Count(v, "${{") == 1 {
			unset = append(unset, k)
		}
	}
	if len(unset) == 0 {
		return nil
	}
	return s.updateVariables(ctx, scopeEnvironment, e.ID, nil, unset)
}

// engineUse is a service that uses an engine-backed one: the variables of it that
// reference the engine, and the levels they're set at (project, environment, service).
type engineUse struct {
	Service Service
	Keys    []string
	From    []string
}

// usesOf lists the services in target's environment that run code and have a
// variable (project-wide, environment-wide or their own) referencing target.
func (s *server) usesOf(ctx context.Context, target Service) ([]engineUse, error) {
	all, err := s.listServices(ctx, target.env)
	if err != nil {
		return nil, err
	}
	mark := "${{" + target.Name + "."
	var uses []engineUse
	for _, svc := range all {
		if !runsCode(svc.Type) {
			continue
		}
		svc.env = target.env
		vars, err := s.envSources(ctx, svc)
		if err != nil {
			return nil, err
		}
		u := engineUse{Service: svc}
		for _, k := range slices.Sorted(maps.Keys(vars)) {
			if v := vars[k]; strings.Contains(v.Value, mark) {
				u.Keys = append(u.Keys, k)
				if !slices.Contains(u.From, v.Source) {
					u.From = append(u.From, v.Source)
				}
			}
		}
		if len(u.Keys) > 0 {
			uses = append(uses, u)
		}
	}
	return uses, nil
}

// usersOf is usesOf's services.
func (s *server) usersOf(ctx context.Context, target Service) ([]Service, error) {
	uses, err := s.usesOf(ctx, target)
	var users []Service
	for _, u := range uses {
		users = append(users, u.Service)
	}
	return users, err
}

// engineVar is one variable an engine offers, and whether its environment has it as a
// reference to the engine.
type engineVar struct {
	Key   string
	Value string // left empty for a viewer who can't read values
	InEnv bool
}

// engineVars lists the variables an engine offers (keys) for its page: connection URLs
// first, then each kind of client's (Laravel's DB_*, libpq's PG*), host, port and
// credentials, S3's, and replicas' and pooling's, alphabetically within each; envVars are
// its environment's variables, for InEnv.
func engineVars(name string, keys []string, values, envVars map[string]string) []engineVar {
	rank := func(k string) int {
		switch {
		case strings.Contains(k, "READ") || strings.Contains(k, "POOL"):
			return 5
		case strings.HasSuffix(k, "_URL") || strings.HasSuffix(k, "_URI"):
			return 0
		case strings.HasPrefix(k, "DB_"):
			return 1
		case strings.HasPrefix(k, "PG"):
			return 2
		case strings.HasPrefix(k, "AWS_") || strings.HasPrefix(k, "S3_"):
			return 4
		}
		return 3
	}
	sorted := slices.Clone(keys)
	slices.SortStableFunc(sorted, func(a, b string) int {
		if c := cmp.Compare(rank(a), rank(b)); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	out := make([]engineVar, 0, len(sorted))
	for _, k := range sorted {
		v, ok := envVars[k]
		out = append(out, engineVar{Key: k, Value: values[k], InEnv: ok && strings.Contains(v, "${{"+name+".")})
	}
	return out
}

// releaseUsersOfEngine redeploys every live service that uses the engine-backed
// service svc, saying reason, so they get its changed variables. It stops at the
// first failure.
func (s *server) releaseUsersOfEngine(ctx context.Context, svc Service, reason string) error {
	users, err := s.usersOf(ctx, svc)
	if err != nil {
		return err
	}
	for _, u := range users {
		if _, err := s.release(ctx, u, reason); err != nil {
			return err
		}
	}
	return nil
}
