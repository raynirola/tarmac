// Looking up custom domains' TXT challenges. Not through the API host's own resolver:
// on a local install anyone on the same network can answer its plain DNS queries, and
// so "prove" any domain. Challenges are looked up through public resolvers over DNS
// over TLS instead (DOMAIN_DNS_RESOLVERS, 1.1.1.1 and 8.8.8.8 by default), whose
// certificates are checked, and every one of them must see the token.

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	// defaultChallengeResolvers are the resolvers used when DOMAIN_DNS_RESOLVERS is unset.
	defaultChallengeResolvers = "1.1.1.1,8.8.8.8"
	// dotPort is the standard DNS-over-TLS port.
	dotPort = "853"
	// challengeTimeout bounds a challenge's lookups, all resolvers together.
	challengeTimeout = 10 * time.Second
)

// txtLookup resolves a name's TXT records.
type txtLookup func(ctx context.Context, name string) ([]string, error)

// challengeLookups are the resolvers that must all see a domain's token, one lookup
// each. setupDomains sets them from DOMAIN_DNS_RESOLVERS; tests replace them.
var challengeLookups = mustChallengeLookups(defaultChallengeResolvers)

// dotResolver is a DNS-over-TLS resolver: where it listens, and the name (or IP
// address) its certificate must be valid for.
type dotResolver struct {
	addr       string // host:port
	serverName string
	rootCAs    *x509.CertPool // the CAs its certificate must chain to; nil for the system's
}

// parseResolvers parses a comma-separated list of host[:port] DNS-over-TLS resolvers;
// the port is 853 unless given. IPv6 addresses with a port go in brackets. A host is
// an IP address or a DNS name.
func parseResolvers(list string) ([]dotResolver, error) {
	var out []dotResolver
	for _, item := range strings.Split(list, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		host, port := item, dotPort
		if net.ParseIP(item) == nil {
			if h, p, err := net.SplitHostPort(item); err == nil {
				host, port = h, p
			}
		}
		host = strings.ToLower(strings.Trim(host, "[]"))
		validHost := net.ParseIP(host) != nil || hostnamePattern.MatchString(host)
		if n, err := strconv.Atoi(port); !validHost || err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("%q isn't a resolver like 1.1.1.1 or dns.google:853", item)
		}
		out = append(out, dotResolver{addr: net.JoinHostPort(host, port), serverName: host})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no resolvers in %q", list)
	}
	return out, nil
}

// lookupTXT resolves name's TXT records through r. Every query goes over TLS to r,
// whatever server the system's configuration names, and r's certificate is verified.
func (r dotResolver) lookupTXT(ctx context.Context, name string) ([]string, error) {
	res := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		d := tls.Dialer{Config: &tls.Config{ServerName: r.serverName, RootCAs: r.rootCAs, MinVersion: tls.VersionTLS12}}
		return d.DialContext(ctx, "tcp", r.addr) // a stream: the resolver frames queries as over TCP
	}}
	return res.LookupTXT(ctx, strings.TrimSuffix(name, ".")+".") // rooted: no search domains
}

// challengeLookupsFor parses list into one lookup per resolver.
func challengeLookupsFor(list string) ([]txtLookup, error) {
	resolvers, err := parseResolvers(list)
	if err != nil {
		return nil, err
	}
	lookups := make([]txtLookup, len(resolvers))
	for i, r := range resolvers {
		lookups[i] = r.lookupTXT
	}
	return lookups, nil
}

// mustChallengeLookups is challengeLookupsFor for a list known to be valid.
func mustChallengeLookups(list string) []txtLookup {
	lookups, err := challengeLookupsFor(list)
	if err != nil {
		panic(err)
	}
	return lookups
}

// hasChallenge reports whether every challenge resolver finds host's TXT record with
// token. One that fails or disagrees means not yet: the next check tries again.
func hasChallenge(ctx context.Context, host, token string) bool {
	ctx, cancel := context.WithTimeout(ctx, challengeTimeout)
	defer cancel()
	lookups := challengeLookups
	if len(lookups) == 0 || token == "" {
		return false
	}
	found := make(chan bool, len(lookups))
	for _, lookup := range lookups {
		go func() {
			records, err := lookup(ctx, challengeName(host))
			found <- err == nil && txtHasToken(records, token)
		}()
	}
	all := true
	for range lookups {
		all = <-found && all
	}
	return all
}
