package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"neocloud/api/engines"
)

// schema is applied on every start; it must stay idempotent until we adopt a migration tool.
const schema = `
CREATE TABLE IF NOT EXISTS projects (
	name       text PRIMARY KEY,
	created_at timestamptz NOT NULL DEFAULT now()
);
-- Runs before each deploy goes live, e.g. database migrations.
ALTER TABLE projects ADD COLUMN IF NOT EXISTS pre_deploy text NOT NULL DEFAULT '';
CREATE TABLE IF NOT EXISTS deployments (
	id         text PRIMARY KEY,
	project    text NOT NULL REFERENCES projects (name) ON DELETE CASCADE,
	status     text NOT NULL,
	image      text NOT NULL DEFAULT '',
	container  text NOT NULL DEFAULT '',
	host_port  int  NOT NULL DEFAULT 0,
	error      text NOT NULL DEFAULT '',
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS deployments_project_created_idx ON deployments (project, created_at DESC);

-- TODO: encrypt env values and database credentials at rest (envelope encryption, design §4.10).
CREATE TABLE IF NOT EXISTS env_vars (
	project text NOT NULL REFERENCES projects (name) ON DELETE CASCADE,
	key     text NOT NULL,
	value   text NOT NULL,
	PRIMARY KEY (project, key)
);
CREATE TABLE IF NOT EXISTS databases (
	name        text PRIMARY KEY,
	engine      text NOT NULL,
	version     text NOT NULL,
	status      text NOT NULL,
	credentials jsonb NOT NULL,
	container   text NOT NULL DEFAULT '',
	host_port   int  NOT NULL DEFAULT 0,
	error       text NOT NULL DEFAULT '',
	created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS attachments (
	project    text NOT NULL REFERENCES projects (name) ON DELETE CASCADE,
	db         text NOT NULL REFERENCES databases (name),
	env_prefix text NOT NULL DEFAULT '',
	created_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (project, db)
);
`

const (
	statusQueued     = "queued"
	statusBuilding   = "building"
	statusDeploying  = "deploying"
	statusLive       = "live"
	statusFailed     = "failed"
	statusSuperseded = "superseded"
)

func inProgress(status string) bool {
	return status == statusQueued || status == statusBuilding || status == statusDeploying
}

type Deployment struct {
	ID        string    `json:"id"`
	Project   string    `json:"project"`
	Status    string    `json:"status"`
	Image     string    `json:"image,omitempty"`
	Container string    `json:"container,omitempty"`
	HostPort  int       `json:"host_port,omitempty"`
	Error     string    `json:"error,omitempty"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Project struct {
	Name        string       `json:"name"`
	URL         string       `json:"url"`
	PreDeploy   string       `json:"pre_deploy"`
	CreatedAt   time.Time    `json:"created_at"`
	Live        *Deployment  `json:"live,omitempty"`
	Deployments []Deployment `json:"deployments"` // newest first
	Attachments []Attachment `json:"attachments"`
}

const (
	dbProvisioning = "provisioning"
	dbReady        = "ready"
	dbFailed       = "failed"
)

type Database struct {
	Name        string              `json:"name"`
	Engine      string              `json:"type"`
	Version     string              `json:"version"`
	Status      string              `json:"status"`
	Credentials engines.Credentials `json:"-"`
	Container   string              `json:"-"`
	HostPort    int                 `json:"-"`
	Error       string              `json:"error,omitempty"`
	CreatedAt   time.Time           `json:"created_at"`
	AttachedTo  []string            `json:"attached_to"`

	// Set by describeDatabase.
	InternalHost string   `json:"internal_host,omitempty"` // how attached apps reach it
	InternalPort int      `json:"internal_port,omitempty"`
	EnvKeys      []string `json:"env_keys,omitempty"` // variables an attachment injects (without a prefix)
	URL          string   `json:"url,omitempty"`      // from this machine; only on single-database reads
}

// Attachment links a database to an app; its variables are injected with an optional prefix.
type Attachment struct {
	Database string   `json:"database"`
	Type     string   `json:"type"`
	Status   string   `json:"status"`
	Prefix   string   `json:"prefix,omitempty"`
	db       Database // full record, for building env
}

// Latest returns the most recent deployment, or nil if there is none.
func (p Project) Latest() *Deployment {
	if len(p.Deployments) == 0 {
		return nil
	}
	return &p.Deployments[0]
}

var errNotFound = errors.New("not found")

const deploymentCols = `id, project, status, image, container, host_port, error, created_at, updated_at`

func scanDeployment(row pgx.Row) (Deployment, error) {
	var d Deployment
	err := row.Scan(&d.ID, &d.Project, &d.Status, &d.Image, &d.Container, &d.HostPort, &d.Error, &d.CreatedAt, &d.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errNotFound
	}
	return d, err
}

func (s *server) appURL(project string) string {
	return fmt.Sprintf(s.appURLFormat, project)
}

func (s *server) ensureProject(ctx context.Context, name string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO projects (name) VALUES ($1) ON CONFLICT DO NOTHING`, name)
	return err
}

func (s *server) setPreDeploy(ctx context.Context, name, command string) error {
	_, err := s.db.Exec(ctx, `UPDATE projects SET pre_deploy = $2 WHERE name = $1`, name, command)
	return err
}

func (s *server) preDeploy(ctx context.Context, name string) (string, error) {
	var command string
	err := s.db.QueryRow(ctx, `SELECT pre_deploy FROM projects WHERE name = $1`, name).Scan(&command)
	return command, err
}

func (s *server) projectExists(ctx context.Context, name string) (bool, error) {
	var exists bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM projects WHERE name = $1)`, name).Scan(&exists)
	return exists, err
}

func (s *server) createDeployment(ctx context.Context, project, id string) (Deployment, error) {
	if err := s.ensureProject(ctx, project); err != nil {
		return Deployment{}, err
	}
	d, err := scanDeployment(s.db.QueryRow(ctx,
		`INSERT INTO deployments (id, project, status) VALUES ($1, $2, $3) RETURNING `+deploymentCols,
		id, project, statusQueued))
	d.URL = s.appURL(project)
	return d, err
}

func (s *server) getDeployment(ctx context.Context, id string) (Deployment, error) {
	d, err := scanDeployment(s.db.QueryRow(ctx, `SELECT `+deploymentCols+` FROM deployments WHERE id = $1`, id))
	d.URL = s.appURL(d.Project)
	return d, err
}

func (s *server) liveDeployment(ctx context.Context, project string) (Deployment, error) {
	d, err := scanDeployment(s.db.QueryRow(ctx,
		`SELECT `+deploymentCols+` FROM deployments WHERE project = $1 AND status = $2 ORDER BY created_at DESC LIMIT 1`,
		project, statusLive))
	d.URL = s.appURL(project)
	return d, err
}

func (s *server) setStatus(ctx context.Context, id, status, errMsg string) error {
	_, err := s.db.Exec(ctx, `UPDATE deployments SET status = $2, error = $3, updated_at = now() WHERE id = $1`, id, status, errMsg)
	return err
}

func (s *server) setImage(ctx context.Context, id, image string) error {
	_, err := s.db.Exec(ctx, `UPDATE deployments SET image = $2, updated_at = now() WHERE id = $1`, id, image)
	return err
}

func (s *server) setContainer(ctx context.Context, id, container string, port int) error {
	_, err := s.db.Exec(ctx, `UPDATE deployments SET container = $2, host_port = $3, updated_at = now() WHERE id = $1`, id, container, port)
	return err
}

func (s *server) getProject(ctx context.Context, name string, limit int) (Project, error) {
	p := Project{Name: name, URL: s.appURL(name)}
	err := s.db.QueryRow(ctx, `SELECT created_at, pre_deploy FROM projects WHERE name = $1`, name).Scan(&p.CreatedAt, &p.PreDeploy)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, errNotFound
	}
	if err != nil {
		return p, err
	}

	rows, err := s.db.Query(ctx,
		`SELECT `+deploymentCols+` FROM deployments WHERE project = $1 ORDER BY created_at DESC LIMIT $2`, name, limit)
	if err != nil {
		return p, err
	}
	p.Deployments, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Deployment, error) { return scanDeployment(row) })
	if err != nil {
		return p, err
	}
	for i := range p.Deployments {
		p.Deployments[i].URL = p.URL
	}

	switch live, err := s.liveDeployment(ctx, name); {
	case err == nil:
		p.Live = &live
	case !errors.Is(err, errNotFound):
		return p, err
	}
	p.Attachments, err = s.attachments(ctx, name)
	return p, err
}

func (s *server) listProjects(ctx context.Context) ([]Project, error) {
	rows, err := s.db.Query(ctx, `SELECT name FROM projects ORDER BY name`)
	if err != nil {
		return nil, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	// A few queries per project is fine at local scale; move to a lateral join when it isn't.
	projects := make([]Project, 0, len(names))
	for _, name := range names {
		p, err := s.getProject(ctx, name, 5)
		if err != nil {
			return nil, err
		}
		projects = append(projects, p)
	}
	return projects, nil
}

// usedPorts returns host ports held by containers that are starting or serving traffic.
func (s *server) usedPorts(ctx context.Context) (map[int]bool, error) {
	rows, err := s.db.Query(ctx,
		`SELECT host_port FROM deployments WHERE host_port > 0 AND status IN ($1, $2)`, statusDeploying, statusLive)
	if err != nil {
		return nil, err
	}
	ports, err := pgx.CollectRows(rows, pgx.RowTo[int])
	used := make(map[int]bool, len(ports))
	for _, p := range ports {
		used[p] = true
	}
	return used, err
}

// projectContainers returns every container ever started for a project.
func (s *server) projectContainers(ctx context.Context, project string) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT container FROM deployments WHERE project = $1 AND container <> ''`, project)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (s *server) deleteProject(ctx context.Context, name string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM projects WHERE name = $1`, name)
	return err
}

func (s *server) envVars(ctx context.Context, project string) (map[string]string, error) {
	rows, err := s.db.Query(ctx, `SELECT key, value FROM env_vars WHERE project = $1`, project)
	if err != nil {
		return nil, err
	}
	vars := map[string]string{}
	var k, v string
	_, err = pgx.ForEachRow(rows, []any{&k, &v}, func() error { vars[k] = v; return nil })
	return vars, err
}

func (s *server) updateEnv(ctx context.Context, project string, set map[string]string, unset []string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		for k, v := range set {
			if _, err := tx.Exec(ctx,
				`INSERT INTO env_vars (project, key, value) VALUES ($1, $2, $3)
				 ON CONFLICT (project, key) DO UPDATE SET value = EXCLUDED.value`, project, k, v); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `DELETE FROM env_vars WHERE project = $1 AND key = ANY($2)`, project, unset)
		return err
	})
}

const databaseCols = `databases.name, databases.engine, databases.version, databases.status, databases.credentials,
	databases.container, databases.host_port, databases.error, databases.created_at,
	ARRAY(SELECT att.project FROM attachments att WHERE att.db = databases.name ORDER BY att.project)`

func scanDatabase(row pgx.Row) (Database, error) {
	var d Database
	err := row.Scan(&d.Name, &d.Engine, &d.Version, &d.Status, &d.Credentials, &d.Container, &d.HostPort, &d.Error, &d.CreatedAt, &d.AttachedTo)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errNotFound
	}
	return d, err
}

var errExists = errors.New("already exists")

func (s *server) createDatabase(ctx context.Context, d Database) error {
	tag, err := s.db.Exec(ctx,
		`INSERT INTO databases (name, engine, version, status, credentials) VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT DO NOTHING`, d.Name, d.Engine, d.Version, d.Status, d.Credentials)
	if err == nil && tag.RowsAffected() == 0 {
		err = errExists
	}
	return err
}

func (s *server) getDatabase(ctx context.Context, name string) (Database, error) {
	return scanDatabase(s.db.QueryRow(ctx, `SELECT `+databaseCols+` FROM databases WHERE name = $1`, name))
}

func (s *server) listDatabases(ctx context.Context) ([]Database, error) {
	rows, err := s.db.Query(ctx, `SELECT `+databaseCols+` FROM databases ORDER BY name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Database, error) { return scanDatabase(row) })
}

func (s *server) setDatabaseStatus(ctx context.Context, name, status, errMsg string) error {
	_, err := s.db.Exec(ctx, `UPDATE databases SET status = $2, error = $3 WHERE name = $1`, name, status, errMsg)
	return err
}

func (s *server) setDatabaseContainer(ctx context.Context, name, container string, port int) error {
	_, err := s.db.Exec(ctx, `UPDATE databases SET container = $2, host_port = $3 WHERE name = $1`, name, container, port)
	return err
}

func (s *server) usedDatabasePorts(ctx context.Context) (map[int]bool, error) {
	rows, err := s.db.Query(ctx, `SELECT host_port FROM databases WHERE host_port > 0`)
	if err != nil {
		return nil, err
	}
	ports, err := pgx.CollectRows(rows, pgx.RowTo[int])
	used := make(map[int]bool, len(ports))
	for _, p := range ports {
		used[p] = true
	}
	return used, err
}

func (s *server) deleteDatabase(ctx context.Context, name string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM databases WHERE name = $1`, name)
	return err
}

// attachments returns the databases attached to a project, oldest attachment first.
func (s *server) attachments(ctx context.Context, project string) ([]Attachment, error) {
	rows, err := s.db.Query(ctx,
		`SELECT a.env_prefix, `+databaseCols+` FROM attachments a JOIN databases ON databases.name = a.db
		 WHERE a.project = $1 ORDER BY a.created_at`, project)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Attachment, error) {
		var a Attachment
		d := &a.db
		err := row.Scan(&a.Prefix, &d.Name, &d.Engine, &d.Version, &d.Status, &d.Credentials, &d.Container, &d.HostPort, &d.Error, &d.CreatedAt, &d.AttachedTo)
		a.Database, a.Type, a.Status = d.Name, d.Engine, d.Status
		return a, err
	})
}

func (s *server) insertAttachment(ctx context.Context, project, db, prefix string) error {
	tag, err := s.db.Exec(ctx,
		`INSERT INTO attachments (project, db, env_prefix) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, project, db, prefix)
	if err == nil && tag.RowsAffected() == 0 {
		err = errExists
	}
	return err
}

func (s *server) deleteAttachment(ctx context.Context, project, db string) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM attachments WHERE project = $1 AND db = $2`, project, db)
	if err == nil && tag.RowsAffected() == 0 {
		err = errNotFound
	}
	return err
}

// failInterruptedDatabases marks databases whose provisioning was cut short by an
// API restart as failed and returns their containers.
func (s *server) failInterruptedDatabases(ctx context.Context) ([]string, error) {
	rows, err := s.db.Query(ctx,
		`UPDATE databases SET status = $1, error = 'interrupted: the API restarted while provisioning'
		 WHERE status = $2 RETURNING container`, dbFailed, dbProvisioning)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// failInterrupted marks deploys cut short by an API restart as failed and
// returns the containers they had started.
func (s *server) failInterrupted(ctx context.Context) ([]string, error) {
	rows, err := s.db.Query(ctx,
		`UPDATE deployments SET status = $1, error = 'interrupted: the API restarted mid-deploy', updated_at = now()
		 WHERE status IN ($2, $3, $4) RETURNING container`,
		statusFailed, statusQueued, statusBuilding, statusDeploying)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
