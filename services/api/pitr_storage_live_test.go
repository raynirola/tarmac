package main

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestScopedAccountsOnSeaweedFS runs the store check (pitr_storage_check.go) against a
// real SeaweedFS: the one compose.yaml pins, say. It needs Docker and is skipped unless
// TARMAC_TEST_SEAWEEDFS names the store's container; TARMAC_TEST_S3_ENDPOINT is where it
// answers (http://127.0.0.1:8333 by default), and S3_ACCESS_KEY and S3_SECRET_KEY its
// admin account. For example:
//
//	docker run -d --name seaweed-test -p 8333:8333 chrislusf/seaweedfs:4.52 server -s3
//	TARMAC_TEST_SEAWEEDFS=seaweed-test S3_ACCESS_KEY=ADMINKEY S3_SECRET_KEY=adminsecret go test -run OnSeaweedFS .
func TestScopedAccountsOnSeaweedFS(t *testing.T) {
	container := os.Getenv("TARMAC_TEST_SEAWEEDFS")
	if container == "" {
		t.Skip("TARMAC_TEST_SEAWEEDFS isn't set")
	}
	t.Setenv("S3_CONTAINER", container)
	creds := platformStorageCredentials()
	if creds == nil {
		t.Fatal("S3_ACCESS_KEY and S3_SECRET_KEY are needed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := ensurePlatformAccount(ctx, creds); err != nil {
		t.Fatal(err)
	}
	s := &server{store: objectStore{endpoint: env("TARMAC_TEST_S3_ENDPOINT", "http://127.0.0.1:8333"), creds: creds}}
	var err error
	for range 15 { // until the store has taken the admin account
		if err = s.store.ensureBucket(ctx, scopeCheckBucket); err == nil {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := s.checkScopedAccounts(ctx); err != nil {
		t.Fatalf("the store doesn't keep an account to its prefix: %v", err)
	}
}
