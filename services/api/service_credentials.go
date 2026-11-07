// Credentials of the platform's backing services: Postgres, NATS, ClickHouse, Valkey and
// the image registry each need a password of their own (scripts/env-keys.sh generates
// them into .env; compose.yaml gives them to the services, and the URLs carry them to
// the API and the edge router). Their ports are on the VM's loopback, which more than
// the platform can reach, so the API won't start while one of them is open or still has
// the password tarmac used to ship with, unless PLATFORM_ALLOW_INSECURE=true says this
// is a development setup that accepts it.

package main

import (
	"errors"
	"log/slog"
	"net/url"
	"os"
	"strings"

	"github.com/nats-io/nats.go"
)

// Where the platform's services are when the environment doesn't say: compose.yaml's
// ports, with the credentials it used to ship with (refused unless insecure services
// are allowed).
const (
	defaultDatabaseURL   = "postgres://tarmac:tarmac@localhost:5432/tarmac"
	defaultClickHouseURL = "http://tarmac:tarmac@localhost:8123/?database=tarmac"
)

// weakPassword reports whether a service password is none at all, or the one tarmac's
// compose.yaml and .env.example used to ship with.
func weakPassword(p string) bool { return p == "" || p == "tarmac" }

// urlPassword is the password in a URL's user info ("" without one).
func urlPassword(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return ""
	}
	p, _ := u.User.Password()
	return p
}

// dsnPassword is the password in a Postgres connection string, a URL or
// key=value pairs ("" without one).
func dsnPassword(dsn string) string {
	if strings.Contains(dsn, "://") {
		return urlPassword(dsn)
	}
	for _, f := range strings.Fields(dsn) {
		if v, ok := strings.CutPrefix(f, "password="); ok {
			return strings.Trim(v, "'")
		}
	}
	return ""
}

// natsCredentialed reports whether every server in a NATS URL list carries credentials:
// a user and password, or a token as the user.
func natsCredentialed(urls string) bool {
	for _, raw := range strings.Split(urls, ",") {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.User == nil {
			return false
		}
		secret, ok := u.User.Password()
		if !ok {
			secret = u.User.Username() // a token
		}
		if weakPassword(secret) {
			return false
		}
	}
	return true
}

// serviceCredentialProblems names each backing service that getenv's settings leave
// open or on the old shipped password. Valkey is checked only when VALKEY_URL is set,
// since the platform itself doesn't use it.
func serviceCredentialProblems(getenv func(string) string) []string {
	or := func(key, fallback string) string { return cmpOr(getenv(key), fallback) }
	var problems []string
	if weakPassword(dsnPassword(or("DATABASE_URL", defaultDatabaseURL))) {
		problems = append(problems, "DATABASE_URL has no password, or the old default one")
	}
	if !natsCredentialed(or("NATS_URL", nats.DefaultURL)) {
		problems = append(problems, "NATS_URL has no credentials")
	}
	if weakPassword(urlPassword(or("CLICKHOUSE_URL", defaultClickHouseURL))) {
		problems = append(problems, "CLICKHOUSE_URL has no password, or the old default one")
	}
	if v := getenv("VALKEY_URL"); v != "" && weakPassword(urlPassword(v)) {
		problems = append(problems, "VALKEY_URL has no password")
	}
	if weakPassword(getenv("REGISTRY_PASSWORD")) {
		problems = append(problems, "REGISTRY_PASSWORD isn't set")
	}
	return problems
}

// insecureServicesAllowed reports whether the operator accepts backing services without
// passwords of their own, for development (PLATFORM_ALLOW_INSECURE=true).
func insecureServicesAllowed(getenv func(string) string) bool {
	return strings.EqualFold(getenv("PLATFORM_ALLOW_INSECURE"), "true")
}

// checkServiceCredentials is nil when every backing service has credentials of its own,
// or the operator allowed otherwise (with a warning); else it's why the API won't start.
func checkServiceCredentials() error {
	problems := serviceCredentialProblems(os.Getenv)
	if len(problems) == 0 {
		return nil
	}
	if insecureServicesAllowed(os.Getenv) {
		slog.Warn("PLATFORM_ALLOW_INSECURE is set: backing services run without passwords of their own, so anything that reaches them can read and change the platform's data",
			"problems", strings.Join(problems, "; "))
		return nil
	}
	return errors.New(strings.Join(problems, "; ") + ". Run `bash scripts/env-keys.sh .env` (part of `just bootstrap`) to generate them, " +
		"then follow \"Service passwords\" in README.md for an existing install; PLATFORM_ALLOW_INSECURE=true runs without, for development only")
}
