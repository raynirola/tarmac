// Removing the secrets that previews of protected environments copied from their base:
// once, for previews made before previews stopped copying them (github_preview.go), and
// again whenever an environment becomes protected, for its existing previews. The
// variables go, and so do their values, and those of the project's shared secrets (which
// previews of protected environments don't get either), everywhere a deployment of the
// preview recorded them: the configs that wakes, scale-ups, job runs and rollbacks
// reuse, and the plans of deployments not yet run. A clean-up release then reruns each
// service that was running with them, without waiting for approval, since it only takes
// something away.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// triggerSecretCleanup reruns a preview service's live image with its live config,
// less the secrets it copied from its protected base (dropCopiedSecrets).
const triggerSecretCleanup = "cleanup"

// minScrubbedValue is the shortest removed secret value that's also looked for inside
// other variables' values (where a reference to it resolved): a shorter one would match
// by chance.
const minScrubbedValue = 8

// dropPreviewSecrets removes the secrets that previews of protected environments copied
// from them, for each preview not yet checked. Previews of unprotected environments
// are only marked checked. It runs at start-up, when an environment becomes protected
// (previewsOfProtected), and when a suspended workspace is restored: previews in
// suspended workspaces wait, unchecked, since their clean-up releases couldn't run (and
// restoring doesn't start them before they're checked). A preview that fails is tried
// again at the next start-up.
func (s *server) dropPreviewSecrets() {
	s.previewSweep.Lock()
	defer s.previewSweep.Unlock()
	// Bounded: start-up waits for it, and a preview it can't finish stays unchecked for
	// the next start-up.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := s.db.Exec(ctx, `UPDATE pr_previews x SET secrets_checked = true FROM environments b
		WHERE b.id = x.base_env_id AND NOT b.protected AND NOT x.secrets_checked`); err != nil {
		slog.Error("checking previews for copied secrets", "err", err)
		return
	}
	rows, err := s.db.Query(ctx, `SELECT x.environment_id, x.base_env_id FROM pr_previews x
		JOIN environments e ON e.id = x.environment_id JOIN projects p ON p.id = e.project_id
		JOIN workspaces w ON w.id = p.workspace_id WHERE NOT x.secrets_checked AND w.suspended_at IS NULL`)
	if err != nil {
		slog.Error("checking previews for copied secrets", "err", err)
		return
	}
	type preview struct{ env, base string }
	previews, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (preview, error) {
		var x preview
		return x, r.Scan(&x.env, &x.base)
	})
	if err != nil {
		slog.Error("checking previews for copied secrets", "err", err)
		return
	}
	for _, x := range previews {
		if err := s.dropCopiedSecrets(ctx, x.env, x.base); err != nil {
			slog.Error("removing a protected environment's secrets from its preview", "environment", x.env, "err", err)
			continue
		}
		if _, err := s.db.Exec(ctx, `UPDATE pr_previews SET secrets_checked = true WHERE environment_id = $1`, x.env); err != nil {
			slog.Error("checking previews for copied secrets", "environment", x.env, "err", err)
		}
	}
}

// uncheckedPreviews is the preview environments not yet checked for copied secrets, by
// ID.
func (s *server) uncheckedPreviews(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.Query(ctx, `SELECT environment_id FROM pr_previews WHERE NOT secrets_checked`)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, err
}

// recheckPreviewsSQL has environment $1's previews checked again for copied secrets.
const recheckPreviewsSQL = `UPDATE pr_previews SET secrets_checked = false WHERE base_env_id = $1`

// previewsOfProtected has environment e's previews checked again for copied secrets
// once e is protected: they may hold copies made while it wasn't (dropPreviewSecrets,
// in the background).
func (s *server) previewsOfProtected(ctx context.Context, e Environment) error {
	tag, err := s.db.Exec(ctx, recheckPreviewsSQL, e.ID)
	if err == nil && tag.RowsAffected() > 0 {
		go s.dropPreviewSecrets()
	}
	return err
}

// dropCopiedSecrets removes from preview environment previewID, and from its services,
// the secret variables that base environment baseID (and its service of the same name)
// has, and the values of the project's shared secrets from what its deployments
// recorded. A service loses the environment's copies and its own by name, and every
// copied value in the preview by value, since it may reference another service's
// (${{api.KEY}}). It holds every service's deploy lock throughout, so no deployment resolves
// a config meanwhile: one that ran before is live by then, and gets a clean-up release
// like any other service whose live deployment runs with them. The releases are queued
// first (they wait for the locks, and survive a restart), then the recorded configs are
// scrubbed, and the variables go last, so that a failure leaves them to be found again
// at the next try.
func (s *server) dropCopiedSecrets(ctx context.Context, previewID, baseID string) error {
	envCopies, err := s.secretCopies(ctx, scopeEnvironment, baseID, previewID)
	if err != nil {
		return err
	}
	rows, err := s.db.Query(ctx, `SELECT p.id, b.id FROM services p LEFT JOIN services b ON b.environment_id = $2 AND b.slug = p.slug
		WHERE p.environment_id = $1`, previewID, baseID)
	if err != nil {
		return err
	}
	type pair struct {
		svc    string
		base   *string           // its namesake in the base environment, if any
		copies map[string]string // its own copied secrets' values, by name
	}
	pairs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pair, error) {
		var x pair
		return x, r.Scan(&x.svc, &x.base)
	})
	if err != nil {
		return err
	}
	removed := len(envCopies)
	for i := range pairs {
		if pairs[i].base == nil {
			continue
		}
		if pairs[i].copies, err = s.secretCopies(ctx, scopeService, *pairs[i].base, pairs[i].svc); err != nil {
			return err
		}
		removed += len(pairs[i].copies)
	}
	shared, err := s.sharedSecretValues(ctx, previewID)
	if err != nil {
		return err
	}
	if removed == 0 && len(shared) == 0 {
		return nil
	}
	svcCopies := make([]map[string]string, len(pairs))
	for i, x := range pairs {
		svcCopies[i] = x.copies
	}
	values := previewSecretValues(envCopies, svcCopies, shared)

	var ws, project, env string
	if err := s.db.QueryRow(ctx, `SELECT p.workspace_id, p.slug, e.slug FROM environments e JOIN projects p ON p.id = e.project_id WHERE e.id = $1`,
		previewID).Scan(&ws, &project, &env); err != nil {
		return err
	}
	ctx = withWorkspace(ctx, ws)
	ids := make([]string, len(pairs))
	for i, x := range pairs {
		ids[i] = x.svc
	}
	unlock, err := s.lockServices(ctx, ids)
	if err != nil {
		return err
	}
	defer unlock()
	// Releases first: deciding which services need one reads the live configs this
	// scrubs, so a retry after a failure must still find them unscrubbed.
	released := 0
	for _, x := range pairs {
		started, err := s.releaseScrubbed(ctx, x.svc, newSecretScrub(envCopies, x.copies, values))
		if err != nil {
			return err
		}
		if started {
			released++
		}
	}
	for _, x := range pairs {
		if err := s.scrubDeployments(ctx, x.svc, newSecretScrub(envCopies, x.copies, values)); err != nil {
			return err
		}
	}
	if len(envCopies) > 0 {
		if err := s.updateVariables(ctx, scopeEnvironment, previewID, nil, slices.Collect(maps.Keys(envCopies))); err != nil {
			return err
		}
	}
	for _, x := range pairs {
		if len(x.copies) == 0 {
			continue
		}
		if err := s.updateVariables(ctx, scopeService, x.svc, nil, slices.Collect(maps.Keys(x.copies))); err != nil {
			return err
		}
	}
	if removed > 0 || released > 0 {
		s.auditSystem(ws, "github.preview_secrets_removed", project+"/"+env, map[string]any{"variables": removed, "releases": released})
	}
	return nil
}

// lockServices takes the deploy locks of services ids, in order, and returns what
// releases them all; if ctx ends first, it releases the ones it took.
func (s *server) lockServices(ctx context.Context, ids []string) (unlock func(), err error) {
	var unlocks []func()
	unlock = func() {
		for _, u := range slices.Backward(unlocks) {
			u()
		}
	}
	for _, id := range ids {
		u, err := s.lockService(ctx, id)
		if err != nil {
			unlock()
			return nil, err
		}
		unlocks = append(unlocks, u)
	}
	return unlock, nil
}

// sharedSecretValues is the values of the secret shared variables of preview
// previewID's project, which previews of protected environments don't get.
func (s *server) sharedSecretValues(ctx context.Context, previewID string) ([]string, error) {
	var projectID string
	if err := s.db.QueryRow(ctx, `SELECT project_id FROM environments WHERE id = $1`, previewID).Scan(&projectID); err != nil {
		return nil, err
	}
	secret, err := s.secretVariables(ctx, scopeProject, projectID)
	if err != nil || len(secret) == 0 {
		return nil, err
	}
	vars, err := s.variables(ctx, scopeProject, projectID)
	if err != nil {
		return nil, err
	}
	var values []string
	for k, v := range vars {
		if secret[k] {
			values = append(values, v)
		}
	}
	slices.Sort(values)
	return values, nil
}

// secretCopies is the secret variables of scope previewID that are secret in scope
// baseID too, with their values, by name.
func (s *server) secretCopies(ctx context.Context, scope, baseID, previewID string) (map[string]string, error) {
	base, err := s.secretVariables(ctx, scope, baseID)
	if err != nil {
		return nil, err
	}
	mine, err := s.secretVariables(ctx, scope, previewID)
	if err != nil {
		return nil, err
	}
	keys := copiedSecrets(base, mine)
	if len(keys) == 0 {
		return nil, nil
	}
	vars, err := s.variables(ctx, scope, previewID)
	if err != nil {
		return nil, err
	}
	copies := make(map[string]string, len(keys))
	for _, k := range keys {
		copies[k] = vars[k]
	}
	return copies, nil
}

// copiedSecrets lists, sorted, the secret variables of a preview that its base has as
// secrets too: the ones it copied.
func copiedSecrets(base, preview map[string]bool) []string {
	var keys []string
	for k := range preview {
		if preview[k] && base[k] {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

// secretScrub is what a preview service's recorded deployment configs lose when the
// secrets it copied are removed: the variables of those names, and any variable whose
// value holds one of the removed values at least minScrubbedValue long (where a
// reference to it resolved). A shorter value ("true", "1") would match unrelated
// variables by chance; its own variable goes by name. A clean-up release's plan
// carries it, sealed.
type secretScrub struct {
	Keys   []string `json:"keys"`
	Values []string `json:"values"`
}

// previewSecretValues is every value a preview's services lose: the secrets copied to
// the environment, envCopies, and to each service, svcCopies, and the project's shared
// ones, shared.
func previewSecretValues(envCopies map[string]string, svcCopies []map[string]string, shared []string) []string {
	values := slices.Concat(slices.Collect(maps.Values(envCopies)), shared)
	for _, c := range svcCopies {
		values = slices.AppendSeq(values, maps.Values(c))
	}
	return values
}

// newSecretScrub scrubs a service of the variables named like the environment's copied
// secrets envCopies and its own svcCopies, and of every variable holding one of values:
// all the secrets copied anywhere in the preview, which it could reference
// (${{<service>.KEY}} reaches the other services' too), and the values of the project's
// shared secrets (the names of those, and of other services' copies, aren't its own).
func newSecretScrub(envCopies, svcCopies map[string]string, values []string) secretScrub {
	keys := slices.Concat(slices.Collect(maps.Keys(envCopies)), slices.Collect(maps.Keys(svcCopies)))
	slices.Sort(keys)
	values = slices.Concat(values, slices.Collect(maps.Values(envCopies)), slices.Collect(maps.Values(svcCopies)))
	values = slices.DeleteFunc(values, func(v string) bool { return len(v) < minScrubbedValue })
	slices.Sort(values)
	return secretScrub{Keys: slices.Compact(keys), Values: slices.Compact(values)}
}

// apply takes the scrubbed variables out of cfg, reporting whether it had any.
func (x secretScrub) apply(cfg *DeployConfig) bool {
	changed := false
	for k, v := range cfg.Variables {
		if slices.Contains(x.Keys, k) || slices.ContainsFunc(x.Values, func(secret string) bool {
			return len(secret) >= minScrubbedValue && strings.Contains(v, secret)
		}) {
			delete(cfg.Variables, k)
			changed = true
		}
	}
	return changed
}

// releaseScrubbed starts a clean-up release of service svcID if its live deployment runs
// with anything scrub removes, reporting whether it did. Without approval, it reruns
// the live image and config, less only that. The caller holds the service's deploy
// lock, which the release waits for.
func (s *server) releaseScrubbed(ctx context.Context, svcID string, scrub secretScrub) (bool, error) {
	live, err := s.liveDeployment(ctx, svcID)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !scrub.apply(&live.Config) {
		return false, nil // what's running doesn't have them
	}
	svc, err := s.serviceByID(ctx, svcID)
	if err != nil || svc.engineBacked() {
		return false, err
	}
	if err := removeServiceContainers(ctx, svc.ID); err != nil {
		return false, err // tried again at the next start-up: the preview stays unchecked
	}
	_, err = s.startDeployment(ctx, svc, triggerSecretCleanup, "",
		deployPlan{Scrub: &scrub, Reason: "secret variables of the protected environment it previews were removed"})
	return err == nil, err
}

// scrubDeployments applies scrub to the configs recorded on service svcID's deployments
// and to those in their saved plans (a rollback waiting for approval, say).
func (s *server) scrubDeployments(ctx context.Context, svcID string, scrub secretScrub) error {
	rows, err := s.db.Query(ctx, `SELECT d.id, p.workspace_id, d.config, d.plan FROM deployments d
		JOIN services s ON s.id = d.service_id JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id
		WHERE d.service_id = $1 AND (d.config IS NOT NULL OR d.plan IS NOT NULL)`, svcID)
	if err != nil {
		return err
	}
	type recorded struct {
		id, ws       string
		config, plan []byte
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (recorded, error) {
		var x recorded
		return x, r.Scan(&x.id, &x.ws, &x.config, &x.plan)
	})
	if err != nil {
		return err
	}
	for _, x := range list {
		var cfg DeployConfig
		if err := s.keys.openJSON(ctx, x.ws, kindConfig, x.config, &cfg); err != nil {
			return err
		}
		if scrub.apply(&cfg) {
			if err := s.setConfig(ctx, Deployment{ID: x.id, WorkspaceID: x.ws}, cfg); err != nil {
				return err
			}
		}
		var plan deployPlan
		if err := s.keys.openJSON(ctx, x.ws, kindPlan, x.plan, &plan); err != nil {
			return err
		}
		if plan.Config != nil && scrub.apply(plan.Config) {
			sealed, err := s.keys.sealJSON(ctx, x.ws, kindPlan, plan)
			if err != nil {
				return err
			}
			if _, err := s.db.Exec(ctx, `UPDATE deployments SET plan = $2 WHERE id = $1 AND plan IS NOT NULL`, x.id, sealed); err != nil {
				return err
			}
		}
	}
	return nil
}

// scrubbedLiveConfig is the config a clean-up release runs with: the live deployment's,
// less what scrub removes. Running under the service's deploy lock, it scrubs the
// recorded configs first (again, if dropCopiedSecrets already has), so a deployment
// that was under way and recorded them since loses them too.
func (s *server) scrubbedLiveConfig(ctx context.Context, svc Service, scrub secretScrub) (*DeployConfig, error) {
	if err := s.scrubDeployments(ctx, svc.ID, scrub); err != nil {
		return nil, err
	}
	live, err := s.liveDeployment(ctx, svc.ID)
	if err != nil {
		return nil, fmt.Errorf("finding the live configuration: %w", err)
	}
	cfg := live.Config
	return &cfg, nil
}

// removeServiceContainers removes every container of service svcID, on every node: its
// replicas and any job run, which hold the copied secrets in their environment. Removed,
// not stopped: a failed redeploy resumes stopped ones, and so does waking from sleep,
// while a removed one is recreated from its deployment's (scrubbed) config. A node that
// isn't up might still run one, so that's an error, for a retry, once the others are
// done (onEveryNode).
func removeServiceContainers(ctx context.Context, svcID string) error {
	return onEveryNode(ctx, func(nctx context.Context) error {
		list, err := runner.List(nctx, "tarmac.service="+svcID, true)
		if err != nil || len(list) == 0 {
			return err
		}
		return runner.Remove(nctx, instanceNames(list)...)
	})
}
