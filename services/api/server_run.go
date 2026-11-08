// What runs once the server is built: shutting down on a signal, the node fleet,
// recovering work a previous run left unfinished, the background loops and the HTTP
// listener, with its health check. Building the server is in server_setup.go.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// stopOnSignal stops the SSH tunnel before any exit: on SIGINT, SIGTERM or SIGHUP,
// and before fatal errors. Otherwise its ssh outlives the API, holding its ports.
func (s *server) stopOnSignal() {
	beforeExit = s.stopTunnel
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		<-sig
		s.stopTunnel()
		os.Exit(0)
	}()
}

// startFleet loads the nodes, starts the tunnel to remote ones and waits up to 20
// seconds for them before watching their health. A bad nodes file is fatal.
func (s *server) startFleet(ctx context.Context) {
	if err := loadNodes(s.dataDir); err != nil {
		fatal("nodes", err)
	}
	if err := setupRegistryAuth(s.dataDir); err != nil { // before any push or pull (registry_auth.go)
		fatal("registry credentials", err)
	}
	fleet.onReturn = s.fenceReturning // before anything checks the nodes
	go s.runNetworkPolicy()           // what containers on the nodes may reach (egress.go)
	go s.runTunnel()
	waitForNodes(20 * time.Second)
	go s.runFleet()
}

// startBackgroundWork starts the loops that run for the life of the process:
// scheduling, telemetry, alerts, domain checks, clean-up, backups, failover, scaling,
// wake-ups and change notifications. Failing to serve wake-ups is fatal.
func (s *server) startBackgroundWork(ctx context.Context) {
	// Before the scheduler, the sleeper and the maintenance deploys can start a preview's
	// containers from a config that still holds a protected environment's secrets.
	s.dropPreviewSecrets()
	go s.runScheduler()
	s.startTelemetry(ctx)
	go s.runAlerts()
	go s.runDomainChecks()
	go s.runReaper()
	go s.runLogSweeper() // old and orphaned log files (logfiles.go)
	go s.runBuildCleanup()
	go s.runPITRBackups()
	go s.runArchiveAccounts() // each archive's own storage account (pitr_storage.go)
	go s.runFailover()
	go s.runAutoscaler()
	go s.runSleeper()
	go s.runSuspensionSweep()
	go s.watchVolumes()
	if err := s.serveWakes(); err != nil {
		fatal("wake-ups", err)
	}
	go s.listenChanges()
	go s.rebindPorts()
	go s.recreateArgvPasswords()
	go s.recreateForStorageNetwork()
}

// listenAndServe registers the routes and serves them on API_ADDR until serving
// fails, which is fatal.
func (s *server) listenAndServe() {
	rt := &router{mux: http.NewServeMux(), s: s}
	s.registerRoutes(rt)

	// Loopback only, and guarded: there's no auth yet (roadmap phase 4).
	addr := env("API_ADDR", "127.0.0.1:8080")
	slog.Info("api listening", "addr", addr)
	go watchStalls()
	if loopbackName(urlHost(s.dashboardURL)) {
		slog.Warn("DASHBOARD_URL is on localhost, so apps on localhost ports get the dashboard's cookies; use " + defaultDashboardURL)
	}
	if err := http.ListenAndServe(addr, guard(s.onDashboardHost(watchRequests(rt.mux)))); err != nil {
		fatal("serve", err)
	}
}

// health checks each dependency; healthy is false if any check isn't "ok".
func (s *server) health(ctx context.Context) (checks map[string]string, healthy bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	checks = map[string]string{"postgres": "ok", "nats": "ok"}
	if err := s.db.Ping(ctx); err != nil {
		checks["postgres"] = err.Error()
	}
	if !s.nc.IsConnected() {
		checks["nats"] = s.nc.Status().String()
	}
	// Remote nodes, over the SSH tunnel: down is unhealthy; reconnects are worth knowing.
	for _, n := range fleet.remoteNodes() {
		checks["node "+n.ID] = "ok"
		if !n.up.Load() {
			checks["node "+n.ID] = "unreachable: commands for it wait up to " + nodeWait.String() + " for it to return"
		}
	}
	// What containers on each node may reach: without the policy, the platform itself.
	for _, n := range fleet.all() {
		checks["network policy "+n.ID] = nodePolicies.status(n.ID)
	}
	// Whether archive accounts are kept to their own prefix (none is made if not).
	if st := scopedStorageStatus(); st != "" {
		checks[storageCheck] = st
	}
	// Whether the registry takes the platform's tokens, where nodes fetch images through it.
	if fleet.cfg.Relay.Registry != "" {
		checks["registry tokens"] = registryTokenStatus(ctx)
	}
	if len(fleet.remoteNodes()) > 0 {
		checks["tunnel"] = "ok"
		if n := tunnelDropsSince(time.Hour); n > 0 {
			checks["tunnel"] = fmt.Sprintf("ok · dropped and reconnected %d times in the last hour", n)
		}
	}

	healthy = true
	for _, v := range checks {
		if !strings.HasPrefix(v, "ok") {
			healthy = false
		}
	}
	return checks, healthy
}

// handleHealthz answers GET /healthz with each check, and 503 if any failed. Only
// operators see each node's network policy; anyone else, whether it's all ok.
func (s *server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	checks, healthy := s.health(r.Context())
	policyChecksFor(checks, s.operatorRequest(r))
	status := http.StatusOK
	if !healthy {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, checks)
}

// recoverInterrupted resumes deploys that were mid-flight when the API last stopped
// (failsafe.go), fails provisioning and job runs that were, and removes the containers
// they had started.
func (s *server) recoverInterrupted(ctx context.Context) error {
	if err := s.resumeInterrupted(ctx); err != nil {
		return err
	}
	var containers []string
	if err := s.failInterruptedRuns(ctx); err != nil {
		return err
	}
	if err := s.failInterruptedOps(ctx); err != nil {
		return err
	}
	if err := s.failInterruptedBackups(ctx); err != nil {
		return err
	}
	if names, err := labelled(ctx, "label=tarmac.run"); err == nil {
		containers = append(containers, names...)
	}
	resume, engineContainers, err := s.interruptedServices(ctx)
	for _, c := range append(containers, engineContainers...) {
		if c != "" {
			runner.Remove(ctx, c)
		}
	}
	for _, id := range resume {
		slog.Info("resuming a database that was starting when the API stopped", "service", id)
		go s.provisionEngine(id, opResume, "starting again: it was interrupted before it finished")
	}
	return err
}

// reconcileRoutes makes the routes bucket match the live deployments: stale routes
// (from deleted apps or older schemas) go, and every live app gets its route.
func (s *server) reconcileRoutes(ctx context.Context) error {
	want, err := s.liveRoutes(ctx)
	if err != nil {
		return err
	}
	keys, err := s.routes.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return err
	}
	for _, k := range keys {
		if _, ok := want[k]; !ok {
			if err := s.routes.Delete(ctx, k); err != nil {
				return err
			}
			slog.Info("removed stale route", "domain", k)
		}
	}
	for host, value := range want {
		if _, err := s.routes.Put(ctx, host, value); err != nil {
			return err
		}
	}
	return nil
}
