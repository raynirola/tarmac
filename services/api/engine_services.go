package main

// Engine-backed services (databases, caches, ...) and links. Nothing here knows about a
// specific engine: everything type-specific comes from the engines package.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"tarmac/api/engines"
)

const (
	engineHostPortMin  = 30000
	engineHostPortMax  = 39999
	engineReadyTimeout = 2 * time.Minute
)

// startRetries are the waits between attempts to start a database before it's marked failed.
var startRetries = []time.Duration{5 * time.Second, 20 * time.Second, 60 * time.Second}

var envPrefixPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,30}$`)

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

// createEngineService creates and starts provisioning an engine-backed service. With
// linkTo it also links the service to that app or worker, creating it if needed, so
// its first deploy already has the connection variables.
func (s *server) createEngineService(ctx context.Context, env Environment, engine, name, version, linkTo, prefix string) (Service, error) {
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
	var user Service
	if linkTo != "" {
		if err := checkName("service", linkTo); err != nil {
			return Service{}, err
		}
		var err error
		if user, err = s.getService(ctx, env, linkTo); errors.Is(err, errNotFound) {
			user, err = s.createService(ctx, env, Service{Name: linkTo, Type: typeApp})
		}
		if err != nil {
			return Service{}, err
		}
	}

	svc, err := s.createService(ctx, env, Service{Name: name, Type: e.Category(), Engine: e.Type(), Version: version,
		Status: svcProvisioning, Credentials: e.NewCredentials(name)})
	if errors.Is(err, errExists) {
		return svc, conflictf("%s/%s already has a service named %s; pass a name", env.project.Name, env.Name, name)
	}
	if err != nil {
		return svc, err
	}
	if linkTo != "" {
		// The target isn't ready, so this only records the link; provisionEngine
		// redeploys the linked service once it is.
		if _, err := s.linkServices(ctx, user, svc, prefix); err != nil {
			s.deleteServiceRow(ctx, svc.ID)
			return svc, err
		}
	}
	go s.provisionEngine(svc.ID)
	return svc, nil
}

// provisionEngine starts an engine-backed service, then redeploys the services linked
// to it while it was starting. It runs in the background.
func (s *server) provisionEngine(id string) {
	ctx := context.Background()
	var svc Service
	var err error
	// Starting is repeatable (the container is recreated on the same data), so a failure
	// that may be passing (a node briefly unreachable, an image pull) is retried.
	linkWaits := 0
	for attempt := 1; ; attempt++ {
		if svc, err = s.serviceByID(ctx, id); errors.Is(err, errNotFound) {
			return // deleted meanwhile
		}
		if err == nil {
			docker(ctx, io.Discard, "rm", "-f", engineContainer(svc)) // a running one, when restarting
			err = s.startEngine(ctx, svc)
		}
		if err == nil {
			break
		}
		slog.Error("starting a database", "service", id, "attempt", attempt, "err", err)
		if isNodeConnError(err.Error()) && linkWaits < 10 {
			// The platform's link to a node dropped, not the database: wait for the nodes
			// and try again without counting it against the database's tries.
			linkWaits++
			s.setServiceState(ctx, id, svcProvisioning, "waiting for the link to its node to come back")
			waitForRemoteNodes(ctx, nodeWait)
			attempt--
			continue
		}
		docker(ctx, io.Discard, "rm", "-f", engineContainer(svc))
		if attempt > len(startRetries) {
			s.setServiceState(ctx, id, svcFailed, err.Error())
			return
		}
		if _, restoring := s.recoveries.Load(id); restoring {
			// A restore fetches its data first: start that over, rather than starting on half of it.
			docker(ctx, io.Discard, "volume", "rm", "-f", engineVolume(svc))
		}
		wait := startRetries[attempt-1]
		s.setServiceState(ctx, id, svcProvisioning, fmt.Sprintf("starting failed (try %d of %d), trying again in %s: %v", attempt, len(startRetries)+1, wait, err))
		time.Sleep(wait)
	}

	// Redeploy linked services before reporting ready, so a client that sees "ready"
	// also sees their redeploys. Check again afterwards for links made in between;
	// links made after that see "ready" and redeploy themselves.
	handled := map[string]bool{}
	redeployUsers := func() {
		users, err := s.linkedBy(ctx, id)
		if err != nil {
			slog.Error("listing linked services", "service", id, "err", err)
			return
		}
		for _, u := range users {
			if handled[u.ID] {
				continue
			}
			handled[u.ID] = true
			u.env = svc.env
			if _, err := s.release(ctx, u, svc.Name+" is ready"); err != nil {
				slog.Error("redeploying linked service", "service", u.ID, "err", err)
			}
		}
	}
	if svc.ReadReplicas > 0 {
		if svc, err = s.serviceByID(ctx, id); err == nil {
			err = s.setReadReplicas(ctx, svc)
		}
		if err != nil {
			slog.Error("starting read replicas", "service", id, "err", err)
		}
	}
	s.copyBranchData(ctx, id) // a clone with data gets it before it's reported ready
	if svc, err := s.serviceByID(ctx, id); err == nil && poolingOn(svc) {
		if _, err := s.syncPooler(ctx, svc); err != nil {
			slog.Error("starting the connection pooler", "service", id, "err", err)
		}
	}
	redeployUsers()
	note := ""
	if v, ok := s.branchErrors.LoadAndDelete(id); ok {
		note = v.(string)
	}
	if err := s.setServiceState(ctx, id, svcReady, note); err != nil {
		slog.Error("marking ready", "service", id, "err", err)
		return
	}
	slog.Info("service ready", "service", svc.Name, "id", svc.ID, "engine", svc.Engine)
	redeployUsers()
}

// startEngine runs the engine's container on the environment's private network under
// the service's name, with a host port for tools on this machine.
func (s *server) startEngine(ctx context.Context, svc Service) error {
	e, ok := engines.Get(svc.Engine)
	if !ok {
		return fmt.Errorf("unknown engine %q", svc.Engine)
	}
	spec := e.Container(svc.Version, svc.Credentials)
	conf, configurable := e.(engines.Configurable)
	settings := engines.Effective(e, svc.SettingOverrides)
	if configurable {
		conf.Configure(&spec, svc.Credentials, settings)
	}
	recovering, err := s.archiveSpec(ctx, svc, &spec) // point-in-time restore (pitr.go)
	if err != nil {
		return err
	}
	ready := engineReadyTimeout
	if recovering != nil { // fetching a base backup and replaying the log can take a while
		ready = recoveryTimeout
	}
	used, err := s.usedEnginePorts(ctx)
	if err != nil {
		return err
	}
	envFile, cleanup, err := writeEnvFile(spec.Env)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := ensureEnvNetwork(ctx, svc.env); err != nil {
		return err
	}
	// A database stays on the node holding its data (nodes.go).
	n, err := s.pinnedNode(ctx, svc)
	if err != nil {
		return err
	}
	ctx = withNode(ctx, n)
	if strings.HasPrefix(spec.Image, "tarmac/") { // built here (the point-in-time archiver); a node pulls public images itself
		if err := ensureImage(ctx, n, spec.Image, io.Discard); err != nil {
			return err
		}
	}

	container := engineContainer(svc)
	runErr := errors.New("no free host port")
	for range 5 {
		port := engineHostPortMin + rand.IntN(engineHostPortMax-engineHostPortMin+1)
		if used[port] {
			continue
		}
		args := []string{"run", "-d", "--name", container, "--restart", "unless-stopped",
			"--network", envNetwork(svc.env), "--network-alias", svc.Name,
			"--label", "tarmac.service=" + svc.ID, "--label", "tarmac.engine=" + svc.Engine,
			"--env-file", envFile, "-v", engineVolume(svc) + ":" + spec.DataDir,
			// For tools and tunnels, not other containers: loopback here; a remote node's own
			// address, which only the platform reaches (through the SOCKS proxy).
			"-p", fmt.Sprintf("%s:%d:%d", publishIP(n), port, spec.Port)}
		args = append(args, limitArgs(svc)...)
		if spec.Entrypoint != "" {
			args = append(args, "--entrypoint", spec.Entrypoint)
		}
		for _, h := range spec.ExtraHosts {
			args = append(args, "--add-host", h)
		}
		var out bytes.Buffer
		if runErr = docker(ctx, &out, append(append(args, spec.Image), spec.Args...)...); runErr == nil {
			if err := s.setServiceContainer(ctx, svc.ID, container, port); err != nil {
				return err
			}
			if err := waitFor(ctx, container, e.ReadyCheck(svc.Credentials), ready); err != nil {
				return err
			}
			if recovering != nil {
				if err := s.finishRecovery(ctx, svc, container); err != nil {
					return err
				}
			}
			if init, ok := e.(engines.Initializer); ok {
				for _, cmd := range init.InitCommands(svc.Credentials) {
					if err := waitEngineReady(ctx, container, cmd); err != nil {
						return fmt.Errorf("initializing: %w", err)
					}
				}
			}
			if configurable {
				if err := runInContainer(ctx, container, conf.ApplyCommands(svc.Credentials, settings)); err != nil {
					return fmt.Errorf("applying settings: %w", err)
				}
				// Settings only read at startup (new data, an upgrade): restart once for them.
				if r, ok := e.(engines.Restarter); ok {
					if out, err := dockerOutput(ctx, append([]string{"exec", container}, r.PendingRestart(svc.Credentials)...)...); err == nil && out == "t" {
						if err := docker(ctx, io.Discard, "restart", container); err != nil {
							return fmt.Errorf("restarting for settings: %w", err)
						}
						if err := waitFor(ctx, container, e.ReadyCheck(svc.Credentials), ready); err != nil {
							return err
						}
					}
				}
			}
			return nil
		}
		runErr = fmt.Errorf("%w: %s", runErr, bytes.TrimSpace(out.Bytes()))
		docker(ctx, io.Discard, "rm", "-f", container)
	}
	return fmt.Errorf("starting container: %w", runErr)
}

func waitEngineReady(ctx context.Context, container string, check []string) error {
	return waitFor(ctx, container, check, engineReadyTimeout)
}

// waitFor runs check in the container until it succeeds, the container stops, or timeout.
func waitFor(ctx context.Context, container string, check []string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if docker(ctx, io.Discard, append([]string{"exec", container}, check...)...) == nil {
			return nil
		}
		state, err := dockerOutput(ctx, "inspect", "-f", "{{.State.Status}}", container)
		if err != nil {
			return err
		}
		if state == "exited" || state == "dead" {
			logs, _ := dockerOutput(ctx, "logs", "--tail", "20", container)
			return fmt.Errorf("exited during startup: %s", logs)
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("not ready after %s", timeout)
}

// handleLink links {"target", "prefix"?} to the service and redeploys it.
func (s *server) handleLink(w http.ResponseWriter, r *http.Request) {
	var req struct{ Target, Prefix string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	svc, err := s.pathService(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	target, err := s.getService(ctx, svc.env, req.Target)
	if errors.Is(err, errNotFound) {
		err = notFoundf("%s/%s has no service named %s", svc.env.project.Name, svc.env.Name, req.Target)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	d, err := s.linkServices(ctx, svc, target, req.Prefix)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"deployment": d})
}

// linkServices records the link and redeploys svc if target is ready. It refuses links
// whose variables would collide with another link's; a prefix avoids that.
func (s *server) linkServices(ctx context.Context, svc, target Service, prefix string) (*Deployment, error) {
	switch {
	case svc.engineBacked():
		return nil, badRequestf("%s is a %s; only apps and workers can be linked to other services", svc.Name, svc.Type)
	case !target.engineBacked():
		return nil, badRequestf("%s is an %s; link databases and caches. Apps reach each other at <name>:%d on the private network", target.Name, target.Type, appPort)
	case prefix != "" && !envPrefixPattern.MatchString(prefix):
		return nil, badRequestf("prefixes are uppercase letters, digits and _, e.g. CACHE")
	}
	existing, err := s.links(ctx, svc)
	if err != nil {
		return nil, err
	}
	newKeys := linkEnv(target, prefix)
	for _, l := range existing {
		for k := range linkEnv(l.target, l.Prefix) {
			if _, clash := newKeys[k]; clash && l.Target != target.Name {
				return nil, conflictf("%s already gets %s from %s; link with a prefix (e.g. --prefix %s) to keep both",
					svc.Name, k, l.Target, strings.ToUpper(strings.ReplaceAll(target.Name, "-", "_")))
			}
		}
	}
	if err := s.insertLink(ctx, svc.ID, target.ID, prefix); errors.Is(err, errExists) {
		return nil, conflictf("%s is already linked to %s", svc.Name, target.Name)
	} else if err != nil {
		return nil, err
	}
	if target.Status != svcReady {
		return nil, nil
	}
	return s.release(ctx, svc, "linked "+target.Name)
}

func (s *server) handleUnlink(w http.ResponseWriter, r *http.Request) {
	ctx := context.WithoutCancel(r.Context())
	svc, err := s.pathService(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	name := r.PathValue("target")
	target, err := s.getService(ctx, svc.env, name)
	if err == nil {
		err = s.deleteLink(ctx, svc.ID, target.ID)
	}
	if errors.Is(err, errNotFound) {
		err = notFoundf("%s isn't linked to %s", svc.Name, name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	d, err := s.release(ctx, svc, "unlinked "+name)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deployment": d})
}

// restartService starts a service again: a database's container is recreated on its
// data (with the same retries as provisioning), an app or worker is redeployed.
func (s *server) restartService(ctx context.Context, svc Service) (*Deployment, error) {
	if !svc.engineBacked() {
		return s.redeploy(ctx, svc)
	}
	var restoring bool
	if err := s.db.QueryRow(ctx, `SELECT restoring FROM services WHERE id = $1`, svc.ID).Scan(&restoring); err != nil {
		return nil, err
	}
	switch {
	case svc.Status == svcProvisioning:
		return nil, conflictf("%s is already starting", svc.Name)
	case restoring:
		return nil, conflictf("%s's restore to a point in time didn't finish, so its data is incomplete: delete it and restore again", svc.Name)
	}
	if err := s.setServiceState(ctx, svc.ID, svcProvisioning, ""); err != nil {
		return nil, err
	}
	go s.provisionEngine(svc.ID)
	return nil, nil
}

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
