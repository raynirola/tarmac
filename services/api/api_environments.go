// The environments API: creating (or cloning), renaming, protecting, expiring, making
// default and deleting a project's environments, and moving their apps' domains when
// their names change. Copying databases' data into a clone is in branch.go.

package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"
)

// handleCreateEnvironment creates {"name", "from"?, "default"?}. With from, it clones that
// environment: its variables, services and links, with fresh engine services. Apps and
// workers need a deploy, since images can carry their build environment's config.
func (s *server) handleCreateEnvironment(w http.ResponseWriter, r *http.Request) {
	var req createEnvRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	p, err := s.pathProject(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	e, err := s.newEnvironment(context.WithoutCancel(r.Context()), p, req)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.hideClusters(r.Context(), &e)
	writeJSON(w, http.StatusCreated, e)
}

// newEnvironment creates the environment req describes in p, cloning req.From if set.
// Copying data needs an admin; a project's first environment is its default, and a
// preview (with a ttl) can't be.
func (s *server) newEnvironment(ctx context.Context, p Project, req createEnvRequest) (Environment, error) {
	if err := checkName("environment", req.Name); err != nil {
		return Environment{}, err
	}
	src, err := s.cloneSource(ctx, p, req)
	if err != nil {
		return Environment{}, err
	}
	expires, err := parseTTL(req.TTL)
	if err != nil {
		return Environment{}, err
	}
	req.Default = req.Default || len(p.Environments) == 0 // a project's first is its default
	if expires != nil && req.Default {
		return Environment{}, badRequestf("a preview environment (with a lifetime) can't be the default")
	}
	if err := s.checkCluster(ctx, req.Cluster); err != nil {
		return Environment{}, err
	}
	e, err := s.createEnvironment(ctx, p, req.Name)
	if errors.Is(err, errExists) {
		err = conflictf("%s already has an environment named %s", p.Name, req.Name)
	}
	if err != nil {
		return e, err
	}
	return s.setUpEnvironment(ctx, p, e, src, expires, req)
}

// checkCluster checks that the caller may place a new environment on cluster: choosing
// one ("" is the default) is for the platform's operators, since a cluster can be the
// control plane's own host or nodes meant for someone else.
func (s *server) checkCluster(ctx context.Context, cluster string) error {
	if cluster == "" {
		return nil
	}
	if err := s.needOperator(ctx); err != nil {
		return &apiError{http.StatusForbidden, "only the platform's operators choose where an environment runs; leave cluster out"}
	}
	if fleet.clusters[cluster] == nil {
		return badRequestf("unknown cluster %q", cluster)
	}
	return nil
}

// hideClusters blanks the environments' clusters unless the caller is one of the
// platform's operators: where tenants run is the platform's business.
func (s *server) hideClusters(ctx context.Context, envs ...*Environment) {
	if len(envs) == 0 || s.needOperator(ctx) == nil {
		return
	}
	for _, e := range envs {
		e.Cluster = ""
	}
}

// hideProjectClusters is hideClusters for every environment of the projects.
func (s *server) hideProjectClusters(ctx context.Context, projects ...*Project) {
	var envs []*Environment
	for _, p := range projects {
		for i := range p.Environments {
			envs = append(envs, &p.Environments[i])
		}
	}
	s.hideClusters(ctx, envs...)
}

// cloneSource is the environment req.From names in p, or the zero Environment without
// from. Copying data (req.Data) needs from, and an admin.
func (s *server) cloneSource(ctx context.Context, p Project, req createEnvRequest) (Environment, error) {
	var src Environment
	if req.From != "" {
		var err error
		if src, err = s.getEnvironment(ctx, p, req.From); errors.Is(err, errNotFound) {
			err = notFoundf("project %s has no environment named %s", p.Name, req.From)
		}
		if err != nil {
			return src, err
		}
	}
	if req.Data && req.From == "" {
		return src, badRequestf("data is copied from another environment: pass from")
	}
	if req.Data {
		if err := need(ctx, roleAdmin); err != nil { // like restoring a backup elsewhere
			return src, err
		}
	}
	return src, nil
}

// setUpEnvironment gives a just-created environment e its cluster and lifetime, clones
// src into it when req.From is set, and makes it the default if req.Default.
func (s *server) setUpEnvironment(ctx context.Context, p Project, e, src Environment, expires *time.Time, req createEnvRequest) (Environment, error) {
	var err error
	if req.Cluster != "" && req.Cluster != e.Cluster {
		if _, err = s.db.Exec(ctx, `UPDATE environments SET cluster = $2 WHERE id = $1`, e.ID, req.Cluster); err == nil {
			e.Cluster = req.Cluster
		}
	}
	if err == nil && expires != nil {
		if _, err = s.db.Exec(ctx, `UPDATE environments SET expires_at = $2 WHERE id = $1`, e.ID, expires); err == nil {
			e.ExpiresAt = expires
		}
	}
	if err == nil && req.From != "" {
		err = s.cloneEnvironment(ctx, src, e, req.Data)
	}
	if err == nil && req.Default {
		e, err = s.makeDefault(ctx, p, e)
	}
	return e, err
}

// handleUpdateEnvironment renames an environment and/or makes it the project's default:
// {"name"?, "default"?: true}. Its apps' domains follow: web-shop-qa.localhost becomes
// web-shop-test.localhost, or web-shop.localhost once it's the default.
func (s *server) handleUpdateEnvironment(w http.ResponseWriter, r *http.Request) {
	var req updateEnvRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	e, err := s.pathEnv(r)
	if err == nil {
		e, err = s.updateEnvironment(context.WithoutCancel(r.Context()), e, req)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	s.hideClusters(r.Context(), &e)
	writeJSON(w, http.StatusOK, e)
}

// updateEnvironment applies req to e, in order: its name, its lifetime, its protection
// (which needs an admin) and becoming the default. It stops at the first error, keeping
// the changes made before it.
func (s *server) updateEnvironment(ctx context.Context, e Environment, req updateEnvRequest) (Environment, error) {
	if req.Default != nil && !*req.Default {
		return e, badRequestf("a project always has a default environment; make another one the default instead")
	}
	var err error
	if req.Name != nil && *req.Name != e.Name {
		if e, err = s.renameEnvironmentTo(ctx, e, *req.Name); err != nil {
			return e, err
		}
	}
	if req.TTL != nil {
		if e, err = s.setEnvironmentTTL(ctx, e, *req.TTL); err != nil {
			return e, err
		}
	}
	if req.Protected != nil {
		if err := need(ctx, roleAdmin); err != nil {
			return e, err
		}
		auditNote(ctx, "protected", *req.Protected)
		if _, err := s.db.Exec(ctx, `UPDATE environments SET protected = $2 WHERE id = $1`, e.ID, *req.Protected); err != nil {
			return e, err
		}
		if *req.Protected && !e.Protected {
			if err := s.previewsOfProtected(ctx, e); err != nil {
				return e, err
			}
		}
		e.Protected = *req.Protected
	}
	if req.Default != nil && !e.IsDefault {
		if e.ExpiresAt != nil {
			return e, badRequestf("%s is a preview environment; make it permanent first (ttl \"\")", e.Name)
		}
		return s.makeDefault(ctx, e.project, e)
	}
	return e, nil
}

// renameEnvironmentTo renames e and moves its apps' domains to the new name; a name
// that's taken in the project is a 409 error.
func (s *server) renameEnvironmentTo(ctx context.Context, e Environment, name string) (Environment, error) {
	if err := checkName("environment", name); err != nil {
		return e, err
	}
	if err := s.renameEnvironment(ctx, e.ID, name); errors.Is(err, errExists) {
		return e, conflictf("%s already has an environment named %s", e.project.Name, name)
	} else if err != nil {
		return e, err
	}
	e.Name = name
	return e, s.refreshDomains(ctx, e)
}

// setEnvironmentTTL gives e a lifetime of ttl from now; "" makes it permanent. The
// default environment can't expire.
func (s *server) setEnvironmentTTL(ctx context.Context, e Environment, ttl string) (Environment, error) {
	expires, err := parseTTL(ttl)
	if err == nil && expires != nil && e.IsDefault {
		err = badRequestf("the default environment can't expire")
	}
	if err == nil {
		_, err = s.db.Exec(ctx, `UPDATE environments SET expires_at = $2 WHERE id = $1`, e.ID, expires)
	}
	if err != nil {
		return e, err
	}
	e.ExpiresAt = expires
	return e, nil
}

// makeDefault makes e its project's default environment and moves both environments'
// app domains: the old default's apps gain a suffix before e's lose theirs.
func (s *server) makeDefault(ctx context.Context, p Project, e Environment) (Environment, error) {
	envs, err := s.listEnvironments(ctx, p)
	if err != nil {
		return e, err
	}
	if err := s.setDefaultEnvironment(ctx, p.ID, e.ID); err != nil {
		return e, err
	}
	for _, old := range envs {
		if old.IsDefault && old.ID != e.ID {
			old.IsDefault = false
			if err := s.refreshDomains(ctx, old); err != nil {
				return e, err
			}
		}
	}
	e.IsDefault = true
	return e, s.refreshDomains(ctx, e)
}

// refreshDomains regenerates the domains of an environment's apps after it's renamed or
// its default status changes, and moves live routes to the new names. Running apps keep
// their old TARMAC_PUBLIC_URL until their next deploy.
func (s *server) refreshDomains(ctx context.Context, e Environment) error {
	svcs, err := s.listServices(ctx, e)
	if err != nil {
		return err
	}
	for _, svc := range svcs {
		want := domainLabel(e, svc.Name)
		if svc.Type != typeApp || want == svc.Domain {
			continue
		}
		domain := want
		for attempt := 0; ; attempt++ {
			err = s.setServiceDomain(ctx, svc.ID, domain)
			if !errors.Is(err, errExists) || attempt == 3 {
				break
			}
			domain = want + "-" + newID()[:4]
		}
		if err != nil {
			return err
		}
		if svc.Domain != "" {
			if err := s.routes.Delete(ctx, svc.Domain); err != nil {
				return err
			}
		}
		if live, err := s.liveDeployment(ctx, svc.ID); err == nil {
			if _, err := s.routes.Put(ctx, domain, routeValue(svc, live)); err != nil {
				return err
			}
		}
		slog.Info("domain moved", "service", svc.ID, "from", svc.Domain, "to", domain)
	}
	return nil
}

// handleGetEnvironment returns an environment with its services.
func (s *server) handleGetEnvironment(w http.ResponseWriter, r *http.Request) {
	e, err := s.pathEnv(r)
	if err == nil {
		e.Services, err = s.describeAll(r.Context(), e)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	s.hideClusters(r.Context(), &e)
	writeJSON(w, http.StatusOK, e)
}

// handleDeleteEnvironment deletes an environment and everything in it. It needs an
// admin, and is refused if the environment is protected.
func (s *server) handleDeleteEnvironment(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleAdmin); err != nil {
		writeErr(w, err)
		return
	}
	e, err := s.pathEnv(r)
	if err == nil {
		err = s.deleteEnvironment(context.WithoutCancel(r.Context()), e)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteEnvironment tears down e and deletes it. Deleting the default promotes the
// oldest remaining environment, if there's one; a project can be left with none, and
// its next environment becomes the default.
func (s *server) deleteEnvironment(ctx context.Context, e Environment) error {
	envs, err := s.listEnvironments(ctx, e.project)
	if err != nil {
		return err
	}
	if err := refuseIfProtected(e, "delete it"); err != nil {
		return err
	}
	if err := s.teardownEnvironment(ctx, e); err != nil {
		return err
	}
	if err := s.deleteEnvironmentRow(ctx, e.ID); err != nil {
		return err
	}
	if e.IsDefault {
		for _, next := range envs {
			if next.ID != e.ID {
				_, err := s.makeDefault(ctx, e.project, next)
				return err
			}
		}
	}
	return nil
}

// teardownEnvironment tears down every service of e, apps and workers before the
// databases they use, then removes its network, and its builder with its build cache.
// A network that won't go is only logged.
func (s *server) teardownEnvironment(ctx context.Context, e Environment) error {
	svcs, err := s.listServices(ctx, e)
	if err != nil {
		return err
	}
	// Apps and workers first, so nothing is using the databases when they go.
	slices.SortStableFunc(svcs, func(a, b Service) int {
		if a.engineBacked() == b.engineBacked() {
			return 0
		}
		if a.engineBacked() {
			return 1
		}
		return -1
	})
	for _, svc := range svcs {
		if err := s.teardownService(ctx, svc); err != nil {
			return err
		}
	}
	netCtx := withNode(ctx, fleet.node(localNode))
	if c := fleet.clusters[e.Cluster]; c != nil && c.overlay() {
		netCtx = withNode(ctx, fleet.node(c.Manager)) // overlay networks are removed on a manager
	}
	if err := runner.RemoveNetwork(netCtx, envNetwork(e)); err != nil {
		slog.Debug("removing network", "env", e.ID, "err", err)
	}
	removeBuilder(ctx, e.project.WorkspaceID, e.ID) // and its build cache
	return nil
}
