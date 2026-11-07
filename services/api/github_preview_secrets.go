// Removing, once, the secrets that previews of protected environments copied from
// their base before previews stopped copying them (github_preview.go). The variables
// go, and so do their values everywhere a deployment of the preview recorded them: the
// configs that wakes, scale-ups, job runs and rollbacks reuse, and the plans of
// deployments not yet run. A clean-up release then reruns each service that was
// running with them, without waiting for approval, since it only takes something away.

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
// are only marked checked. It runs at start-up; a preview that fails is tried again at
// the next.
func (s *server) dropPreviewSecrets() {
	// Bounded: start-up waits for it, and a preview it can't finish stays unchecked for
	// the next start-up.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := s.db.Exec(ctx, `UPDATE pr_previews x SET secrets_checked = true FROM environments b
		WHERE b.id = x.base_env_id AND NOT b.protected AND NOT x.secrets_checked`); err != nil {
		slog.Error("checking previews for copied secrets", "err", err)
		return
	}
	rows, err := s.db.Query(ctx, `SELECT environment_id, base_env_id FROM pr_previews WHERE NOT secrets_checked`)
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

// dropCopiedSecrets removes from preview environment previewID, and from its services,
// the secret variables that base environment baseID (and its service of the same name)
// has. It starts a clean-up release of each service whose live deployment runs with
// them, then scrubs them from the configs every deployment of the preview recorded; the
// variables go last, so that a failure leaves them to be found again at the next try.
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
	values := slices.Collect(maps.Values(envCopies))
	for i := range pairs {
		if pairs[i].base == nil {
			continue
		}
		if pairs[i].copies, err = s.secretCopies(ctx, scopeService, *pairs[i].base, pairs[i].svc); err != nil {
			return err
		}
		removed += len(pairs[i].copies)
		values = slices.AppendSeq(values, maps.Values(pairs[i].copies))
	}
	if removed == 0 {
		return nil
	}

	var ws, project, env string
	if err := s.db.QueryRow(ctx, `SELECT p.workspace_id, p.slug, e.slug FROM environments e JOIN projects p ON p.id = e.project_id WHERE e.id = $1`,
		previewID).Scan(&ws, &project, &env); err != nil {
		return err
	}
	ctx = withWorkspace(ctx, ws)
	// Releases first: deciding which services need one reads the live configs this
	// scrubs, so a retry after a failure must still find them unscrubbed.
	for _, x := range pairs {
		if err := s.releaseScrubbed(ctx, x.svc, newSecretScrub(envCopies, x.copies, values)); err != nil {
			return err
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
	s.auditSystem(ws, "github.preview_secrets_removed", project+"/"+env, map[string]any{"variables": removed})
	return nil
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
// value is, or holds, one of the removed values. A clean-up release's plan carries it,
// sealed.
type secretScrub struct {
	Keys   []string `json:"keys"`
	Values []string `json:"values"`
}

// newSecretScrub scrubs a service of the environment's copied secrets envCopies, its own
// svcCopies, and every value removed from the preview.
func newSecretScrub(envCopies, svcCopies map[string]string, values []string) secretScrub {
	keys := slices.Concat(slices.Collect(maps.Keys(envCopies)), slices.Collect(maps.Keys(svcCopies)))
	slices.Sort(keys)
	return secretScrub{Keys: slices.Compact(keys), Values: values}
}

// apply takes the scrubbed variables out of cfg, reporting whether it had any.
func (x secretScrub) apply(cfg *DeployConfig) bool {
	changed := false
	for k, v := range cfg.Variables {
		if slices.Contains(x.Keys, k) || slices.ContainsFunc(x.Values, func(secret string) bool {
			return secret != "" && (v == secret || len(secret) >= minScrubbedValue && strings.Contains(v, secret))
		}) {
			delete(cfg.Variables, k)
			changed = true
		}
	}
	return changed
}

// releaseScrubbed starts a clean-up release of service svcID if its live deployment runs
// with anything scrub removes. Without approval, it reruns the live image and config,
// less only that.
func (s *server) releaseScrubbed(ctx context.Context, svcID string, scrub secretScrub) error {
	live, err := s.liveDeployment(ctx, svcID)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !scrub.apply(&live.Config) {
		return nil // what's running doesn't have them
	}
	svc, err := s.serviceByID(ctx, svcID)
	if err != nil || svc.engineBacked() {
		return err
	}
	if err := removeServiceContainers(ctx, svc.ID); err != nil {
		return err // tried again at the next start-up: the preview stays unchecked
	}
	_, err = s.startDeployment(ctx, svc, triggerSecretCleanup, "",
		deployPlan{Scrub: &scrub, Reason: "secret variables of the protected environment it previews were removed"})
	return err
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
// isn't up might still run one, so that's an error, for a retry.
func removeServiceContainers(ctx context.Context, svcID string) error {
	for _, n := range fleet.all() {
		if !n.up.Load() {
			return fmt.Errorf("a node isn't reachable to remove its containers")
		}
		nctx := withNode(ctx, n)
		list, err := runner.List(nctx, "tarmac.service="+svcID, true)
		if err != nil {
			return err
		}
		names := make([]string, 0, len(list))
		for _, in := range list {
			names = append(names, in.Name)
		}
		if len(names) > 0 {
			if err := runner.Remove(nctx, names...); err != nil {
				return err
			}
		}
	}
	return nil
}
