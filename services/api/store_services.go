// Postgres storage of services and the links between them: reading them (with
// their credentials decrypted), creating them with a generated domain, and changing
// their settings and state.

package main

import (
	"context"

	"github.com/jackc/pgx/v5"

	"tarmac/api/engines"
)

// serviceCols are the services columns scanService reads, in its order, from a query
// that names services s.
const serviceCols = `s.id, s.slug, s.type, s.engine, s.version, s.domain, s.start_command, s.pre_deploy,
	s.schedule, s.healthcheck_path, s.replicas, s.backup_schedule, s.backup_retention, s.settings, s.read_replicas, s.status, s.credentials, s.container, s.host_port, s.error, s.created_at,
	s.pitr, s.pitr_since, s.pitr_base_backup_at, COALESCE(s.node_id, ''),
	COALESCE(s.cpu_limit, 0), COALESCE(s.memory_limit_mb, 0), s.failover, COALESCE(s.data_volume, ''),
	s.port, s.min_replicas, s.max_replicas, s.target_cpu, s.target_rps, s.sleep_after_s, s.sleeping`

// vault decrypts credentials as services are read (scanService is used everywhere,
// without the server at hand). It's set once at start-up.
var vault *keyring

// scanService reads a row of serviceCols, then extra, into a Service, decrypting its
// credentials. A missing row is errNotFound; the service's env isn't set.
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
	svc.Error = redactStored(svc.Error) // recorded before errors were made public when written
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

// getService finds env's service named name; errNotFound if there's none.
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

// listServices lists env's services by name.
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

// updateServiceSettings stores the settings set changes; nil fields stay as they are,
// engine settings are merged, and a CPU or memory limit of 0 goes back to the default.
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

// setServiceState records an engine-backed service's status and error.
func (s *server) setServiceState(ctx context.Context, id, status, errMsg string) error {
	errMsg = publicMessage(errMsg)
	_, err := s.db.Exec(ctx, `UPDATE services SET status = $2, error = $3 WHERE id = $1`, id, status, errMsg)
	return err
}

// setServiceContainer records an engine-backed service's container and host port.
func (s *server) setServiceContainer(ctx context.Context, id, container string, port int) error {
	_, err := s.db.Exec(ctx, `UPDATE services SET container = $2, host_port = $3 WHERE id = $1`, id, container, port)
	return err
}

// deleteServiceRow deletes a service's row; the database cascades to what's in it.
func (s *server) deleteServiceRow(ctx context.Context, id string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM services WHERE id = $1`, id)
	return err
}

// usedEnginePorts is the set of host ports engine-backed services hold.
func (s *server) usedEnginePorts(ctx context.Context) (map[int]bool, error) {
	return s.ports(ctx, `SELECT host_port FROM services WHERE host_port > 0`)
}

// usedAppPorts is the set of host ports held by replicas of deploying and live
// deployments.
func (s *server) usedAppPorts(ctx context.Context) (map[int]bool, error) {
	return s.ports(ctx, `SELECT (i->>'host_port')::int FROM deployments d, jsonb_array_elements(d.instances) i
		WHERE d.status IN ('deploying', 'live') AND (i->>'host_port')::int > 0`)
}

// ports runs query, which selects one int column, and returns its values as a set.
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

// links lists the engine-backed services svc links to, oldest link first.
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

// insertLink links a service to an engine-backed target, with its variables prefixed by
// prefix; errExists if they're linked already.
func (s *server) insertLink(ctx context.Context, serviceID, targetID, prefix string) error {
	tag, err := s.db.Exec(ctx,
		`INSERT INTO service_links (service_id, target_id, env_prefix) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
		serviceID, targetID, prefix)
	if err == nil && tag.RowsAffected() == 0 {
		err = errExists
	}
	return err
}

// deleteLink removes a link; errNotFound if there's none.
func (s *server) deleteLink(ctx context.Context, serviceID, targetID string) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM service_links WHERE service_id = $1 AND target_id = $2`, serviceID, targetID)
	if err == nil && tag.RowsAffected() == 0 {
		err = errNotFound
	}
	return err
}
