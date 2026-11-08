// The entry point: start-up, in the order it must happen, and the process-level
// helpers for configuration and fatal errors. Building the server is in
// server_setup.go, what runs once it's built in server_run.go, and its routes in
// server_routes.go.

package main

import (
	"context"
	"log/slog"
	"os"
)

// main starts the API: it connects to its stores, builds the server, recovers work a
// previous run left unfinished, starts the background loops and serves HTTP until it
// fails. Any start-up failure is fatal. `tarmac-api registry-key` only makes the
// registry's token signing key and certificate, if they're missing, and exits;
// `tarmac-api seed` fills the running platform with demo data (seed.go) and exits.
func main() {
	if len(os.Args) == 2 && os.Args[1] == "registry-key" {
		if err := runRegistryKeyCommand(); err != nil {
			fatal("registry token key", err)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "seed" {
		if err := runSeedCommand(os.Args[2:]); err != nil {
			fatal("seed", err)
		}
		return
	}
	ctx := context.Background()

	if err := checkServiceCredentials(); err != nil { // before connecting to any of them
		fatal("backing service credentials", err)
	}
	db := openPlatformDB(ctx)
	defer db.Close()
	nc, routes := connectPlatformNATS(ctx)
	defer nc.Close()

	s := newServer(db, nc, routes)
	s.setupEncryption(ctx)
	s.loadSettings()
	s.setupStorage(ctx)
	s.stopOnSignal()
	s.startFleet(ctx)
	if err := s.recoverInterrupted(ctx); err != nil {
		fatal("recover interrupted work", err)
	}
	s.setupDomains(ctx) // before routes: it removes squatted custom domains
	if err := s.reconcileRoutes(ctx); err != nil {
		fatal("reconcile routes", err)
	}
	s.startBackgroundWork(ctx)
	s.listenAndServe()
}

// beforeExit runs before fatal exits (stopping the tunnel).
var beforeExit = func() {}

// fatal logs msg and err, runs beforeExit and exits the process with status 1.
func fatal(msg string, err error) {
	slog.Error(msg, "err", err)
	beforeExit()
	os.Exit(1)
}

// env is the environment variable key, or fallback when it's unset or empty.
func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
