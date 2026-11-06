// A test of signed object storage against a real store, skipped without one.

package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSignedStoreLive checks that the admin account reaches the platform's bucket, a
// workspace account only its own, and anonymous requests nothing. Run it against a real
// store: S3TEST_ENDPOINT=http://localhost:18333 S3TEST_ADMIN=key:secret S3TEST_WS=key:secret
func TestSignedStoreLive(t *testing.T) {
	ep := os.Getenv("S3TEST_ENDPOINT")
	if ep == "" {
		t.Skip("S3TEST_ENDPOINT not set")
	}
	pair := func(v string) *s3Credentials {
		a, b, _ := strings.Cut(v, ":")
		return &s3Credentials{AccessKey: a, SecretKey: b}
	}
	ctx := context.Background()
	admin := objectStore{endpoint: ep, creds: pair(os.Getenv("S3TEST_ADMIN"))}
	ws := objectStore{endpoint: ep, creds: pair(os.Getenv("S3TEST_WS"))}
	anon := objectStore{endpoint: ep}
	for _, b := range []string{"tarmac-backups", "tarmac-ws-a", "tarmac-ws-b"} {
		if err := admin.ensureBucket(ctx, b); err != nil {
			t.Fatalf("admin creating %s: %v", b, err)
		}
	}
	f := filepath.Join(t.TempDir(), "x")
	os.WriteFile(f, []byte("hello signed world"), 0o600)
	try := func(o objectStore, bucket string) error {
		if _, err := o.putFile(ctx, bucket, "dir/with space+plus.txt", f); err != nil {
			return err
		}
		rc, err := o.get(ctx, bucket, "dir/with space+plus.txt")
		if err != nil {
			return err
		}
		defer rc.Close()
		b, _ := io.ReadAll(rc)
		if string(b) != "hello signed world" {
			t.Errorf("read back %q", b)
		}
		return nil
	}
	if err := try(admin, "tarmac-backups"); err != nil {
		t.Errorf("admin on the platform's bucket: %v", err)
	}
	if err := try(ws, "tarmac-ws-a"); err != nil {
		t.Errorf("workspace account on its own bucket: %v", err)
	}
	for _, b := range []string{"tarmac-ws-b", "tarmac-backups"} {
		if err := try(ws, b); err == nil || !strings.Contains(err.Error(), "403") {
			t.Errorf("workspace account on %s: got %v, want 403", b, err)
		}
	}
	if err := try(anon, "tarmac-backups"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("anonymous: got %v, want 403", err)
	}
	_ = http.MethodGet
}
