// Point-in-time archives' storage accounts. Each archiving database has an account of
// its own in the object store that reaches only its own archive, pitr/<service ID>/ in
// its workspace's bucket. The keys are in a file only the archiver's user reads, never
// in the container's environment, and apps connect without a superuser's rights, so
// they can't read them; and even someone with a console in the container, who can,
// can't list, change or delete any other database's archive. A database being restored reads
// its source's archive with a second, read-only account, deleted once it has recovered
// (or its restore failed); it's then restarted without the source's settings before it's
// reported ready. Both are deleted with the database, and the archive's when its
// point-in-time restore is turned off (a new one is made if it's turned on again). None
// is made until the store has shown it keeps accounts to their prefix
// (pitr_storage_check.go).

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// The roles an archive account has: its database's own archive, or the source of a
// restore.
const (
	roleArchive = "archive" // read, write and delete its own archive
	roleRestore = "restore" // read another database's archive
)

// archiveAccounts serializes making and deleting archive accounts, so two starts of a
// database never make two.
var archiveAccounts sync.Mutex

// storageName is what bucket names and service IDs must look like before they go into a
// store command or an access rule.
var storageName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// archiveUser is the store's user name for svcID's account in role.
func archiveUser(svcID, role string) string {
	if role == roleRestore {
		return "tarmac-pitr-restore-" + svcID
	}
	return "tarmac-pitr-" + svcID
}

// archiveRules are the store's access rules for an account on srcID's archive in
// bucket: reading and listing it, and, if write, adding, changing and deleting in it.
// The trailing slash keeps one database's rules off another whose ID starts the same.
func archiveRules(bucket, srcID string, write bool) ([]string, error) {
	if !storageName.MatchString(bucket) || !storageName.MatchString(srcID) {
		return nil, fmt.Errorf("archive account: bad bucket %q or service %q", bucket, srcID)
	}
	actions := []string{"Read", "List"}
	if write {
		actions = append(actions, "Write", "Tagging")
	}
	rules := make([]string, len(actions))
	for i, a := range actions {
		rules[i] = a + ":" + bucket + "/pitr/" + srcID + "/*"
	}
	return rules, nil
}

// archiveSecretKind binds an archive account's sealed secret to its database and role.
func archiveSecretKind(svcID, role string) string {
	return kindStorage + "/" + svcID + "/" + role
}

// archiveAccount is svcID's account in role, made on first use: on its own archive for
// roleArchive, read-only on srcID's for roleRestore. Both archives are in bucket, the
// workspace's.
func (s *server) archiveAccount(ctx context.Context, wsID, bucket, svcID, role, srcID string) (s3Credentials, error) {
	archiveAccounts.Lock()
	defer archiveAccounts.Unlock()
	var ak, sealed string
	err := s.db.QueryRow(ctx, `SELECT access_key, secret_sealed FROM archive_storage WHERE service_id = $1 AND role = $2`, svcID, role).Scan(&ak, &sealed)
	if err == nil {
		sk, err := s.keys.openString(ctx, wsID, archiveSecretKind(svcID, role), sealed)
		return s3Credentials{AccessKey: ak, SecretKey: sk}, err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return s3Credentials{}, err
	}
	rules, err := archiveRules(bucket, srcID, role == roleArchive)
	if err != nil {
		return s3Credentials{}, err
	}
	// An account the store doesn't keep to its prefix would reach every archive in the
	// bucket (pitr_storage_check.go).
	if err := s.requireScopedStorage(ctx); err != nil {
		return s3Credentials{}, err
	}
	c := s3Credentials{AccessKey: "TMDB" + randomKey(16, true), SecretKey: randomKey(30, false)}
	if sealed, err = s.keys.sealString(ctx, wsID, archiveSecretKind(svcID, role), c.SecretKey); err != nil {
		return c, err
	}
	if err := configureStorageUser(ctx, archiveUser(svcID, role), c, rules); err != nil {
		slog.Warn("making a database's archive account", "service", svcID, "role", role, "err", err)
		return c, errStorageUnavailable
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO archive_storage (service_id, role, workspace_id, access_key, secret_sealed)
		VALUES ($1, $2, $3, $4, $5)`, svcID, role, wsID, c.AccessKey, sealed); err != nil {
		return c, err
	}
	// The store takes a new account a few seconds after it's made: not before then.
	if err := waitForAccount(ctx, objectStore{endpoint: s.store.endpoint, creds: &c}, bucket, "pitr/"+srcID+"/"); err != nil {
		slog.Warn("a new archive account isn't working", "service", svcID, "role", role, "err", err)
		return c, errStorageUnavailable
	}
	return c, nil
}

// removeArchiveAccount deletes svcID's account in role, if it has one, from the store
// and then from the database.
func (s *server) removeArchiveAccount(ctx context.Context, svcID, role string) error {
	archiveAccounts.Lock()
	defer archiveAccounts.Unlock()
	return s.removeArchiveAccountLocked(ctx, svcID, role)
}

// removeArchiveAccountLocked is removeArchiveAccount with archiveAccounts locked.
func (s *server) removeArchiveAccountLocked(ctx context.Context, svcID, role string) error {
	var n int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM archive_storage WHERE service_id = $1 AND role = $2`, svcID, role).Scan(&n); err != nil || n == 0 {
		return err
	}
	if err := deleteStorageUser(ctx, archiveUser(svcID, role)); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `DELETE FROM archive_storage WHERE service_id = $1 AND role = $2`, svcID, role)
	return err
}

// removeArchiveAccounts deletes all of a database's archive accounts; failures are
// logged, and the sweep in runArchiveAccounts tries again.
func (s *server) removeArchiveAccounts(ctx context.Context, svcID string) {
	for _, role := range []string{roleArchive, roleRestore} {
		if err := s.removeArchiveAccount(ctx, svcID, role); err != nil {
			slog.Warn("deleting a database's archive account", "service", svcID, "role", role, "err", err)
		}
	}
}

// runArchiveAccounts, every ten minutes: checks the store still keeps accounts to their
// prefix (pitr_storage_check.go), and deletes accounts left behind (a deleted
// database's, a finished or failed restore's, an archive turned off). It never returns.
func (s *server) runArchiveAccounts() {
	time.Sleep(2 * time.Minute) // after start-up's own restarts and recoveries
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		if s.store.creds != nil {
			s.recheckScopedStorage(ctx)
		}
		s.sweepArchiveAccounts(ctx)
		cancel()
		time.Sleep(10 * time.Minute)
	}
}

// staleArchiveAccounts selects the archive accounts nothing needs any more: a deleted
// database's, a restore's (after an hour, so one just made isn't caught before its
// recovery is recorded; sweepArchiveAccounts leaves one still recovering), and an
// archive's whose database has point-in-time restore off and isn't changing.
const staleArchiveAccounts = ` FROM archive_storage a LEFT JOIN services s ON s.id = a.service_id
	WHERE (s.id IS NULL OR (a.created_at < now() - interval '1 hour'
		AND (a.role = 'restore' OR (a.role = 'archive' AND NOT s.pitr AND s.status <> 'provisioning'))))`

// sweepArchiveAccounts deletes the archive accounts nothing needs any more
// (staleArchiveAccounts).
func (s *server) sweepArchiveAccounts(ctx context.Context) {
	rows, err := s.db.Query(ctx, `SELECT a.service_id, a.role, COALESCE(s.status, '')`+staleArchiveAccounts)
	if err != nil {
		return
	}
	type account struct{ id, role, status string }
	var stale []account
	for rows.Next() {
		var a account
		if rows.Scan(&a.id, &a.role, &a.status) == nil {
			stale = append(stale, a)
		}
	}
	rows.Close()
	for _, a := range stale {
		if _, recovering := s.recoveries.Load(a.id); a.role == roleRestore && recovering && a.status == svcProvisioning {
			continue
		}
		if err := s.removeStaleArchiveAccount(ctx, a.id, a.role); err != nil {
			slog.Warn("deleting an archive account nothing uses", "service", a.id, "role", a.role, "err", err)
		}
	}
}

// removeStaleArchiveAccount deletes svcID's account in role if it's still stale: an
// archive turned on again since the sweep looked keeps its account.
func (s *server) removeStaleArchiveAccount(ctx context.Context, svcID, role string) error {
	archiveAccounts.Lock()
	defer archiveAccounts.Unlock()
	var n int
	if err := s.db.QueryRow(ctx, `SELECT count(*)`+staleArchiveAccounts+` AND a.service_id = $1 AND a.role = $2`, svcID, role).Scan(&n); err != nil || n == 0 {
		return err
	}
	return s.removeArchiveAccountLocked(ctx, svcID, role)
}
