// Running SQL in a Postgres database: psql inside its container, over the local socket,
// with the statement passed through the environment and stdin. The stats, extensions
// and vacuuming built on it are in postgres_stats.go, the API in postgres_admin.go.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"tarmac/api/engines"
)

// needPostgres refuses a service that isn't a Postgres database, or isn't running.
func needPostgres(svc Service) error {
	if svc.Engine != "postgres" {
		return badRequestf("%s isn't a Postgres database", svc.Name)
	}
	return needRunningEngine(svc)
}

// psql runs one statement in the database's container (or a replica's, by name) and
// returns what it prints, unaligned and trimmed. The statement reaches psql through the
// environment and stdin, not its arguments, since some set passwords (rotations,
// replicas' connection info). A failure is a bad request carrying Postgres's message.
func psql(ctx context.Context, svc Service, container, stmt string) (string, error) {
	var out bytes.Buffer
	err := runner.Exec(ctx, container, []string{engines.ExecEnv("TARMAC_SQL", stmt), "sh", "-c",
		`printf '%s\n' "$TARMAC_SQL" | exec psql -U "$1" -d "$2" -XAtq -v ON_ERROR_STOP=1 -f -`, "sh", svc.Credentials["user"], svc.Credentials["database"]}, &out)
	if err != nil {
		msg := strings.TrimSpace(out.String())
		msg = psqlPrefix.ReplaceAllString(msg, "")
		msg = strings.TrimPrefix(msg, "ERROR:  ")
		return "", badRequestf("%s", msg)
	}
	return strings.TrimSpace(out.String()), nil
}

// psqlPrefix is where psql says an error came from when it reads stdin.
var psqlPrefix = regexp.MustCompile(`(?m)^psql:<stdin>:\d+: `)

// psqlJSON runs a query and decodes its rows, as a JSON array, into v.
func psqlJSON(ctx context.Context, svc Service, query string, v any) error {
	out, err := psql(ctx, svc, svc.Container, "SELECT coalesce(json_agg(t), '[]') FROM ("+query+") t")
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(out), v)
}

// pathPostgres is the request's service, which must be a running Postgres database.
func (s *server) pathPostgres(r *http.Request) (Service, error) {
	svc, err := s.pathService(r)
	if err == nil {
		err = needPostgres(svc)
	}
	return svc, err
}
