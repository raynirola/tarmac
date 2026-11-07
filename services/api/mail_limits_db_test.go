// Tests of the limits on email against Postgres: the counts and inserts made under
// advisory locks hold when many requests arrive at once, and the SQL that finds a
// mailbox agrees with mailboxKey. They run when TARMAC_TEST_DATABASE_URL names a
// database to use (each run migrates a schema of its own and drops it afterwards).

package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// testDB is a pool on a new, migrated schema of TARMAC_TEST_DATABASE_URL's database,
// dropped when the test ends. It skips the test without that variable.
func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TARMAC_TEST_DATABASE_URL")
	if url == "" {
		url = os.Getenv("TEST_DATABASE_URL")
	}
	if url == "" {
		t.Skip("TARMAC_TEST_DATABASE_URL isn't set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := "test_" + newID()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE") })
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	cfg.MaxConns = 32
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	return db
}

// testAccount adds a user with email and a workspace, and returns their IDs.
func testAccount(t *testing.T, db *pgxpool.Pool, email string) (userID, wsID string) {
	t.Helper()
	userID, wsID = "usr_"+newID(), "ws_"+newID()
	ctx := context.Background()
	if _, err := db.Exec(ctx, `INSERT INTO users (id, email, password_hash) VALUES ($1, $2, '')`, userID, email); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO workspaces (id, slug) VALUES ($1, $1)`, wsID); err != nil {
		t.Fatal(err)
	}
	return userID, wsID
}

// parallel runs f(i) for i in [0, n) at once and waits for them all.
func parallel(n int, f func(i int)) {
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f(i)
		}()
	}
	wg.Wait()
}

// count is the number of rows query (one count) finds.
func count(t *testing.T, db *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestMailboxSQL checks that mailboxSQL finds the same mailbox as mailboxKey.
func TestMailboxSQL(t *testing.T) {
	db := testDB(t)
	for _, email := range []string{"Victim+1@Gmail.com", "v.i.c.t.i.m@googlemail.com", "a+b+c@example.com",
		"a.b@example.com", "\"x@y\"@example.com", "plain", "+tag@example.com"} {
		var got string
		if err := db.QueryRow(context.Background(), `SELECT `+mailboxSQL+` FROM (VALUES ($1::text)) v(email)`, email).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want := mailboxKey(email); got != want {
			t.Errorf("%q: SQL %q, Go %q", email, got, want)
		}
	}
}

// TestMailLimitsUnderLoad sends many requests for one account's confirmation and reset
// emails, and invitations to one mailbox, at once: no more than the limits get through.
func TestMailLimitsUnderLoad(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	s := &server{db: db, invites: inviteLimits{PerHour: 20, PerDay: 100}, mail: mailer{addr: "off"}}
	userID, wsID := testAccount(t, db, "owner@example.com")

	parallel(20, func(i int) {
		s.recordVerification(ctx, User{ID: userID, Email: "owner@example.com"}, fmt.Sprintf("v%d-%s", i, newID()))
	})
	if n := count(t, db, `SELECT count(*) FROM email_verifications WHERE user_id = $1`, userID); n != verifiesPerHour {
		t.Errorf("%d confirmation links, want %d", n, verifiesPerHour)
	}

	parallel(20, func(i int) { s.recordReset(ctx, userID, fmt.Sprintf("r%d-%s", i, newID())) })
	if n := count(t, db, `SELECT count(*) FROM password_resets WHERE user_id = $1`, userID); n != resetsPerHour {
		t.Errorf("%d reset links, want %d", n, resetsPerHour)
	}

	var mu sync.Mutex
	emailed := 0
	parallel(30, func(i int) {
		address := fmt.Sprintf("victim+%d@gmail.com", i)
		if i%2 == 1 {
			address = fmt.Sprintf("v.ictim+%d@googlemail.com", i)
		}
		inv := Invitation{ID: "inv_" + newID(), Email: address, Role: "viewer", ExpiresAt: time.Now().Add(time.Hour)}
		if ok, err := s.recordInvite(ctx, "203.0.113.7", userID, wsID, "i"+newID(), inv); err == nil && ok {
			mu.Lock()
			emailed++
			mu.Unlock()
		}
	})
	if n := count(t, db, `SELECT count(*) FROM invitations WHERE invited_by = $1`, userID); n != s.invites.PerHour {
		t.Errorf("%d invitations made, want the inviter's limit of %d", n, s.invites.PerHour)
	}
	if emailed != invitesToPerHour {
		t.Errorf("%d invitations to one mailbox were emailed, want %d", emailed, invitesToPerHour)
	}
}
