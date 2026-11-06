// The KMS: workspace data keys are wrapped by a transit key in OpenBao (or Vault), which
// never leaves it. The platform asks it to wrap and unwrap, with a token that can only
// encrypt, decrypt and rewrap with that one key. Each wrap uses the workspace as the
// key-derivation context, so a wrapped key only unwraps for its own workspace.
//
// TARMAC_KMS_ADDR turns it on. In production TARMAC_KMS_TOKEN carries a scoped token and the
// KMS unseals itself (cloud auto-unseal). Locally the platform does that setup on first
// start: it initializes OpenBao with one unseal key, keeps that and the root token in
// var/kms/ (owner-only), unseals it on each start, enables transit, creates the key and
// a policy, and makes itself a token with only that policy.
//
// Rotating: POST transit/keys/tarmac-master/rotate in the KMS, then restart; every wrapped
// key is rewrapped to the newest key version. Keys wrapped by a local master key (before
// the KMS) are moved to the KMS on start.

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// kmsMasterID is workspace_keys.master_key_id for keys the KMS wrapped.
const kmsMasterID = "kms"

// kmsClient talks to the KMS's HTTP API. It's the keyring's keyWrapper (crypto.go).
type kmsClient struct {
	addr, token, key string
	http             *http.Client
}

// call makes one request to the KMS at /v1/path, as token (none if empty), with body
// as JSON, and decodes the response into out. A status of 300 or more is an error
// carrying the KMS's messages.
func (k *kmsClient) call(ctx context.Context, method, path, token string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(k.addr, "/")+"/v1/"+path, r)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return fmt.Errorf("KMS: %w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		var e struct{ Errors []string }
		json.Unmarshal(b, &e)
		return fmt.Errorf("KMS: %s %s: %s %s", method, path, resp.Status, strings.Join(e.Errors, "; "))
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

// wrap encrypts plaintext with the transit key's newest version, derived for keyContext.
func (k *kmsClient) wrap(ctx context.Context, plaintext, keyContext []byte) ([]byte, error) {
	var out struct{ Data struct{ Ciphertext string } }
	err := k.call(ctx, http.MethodPost, "transit/encrypt/"+k.key, k.token, map[string]string{
		"plaintext": base64.StdEncoding.EncodeToString(plaintext), "context": base64.StdEncoding.EncodeToString(keyContext)}, &out)
	return []byte(out.Data.Ciphertext), err
}

// unwrap decrypts what wrap returned for the same keyContext.
func (k *kmsClient) unwrap(ctx context.Context, wrapped, keyContext []byte) ([]byte, error) {
	var out struct{ Data struct{ Plaintext string } }
	if err := k.call(ctx, http.MethodPost, "transit/decrypt/"+k.key, k.token, map[string]string{
		"ciphertext": string(wrapped), "context": base64.StdEncoding.EncodeToString(keyContext)}, &out); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(out.Data.Plaintext)
}

// rewrap moves a wrapped key to the newest version of the KMS key, without the key
// ever leaving the KMS.
func (k *kmsClient) rewrap(ctx context.Context, wrapped, keyContext []byte) ([]byte, error) {
	var out struct{ Data struct{ Ciphertext string } }
	err := k.call(ctx, http.MethodPost, "transit/rewrap/"+k.key, k.token, map[string]string{
		"ciphertext": string(wrapped), "context": base64.StdEncoding.EncodeToString(keyContext)}, &out)
	return []byte(out.Data.Ciphertext), err
}

// connectKMS returns a KMS client ready to wrap keys, or nil if TARMAC_KMS_ADDR isn't set.
func connectKMS(ctx context.Context, dataDir string) (*kmsClient, error) {
	addr := os.Getenv("TARMAC_KMS_ADDR")
	if addr == "" {
		return nil, nil
	}
	k := &kmsClient{addr: addr, key: env("TARMAC_KMS_KEY", "tarmac-master"), http: &http.Client{Timeout: 15 * time.Second}}
	if k.token = os.Getenv("TARMAC_KMS_TOKEN"); k.token != "" {
		return k, k.call(ctx, http.MethodGet, "auth/token/lookup-self", k.token, nil, nil)
	}
	return k, k.bootstrap(ctx, filepath.Join(dataDir, "kms"))
}

// kmsInit is what initializing the local KMS returns, kept in var/kms/init.json.
type kmsInit struct {
	UnsealKey string `json:"unseal_key"`
	RootToken string `json:"root_token"`
}

// bootstrap does the local KMS's setup: initialize, unseal, transit key, policy, token.
// The platform's token is kept in dir and reused while it can still be renewed.
func (k *kmsClient) bootstrap(ctx context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	initPath, tokenPath := filepath.Join(dir, "init.json"), filepath.Join(dir, "platform-token")
	in, err := k.initOrUnseal(ctx, initPath)
	if err != nil {
		return err
	}
	// The platform's own token, if it still works.
	if b, err := os.ReadFile(tokenPath); err == nil {
		k.token = strings.TrimSpace(string(b))
		if k.call(ctx, http.MethodPost, "auth/token/renew-self", k.token, nil, nil) == nil {
			return nil
		}
	}
	if err := k.ensureTransitKey(ctx, in.RootToken); err != nil {
		return err
	}
	return k.issuePlatformToken(ctx, in.RootToken, tokenPath)
}

// initOrUnseal waits for the KMS to answer, initializes it the first time (saving the
// unseal key and root token to initPath) or reads them from initPath, unseals it if
// it's sealed and waits until it's active.
func (k *kmsClient) initOrUnseal(ctx context.Context, initPath string) (kmsInit, error) {
	var status struct{ Initialized, Sealed bool }
	for attempt := 0; ; attempt++ { // the KMS may still be starting
		err := k.call(ctx, http.MethodGet, "sys/seal-status", "", nil, &status)
		if err == nil {
			break
		}
		if attempt == 20 {
			return kmsInit{}, err
		}
		time.Sleep(time.Second)
	}
	var in kmsInit
	var err error
	if !status.Initialized {
		if in, err = k.initialize(ctx, initPath); err != nil {
			return in, err
		}
		status.Sealed = true
	} else {
		b, err := os.ReadFile(initPath)
		if err != nil {
			return in, fmt.Errorf("the KMS is initialized but %s is missing: %w", initPath, err)
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return in, err
		}
	}
	if status.Sealed {
		if err := k.call(ctx, http.MethodPut, "sys/unseal", "", map[string]string{"key": in.UnsealKey}, nil); err != nil {
			return in, err
		}
	}
	for attempt := 0; ; attempt++ { // unsealed; wait until it's active
		if k.call(ctx, http.MethodGet, "sys/health", "", nil, nil) == nil {
			break
		}
		if attempt == 30 {
			return in, errors.New("KMS: not active after unsealing")
		}
		time.Sleep(time.Second)
	}
	return in, nil
}

// initialize initializes the KMS with a single unseal key, and saves it and the root
// token to initPath (owner-only), which must be backed up.
func (k *kmsClient) initialize(ctx context.Context, initPath string) (kmsInit, error) {
	var out struct {
		KeysB64   []string `json:"keys_base64"`
		RootToken string   `json:"root_token"`
	}
	if err := k.call(ctx, http.MethodPut, "sys/init", "", map[string]int{"secret_shares": 1, "secret_threshold": 1}, &out); err != nil {
		return kmsInit{}, err
	}
	in := kmsInit{out.KeysB64[0], out.RootToken}
	b, _ := json.MarshalIndent(in, "", "  ")
	if err := os.WriteFile(initPath, b, 0o600); err != nil {
		return in, fmt.Errorf("saving the KMS unseal key: %w", err)
	}
	slog.Warn("initialized the KMS; its unseal key and root token are in "+initPath+": back them up", "path", initPath)
	return in, nil
}

// ensureTransitKey enables the transit engine and creates the master key (derived,
// so each workspace's context gets its own key), unless they exist.
func (k *kmsClient) ensureTransitKey(ctx context.Context, root string) error {
	var mounts map[string]any
	if err := k.call(ctx, http.MethodGet, "sys/mounts", root, nil, &mounts); err != nil {
		return err
	}
	if _, ok := mounts["transit/"]; !ok {
		if err := k.call(ctx, http.MethodPost, "sys/mounts/transit", root, map[string]string{"type": "transit"}, nil); err != nil {
			return err
		}
	}
	if err := k.call(ctx, http.MethodGet, "transit/keys/"+k.key, root, nil, nil); err != nil {
		if err := k.call(ctx, http.MethodPost, "transit/keys/"+k.key, root, map[string]any{"type": "aes256-gcm96", "derived": true}, nil); err != nil {
			return err
		}
	}
	return nil
}

// issuePlatformToken writes the platform's policy (encrypt, decrypt and rewrap with the
// master key; renew and look up itself), makes a periodic token with only that policy,
// and keeps it in tokenPath (owner-only).
func (k *kmsClient) issuePlatformToken(ctx context.Context, root, tokenPath string) error {
	policy := fmt.Sprintf(`path "transit/encrypt/%[1]s" { capabilities = ["update"] }
path "transit/decrypt/%[1]s" { capabilities = ["update"] }
path "transit/rewrap/%[1]s" { capabilities = ["update"] }
path "auth/token/renew-self" { capabilities = ["update"] }
path "auth/token/lookup-self" { capabilities = ["read"] }`, k.key)
	if err := k.call(ctx, http.MethodPut, "sys/policies/acl/tarmac-platform", root, map[string]string{"policy": policy}, nil); err != nil {
		return err
	}
	var tok struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		}
	}
	if err := k.call(ctx, http.MethodPost, "auth/token/create", root, map[string]any{"policies": []string{"tarmac-platform"},
		"period": "768h", "no_parent": true, "display_name": "tarmac-platform"}, &tok); err != nil {
		return err
	}
	k.token = tok.Auth.ClientToken
	return os.WriteFile(tokenPath, []byte(k.token), 0o600)
}
