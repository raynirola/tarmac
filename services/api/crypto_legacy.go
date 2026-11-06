// The start-up migration to encryption at rest: secrets in Postgres and objects in
// storage saved before it are encrypted in place. Reads accept both forms, so objects
// are encrypted in the background while the API serves.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/jackc/pgx/v5"
)

// encryptLegacy encrypts every secret still stored in plaintext. It's idempotent and
// cheap once done (each query finds nothing left to do).
func (s *server) encryptLegacy(ctx context.Context) error {
	n := 0
	for _, step := range []func(context.Context) (int, error){
		s.encryptLegacyVariables, s.encryptLegacyDocuments, s.encryptLegacyStrings,
	} {
		done, err := step(ctx)
		if err != nil {
			return err
		}
		n += done
	}
	if n > 0 {
		slog.Info("encrypted secrets stored before encryption at rest", "count", n)
	}
	return nil
}

// encryptLegacyVariables encrypts plaintext variable values, identified by their scope
// and key, and returns how many it encrypted.
func (s *server) encryptLegacyVariables(ctx context.Context) (int, error) {
	rows, err := s.db.Query(ctx, `SELECT project_id, environment_id, service_id, key, value FROM variables WHERE value NOT LIKE 'tm1:%'`)
	if err != nil {
		return 0, err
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
		return 0, err
	}
	n := 0
	for _, v := range vars {
		scope, id := scopeProject, v.project
		if v.env != nil {
			scope, id = scopeEnvironment, v.env
		} else if v.svc != nil {
			scope, id = scopeService, v.svc
		}
		ws, err := s.keys.workspaceOf(ctx, scope, *id)
		if err != nil {
			return n, err
		}
		sealed, err := s.keys.sealString(ctx, ws, kindVariable, v.value)
		if err != nil {
			return n, err
		}
		if _, err := s.db.Exec(ctx, `UPDATE variables SET value = $1 WHERE project_id IS NOT DISTINCT FROM $2 AND environment_id IS NOT DISTINCT FROM $3
			AND service_id IS NOT DISTINCT FROM $4 AND key = $5 AND value = $6`, sealed, v.project, v.env, v.svc, v.key, v.value); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// legacyDocuments are the jsonb columns holding secrets: credentials, deployment config
// snapshots and saved plans. owner selects each plaintext row's ID, workspace and
// document.
var legacyDocuments = []struct{ table, column, kind, owner string }{
	{"services", "credentials", kindCredentials, `SELECT x.id, p.workspace_id, x.credentials FROM services x
			JOIN environments e ON e.id = x.environment_id JOIN projects p ON p.id = e.project_id
			WHERE x.credentials::text NOT LIKE '"tm1:%' AND x.credentials <> '{}'::jsonb`},
	{"deployments", "config", kindConfig, `SELECT x.id, p.workspace_id, x.config FROM deployments x JOIN services s ON s.id = x.service_id
			JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id
			WHERE x.config IS NOT NULL AND x.config::text NOT LIKE '"tm1:%'`},
	{"deployments", "plan", kindPlan, `SELECT x.id, p.workspace_id, x.plan FROM deployments x JOIN services s ON s.id = x.service_id
			JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id
			WHERE x.plan IS NOT NULL AND x.plan::text NOT LIKE '"tm1:%'`},
}

// encryptLegacyDocuments encrypts the plaintext documents of legacyDocuments, as
// sealJSON would store them, and returns how many it encrypted.
func (s *server) encryptLegacyDocuments(ctx context.Context) (int, error) {
	n := 0
	for _, j := range legacyDocuments {
		rows, err := s.db.Query(ctx, j.owner)
		if err != nil {
			return n, err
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
			return n, err
		}
		for _, d := range docs {
			sealed, err := s.keys.seal(ctx, d.ws, j.kind, d.raw)
			if err != nil {
				return n, err
			}
			b, _ := json.Marshal(sealed)
			if _, err := s.db.Exec(ctx, fmt.Sprintf(`UPDATE %s SET %s = $2 WHERE id = $1`, j.table, j.column), d.id, b); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

// legacyStrings are the text columns holding secrets: webhook URLs and signing secrets.
// query selects each plaintext row's ID, workspace and value; update stores the sealed
// value ($2) for an ID ($1).
var legacyStrings = []struct{ query, update, kind string }{
	{`SELECT c.id, c.workspace_id, c.url FROM notification_channels c WHERE c.url NOT LIKE 'tm1:%'`,
		`UPDATE notification_channels SET url = $2 WHERE id = $1`, kindChannel},
	{`SELECT c.id, c.workspace_id, c.secret FROM notification_channels c WHERE c.secret <> '' AND c.secret NOT LIKE 'tm1:%'`,
		`UPDATE notification_channels SET secret = $2 WHERE id = $1`, kindChannel},
	{`SELECT a.id, p.workspace_id, a.webhook_url FROM alert_rules a JOIN services s ON s.id = a.service_id
			JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id
			WHERE a.webhook_url <> '' AND a.webhook_url NOT LIKE 'tm1:%'`,
		`UPDATE alert_rules SET webhook_url = $2 WHERE id = $1`, kindAlert},
}

// encryptLegacyStrings encrypts the plaintext values of legacyStrings and returns how
// many it encrypted.
func (s *server) encryptLegacyStrings(ctx context.Context) (int, error) {
	n := 0
	for _, t := range legacyStrings {
		rows, err := s.db.Query(ctx, t.query)
		if err != nil {
			return n, err
		}
		type val struct{ id, ws, v string }
		vals, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (val, error) {
			var x val
			return x, r.Scan(&x.id, &x.ws, &x.v)
		})
		if err != nil {
			return n, err
		}
		for _, x := range vals {
			sealed, err := s.keys.sealString(ctx, x.ws, t.kind, x.v)
			if err != nil {
				return n, err
			}
			if _, err := s.db.Exec(ctx, t.update, x.id, sealed); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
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

// encryptObject re-uploads bucket/key encrypted for wsID, unless it already is; done
// says whether it was re-uploaded.
func (s *server) encryptObject(ctx context.Context, wsID, bucket, key string) (done bool, err error) {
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
