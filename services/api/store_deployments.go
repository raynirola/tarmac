// Postgres storage of deployments: reading them (with their config decrypted), and
// recording their progress, image, config and replicas.

package main

import (
	"context"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
)

// deploymentCols are the columns scanDeployment reads, in its order, from
// deploymentFrom.
const deploymentCols = `d.id, d.service_id, d.status, d.trigger, d.reason, d.rollback_of, d.image, d.config,
	d.container, d.host_port, d.instances, d.source_key, d.promoted_from, d.approved_at, d.error, d.created_at, d.updated_at, s.slug, s.type, s.domain, e.slug, p.slug, p.workspace_id, d.git, d.image_pruned_at IS NOT NULL`

// deploymentFrom joins a deployment d to its service s, environment e and project p.
const deploymentFrom = ` FROM deployments d JOIN services s ON s.id = d.service_id
	JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id`

// scanDeployment reads a row of deploymentCols into a Deployment, decrypting its config.
// A missing row is errNotFound.
func (s *server) scanDeployment(row pgx.Row) (Deployment, error) {
	var d Deployment
	var domain *string
	var config []byte
	err := row.Scan(&d.ID, &d.ServiceID, &d.Status, &d.Trigger, &d.Reason, &d.RollbackOf, &d.Image, &config,
		&d.Container, &d.HostPort, &d.Instances, &d.SourceKey, &d.PromotedFrom, &d.ApprovedAt, &d.Error, &d.CreatedAt, &d.UpdatedAt, &d.Service, &d.ServiceType, &domain, &d.Environment, &d.Project, &d.WorkspaceID, &d.Git, &d.ImagePruned)
	if err != nil {
		return d, notFound(err)
	}
	if domain != nil {
		d.URL = s.appURL(*domain)
	}
	if err := s.keys.openJSON(context.Background(), d.WorkspaceID, kindConfig, config, &d.Config); err != nil {
		return d, err
	}
	d.ConfigVars = slices.Sorted(maps.Keys(d.Config.Variables))
	d.HasSource = d.SourceKey != ""
	d.StartCmd, d.PreDeploy = d.Config.StartCommand, d.Config.PreDeploy
	d.Error = redactStored(d.Error) // recorded before errors were made public when written
	return d, notFound(err)
}

// collectDeployments scans every row of a query of deploymentCols; a failed query's
// err is returned as is.
func (s *server) collectDeployments(rows pgx.Rows, err error) ([]Deployment, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Deployment, error) { return s.scanDeployment(row) })
}

// createDeployment records a queued deployment of svc and returns it.
func (s *server) createDeployment(ctx context.Context, svc Service, trigger, reason, rollbackOf string) (Deployment, error) {
	id := newLogID()
	if _, err := s.db.Exec(ctx,
		`INSERT INTO deployments (id, service_id, status, trigger, reason, rollback_of) VALUES ($1, $2, $3, $4, $5, $6)`,
		id, svc.ID, statusQueued, trigger, reason, rollbackOf); err != nil {
		return Deployment{}, err
	}
	return s.getDeployment(ctx, id)
}

// getDeployment finds a deployment by ID; other workspaces' are not found.
func (s *server) getDeployment(ctx context.Context, id string) (Deployment, error) {
	d, err := s.scanDeployment(s.db.QueryRow(ctx, `SELECT `+deploymentCols+deploymentFrom+` WHERE d.id = $1`, id))
	if err == nil {
		err = visible(ctx, d.WorkspaceID)
	}
	return d, err
}

// listDeployments lists a service's latest deployments, newest first, up to limit.
func (s *server) listDeployments(ctx context.Context, serviceID string, limit int) ([]Deployment, error) {
	return s.collectDeployments(s.db.Query(ctx,
		`SELECT `+deploymentCols+deploymentFrom+` WHERE d.service_id = $1 ORDER BY d.created_at DESC LIMIT $2`, serviceID, limit))
}

// liveDeployment is a service's live deployment; errNotFound if it has none.
func (s *server) liveDeployment(ctx context.Context, serviceID string) (Deployment, error) {
	return s.scanDeployment(s.db.QueryRow(ctx,
		`SELECT `+deploymentCols+deploymentFrom+` WHERE d.service_id = $1 AND d.status = 'live' ORDER BY d.created_at DESC LIMIT 1`, serviceID))
}

// setStatus records a deployment's status and error.
func (s *server) setStatus(ctx context.Context, id, status, errMsg string) error {
	errMsg = publicMessage(errMsg)
	_, err := s.db.Exec(ctx, `UPDATE deployments SET status = $2, error = $3, updated_at = now() WHERE id = $1`, id, status, errMsg)
	return err
}

// makeLive marks a deployment live and the previous one superseded, atomically, so
// readers never see two live deployments.
func (s *server) makeLive(ctx context.Context, id, previous string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if previous != "" {
			if _, err := tx.Exec(ctx, `UPDATE deployments SET status = 'superseded', updated_at = now() WHERE id = $1`, previous); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE deployments SET status = 'live', error = '', updated_at = now() WHERE id = $1`, id)
		return err
	})
}

// setImage records the image a deployment runs.
func (s *server) setImage(ctx context.Context, id, image string) error {
	_, err := s.db.Exec(ctx, `UPDATE deployments SET image = $2, updated_at = now() WHERE id = $1`, id, image)
	return err
}

// setConfig records, encrypted, the configuration deployment d runs with.
func (s *server) setConfig(ctx context.Context, d Deployment, cfg DeployConfig) error {
	sealed, err := s.keys.sealJSON(ctx, d.WorkspaceID, kindConfig, cfg)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `UPDATE deployments SET config = $2, updated_at = now() WHERE id = $1`, d.ID, sealed)
	return err
}

// setInstances records a deployment's replicas; the first is also kept in container/host_port.
func (s *server) setInstances(ctx context.Context, id string, instances []Instance) error {
	first := Instance{}
	if len(instances) > 0 {
		first = instances[0]
	}
	_, err := s.db.Exec(ctx, `UPDATE deployments SET instances = $2, container = $3, host_port = $4, updated_at = now() WHERE id = $1`,
		id, instances, first.Container, first.HostPort)
	return err
}
