// Command api is the tarmac control-plane API and dashboard.
//
// # Resources
//
// Resources nest as workspace → project → environment → service → deployment (see
// docs/roadmap.md). An account works in the workspaces it's a member of, with a role in
// each; every request acts in one of them (auth*.go). A project's environments are
// copies of its services (production, qa, previews); a service is an app, worker or
// scheduled job that runs the user's code, or an engine-backed service (a database,
// cache, queue or bucket). Each deploy of an app, worker or job is a deployment; the
// live one serves. The types are in model.go, their storage in store*.go, and the JSON
// API over them in api*.go, variables.go and workspaces.go.
//
// # Where things live
//
//   - Start-up and serving: main.go reads the configuration and starts everything;
//     server_*.go builds the server, runs the background loops and registers the routes
//     (server_routes.go), each wrapped by authentication (auth_middleware.go) and the
//     audit log (audit.go). openapi.go describes the routes as OpenAPI.
//   - The dashboard: dashboard*.go, server-rendered HTML pages and form actions over the
//     same domain functions as the API.
//   - Deploys: deploy*.go and deployments.go take source or an image to a live
//     deployment; build*.go build images (Railpack or a Dockerfile, a BuildKit builder
//     per workspace); github*.go deploys pushes and reports back; failsafe.go resumes
//     deploys a restart interrupted; routes.go points the edge router at live apps.
//   - Running things: runtime*.go is the Runtime interface that starts and inspects
//     containers; engineapi.go speaks the Docker Engine API to each node; nodes*.go and
//     tunnel.go manage the hosts (local, or remote over SSH) and their clusters.
//   - Engine-backed services: engine_*.go provision and configure them through the
//     engines package (one file per engine); postgres_*.go and the other *_admin.go
//     files are engine-specific administration; backups.go, pitr*.go, branch.go,
//     failover.go and upgrades.go protect and move their data.
//   - Encryption at rest: crypto*.go (envelope encryption, a data key per workspace)
//     with the master key local or in a KMS (kms.go).
//   - Live updates and notifications: realtime*.go streams state changes and logs over a
//     WebSocket; notify*.go sends a workspace's events to Slack and webhooks; mail.go
//     sends invitations and password resets.
//   - Demo data: seed*.go is `tarmac-api seed` (just seed), which makes demo accounts in
//     the database and the rest over the running API, from the plan in seed_plan.go.
package main
