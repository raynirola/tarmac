// Object storage accounts. S3_ACCESS_KEY and S3_SECRET_KEY are required (unless
// S3_ALLOW_ANONYMOUS=true, for development): the platform's own requests are signed with
// them (an admin account it creates in the store), and the store stops accepting
// anonymous requests. Each workspace gets its own bucket, and each of its databases'
// point-in-time archives an account that reaches only that archive (pitr_storage.go): a
// database container (which its owner and its apps can run commands in) never holds
// credentials that reach another database's archive, another workspace's data, or the
// platform's backups and source archives.
//
// Accounts are made in SeaweedFS with weed shell's s3.configure, run in its container
// (S3_CONTAINER). Another store would take its own IAM calls here.

package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
)

// kindStorage is what sealed storage secrets are bound to (with the database and role,
// for archive accounts: archiveSecretKind).
const kindStorage = "storage-credentials"

// errStorageUnavailable is what users see when their workspace's storage can't be set
// up; the cause is in the server log.
var errStorageUnavailable = errors.New("storage for this workspace isn't available right now; try again in a few minutes")

// storageSetup serializes account changes: one at a time.
var storageSetup sync.Mutex

// weedShell runs one SeaweedFS shell command in the store's container.
func weedShell(ctx context.Context, command string) error {
	cmd := exec.CommandContext(ctx, "docker", "exec", "-i", env("S3_CONTAINER", "tarmac-s3-1"), "weed", "shell")
	cmd.Env = toolEnv("") // not the API's own (toolenv.go)
	cmd.Stdin = strings.NewReader(command + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("weed shell: %w: %s", err, lastLine(string(out)))
	}
	if strings.Contains(strings.ToLower(string(out)), "error") {
		return fmt.Errorf("weed shell: %s", lastLine(string(out)))
	}
	return nil
}

// platformStorageCredentials are the admin credentials from the environment, if set.
func platformStorageCredentials() *s3Credentials {
	ak, sk := os.Getenv("S3_ACCESS_KEY"), os.Getenv("S3_SECRET_KEY")
	if ak == "" || sk == "" {
		return nil
	}
	return &s3Credentials{AccessKey: ak, SecretKey: sk}
}

// anonymousStorageAllowed is nil when the operator opted into anonymous object storage
// for development (S3_ALLOW_ANONYMOUS=true); otherwise it's why the platform won't
// start without S3_ACCESS_KEY and S3_SECRET_KEY: until the store has an account, it
// takes anonymous requests, so anyone who reaches it could change or delete every
// workspace's backups and source archives.
func anonymousStorageAllowed() error {
	if strings.EqualFold(os.Getenv("S3_ALLOW_ANONYMOUS"), "true") {
		return nil
	}
	return errors.New("S3_ACCESS_KEY and S3_SECRET_KEY must be set (`just bootstrap` generates them in .env); " +
		"S3_ALLOW_ANONYMOUS=true runs with anonymous object storage, for development only")
}

// ensurePlatformAccount makes (or updates) the platform's admin account. Once the store
// has an account, anonymous requests are refused.
func ensurePlatformAccount(ctx context.Context, c *s3Credentials) error {
	storageSetup.Lock()
	defer storageSetup.Unlock()
	return weedShell(ctx, fmt.Sprintf("s3.configure -user=tarmac-platform -access_key=%s -secret_key=%s -actions=Admin -apply", c.AccessKey, c.SecretKey))
}

// randomKey is a random key: n uppercase hex digits if upper (an access key), or n
// random bytes, URL-safe base64 encoded (a secret key).
func randomKey(n int, upper bool) string {
	b := make([]byte, n)
	rand.Read(b)
	if upper {
		return strings.ToUpper(hex.EncodeToString(b))[:n]
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// bucketName is a workspace's bucket: lowercase, hyphens (bucket names can't have _).
func bucketName(wsID string) string {
	return "tarmac-ws-" + strings.ToLower(strings.ReplaceAll(wsID, "_", "-"))
}

// workspaceBucket is the workspace's bucket, made on first use. Its databases'
// point-in-time archives live in it, each reached with an account of its own
// (pitr_storage.go).
func (s *server) workspaceBucket(ctx context.Context, wsID string) (string, error) {
	var bucket string
	err := s.db.QueryRow(ctx, `SELECT bucket FROM workspace_storage WHERE workspace_id = $1`, wsID).Scan(&bucket)
	if err == nil || !errors.Is(err, pgx.ErrNoRows) {
		return bucket, err
	}
	if s.store.creds == nil {
		slog.Warn("per-workspace storage needs S3_ACCESS_KEY and S3_SECRET_KEY", "workspace", wsID)
		return "", errStorageUnavailable
	}
	bucket = bucketName(wsID)
	if err := s.store.ensureBucket(ctx, bucket); err != nil {
		slog.Warn("making a workspace's storage bucket", "workspace", wsID, "bucket", bucket, "err", err)
		return "", errStorageUnavailable
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO workspace_storage (workspace_id, bucket) VALUES ($1, $2)
		ON CONFLICT (workspace_id) DO NOTHING`, wsID, bucket); err != nil {
		return "", err
	}
	slog.Info("made a workspace's storage bucket", "workspace", wsID, "bucket", bucket)
	return bucket, nil
}

// retireWorkspaceAccount deletes the workspace-wide account that databases' archives
// used before each got its own: it reached every archive in the bucket. Its user in the
// store is named after the bucket.
func (s *server) retireWorkspaceAccount(ctx context.Context, wsID, bucket string) error {
	if err := deleteStorageUser(ctx, bucket); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `UPDATE workspace_storage SET access_key = NULL, secret_sealed = NULL WHERE workspace_id = $1`, wsID)
	if err == nil {
		slog.Info("retired a workspace's shared archive account", "workspace", wsID)
	}
	return err
}

// configureStorageUser makes (or adds to) user in the store, with one access key and the
// given actions, each "Action" or "Action:bucket/path*".
func configureStorageUser(ctx context.Context, user string, c s3Credentials, actions []string) error {
	storageSetup.Lock()
	defer storageSetup.Unlock()
	return weedShell(ctx, fmt.Sprintf("s3.configure -user=%s -access_key=%s -secret_key=%s -actions=%s -apply",
		user, c.AccessKey, c.SecretKey, strings.Join(actions, ",")))
}

// deleteStorageUser deletes user, with its keys, from the store.
func deleteStorageUser(ctx context.Context, user string) error {
	storageSetup.Lock()
	defer storageSetup.Unlock()
	return weedShell(ctx, fmt.Sprintf("s3.configure -user=%s -delete -apply", user))
}
