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

// engineVarGroup is a set of an engine's variables read by the same kind of client,
// for its page.
type engineVarGroup struct {
	Label, Help string
	Vars        []engineVar
}

// engineVar is one variable an engine offers, and whether its environment has it as a
// reference to the engine.
type engineVar struct {
	Key   string
	InEnv bool
}

// engineVarGroups sorts the variables an engine offers (keys) into groups by what
// reads them, in a fixed order; envVars are its environment's variables, for InEnv.
func engineVarGroups(name string, keys []string, envVars map[string]string) []engineVarGroup {
	groups := []engineVarGroup{
		{Label: "Connection URL", Help: "One string with everything needed to connect. Most libraries and ORMs take this."},
		{Label: "Laravel", Help: "Laravel's config reads these: database.php for DB_*, the redis and s3 settings for the rest."},
		{Label: "psql and libpq", Help: "Postgres's own clients read these, so psql connects with no arguments."},
		{Label: "Host, port and credentials", Help: "For clients configured piece by piece."},
		{Label: "S3", Help: "AWS SDKs and S3-compatible clients read these."},
		{Label: "Read replicas and pooling", Help: "Present while it has read replicas or connection pooling on."},
		{Label: "Other"},
	}
	for _, k := range keys {
		i := 6
		switch {
		case strings.Contains(k, "READ") || strings.Contains(k, "POOL"):
			i = 5
		case k == "DATABASE_URL" || k == "MONGODB_URI" || k == "MONGO_URL" || k == "REDIS_URL" || k == "AMQP_URL" || k == "RABBITMQ_URL" || k == "S3_URL":
			i = 0
		case strings.HasPrefix(k, "DB_"):
			i = 1
		case strings.HasPrefix(k, "PG"):
			i = 2
		case strings.HasPrefix(k, "AWS_") || strings.HasPrefix(k, "S3_"):
			i = 4
		case strings.HasSuffix(k, "_URL") || strings.HasSuffix(k, "_URI"):
			i = 0
		default:
			i = 3
		}
		v, ok := envVars[k]
		groups[i].Vars = append(groups[i].Vars, engineVar{Key: k, InEnv: ok && strings.Contains(v, "${{"+name+".")})
	}
	var out []engineVarGroup
	for _, g := range groups {
		if len(g.Vars) > 0 {
			out = append(out, g)
		}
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
