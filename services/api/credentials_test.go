// Tests for credential writes and the credentials epoch: a sign-in or request that was
// authenticated before an account was signed out everywhere can't add a session or token,
// or change the password, after; and recovering an account leaves its workspaces.

package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// fakeAccountDB is a querier for one account, standing in for Postgres: it keeps the
// account's credentials epoch, and applies a statement's "credentials_epoch = $N"
// condition against it the way the database would.
type fakeAccountDB struct {
	epoch     int64
	suspended int  // workspaces leaveWorkspacesSQL suspends
	creates   bool // whether the account may have a workspace of its own
	sql       []string
}

// epochArg finds the argument a statement compares the epoch with.
var epochArg = regexp.MustCompile(`credentials_epoch = \$(\d+)`)

func (f *fakeAccountDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.sql = append(f.sql, sql)
	verb := strings.Fields(sql)[0]
	rows := 1
	if m := epochArg.FindStringSubmatch(sql); m != nil {
		n, _ := strconv.Atoi(m[1])
		if args[n-1].(int64) != f.epoch {
			rows = 0
		}
	}
	if verb == "INSERT" {
		return pgconn.NewCommandTag(fmt.Sprintf("INSERT 0 %d", rows)), nil
	}
	return pgconn.NewCommandTag(fmt.Sprintf("%s %d", verb, rows)), nil
}

func (f *fakeAccountDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	f.sql = append(f.sql, sql)
	switch {
	case strings.Contains(sql, "credentials_epoch = credentials_epoch + 1"):
		f.epoch++
		return fakeRow{f.epoch}
	case sql == leaveWorkspacesSQL:
		return fakeRow{f.suspended, f.creates}
	}
	return fakeRow{errors.New("unexpected query: " + sql)}
}

// fakeRow scans its values, or fails with its only value if that's an error.
type fakeRow []any

func (r fakeRow) Scan(dest ...any) error {
	if len(r) == 1 {
		if err, ok := r[0].(error); ok {
			return err
		}
	}
	if len(dest) != len(r) {
		return fmt.Errorf("scanning %d values into %d", len(r), len(dest))
	}
	for i, d := range dest {
		switch d := d.(type) {
		case *int64:
			*d = r[i].(int64)
		case *int:
			*d = r[i].(int)
		case *bool:
			*d = r[i].(bool)
		default:
			return fmt.Errorf("can't scan into %T", d)
		}
	}
	return nil
}

// testToken is an API token to store in tests.
var testToken = newToken{ID: "tok_1", Name: "ci", Hash: "hash", Scope: scopeFull, Expires: time.Now().Add(time.Hour)}

// TestCredentialWritesNeedCurrentEpoch checks that sessions, API tokens and password
// changes are written for an account read before it was signed out everywhere only
// while it's still at that epoch: once it's moved on, each is refused.
func TestCredentialWritesNeedCurrentEpoch(t *testing.T) {
	ctx := context.Background()
	writes := map[string]func(querier, User) error{
		"session": func(db querier, u User) error {
			return insertSession(ctx, db, u, "hash", time.Now().Add(time.Hour))
		},
		"API token": func(db querier, u User) error { return insertAPIToken(ctx, db, u, testToken) },
		"password":  func(db querier, u User) error { return setPassword(ctx, db, u, "bcrypt") },
	}
	for name, write := range writes {
		db := &fakeAccountDB{}
		u := User{ID: "usr_1"} // read (authenticated) at epoch 0
		if err := write(db, u); err != nil {
			t.Errorf("%s at the current epoch: %v", name, err)
		}
		epoch, err := signOutEverywhere(ctx, db, u.ID, "", "")
		if err != nil || epoch != 1 {
			t.Fatalf("signing out everywhere: epoch %d, %v", epoch, err)
		}
		if err := write(db, u); err != errCredentialsChanged {
			t.Errorf("%s after a sign-out everywhere: %v, want errCredentialsChanged", name, err)
		}
		u.Epoch = epoch // read again, after the sign-out
		if err := write(db, u); err != nil {
			t.Errorf("%s at the new epoch: %v", name, err)
		}
	}
}

// TestCredentialWritesLockTheAccount checks that the inserts lock the account's row, so
// one racing a sign-out waits for it and sees the epoch it leaves behind.
func TestCredentialWritesLockTheAccount(t *testing.T) {
	ctx := context.Background()
	db := &fakeAccountDB{}
	insertSession(ctx, db, User{ID: "usr_1"}, "hash", time.Now())
	insertAPIToken(ctx, db, User{ID: "usr_1"}, testToken)
	for _, sql := range db.sql {
		if !strings.Contains(sql, "FROM users WHERE id = $2 AND credentials_epoch") || !strings.HasSuffix(strings.TrimSpace(sql), "FOR SHARE") {
			t.Errorf("credential insert doesn't check and lock the account:\n%s", sql)
		}
	}
}

// TestSignOutEverywhereMovesEpochFirst checks that signing out everywhere moves the
// epoch on (locking the account) before it deletes sessions, pending sign-ins and
// tokens, so a credential inserted just before is deleted, and one after is refused.
func TestSignOutEverywhereMovesEpochFirst(t *testing.T) {
	db := &fakeAccountDB{epoch: 4}
	epoch, err := signOutEverywhere(context.Background(), db, "usr_1", "", "")
	if err != nil || epoch != 5 {
		t.Fatalf("epoch %d, %v; want 5", epoch, err)
	}
	if len(db.sql) != 4 || !strings.HasPrefix(db.sql[0], "UPDATE users SET credentials_epoch") ||
		!strings.HasPrefix(db.sql[1], "DELETE FROM sessions") || !strings.HasPrefix(db.sql[2], "DELETE FROM pending_sign_ins") ||
		!strings.HasPrefix(db.sql[3], "DELETE FROM api_tokens") {
		t.Errorf("statements: %q", db.sql)
	}
}

// TestCredentialWritten checks how a credential write's result is read.
func TestCredentialWritten(t *testing.T) {
	if err := credentialWritten(pgconn.NewCommandTag("INSERT 0 1"), nil); err != nil {
		t.Errorf("one row written: %v", err)
	}
	if err := credentialWritten(pgconn.NewCommandTag("INSERT 0 0"), nil); err != errCredentialsChanged {
		t.Errorf("nothing written: %v, want errCredentialsChanged", err)
	}
	boom := errors.New("boom")
	if err := credentialWritten(pgconn.CommandTag{}, boom); err != boom {
		t.Errorf("failed write: %v, want its error", err)
	}
	if errStatus(errCredentialsChanged) != 401 {
		t.Error("a refused credential write asks to sign in again (401)")
	}
}

// TestRecoverAccount checks what recovering an account does: a new password, its reset
// links retired, its GitHub sign-in, second factors and recovery codes removed, out of
// its workspaces, a new empty workspace
// when it had or may have one of its own, and signed out everywhere last, at a new epoch.
func TestRecoverAccount(t *testing.T) {
	for _, c := range []struct {
		name      string
		suspended int
		creates   bool
	}{
		{"built its own workspace", 1, true},
		{"its workspace, no longer allowed to create", 1, false},
		{"only in shared workspaces, may create", 0, true},
		{"only invited, invite-only install", 0, false},
	} {
		db := &fakeAccountDB{epoch: 2, suspended: c.suspended, creates: c.creates}
		u := User{ID: "usr_1", Name: "Ann", Email: "ann@example.com", Epoch: 2}
		if err := recoverAccount(context.Background(), db, &u, "bcrypt"); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if u.Epoch != 3 {
			t.Errorf("%s: epoch %d, want 3", c.name, u.Epoch)
		}
		// No workspace is made here, where a request already under way could reach it:
		// the owner makes one when they next sign in.
		want := []string{"UPDATE users SET password_hash", "UPDATE password_resets", "DELETE FROM user_identities", "UPDATE user_identities SET confirmed = false",
			"DELETE FROM totp_devices", "DELETE FROM passkeys", "DELETE FROM recovery_codes", "UPDATE users SET second_factor_failures", "WITH left_ws",
			"UPDATE users SET credentials_epoch", "DELETE FROM sessions", "DELETE FROM pending_sign_ins", "DELETE FROM api_tokens"}
		if len(db.sql) != len(want) {
			t.Errorf("%s: statements %q, want %q", c.name, db.sql, want)
			continue
		}
		for i, w := range want {
			if !strings.HasPrefix(db.sql[i], w) {
				t.Errorf("%s: statement %d is %q, want %s...", c.name, i, db.sql[i], w)
			}
		}
	}
}

// TestLeaveWorkspacesSQL checks that recovering an account leaves every workspace it's
// in, and suspends, and cuts off, those nobody else is in.
func TestLeaveWorkspacesSQL(t *testing.T) {
	for _, want := range []string{
		"DELETE FROM memberships WHERE user_id = $1 AND (SELECT recoverable FROM users WHERE id = $1) RETURNING workspace_id", // only accounts its owner may not have made
		"UPDATE users SET creates_workspaces = true WHERE id = $1 AND EXISTS (SELECT 1 FROM suspended)",                       // never left with no workspace and no way to make one
		"SET suspended_at = now()",
		"m.user_id <> $1", // the deleted membership is still in the statement's snapshot
		"DELETE FROM github_installations WHERE workspace_id IN (SELECT id FROM suspended)",
		"DELETE FROM notification_channels WHERE workspace_id IN (SELECT id FROM suspended)",
		"DELETE FROM invitations WHERE workspace_id IN (SELECT id FROM suspended) AND accepted_at IS NULL",
		"WHERE invited_by = $1 AND workspace_id IN (SELECT workspace_id FROM left_ws)", // what it sent the others stops working
	} {
		if !strings.Contains(leaveWorkspacesSQL, want) {
			t.Errorf("leaveWorkspacesSQL lacks %q", want)
		}
	}
}
