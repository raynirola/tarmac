package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"tarmac/api/engines"
)

var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

func checkName(kind, name string) error {
	if !namePattern.MatchString(name) {
		return badRequestf("%s names are lowercase letters, digits and dashes, up to 40 characters (got %q)", kind, name)
	}
	return nil
}

func newID() string {
	b := make([]byte, 5)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *server) appURL(domain string) string {
	return strings.Replace(s.appURLFormat, "%s", domain, 1)
}

// --- path resolution

func (s *server) pathProject(r *http.Request) (Project, error) {
	name := r.PathValue("project")
	p, err := s.getProject(r.Context(), name)
	if errors.Is(err, errNotFound) {
		err = notFoundf("no project named %s", name)
	}
	return p, err
}

func (s *server) pathEnv(r *http.Request) (Environment, error) {
	p, err := s.pathProject(r)
	if err != nil {
		return Environment{}, err
	}
	name := r.PathValue("env")
	e, err := s.getEnvironment(r.Context(), p, name)
	if errors.Is(err, errNotFound) {
		err = notFoundf("project %s has no environment named %s", p.Name, name)
	}
	return e, err
}

func (s *server) pathService(r *http.Request) (Service, error) {
	e, err := s.pathEnv(r)
	if err != nil {
		return Service{}, err
	}
	name := r.PathValue("service")
	svc, err := s.getService(r.Context(), e, name)
	if errors.Is(err, errNotFound) {
		err = notFoundf("%s/%s has no service named %s", e.project.Name, e.Name, name)
	}
	return svc, err
}

// ensureService finds a service, creating its project, environment and the service
// itself (as typ) if they don't exist yet. Deploys use it so a first deploy just works.
func (s *server) ensureService(ctx context.Context, project, env, service, typ string) (Service, error) {
	for kind, name := range map[string]string{"project": project, "environment": env, "service": service} {
		if err := checkName(kind, name); err != nil {
			return Service{}, err
		}
	}
	p, err := s.getProject(ctx, project)
	if errors.Is(err, errNotFound) {
		// A new project's first environment is the one being deployed to.
		if p, err = s.createProject(ctx, project, env); errors.Is(err, errExists) {
			p, err = s.getProject(ctx, project)
		}
	}
	if err != nil {
		return Service{}, err
	}
	e, err := s.getEnvironment(ctx, p, env)
	if errors.Is(err, errNotFound) {
		if e, err = s.createEnvironment(ctx, p, env); errors.Is(err, errExists) {
			e, err = s.getEnvironment(ctx, p, env)
		}
	}
	if err != nil {
		return Service{}, err
	}
	svc, err := s.getService(ctx, e, service)
	if errors.Is(err, errNotFound) {
		if svc, err = s.createService(ctx, e, Service{Name: service, Type: typ}); errors.Is(err, errExists) {
			svc, err = s.getService(ctx, e, service)
		}
	}
	return svc, err
}

// describe fills in a service's derived fields. single adds details only shown on its own page.
func (s *server) describe(ctx context.Context, svc Service, single bool) (Service, error) {
	svc.Project, svc.Environment, svc.PrivateHost = svc.env.project.Name, svc.env.Name, svc.Name
	if svc.engineBacked() {
		if svc.Container != "" {
			svc.RunsOn = []string{fleet.node(svc.NodeID).ID}
		}
		users, err := s.linkedBy(ctx, svc.ID)
		if err != nil {
			return svc, err
		}
		for _, u := range users {
			svc.LinkedBy = append(svc.LinkedBy, u.Name)
		}
		if e, ok := engines.Get(svc.Engine); ok {
			if single && svc.HostPort > 0 && !fleet.node(svc.NodeID).remote() && need(ctx, roleDeveloper) == nil {
				svc.ConnURL = e.URL(svc.Credentials, "127.0.0.1", svc.HostPort)
			}
			if conf, ok := e.(engines.Configurable); ok {
				svc.Settings, svc.SettingDefs = engines.Effective(e, svc.SettingOverrides), conf.Settings()
			}
		}
		return svc, nil
	}

	svc.Status = svcNotDeployed
	deps, err := s.listDeployments(ctx, svc.ID, 1)
	if err != nil {
		return svc, err
	}
	if len(deps) > 0 {
		svc.Latest, svc.Status = &deps[0], deps[0].Status
	}
	switch live, err := s.liveDeployment(ctx, svc.ID); {
	case err == nil:
		svc.Live = &live
		seen := map[string]bool{}
		for _, in := range live.Instances {
			if n := fleet.node(in.Node).ID; !seen[n] {
				seen[n] = true
				svc.RunsOn = append(svc.RunsOn, n)
			}
		}
	case !errors.Is(err, errNotFound):
		return svc, err
	}
	if svc.Domain != "" {
		svc.URL = s.appURL(svc.Domain)
	}
	if svc.Type == typeCron && svc.Live != nil {
		svc.NextRun = nextRun(svc.Schedule, time.Now().UTC())
	}
	svc.Runtime = s.serviceRuntime(ctx, svc)
	if svc.Volumes, err = s.listVolumes(ctx, svc.ID); err != nil {
		return svc, err
	}
	if svc.Domains, err = s.customDomains(ctx, svc.ID); err != nil {
		return svc, err
	}
	if svc.Repo, err = s.repoLink(ctx, svc.ID); err != nil {
		return svc, err
	}
	svc.Links, err = s.links(ctx, svc)
	return svc, err
}

func (s *server) describeAll(ctx context.Context, env Environment) ([]Service, error) {
	svcs, err := s.listServices(ctx, env)
	if err != nil {
		return nil, err
	}
	for i := range svcs {
		if svcs[i], err = s.describe(ctx, svcs[i], false); err != nil {
			return nil, err
		}
	}
	return svcs, nil
}

// --- projects

func (s *server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := s.listProjects(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, projects)
}

func (s *server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var req struct{ Name, Environment string } // environment: the first one's name
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := checkName("project", req.Name); err != nil {
		writeErr(w, err)
		return
	}
	if req.Environment == "" {
		req.Environment = defaultEnvName
	}
	if err := checkName("environment", req.Environment); err != nil {
		writeErr(w, err)
		return
	}
	p, err := s.createProject(r.Context(), req.Name, req.Environment)
	if errors.Is(err, errExists) {
		err = conflictf("a project named %s already exists", req.Name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (s *server) handleGetProject(w http.ResponseWriter, r *http.Request) {
	p, err := s.pathProject(r)
	if err == nil {
		for i := range p.Environments {
			if p.Environments[i].Services, err = s.describeAll(r.Context(), p.Environments[i]); err != nil {
				break
			}
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// handleUpdateProject takes {"name"}. Its apps' domains follow (web-shop.localhost becomes
// web-store.localhost); TARMAC_PROJECT changes on each service's next deploy.
func (s *server) handleUpdateProject(w http.ResponseWriter, r *http.Request) {
	var req struct{ Name string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	p, err := s.pathProject(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	if req.Name != p.Name {
		if err := checkName("project", req.Name); err != nil {
			writeErr(w, err)
			return
		}
		if err := s.renameProject(ctx, p.ID, req.Name); errors.Is(err, errExists) {
			writeErr(w, conflictf("there's already a project named %s", req.Name))
			return
		} else if err != nil {
			writeErr(w, err)
			return
		}
		if p, err = s.getProject(ctx, req.Name); err != nil {
			writeErr(w, err)
			return
		}
		for _, e := range p.Environments {
			if err := s.refreshDomains(ctx, e); err != nil {
				writeErr(w, err)
				return
			}
		}
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *server) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleAdmin); err != nil {
		writeErr(w, err)
		return
	}
	p, err := s.pathProject(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	for _, e := range p.Environments {
		if err := refuseIfProtected(e, "delete the project"); err != nil {
			writeErr(w, err)
			return
		}
	}
	for _, e := range p.Environments {
		if err := s.teardownEnvironment(ctx, e); err != nil {
			writeErr(w, err)
			return
		}
	}
	if err := s.deleteProjectRow(ctx, p.ID); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- environments

// handleCreateEnvironment creates {"name", "from"?, "default"?}. With from, it clones that
// environment: its variables, services and links, with fresh engine services. Apps and
// workers need a deploy, since images can carry their build environment's config.
func (s *server) handleCreateEnvironment(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name, From, TTL string // ttl makes it a preview environment, deleted once it passes
		Cluster         string // the nodes it runs on (default: the platform's default cluster)
		Default         bool
		Data            bool // with from: copy its databases' data too (branch.go)
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	p, err := s.pathProject(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := checkName("environment", req.Name); err != nil {
		writeErr(w, err)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	var src Environment
	if req.From != "" {
		if src, err = s.getEnvironment(ctx, p, req.From); errors.Is(err, errNotFound) {
			err = notFoundf("project %s has no environment named %s", p.Name, req.From)
		}
		if err != nil {
			writeErr(w, err)
			return
		}
	}
	if req.Data && req.From == "" {
		writeErr(w, badRequestf("data is copied from another environment: pass from"))
		return
	}
	if req.Data {
		if err := need(ctx, roleAdmin); err != nil { // like restoring a backup elsewhere
			writeErr(w, err)
			return
		}
	}
	expires, err := parseTTL(req.TTL)
	if err != nil {
		writeErr(w, err)
		return
	}
	req.Default = req.Default || len(p.Environments) == 0 // a project's first is its default
	if expires != nil && req.Default {
		writeErr(w, badRequestf("a preview environment (with a lifetime) can't be the default"))
		return
	}
	if req.Cluster != "" && fleet.clusters[req.Cluster] == nil {
		writeErr(w, badRequestf("no cluster %q; see tarmac nodes", req.Cluster))
		return
	}
	e, err := s.createEnvironment(ctx, p, req.Name)
	if errors.Is(err, errExists) {
		err = conflictf("%s already has an environment named %s", p.Name, req.Name)
	}
	if err == nil && req.Cluster != "" && req.Cluster != e.Cluster {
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
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, e)
}

// handleUpdateEnvironment renames an environment and/or makes it the project's default:
// {"name"?, "default"?: true}. Its apps' domains follow: web-shop-qa.localhost becomes
// web-shop-test.localhost, or web-shop.localhost once it's the default.
func (s *server) handleUpdateEnvironment(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name      *string `json:"name"`
		Default   *bool   `json:"default"`
		Protected *bool   `json:"protected"`
		TTL       *string `json:"ttl"` // a new lifetime from now; "" makes it permanent
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	e, err := s.pathEnv(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	if req.Default != nil && !*req.Default {
		writeErr(w, badRequestf("a project always has a default environment; make another one the default instead"))
		return
	}
	if req.Name != nil && *req.Name != e.Name {
		if err := checkName("environment", *req.Name); err != nil {
			writeErr(w, err)
			return
		}
		if err := s.renameEnvironment(ctx, e.ID, *req.Name); errors.Is(err, errExists) {
			writeErr(w, conflictf("%s already has an environment named %s", e.project.Name, *req.Name))
			return
		} else if err != nil {
			writeErr(w, err)
			return
		}
		e.Name = *req.Name
		if err := s.refreshDomains(ctx, e); err != nil {
			writeErr(w, err)
			return
		}
	}
	if req.TTL != nil {
		expires, err := parseTTL(*req.TTL)
		if err == nil && expires != nil && e.IsDefault {
			err = badRequestf("the default environment can't expire")
		}
		if err == nil {
			_, err = s.db.Exec(ctx, `UPDATE environments SET expires_at = $2 WHERE id = $1`, e.ID, expires)
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		e.ExpiresAt = expires
	}
	if req.Protected != nil {
		if err := need(ctx, roleAdmin); err != nil {
			writeErr(w, err)
			return
		}
		auditNote(ctx, "protected", *req.Protected)
		if _, err := s.db.Exec(ctx, `UPDATE environments SET protected = $2 WHERE id = $1`, e.ID, *req.Protected); err != nil {
			writeErr(w, err)
			return
		}
		e.Protected = *req.Protected
	}
	if req.Default != nil && !e.IsDefault {
		if e.ExpiresAt != nil {
			writeErr(w, badRequestf("%s is a preview environment; make it permanent first (ttl \"\")", e.Name))
			return
		}
		if e, err = s.makeDefault(ctx, e.project, e); err != nil {
			writeErr(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, e)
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

// With data, each database starts with a copy of its source's data (branch.go).
func (s *server) cloneEnvironment(ctx context.Context, src, dst Environment, data bool) error {
	vars, err := s.variables(ctx, scopeEnvironment, src.ID)
	if err != nil {
		return err
	}
	if err := s.updateVariables(ctx, scopeEnvironment, dst.ID, vars, nil); err != nil {
		return err
	}
	svcs, err := s.listServices(ctx, src)
	if err != nil {
		return err
	}
	clones := map[string]Service{} // source service ID → its clone
	for _, svc := range svcs {
		c := Service{Name: svc.Name, Type: svc.Type, Engine: svc.Engine, Version: svc.Version,
			StartCommand: svc.StartCommand, PreDeploy: svc.PreDeploy, Schedule: svc.Schedule, HealthcheckPath: svc.HealthcheckPath,
			Replicas: svc.Replicas, BackupSchedule: svc.BackupSchedule, BackupRetention: svc.BackupRetention,
			SettingOverrides: svc.SettingOverrides, ReadReplicas: svc.ReadReplicas}
		if svc.engineBacked() {
			e, ok := engines.Get(svc.Engine)
			if !ok {
				continue
			}
			c.Status, c.Credentials = svcProvisioning, e.NewCredentials(svc.Name)
		}
		if c, err = s.createService(ctx, dst, c); err != nil {
			return err
		}
		clones[svc.ID] = c
		vars, err := s.variables(ctx, scopeService, svc.ID)
		if err != nil {
			return err
		}
		if err := s.updateVariables(ctx, scopeService, c.ID, vars, nil); err != nil {
			return err
		}
		vols, err := s.listVolumes(ctx, svc.ID)
		if err != nil {
			return err
		}
		for _, v := range vols { // same paths, names and sizes; new empty volumes
			if err := s.insertVolume(ctx, c.ID, v.Path, v.Name, v.SizeMB); err != nil {
				return err
			}
		}
	}
	for _, svc := range svcs {
		links, err := s.links(ctx, svc)
		if err != nil {
			return err
		}
		for _, l := range links {
			if t, ok := clones[l.target.ID]; ok {
				if err := s.insertLink(ctx, clones[svc.ID].ID, t.ID, l.Prefix); err != nil {
					return err
				}
			}
		}
	}
	for srcID, c := range clones {
		if !c.engineBacked() {
			continue
		}
		if data {
			if _, err := s.db.Exec(ctx, `UPDATE services SET branch_from = $2 WHERE id = $1`, c.ID, srcID); err != nil {
				return err
			}
		}
		go s.provisionEngine(c.ID)
	}
	return nil
}

func (s *server) handleGetEnvironment(w http.ResponseWriter, r *http.Request) {
	e, err := s.pathEnv(r)
	if err == nil {
		e.Services, err = s.describeAll(r.Context(), e)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, e)
}

func (s *server) handleDeleteEnvironment(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleAdmin); err != nil {
		writeErr(w, err)
		return
	}
	e, err := s.pathEnv(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	envs, err := s.listEnvironments(ctx, e.project)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := refuseIfProtected(e, "delete it"); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.teardownEnvironment(ctx, e); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.deleteEnvironmentRow(ctx, e.ID); err != nil {
		writeErr(w, err)
		return
	}
	// Deleting the default promotes the oldest remaining environment, if there's one; a
	// project can be left with none, and its next environment becomes the default.
	if e.IsDefault {
		for _, next := range envs {
			if next.ID != e.ID {
				if _, err := s.makeDefault(ctx, e.project, next); err != nil {
					writeErr(w, err)
					return
				}
				break
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- services

// handleCreateService creates an app, worker or scheduled job
// {"name", "type", "start_command"?, "pre_deploy"?, "schedule"?, "healthcheck_path"?},
// or an engine-backed service {"engine", "name"?, "version"?, "link"?, "prefix"?}.
func (s *server) handleCreateService(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name, Type, Engine, Version, Link, Prefix, Schedule string
		StartCommand                                        string `json:"start_command"`
		PreDeploy                                           string `json:"pre_deploy"`
		HealthcheckPath                                     string `json:"healthcheck_path"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	e, err := s.pathEnv(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	var svc Service
	if req.Engine != "" {
		svc, err = s.createEngineService(ctx, e, req.Engine, req.Name, req.Version, req.Link, req.Prefix)
	} else {
		if req.Type == "" {
			req.Type = typeApp
		}
		err = checkName("service", req.Name)
		if err == nil {
			err = checkSettings(req.Type, serviceSettings{Schedule: &req.Schedule, HealthcheckPath: &req.HealthcheckPath})
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		svc, err = s.createService(ctx, e, Service{Name: req.Name, Type: req.Type, StartCommand: req.StartCommand,
			PreDeploy: req.PreDeploy, Schedule: req.Schedule, HealthcheckPath: req.HealthcheckPath})
		if errors.Is(err, errExists) {
			err = conflictf("%s/%s already has a service named %s", e.project.Name, e.Name, req.Name)
		}
	}
	if err == nil {
		svc, err = s.describe(ctx, svc, false)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, svc)
}

func (s *server) handleGetService(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err == nil {
		svc, err = s.describe(r.Context(), svc, true)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, svc)
}

// handleUpdateService changes serviceSettings. A new schedule applies at once; the rest
// apply from the next deploy.
func (s *server) handleUpdateService(w http.ResponseWriter, r *http.Request) {
	var req serviceSettings
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathService(r)
	if err == nil && svc.engineBacked() {
		err = checkEngineSettings(svc, req)
	} else if err == nil {
		err = checkSettings(svc.Type, req)
	}
	if err == nil {
		err = checkLimits(req)
	}
	if err == nil {
		err = checkScaling(svc, req)
	}
	if err == nil && !svc.engineBacked() && req.Failover != nil {
		err = badRequestf("automatic failover is for databases with read replicas")
	}
	if err == nil && req.Replicas != nil && *req.Replicas > 1 {
		if vols, verr := s.listVolumes(r.Context(), svc.ID); verr != nil {
			err = verr
		} else if len(vols) > 0 {
			err = conflictf("%s has volumes, which only one replica can write; remove them to run replicas", svc.Name)
		}
	}
	if err == nil {
		err = s.updateServiceSettings(r.Context(), svc.ID, req)
	}
	// Engine settings and replica counts take effect now.
	if err == nil && svc.engineBacked() && (len(req.Settings) > 0 || req.ReadReplicas != nil) {
		ctx := context.WithoutCancel(r.Context())
		if svc, err = s.serviceByID(ctx, svc.ID); err == nil && len(req.Settings) > 0 {
			err = s.applyEngineSettings(ctx, svc)
		}
		if err == nil && req.ReadReplicas != nil {
			err = s.setReadReplicas(ctx, svc)
		}
		if err == nil && len(req.Settings) > 0 {
			err = s.syncPoolerAndUsers(ctx, svc)
		}
	}
	if err == nil && (req.CPULimit != nil || req.MemoryLimitMB != nil) {
		ctx := context.WithoutCancel(r.Context())
		if svc, err = s.serviceByID(ctx, svc.ID); err == nil {
			err = s.applyLimits(ctx, svc)
		}
	}
	if err == nil {
		svc, err = s.pathService(r)
	}
	if err == nil {
		svc, err = s.describe(r.Context(), svc, true)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, svc)
}

// checkSettings validates settings for a service type; nil fields aren't checked.
func checkSettings(typ string, set serviceSettings) error {
	if !runsCode(typ) {
		return badRequestf("service types: app, worker, cron; for databases, caches, queues and storage, pass an engine")
	}
	if set.Schedule != nil {
		switch {
		case typ == typeCron && *set.Schedule == "":
			return badRequestf("scheduled jobs need a schedule, e.g. \"*/5 * * * *\" (UTC)")
		case typ != typeCron && *set.Schedule != "":
			return badRequestf("only scheduled jobs (type cron) have a schedule")
		case *set.Schedule != "":
			if err := checkSchedule(*set.Schedule); err != nil {
				return err
			}
		}
	}
	if n := set.Replicas; n != nil {
		if typ != typeApp && typ != typeWorker {
			return badRequestf("only apps and workers run replicas")
		}
		if *n < 1 || *n > maxReplicas {
			return badRequestf("replicas: 1 to %d", maxReplicas)
		}
	}
	if h := set.HealthcheckPath; h != nil && *h != "" {
		if typ != typeApp {
			return badRequestf("only apps have a healthcheck path")
		}
		if !strings.HasPrefix(*h, "/") || strings.ContainsAny(*h, " \t\n") {
			return badRequestf("healthcheck paths start with /, e.g. /up")
		}
	}
	return nil
}

// checkScaling validates the port, autoscaling and sleep settings against the service's
// current ones (min and max are checked together).
func checkScaling(svc Service, set serviceSettings) error {
	if set.Port != nil && *set.Port != 0 {
		if svc.Type != typeApp {
			return badRequestf("only apps listen on a port")
		}
		if *set.Port < 1 || *set.Port > 65535 {
			return badRequestf("port: 1 to 65535 (0 goes back to $PORT, %d)", appPort)
		}
	}
	if set.MinReplicas != nil || set.MaxReplicas != nil || set.TargetCPU != nil || set.TargetRPS != nil {
		if svc.Type != typeApp && svc.Type != typeWorker {
			return badRequestf("only apps and workers autoscale")
		}
		lo, hi := cmpOr(derefOr(set.MinReplicas, svc.MinReplicas), 1), derefOr(set.MaxReplicas, svc.MaxReplicas)
		switch {
		case hi < 0 || hi > maxReplicas:
			return badRequestf("max replicas: 1 to %d (0 turns autoscaling off)", maxReplicas)
		case hi > 0 && (lo < 1 || lo > hi):
			return badRequestf("min replicas: 1 to max replicas (%d)", hi)
		}
		if c := derefOr(set.TargetCPU, 0); c != 0 && (c < 10 || c > 95) {
			return badRequestf("target CPU: 10 to 95 (%% of the CPU limit per replica)")
		}
		if r := derefOr(set.TargetRPS, 0); r < 0 {
			return badRequestf("target requests per second can't be negative")
		}
		if svc.Type == typeWorker && derefOr(set.TargetRPS, 0) > 0 {
			return badRequestf("workers don't serve requests; scale them on CPU")
		}
	}
	if set.SleepAfter != nil && *set.SleepAfter != 0 {
		if svc.Type != typeApp {
			return badRequestf("only apps sleep: they're woken by a request")
		}
		if *set.SleepAfter < 60 {
			return badRequestf("sleep after: at least 60 seconds (0 never sleeps)")
		}
	}
	return nil
}

func derefOr[T any](p *T, fallback T) T {
	if p != nil {
		return *p
	}
	return fallback
}

func (s *server) handleDeleteService(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err == nil {
		err = refuseIfProtected(svc.env, "delete services in it")
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	if svc.engineBacked() {
		if err := need(ctx, roleAdmin); err != nil { // its data goes with it
			writeErr(w, err)
			return
		}
		users, err := s.linkedBy(ctx, svc.ID)
		if err != nil {
			writeErr(w, err)
			return
		}
		if len(users) > 0 {
			var names []string
			for _, u := range users {
				names = append(names, u.Name)
			}
			writeErr(w, conflictf("%s is linked to %s; unlink it first", svc.Name, strings.Join(names, ", ")))
			return
		}
		if svc.Status == svcProvisioning {
			writeErr(w, conflictf("%s is still provisioning; try again once it's ready", svc.Name))
			return
		}
	}
	if err := s.teardownService(ctx, svc); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.deleteServiceRow(ctx, svc.ID); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// teardownService stops everything a service runs (deployments, pre-deploy commands,
// job runs), removes its volumes and its route. The caller deletes the database rows.
func (s *server) teardownService(ctx context.Context, svc Service) error {
	if svc.engineBacked() {
		removeReplicas(ctx, svc)
		removeLabelled(ctx, "tarmac.pooler-of="+svc.ID) // its connection pooler (pooler.go)
		docker(ctx, io.Discard, "rm", "-f", engineContainer(svc))
		for v, n := range oldVolumesByNode(ctx, svc) { // left by upgrades and failovers
			docker(withNode(ctx, n), io.Discard, "volume", "rm", v)
		}
		docker(ctx, io.Discard, "volume", "rm", engineVolume(svc))
		s.deleteServiceBackups(ctx, svc)
		if svc.PITR {
			if err := s.deleteArchive(ctx, svc); err != nil {
				slog.Warn("deleting a point-in-time archive", "service", svc.Name, "err", err)
			}
		}
		return nil
	}
	s.cancelServiceDeploys(svc.ID)
	unlock, err := s.lockService(ctx, svc.ID)
	if err != nil {
		return err
	}
	defer unlock()
	removeLabelled(ctx, "tarmac.service="+svc.ID) // on whichever nodes it ran
	return s.deleteRoutes(ctx, svc)
}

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
	if err := docker(netCtx, io.Discard, "network", "rm", envNetwork(e)); err != nil {
		slog.Debug("removing network", "env", e.ID, "err", err)
	}
	return nil
}

// Docker names, built from slugs, which never change.
// Docker names use IDs, which never change, so environments can be renamed under
// running containers. Containers carry readable labels for people.
func envNetwork(e Environment) string    { return "tarmac-" + e.ID }
func engineContainer(svc Service) string { return "tarmac-" + svc.ID }

// engineVolume holds a database's data: tarmac-<id>-data, unless a major version upgrade
// or a failover moved it (Service.DataVolume).
func engineVolume(svc Service) string {
	if svc.DataVolume != "" {
		return svc.DataVolume
	}
	return "tarmac-" + svc.ID + "-data"
}
func appContainer(svc Service, deployment string) string {
	return "tarmac-" + svc.ID + "-" + deployment
}
func imageName(svc Service, deployment string) string { return "tarmac/" + svc.ID + ":" + deployment }
