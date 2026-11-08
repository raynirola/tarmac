// Custom domains on apps, and proof that whoever adds one controls it. A new domain is
// pending until a DNS TXT record _tarmac-challenge.<hostname> holds its token; only then
// is it routed, and so only then does the edge issue it a certificate (the edge's
// issuer signs routed hosts only). The API checks on request (Verify) and every few
// minutes for pending domains, through public resolvers (domains_dns.go). Names under
// the apps domain, the dashboard's and other platform hostnames are reserved. Locally,
// <name>.localhost needs no proof: it only resolves on the visitor's own computer.

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// CustomDomain is a custom hostname on an app. A pending one (not verified) isn't
// served until its TXT record is in place.
type CustomDomain struct {
	Hostname string `json:"hostname"`
	Verified bool   `json:"verified"`
	URL      string `json:"url"`
	HTTPSURL string `json:"https_url"`
	TXTName  string `json:"txt_name,omitempty"`  // pending: the TXT record to add...
	TXTValue string `json:"txt_value,omitempty"` // ...and its value
}

const (
	// challengePrefix starts the name of the TXT record that proves a domain's ownership.
	challengePrefix = "_tarmac-challenge."
	// maxPendingDomains caps an app's unverified domains.
	maxPendingDomains = 20
	// domainCheckEvery is how often pending domains are checked in the background...
	domainCheckEvery = 5 * time.Minute
	// ...for this long after they're added; after that, only on request.
	pendingCheckFor = 7 * 24 * time.Hour
)

// hostnamePattern is what a custom domain looks like: dot-separated DNS labels.
var hostnamePattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// privateTLDs are top-level names that never resolve in public DNS (RFC 6761 and
// friends), so a TXT record can't prove anything about them.
var privateTLDs = map[string]bool{"local": true, "internal": true, "invalid": true, "example": true, "onion": true, "arpa": true, "lan": true, "home": true, "corp": true, "intranet": true, "private": true}

// normalizeHostname lowercases host and drops a trailing dot, or fails if it isn't a
// hostname with at least two labels.
func normalizeHostname(host string) (string, error) {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if len(host) > 253 || !hostnamePattern.MatchString(host) || !strings.Contains(host, ".") {
		return "", badRequestf("%q isn't a hostname like www.example.com", host)
	}
	if tld := host[strings.LastIndexByte(host, '.')+1:]; strings.Trim(tld, "0123456789") == "" {
		return "", badRequestf("%q isn't a hostname like www.example.com", host) // an IP address
	}
	return host, nil
}

// under reports whether host is name or a subdomain of it.
func under(host, name string) bool {
	return name != "" && (host == name || strings.HasSuffix(host, "."+name))
}

// domainPolicy decides which hostnames may be added as custom domains.
type domainPolicy struct {
	appsDomain string   // generated domains are <label>.<appsDomain>
	reserved   []string // platform hostnames, each with every name under it
}

// localDev reports whether this is a local setup, where apps are served on *.localhost
// (this computer) or under a .local name (the local network, e.g. tarmac.local).
func (p domainPolicy) localDev() bool {
	return under(p.appsDomain, "localhost") || under(p.appsDomain, "local")
}

// check refuses reserved and private names. local is true for a <name>.localhost or
// <name>.local name in a local setup, which needs no proof of ownership (the edge
// announces .local ones on the network).
func (p domainPolicy) check(host string) (local bool, err error) {
	if tld := host[strings.LastIndexByte(host, '.')+1:]; tld == "localhost" || tld == "local" && p.localDev() {
		if !p.localDev() {
			return false, badRequestf("%s only works on your own computer; use a domain you own", host)
		}
		if strings.Count(host, ".") != 1 {
			return false, badRequestf("use a name like shop.%s, with one part before .%s", tld, tld)
		}
		local = true
	}
	if under(host, p.appsDomain) && !(local && p.appsDomain == "localhost") {
		return false, badRequestf("names under %s are reserved for generated domains", p.appsDomain)
	}
	for _, r := range p.reserved {
		if under(host, r) {
			return false, badRequestf("%s is reserved", host)
		}
	}
	if !local && privateTLDs[host[strings.LastIndexByte(host, '.')+1:]] {
		return false, badRequestf("%s isn't a public hostname; use a domain you own", host)
	}
	return local, nil
}

// platformHosts are the platform's own hostnames: DASHBOARD_HOSTS, the hosts of the
// dashboard, API and registry URLs, and RESERVED_HOSTNAMES. Names without a dot
// (localhost) and IP addresses are left out; custom domains can't be those anyway.
func platformHosts(dashboardURL string) []string {
	var hosts []string
	add := func(h string) {
		h = strings.ToLower(strings.TrimSuffix(h, "."))
		if strings.Contains(h, ".") && net.ParseIP(h) == nil {
			hosts = append(hosts, h)
		}
	}
	for h := range dashboardHosts {
		add(h)
	}
	for h := range parseHosts(os.Getenv("RESERVED_HOSTNAMES")) {
		add(h)
	}
	for _, raw := range []string{dashboardURL, os.Getenv("TARMAC_API_URL"), "//" + os.Getenv("REGISTRY_URL")} {
		if u, err := url.Parse(raw); err == nil {
			add(u.Hostname())
		}
	}
	return hosts
}

// domainPolicy is this server's policy for custom domains.
func (s *server) domainPolicy() domainPolicy {
	return domainPolicy{appsDomain: s.appsDomain, reserved: platformHosts(s.dashboardURL)}
}

// challengeName is the TXT record that proves control of host.
func challengeName(host string) string { return challengePrefix + host }

// newVerificationToken is a random value for a domain's TXT record.
func newVerificationToken() string {
	b := make([]byte, 16)
	rand.Read(b)
	return "tarmac-" + hex.EncodeToString(b)
}

// txtHasToken reports whether one of the TXT records is token.
func txtHasToken(records []string, token string) bool {
	for _, r := range records {
		if token != "" && strings.TrimSpace(strings.Trim(strings.TrimSpace(r), `"`)) == token {
			return true
		}
	}
	return false
}

// domainView describes a custom domain; a pending one comes with its TXT record.
func domainView(host, token string, verified bool) CustomDomain {
	d := CustomDomain{Hostname: host, Verified: verified, URL: "http://" + host, HTTPSURL: "https://" + host}
	if !verified {
		d.TXTName, d.TXTValue = challengeName(host), token
	}
	return d
}

// customDomains lists a service's verified custom hostnames, sorted: the ones it's served on.
func (s *server) customDomains(ctx context.Context, serviceID string) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT hostname FROM domains WHERE service_id = $1 AND verified_at IS NOT NULL ORDER BY hostname`, serviceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// pendingDomains lists a service's custom domains waiting for their TXT record, sorted.
func (s *server) pendingDomains(ctx context.Context, serviceID string) ([]CustomDomain, error) {
	rows, err := s.db.Query(ctx, `SELECT hostname, verification_token FROM domains WHERE service_id = $1 AND verified_at IS NULL ORDER BY hostname`, serviceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (CustomDomain, error) {
		var host, token string
		err := row.Scan(&host, &token)
		return domainView(host, token, false), err
	})
}

// checkHostname validates a custom domain for svc and reports whether it's a local
// name that needs no proof. A local name can't be an app's generated domain, and no
// name can sit under another workspace's verified domain (it could set its cookies).
func (s *server) checkHostname(ctx context.Context, svc Service, raw string) (host string, local bool, err error) {
	if host, err = normalizeHostname(raw); err != nil {
		return "", false, err
	}
	if local, err = s.domainPolicy().check(host); err != nil {
		return "", false, err
	}
	var taken bool
	if local && s.appsDomain == "localhost" {
		err = s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM services WHERE domain = $1)`, strings.TrimSuffix(host, ".localhost")).Scan(&taken)
		if err == nil && taken {
			err = conflictf("%s is already an app's generated domain", host)
		}
		return host, local, err
	}
	err = s.db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM domains d JOIN services s ON s.id = d.service_id
			JOIN environments e ON e.id = s.environment_id JOIN projects p ON p.id = e.project_id
		 WHERE d.verified_at IS NOT NULL AND p.workspace_id <> $2 AND right($1, length(d.hostname) + 1) = '.' || d.hostname)`,
		host, svc.env.project.WorkspaceID).Scan(&taken)
	if err == nil && taken {
		err = conflictf("%s is under a domain another app uses", host)
	}
	return host, local, err
}

// addDomain attaches host to svc: verified and routed right away if local, else pending.
func (s *server) addDomain(ctx context.Context, svc Service, host string, local bool) (CustomDomain, error) {
	var pending int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM domains WHERE service_id = $1 AND verified_at IS NULL`, svc.ID).Scan(&pending); err != nil {
		return CustomDomain{}, err
	}
	if pending >= maxPendingDomains && !local {
		return CustomDomain{}, badRequestf("%s has %d domains waiting for verification; verify or remove some first", svc.Name, pending)
	}
	token := newVerificationToken()
	tag, err := s.db.Exec(ctx,
		`INSERT INTO domains (hostname, service_id, verification_token, verified_at)
		 VALUES ($1, $2, $3, CASE WHEN $4 THEN now() END) ON CONFLICT (hostname, service_id) DO NOTHING`,
		host, svc.ID, token, local)
	if uniqueViolation(err, "domains_verified_key") {
		return CustomDomain{}, conflictf("%s is already in use by another app", host)
	}
	if err == nil && tag.RowsAffected() == 0 {
		err = conflictf("%s is already a domain of %s", host, svc.Name)
	}
	if err != nil {
		return CustomDomain{}, err
	}
	if local {
		err = s.routeDomain(ctx, svc, host)
	}
	return domainView(host, token, local), err
}

// routeDomain points a verified host at svc's live deployment, if it has one.
func (s *server) routeDomain(ctx context.Context, svc Service, host string) error {
	live, err := s.liveDeployment(ctx, svc.ID)
	if err != nil {
		return nil // not live: it's routed on the next deploy
	}
	if _, err := s.routes.Put(ctx, host, routeValue(svc, live)); err != nil {
		slog.Error("adding a route", "host", host, "err", err)
		return errors.New(host + " was added but isn't served yet; redeploy " + svc.Name + " to retry")
	}
	return nil
}

// verifyDomain checks host's TXT record and, if it holds the token, marks the domain
// verified and routes it. A missing record is a 400 saying what to add.
func (s *server) verifyDomain(ctx context.Context, svc Service, host string) (CustomDomain, error) {
	var token string
	var verified bool
	err := s.db.QueryRow(ctx, `SELECT verification_token, verified_at IS NOT NULL FROM domains WHERE hostname = $1 AND service_id = $2`,
		host, svc.ID).Scan(&token, &verified)
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomDomain{}, notFoundf("%s isn't a domain of %s", host, svc.Name)
	}
	if err != nil || verified {
		return domainView(host, token, verified), err
	}
	if _, err := s.domainPolicy().check(host); err != nil { // added before it was reserved
		return CustomDomain{}, err
	}
	if !hasChallenge(ctx, host, token) {
		return CustomDomain{}, badRequestf("no TXT record %s with the value %s yet; new DNS records can take a few minutes to show up",
			challengeName(host), token)
	}
	if err := s.markVerified(ctx, svc, host, token); err != nil {
		return CustomDomain{}, err
	}
	return domainView(host, token, true), nil
}

// markVerified marks svc's claim on host verified, if it's still the claim whose token
// was found, drops other apps' pending claims on it, and routes it. It fails if another
// app already has host verified, or verified it meanwhile, which dropped this claim.
func (s *server) markVerified(ctx context.Context, svc Service, host, token string) error {
	var marked bool
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE domains SET verified_at = now()
			WHERE hostname = $1 AND service_id = $2 AND verification_token = $3 AND verified_at IS NULL`, host, svc.ID, token)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 { // verified already, by a check at the same time, or gone
			var verified bool
			err = tx.QueryRow(ctx, `SELECT verified_at IS NOT NULL FROM domains WHERE hostname = $1 AND service_id = $2`, host, svc.ID).Scan(&verified)
			return claimGone(err, verified, host)
		}
		marked = true
		_, err = tx.Exec(ctx, `DELETE FROM domains WHERE hostname = $1 AND verified_at IS NULL`, host)
		return err
	})
	if uniqueViolation(err, "domains_verified_key") {
		return conflictf("%s is already in use by another app; remove it there first", host)
	}
	if err != nil || !marked {
		return err
	}
	slog.Info("domain verified", "host", host, "service", svc.ID)
	return s.routeDomain(ctx, svc, host)
}

// claimGone is what markVerified reports when its claim wasn't marked, given the
// lookup of the app's claim now (its error, and whether it's verified): nothing if it's
// verified already, a conflict if it's gone (another app verifying the same name drops
// the pending claims on it) or is a newer pending claim, added again since, whose own
// token hasn't been checked.
func claimGone(lookup error, verified bool, host string) error {
	switch {
	case errors.Is(lookup, pgx.ErrNoRows):
		return conflictf("%s was verified by another app first; remove it there to use it here", host)
	case lookup == nil && !verified:
		return conflictf("%s was added again while it was being checked; check it again", host)
	}
	return lookup
}

// runDomainChecks checks pending domains' TXT records every few minutes, and removes
// custom domains that took another app's generated hostname since the last check (a
// local name added as the app was made, say: the checks that refuse it don't lock).
func (s *server) runDomainChecks() {
	for range time.Tick(domainCheckEvery) {
		ctx := context.Background()
		s.checkPendingDomains(ctx)
		if err := s.removeSquattedDomains(ctx); err != nil {
			slog.Error("removing squatted domains", "err", err)
		}
	}
}

// checkPendingDomains verifies the pending domains added in the last week whose TXT
// record is now in place, outside suspended workspaces.
func (s *server) checkPendingDomains(ctx context.Context) {
	type claim struct{ host, serviceID, token string }
	rows, err := s.db.Query(ctx,
		`SELECT d.hostname, d.service_id, d.verification_token FROM domains d JOIN services s ON s.id = d.service_id
		 WHERE d.verified_at IS NULL AND d.created_at > $1 AND `+activeServiceSQL+` ORDER BY d.created_at DESC LIMIT 500`, time.Now().Add(-pendingCheckFor))
	if err != nil {
		slog.Error("listing pending domains", "err", err)
		return
	}
	claims, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (claim, error) {
		var c claim
		return c, row.Scan(&c.host, &c.serviceID, &c.token)
	})
	if err != nil {
		slog.Error("listing pending domains", "err", err)
		return
	}
	policy := s.domainPolicy()
	for _, c := range claims {
		if _, err := policy.check(c.host); err != nil || !hasChallenge(ctx, c.host, c.token) {
			continue
		}
		svc, err := s.serviceByID(ctx, c.serviceID)
		if err == nil {
			err = s.markVerified(ctx, svc, c.host, c.token)
		}
		if err != nil {
			slog.Warn("verifying a domain", "host", c.host, "service", c.serviceID, "err", err)
		}
	}
}

// handleAddDomain adds {"hostname"} to an app. It's pending until verified, except
// <name>.localhost locally, which is routed to the live deployment right away.
func (s *server) handleAddDomain(w http.ResponseWriter, r *http.Request) {
	var req struct{ Hostname string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	ctx := r.Context()
	svc, err := s.pathService(r)
	if err == nil && svc.Type != typeApp {
		err = badRequestf("%s is a %s; only apps serve HTTP on domains", svc.Name, svc.Type)
	}
	var host string
	var local bool
	if err == nil {
		host, local, err = s.checkHostname(ctx, svc, req.Hostname)
	}
	var d CustomDomain
	if err == nil {
		d, err = s.addDomain(ctx, svc, host, local)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

// handleVerifyDomain checks a pending domain's TXT record and, if it's in place,
// starts serving the domain.
func (s *server) handleVerifyDomain(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var d CustomDomain
	if err == nil {
		d, err = s.verifyDomain(r.Context(), svc, pathHostname(r))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// handleRemoveDomain removes a custom hostname from an app, and its route if it was
// verified (a pending one has none; another app may hold the verified one).
func (s *server) handleRemoveDomain(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	svc, err := s.pathService(r)
	host := pathHostname(r)
	var verified bool
	if err == nil {
		err = s.db.QueryRow(ctx, `DELETE FROM domains WHERE hostname = $1 AND service_id = $2 RETURNING verified_at IS NOT NULL`,
			host, svc.ID).Scan(&verified)
		if errors.Is(err, pgx.ErrNoRows) {
			err = notFoundf("%s isn't a domain of %s", host, svc.Name)
		}
	}
	if err == nil && verified {
		if derr := s.routes.Delete(ctx, host); derr != nil {
			slog.Error("removing a route", "host", host, "err", derr)
			err = errors.New(host + " was removed, but may keep being served for a while")
		}
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// pathHostname is the request's {hostname}, lowercased, without a trailing dot.
func pathHostname(r *http.Request) string {
	return strings.ToLower(strings.TrimSuffix(r.PathValue("hostname"), "."))
}
