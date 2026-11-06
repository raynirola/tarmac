// Command api is the tarmac control-plane API and dashboard.
//
// Resources nest as workspace → project → environment → service → deployment
// (see docs/roadmap.md). Each account works in its own workspaces.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

type server struct {
	db              *pgxpool.Pool
	nc              *nats.Conn
	routes          jetstream.KeyValue // domain label → "host:port", watched by the edge router
	dataDir         string             // build workspaces and deploy logs
	appURLFormat    string             // printf format taking a domain label
	appsDomain      string             // generated domains are <label>.<appsDomain>
	chURL           string             // ClickHouse HTTP endpoint, with credentials
	caFile          string             // the edge router's local CA certificate
	railpack        string             // path to the railpack binary
	deployLocks     sync.Map           // service ID → chan struct{}: one deploy per service at a time
	inFlight        sync.Map           // deployment ID → inFlightDeploy
	consoleOut      sync.Map           // token → consoleResult, shown once on the dashboard
	store           objectStore
	logins          *loginLimiter
	mail            mailer
	keys            *keyring      // encryption at rest (crypto.go)
	github          *githubApp    // nil unless the GitHub App is configured
	oauthStates     sync.Map      // nonce → oauthState, for GitHub sign-in and connection flows
	recoveries      sync.Map      // service ID → recovery: databases being restored to a point in time
	hub             *streamHub    // WebSocket subscribers (realtime.go)
	dashboardURL    string        // where invitation links point
	sourceRetention time.Duration // source archives older than this are deleted
	tunnelPID       atomic.Int64  // the SSH tunnel's process, stopped on exit (tunnel.go)
	wakes           sync.Map      // service ID → *wakeCall: wake-ups in progress (scaling.go)
	wokeAt          sync.Map      // service ID → time.Time it last woke
	apiPatterns     []string      // registered routes (openapi.go)
	branchErrors    sync.Map      // service ID → why its branch data wasn't copied (branch.go)
}

func main() {
	ctx := context.Background()

	db, err := pgxpool.New(ctx, env("DATABASE_URL", "postgres://tarmac:tarmac@localhost:5432/tarmac"))
	if err != nil {
		fatal("postgres config", err)
	}
	defer db.Close()
	// Before anything touches containers, the tunnel or in-flight work: a second API would
	// otherwise "recover" (remove) the deploys the first one is running.
	if err := holdInstanceLock(ctx, db); err != nil {
		fatal("single instance", err)
	}
	if err := migrate(ctx, db); err != nil {
		fatal("migrate", err)
	}

	nc, err := nats.Connect(env("NATS_URL", nats.DefaultURL), nats.MaxReconnects(-1))
	if err != nil {
		fatal("nats connect", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		fatal("jetstream", err)
	}
	routes, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "routes"})
	if err != nil {
		fatal("routes bucket", err)
	}

	s := &server{
		db:           db,
		nc:           nc,
		routes:       routes,
		dataDir:      env("DATA_DIR", "var"),
		appURLFormat: env("APP_URL_FORMAT", "http://%s.localhost"),
		appsDomain:   env("APPS_DOMAIN", "localhost"),
		chURL:        env("CLICKHOUSE_URL", "http://tarmac:tarmac@localhost:8123/?database=tarmac"),
		caFile:       filepath.Join(env("EDGE_CA_DIR", "var/edge-ca"), "ca.crt"),
		store:        objectStore{endpoint: env("S3_ENDPOINT", "http://localhost:8333"), creds: platformStorageCredentials()},
		railpack:     env("RAILPACK_BIN", ".tools/bin/railpack"),
		logins:       &loginLimiter{fails: map[string][]time.Time{}},
		mail:         newMailer(),
		hub:          &streamHub{topics: map[string]map[*streamClient]bool{}},
		dashboardURL: env("DASHBOARD_URL", "http://localhost:8080"),
	}
	if s.keys, err = loadKeyring(db, s.dataDir); err != nil {
		fatal("encryption keys", err)
	}
	if s.keys.kms, err = connectKMS(ctx, s.dataDir); err != nil {
		fatal("KMS", err)
	}
	if s.keys.kms != nil {
		s.keys.current = kmsMasterID
	}
	vault = s.keys
	if err := s.keys.rewrap(ctx); err != nil {
		fatal("rewrapping workspace keys", err)
	}
	if err := s.encryptLegacy(ctx); err != nil {
		fatal("encrypting existing secrets", err)
	}
	if s.github, err = loadGitHubApp(); err != nil {
		fatal("GitHub App", err)
	}
	if s.sourceRetention, err = time.ParseDuration(env("SOURCE_RETENTION", "720h")); err != nil {
		fatal("SOURCE_RETENTION", err)
	}
	dataDir = s.dataDir
	for _, dir := range []string{"builds", "logs"} {
		if err := os.MkdirAll(filepath.Join(s.dataDir, dir), 0o755); err != nil {
			fatal("data dir", err)
		}
	}
	if s.store.creds != nil {
		if err := ensurePlatformAccount(ctx, s.store.creds); err != nil {
			fatal("object storage account", err)
		}
	} else {
		slog.Warn("S3_ACCESS_KEY isn't set: object storage is anonymous, so workspaces' storage isn't isolated")
	}
	if err := s.store.ensureBuckets(ctx); err != nil {
		slog.Warn("object storage unavailable; source archives and backups are off", "err", err)
	} else {
		go s.encryptLegacyObjects()
	}
	// Stop the tunnel's ssh on the way out, or it outlives us holding its ports.
	beforeExit = s.stopTunnel
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		<-sig
		s.stopTunnel()
		os.Exit(0)
	}()
	if err := loadNodes(s.dataDir); err != nil {
		fatal("nodes", err)
	}
	fleet.onReturn = s.fenceReturning // before anything checks the nodes
	go s.runTunnel()
	waitForNodes(20 * time.Second)
	go s.runFleet()
	if err := s.recoverInterrupted(ctx); err != nil {
		fatal("recover interrupted work", err)
	}
	if err := s.reconcileRoutes(ctx); err != nil {
		fatal("reconcile routes", err)
	}
	go s.runScheduler()
	s.startTelemetry(ctx)
	go s.runAlerts()
	go s.runReaper()
	go s.runBuildCleanup()
	go s.runPITRBackups()
	go s.runFailover()
	go s.runAutoscaler()
	go s.runSleeper()
	go s.watchVolumes()
	if err := s.serveWakes(); err != nil {
		fatal("wake-ups", err)
	}
	go s.listenChanges()
	go s.rebindPorts()
	go s.recreateArgvPasswords()

	rt := &router{mux: http.NewServeMux(), s: s}
	s.registerRoutes(rt)

	// Loopback only, and guarded: there's no auth yet (roadmap phase 4).
	addr := env("API_ADDR", "127.0.0.1:8080")
	slog.Info("api listening", "addr", addr)
	go watchStalls()
	if err := http.ListenAndServe(addr, guard(watchRequests(rt.mux))); err != nil {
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

func (s *server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	checks, healthy := s.health(r.Context())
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
		go s.provisionEngine(id)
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

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// beforeExit runs before fatal exits (stopping the tunnel).
var beforeExit = func() {}

func fatal(msg string, err error) {
	slog.Error(msg, "err", err)
	beforeExit()
	os.Exit(1)
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// registerRoutes adds every API and dashboard route (openapi.go lists them).
func (s *server) registerRoutes(rt *router) {
	const (
		project = "/v1/projects/{project}"
		envPath = project + "/environments/{env}"
		svcPath = envPath + "/services/{service}"
	)
	rt.HandleFunc("GET /healthz", s.handleHealthz)
	rt.HandleFunc("GET /v1/engines", s.handleEngines)
	rt.HandleFunc("GET /v1/ca", s.handleCA)

	rt.HandleFunc("GET /v1/projects", s.handleListProjects)
	rt.HandleFunc("POST /v1/projects", s.handleCreateProject)
	rt.HandleFunc("PATCH /v1/projects/{project}", s.handleUpdateProject)
	rt.HandleFunc("GET "+project, s.handleGetProject)
	rt.HandleFunc("DELETE "+project, s.handleDeleteProject)
	rt.HandleFunc("GET "+project+"/variables", s.handleGetVariables(scopeProject))
	rt.HandleFunc("PATCH "+project+"/variables", s.handleUpdateVariables(scopeProject))

	rt.HandleFunc("POST "+project+"/environments", s.handleCreateEnvironment)
	rt.HandleFunc("GET "+envPath, s.handleGetEnvironment)
	rt.HandleFunc("PATCH "+envPath, s.handleUpdateEnvironment)
	rt.HandleFunc("DELETE "+envPath, s.handleDeleteEnvironment)
	rt.HandleFunc("GET "+envPath+"/variables", s.handleGetVariables(scopeEnvironment))
	rt.HandleFunc("PATCH "+envPath+"/variables", s.handleUpdateVariables(scopeEnvironment))

	rt.HandleFunc("POST "+envPath+"/services", s.handleCreateService)
	rt.HandleFunc("GET "+svcPath, s.handleGetService)
	rt.HandleFunc("PATCH "+svcPath, s.handleUpdateService)
	rt.HandleFunc("DELETE "+svcPath, s.handleDeleteService)
	rt.HandleFunc("GET "+svcPath+"/variables", s.handleGetVariables(scopeService))
	rt.HandleFunc("PATCH "+svcPath+"/variables", s.handleUpdateVariables(scopeService))
	rt.HandleFunc("POST "+svcPath+"/links", s.handleLink)
	rt.HandleFunc("DELETE "+svcPath+"/links/{target}", s.handleUnlink)
	rt.HandleFunc("POST "+svcPath+"/deployments", s.handleUpload)
	rt.HandleFunc("GET "+svcPath+"/deployments", s.handleListDeployments)
	rt.HandleFunc("POST "+svcPath+"/redeploy", s.handleRedeploy)
	rt.HandleFunc("POST "+svcPath+"/deploy-image", s.handleDeployImage)
	rt.HandleFunc("POST "+svcPath+"/scale", s.handleScale)
	rt.HandleFunc("POST "+svcPath+"/restart", s.handleRestart)
	rt.HandleFunc("POST "+svcPath+"/rebuild", s.handleRebuild)
	rt.HandleFunc("GET "+svcPath+"/backups", s.handleListBackups)
	rt.HandleFunc("POST "+svcPath+"/backups", s.handleStartBackup)
	rt.HandleFunc("GET /v1/backups/{id}", s.handleGetBackup)
	rt.HandleFunc("GET "+svcPath+"/pitr", s.handlePITR)
	rt.HandleFunc("PUT "+svcPath+"/pitr", s.handleSetPITR)
	rt.HandleFunc("POST "+svcPath+"/pitr/restore", s.handleRestorePITR)
	rt.HandleFunc("POST /v1/backups/{id}/restore", s.handleRestore)
	rt.HandleFunc("GET "+svcPath+"/logs", s.handleServiceLogs)
	rt.HandleFunc("GET "+svcPath+"/logs/search", s.handleSearchServiceLogs)
	rt.HandleFunc("GET "+envPath+"/logs/search", s.handleSearchEnvLogs)
	rt.HandleFunc("POST "+svcPath+"/runs", s.handleStartRun)
	rt.HandleFunc("GET "+svcPath+"/runs", s.handleListRuns)
	rt.HandleFunc("GET "+svcPath+"/volumes", s.handleListVolumes)
	rt.HandleFunc("POST "+svcPath+"/volumes", s.handleAddVolume)
	rt.HandleFunc("DELETE "+svcPath+"/volumes", s.handleRemoveVolume)
	rt.HandleFunc("PATCH "+svcPath+"/volumes", s.handleUpdateVolume)
	rt.HandleFunc("GET "+svcPath+"/requests", s.handleRequests)
	rt.HandleFunc("GET "+svcPath+"/metrics", s.handleMetrics)
	rt.HandleFunc("GET "+svcPath+"/alerts", s.handleListAlerts)
	rt.HandleFunc("POST "+svcPath+"/alerts", s.handleAddAlert)
	rt.HandleFunc("DELETE "+svcPath+"/alerts/{id}", s.handleRemoveAlert)
	rt.HandleFunc("POST "+svcPath+"/shell", s.handleShell)
	rt.HandleFunc("POST "+svcPath+"/tunnel", s.handleTunnel)
	rt.HandleFunc("GET "+svcPath+"/terminal", s.handleTerminal)
	rt.HandleFunc("POST "+svcPath+"/upgrade", s.handleUpgrade)
	rt.HandleFunc("DELETE "+svcPath+"/old-data", s.handleDeleteOldData)
	rt.HandleFunc("GET "+svcPath+"/connection", s.handleConnection)
	rt.HandleFunc("GET "+svcPath+"/stats", s.handleStats)
	rt.HandleFunc("POST "+svcPath+"/vacuum", s.handleVacuum)
	rt.HandleFunc("GET "+svcPath+"/extensions", s.handleListExtensions)
	rt.HandleFunc("PUT "+svcPath+"/extensions/{name}", s.handleSetExtension)
	rt.HandleFunc("DELETE "+svcPath+"/extensions/{name}", s.handleSetExtension)
	rt.HandleFunc("POST "+svcPath+"/password/rotate", s.handleRotatePassword)
	rt.HandleFunc("GET "+svcPath+"/keys", s.handleKeys)
	rt.HandleFunc("PUT "+svcPath+"/keys", s.handleKeys)
	rt.HandleFunc("DELETE "+svcPath+"/keys", s.handleKeys)
	rt.HandleFunc("POST "+svcPath+"/domains", s.handleAddDomain)
	rt.HandleFunc("DELETE "+svcPath+"/domains/{hostname}", s.handleRemoveDomain)

	rt.HandleFunc("GET /v1/deployments/{id}", s.handleGetDeployment)
	rt.HandleFunc("GET /v1/deployments/{id}/logs", s.handleDeploymentLogs)
	rt.HandleFunc("GET /v1/deployments/{id}/runtime-logs", s.handleRuntimeLogs)
	rt.HandleFunc("POST /v1/deployments/{id}/cancel", s.handleCancel)
	rt.HandleFunc("POST /v1/deployments/{id}/rollback", s.handleRollback)
	rt.HandleFunc("POST /v1/deployments/{id}/approve", s.handleApprove)
	rt.HandleFunc("POST /v1/deployments/{id}/reject", s.handleReject)
	rt.HandleFunc("POST /v1/deployments/{id}/promote", s.handlePromote)
	rt.HandleFunc("GET "+project+"/approvals", s.handleListApprovals)
	rt.HandleFunc("GET /v1/runs/{id}", s.handleGetRun)
	rt.HandleFunc("GET /v1/runs/{id}/logs", s.handleRunLogs)

	rt.HandleFunc("POST /v1/auth/signup", s.handleSignup)
	rt.HandleFunc("POST /v1/auth/login", s.handleLogin)
	rt.HandleFunc("POST /v1/auth/logout", s.handleLogout)
	rt.HandleFunc("POST /v1/auth/password/forgot", s.handleForgotPassword)
	rt.HandleFunc("POST /v1/auth/password/reset", s.handleResetPassword)
	rt.HandleFunc("GET /v1/me", s.handleMe)
	rt.HandleFunc("PATCH /v1/me", s.handleUpdateMe)
	rt.HandleFunc("POST /v1/me/password", s.handleChangePassword)
	rt.HandleFunc("GET /v1/tokens", s.handleListTokens)
	rt.HandleFunc("POST /v1/tokens", s.handleCreateToken)
	rt.HandleFunc("DELETE /v1/tokens/{id}", s.handleDeleteToken)
	rt.HandleFunc("GET /v1/workspaces", s.handleListWorkspaces)
	rt.HandleFunc("POST /v1/workspaces", s.handleCreateWorkspace)
	rt.HandleFunc("PATCH /v1/workspace", s.handleUpdateWorkspace)
	rt.HandleFunc("GET /v1/workspace/members", s.handleMembers)
	rt.HandleFunc("POST /v1/workspace/invitations", s.handleInvite)
	rt.HandleFunc("DELETE /v1/workspace/invitations/{id}", s.handleRevokeInvite)
	rt.HandleFunc("PATCH /v1/workspace/members/{member}", s.handleSetRole)
	rt.HandleFunc("DELETE /v1/workspace/members/{member}", s.handleSetRole)
	rt.HandleFunc("POST /v1/invitations/accept", s.handleAcceptInvite)
	rt.HandleFunc("GET /v1/workspace/notifications", s.handleListChannels)
	rt.HandleFunc("POST /v1/workspace/notifications", s.handleAddChannel)
	rt.HandleFunc("DELETE /v1/workspace/notifications/{id}", s.handleRemoveChannel)
	rt.HandleFunc("POST /v1/workspace/notifications/{id}/test", s.handleTestChannel)
	rt.HandleFunc("GET /v1/github", s.handleGitHub)
	rt.HandleFunc("GET /v1/github/repos", s.handleGitHubRepos)
	rt.HandleFunc("DELETE /v1/github/installations/{id}", s.handleDisconnectInstallation)
	rt.HandleFunc("PUT "+svcPath+"/github", s.handleLinkRepo)
	rt.HandleFunc("DELETE "+svcPath+"/github", s.handleUnlinkRepo)
	rt.HandleFunc("POST "+svcPath+"/github/deploy", s.handleDeployRef)
	rt.HandleFunc("POST /v1/auth/github/device", s.handleStartDevice)
	rt.HandleFunc("POST /v1/auth/github/device/poll", s.handlePollDevice)
	rt.HandleFunc("POST /webhooks/github", s.handleGitHubWebhook)
	rt.HandleFunc("GET /v1/nodes", s.handleNodes)
	rt.HandleFunc("GET /v1/stream", s.handleStream)
	rt.HandleFunc("GET /assets/live.js", handleLiveJS)
	rt.HandleFunc("GET /v1/audit", s.handleAudit)
	rt.HandleFunc("GET /v1/usage", s.handleUsage)

	s.dashboardRoutes(rt)
	rt.HandleFunc("GET /v1/openapi.json", s.handleOpenAPI)
}
