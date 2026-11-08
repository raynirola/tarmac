// The seed's plan: the demo accounts, workspaces, projects, environments, engines and
// services `tarmac-api seed` makes (seed.go), and the pure decisions that keep running
// it again from duplicating anything: what exists already, what to change, and what to
// deploy. Nothing here touches the database or the network.

package main

import (
	"maps"
	"slices"
	"strconv"
)

// seedAccount is a demo account: a key naming it in the plan and the credentials file,
// its email and name, and whether it's a platform operator.
type seedAccount struct {
	Key, Email, Name string
	Operator         bool
}

// seedAccounts are the accounts the seed makes. uxtest is the account the UX checks
// sign in with (var/ux-test-account.env), so its credentials are kept when it exists.
var seedAccounts = []seedAccount{
	{Key: "uxtest", Email: "uxtest@tarmac.test", Name: "UX Test", Operator: true},
	{Key: "alice", Email: "alice@tarmac.test", Name: "Alice Chen"},
	{Key: "bob", Email: "bob@tarmac.test", Name: "Bob Martinez"},
}

// The sizes the seed gives what it makes, small enough for a 6-CPU / 12 GiB VM: apps,
// workers and jobs get a quarter core and 256 MB, and apps sleep after ten idle
// minutes; engines get the dashboard's dev preset (enginePresets).
const (
	seedAppCPU      = 0.25
	seedAppMemoryMB = 256
	seedSleepAfter  = 600
	seedVolumeMB    = 1024
)

// workspacePlan is a workspace to make: its owner (an account key), its other members
// with their roles, an optional notification channel, and its projects.
type workspacePlan struct {
	Name     string
	Owner    string
	Members  []memberPlan
	Channel  *channelRequest
	Projects []projectPlan
}

// memberPlan is a member of a workspace, by account key, at a role.
type memberPlan struct {
	Account, Role string
}

// projectPlan is a project: its shared (project-wide) variables, the secret ones among
// them kept hidden once saved, and its environments, the first being its default.
type projectPlan struct {
	Name    string
	Shared  map[string]string
	Secrets map[string]string
	Envs    []envPlan
}

// envPlan is an environment: a lifetime for a preview, whether it ends up protected,
// its environment-wide variables, its engines and its code services.
type envPlan struct {
	Name     string
	TTL      string
	Protect  bool
	Vars     map[string]string
	Engines  []enginePlan
	Services []servicePlan
}

// enginePlan is a database, cache, queue or bucket: read replicas and engine settings
// to give it once it's ready.
type enginePlan struct {
	Name, Engine string
	ReadReplicas int
	Settings     map[string]string
}

// servicePlan is an app, worker or scheduled job built from an example folder
// (examples/<Example>): its start command and schedule, whether it sleeps when idle,
// its own variables, a volume's mount path, a custom domain and an alert.
type servicePlan struct {
	Name, Type, Example string
	Start, Schedule     string
	Sleep               bool
	Vars                map[string]string
	Volume              string
	Domain              string
	Alert               *alertPlan
}

// alertPlan is an alert rule on a service's metric.
type alertPlan struct {
	Metric        string  `json:"metric"`
	Threshold     float64 `json:"threshold"`
	WindowMinutes int     `json:"window_minutes"`
}

// seedPlan is the demo data: three workspaces with different roles, covering every
// engine, every example runtime, a worker and a scheduled job, variables at every level
// with references and a secret, read replicas and pooling, a volume, a custom domain,
// an alert, a notification channel, a preview and a protected environment. secret is
// the value of the one secret variable that's made up per run (only set when new).
func seedPlan(secret string) []workspacePlan {
	return []workspacePlan{
		{
			Name: "Acme", Owner: "uxtest",
			Members: []memberPlan{{Account: "alice", Role: "developer"}},
			Channel: &channelRequest{Name: "ops-alerts", URL: "https://hooks.slack.com/services/T0SEED000/B0SEED000/demo-only-not-a-real-hook",
				Events: []string{"deploy.failed", "alert.firing"}},
			Projects: []projectPlan{acmeStorefront(), acmeBilling(secret), acmeAnalytics()},
		},
		{
			Name: "Globex", Owner: "alice",
			Members:  []memberPlan{{Account: "uxtest", Role: "admin"}},
			Projects: []projectPlan{globexMarketing(), globexPlatform()},
		},
		{
			Name: "Initech", Owner: "bob",
			Members:  []memberPlan{{Account: "uxtest", Role: "viewer"}, {Account: "alice", Role: "developer"}},
			Projects: []projectPlan{initechReports()},
		},
	}
}

// acmeStorefront is Acme's shop: Postgres with a read replica and pooling, a cache and a
// media bucket, the web app (custom domain, alert), an API, an uploads service with a
// volume, a worker and a nightly report; and a staging copy of the web app.
func acmeStorefront() projectPlan {
	return projectPlan{
		Name:   "storefront",
		Shared: map[string]string{"APP_NAME": "Acme Storefront", "LOG_LEVEL": "info", "CURRENCY": "USD"},
		Envs: []envPlan{
			{
				Name: "production",
				Vars: map[string]string{"NODE_ENV": "production", "CACHE_URL": "${{cache.REDIS_URL}}"},
				Engines: []enginePlan{
					{Name: "db", Engine: "postgres", ReadReplicas: 1, Settings: map[string]string{"pooling": "on"}},
					{Name: "cache", Engine: "valkey"},
					{Name: "media", Engine: "seaweedfs"},
				},
				Services: []servicePlan{
					{Name: "web", Type: typeApp, Example: "node-db", Sleep: true, Domain: "acme-shop.local",
						Alert: &alertPlan{Metric: "latency_p95", Threshold: 800, WindowMinutes: 5}},
					{Name: "api", Type: typeApp, Example: "go-hello", Sleep: true,
						Vars: map[string]string{"MEDIA_BUCKET": "${{media.AWS_BUCKET}}", "ORDERS_DB": "${{db.DATABASE_URL}}"}},
					{Name: "uploads", Type: typeApp, Example: "node-files", Sleep: true, Volume: "/data",
						Vars: map[string]string{"DATA_DIR": "/data"}},
					{Name: "order-worker", Type: typeWorker, Example: "node-worker",
						Vars: map[string]string{"WORK_INTERVAL_SECONDS": "10"}},
					{Name: "nightly-report", Type: typeCron, Example: "cron-job", Start: "python main.py", Schedule: "0 3 * * *"},
				},
			},
			{
				Name:     "staging",
				Vars:     map[string]string{"NODE_ENV": "staging"},
				Engines:  []enginePlan{{Name: "db", Engine: "postgres"}},
				Services: []servicePlan{{Name: "web", Type: typeApp, Example: "node-db", Sleep: true}},
			},
		},
	}
}

// acmeBilling is Acme's billing: MySQL and RabbitMQ, a Flask invoices app, a Ruby
// payments app and a mailer worker; its Stripe key is a secret shared variable.
func acmeBilling(secret string) projectPlan {
	return projectPlan{
		Name:    "billing",
		Shared:  map[string]string{"BILLING_CURRENCY": "USD"},
		Secrets: map[string]string{"STRIPE_SECRET_KEY": secret},
		Envs: []envPlan{{
			Name:    "production",
			Engines: []enginePlan{{Name: "ledger", Engine: "mysql"}, {Name: "queue", Engine: "rabbitmq"}},
			Services: []servicePlan{
				{Name: "invoices", Type: typeApp, Example: "python-flask", Sleep: true,
					Vars: map[string]string{"LEDGER_URL": "${{ledger.MYSQL_URL}}"}},
				{Name: "payments", Type: typeApp, Example: "ruby-hello", Sleep: true,
					Vars: map[string]string{"PAYMENTS_QUEUE": "payments"}},
				{Name: "mailer", Type: typeWorker, Example: "node-worker",
					Vars: map[string]string{"QUEUE_URL": "${{queue.AMQP_URL}}"}},
			},
		}},
	}
}

// acmeAnalytics is Acme's analytics: MongoDB and Redis, a FastAPI dashboard, a Rust
// ingest service and an hourly roll-up job.
func acmeAnalytics() projectPlan {
	return projectPlan{
		Name: "analytics",
		Envs: []envPlan{{
			Name:    "production",
			Engines: []enginePlan{{Name: "events", Engine: "mongodb"}, {Name: "sessions", Engine: "redis"}},
			Services: []servicePlan{
				{Name: "dashboard", Type: typeApp, Example: "python-fastapi", Sleep: true,
					Vars: map[string]string{"EVENTS_DB": "${{events.MONGODB_URI}}"}},
				{Name: "ingest", Type: typeApp, Example: "rust-hello", Sleep: true,
					Vars: map[string]string{"SESSIONS_URL": "${{sessions.REDIS_URL}}"}},
				{Name: "rollup", Type: typeCron, Example: "cron-job", Start: "python main.py", Schedule: "15 * * * *"},
			},
		}},
	}
}

// globexMarketing is Globex's website: a static site and a Bun landing page, with a
// week-long preview of the site.
func globexMarketing() projectPlan {
	return projectPlan{
		Name: "marketing-site",
		Envs: []envPlan{
			{Name: "production", Services: []servicePlan{
				{Name: "www", Type: typeApp, Example: "static-site", Sleep: true},
				{Name: "landing", Type: typeApp, Example: "bun-hello", Sleep: true},
			}},
			{Name: "preview", TTL: "168h", Services: []servicePlan{
				{Name: "www", Type: typeApp, Example: "static-site", Sleep: true},
			}},
		},
	}
}

// globexPlatform is Globex's protected production platform: Postgres and services in
// Java, .NET, Elixir and Deno.
func globexPlatform() projectPlan {
	return projectPlan{
		Name:   "platform",
		Shared: map[string]string{"REGION": "us-east"},
		Envs: []envPlan{{
			Name:    "production",
			Protect: true,
			Engines: []enginePlan{{Name: "accounts-db", Engine: "postgres"}},
			Services: []servicePlan{
				{Name: "accounts", Type: typeApp, Example: "java-hello", Sleep: true,
					Vars: map[string]string{"ACCOUNTS_DB": "${{accounts-db.DATABASE_URL}}"}},
				{Name: "gateway", Type: typeApp, Example: "dotnet-hello", Sleep: true},
				{Name: "realtime", Type: typeApp, Example: "elixir-hello", Sleep: true},
				{Name: "edge", Type: typeApp, Example: "deno-hello", Sleep: true},
			},
		}},
	}
}

// initechReports is Initech's TPS reports: PHP, a Dockerfile app and plain Node.
func initechReports() projectPlan {
	return projectPlan{
		Name: "tps-reports",
		Envs: []envPlan{{
			Name: "production",
			Services: []servicePlan{
				{Name: "tps", Type: typeApp, Example: "php-hello", Sleep: true},
				{Name: "legacy", Type: typeApp, Example: "docker-hello", Sleep: true},
				{Name: "cover-sheets", Type: typeApp, Example: "node-hello", Sleep: true},
			},
		}},
	}
}

// findWorkspace finds, among workspaces, the one named name that the caller owns.
func findWorkspace(workspaces []Workspace, name string) (Workspace, bool) {
	for _, w := range workspaces {
		if w.Name == name && w.Role == "owner" {
			return w, true
		}
	}
	return Workspace{}, false
}

// Member changes: invite someone who isn't a member, or change a member's role.
const (
	memberInvite = "invite"
	memberRole   = "role"
)

// memberChange is what makes email a member at role: memberInvite, memberRole, or ""
// when they already are one at that role.
func memberChange(members []Member, email, role string) string {
	for _, m := range members {
		if m.Email == email {
			if m.Role == role {
				return ""
			}
			return memberRole
		}
	}
	return memberInvite
}

// findEnv finds the environment named name in p.
func findEnv(p Project, name string) (Environment, bool) {
	for _, e := range p.Environments {
		if e.Name == name {
			return e, true
		}
	}
	return Environment{}, false
}

// findService finds the service named name in e.
func findService(e Environment, name string) (Service, bool) {
	for _, s := range e.Services {
		if s.Name == name {
			return s, true
		}
	}
	return Service{}, false
}

// variablesToSet are the variables of want that aren't set yet with that value at
// source (project, environment or service) in have. A reference is compared as written
// (Raw). A secret that exists is left alone: its value can't be read back to compare.
func variablesToSet(want map[string]string, have []EnvVar, source string) map[string]string {
	current := map[string]EnvVar{}
	for _, v := range have {
		if v.Source == source {
			current[v.Key] = v
		}
	}
	set := map[string]string{}
	for k, val := range want {
		v, ok := current[k]
		switch {
		case !ok:
			set[k] = val
		case v.Secret:
		case cmpOr(v.Raw, v.Value) != val:
			set[k] = val
		}
	}
	return set
}

// codeSettings is the settings change that gives a code service the seed's size, and
// an app that sleeps its idle timeout; ok is false when it has them already.
func codeSettings(svc Service, p servicePlan) (set serviceSettings, ok bool) {
	if svc.CPULimit != seedAppCPU {
		set.CPULimit, ok = ptr(seedAppCPU), true
	}
	if svc.MemoryLimitMB != seedAppMemoryMB {
		set.MemoryLimitMB, ok = ptr(seedAppMemoryMB), true
	}
	if p.Type == typeApp && p.Sleep && svc.SleepAfter != seedSleepAfter {
		set.SleepAfter, ok = ptr(seedSleepAfter), true
	}
	return set, ok
}

// engineSettings is the settings change that gives an engine its plan's read replicas
// and settings; ok is false when it has them already.
func engineSettings(svc Service, p enginePlan) (set serviceSettings, ok bool) {
	if p.ReadReplicas > 0 && svc.ReadReplicas != p.ReadReplicas {
		set.ReadReplicas, ok = ptr(p.ReadReplicas), true
	}
	for _, k := range slices.Sorted(maps.Keys(p.Settings)) {
		if svc.Settings[k] != p.Settings[k] {
			if set.Settings == nil {
				set.Settings = map[string]string{}
			}
			set.Settings[k], ok = p.Settings[k], true
		}
	}
	return set, ok
}

// deployDecision says whether to deploy a code service now, and why not: never while
// one is live, under way or waiting for approval; again after one failed, was
// cancelled or rejected, or when there's been none.
func deployDecision(svc Service) (deploy bool, why string) {
	switch {
	case svc.Live != nil:
		return false, "live"
	case svc.Latest == nil:
		return true, ""
	case inProgress(svc.Latest.Status):
		return false, svc.Latest.Status
	case svc.Latest.Status == statusAwaiting:
		return false, "awaiting approval"
	}
	return true, ""
}

// engineFailed reports whether e has a service named name that failed.
func engineFailed(e Environment, name string) bool {
	svc, ok := findService(e, name)
	return ok && svc.Status == svcFailed
}

// hasDomain reports whether svc already has host, served or pending.
func hasDomain(svc Service, host string) bool {
	if slices.Contains(svc.Domains, host) {
		return true
	}
	for _, d := range svc.Pending {
		if d.Hostname == host {
			return true
		}
	}
	return false
}

// hasVolume reports whether svc already mounts a volume at path.
func hasVolume(svc Service, path string) bool {
	for _, v := range svc.Volumes {
		if v.Path == path {
			return true
		}
	}
	return false
}

// hasAlert reports whether rules has one on metric.
func hasAlert(rules []AlertRule, metric string) bool {
	for _, r := range rules {
		if r.Metric == metric {
			return true
		}
	}
	return false
}

// enginePresetDev is the size engines start at: the dashboard's dev preset.
func enginePresetDev() enginePreset { return enginePresets["dev"] }

// ptr is a pointer to v, for optional fields.
func ptr[T any](v T) *T { return &v }

// sizeText describes a CPU and memory size for the summary, e.g. "0.25 vCPU / 256 MB".
func sizeText(cpu float64, memoryMB int) string {
	return strconv.FormatFloat(cpu, 'f', -1, 64) + " vCPU / " + strconv.Itoa(memoryMB) + " MB"
}
