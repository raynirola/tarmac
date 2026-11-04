// Command api is the neocloud control-plane API and dashboard.
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

type server struct {
	db           *pgxpool.Pool
	nc           *nats.Conn
	routes       jetstream.KeyValue // app name → "host:port", watched by the edge router
	dataDir      string             // build workspaces and deploy logs
	appURLFormat string             // printf format taking the app name
	temporalAddr string
	railpack     string   // path to the railpack binary
	deployLocks  sync.Map // app name → *sync.Mutex, so each app runs one deploy at a time
}

func main() {
	ctx := context.Background()

	db, err := pgxpool.New(ctx, env("DATABASE_URL", "postgres://neo:neo@localhost:5432/neo"))
	if err != nil {
		fatal("postgres config", err)
	}
	defer db.Close()
	if _, err := db.Exec(ctx, schema); err != nil {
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
		temporalAddr: env("TEMPORAL_ADDRESS", "localhost:7233"),
		railpack:     env("RAILPACK_BIN", ".tools/bin/railpack"),
	}
	for _, dir := range []string{"builds", "logs"} {
		if err := os.MkdirAll(filepath.Join(s.dataDir, dir), 0o755); err != nil {
			fatal("data dir", err)
		}
	}
	if err := s.recoverInterrupted(ctx); err != nil {
		fatal("recover interrupted deployments", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /v1/projects", s.handleListProjects)
	mux.HandleFunc("GET /v1/projects/{name}", s.handleGetProject)
	mux.HandleFunc("PATCH /v1/projects/{name}", s.handleUpdateProject)
	mux.HandleFunc("DELETE /v1/projects/{name}", s.handleDeleteProject)
	mux.HandleFunc("POST /v1/projects/{name}/deployments", s.handleCreateDeployment)
	mux.HandleFunc("GET /v1/projects/{name}/logs", s.handleAppLogs)
	mux.HandleFunc("GET /v1/projects/{name}/env", s.handleGetEnv)
	mux.HandleFunc("PATCH /v1/projects/{name}/env", s.handleUpdateEnv)
	mux.HandleFunc("POST /v1/projects/{name}/attachments", s.handleAttach)
	mux.HandleFunc("DELETE /v1/projects/{name}/attachments/{database}", s.handleDetach)
	mux.HandleFunc("GET /v1/database-types", s.handleDatabaseTypes)
	mux.HandleFunc("GET /v1/databases", s.handleListDatabases)
	mux.HandleFunc("POST /v1/databases", s.handleCreateDatabase)
	mux.HandleFunc("GET /v1/databases/{name}", s.handleGetDatabase)
	mux.HandleFunc("DELETE /v1/databases/{name}", s.handleDeleteDatabase)
	mux.HandleFunc("GET /v1/deployments/{id}", s.handleGetDeployment)
	mux.HandleFunc("GET /v1/deployments/{id}/logs", s.handleDeploymentLogs)
	mux.HandleFunc("GET /{$}", s.handleDashboard)
	mux.HandleFunc("GET /apps/{name}", s.handleAppPage)
	mux.HandleFunc("GET /deployments/{id}", s.handleDeploymentPage)
	mux.HandleFunc("GET /databases/{name}", s.handleDatabasePage)

	addr := env("API_ADDR", ":8080")
	slog.Info("api listening", "addr", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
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

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func httpError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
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
