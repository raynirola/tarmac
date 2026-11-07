// Engine-backed services (databases, caches, ...): the engines on offer, creating one,
// provisioning it in the background, and restarting it. Starting its container is in
// engine_start.go, links to apps in engine_links.go. Nothing here knows about a
// specific engine: everything type-specific comes from the engines package.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"tarmac/api/engines"
)

// The host ports databases are published on, and how long one may take to start.
const (
	engineHostPortMin  = 30000
	engineHostPortMax  = 39999
	engineReadyTimeout = 2 * time.Minute
)

// startRetries are the waits between attempts to start a database before it's marked failed.
var startRetries = []time.Duration{5 * time.Second, 20 * time.Second, 60 * time.Second}

// handleEngines lists the engines on offer: their versions, the variables they give
// linked services, their settings, and whether they have backups and read replicas.
func (s *server) handleEngines(w http.ResponseWriter, r *http.Request) {
	type engineInfo struct {
		Type         string            `json:"type"`
		Category     string            `json:"category"`
		Name         string            `json:"name"`
		Versions     []string          `json:"versions"`
		Injects      []string          `json:"injects"`
		Settings     []engines.Setting `json:"settings,omitempty"`
		Backups      bool              `json:"backups"`
		ReadReplicas bool              `json:"read_replicas"`
	}
	infos := []engineInfo{}
	for _, e := range engines.All() {
		keys := slices.Sorted(maps.Keys(e.AppEnv(engines.Credentials{}, "host", 1)))
		info := engineInfo{Type: e.Type(), Category: e.Category(), Name: e.Name(), Versions: e.Versions(), Injects: keys}
		if conf, ok := e.(engines.Configurable); ok {
			info.Settings = conf.Settings()
		}
		_, info.Backups = e.(engines.Backuper)
		_, info.ReadReplicas = e.(engines.Replicable)
		infos = append(infos, info)
	}
	writeJSON(w, http.StatusOK, infos)
}

// createEngineService creates and starts provisioning an engine-backed service, and
// adds its variables to env as references (see engine_refs.go): the keys in envKeys,
// all it offers when nil, none when empty. Live services redeploy with them once it's
// ready. What was added, and kept because env had it already, is in AddedVars and
// KeptVars.
//
// size sets its CPU and memory limits and backup retention before it first starts
// (nil fields keep the defaults).
func (s *server) createEngineService(ctx context.Context, env Environment, engine, name, version string, envKeys []string, size serviceSettings) (Service, error) {
	e, ok := engines.Get(engine)
	if !ok {
		return Service{}, badRequestf("unknown engine %q; available: %s", engine, strings.Join(engines.Types(), ", "))
	}
	if version == "" {
		version = e.Versions()[0]
	} else if !slices.Contains(e.Versions(), version) {
		return Service{}, badRequestf("%s versions: %s", e.Type(), strings.Join(e.Versions(), ", "))
	}
	if name == "" {
		name = e.Type()
	}
	if err := checkName("service", name); err != nil {
		return Service{}, err
	}
	svc, err := s.createService(ctx, env, Service{Name: name, Type: e.Category(), Engine: e.Type(), Version: version,
		Status: svcProvisioning, Credentials: e.NewCredentials(name)})
	if errors.Is(err, errExists) {
		return svc, conflictf("%s/%s already has a service named %s; pass a name", env.project.Name, env.Name, name)
	}
	if err != nil {
		return svc, err
	}
	if err := s.sizeNewEngine(ctx, &svc, size); err != nil {
		s.deleteServiceRow(ctx, svc.ID)
		return svc, err
	}
	if envKeys == nil || len(envKeys) > 0 {
		svc.env = env
		if svc.AddedVars, svc.KeptVars, err = s.addEngineReferences(ctx, env, svc, envKeys); err != nil {
			s.deleteServiceRow(ctx, svc.ID)
			return svc, err
		}
	}
	go s.provisionEngine(svc.ID, opCreate, "")
	return svc, nil
}

// sizeNewEngine stores the limits and backup retention a new engine-backed service
// starts with, before it's provisioned, so its first container already has them.
// Retention is skipped for engines without backups.
func (s *server) sizeNewEngine(ctx context.Context, svc *Service, size serviceSettings) error {
	if size.CPULimit == nil && size.MemoryLimitMB == nil && size.BackupRetention == nil {
		return nil
	}
	if _, err := backuper(*svc); err != nil {
		size.BackupRetention = nil
	}
	if err := checkLimits(size); err != nil {
		return err
	}
	if err := checkBackupSettings(*svc, size); err != nil {
		return err
	}
	if err := s.updateServiceSettings(ctx, svc.ID, size); err != nil {
		return err
	}
	if size.CPULimit != nil {
		svc.CPULimit = *size.CPULimit
	}
	if size.MemoryLimitMB != nil {
		svc.MemoryLimitMB = *size.MemoryLimitMB
	}
	if size.BackupRetention != nil {
		svc.BackupRetention = *size.BackupRetention
	}
	return nil
}

// provisionEngine starts an engine-backed service, then redeploys the services that use
// it, recorded as one of its deployments: kind says why (create, restart, upgrade,
// restore, resume), reason adds detail. It runs in the background.
func (s *server) provisionEngine(id, kind, reason string) {
	ctx, done := s.beginOp(context.Background(), id, kind, reason)
	svc, err := s.startEngineRetrying(ctx, id)
	if err != nil {
		done(err)
		return
	}
	s.finishEngineProvisioning(ctx, id, svc)
	done(nil)
}

// startEngineRetrying starts service id's engine, waiting startRetries between failed
// tries. It returns the service as last read, and why it isn't running, if it isn't: it
// was deleted meanwhile, or every try failed (it's marked failed then).
func (s *server) startEngineRetrying(ctx context.Context, id string) (Service, error) {
	var svc Service
	var err error
	// Starting is repeatable (the container is recreated on the same data), so a failure
	// that may be passing (a node briefly unreachable, an image pull) is retried.
	linkWaits := 0
	for attempt := 1; ; attempt++ {
		if svc, err = s.serviceByID(ctx, id); errors.Is(err, errNotFound) {
			return svc, errors.New("it was deleted while starting")
		}
		if err == nil {
			if err := s.refuseSuspended(ctx, svc.env.project.WorkspaceID); err != nil {
				s.setServiceState(ctx, id, svcFailed, err.Error())
				return svc, err // nothing starts in a suspended workspace (suspend.go)
			}
			runner.Remove(ctx, engineContainer(svc)) // a running one, when restarting
			err = s.startEngine(ctx, svc)
		}
		if err == nil {
			return svc, nil
		}
		slog.Error("starting a database", "service", id, "attempt", attempt, "err", err)
		if isNodeConnError(err.Error()) && linkWaits < 10 {
			// The platform's link to a node dropped, not the database: wait for the nodes
			// and try again without counting it against the database's tries.
			linkWaits++
			if linkWaits == 1 {
				opStep(ctx, "waiting to start")
			}
			s.setServiceState(ctx, id, svcProvisioning, "waiting to start")
			waitForRemoteNodes(ctx, nodeWait)
			attempt--
			continue
		}
		runner.Remove(ctx, engineContainer(svc))
		if attempt > len(startRetries) {
			err = errors.New(publicError(err)) // its reference is the one the service, the log and the record show
			s.setServiceState(ctx, id, svcFailed, err.Error())
			return svc, err
		}
		if _, restoring := s.recoveries.Load(id); restoring {
			// A restore fetches its data first: start that over, rather than starting on half of it.
			runner.RemoveVolumes(ctx, engineVolume(svc))
		}
		wait := startRetries[attempt-1]
		fault := opFault(err) // one reference for the log and the service
		opNote(ctx, "try %d of %d failed: %s", attempt, len(startRetries)+1, fault)
		opStep(ctx, "trying again in %s", wait)
		s.setServiceState(ctx, id, svcProvisioning, fmt.Sprintf("starting failed (try %d of %d), trying again in %s: %s", attempt, len(startRetries)+1, wait, fault))
		time.Sleep(wait)
	}
}

// finishEngineProvisioning brings up what follows a running database (its read
// replicas, a branch's data, the connection pooler), redeploys the services that use
// it, and marks it ready. Failures along the way are logged; it's marked ready anyway.
func (s *server) finishEngineProvisioning(ctx context.Context, id string, svc Service) {
	var err error
	// Redeploy the services that use it before reporting ready, so a client that sees
	// "ready" also sees their redeploys. Check again afterwards for references made in
	// between; later ones take effect on the services' next deploys.
	handled := map[string]bool{}
	redeployUsers := func() {
		users, err := s.usersOf(ctx, svc)
		if err != nil {
			slog.Error("listing the services that use it", "service", id, "err", err)
			return
		}
		for _, u := range users {
			if handled[u.ID] {
				continue
			}
			handled[u.ID] = true
			u.env = svc.env
			opStep(ctx, "redeploying %s, which uses it", u.Name)
			if _, err := s.release(ctx, u, svc.Name+" is ready"); err != nil {
				slog.Error("redeploying a service that uses it", "service", u.ID, "err", err)
				opNote(ctx, "%s didn't redeploy: %s", u.Name, opFault(err))
			}
		}
	}
	if svc.ReadReplicas > 0 {
		opStep(ctx, "starting read replicas (%d)", svc.ReadReplicas)
		if svc, err = s.serviceByID(ctx, id); err == nil {
			err = s.setReadReplicas(ctx, svc)
		}
		if err != nil {
			slog.Error("starting read replicas", "service", id, "err", err)
			opNote(ctx, "read replicas didn't start: %s", opFault(err))
		}
	}
	s.copyBranchData(ctx, id) // a clone with data gets it before it's reported ready
	if svc, err := s.serviceByID(ctx, id); err == nil && poolingOn(svc) {
		opStep(ctx, "starting the connection pooler")
		if _, err := s.syncPooler(ctx, svc); err != nil {
			slog.Error("starting the connection pooler", "service", id, "err", err)
			opNote(ctx, "the connection pooler didn't start: %s", opFault(err))
		}
	}
	redeployUsers()
	note := ""
	if v, ok := s.branchErrors.LoadAndDelete(id); ok {
		note = v.(string)
	}
	opStep(ctx, "ready")
	if err := s.setServiceState(ctx, id, svcReady, note); err != nil {
		slog.Error("marking ready", "service", id, "err", err)
		return
	}
	slog.Info("service ready", "service", svc.Name, "id", svc.ID, "engine", svc.Engine)
	redeployUsers()
}

// restartService starts a service again: a database's container is recreated on its
// data (with the same retries as provisioning), an app or worker is redeployed.
func (s *server) restartService(ctx context.Context, svc Service) (*Deployment, error) {
	if !svc.engineBacked() {
		return s.redeploy(ctx, svc)
	}
	return nil, s.reprovisionEngine(ctx, svc, opRestart, "")
}

// reprovisionEngine recreates a database's container on its data in the background, as
// a deployment of kind (restart, upgrade) with reason. It refuses one that's already
// starting, or whose restore didn't finish.
func (s *server) reprovisionEngine(ctx context.Context, svc Service, kind, reason string) error {
	var restoring bool
	if err := s.db.QueryRow(ctx, `SELECT restoring FROM services WHERE id = $1`, svc.ID).Scan(&restoring); err != nil {
		return err
	}
	switch {
	case svc.Status == svcProvisioning:
		return conflictf("%s is already starting", svc.Name)
	case restoring:
		return conflictf("%s's restore to a point in time didn't finish, so its data is incomplete: delete it and restore again", svc.Name)
	}
	claimed, err := s.claimProvisioning(ctx, svc.ID, svcReady, svcFailed)
	if err != nil {
		return err
	}
	if !claimed { // something else started on it since it was read
		return conflictf("%s is already starting", svc.Name)
	}
	go s.provisionEngine(svc.ID, kind, reason)
	return nil
}

// needRunningEngine refuses, as a conflict, a database that isn't ready or has no
// container to run commands in.
func needRunningEngine(svc Service) error {
	if svc.Status != svcReady || svc.Container == "" {
		return conflictf("%s is %s; try again once it's ready", svc.Name, svc.Status)
	}
	return nil
}

// handleRestart restarts a service: 202 for a database (it restarts in the background),
// 201 with the deployment for an app or worker.
func (s *server) handleRestart(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var d *Deployment
	if err == nil {
		d, err = s.restartService(context.WithoutCancel(r.Context()), svc)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	if d != nil {
		writeJSON(w, http.StatusCreated, d)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
