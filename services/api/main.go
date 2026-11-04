// Command api is the neocloud control-plane API.
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
)

func main() {
	ctx := context.Background()

	db, err := pgxpool.New(ctx, env("DATABASE_URL", "postgres://neo:neo@localhost:5432/neo"))
	if err != nil {
		slog.Error("postgres config", "err", err)
		os.Exit(1)
	}
	defer db.Close()

	nc, err := nats.Connect(env("NATS_URL", nats.DefaultURL), nats.RetryOnFailedConnect(true), nats.MaxReconnects(-1))
	if err != nil {
		slog.Error("nats connect", "err", err)
		os.Exit(1)
	}
	defer nc.Close()

	temporalAddr := env("TEMPORAL_ADDRESS", "localhost:7233")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		checks := map[string]string{"postgres": "ok", "nats": "ok", "temporal": "ok"}
		if err := db.Ping(ctx); err != nil {
			checks["postgres"] = err.Error()
		}
		if !nc.IsConnected() {
			checks["nats"] = nc.Status().String()
		}
		if conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", temporalAddr); err != nil {
			checks["temporal"] = err.Error()
		} else {
			conn.Close()
		}

		status := http.StatusOK
		for _, v := range checks {
			if v != "ok" {
				status = http.StatusServiceUnavailable
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(checks)
	})

	addr := env("API_ADDR", ":8080")
	slog.Info("api listening", "addr", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		slog.Error("serve", "err", err)
		os.Exit(1)
	}
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
