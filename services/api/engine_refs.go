// How services use databases, caches, queues and buckets: by reference. A new
// engine-backed service adds its connection variables to its environment as
// references (DATABASE_URL=${{postgres.DATABASE_URL}}), so every service there gets
// them; any service can also reference one in its own variables. A service "uses" an
// engine when one of its variables, wherever set, references it. Those are the
// services redeployed when the engine becomes ready or what it offers changes (its
// password, replicas, pooling). Links, which used to inject an engine's variables
// into one service, are converted to references once, at start-up.

package main

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"tarmac/api/engines"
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

// usersOf lists the services in target's environment that run code and have a
// variable (project-wide, environment-wide or their own) referencing target.
func (s *server) usersOf(ctx context.Context, target Service) ([]Service, error) {
	all, err := s.listServices(ctx, target.env)
	if err != nil {
		return nil, err
	}
	mark := "${{" + target.Name + "."
	var users []Service
	for _, svc := range all {
		if !runsCode(svc.Type) {
			continue
		}
		svc.env = target.env
		vars, err := s.envSources(ctx, svc)
		if err != nil {
			return nil, err
		}
		for _, v := range vars {
			if strings.Contains(v.Value, mark) {
				users = append(users, svc)
				break
			}
		}
	}
	return users, nil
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

// convertLinks turns links left from before references into them: each linked
// service gets its own variables referencing the engine's (prefixed as the link was),
// except keys it sets itself already. Then the links table goes. It runs at start-up;
// once the table is gone, it does nothing.
func (s *server) convertLinks(ctx context.Context) error {
	var exists bool
	if err := s.db.QueryRow(ctx, `SELECT to_regclass('service_links') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		return err
	}
	rows, err := s.db.Query(ctx, `SELECT l.service_id, t.slug, t.engine, l.env_prefix FROM service_links l JOIN services t ON t.id = l.target_id ORDER BY l.created_at`)
	if err != nil {
		return err
	}
	type link struct{ service, target, engine, prefix string }
	var links []link
	for rows.Next() {
		var l link
		if err := rows.Scan(&l.service, &l.target, &l.engine, &l.prefix); err != nil {
			rows.Close()
			return err
		}
		links = append(links, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, l := range links {
		e, ok := engines.Get(l.engine)
		if !ok {
			continue
		}
		have, err := s.variables(ctx, scopeService, l.service)
		if err != nil {
			return err
		}
		c := e.NewCredentials(l.target)
		set := map[string]string{}
		for k := range e.AppEnv(c, l.target, e.Container(e.Versions()[0], c).Port) {
			key := k
			if l.prefix != "" {
				key = l.prefix + "_" + k
			}
			if _, ok := have[key]; !ok {
				set[key] = engineRef(l.target, k)
			}
		}
		if len(set) > 0 {
			if err := s.updateVariables(ctx, scopeService, l.service, set, nil); err != nil {
				return fmt.Errorf("converting a link of %s to references: %w", l.target, err)
			}
		}
	}
	if _, err := s.db.Exec(ctx, `DROP TABLE service_links`); err != nil {
		return err
	}
	slog.Info("converted links to variable references", "links", len(links))
	return nil
}
