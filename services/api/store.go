// Postgres storage of projects and environments, and the errors every store
// function shares. Services and links are in store_services.go, variables in
// store_variables.go and deployments in store_deployments.go.

package main

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Errors the store functions return for a missing row, and for one that would clash
// with an existing one.
var (
	errNotFound = errors.New("not found")
	errExists   = errors.New("already exists")
)

// notFound maps pgx.ErrNoRows to errNotFound and returns other errors as they are.
func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	return err
}

// uniqueViolation reports whether err is Postgres refusing a row that breaks the
// unique constraint named constraint.
func uniqueViolation(err error, constraint string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == constraint
}

// createProject creates a project whose first, default environment is named envName.
func (s *server) createProject(ctx context.Context, name, envName string) (Project, error) {
	p := Project{ID: "prj_" + newID(), WorkspaceID: wsFrom(ctx), Name: name}
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO projects (id, workspace_id, slug) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
			p.ID, wsFrom(ctx), name)
		if err == nil && tag.RowsAffected() == 0 {
			return errExists
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO environments (id, project_id, slug, is_default, cluster) VALUES ($1, $2, $3, true, $4)`,
			"env_"+newID(), p.ID, envName, fleet.defaultCluster)
		return err
	})
	if err != nil {
		return p, err
	}
	return s.getProject(ctx, name)
}

// getProject finds a project of the current workspace by name, with its environments;
// errNotFound if there's none.
func (s *server) getProject(ctx context.Context, name string) (Project, error) {
	var p Project
	err := s.db.QueryRow(ctx, `SELECT id, slug, created_at, workspace_id FROM projects WHERE workspace_id = $1 AND slug = $2`,
		wsFrom(ctx), name).Scan(&p.ID, &p.Name, &p.CreatedAt, &p.WorkspaceID)
	if err != nil {
		return p, notFound(err)
	}
	p.Environments, err = s.listEnvironments(ctx, p)
	return p, err
}

// listProjects lists the current workspace's projects by name, each with its
// environments.
func (s *server) listProjects(ctx context.Context) ([]Project, error) {
	rows, err := s.db.Query(ctx, `SELECT slug FROM projects WHERE workspace_id = $1 ORDER BY slug`, wsFrom(ctx))
	if err != nil {
		return nil, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	projects := make([]Project, 0, len(names))
	for _, n := range names {
		p, err := s.getProject(ctx, n)
		if err != nil {
			return nil, err
		}
		projects = append(projects, p)
	}
	return projects, nil
}

// deleteProjectRow deletes a project's row; the database cascades to what's in it, and
// its logs go too.
func (s *server) deleteProjectRow(ctx context.Context, id string) error {
	logs := s.logsOf(ctx, logsOfProject, id)
	_, err := s.db.Exec(ctx, `DELETE FROM projects WHERE id = $1`, id)
	if err == nil {
		removeLogFiles(logs)
	}
	return err
}

// createEnvironment creates an environment named name in p; errExists if p has one.
func (s *server) createEnvironment(ctx context.Context, p Project, name string) (Environment, error) {
	// New environments go to the default cluster (nodes.go).
	tag, err := s.db.Exec(ctx, `INSERT INTO environments (id, project_id, slug, cluster) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
		"env_"+newID(), p.ID, name, fleet.defaultCluster)
	if err == nil && tag.RowsAffected() == 0 {
		err = errExists
	}
	if err != nil {
		return Environment{}, err
	}
	return s.getEnvironment(ctx, p, name)
}

// envCols are the environments columns getEnvironment and listEnvironments scan.
const envCols = `id, slug, is_default, protected, expires_at, created_at, cluster`

// envOrder lists environments the default first, then oldest first.
const envOrder = `ORDER BY is_default DESC, created_at`

// getEnvironment finds p's environment named name; errNotFound if there's none.
func (s *server) getEnvironment(ctx context.Context, p Project, name string) (Environment, error) {
	e := Environment{project: p}
	err := s.db.QueryRow(ctx, `SELECT `+envCols+` FROM environments WHERE project_id = $1 AND slug = $2`,
		p.ID, name).Scan(&e.ID, &e.Name, &e.IsDefault, &e.Protected, &e.ExpiresAt, &e.CreatedAt, &e.Cluster)
	return e, notFound(err)
}

// listEnvironments lists p's environments, the default first, then oldest first.
func (s *server) listEnvironments(ctx context.Context, p Project) ([]Environment, error) {
	rows, err := s.db.Query(ctx, `SELECT `+envCols+` FROM environments WHERE project_id = $1 `+envOrder, p.ID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Environment, error) {
		e := Environment{project: p}
		return e, row.Scan(&e.ID, &e.Name, &e.IsDefault, &e.Protected, &e.ExpiresAt, &e.CreatedAt, &e.Cluster)
	})
}

// renameProject renames a project; errExists if the workspace has one by that name.
func (s *server) renameProject(ctx context.Context, id, name string) error {
	_, err := s.db.Exec(ctx, `UPDATE projects SET slug = $2 WHERE id = $1`, id, name)
	if uniqueViolation(err, "projects_workspace_id_slug_key") {
		err = errExists
	}
	return err
}

// renameEnvironment renames an environment; errExists if its project has one by that
// name.
func (s *server) renameEnvironment(ctx context.Context, id, name string) error {
	_, err := s.db.Exec(ctx, `UPDATE environments SET slug = $2 WHERE id = $1`, id, name)
	if uniqueViolation(err, "environments_project_id_slug_key") {
		err = errExists
	}
	return err
}

// setDefaultEnvironment makes id its project's default environment.
func (s *server) setDefaultEnvironment(ctx context.Context, projectID, id string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE environments SET is_default = false WHERE project_id = $1 AND is_default`, projectID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE environments SET is_default = true WHERE id = $1`, id)
		return err
	})
}

// deleteEnvironmentRow deletes an environment's row; the database cascades to what's
// in it, and its logs go too.
func (s *server) deleteEnvironmentRow(ctx context.Context, id string) error {
	logs := s.logsOf(ctx, logsOfEnvironment, id)
	_, err := s.db.Exec(ctx, `DELETE FROM environments WHERE id = $1`, id)
	if err == nil {
		removeLogFiles(logs)
	}
	return err
}
