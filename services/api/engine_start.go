// Starting a database's container: its spec from the engine (configured, and archiving
// or recovering for point-in-time restore), on the node holding its data, on a free host
// port, then waiting for it and setting it up. Provisioning, which retries this, is in
// engine_services.go.

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"time"

	"tarmac/api/engines"
)

// engineLaunch is what startEngine works out about a database's container before it
// runs it.
type engineLaunch struct {
	e          engines.Engine
	spec       engines.Container
	settings   map[string]string // the effective settings; nil for an engine without any
	archive    map[string]string // the point-in-time archive's settings, given once it's started; nil without
	recovering *recovery         // set on a point-in-time restore's first start
	ready      time.Duration     // how long the server may take to accept connections
	storage    bool              // it reaches object storage (point-in-time archiving)
}

// startEngine runs the engine's container on the environment's private network under
// the service's name, with a host port for tools on this machine.
func (s *server) startEngine(ctx context.Context, svc Service) error {
	l, err := s.engineLaunchFor(ctx, svc)
	if err != nil {
		return err
	}
	opStep(ctx, "starting %s %s", l.e.Name(), svc.Version)
	if l.recovering != nil {
		opNote(ctx, "recovering its data from a backup first, which can take a while")
	}
	used, err := s.usedEnginePorts(ctx)
	if err != nil {
		return err
	}
	envFile, cleanup, err := writeEnvFile(l.spec.Env)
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
	nctx := withNode(ctx, n)
	if strings.HasPrefix(l.spec.Image, "tarmac/") { // built here (the point-in-time archiver); a node pulls public images itself
		if err := ensureImage(nctx, n, l.spec.Image, io.Discard); err != nil {
			return infra(err) // tarmac's own image, not the user's
		}
	}
	if err := s.runEngineContainer(nctx, svc, l, n, envFile, used); err != nil || l.recovering == nil {
		return err
	}
	return s.restartRecovered(ctx, svc)
}

// restartRecovered recreates a database restored to a point in time once it has
// recovered (finishRecovery), without the source archive's settings (its key and where
// it is), before anything reports it ready.
func (s *server) restartRecovered(ctx context.Context, svc Service) error {
	if _, ok := s.recoveries.Load(svc.ID); ok {
		return errors.New("recovered, but still set to recover") // it would recover again
	}
	opStep(ctx, "restarting without the restore's settings")
	runner.Remove(ctx, engineContainer(svc))
	return s.startEngine(ctx, svc)
}

// engineLaunchFor builds svc's container spec: the engine's, configured with its
// settings, and archiving (or recovering) for point-in-time restore. It fails for an
// unknown engine, or when the archive can't be set up.
func (s *server) engineLaunchFor(ctx context.Context, svc Service) (engineLaunch, error) {
	e, ok := engines.Get(svc.Engine)
	if !ok {
		return engineLaunch{}, fmt.Errorf("unknown engine %q", svc.Engine)
	}
	l := engineLaunch{e: e, spec: e.Container(svc.Version, svc.Credentials),
		settings: engines.Effective(e, svc.SettingOverrides), ready: engineReadyTimeout}
	if conf, ok := e.(engines.Configurable); ok {
		conf.Configure(&l.spec, svc.Credentials, l.settings)
	}
	var err error
	if l.archive, l.recovering, err = s.archiveSpec(ctx, svc, &l.spec); err != nil { // point-in-time restore (pitr.go)
		return l, err
	}
	if l.recovering != nil { // fetching a base backup and replaying the log can take a while
		l.ready = recoveryTimeout
	}
	_, pit := pointInTime(svc)
	l.storage = pit && svc.PITR
	return l, nil
}

// runEngineContainer runs svc's container on node n, on a random free host port (up to
// five tries), records it, and sets it up (setUpStartedEngine).
func (s *server) runEngineContainer(ctx context.Context, svc Service, l engineLaunch, n *node, envFile string, used map[int]bool) error {
	container := engineContainer(svc)
	storageHosts := ""
	if l.storage { // archiving: on the node's storage network too, which reaches object storage
		var err error
		if storageHosts, err = ensureStorageAccess(ctx, n); err != nil {
			return infra(fmt.Errorf("point-in-time archiving: %w", err))
		}
	}
	runErr := errors.New("no free host port")
	for range 5 {
		port := engineHostPortMin + rand.IntN(engineHostPortMax-engineHostPortMin+1)
		if used[port] {
			continue
		}
		cpu, mem := svc.limits()
		inst := InstanceSpec{Name: container, Image: l.spec.Image, Entrypoint: l.spec.Entrypoint, Command: l.spec.Args,
			EnvFile: envFile, Network: envNetwork(svc.env), Aliases: []string{svc.Name},
			Labels: []string{"tarmac.service=" + svc.ID, "tarmac.engine=" + svc.Engine},
			Mounts: []Mount{{Volume: engineVolume(svc), Path: l.spec.DataDir}},
			// For tools and tunnels, not other containers: loopback here; a remote node's own
			// address, which only the platform reaches (through the SOCKS proxy): the node's
			// network policy keeps containers from it (egress.go).
			Publish: &Publish{HostIP: publishIP(n), HostPort: port, Port: l.spec.Port},
			CPU:     cpu, MemoryMB: mem, ExtraHosts: l.spec.ExtraHosts}
		if storageHosts != "" {
			withStorageAccess(&inst, storageHosts)
			inst.Labels = append(inst.Labels, archiveAccountLabel) // its own archive account (pitr_storage.go)
		}
		var out bytes.Buffer
		if runErr = runner.Start(ctx, inst, &out); runErr == nil {
			opNote(ctx, "started")
			if err := s.setServiceContainer(ctx, svc.ID, container, port); err != nil {
				return err
			}
			return s.setUpStartedEngine(ctx, svc, l, container)
		}
		runErr = fmt.Errorf("%w: %s", runErr, bytes.TrimSpace(out.Bytes()))
	}
	return infra(fmt.Errorf("starting container: %w", runErr))
}

// setUpStartedEngine gives a just-started container its archive settings, waits for it
// to accept connections, finishes a point-in-time recovery, runs the engine's init
// commands, brings its app account in line, and applies its settings.
func (s *server) setUpStartedEngine(ctx context.Context, svc Service, l engineLaunch, container string) error {
	if err := giveArchiveSettings(ctx, l, container); err != nil { // it waits for them to start (pitr.go)
		return err
	}
	opStep(ctx, "waiting for it to accept connections")
	if err := waitFor(ctx, container, l.e.ReadyCheck(svc.Credentials), l.ready); err != nil {
		return err
	}
	if l.recovering != nil {
		opStep(ctx, "finishing the recovery")
		if err := s.finishRecovery(ctx, svc, container); err != nil {
			return err
		}
	}
	if init, ok := l.e.(engines.Initializer); ok {
		opStep(ctx, "setting it up")
		for _, cmd := range init.InitCommands(svc.Credentials) {
			if err := waitEngineReady(ctx, container, cmd); err != nil {
				return fmt.Errorf("initializing: %w", err)
			}
		}
	}
	if err := setUpAppAccount(ctx, svc, l.e, container); err != nil {
		return err
	}
	return applyStartSettings(ctx, svc, l, container)
}

// applyStartSettings applies a Configurable engine's settings to its just-started
// server, and restarts it once if some only take effect on a restart (Restarter).
func applyStartSettings(ctx context.Context, svc Service, l engineLaunch, container string) error {
	conf, ok := l.e.(engines.Configurable)
	if !ok {
		return nil
	}
	opStep(ctx, "applying its settings")
	if err := runInContainer(ctx, container, conf.ApplyCommands(svc.Credentials, l.settings)); err != nil {
		return fmt.Errorf("applying settings: %w", err)
	}
	// Settings only read at startup (new data, an upgrade): restart once for them.
	r, ok := l.e.(engines.Restarter)
	if !ok {
		return nil
	}
	if out, err := runner.ExecOutput(ctx, container, r.PendingRestart(svc.Credentials)); err == nil && out == "t" {
		opStep(ctx, "restarting once for settings it reads at startup")
		if err := runner.Restart(ctx, container); err != nil {
			return infra(fmt.Errorf("restarting for settings: %w", err))
		}
		if err := waitFor(ctx, container, l.e.ReadyCheck(svc.Credentials), l.ready); err != nil {
			return err
		}
	}
	return nil
}

// setUpAppAccount creates or updates the app account in a just-started container
// (engines.AppAccounts), for engines that have one, retrying like init commands.
func setUpAppAccount(ctx context.Context, svc Service, e engines.Engine, container string) error {
	acc, ok := e.(engines.AppAccounts)
	if !ok {
		return nil
	}
	for _, cmd := range acc.AppAccountCommands(svc.Credentials) {
		if err := waitEngineReady(ctx, container, cmd); err != nil {
			return fmt.Errorf("setting up the app account: %w", err)
		}
	}
	return nil
}

// waitEngineReady runs check in the container until it succeeds, for up to
// engineReadyTimeout (see waitFor).
func waitEngineReady(ctx context.Context, container string, check []string) error {
	return waitFor(ctx, container, check, engineReadyTimeout)
}

// waitFor runs check in the container until it succeeds, the container stops, or timeout.
func waitFor(ctx context.Context, container string, check []string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if runner.Exec(ctx, container, check, io.Discard) == nil {
			return nil
		}
		st, err := runner.State(ctx, container)
		if err != nil {
			return infra(err)
		}
		if st.Status == "exited" || st.Status == "dead" {
			var logs bytes.Buffer
			runner.Logs(ctx, container, 20, false, &logs)
			return fmt.Errorf("exited during startup: %s", strings.TrimSpace(logs.String()))
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("not ready after %s", timeout)
}
