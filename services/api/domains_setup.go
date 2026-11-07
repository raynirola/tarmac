// Custom domains at start-up: which resolvers check TXT challenges, and removing the
// custom domains that take another app's generated hostname. Those were added before
// generated names were reserved, and the 026 migration kept <name>.localhost ones
// verified, so one could be another app's generated domain, or sit under another
// workspace's (and set cookies for it).

package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
)

// domainClaim is a hostname an app holds: a custom domain, or its generated one.
type domainClaim struct {
	host, serviceID, workspaceID string
}

// setupDomains sets the challenge resolvers from DOMAIN_DNS_RESOLVERS and removes
// squatted custom domains, before routes are reconciled (which drops their routes).
// A bad resolver list or a database failure is fatal.
func (s *server) setupDomains(ctx context.Context) {
	lookups, err := challengeLookupsFor(env("DOMAIN_DNS_RESOLVERS", defaultChallengeResolvers))
	if err != nil {
		fatal("DOMAIN_DNS_RESOLVERS", err)
	}
	challengeLookups = lookups
	if err := s.removeSquattedDomains(ctx); err != nil {
		fatal("remove squatted domains", err)
	}
}

// removeSquattedDomains deletes the custom domains squatted lists, and the route of
// each one that was verified. It runs at start-up and with every domain check.
func (s *server) removeSquattedDomains(ctx context.Context) error {
	owner := ` JOIN services s ON s.id = x.service_id JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id`
	custom, err := s.domainClaims(ctx, `SELECT x.hostname, x.service_id, p.workspace_id FROM domains x`+owner)
	if err != nil {
		return err
	}
	generated, err := s.domainClaims(ctx,
		`SELECT x.domain || '.' || $1, x.id, p.workspace_id FROM services x
		 JOIN environments e ON e.id = x.environment_id JOIN projects p ON p.id = e.project_id
		 WHERE x.domain IS NOT NULL AND x.domain <> ''`, s.appsDomain)
	if err != nil {
		return err
	}
	for _, c := range squatted(custom, generated) {
		var verified bool
		err := s.db.QueryRow(ctx, `DELETE FROM domains WHERE hostname = $1 AND service_id = $2 RETURNING verified_at IS NOT NULL`,
			c.host, c.serviceID).Scan(&verified)
		if errors.Is(err, pgx.ErrNoRows) {
			continue // removed meanwhile
		}
		if err != nil {
			return err
		}
		if verified && s.routes != nil {
			if err := s.routes.Delete(ctx, c.host); err != nil {
				slog.Error("removing a squatted domain's route", "host", c.host, "err", err)
			}
		}
		slog.Warn("removed a custom domain that takes another app's generated domain", "host", c.host, "service", c.serviceID)
	}
	return nil
}

// domainClaims runs query, which selects hostname, service ID and workspace ID.
func (s *server) domainClaims(ctx context.Context, query string, args ...any) ([]domainClaim, error) {
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domainClaim, error) {
		var c domainClaim
		return c, row.Scan(&c.host, &c.serviceID, &c.workspaceID)
	})
}

// squatted picks the custom domains that are another app's generated hostname, or sit
// under the generated hostname of an app in another workspace.
func squatted(custom, generated []domainClaim) []domainClaim {
	byHost := make(map[string]domainClaim, len(generated))
	for _, g := range generated {
		byHost[g.host] = g
	}
	var out []domainClaim
	for _, c := range custom {
		if g, ok := byHost[c.host]; ok && g.serviceID != c.serviceID || underOtherWorkspace(c, byHost) {
			out = append(out, c)
		}
	}
	return out
}

// underOtherWorkspace reports whether c's hostname is under the generated hostname of
// an app in another workspace.
func underOtherWorkspace(c domainClaim, generated map[string]domainClaim) bool {
	for h := c.host; ; {
		i := strings.IndexByte(h, '.')
		if i < 0 {
			return false
		}
		h = h[i+1:]
		if g, ok := generated[h]; ok && g.workspaceID != c.workspaceID {
			return true
		}
	}
}
