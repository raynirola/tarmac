// The services API: creating, reading, changing and deleting an environment's
// services, validating their settings, and tearing down what they run. Engine-backed
// services' specifics are in engine_services.go.

package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
)

// handleCreateService creates an app, worker or scheduled job
// {"name", "type", "start_command"?, "pre_deploy"?, "schedule"?, "healthcheck_path"?},
// or an engine-backed service {"engine", "name"?, "version"?, "link"?, "prefix"?}.
func (s *server) handleCreateService(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name, Type, Engine, Version, Schedule string
		StartCommand                          string `json:"start_command"`
		PreDeploy                             string `json:"pre_deploy"`
		HealthcheckPath                       string `json:"healthcheck_path"`
		// Engines only: a size to start at, instead of the defaults.
		CPULimit        *float64 `json:"cpu_limit"`
		MemoryLimitMB   *int     `json:"memory_limit_mb"`
		BackupRetention *int     `json:"backup_retention"`
		// Engines only: which of its variables to add to the environment as
		// references; all when left out, none when empty.
		EnvVariables *[]string `json:"env_variables"`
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
		size := serviceSettings{CPULimit: req.CPULimit, MemoryLimitMB: req.MemoryLimitMB, BackupRetention: req.BackupRetention}
		var keys []string // nil: all
		if req.EnvVariables != nil {
			keys = append([]string{}, *req.EnvVariables...)
		}
		svc, err = s.createEngineService(ctx, e, req.Engine, req.Name, req.Version, keys, size)
	} else {
		svc, err = s.createCodeService(ctx, e, Service{Name: req.Name, Type: req.Type, StartCommand: req.StartCommand,
			PreDeploy: req.PreDeploy, Schedule: req.Schedule, HealthcheckPath: req.HealthcheckPath})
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

// createCodeService validates and creates an app, worker or scheduled job in e (an
// app when svc.Type is empty). A name that's taken is a 409 error.
func (s *server) createCodeService(ctx context.Context, e Environment, svc Service) (Service, error) {
	if svc.Type == "" {
		svc.Type = typeApp
	}
	err := checkName("service", svc.Name)
	if err == nil {
		err = checkSettings(svc.Type, serviceSettings{Schedule: &svc.Schedule, HealthcheckPath: &svc.HealthcheckPath})
	}
	if err != nil {
		return Service{}, err
	}
	created, err := s.createService(ctx, e, svc)
	if errors.Is(err, errExists) {
		err = conflictf("%s/%s already has a service named %s", e.project.Name, e.Name, svc.Name)
	}
	return created, err
}

// handleGetService returns a service with everything its own page shows.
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
	if err == nil {
		err = s.checkServiceUpdate(r.Context(), svc, req)
	}
	if err == nil {
		err = s.updateService(r.Context(), svc, req)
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

// checkServiceUpdate validates settings for svc: for its type or engine, its limits
// and scaling, and that it has no volumes if it's to run several replicas.
func (s *server) checkServiceUpdate(ctx context.Context, svc Service, req serviceSettings) error {
	var err error
	if svc.engineBacked() {
		err = checkEngineSettings(svc, req)
	} else {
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
		if vols, verr := s.listVolumes(ctx, svc.ID); verr != nil {
			err = verr
		} else if len(vols) > 0 {
			err = conflictf("%s has volumes, which only one replica can write; remove them to run replicas", svc.Name)
		}
	}
	return err
}

// updateService stores validated settings for svc. Engine settings, read replica
// counts and resource limits are applied to what's running now.
func (s *server) updateService(ctx context.Context, svc Service, req serviceSettings) error {
	err := s.updateServiceSettings(ctx, svc.ID, req)
	// Engine settings and replica counts take effect now.
	if err == nil && svc.engineBacked() && (len(req.Settings) > 0 || req.ReadReplicas != nil) {
		ctx := context.WithoutCancel(ctx)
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
		ctx := context.WithoutCancel(ctx)
		if svc, err = s.serviceByID(ctx, svc.ID); err == nil {
			err = s.applyLimits(ctx, svc)
		}
	}
	return err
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
		if err := checkAutoscaling(svc, set); err != nil {
			return err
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

// checkAutoscaling validates the autoscaling bounds and targets in set, taking the
// ones it leaves out from svc.
func checkAutoscaling(svc Service, set serviceSettings) error {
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
	return nil
}

// derefOr is *p, or fallback when p is nil.
func derefOr[T any](p *T, fallback T) T {
	if p != nil {
		return *p
	}
	return fallback
}

// handleDeleteService deletes a service and what it runs. Deleting an engine-backed
// service (its data goes with it) needs an admin, and is refused while a service's own
// variables reference it or it's still provisioning; services in protected environments stay.
func (s *server) handleDeleteService(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err == nil {
		err = refuseIfProtected(svc.env, "delete services in it")
	}
	if err == nil {
		err = s.deleteService(context.WithoutCancel(r.Context()), svc)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteService checks that svc can go, tears it down and deletes it.
func (s *server) deleteService(ctx context.Context, svc Service) error {
	if svc.engineBacked() {
		if err := s.checkEngineDelete(ctx, svc); err != nil {
			return err
		}
	}
	if err := s.teardownService(ctx, svc); err != nil {
		return err
	}
	if svc.engineBacked() {
		if err := s.dropEngineReferences(ctx, svc.env, svc.Name); err != nil {
			return err
		}
	}
	return s.deleteServiceRow(ctx, svc.ID)
}

// checkEngineDelete fails unless an engine-backed service may be deleted: by an admin,
// once it's provisioned, with no service referencing it in its own variables. (The
// environment-wide references it added go with it.)
func (s *server) checkEngineDelete(ctx context.Context, svc Service) error {
	if err := need(ctx, roleAdmin); err != nil { // its data goes with it
		return err
	}
	var names []string
	all, err := s.listServices(ctx, svc.env)
	if err != nil {
		return err
	}
	for _, u := range all {
		own, err := s.variables(ctx, scopeService, u.ID)
		if err != nil {
			return err
		}
		for k, v := range own {
			if strings.Contains(v, "${{"+svc.Name+".") {
				names = append(names, u.Name+"'s "+k)
			}
		}
	}
	if len(names) > 0 {
		slices.Sort(names)
		return conflictf("%s is referenced by %s; change those variables first", svc.Name, strings.Join(names, ", "))
	}
	if svc.Status == svcProvisioning {
		return conflictf("%s is still provisioning; try again once it's ready", svc.Name)
	}
	return nil
}

// teardownService stops everything a service runs (deployments, pre-deploy commands,
// job runs), removes its volumes and its route. The caller deletes the database rows.
func (s *server) teardownService(ctx context.Context, svc Service) error {
	if svc.engineBacked() {
		removeReplicas(ctx, svc)
		removeLabelled(ctx, "tarmac.pooler-of="+svc.ID) // its connection pooler (pooler.go)
		runner.Remove(ctx, engineContainer(svc))
		for v, n := range oldVolumesByNode(ctx, svc) { // left by upgrades and failovers
			runner.RemoveVolumes(withNode(ctx, n), v)
		}
		runner.RemoveVolumes(ctx, engineVolume(svc))
		s.deleteServiceBackups(ctx, svc)
		if svc.PITR {
			if err := s.deleteArchive(ctx, svc); err != nil {
				slog.Warn("deleting a point-in-time archive", "service", svc.Name, "err", err)
			}
		}
		s.removeArchiveAccounts(ctx, svc.ID)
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
