// Postgres storage of variables, set on a project, an environment or a service and
// encrypted at rest (crypto.go). Resolving what a service gets is in variables.go.

package main

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Variable scopes, by column. Never build a scope from user input.
const (
	scopeProject     = "project_id"
	scopeEnvironment = "environment_id"
	scopeService     = "service_id"
)

// variables reads a scope's variables. Values are encrypted at rest (crypto.go).
func (s *server) variables(ctx context.Context, scope, id string) (map[string]string, error) {
	ws, err := s.keys.workspaceOf(ctx, scope, id)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, fmt.Sprintf(`SELECT key, value FROM variables WHERE %s = $1`, scope), id)
	if err != nil {
		return nil, err
	}
	vars := map[string]string{}
	var k, v string
	_, err = pgx.ForEachRow(rows, []any{&k, &v}, func() error {
		plain, err := s.keys.openString(ctx, ws, kindVariable, v)
		vars[k] = plain
		return err
	})
	return vars, err
}

// updateVariables sets (encrypted) and unsets variables of a scope, in one transaction.
func (s *server) updateVariables(ctx context.Context, scope, id string, set map[string]string, unset []string) error {
	ws, err := s.keys.workspaceOf(ctx, scope, id)
	if err != nil {
		return err
	}
	sealed := make(map[string]string, len(set))
	for k, v := range set {
		if sealed[k], err = s.keys.sealString(ctx, ws, kindVariable, v); err != nil {
			return err
		}
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		for k, v := range sealed {
			if _, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM variables WHERE %s = $1 AND key = $2`, scope), id, k); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO variables (%s, key, value) VALUES ($1, $2, $3)`, scope), id, k, v); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM variables WHERE %s = $1 AND key = ANY($2)`, scope), id, unset)
		return err
	})
}
