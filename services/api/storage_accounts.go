// Object storage accounts. S3_ACCESS_KEY and S3_SECRET_KEY are required (unless
// S3_ALLOW_ANONYMOUS=true, for development): the platform's own requests are signed with
// them (an admin account it creates in the store), and the store stops accepting
// anonymous requests. Each workspace gets its own bucket and an account
// that can only reach it, which its databases' point-in-time archives use: a database
// container (which its owner can run commands in) never holds credentials that reach
// another workspace's data, or the platform's backups and source archives.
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

// kindStorage is what sealed workspace storage secrets are bound to.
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

// workspaceStorage is the workspace's bucket and the credentials that reach only it,
// made on first use.
func (s *server) workspaceStorage(ctx context.Context, wsID string) (string, s3Credentials, error) {
	var bucket, ak, sealed string
	err := s.db.QueryRow(ctx, `SELECT bucket, access_key, secret_sealed FROM workspace_storage WHERE workspace_id = $1`, wsID).Scan(&bucket, &ak, &sealed)
	if err == nil {
		sk, err := s.keys.openString(ctx, wsID, kindStorage, sealed)
		return bucket, s3Credentials{AccessKey: ak, SecretKey: sk}, err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", s3Credentials{}, err
	}
	if s.store.creds == nil {
		slog.Warn("per-workspace storage needs S3_ACCESS_KEY and S3_SECRET_KEY", "workspace", wsID)
		return "", s3Credentials{}, errStorageUnavailable
	}
	bucket = bucketName(wsID)
	c := s3Credentials{AccessKey: "TMWS" + randomKey(16, true), SecretKey: randomKey(30, false)}
	if err := s.store.ensureBucket(ctx, bucket); err != nil {
		slog.Warn("making a workspace's storage bucket", "workspace", wsID, "bucket", bucket, "err", err)
		return "", c, errStorageUnavailable
	}
	storageSetup.Lock()
	err = weedShell(ctx, fmt.Sprintf("s3.configure -user=%s -access_key=%s -secret_key=%s -buckets=%s -actions=Read,Write,List,Tagging -apply",
		bucket, c.AccessKey, c.SecretKey, bucket))
	storageSetup.Unlock()
	if err != nil {
		slog.Warn("making a workspace's storage account", "workspace", wsID, "bucket", bucket, "err", err)
		return "", c, errStorageUnavailable
	}
	if sealed, err = s.keys.sealString(ctx, wsID, kindStorage, c.SecretKey); err != nil {
		return "", c, err
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO workspace_storage (workspace_id, bucket, access_key, secret_sealed) VALUES ($1, $2, $3, $4)
		ON CONFLICT (workspace_id) DO NOTHING`, wsID, bucket, c.AccessKey, sealed); err != nil {
		return "", c, err
	}
	slog.Info("made a workspace's storage bucket and account", "workspace", wsID, "bucket", bucket)
	return s.workspaceStorage(ctx, wsID) // whatever won a race
}
