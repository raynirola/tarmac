// `tarmac-api seed` (just seed): fills a running local platform with demo data. The
// accounts are made straight in the database, with the API's own store functions and
// encryption keys (seed_accounts.go); everything else goes through the running API over
// HTTP as those accounts (seed_apply.go, seed_wait.go), following the plan in
// seed_plan.go. It's idempotent: what exists is looked up by name and kept. Credentials
// go to var/seed-accounts.env.

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// runSeedCommand runs the seed with the command line's flags (args after "seed").
func runSeedCommand(args []string) error {
	flags := flag.NewFlagSet("seed", flag.ContinueOnError)
	opts := seedOptions{}
	flags.IntVar(&opts.Builds, "builds", 2, "deploys to build at a time")
	flags.DurationVar(&opts.DeployWait, "deploy-wait", 8*time.Minute, "how long to follow each deploy before moving on")
	flags.DurationVar(&opts.EngineWait, "engine-wait", 4*time.Minute, "how long to wait for the databases, caches, queues and buckets")
	flags.BoolVar(&opts.Redeploy, "redeploy", false, "deploy every app, worker and job again from its example, live or not")
	examples := flags.String("examples", "examples", "the folder holding the example apps")
	if err := flags.Parse(args); err != nil {
		return err
	}
	ctx := context.Background()
	s, err := openSeedServer(ctx)
	if err != nil {
		return err
	}
	defer s.db.Close()
	return s.seed(ctx, opts, *examples)
}

// openSeedServer connects to the platform database (DATABASE_URL) and loads the
// encryption keys the running API uses. It neither takes the API's single-instance lock
// nor migrates: the API is running, and did that.
func openSeedServer(ctx context.Context) (*server, error) {
	db, err := pgxpool.New(ctx, env("DATABASE_URL", defaultDatabaseURL))
	if err != nil {
		return nil, err
	}
	if err := db.Ping(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("postgres: %w (is `just up` running?)", err)
	}
	s := newServer(db, nil, nil)
	if s.keys, err = openKeyring(ctx, db, s.dataDir); err != nil {
		db.Close()
		return nil, fmt.Errorf("encryption keys: %w", err)
	}
	vault = s.keys
	return s, nil
}

// seed makes the accounts and writes their credentials, then applies the plan over the
// API as them, waits briefly for engines and deploys, protects what the plan protects
// and prints a summary. The seed's tokens are deleted however it ends.
func (s *server) seed(ctx context.Context, opts seedOptions, examples string) error {
	if _, err := os.Stat(examples); err != nil {
		return fmt.Errorf("example apps: %w (run the seed from the repository's root, or pass -examples)", err)
	}
	known, err := loadSeedCreds(s.dataDir)
	if err != nil {
		return err
	}
	fmt.Println("Accounts")
	accounts, err := s.ensureSeedAccounts(ctx, known)
	defer s.deleteSeedTokens(context.WithoutCancel(ctx), accounts)
	if err != nil {
		return err
	}
	credsFile, err := writeSeedCreds(s.dataDir, accounts, s.dashboardURL)
	if err != nil {
		return err
	}
	for _, a := range accounts {
		role := ""
		if a.Operator {
			role = ", platform operator"
		}
		fmt.Printf("  %s (%s%s)\n", a.Email, a.Name, role)
	}
	sd, err := newSeeder(accounts, examples, opts)
	if err != nil {
		return err
	}
	fmt.Println()
	for _, wp := range seedPlan(newSeedSecret()) {
		sd.applyWorkspace(wp)
	}
	sd.waitEngines()
	sd.runDeploys()
	sd.protectEnvs()
	sd.printSummary()
	sd.printOutcome(credsFile, s.dashboardURL)
	return nil
}

// newSeeder builds the seeder: a client per account, checked against the API, which
// must be up.
func newSeeder(accounts []seededAccount, examples string, opts seedOptions) (*seeder, error) {
	sd := &seeder{clients: map[string]seedClient{}, emails: map[string]string{}, examples: examples, opts: opts}
	base, hc := seedAPIURL(), newSeedHTTP()
	for _, a := range accounts {
		sd.clients[a.Key] = seedClient{base: base, token: a.Token, http: hc}
		sd.emails[a.Key] = a.Email
	}
	var me User
	if err := sd.clients[accounts[0].Key].call(http.MethodGet, "/v1/me", nil, &me); err != nil {
		return nil, fmt.Errorf("the API at %s (TARMAC_API_URL) isn't answering; start it with `just dev`: %w", base, err)
	}
	return sd, nil
}

// printOutcome says where to sign in, where the credentials are, and what went wrong,
// if anything.
func (sd *seeder) printOutcome(credsFile, dashboard string) {
	fmt.Printf("\nSign in at %s with the accounts in %s (email, password, TOTP secret, recovery codes).\n", dashboard, credsFile)
	if len(sd.problems) == 0 {
		fmt.Println("Everything seeded.")
		return
	}
	fmt.Printf("\n%d problem(s); run `just seed` again to retry what can be:\n", len(sd.problems))
	for _, p := range sd.problems {
		fmt.Println("  - " + p)
	}
}

// newSeedSecret is a made-up value for the plan's secret variable (only stored when it
// isn't set yet); it looks like a Stripe test key and works nowhere.
func newSeedSecret() string {
	b := make([]byte, 12)
	rand.Read(b)
	return "sk_test_seed_" + hex.EncodeToString(b)
}
