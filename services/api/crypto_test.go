// Tests of encryption at rest: sealed values, sealed JSON documents and encrypted
// object streams, with in-memory keys.

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// testKeyring holds data keys for the given workspaces in memory, without a database.
func testKeyring(workspaces ...string) *keyring {
	k := &keyring{current: "k1", masters: map[string][]byte{"k1": make([]byte, 32)}, deks: map[string][]byte{}}
	for _, ws := range workspaces {
		key := make([]byte, 32)
		rand.Read(key)
		k.deks[string(workspaceKeys.context(ws))] = key
	}
	return k
}

// TestSealOpen checks that a sealed value opens only for its workspace and kind, that
// legacy plaintext passes through, and that nonces aren't reused.
func TestSealOpen(t *testing.T) {
	ctx := context.Background()
	k := testKeyring("ws_a", "ws_b")
	sealed, err := k.sealString(ctx, "ws_a", kindVariable, "postgres://u:secret@db/app")
	if err != nil || !strings.HasPrefix(sealed, sealedPrefix) || strings.Contains(sealed, "secret") {
		t.Fatalf("sealed = %q, %v", sealed, err)
	}
	if got, err := k.openString(ctx, "ws_a", kindVariable, sealed); err != nil || got != "postgres://u:secret@db/app" {
		t.Fatalf("open = %q, %v", got, err)
	}
	if _, err := k.openString(ctx, "ws_b", kindVariable, sealed); err == nil {
		t.Error("another workspace's key opened it")
	}
	if _, err := k.openString(ctx, "ws_a", kindCredentials, sealed); err == nil {
		t.Error("opened as another kind of value: values can be moved between fields")
	}
	if got, _ := k.openString(ctx, "ws_a", kindVariable, "plain legacy"); got != "plain legacy" {
		t.Errorf("legacy plaintext: got %q", got)
	}
	again, _ := k.sealString(ctx, "ws_a", kindVariable, "postgres://u:secret@db/app")
	if again == sealed {
		t.Error("sealing twice gave the same ciphertext (nonce reuse)")
	}
}

// TestSealJSON checks that sealed documents fit jsonb columns and that legacy plain
// documents still read.
func TestSealJSON(t *testing.T) {
	ctx := context.Background()
	k := testKeyring("ws_a")
	raw, err := k.sealJSON(ctx, "ws_a", kindConfig, DeployConfig{Variables: map[string]string{"API_KEY": "sk_live_x"}})
	if err != nil || bytes.Contains(raw, []byte("sk_live")) {
		t.Fatalf("sealJSON = %s, %v", raw, err)
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		t.Fatal("sealed JSON isn't a JSON string (needed for jsonb columns)")
	}
	var cfg DeployConfig
	if err := k.openJSON(ctx, "ws_a", kindConfig, raw, &cfg); err != nil || cfg.Variables["API_KEY"] != "sk_live_x" {
		t.Fatalf("openJSON = %+v, %v", cfg, err)
	}
	var legacy DeployConfig
	if err := k.openJSON(ctx, "ws_a", kindConfig, []byte(`{"variables":{"A":"1"}}`), &legacy); err != nil || legacy.Variables["A"] != "1" {
		t.Errorf("legacy document: %+v, %v", legacy, err)
	}
}

// TestStreams round-trips objects of sizes around the chunk size, and checks that
// truncated objects, other workspaces and other names fail, and unencrypted ones pass
// through.
func TestStreams(t *testing.T) {
	ctx := context.Background()
	k := testKeyring("ws_a", "ws_b")
	for _, size := range []int{0, 1, chunkSize - 1, chunkSize, chunkSize + 1, 3*chunkSize + 17} {
		plain := make([]byte, size)
		rand.Read(plain)
		var enc bytes.Buffer
		if err := k.sealStream(ctx, "ws_a", "tarmac-backups/x", &enc, bytes.NewReader(plain)); err != nil {
			t.Fatal(err)
		}
		r, err := k.openStream(ctx, "ws_a", "tarmac-backups/x", bytes.NewReader(enc.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("size %d: round trip failed: %v", size, err)
		}
		if size > chunkSize { // truncating at a chunk boundary must fail, not end early
			cut := enc.Bytes()[:len(streamMagic)+16+chunkSize+16]
			r, _ := k.openStream(ctx, "ws_a", "tarmac-backups/x", bytes.NewReader(cut))
			if _, err := io.ReadAll(r); err == nil {
				t.Errorf("size %d: a truncated object decrypted", size)
			}
		}
		for _, wrong := range []struct{ ws, name string }{{"ws_b", "tarmac-backups/x"}, {"ws_a", "tarmac-backups/y"}} {
			r, _ := k.openStream(ctx, wrong.ws, wrong.name, bytes.NewReader(enc.Bytes()))
			if _, err := io.ReadAll(r); err == nil {
				t.Errorf("size %d: opened with %s/%s", size, wrong.ws, wrong.name)
			}
		}
	}
	// Objects stored before encryption pass through.
	r, _ := k.openStream(ctx, "ws_a", "tarmac-sources/old", strings.NewReader("plain tarball"))
	if b, _ := io.ReadAll(r); string(b) != "plain tarball" {
		t.Errorf("legacy object: %q", b)
	}
}
