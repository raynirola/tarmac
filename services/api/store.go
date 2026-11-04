package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// schema is applied on every start; it must stay idempotent until we adopt a migration tool.
const schema = `
CREATE TABLE IF NOT EXISTS projects (
	name       text PRIMARY KEY,
	created_at timestamptz NOT NULL DEFAULT now()
);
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
	CreatedAt   time.Time    `json:"created_at"`
	Live        *Deployment  `json:"live,omitempty"`
	Deployments []Deployment `json:"deployments"` // newest first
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

func (s *server) createDeployment(ctx context.Context, project, id string) (Deployment, error) {
	if _, err := s.db.Exec(ctx, `INSERT INTO projects (name) VALUES ($1) ON CONFLICT DO NOTHING`, project); err != nil {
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
	err := s.db.QueryRow(ctx, `SELECT created_at FROM projects WHERE name = $1`, name).Scan(&p.CreatedAt)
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
	return p, nil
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
