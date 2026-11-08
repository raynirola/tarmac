// Master keys and data keys: loading the master keys, making, wrapping and unwrapping
// each workspace's and account's data key (with a local master key or the KMS), finding
// the workspace that owns a resource, and rewrapping data keys at start-up.

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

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

// keyOwner is what a data key belongs to: a workspace, or an account (for its own
// secrets, which no workspace holds). It names the table the wrapped keys are in, the
// column that holds the owner's ID, and what a wrapped key is bound to.
type keyOwner struct {
	table, column, what string
}

// The owners of data keys: workspaces (workspace_keys) and accounts (user_keys).
var (
	workspaceKeys = keyOwner{table: "workspace_keys", column: "workspace_id", what: "workspace"}
	userKeys      = keyOwner{table: "user_keys", column: "user_id", what: "user"}
)

// context binds a wrapped data key to its owner: it only unwraps for the same one.
func (o keyOwner) context(id string) []byte { return []byte(o.what + "-key:" + id) }

// dek is the workspace's data key, made on first use.
func (k *keyring) dek(ctx context.Context, wsID string) ([]byte, error) {
	return k.dataKey(ctx, workspaceKeys, wsID)
}

// userDEK is the account's data key, made on first use.
func (k *keyring) userDEK(ctx context.Context, userID string) ([]byte, error) {
	return k.dataKey(ctx, userKeys, userID)
}

// dataKey is the data key of the owner of kind o with this ID, made on first use.
func (k *keyring) dataKey(ctx context.Context, o keyOwner, id string) ([]byte, error) {
	if id == "" {
		return nil, fmt.Errorf("encryption: no %s", o.what)
	}
	cacheKey := string(o.context(id))
	k.mu.RLock()
	key, ok := k.deks[cacheKey]
	k.mu.RUnlock()
	if ok {
		return key, nil
	}
	selectKey := `SELECT master_key_id, wrapped_key FROM ` + o.table + ` WHERE ` + o.column + ` = $1`
	var masterID string
	var wrapped []byte
	err := k.db.QueryRow(ctx, selectKey, id).Scan(&masterID, &wrapped)
	if errors.Is(err, pgx.ErrNoRows) {
		fresh := make([]byte, 32)
		rand.Read(fresh)
		w, err := k.wrap(ctx, o, id, fresh)
		if err != nil {
			return nil, err
		}
		if _, err := k.db.Exec(ctx, `INSERT INTO `+o.table+` (`+o.column+`, master_key_id, wrapped_key) VALUES ($1, $2, $3)
			ON CONFLICT (`+o.column+`) DO NOTHING`, id, k.current, w); err != nil {
			return nil, err
		}
		// Someone else may have made it first: use whatever was stored.
		if err = k.db.QueryRow(ctx, selectKey, id).Scan(&masterID, &wrapped); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if key, err = k.unwrap(ctx, o, id, masterID, wrapped); err != nil {
		return nil, err
	}
	k.mu.Lock()
	k.deks[cacheKey] = key
	k.mu.Unlock()
	return key, nil
}

// wrap wraps an owner's data key with the current master key: the KMS's, or a local one.
func (k *keyring) wrap(ctx context.Context, o keyOwner, id string, key []byte) ([]byte, error) {
	if k.current == kmsMasterID {
		return k.kms.wrap(ctx, key, o.context(id))
	}
	return sealWith(k.masters[k.current], key, o.context(id))
}

// unwrap decrypts an owner's data key, wrapped by master key masterID (a local key's
// ID, or kmsMasterID). It fails if that key isn't configured or the wrapped key doesn't
// decrypt.
func (k *keyring) unwrap(ctx context.Context, o keyOwner, id, masterID string, wrapped []byte) ([]byte, error) {
	if masterID == kmsMasterID {
		if k.kms == nil {
			return nil, infra(fmt.Errorf("encryption: %s %s's key is in the KMS; set TARMAC_KMS_ADDR", o.what, id))
		}
		key, err := k.kms.unwrap(ctx, wrapped, o.context(id))
		if err != nil {
			return nil, infra(fmt.Errorf("encryption: unwrapping %s %s's key: %w", o.what, id, err))
		}
		return key, nil
	}
	master, ok := k.masters[masterID]
	if !ok {
		return nil, infra(fmt.Errorf("encryption: %s %s's key is wrapped by master key %q, which isn't configured", o.what, id, masterID))
	}
	key, err := openWith(master, wrapped, o.context(id))
	if err != nil {
		return nil, infra(fmt.Errorf("encryption: unwrapping %s %s's key: %w", o.what, id, err))
	}
	return key, nil
}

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

// rewrap runs at start-up: data keys wrapped by an older master key are rewrapped with
// the current one, and with the KMS, keys are moved to its key's newest version. The
// data under them is untouched. Workspaces' and accounts' keys alike.
func (k *keyring) rewrap(ctx context.Context) error {
	for _, o := range []keyOwner{workspaceKeys, userKeys} {
		if err := k.rewrapOwners(ctx, o); err != nil {
			return err
		}
	}
	return nil
}

// rewrapOwners rewraps the data keys of every owner of kind o (see rewrap).
func (k *keyring) rewrapOwners(ctx context.Context, o keyOwner) error {
	rows, err := k.db.Query(ctx, `SELECT `+o.column+`, master_key_id, wrapped_key FROM `+o.table)
	if err != nil {
		return err
	}
	type wk struct {
		id, master string
		wrapped    []byte
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (wk, error) {
		var x wk
		return x, r.Scan(&x.id, &x.master, &x.wrapped)
	})
	if err != nil {
		return err
	}
	moved, refreshed := 0, 0
	for _, x := range all {
		var w []byte
		switch {
		case x.master != k.current: // wrapped by an older master key: unwrap and wrap again
			key, err := k.unwrap(ctx, o, x.id, x.master, x.wrapped)
			if err != nil {
				return err
			}
			if w, err = k.wrap(ctx, o, x.id, key); err != nil {
				return err
			}
			moved++
		case k.current == kmsMasterID: // in the KMS: move to its newest key version, inside the KMS
			if w, err = k.kms.rewrap(ctx, x.wrapped, o.context(x.id)); err != nil {
				return err
			}
			if bytes.Equal(w, x.wrapped) {
				continue
			}
			refreshed++
		default:
			continue
		}
		if _, err := k.db.Exec(ctx, `UPDATE `+o.table+` SET master_key_id = $2, wrapped_key = $3, rewrapped_at = now() WHERE `+o.column+` = $1`,
			x.id, k.current, w); err != nil {
			return err
		}
	}
	if moved > 0 {
		slog.Info("rewrapped data keys with the current master key", "owners", o.what, "count", moved, "master", k.current)
	}
	if refreshed > 0 {
		slog.Info("rewrapped data keys to the KMS key's newest version", "owners", o.what, "count", refreshed)
	}
	return nil
}
