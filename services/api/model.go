// The resource model: projects, environments, services, deployments and their parts
// (links, replicas, volumes, job runs), and the statuses they go through. Their
// storage is in store*.go.

package main

import (
	"fmt"
	"time"

	"tarmac/api/engines"
)

// Service types that run user code. Engine-backed services use their engine's category
// ("database", "cache", ...) as their type.
const (
	typeApp    = "app"    // serves HTTP on $PORT and gets a public URL
	typeWorker = "worker" // runs without HTTP; healthy while it stays up
	typeCron   = "cron"   // runs to completion on a schedule; each execution is a job run
)

// runsCode reports whether a service type runs the user's code: an app, worker or
// scheduled job.
func runsCode(typ string) bool { return typ == typeApp || typ == typeWorker || typ == typeCron }

// Deployment statuses.
const (
	statusQueued     = "queued"
	statusBuilding   = "building"
	statusDeploying  = "deploying"
	statusLive       = "live"
	statusFailed     = "failed"
	statusCancelled  = "cancelled"
	statusSuperseded = "superseded"
	statusAwaiting   = "awaiting_approval" // protected environments: waits for tarmac approve
	statusRejected   = "rejected"
)

// inProgress reports whether a deployment status is one a deploy passes through on its
// way to live or failed.
func inProgress(status string) bool {
	return status == statusQueued || status == statusBuilding || status == statusDeploying
}

// Engine-backed service statuses.
const (
	svcProvisioning = "provisioning"
	svcReady        = "ready"
	svcFailed       = "failed"
	svcNotDeployed  = "not deployed" // apps and workers with no deployment yet
)

// defaultEnvName is the first environment's name when a project is created without one.
const defaultEnvName = "production"

// Project is a workspace's project: its environments, with their services.
type Project struct {
	ID           string        `json:"id"`
	WorkspaceID  string        `json:"-"`
	Name         string        `json:"name"`
	CreatedAt    time.Time     `json:"created_at"`
	Environments []Environment `json:"environments"`
}

// Environment is a user-named copy of a project's services (production, qa, alice-dev...).
// The project's default environment gets the short app domains.
type Environment struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	IsDefault bool       `json:"default"`
	Protected bool       `json:"protected"`            // deployments wait for approval; deletes are refused
	ExpiresAt *time.Time `json:"expires_at,omitempty"` // preview environments are deleted after this
	Cluster   string     `json:"cluster,omitempty"`    // the nodes it runs on (nodes.go); shown to operators only
	CreatedAt time.Time  `json:"created_at"`
	Services  []Service  `json:"services,omitempty"`
	project   Project
}

// Service is an app, worker or scheduled job, or an engine-backed service (a database,
// cache, queue or bucket), in an environment. The fields from Project on are filled
// in by describe, not stored.
type Service struct {
	ID               string              `json:"id"`
	Name             string              `json:"name"`
	Type             string              `json:"type"`
	Engine           string              `json:"engine,omitempty"`
	Version          string              `json:"version,omitempty"`
	StartCommand     string              `json:"start_command,omitempty"`
	PreDeploy        string              `json:"pre_deploy,omitempty"`
	Schedule         string              `json:"schedule,omitempty"`
	Replicas         int                 `json:"replicas,omitempty"`
	BackupSchedule   string              `json:"backup_schedule,omitempty"`
	BackupRetention  int                 `json:"backup_retention,omitempty"`
	ReadReplicas     int                 `json:"read_replicas,omitempty"`
	SettingOverrides map[string]string   `json:"-"` // engine settings changed from their defaults
	HealthcheckPath  string              `json:"healthcheck_path,omitempty"`
	NodeID           string              `json:"-"`                             // the node holding its data (databases, apps with volumes); never shown to users
	PITR             bool                `json:"pitr,omitempty"`                // point-in-time restore: the log is archived continuously
	PITRSince        *time.Time          `json:"pitr_since,omitempty"`          // archiving started
	PITRBaseBackupAt *time.Time          `json:"pitr_base_backup_at,omitempty"` // the latest base backup
	CPULimit         float64             `json:"cpu_limit,omitempty"`           // cores; 0 is the type's default (limits.go)
	MemoryLimitMB    int                 `json:"memory_limit_mb,omitempty"`     // 0 is the type's default
	Failover         bool                `json:"failover,omitempty"`            // promote a read replica when the primary fails
	DataVolume       string              `json:"-"`                             // a database's volume, if not the usual one
	Port             int                 `json:"port,omitempty"`                // apps: the port they listen on; 0 is $PORT (8080)
	MinReplicas      int                 `json:"min_replicas,omitempty"`        // autoscaling (autoscale.go): bounds, on when max > 0
	MaxReplicas      int                 `json:"max_replicas,omitempty"`
	TargetCPU        int                 `json:"target_cpu,omitempty"`    // % of the CPU limit per replica; 0 is 70
	TargetRPS        int                 `json:"target_rps,omitempty"`    // requests/s per replica; 0 doesn't scale on requests
	SleepAfter       int                 `json:"sleep_after_s,omitempty"` // apps: seconds idle before sleeping (sleep.go); 0 never
	Sleeping         bool                `json:"sleeping,omitempty"`      // stopped for being idle; the next request wakes it
	Status           string              `json:"status"`
	Error            string              `json:"error,omitempty"`
	CreatedAt        time.Time           `json:"created_at"`
	Domain           string              `json:"-"` // hostname label; apps only
	Credentials      engines.Credentials `json:"-"`
	Container        string              `json:"-"` // engine-backed services
	HostPort         int                 `json:"-"`

	// Filled in by describe.
	Project     string            `json:"project"`
	Environment string            `json:"environment"`
	URL         string            `json:"url,omitempty"`
	PrivateHost string            `json:"private_host"` // name other services in the environment use
	Live        *Deployment       `json:"live,omitempty"`
	Latest      *Deployment       `json:"latest,omitempty"`
	UsedBy      []string          `json:"used_by,omitempty"`         // engine-backed: services whose variables reference it
	AddedVars   []string          `json:"added_variables,omitempty"` // engine-backed, when created: added to its environment
	KeptVars    []string          `json:"kept_variables,omitempty"`  // ...and those it already had, left alone
	ConnURL     string            `json:"connection_url,omitempty"`  // engine-backed, from this machine; single reads only
	Volumes     []Volume          `json:"volumes,omitempty"`
	Domains     []string          `json:"domains,omitempty"`      // custom hostnames it's served on (verified)
	NextRun     *time.Time        `json:"next_run,omitempty"`     // scheduled jobs
	Runtime     string            `json:"runtime,omitempty"`      // what its build runs: node, next, python, laravel... (icons.go)
	Settings    map[string]string `json:"settings,omitempty"`     // engine settings in effect
	SettingDefs []engines.Setting `json:"setting_defs,omitempty"` // what each engine setting is
	Repo        *RepoLink         `json:"github,omitempty"`       // deploys on pushes to this repository
	RunsOn      []string          `json:"-"`                      // the nodes its containers are on; never shown to users

	// Custom hostnames waiting for their TXT record (domains.go). Filled in by describe.
	Pending []CustomDomain `json:"pending_domains,omitempty"`

	env Environment
}

// engineBacked reports whether the service is run by an engine (a database, cache,
// queue or bucket) rather than from the user's code.
func (s Service) engineBacked() bool { return s.Engine != "" }

// listenPort is the port an app's containers listen on.
func (s Service) listenPort() int { return cmpOr(s.Port, appPort) }

// DeployConfig is the configuration a deployment ran with. Rolling back restores it.
type DeployConfig struct {
	Variables    map[string]string `json:"variables"`
	StartCommand string            `json:"start_command,omitempty"`
	PreDeploy    string            `json:"pre_deploy,omitempty"`
}

// Deployment is one deploy of an app, worker or job: what it runs, with what config,
// and how far it got. Its service's names come with it.
type Deployment struct {
	ID           string       `json:"id"`
	ServiceID    string       `json:"service_id"`
	Status       string       `json:"status"`
	Trigger      string       `json:"trigger"` // upload, redeploy, rollback, config
	Reason       string       `json:"reason,omitempty"`
	RollbackOf   string       `json:"rollback_of,omitempty"`
	Image        string       `json:"image,omitempty"`
	Config       DeployConfig `json:"-"`
	ConfigVars   []string     `json:"config_variables"` // names only; values stay server-side
	StartCmd     string       `json:"start_command,omitempty"`
	PreDeploy    string       `json:"pre_deploy,omitempty"`
	Container    string       `json:"-"` // first replica's
	HostPort     int          `json:"-"`
	Instances    []Instance   `json:"-"`
	SourceKey    string       `json:"-"`
	HasSource    bool         `json:"has_source"` // can be rebuilt or promoted
	PromotedFrom string       `json:"promoted_from,omitempty"`
	ApprovedAt   *time.Time   `json:"approved_at,omitempty"`
	WorkspaceID  string       `json:"-"`
	Git          *GitCommit   `json:"git,omitempty"`          // deployments from GitHub
	ImagePruned  bool         `json:"image_pruned,omitempty"` // its image was cleaned up: no rollback to it
	Error        string       `json:"error,omitempty"`
	CreatedAt    time.Time    `json:"created_at"`
	UpdatedAt    time.Time    `json:"updated_at"`
	Project      string       `json:"project"`
	Environment  string       `json:"environment"`
	Service      string       `json:"service"`
	ServiceType  string       `json:"service_type"`
	URL          string       `json:"url,omitempty"`
}

// Instance is one replica of a deployment.
type Instance struct {
	Container string `json:"container"`
	HostPort  int    `json:"host_port,omitempty"` // apps only
	Node      string `json:"node,omitempty"`      // where it runs; empty is the local host
}

// EnvVar is one variable a service gets, and where it came from.
type EnvVar struct {
	Key     string `json:"key"`
	Value   string `json:"value"`
	Source  string `json:"source"`            // project, environment, service, link:<service> or platform
	Raw     string `json:"raw,omitempty"`     // the value as set, when it contains ${{...}} references
	Problem string `json:"problem,omitempty"` // a reference that couldn't be resolved
	Secret  bool   `json:"secret,omitempty"`  // hidden: Value and Raw are left out where it's shown
}

// Volume is a persistent directory mounted into every container of a service.
type Volume struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	SizeMB    int       `json:"size_mb"` // a soft limit: usage is measured and warned about
	CreatedAt time.Time `json:"created_at"`
	// UsedBytes is its last measured usage; -1 when it hasn't been measured (or never
	// mounted yet, so Docker hasn't created it).
	UsedBytes int64  `json:"used_bytes"`
	Service   string `json:"service,omitempty"` // in an environment's list
}

// UsedPct is usage as a share of the size limit, for a meter; -1 when unmeasured.
func (v Volume) UsedPct() float64 {
	if v.UsedBytes < 0 || v.SizeMB <= 0 {
		return -1
	}
	return min(100, float64(v.UsedBytes)*100/(float64(v.SizeMB)*1e6))
}

// Size is the limit as people say it: 512 MB, 5 GB.
func (v Volume) Size() string {
	if v.SizeMB >= 1000 && v.SizeMB%1000 == 0 {
		return fmt.Sprintf("%d GB", v.SizeMB/1000)
	}
	if v.SizeMB >= 1000 {
		return fmt.Sprintf("%.1f GB", float64(v.SizeMB)/1000)
	}
	return fmt.Sprintf("%d MB", v.SizeMB)
}

// volumeName is a volume's Docker name, from its ID, which never changes.
func volumeName(v Volume) string { return "tarmac-" + v.ID }

// Job run statuses.
const (
	runRunning   = "running"
	runSucceeded = "succeeded"
	runFailed    = "failed"
)

// Run is one execution of a scheduled job.
type Run struct {
	ID           string     `json:"id"`
	ServiceID    string     `json:"service_id"`
	DeploymentID string     `json:"deployment_id"`
	Trigger      string     `json:"trigger"` // schedule, manual
	Status       string     `json:"status"`
	ExitCode     *int       `json:"exit_code,omitempty"`
	Error        string     `json:"error,omitempty"`
	StartedAt    time.Time  `json:"started_at"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	Service      string     `json:"service"`
	Project      string     `json:"project"`
	Environment  string     `json:"environment"`
	WorkspaceID  string     `json:"-"`
}
