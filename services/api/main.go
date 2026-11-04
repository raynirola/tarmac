// Command api is the neocloud control-plane API and dashboard.
//
// Resources nest as workspace → project → environment → service → deployment
// (see docs/roadmap.md). Until auth lands there is one built-in workspace.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	temporalAddr    string
	railpack        string   // path to the railpack binary
	deployLocks     sync.Map // service ID → chan struct{}: one deploy per service at a time
	inFlight        sync.Map // deployment ID → inFlightDeploy
	consoleOut      sync.Map // token → consoleResult, shown once on the dashboard
	store           objectStore
	sourceRetention time.Duration // source archives older than this are deleted
}

func main() {
	ctx := context.Background()

	db, err := pgxpool.New(ctx, env("DATABASE_URL", "postgres://neo:neo@localhost:5432/neo"))
	if err != nil {
		fatal("postgres config", err)
	}
	defer db.Close()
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
		chURL:        env("CLICKHOUSE_URL", "http://neo:neo@localhost:8123/?database=neo"),
		caFile:       filepath.Join(env("EDGE_CA_DIR", "var/edge-ca"), "ca.crt"),
		store:        objectStore{endpoint: env("S3_ENDPOINT", "http://localhost:8333")},
		temporalAddr: env("TEMPORAL_ADDRESS", "localhost:7233"),
		railpack:     env("RAILPACK_BIN", ".tools/bin/railpack"),
	}
	if s.sourceRetention, err = time.ParseDuration(env("SOURCE_RETENTION", "720h")); err != nil {
		fatal("SOURCE_RETENTION", err)
	}
	for _, dir := range []string{"builds", "logs"} {
		if err := os.MkdirAll(filepath.Join(s.dataDir, dir), 0o755); err != nil {
			fatal("data dir", err)
		}
	}
	if err := s.store.ensureBuckets(ctx); err != nil {
		slog.Warn("object storage unavailable; source archives and backups are off", "err", err)
	}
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

	mux := http.NewServeMux()
	const (
		project = "/v1/projects/{project}"
		envPath = project + "/environments/{env}"
		svcPath = envPath + "/services/{service}"
	)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /v1/engines", s.handleEngines)
	mux.HandleFunc("GET /v1/ca", s.handleCA)

	mux.HandleFunc("GET /v1/projects", s.handleListProjects)
	mux.HandleFunc("POST /v1/projects", s.handleCreateProject)
	mux.HandleFunc("GET "+project, s.handleGetProject)
	mux.HandleFunc("DELETE "+project, s.handleDeleteProject)
	mux.HandleFunc("GET "+project+"/variables", s.handleGetVariables(scopeProject))
	mux.HandleFunc("PATCH "+project+"/variables", s.handleUpdateVariables(scopeProject))

	mux.HandleFunc("POST "+project+"/environments", s.handleCreateEnvironment)
	mux.HandleFunc("GET "+envPath, s.handleGetEnvironment)
	mux.HandleFunc("PATCH "+envPath, s.handleUpdateEnvironment)
	mux.HandleFunc("DELETE "+envPath, s.handleDeleteEnvironment)
	mux.HandleFunc("GET "+envPath+"/variables", s.handleGetVariables(scopeEnvironment))
	mux.HandleFunc("PATCH "+envPath+"/variables", s.handleUpdateVariables(scopeEnvironment))

	mux.HandleFunc("POST "+envPath+"/services", s.handleCreateService)
	mux.HandleFunc("GET "+svcPath, s.handleGetService)
	mux.HandleFunc("PATCH "+svcPath, s.handleUpdateService)
	mux.HandleFunc("DELETE "+svcPath, s.handleDeleteService)
	mux.HandleFunc("GET "+svcPath+"/variables", s.handleGetVariables(scopeService))
	mux.HandleFunc("PATCH "+svcPath+"/variables", s.handleUpdateVariables(scopeService))
	mux.HandleFunc("POST "+svcPath+"/links", s.handleLink)
	mux.HandleFunc("DELETE "+svcPath+"/links/{target}", s.handleUnlink)
	mux.HandleFunc("POST "+svcPath+"/deployments", s.handleUpload)
	mux.HandleFunc("GET "+svcPath+"/deployments", s.handleListDeployments)
	mux.HandleFunc("POST "+svcPath+"/redeploy", s.handleRedeploy)
	mux.HandleFunc("POST "+svcPath+"/rebuild", s.handleRebuild)
	mux.HandleFunc("GET "+svcPath+"/backups", s.handleListBackups)
	mux.HandleFunc("POST "+svcPath+"/backups", s.handleStartBackup)
	mux.HandleFunc("GET /v1/backups/{id}", s.handleGetBackup)
	mux.HandleFunc("POST /v1/backups/{id}/restore", s.handleRestore)
	mux.HandleFunc("GET "+svcPath+"/logs", s.handleServiceLogs)
	mux.HandleFunc("POST "+svcPath+"/runs", s.handleStartRun)
	mux.HandleFunc("GET "+svcPath+"/runs", s.handleListRuns)
	mux.HandleFunc("GET "+svcPath+"/volumes", s.handleListVolumes)
	mux.HandleFunc("POST "+svcPath+"/volumes", s.handleAddVolume)
	mux.HandleFunc("DELETE "+svcPath+"/volumes", s.handleRemoveVolume)
	mux.HandleFunc("GET "+svcPath+"/requests", s.handleRequests)
	mux.HandleFunc("GET "+svcPath+"/metrics", s.handleMetrics)
	mux.HandleFunc("GET "+svcPath+"/alerts", s.handleListAlerts)
	mux.HandleFunc("POST "+svcPath+"/alerts", s.handleAddAlert)
	mux.HandleFunc("DELETE "+svcPath+"/alerts/{id}", s.handleRemoveAlert)
	mux.HandleFunc("POST "+svcPath+"/shell", s.handleShell)
	mux.HandleFunc("POST "+svcPath+"/domains", s.handleAddDomain)
	mux.HandleFunc("DELETE "+svcPath+"/domains/{hostname}", s.handleRemoveDomain)

	mux.HandleFunc("GET /v1/deployments/{id}", s.handleGetDeployment)
	mux.HandleFunc("GET /v1/deployments/{id}/logs", s.handleDeploymentLogs)
	mux.HandleFunc("GET /v1/deployments/{id}/runtime-logs", s.handleRuntimeLogs)
	mux.HandleFunc("POST /v1/deployments/{id}/cancel", s.handleCancel)
	mux.HandleFunc("POST /v1/deployments/{id}/rollback", s.handleRollback)
	mux.HandleFunc("POST /v1/deployments/{id}/approve", s.handleApprove)
	mux.HandleFunc("POST /v1/deployments/{id}/reject", s.handleReject)
	mux.HandleFunc("POST /v1/deployments/{id}/promote", s.handlePromote)
	mux.HandleFunc("GET "+project+"/approvals", s.handleListApprovals)
	mux.HandleFunc("GET /v1/runs/{id}", s.handleGetRun)
	mux.HandleFunc("GET /v1/runs/{id}/logs", s.handleRunLogs)

	s.dashboardRoutes(mux)

	// Loopback only, and guarded: there's no auth yet (roadmap phase 4).
	addr := env("API_ADDR", "127.0.0.1:8080")
	slog.Info("api listening", "addr", addr)
	if err := http.ListenAndServe(addr, guard(mux)); err != nil {
		fatal("serve", err)
	}
}

// health checks each dependency; healthy is false if any check isn't "ok".
func (s *server) health(ctx context.Context) (checks map[string]string, healthy bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	checks = map[string]string{"postgres": "ok", "nats": "ok", "temporal": "ok"}
	if err := s.db.Ping(ctx); err != nil {
		checks["postgres"] = err.Error()
	}
	if !s.nc.IsConnected() {
		checks["nats"] = s.nc.Status().String()
	}
	if conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", s.temporalAddr); err != nil {
		checks["temporal"] = err.Error()
	} else {
		conn.Close()
	}

	healthy = true
	for _, v := range checks {
		if v != "ok" {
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

// recoverInterrupted fails deploys, provisioning and job runs that were mid-flight when
// the API last stopped, and removes the containers they had started.
func (s *server) recoverInterrupted(ctx context.Context) error {
	deployments, err := s.failInterrupted(ctx)
	if err != nil {
		return err
	}
	for _, id := range deployments {
		removeDeploymentContainers(ctx, id)
	}
	var containers []string
	if err := s.failInterruptedRuns(ctx); err != nil {
		return err
	}
	if err := s.failInterruptedBackups(ctx); err != nil {
		return err
	}
	if out, err := dockerOutput(ctx, "ps", "-aq", "--filter", "label=neo.run"); err == nil && out != "" {
		containers = append(containers, strings.Fields(out)...)
	}
	engineContainers, err := s.failInterruptedServices(ctx)
	for _, c := range append(containers, engineContainers...) {
		if c != "" {
			docker(ctx, io.Discard, "rm", "-f", c)
		}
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

func fatal(msg string, err error) {
	slog.Error(msg, "err", err)
	os.Exit(1)
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
