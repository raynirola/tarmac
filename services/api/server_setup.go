// Building the server: its state, its connections to Postgres and NATS, and the
// start-up steps that must finish before anything runs (encryption keys, settings,
// data directories and object storage). main.go calls them in order; what runs once
// they're done is in server_run.go.

package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// server is the API's state, shared by its handlers and background loops.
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
	authLimits      *authLimits    // attempts per client address and per account (auth_limits.go)
	verifyMails     *windowLimiter // confirmation emails asked for, per client network
	otherMails      *windowLimiter // invitation and reset emails asked for, per client network
	invites         inviteLimits   // invitation emails per inviter and per workspace
	gitClone        gitCloneLimits // dashboard Git deploys (git_clone.go)
	mail            mailer
	keys            *keyring      // encryption at rest (crypto.go)
	github          *githubApp    // nil unless the GitHub App is configured
	oauthStates     sync.Map      // nonce → oauthState, deviceSession or identityConfirmation, for GitHub flows
	relyingParties  sync.Map      // "rpID origin" → *webauthn.WebAuthn (passkeys.go)
	ceremonies      ceremonyStore // passkey ceremonies between their two requests
	cliApprovals    cliApprovals  // CLI sign-ins approved in the browser (cli_approval.go)
	recoveries      sync.Map      // service ID → recovery: databases being restored to a point in time
	hub             *streamHub    // WebSocket subscribers (realtime.go)
	live            *liveRegistry // open streams, terminals, shells and tunnels (live.go)
	dashboardURL    string        // where invitation links point
	sourceRetention time.Duration // source archives older than this are deleted
	logRetention    time.Duration // deployment, operation and run logs older than this are deleted (logfiles.go)
	tunnelPID       atomic.Int64  // the SSH tunnel's process, stopped on exit (tunnel.go)
	wakes           sync.Map      // service ID → *wakeCall: wake-ups in progress (scaling.go)
	wokeAt          sync.Map      // service ID → time.Time it last woke
	apiPatterns     []string      // registered routes (openapi.go)
	branchErrors    sync.Map      // service ID → why its branch data wasn't copied (branch.go)
	suspensionSweep sync.Mutex    // one stop of suspended workspaces at a time (suspend.go)
	previewSweep    sync.Mutex    // one removal of previews' copied secrets at a time
}

// openPlatformDB connects to Postgres (DATABASE_URL), takes the single-instance lock
// and applies pending migrations. Any failure is fatal.
func openPlatformDB(ctx context.Context) *pgxpool.Pool {
	db, err := pgxpool.New(ctx, env("DATABASE_URL", defaultDatabaseURL))
	if err != nil {
		fatal("postgres config", err)
	}
	// Before anything touches containers, the tunnel or in-flight work: a second API would
	// otherwise "recover" (remove) the deploys the first one is running.
	if err := holdInstanceLock(ctx, db); err != nil {
		fatal("single instance", err)
	}
	if err := migrate(ctx, db); err != nil {
		fatal("migrate", err)
	}
	if err := backfillMailboxes(ctx, db); err != nil {
		fatal("mailboxes", err)
	}
	return db
}

// connectPlatformNATS connects to NATS (NATS_URL), reconnecting for ever, and opens the
// routes bucket the edge router watches. Any failure is fatal.
func connectPlatformNATS(ctx context.Context) (*nats.Conn, jetstream.KeyValue) {
	nc, err := nats.Connect(env("NATS_URL", nats.DefaultURL), nats.MaxReconnects(-1))
	if err != nil {
		fatal("nats connect", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		fatal("jetstream", err)
	}
	routes, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "routes"})
	if err != nil {
		fatal("routes bucket", err)
	}
	return nc, routes
}

// newServer builds the server from its connections and the environment's settings.
// It exits if MAIL_FROM isn't an address.
func newServer(db *pgxpool.Pool, nc *nats.Conn, routes jetstream.KeyValue) *server {
	return &server{
		db:           db,
		nc:           nc,
		routes:       routes,
		dataDir:      env("DATA_DIR", "var"),
		appURLFormat: env("APP_URL_FORMAT", "http://%s.localhost"),
		appsDomain:   env("APPS_DOMAIN", "localhost"),
		chURL:        env("CLICKHOUSE_URL", defaultClickHouseURL),
		caFile:       filepath.Join(env("EDGE_CA_DIR", "var/edge-ca"), "ca.crt"),
		store:        objectStore{endpoint: env("S3_ENDPOINT", "http://localhost:8333"), creds: platformStorageCredentials()},
		railpack:     env("RAILPACK_BIN", ".tools/bin/railpack"),
		logins:       &loginLimiter{fails: map[string][]time.Time{}},
		verifyMails:  newWindowLimiter(verifyMailsPerIP, time.Hour),
		authLimits:   newAuthLimits(),
		otherMails:   newWindowLimiter(otherMailsPerIP, time.Hour),
		mail:         newMailer(),
		hub:          &streamHub{topics: map[string]map[*streamClient]bool{}},
		live:         newLiveRegistry(),
		dashboardURL: env("DASHBOARD_URL", defaultDashboardURL),
	}
}

// setupEncryption loads the master keys (and the KMS, if TARMAC_KMS_ADDR is set),
// rewraps workspace keys under the current master key and encrypts any secrets still
// stored in plaintext. Any failure is fatal.
func (s *server) setupEncryption(ctx context.Context) {
	var err error
	if s.keys, err = loadKeyring(s.db, s.dataDir); err != nil {
		fatal("encryption keys", err)
	}
	kms, err := connectKMS(ctx, s.dataDir)
	if err != nil {
		fatal("KMS", err)
	}
	if kms != nil {
		s.keys.kms = kms
		s.keys.current = kmsMasterID
	}
	vault = s.keys
	if err := s.keys.rewrap(ctx); err != nil {
		fatal("rewrapping workspace keys", err)
	}
	if err := s.encryptLegacy(ctx); err != nil {
		fatal("encrypting existing secrets", err)
	}
}

// loadSettings checks APPS_DOMAIN against the dashboard's hosts (checkCookieIsolation)
// and reads the GitHub App's configuration, SOURCE_RETENTION and LOG_RETENTION. Any
// being invalid is fatal.
func (s *server) loadSettings() {
	var err error
	if err = checkCookieIsolation(s.appsDomain, dashboardHostList()); err != nil {
		fatal("APPS_DOMAIN", err)
	}
	if s.github, err = loadGitHubApp(); err != nil {
		fatal("GitHub App", err)
	}
	if s.sourceRetention, err = time.ParseDuration(env("SOURCE_RETENTION", "720h")); err != nil {
		fatal("SOURCE_RETENTION", err)
	}
	if s.logRetention, err = parseLogRetention(env("LOG_RETENTION", "2160h")); err != nil {
		fatal("LOG_RETENTION", err)
	}
	if s.gitClone, err = loadGitCloneLimits(os.Getenv); err != nil {
		fatal("Git clones", err)
	}
	if s.invites, err = loadInviteLimits(os.Getenv); err != nil {
		fatal("invitations", err)
	}
	if env("WEBHOOK_ALLOW_PRIVATE", "") == "true" {
		slog.Warn("WEBHOOK_ALLOW_PRIVATE is set: webhooks can reach this machine and private networks, for development only")
	}
}

// setupStorage creates the data directories and readies object storage: the
// platform's account and the buckets. Without object storage, source archives and
// backups are off; with it, objects stored before encryption are encrypted in the
// background.
func (s *server) setupStorage(ctx context.Context) {
	dataDir = s.dataDir
	for _, dir := range []string{"builds", "logs"} {
		if err := os.MkdirAll(filepath.Join(s.dataDir, dir), 0o755); err != nil {
			fatal("data dir", err)
		}
	}
	if err := clearBuildSecrets(); err != nil { // left by a build the API stopped in
		fatal("build secrets", err)
	}
	if s.store.creds != nil {
		if err := ensurePlatformAccount(ctx, s.store.creds); err != nil {
			fatal("object storage account", err)
		}
	} else if err := anonymousStorageAllowed(); err != nil {
		fatal("object storage", err)
	} else {
		slog.Warn("S3_ALLOW_ANONYMOUS is set: object storage accepts anonymous requests, so anyone who reaches it can change or delete every workspace's backups")
	}
	if err := s.store.ensureBuckets(ctx); err != nil {
		slog.Warn("object storage unavailable; source archives and backups are off", "err", err)
	} else {
		go s.encryptLegacyObjects()
	}
}
