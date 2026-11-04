package main

// Encryption at rest, with envelope encryption: a master key wraps a data key per
// workspace, and the data key encrypts that workspace's secrets (variable values,
// database credentials, deployment config snapshots and saved plans, notification and
// alert webhook URLs) in Postgres, and its backups and source archives in object storage.
//
// - Master keys come from TARMAC_MASTER_KEYS ("id:base64key,..." with the current one
//   first), else var/keys/master.key (created on first start, one "id base64key" per
//   line). In production they'd come from a KMS or secret manager. Lose them and every
//   secret is lost, so back the key file up.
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

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/hkdf"
)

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

type keyring struct {
	db      *pgxpool.Pool
	kms     *kmsClient        // when set, it holds the master key (kms.go)
	current string            // master key ID new data keys are wrapped with: "kms" or a local key's
	masters map[string][]byte // ID → 32-byte key
	mu      sync.RWMutex
	deks    map[string][]byte // workspace → data key
	owners  sync.Map          // service/environment/project ID → workspace ID (they never move)
}

// loadKeyring reads the master keys, creating a key file if there are none.
func loadKeyring(db *pgxpool.Pool, dataDir string) (*keyring, error) {
	k := &keyring{db: db, masters: map[string][]byte{}, deks: map[string][]byte{}}
	spec := os.Getenv("TARMAC_MASTER_KEYS")
	if spec == "" {
		path := filepath.Join(dataDir, "keys", "master.key")
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			key := make([]byte, 32)
			rand.Read(key)
			line := "k1 " + base64.StdEncoding.EncodeToString(key) + "\n"
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return nil, err
			}
			if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
				return nil, err
			}
			slog.Warn("created a master key for encryption at rest; back it up, since losing it loses every secret", "path", path)
			b = []byte(line)
		} else if err != nil {
			return nil, err
		}
		var parts []string
		for _, line := range strings.Split(string(b), "\n") {
			if f := strings.Fields(line); len(f) == 2 && !strings.HasPrefix(f[0], "#") {
				parts = append(parts, f[0]+":"+f[1])
			}
		}
		spec = strings.Join(parts, ",")
	}
	for i, part := range strings.Split(spec, ",") {
		id, b64, ok := strings.Cut(strings.TrimSpace(part), ":")
		key, err := base64.StdEncoding.DecodeString(b64)
		if !ok || id == "" || err != nil || len(key) != 32 {
			return nil, fmt.Errorf("master key %d: want id:base64 of 32 bytes", i+1)
		}
		if i == 0 {
			k.current = id
		}
		k.masters[id] = key
	}
	if k.current == "" {
		return nil, errors.New("no master key")
	}
	return k, nil
}

func gcmFor(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func sealWith(key, plaintext, aad []byte) ([]byte, error) {
	aead, err := gcmFor(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	return aead.Seal(nonce, nonce, plaintext, aad), nil
}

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

// dek is the workspace's data key, made on first use.
func (k *keyring) dek(ctx context.Context, wsID string) ([]byte, error) {
	if wsID == "" {
		return nil, errors.New("encryption: no workspace")
	}
	k.mu.RLock()
	key, ok := k.deks[wsID]
	k.mu.RUnlock()
	if ok {
		return key, nil
	}
	var masterID string
	var wrapped []byte
	err := k.db.QueryRow(ctx, `SELECT master_key_id, wrapped_key FROM workspace_keys WHERE workspace_id = $1`, wsID).Scan(&masterID, &wrapped)
	if errors.Is(err, pgx.ErrNoRows) {
		fresh := make([]byte, 32)
		rand.Read(fresh)
		w, err := k.wrap(ctx, wsID, fresh)
		if err != nil {
			return nil, err
		}
		if _, err := k.db.Exec(ctx, `INSERT INTO workspace_keys (workspace_id, master_key_id, wrapped_key) VALUES ($1, $2, $3)
			ON CONFLICT (workspace_id) DO NOTHING`, wsID, k.current, w); err != nil {
			return nil, err
		}
		// Someone else may have made it first: use whatever was stored.
		err = k.db.QueryRow(ctx, `SELECT master_key_id, wrapped_key FROM workspace_keys WHERE workspace_id = $1`, wsID).Scan(&masterID, &wrapped)
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if key, err = k.unwrap(ctx, wsID, masterID, wrapped); err != nil {
		return nil, err
	}
	k.mu.Lock()
	k.deks[wsID] = key
	k.mu.Unlock()
	return key, nil
}

func workspaceKeyContext(wsID string) []byte { return []byte("workspace-key:" + wsID) }

// wrap wraps a workspace key with the current master key: the KMS's, or a local one.
func (k *keyring) wrap(ctx context.Context, wsID string, key []byte) ([]byte, error) {
	if k.current == kmsMasterID {
		return k.kms.wrap(ctx, key, workspaceKeyContext(wsID))
	}
	return sealWith(k.masters[k.current], key, workspaceKeyContext(wsID))
}

func (k *keyring) unwrap(ctx context.Context, wsID, masterID string, wrapped []byte) ([]byte, error) {
	if masterID == kmsMasterID {
		if k.kms == nil {
			return nil, fmt.Errorf("encryption: workspace %s's key is in the KMS; set TARMAC_KMS_ADDR", wsID)
		}
		key, err := k.kms.unwrap(ctx, wrapped, workspaceKeyContext(wsID))
		if err != nil {
			return nil, fmt.Errorf("encryption: unwrapping workspace %s's key: %w", wsID, err)
		}
		return key, nil
	}
	master, ok := k.masters[masterID]
	if !ok {
		return nil, fmt.Errorf("encryption: workspace %s's key is wrapped by master key %q, which isn't configured", wsID, masterID)
	}
	key, err := openWith(master, wrapped, workspaceKeyContext(wsID))
	if err != nil {
		return nil, fmt.Errorf("encryption: unwrapping workspace %s's key: %w", wsID, err)
	}
	return key, nil
}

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

func (k *keyring) sealString(ctx context.Context, wsID, kind, v string) (string, error) {
	return k.seal(ctx, wsID, kind, []byte(v))
}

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

// --- whose data is it

// workspaceOf finds the workspace that owns a project, environment or service.
func (k *keyring) workspaceOf(ctx context.Context, scope, id string) (string, error) {
	if ws, ok := k.owners.Load(id); ok {
		return ws.(string), nil
	}
	var query string
	switch scope {
	case scopeProject:
		query = `SELECT workspace_id FROM projects WHERE id = $1`
	case scopeEnvironment:
		query = `SELECT p.workspace_id FROM environments e JOIN projects p ON p.id = e.project_id WHERE e.id = $1`
	case scopeService:
		query = `SELECT p.workspace_id FROM services s JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id WHERE s.id = $1`
	default:
		return "", fmt.Errorf("unknown scope %q", scope)
	}
	var ws string
	if err := k.db.QueryRow(ctx, query, id).Scan(&ws); err != nil {
		return "", notFound(err)
	}
	k.owners.Store(id, ws)
	return ws, nil
}

// --- start-up: rewrap data keys under the current master key, and encrypt legacy rows

func (k *keyring) rewrap(ctx context.Context) error {
	rows, err := k.db.Query(ctx, `SELECT workspace_id, master_key_id, wrapped_key FROM workspace_keys`)
	if err != nil {
		return err
	}
	type wk struct {
		ws, master string
		wrapped    []byte
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (wk, error) {
		var x wk
		return x, r.Scan(&x.ws, &x.master, &x.wrapped)
	})
	if err != nil {
		return err
	}
	moved, refreshed := 0, 0
	for _, x := range all {
		var w []byte
		switch {
		case x.master != k.current: // wrapped by an older master key: unwrap and wrap again
			key, err := k.unwrap(ctx, x.ws, x.master, x.wrapped)
			if err != nil {
				return err
			}
			if w, err = k.wrap(ctx, x.ws, key); err != nil {
				return err
			}
			moved++
		case k.current == kmsMasterID: // in the KMS: move to its newest key version, inside the KMS
			if w, err = k.kms.rewrap(ctx, x.wrapped, workspaceKeyContext(x.ws)); err != nil {
				return err
			}
			if bytes.Equal(w, x.wrapped) {
				continue
			}
			refreshed++
		default:
			continue
		}
		if _, err := k.db.Exec(ctx, `UPDATE workspace_keys SET master_key_id = $2, wrapped_key = $3, rewrapped_at = now() WHERE workspace_id = $1`,
			x.ws, k.current, w); err != nil {
			return err
		}
	}
	if moved > 0 {
		slog.Info("rewrapped workspace keys with the current master key", "count", moved, "master", k.current)
	}
	if refreshed > 0 {
		slog.Info("rewrapped workspace keys to the KMS key's newest version", "count", refreshed)
	}
	return nil
}

// --- streams: objects in storage

// Encrypted objects: magic, a random salt, then 64KiB chunks, each AES-256-GCM under a
// key derived (HKDF) from the workspace key, the salt and the object's name. A chunk's
// nonce is its index and whether it's the last, so chunks can't be reordered, dropped
// or truncated without failing.
const (
	streamMagic = "TMENC1\n"
	chunkSize   = 64 << 10
)

func streamKey(dek, salt []byte, name string) ([]byte, error) {
	key := make([]byte, 32)
	_, err := io.ReadFull(hkdf.New(sha256.New, dek, salt, []byte("tarmac object "+name)), key)
	return key, err
}

func chunkNonce(i uint64, last bool) []byte {
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce[3:11], i)
	if last {
		nonce[11] = 1
	}
	return nonce
}

// sealStream copies r to w encrypted for wsID, under the object name.
func (k *keyring) sealStream(ctx context.Context, wsID, name string, w io.Writer, r io.Reader) error {
	dek, err := k.dek(ctx, wsID)
	if err != nil {
		return err
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	key, err := streamKey(dek, salt, name)
	if err != nil {
		return err
	}
	aead, err := gcmFor(key)
	if err != nil {
		return err
	}
	if _, err := w.Write(append([]byte(streamMagic), salt...)); err != nil {
		return err
	}
	br := bufio.NewReaderSize(r, chunkSize)
	buf := make([]byte, chunkSize)
	for i := uint64(0); ; i++ {
		n, err := io.ReadFull(br, buf)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return err
		}
		_, peekErr := br.Peek(1)
		last := peekErr != nil
		if _, err := w.Write(aead.Seal(nil, chunkNonce(i, last), buf[:n], nil)); err != nil {
			return err
		}
		if last {
			return nil
		}
	}
}

// openStream decrypts an object written by sealStream. Objects without the magic
// (stored before encryption) are returned as they are.
func (k *keyring) openStream(ctx context.Context, wsID, name string, r io.Reader) (io.Reader, error) {
	br := bufio.NewReaderSize(r, chunkSize+64)
	head, err := br.Peek(len(streamMagic))
	if err != nil || string(head) != streamMagic {
		return br, nil
	}
	br.Discard(len(streamMagic))
	salt := make([]byte, 16)
	if _, err := io.ReadFull(br, salt); err != nil {
		return nil, fmt.Errorf("encrypted object %s: %w", name, err)
	}
	dek, err := k.dek(ctx, wsID)
	if err != nil {
		return nil, err
	}
	key, err := streamKey(dek, salt, name)
	if err != nil {
		return nil, err
	}
	aead, err := gcmFor(key)
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() {
		buf := make([]byte, chunkSize+aead.Overhead())
		for i := uint64(0); ; i++ {
			n, err := io.ReadFull(br, buf)
			if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
				pw.CloseWithError(fmt.Errorf("encrypted object %s is truncated", name))
				return
			}
			_, peekErr := br.Peek(1)
			last := peekErr != nil
			plain, err := aead.Open(nil, chunkNonce(i, last), buf[:n], nil)
			if err != nil {
				pw.CloseWithError(fmt.Errorf("encrypted object %s: chunk %d doesn't decrypt (corrupt, truncated or another workspace's)", name, i))
				return
			}
			if _, err := pw.Write(plain); err != nil {
				return
			}
			if last {
				pw.Close()
				return
			}
		}
	}()
	return pr, nil
}

// --- object storage, encrypted

// putSealed encrypts a local file into bucket/key. It returns the plaintext size.
func (s *server) putSealed(ctx context.Context, wsID, bucket, key, path string) (int64, error) {
	in, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "sealed-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	err = s.keys.sealStream(ctx, wsID, bucket+"/"+key, tmp, in)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return 0, err
	}
	if _, err := s.store.putFile(ctx, bucket, key, tmp.Name()); err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// getOpened reads bucket/key, decrypting it. The caller closes it.
func (s *server) getOpened(ctx context.Context, wsID, bucket, key string) (io.ReadCloser, error) {
	rc, err := s.store.get(ctx, bucket, key)
	if err != nil {
		return nil, err
	}
	r, err := s.keys.openStream(ctx, wsID, bucket+"/"+key, rc)
	if err != nil {
		rc.Close()
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{r, rc}, nil
}

// --- start-up migration: encrypt values stored before encryption at rest

// encryptLegacy encrypts every secret still stored in plaintext. It's idempotent and
// cheap once done (each query finds nothing left to do).
func (s *server) encryptLegacy(ctx context.Context) error {
	n := 0
	// Variables, identified by their scope and key.
	rows, err := s.db.Query(ctx, `SELECT project_id, environment_id, service_id, key, value FROM variables WHERE value NOT LIKE 'tm1:%'`)
	if err != nil {
		return err
	}
	type variable struct {
		project, env, svc *string
		key, value        string
	}
	vars, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (variable, error) {
		var v variable
		return v, r.Scan(&v.project, &v.env, &v.svc, &v.key, &v.value)
	})
	if err != nil {
		return err
	}
	for _, v := range vars {
		scope, id := scopeProject, v.project
		if v.env != nil {
			scope, id = scopeEnvironment, v.env
		} else if v.svc != nil {
			scope, id = scopeService, v.svc
		}
		ws, err := s.keys.workspaceOf(ctx, scope, *id)
		if err != nil {
			return err
		}
		sealed, err := s.keys.sealString(ctx, ws, kindVariable, v.value)
		if err != nil {
			return err
		}
		if _, err := s.db.Exec(ctx, `UPDATE variables SET value = $1 WHERE project_id IS NOT DISTINCT FROM $2 AND environment_id IS NOT DISTINCT FROM $3
			AND service_id IS NOT DISTINCT FROM $4 AND key = $5 AND value = $6`, sealed, v.project, v.env, v.svc, v.key, v.value); err != nil {
			return err
		}
		n++
	}

	// jsonb documents: credentials, deployment config snapshots and saved plans.
	for _, j := range []struct{ table, column, kind, owner string }{
		{"services", "credentials", kindCredentials, `SELECT x.id, p.workspace_id, x.credentials FROM services x
			JOIN environments e ON e.id = x.environment_id JOIN projects p ON p.id = e.project_id
			WHERE x.credentials::text NOT LIKE '"tm1:%' AND x.credentials <> '{}'::jsonb`},
		{"deployments", "config", kindConfig, `SELECT x.id, p.workspace_id, x.config FROM deployments x JOIN services s ON s.id = x.service_id
			JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id
			WHERE x.config IS NOT NULL AND x.config::text NOT LIKE '"tm1:%'`},
		{"deployments", "plan", kindPlan, `SELECT x.id, p.workspace_id, x.plan FROM deployments x JOIN services s ON s.id = x.service_id
			JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id
			WHERE x.plan IS NOT NULL AND x.plan::text NOT LIKE '"tm1:%'`},
	} {
		rows, err := s.db.Query(ctx, j.owner)
		if err != nil {
			return err
		}
		type doc struct {
			id, ws string
			raw    []byte
		}
		docs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (doc, error) {
			var d doc
			return d, r.Scan(&d.id, &d.ws, &d.raw)
		})
		if err != nil {
			return err
		}
		for _, d := range docs {
			sealed, err := s.keys.seal(ctx, d.ws, j.kind, d.raw)
			if err != nil {
				return err
			}
			b, _ := json.Marshal(sealed)
			if _, err := s.db.Exec(ctx, fmt.Sprintf(`UPDATE %s SET %s = $2 WHERE id = $1`, j.table, j.column), d.id, b); err != nil {
				return err
			}
			n++
		}
	}

	// Webhook URLs and signing secrets.
	for _, t := range []struct{ query, update, kind string }{
		{`SELECT c.id, c.workspace_id, c.url FROM notification_channels c WHERE c.url NOT LIKE 'tm1:%'`,
			`UPDATE notification_channels SET url = $2 WHERE id = $1`, kindChannel},
		{`SELECT c.id, c.workspace_id, c.secret FROM notification_channels c WHERE c.secret <> '' AND c.secret NOT LIKE 'tm1:%'`,
			`UPDATE notification_channels SET secret = $2 WHERE id = $1`, kindChannel},
		{`SELECT a.id, p.workspace_id, a.webhook_url FROM alert_rules a JOIN services s ON s.id = a.service_id
			JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id
			WHERE a.webhook_url <> '' AND a.webhook_url NOT LIKE 'tm1:%'`,
			`UPDATE alert_rules SET webhook_url = $2 WHERE id = $1`, kindAlert},
	} {
		rows, err := s.db.Query(ctx, t.query)
		if err != nil {
			return err
		}
		type val struct{ id, ws, v string }
		vals, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (val, error) {
			var x val
			return x, r.Scan(&x.id, &x.ws, &x.v)
		})
		if err != nil {
			return err
		}
		for _, x := range vals {
			sealed, err := s.keys.sealString(ctx, x.ws, t.kind, x.v)
			if err != nil {
				return err
			}
			if _, err := s.db.Exec(ctx, t.update, x.id, sealed); err != nil {
				return err
			}
			n++
		}
	}
	if n > 0 {
		slog.Info("encrypted secrets stored before encryption at rest", "count", n)
	}
	return nil
}

// encryptLegacyObjects re-uploads backups and source archives stored before
// encryption, encrypted. It runs in the background at start-up; reads work either way.
func (s *server) encryptLegacyObjects() {
	ctx := context.Background()
	rows, err := s.db.Query(ctx, `SELECT DISTINCT 'tarmac-backups', b.object_key, p.workspace_id FROM backups b JOIN services x ON x.id = b.service_id
			JOIN environments e ON e.id = x.environment_id JOIN projects p ON p.id = e.project_id WHERE b.object_key <> ''
		UNION SELECT DISTINCT 'tarmac-sources', d.source_key, p.workspace_id FROM deployments d JOIN services x ON x.id = d.service_id
			JOIN environments e ON e.id = x.environment_id JOIN projects p ON p.id = e.project_id WHERE d.source_key <> ''`)
	if err != nil {
		slog.Warn("listing objects to encrypt", "err", err)
		return
	}
	type object struct{ bucket, key, ws string }
	objects, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (object, error) {
		var o object
		return o, r.Scan(&o.bucket, &o.key, &o.ws)
	})
	if err != nil {
		return
	}
	n := 0
	for _, o := range objects {
		if done, err := s.encryptObject(ctx, o.ws, o.bucket, o.key); err != nil {
			slog.Warn("encrypting a stored object", "bucket", o.bucket, "key", o.key, "err", err)
		} else if done {
			n++
		}
	}
	if n > 0 {
		slog.Info("encrypted objects stored before encryption at rest", "count", n)
	}
}

func (s *server) encryptObject(ctx context.Context, wsID, bucket, key string) (bool, error) {
	rc, err := s.store.get(ctx, bucket, key)
	if err != nil {
		return false, err
	}
	defer rc.Close()
	br := bufio.NewReader(rc)
	if head, _ := br.Peek(len(streamMagic)); string(head) == streamMagic {
		return false, nil
	}
	tmp, err := os.CreateTemp(filepath.Join(s.dataDir, "builds"), "plain-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, br)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return false, err
	}
	_, err = s.putSealed(ctx, wsID, bucket, key, tmp.Name())
	return err == nil, err
}
