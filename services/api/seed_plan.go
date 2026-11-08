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

// privateURL is the address other services in its environment reach service at.
func privateURL(service string) string {
	return "http://${{" + service + ".TARMAC_PRIVATE_HOST}}:${{" + service + ".PORT}}"
}

// s3Vars hands an app the bucket of the storage engine named bucket.
func s3Vars(bucket string) map[string]string {
	vars := map[string]string{}
	for _, k := range []string{"S3_ENDPOINT", "S3_BUCKET", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_DEFAULT_REGION"} {
		vars[k] = "${{" + bucket + "." + k + "}}"
	}
	return vars
}

// acmeStorefront is Acme's shop: Postgres with a read replica and pooling, a cache and a
// media bucket; the shop (custom domain, alert), its API with product images in the
// bucket, a file-sharing app on a volume, the order worker and the nightly sales
// report; and a staging copy of the shop.
func acmeStorefront() projectPlan {
	return projectPlan{
		Name:   "storefront",
		Shared: map[string]string{"STORE_NAME": "Acme Storefront", "CURRENCY": "USD", "LOG_LEVEL": "info"},
		Envs: []envPlan{
			{
				Name: "production",
				Vars: map[string]string{"NODE_ENV": "production", "DATABASE_URL": "${{db.DATABASE_URL}}"},
				Engines: []enginePlan{
					{Name: "db", Engine: "postgres", ReadReplicas: 1, Settings: map[string]string{"pooling": "on"}},
					{Name: "cache", Engine: "valkey"},
					{Name: "media", Engine: "seaweedfs"},
				},
				Services: []servicePlan{
					{Name: "web", Type: typeApp, Example: "shop", Sleep: true, Domain: "acme-shop.local",
						Alert: &alertPlan{Metric: "latency_p95", Threshold: 800, WindowMinutes: 5},
						Vars:  map[string]string{"REDIS_URL": "${{cache.REDIS_URL}}", "API_PUBLIC_URL": "${{api.TARMAC_PUBLIC_URL}}"}},
					{Name: "api", Type: typeApp, Example: "storefront-api", Sleep: true, Vars: s3Vars("media")},
					{Name: "files", Type: typeApp, Example: "file-drop", Sleep: true, Volume: "/data",
						Vars: map[string]string{"DATA_DIR": "/data"}},
					{Name: "order-worker", Type: typeWorker, Example: "order-worker",
						Vars: map[string]string{"POLL_SECONDS": "5"}},
					{Name: "nightly-report", Type: typeCron, Example: "sales-report", Start: "python main.py", Schedule: "0 3 * * *"},
				},
			},
			{
				Name:    "staging",
				Vars:    map[string]string{"NODE_ENV": "staging", "DATABASE_URL": "${{db.DATABASE_URL}}"},
				Engines: []enginePlan{{Name: "db", Engine: "postgres"}, {Name: "cache", Engine: "valkey"}},
				Services: []servicePlan{{Name: "web", Type: typeApp, Example: "shop", Sleep: true,
					Vars: map[string]string{"REDIS_URL": "${{cache.REDIS_URL}}"}}},
			},
		},
	}
}

// acmeBilling is Acme's billing, one flow across three services: invoices in MySQL, a
// payments page that queues payments on RabbitMQ, and the mailer that takes them off
// the queue, marks invoices paid and writes the receipts. The Stripe key is a secret
// shared variable.
func acmeBilling(secret string) projectPlan {
	return projectPlan{
		Name:    "billing",
		Shared:  map[string]string{"CURRENCY": "USD", "PAYMENTS_QUEUE": "payments"},
		Secrets: map[string]string{"STRIPE_SECRET_KEY": secret},
		Envs: []envPlan{{
			Name:    "production",
			Engines: []enginePlan{{Name: "ledger", Engine: "mysql"}, {Name: "queue", Engine: "rabbitmq"}},
			Services: []servicePlan{
				{Name: "invoices", Type: typeApp, Example: "invoices", // payments calls it privately, which doesn't wake an app
					Vars: map[string]string{"DATABASE_URL": "${{ledger.MYSQL_URL}}", "PAYMENTS_PUBLIC_URL": "${{payments.TARMAC_PUBLIC_URL}}"}},
				{Name: "payments", Type: typeApp, Example: "payments", Sleep: true,
					Vars: map[string]string{"AMQP_URL": "${{queue.AMQP_URL}}", "INVOICES_URL": privateURL("invoices")}},
				{Name: "mailer", Type: typeWorker, Example: "billing-mailer",
					Vars: map[string]string{"AMQP_URL": "${{queue.AMQP_URL}}", "DATABASE_URL": "${{ledger.MYSQL_URL}}"}},
			},
		}},
	}
}

// acmeAnalytics is Acme's web analytics: the collector on Redis, an hourly roll-up into
// MongoDB, and the dashboard.
func acmeAnalytics() projectPlan {
	return projectPlan{
		Name: "analytics",
		Envs: []envPlan{{
			Name:    "production",
			Vars:    map[string]string{"REDIS_URL": "${{sessions.REDIS_URL}}", "MONGODB_URI": "${{events.MONGODB_URI}}"},
			Engines: []enginePlan{{Name: "events", Engine: "mongodb"}, {Name: "sessions", Engine: "redis"}},
			Services: []servicePlan{
				{Name: "ingest", Type: typeApp, Example: "ingest", Sleep: true},
				{Name: "dashboard", Type: typeApp, Example: "analytics-dashboard", Sleep: true,
					Vars: map[string]string{"INGEST_PUBLIC_URL": "${{ingest.TARMAC_PUBLIC_URL}}"}},
				{Name: "rollup", Type: typeCron, Example: "analytics-rollup", Start: "python main.py", Schedule: "15 * * * *"},
			},
		}},
	}
}

// globexMarketing is Globex's website: the static marketing site and the waitlist (on a
// volume), with a week-long preview of the site.
func globexMarketing() projectPlan {
	return projectPlan{
		Name: "marketing-site",
		Envs: []envPlan{
			{Name: "production", Services: []servicePlan{
				{Name: "www", Type: typeApp, Example: "marketing-site", Sleep: true,
					Vars: map[string]string{"WAITLIST_URL": "${{waitlist.TARMAC_PUBLIC_URL}}"}},
				{Name: "waitlist", Type: typeApp, Example: "waitlist", Sleep: true, Volume: "/data",
					Vars: map[string]string{"DATA_DIR": "/data"}},
			}},
			{Name: "preview", TTL: "168h", Services: []servicePlan{
				{Name: "www", Type: typeApp, Example: "marketing-site", Sleep: true},
			}},
		},
	}
}

// globexPlatform is Globex's protected production platform: the accounts service on
// Postgres, a chat, a link shortener on a volume, and a status page watching them over
// the private network (so none of them sleeps: only the edge wakes an app).
func globexPlatform() projectPlan {
	monitor := "Accounts=" + privateURL("accounts") + "/healthz,Chat=" + privateURL("chat") + "/healthz,Links=" + privateURL("links") + "/healthz"
	return projectPlan{
		Name:   "platform",
		Shared: map[string]string{"REGION": "us-east"},
		Envs: []envPlan{{
			Name:    "production",
			Protect: true,
			Engines: []enginePlan{{Name: "accounts-db", Engine: "postgres"}},
			Services: []servicePlan{
				{Name: "accounts", Type: typeApp, Example: "accounts",
					Vars: map[string]string{"DATABASE_URL": "${{accounts-db.DATABASE_URL}}"}},
				{Name: "chat", Type: typeApp, Example: "chat"},
				{Name: "links", Type: typeApp, Example: "link-shortener", Volume: "/data",
					Vars: map[string]string{"DATA_DIR": "/data"}},
				{Name: "status", Type: typeApp, Example: "status-page", Volume: "/data",
					Vars: map[string]string{"MONITOR_URLS": monitor, "CHECK_SECONDS": "30", "DATA_DIR": "/data"}},
			},
		}},
	}
}

// initechReports is Initech's TPS reports on Postgres, their cover sheets, and the
// intranet (its own Dockerfile, SQLite on a volume).
func initechReports() projectPlan {
	return projectPlan{
		Name: "tps-reports",
		Envs: []envPlan{{
			Name:    "production",
			Vars:    map[string]string{"DATABASE_URL": "${{reports-db.DATABASE_URL}}"},
			Engines: []enginePlan{{Name: "reports-db", Engine: "postgres"}},
			Services: []servicePlan{
				{Name: "tps", Type: typeApp, Example: "tps-reports", Sleep: true,
					Vars: map[string]string{"COVER_SHEETS_PUBLIC_URL": "${{cover-sheets.TARMAC_PUBLIC_URL}}"}},
				{Name: "cover-sheets", Type: typeApp, Example: "cover-sheets", Sleep: true,
					Vars: map[string]string{"TPS_REPORTS_PUBLIC_URL": "${{tps.TARMAC_PUBLIC_URL}}"}},
				{Name: "intranet", Type: typeApp, Example: "intranet", Sleep: true, Volume: "/data",
					Vars: map[string]string{"DATA_DIR": "/data"}},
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
// one is under way or waiting for approval, nor while one is live unless redeploying;
// again after one failed, was cancelled or rejected, or when there's been none.
func deployDecision(svc Service, redeploy bool) (deploy bool, why string) {
	switch {
	case svc.Latest != nil && inProgress(svc.Latest.Status):
		return false, svc.Latest.Status
	case svc.Latest != nil && svc.Latest.Status == statusAwaiting:
		return false, "awaiting approval"
	case svc.Live != nil && !redeploy:
		return false, "live"
	}
	return true, ""
}

// unplannedServices are the names of e's apps, workers and jobs that ep doesn't have.
func unplannedServices(e Environment, ep envPlan) []string {
	var out []string
	for _, svc := range e.Services {
		if svc.engineBacked() || slices.ContainsFunc(ep.Services, func(sp servicePlan) bool { return sp.Name == svc.Name }) {
			continue
		}
		out = append(out, svc.Name)
	}
	return out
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
