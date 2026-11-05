package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"tarmac/api/engines"
)

var (
	errNotFound = errors.New("not found")
	errExists   = errors.New("already exists")
)

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	return err
}

func uniqueViolation(err error, constraint string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == constraint
}

// --- projects and environments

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

func (s *server) deleteProjectRow(ctx context.Context, id string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM projects WHERE id = $1`, id)
	return err
}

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

const envCols = `id, slug, is_default, protected, expires_at, created_at, cluster`

// The default environment first, then oldest first.
const envOrder = `ORDER BY is_default DESC, created_at`

func (s *server) getEnvironment(ctx context.Context, p Project, name string) (Environment, error) {
	e := Environment{project: p}
	err := s.db.QueryRow(ctx, `SELECT `+envCols+` FROM environments WHERE project_id = $1 AND slug = $2`,
		p.ID, name).Scan(&e.ID, &e.Name, &e.IsDefault, &e.Protected, &e.ExpiresAt, &e.CreatedAt, &e.Cluster)
	return e, notFound(err)
}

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

func (s *server) renameProject(ctx context.Context, id, name string) error {
	_, err := s.db.Exec(ctx, `UPDATE projects SET slug = $2 WHERE id = $1`, id, name)
	if uniqueViolation(err, "projects_workspace_id_slug_key") {
		err = errExists
	}
	return err
}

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

func (s *server) deleteEnvironmentRow(ctx context.Context, id string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM environments WHERE id = $1`, id)
	return err
}

// --- services

const serviceCols = `s.id, s.slug, s.type, s.engine, s.version, s.domain, s.start_command, s.pre_deploy,
	s.schedule, s.healthcheck_path, s.replicas, s.backup_schedule, s.backup_retention, s.settings, s.read_replicas, s.status, s.credentials, s.container, s.host_port, s.error, s.created_at,
	s.pitr, s.pitr_since, s.pitr_base_backup_at, COALESCE(s.node_id, ''),
	COALESCE(s.cpu_limit, 0), COALESCE(s.memory_limit_mb, 0), s.failover, COALESCE(s.data_volume, ''),
	s.port, s.min_replicas, s.max_replicas, s.target_cpu, s.target_rps, s.sleep_after_s, s.sleeping`

// vault decrypts credentials as services are read (scanService is used everywhere,
// without the server at hand). It's set once at start-up.
var vault *keyring

func scanService(row pgx.Row, extra ...any) (Service, error) {
	var svc Service
	var domain *string
	var creds []byte
	err := row.Scan(append([]any{&svc.ID, &svc.Name, &svc.Type, &svc.Engine, &svc.Version, &domain, &svc.StartCommand,
		&svc.PreDeploy, &svc.Schedule, &svc.HealthcheckPath, &svc.Replicas, &svc.BackupSchedule, &svc.BackupRetention, &svc.SettingOverrides, &svc.ReadReplicas, &svc.Status, &creds, &svc.Container, &svc.HostPort, &svc.Error, &svc.CreatedAt,
		&svc.PITR, &svc.PITRSince, &svc.PITRBaseBackupAt, &svc.NodeID,
		&svc.CPULimit, &svc.MemoryLimitMB, &svc.Failover, &svc.DataVolume,
		&svc.Port, &svc.MinReplicas, &svc.MaxReplicas, &svc.TargetCPU, &svc.TargetRPS, &svc.SleepAfter, &svc.Sleeping}, extra...)...)
	if err != nil {
		return svc, notFound(err)
	}
	if domain != nil {
		svc.Domain = *domain
	}
	svc.Credentials = engines.Credentials{}
	if len(creds) > 2 { // more than {}
		ctx := context.Background()
		ws, err := vault.workspaceOf(ctx, scopeService, svc.ID)
		if err == nil {
			err = vault.openJSON(ctx, ws, kindCredentials, creds, &svc.Credentials)
		}
		if err != nil {
			return svc, err
		}
	}
	return svc, nil
}

// createService inserts svc into env. An app gets a generated domain, made unique if taken.
func (s *server) createService(ctx context.Context, env Environment, svc Service) (Service, error) {
	svc.ID = "svc_" + newID()
	if svc.Credentials == nil {
		svc.Credentials = engines.Credentials{}
	}
	if svc.Replicas == 0 {
		svc.Replicas = 1
	}
	if svc.BackupRetention == 0 {
		svc.BackupRetention = 7
	}
	if svc.SettingOverrides == nil {
		svc.SettingOverrides = map[string]string{}
	}
	creds, err := s.keys.sealJSON(ctx, env.project.WorkspaceID, kindCredentials, svc.Credentials)
	if err != nil {
		return svc, err
	}
	for attempt := 0; ; attempt++ {
		var domain *string
		if svc.Type == typeApp {
			d := domainLabel(env, svc.Name)
			if attempt > 0 {
				d = d + "-" + newID()[:4]
			}
			domain = &d
		}
		tag, err := s.db.Exec(ctx,
			`INSERT INTO services (id, environment_id, slug, type, engine, version, domain, start_command, pre_deploy,
				schedule, healthcheck_path, replicas, backup_schedule, backup_retention, settings, read_replicas, status, credentials)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18) ON CONFLICT (environment_id, slug) DO NOTHING`,
			svc.ID, env.ID, svc.Name, svc.Type, svc.Engine, svc.Version, domain, svc.StartCommand, svc.PreDeploy,
			svc.Schedule, svc.HealthcheckPath, svc.Replicas, svc.BackupSchedule, svc.BackupRetention, svc.SettingOverrides,
			svc.ReadReplicas, svc.Status, creds)
		if uniqueViolation(err, "services_domain_key") && attempt < 3 {
			continue
		}
		if err == nil && tag.RowsAffected() == 0 {
			err = errExists
		}
		if err != nil {
			return svc, err
		}
		return s.getService(ctx, env, svc.Name)
	}
}

// domainLabel is an app's generated hostname label: the service name, plus the project
// unless they match, plus the environment unless it's the project's default.
func domainLabel(env Environment, service string) string {
	label := service
	if service != env.project.Name {
		label += "-" + env.project.Name
	}
	if !env.IsDefault {
		label += "-" + env.Name
	}
	if len(label) > 63 {
		label = label[:56] + "-" + newID()[:6]
	}
	return label
}

// setServiceDomain changes an app's domain label; errExists if another app has it.
func (s *server) setServiceDomain(ctx context.Context, id, domain string) error {
	_, err := s.db.Exec(ctx, `UPDATE services SET domain = $2 WHERE id = $1`, id, domain)
	if uniqueViolation(err, "services_domain_key") {
		err = errExists
	}
	return err
}

func (s *server) getService(ctx context.Context, env Environment, name string) (Service, error) {
	svc, err := scanService(s.db.QueryRow(ctx,
		`SELECT `+serviceCols+` FROM services s WHERE s.environment_id = $1 AND s.slug = $2`, env.ID, name))
	svc.env = env
	return svc, err
}

// serviceByID loads a service with its environment and project.
func (s *server) serviceByID(ctx context.Context, id string) (Service, error) {
	var e Environment
	var p Project
	svc, err := scanService(s.db.QueryRow(ctx,
		`SELECT `+serviceCols+`, e.id, e.slug, e.is_default, e.protected, e.expires_at, e.created_at, e.cluster, p.id, p.slug, p.created_at, p.workspace_id
		 FROM services s JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id
		 WHERE s.id = $1`, id),
		&e.ID, &e.Name, &e.IsDefault, &e.Protected, &e.ExpiresAt, &e.CreatedAt, &e.Cluster, &p.ID, &p.Name, &p.CreatedAt, &p.WorkspaceID)
	e.project = p
	svc.env = e
	if err == nil {
		err = visible(ctx, p.WorkspaceID)
	}
	return svc, err
}

func (s *server) listServices(ctx context.Context, env Environment) ([]Service, error) {
	rows, err := s.db.Query(ctx, `SELECT `+serviceCols+` FROM services s WHERE s.environment_id = $1 ORDER BY s.slug`, env.ID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Service, error) {
		svc, err := scanService(row)
		svc.env = env
		return svc, err
	})
}

// serviceSettings are the user-editable settings of an app, worker or job; nil leaves one as is.
type serviceSettings struct {
	StartCommand    *string           `json:"start_command"`
	PreDeploy       *string           `json:"pre_deploy"`
	Schedule        *string           `json:"schedule"`
	HealthcheckPath *string           `json:"healthcheck_path"`
	Replicas        *int              `json:"replicas"`
	BackupSchedule  *string           `json:"backup_schedule"`  // engine-backed services
	BackupRetention *int              `json:"backup_retention"` // engine-backed services
	Settings        map[string]string `json:"settings"`         // engine settings to change (merged)
	ReadReplicas    *int              `json:"read_replicas"`    // engines that support replicas
	CPULimit        *float64          `json:"cpu_limit"`        // cores; 0 resets to the default
	MemoryLimitMB   *int              `json:"memory_limit_mb"`  // 0 resets to the default
	Failover        *bool             `json:"failover"`         // databases with read replicas
	Port            *int              `json:"port"`             // apps: the port they listen on (0: $PORT, 8080)
	MinReplicas     *int              `json:"min_replicas"`     // autoscaling bounds; max 0 turns it off
	MaxReplicas     *int              `json:"max_replicas"`
	TargetCPU       *int              `json:"target_cpu"`    // % of the CPU limit per replica (0: 70)
	TargetRPS       *int              `json:"target_rps"`    // requests per second per replica (0: not used)
	SleepAfter      *int              `json:"sleep_after_s"` // apps: seconds without requests before sleeping (0: never)
}

func (s *server) updateServiceSettings(ctx context.Context, id string, set serviceSettings) error {
	_, err := s.db.Exec(ctx,
		`UPDATE services SET start_command = COALESCE($2, start_command), pre_deploy = COALESCE($3, pre_deploy),
			schedule = COALESCE($4, schedule), healthcheck_path = COALESCE($5, healthcheck_path),
			replicas = COALESCE($6, replicas), backup_schedule = COALESCE($7, backup_schedule),
			backup_retention = COALESCE($8, backup_retention), settings = settings || COALESCE($9, '{}'::jsonb),
			read_replicas = COALESCE($10, read_replicas),
			cpu_limit = CASE WHEN $11::real IS NULL THEN cpu_limit WHEN $11 = 0 THEN NULL ELSE $11 END,
			memory_limit_mb = CASE WHEN $12::int IS NULL THEN memory_limit_mb WHEN $12 = 0 THEN NULL ELSE $12 END,
			failover = COALESCE($13, failover), port = COALESCE($14, port),
			min_replicas = COALESCE($15, min_replicas), max_replicas = COALESCE($16, max_replicas),
			target_cpu = COALESCE($17, target_cpu), target_rps = COALESCE($18, target_rps),
			sleep_after_s = COALESCE($19, sleep_after_s) WHERE id = $1`,
		id, set.StartCommand, set.PreDeploy, set.Schedule, set.HealthcheckPath, set.Replicas, set.BackupSchedule, set.BackupRetention,
		set.Settings, set.ReadReplicas, set.CPULimit, set.MemoryLimitMB, set.Failover, set.Port,
		set.MinReplicas, set.MaxReplicas, set.TargetCPU, set.TargetRPS, set.SleepAfter)
	return err
}

func (s *server) setServiceState(ctx context.Context, id, status, errMsg string) error {
	_, err := s.db.Exec(ctx, `UPDATE services SET status = $2, error = $3 WHERE id = $1`, id, status, errMsg)
	return err
}

func (s *server) setServiceContainer(ctx context.Context, id, container string, port int) error {
	_, err := s.db.Exec(ctx, `UPDATE services SET container = $2, host_port = $3 WHERE id = $1`, id, container, port)
	return err
}

func (s *server) deleteServiceRow(ctx context.Context, id string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM services WHERE id = $1`, id)
	return err
}

func (s *server) usedEnginePorts(ctx context.Context) (map[int]bool, error) {
	return s.ports(ctx, `SELECT host_port FROM services WHERE host_port > 0`)
}

func (s *server) usedAppPorts(ctx context.Context) (map[int]bool, error) {
	return s.ports(ctx, `SELECT (i->>'host_port')::int FROM deployments d, jsonb_array_elements(d.instances) i
		WHERE d.status IN ('deploying', 'live') AND (i->>'host_port')::int > 0`)
}

func (s *server) ports(ctx context.Context, query string) (map[int]bool, error) {
	rows, err := s.db.Query(ctx, query)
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

// failInterruptedServices marks engine provisioning cut short by an API restart as
// failed and returns the containers it had started.
// interruptedServices finds databases that were starting when the API stopped. Most are
// resumed (starting is repeatable: the container is recreated on the same data); one
// being restored to a point in time can't be, and is failed. It returns the ones to
// resume and the half-started containers to remove.
func (s *server) interruptedServices(ctx context.Context) (resume, containers []string, err error) {
	rows, err := s.db.Query(ctx,
		`UPDATE services SET status = $1, error = 'interrupted while restoring to a point in time: delete it and restore again', restoring = false
		 WHERE status = $2 AND restoring RETURNING container`, svcFailed, svcProvisioning)
	if err != nil {
		return nil, nil, err
	}
	if containers, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return nil, nil, err
	}
	rows, err = s.db.Query(ctx, `SELECT id FROM services WHERE status = $1 AND engine <> ''`, svcProvisioning)
	if err != nil {
		return nil, nil, err
	}
	resume, err = pgx.CollectRows(rows, pgx.RowTo[string])
	for _, id := range resume {
		containers = append(containers, "tarmac-"+id) // engineContainer: recreated when it resumes
	}
	return resume, containers, err
}

// --- links

func (s *server) links(ctx context.Context, svc Service) ([]Link, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+serviceCols+`, l.env_prefix FROM service_links l JOIN services s ON s.id = l.target_id
		 WHERE l.service_id = $1 ORDER BY l.created_at`, svc.ID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Link, error) {
		var prefix string
		t, err := scanService(row, &prefix)
		t.env = svc.env
		return Link{Target: t.Name, Engine: t.Engine, Prefix: prefix, target: t}, err
	})
}

// linkedBy returns the services that link to target.
func (s *server) linkedBy(ctx context.Context, targetID string) ([]Service, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+serviceCols+` FROM service_links l JOIN services s ON s.id = l.service_id WHERE l.target_id = $1 ORDER BY s.slug`, targetID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Service, error) { return scanService(row) })
}

func (s *server) insertLink(ctx context.Context, serviceID, targetID, prefix string) error {
	tag, err := s.db.Exec(ctx,
		`INSERT INTO service_links (service_id, target_id, env_prefix) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
		serviceID, targetID, prefix)
	if err == nil && tag.RowsAffected() == 0 {
		err = errExists
	}
	return err
}

func (s *server) deleteLink(ctx context.Context, serviceID, targetID string) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM service_links WHERE service_id = $1 AND target_id = $2`, serviceID, targetID)
	if err == nil && tag.RowsAffected() == 0 {
		err = errNotFound
	}
	return err
}

// --- variables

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

// --- deployments

const deploymentCols = `d.id, d.service_id, d.status, d.trigger, d.reason, d.rollback_of, d.image, d.config,
	d.container, d.host_port, d.instances, d.source_key, d.promoted_from, d.approved_at, d.error, d.created_at, d.updated_at, s.slug, s.type, s.domain, e.slug, p.slug, p.workspace_id, d.git, d.image_pruned_at IS NOT NULL`

const deploymentFrom = ` FROM deployments d JOIN services s ON s.id = d.service_id
	JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id`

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
	return d, notFound(err)
}

func (s *server) collectDeployments(rows pgx.Rows, err error) ([]Deployment, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Deployment, error) { return s.scanDeployment(row) })
}

func (s *server) createDeployment(ctx context.Context, svc Service, trigger, reason, rollbackOf string) (Deployment, error) {
	id := newID()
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

func (s *server) listDeployments(ctx context.Context, serviceID string, limit int) ([]Deployment, error) {
	return s.collectDeployments(s.db.Query(ctx,
		`SELECT `+deploymentCols+deploymentFrom+` WHERE d.service_id = $1 ORDER BY d.created_at DESC LIMIT $2`, serviceID, limit))
}

func (s *server) liveDeployment(ctx context.Context, serviceID string) (Deployment, error) {
	return s.scanDeployment(s.db.QueryRow(ctx,
		`SELECT `+deploymentCols+deploymentFrom+` WHERE d.service_id = $1 AND d.status = 'live' ORDER BY d.created_at DESC LIMIT 1`, serviceID))
}

func (s *server) setStatus(ctx context.Context, id, status, errMsg string) error {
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

func (s *server) setImage(ctx context.Context, id, image string) error {
	_, err := s.db.Exec(ctx, `UPDATE deployments SET image = $2, updated_at = now() WHERE id = $1`, id, image)
	return err
}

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
