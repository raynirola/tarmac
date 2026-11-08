// Tests of the limits on email against Postgres: the counts and inserts made under
// advisory locks hold when many requests arrive at once, every variant of a mailbox
// counts together, and the SQL that filled in existing mailboxes agrees with mailboxKey. They run when TARMAC_TEST_DATABASE_URL names a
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
	if _, err := db.Exec(ctx, `INSERT INTO users (id, email, password_hash, mailbox) VALUES ($1, $2, '', $3)`, userID, email, mailboxKey(email)); err != nil {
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

	parallel(20, func(i int) { s.recordReset(ctx, userID, "owner@example.com", fmt.Sprintf("r%d-%s", i, newID())) })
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

// TestMailboxVariantsUnderLoad sends confirmation and reset emails, and signs up, with
// many variants of one Gmail address at once: they count as one mailbox.
func TestMailboxVariantsUnderLoad(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	s := &server{db: db, invites: inviteLimits{PerHour: 20, PerDay: 100}, mail: mailer{addr: "off"}}
	variant := func(i int) string {
		if i%2 == 1 {
			return fmt.Sprintf("V.ictim+%d@googlemail.com", i)
		}
		return fmt.Sprintf("victim+%d@GMAIL.com", i)
	}
	var mu sync.Mutex
	var users []string
	parallel(10, func(i int) {
		u, err := s.createUser(ctx, newAccount{Email: variant(i), Name: "v", Password: "a long enough password"})
		if err == nil {
			mu.Lock()
			users = append(users, u.ID)
			mu.Unlock()
		}
	})
	if len(users) != signupsPerMailbox {
		t.Fatalf("%d unconfirmed accounts for one mailbox, want %d", len(users), signupsPerMailbox)
	}
	parallel(20, func(i int) {
		s.recordVerification(ctx, User{ID: users[i%len(users)], Email: variant(i)}, fmt.Sprintf("v%d-%s", i, newID()))
	})
	// The mailbox's share, and its oldest unconfirmed account's own (verifyCounts.allow).
	if n := count(t, db, `SELECT count(*) FROM email_verifications WHERE mailbox = 'victim@gmail.com'`); n < verifiesPerHour || n > 2*verifiesPerHour {
		t.Errorf("%d confirmation links to one mailbox, want %d to %d", n, verifiesPerHour, 2*verifiesPerHour)
	}
	if n := count(t, db, `SELECT count(*) FROM email_verifications WHERE mailbox = 'victim@gmail.com'
		AND user_id <> (SELECT id FROM users WHERE mailbox = 'victim@gmail.com' ORDER BY created_at, id LIMIT 1)`); n > verifiesPerHour {
		t.Errorf("%d confirmation links to the mailbox's newer accounts, want at most %d", n, verifiesPerHour)
	}
	parallel(20, func(i int) {
		s.recordReset(ctx, users[i%len(users)], "victim@gmail.com", fmt.Sprintf("r%d-%s", i, newID()))
	})
	if n := count(t, db, `SELECT count(*) FROM password_resets`); n != resetsPerHour {
		t.Errorf("%d reset links to one mailbox, want %d", n, resetsPerHour)
	}
}

// TestMailboxSignupsWindow checks that unconfirmed variants of an address block more
// sign-ups for its mailbox only for signupWindow, so its owner can sign up after.
func TestMailboxSignupsWindow(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	s := &server{db: db}
	for i := range signupsPerMailbox {
		if _, err := s.createUser(ctx, newAccount{Email: fmt.Sprintf("owner+%d@example.org", i), Name: "x", Password: "a long enough password"}); err != nil {
			t.Fatal(err)
		}
	}
	owner := newAccount{Email: "owner@example.org", Name: "owner", Password: "a long enough password"}
	if _, err := s.createUser(ctx, owner); err != errMailboxSignups {
		t.Fatalf("within the window: %v, want errMailboxSignups", err)
	}
	if _, err := db.Exec(ctx, `UPDATE users SET created_at = created_at - $1::interval WHERE mailbox = $2`, signupWindow, mailboxKey(owner.Email)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.createUser(ctx, owner); err != nil {
		t.Errorf("after the window: %v", err)
	}
}
