// Encryption at rest, with envelope encryption: a master key wraps a data key per
// workspace, and the data key encrypts that workspace's secrets (variable values,
// database credentials, deployment config snapshots and saved plans, notification and
// alert webhook URLs) in Postgres, and its backups and source archives in object storage.
// Each account likewise has a data key of its own for its own secrets (its TOTP
// secrets), sealed by sealUser.
//
// - Master keys come from TARMAC_MASTER_KEYS ("id:base64key,..." with the current one
//   first), else var/keys/master.key (created on first start, one "id base64key" per
//   line). With TARMAC_KMS_ADDR set, the current master key is in a KMS instead
//   (kms.go). Lose them and every secret is lost, so back the key file up.
// - Rotating: put a new key first and keep the old ones listed; on start, data keys
//   wrapped by an old master key are rewrapped with the current one. Data itself is
//   never re-encrypted, since it's under the data keys.
// - Deleting a workspace deletes its data key, so its data in database backups and
//   object storage can't be decrypted any more.
//
// Values are AES-256-GCM with a random nonce, bound (as additional data) to their
// workspace and kind, so a value can't be moved to another workspace or field. Stored
// form: "tm1:" + base64(nonce || ciphertext). Values without the prefix are legacy
// plaintext, which reads still accept and the start-up migration encrypts.
//
// This file seals and opens values. Master and workspace keys are in crypto_keys.go,
// encrypted objects in crypto_stream.go, and the start-up migration in crypto_legacy.go.

package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"
)

// sealedPrefix starts every sealed value; values without it are legacy plaintext.
const sealedPrefix = "tm1:"

// What a sealed value is, part of its additional data.
const (
	kindVariable    = "variable"
	kindCredentials = "credentials"
	kindConfig      = "deploy-config"
	kindPlan        = "deploy-plan"
	kindChannel     = "notification-channel"
	kindAlert       = "alert-webhook"
)

// keyring holds the master keys and each workspace's data key, and seals and opens
// values with them. It's safe for concurrent use.
type keyring struct {
	db      *pgxpool.Pool
	kms     keyWrapper        // when set, it holds the master key (kms.go)
	current string            // master key ID new data keys are wrapped with: "kms" or a local key's
	masters map[string][]byte // ID → 32-byte key
	mu      sync.RWMutex
	deks    map[string][]byte // workspace → data key
	owners  sync.Map          // service/environment/project ID → workspace ID (they never move)
}

// keyWrapper wraps data keys under a master key it never reveals: the KMS (kms.go).
// keyContext binds a wrapped key to its workspace: it only unwraps with the same one.
type keyWrapper interface {
	// wrap encrypts plaintext under the current master key version.
	wrap(ctx context.Context, plaintext, keyContext []byte) ([]byte, error)
	// unwrap decrypts what wrap returned; it fails for any other keyContext.
	unwrap(ctx context.Context, wrapped, keyContext []byte) ([]byte, error)
	// rewrap moves a wrapped key to the newest master key version, without revealing it.
	rewrap(ctx context.Context, wrapped, keyContext []byte) ([]byte, error)
}

// gcmFor is AES-GCM with a 32-byte key.
func gcmFor(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// sealWith encrypts plaintext with AES-256-GCM under key, bound to aad, and returns
// nonce || ciphertext, with a random nonce.
func sealWith(key, plaintext, aad []byte) ([]byte, error) {
	aead, err := gcmFor(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	return aead.Seal(nonce, nonce, plaintext, aad), nil
}

// openWith decrypts what sealWith returned; it fails if key or aad differ or the
// ciphertext was changed.
func openWith(key, sealed, aad []byte) ([]byte, error) {
	aead, err := gcmFor(key)
	if err != nil {
		return nil, err
	}
	if len(sealed) < aead.NonceSize() {
		return nil, errors.New("ciphertext too short")
	}
	return aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], aad)
}

// aadFor is a sealed value's additional data: its kind and workspace.
func aadFor(wsID, kind string) []byte { return []byte(kind + ":" + wsID) }

// seal encrypts a value for storage.
func (k *keyring) seal(ctx context.Context, wsID, kind string, plaintext []byte) (string, error) {
	key, err := k.dek(ctx, wsID)
	if err != nil {
		return "", err
	}
	sealed, err := sealWith(key, plaintext, aadFor(wsID, kind))
	if err != nil {
		return "", err
	}
	return sealedPrefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

// open decrypts a stored value; legacy plaintext comes back as is.
func (k *keyring) open(ctx context.Context, wsID, kind, stored string) ([]byte, error) {
	b64, ok := strings.CutPrefix(stored, sealedPrefix)
	if !ok {
		return []byte(stored), nil
	}
	sealed, err := base64.RawStdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("encryption: corrupt %s value", kind)
	}
	key, err := k.dek(ctx, wsID)
	if err != nil {
		return nil, err
	}
	plain, err := openWith(key, sealed, aadFor(wsID, kind))
	if err != nil {
		return nil, fmt.Errorf("encryption: can't decrypt a %s value in workspace %s", kind, wsID)
	}
	return plain, nil
}

// sealString seals a string value for storage.
func (k *keyring) sealString(ctx context.Context, wsID, kind, v string) (string, error) {
	return k.seal(ctx, wsID, kind, []byte(v))
}

// openString opens a value sealed by sealString; legacy plaintext comes back as is.
func (k *keyring) openString(ctx context.Context, wsID, kind, v string) (string, error) {
	b, err := k.open(ctx, wsID, kind, v)
	return string(b), err
}

// sealJSON encrypts v as a JSON document whose value is the sealed string, so it fits
// the existing jsonb columns.
func (k *keyring) sealJSON(ctx context.Context, wsID, kind string, v any) ([]byte, error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	sealed, err := k.seal(ctx, wsID, kind, plain)
	if err != nil {
		return nil, err
	}
	return json.Marshal(sealed)
}

// openJSON reads a jsonb column written by sealJSON (or a legacy plain document) into v.
func (k *keyring) openJSON(ctx context.Context, wsID, kind string, raw []byte, v any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var sealed string
	if json.Unmarshal(raw, &sealed) == nil && strings.HasPrefix(sealed, sealedPrefix) {
		plain, err := k.open(ctx, wsID, kind, sealed)
		if err != nil {
			return err
		}
		raw = plain
	}
	return json.Unmarshal(raw, v)
}

// kindTOTP is a sealed account secret: an authenticator app's TOTP secret.
const kindTOTP = "totp-secret"

// userAAD is an account secret's additional data: its kind and account.
func userAAD(userID, kind string) []byte { return aadFor("user:"+userID, kind) }

// sealUser encrypts an account's own secret for storage, under the account's data key
// and bound to the account and kind, in the same stored form as seal.
func (k *keyring) sealUser(ctx context.Context, userID, kind string, plaintext []byte) (string, error) {
	key, err := k.userDEK(ctx, userID)
	if err != nil {
		return "", err
	}
	sealed, err := sealWith(key, plaintext, userAAD(userID, kind))
	if err != nil {
		return "", err
	}
	return sealedPrefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

// openUser decrypts what sealUser stored. Unlike open, it never accepts plaintext:
// account secrets are always sealed.
func (k *keyring) openUser(ctx context.Context, userID, kind, stored string) ([]byte, error) {
	b64, ok := strings.CutPrefix(stored, sealedPrefix)
	sealed, err := base64.RawStdEncoding.DecodeString(b64)
	if !ok || err != nil {
		return nil, fmt.Errorf("encryption: corrupt %s value", kind)
	}
	key, err := k.userDEK(ctx, userID)
	if err != nil {
		return nil, err
	}
	plain, err := openWith(key, sealed, userAAD(userID, kind))
	if err != nil {
		return nil, fmt.Errorf("encryption: can't decrypt a %s value of user %s", kind, userID)
	}
	return plain, nil
}
