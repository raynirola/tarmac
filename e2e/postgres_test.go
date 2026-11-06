//go:build e2e

// The Postgres part of TestPlatform (platform_test.go): what only Postgres has.

package e2e

import (
	"strings"
	"testing"
	"time"
)

// psqlIn runs SQL in a Postgres service as its own user, inside its container.
func (e *env) psqlIn(service, sql string) string {
	e.t.Helper()
	return strings.TrimSpace(e.shell(service, `psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -XAtc "`+sql+`"`))
}

// testPostgres runs a Postgres database through the paths that only Postgres has: a
// major upgrade that keeps the data, read replicas, connection pooling, point-in-time
// archiving, and its admin stats.
func testPostgres(t *testing.T, e *env) {
	e = e.on(t)
	e.mustAPI("POST", "/v1/projects/"+e.project+"/environments/production/services",
		map[string]string{"engine": "postgres", "name": "adv", "version": "16"}, nil)
	e.waitReady("adv", 6*time.Minute)
	e.psqlIn("adv", "CREATE TABLE t (x int); INSERT INTO t SELECT generate_series(1, 1000)")

	// A major upgrade copies the data into a new version.
	e.cli("db", "upgrade", "adv", "--to", "17", "--yes")
	e.waitReady("adv", 8*time.Minute)
	if v := e.psqlIn("adv", "SHOW server_version_num"); !strings.HasPrefix(v, "17") {
		t.Errorf("after upgrading to 17, the server is %s", v)
	}
	if n := e.psqlIn("adv", "SELECT count(*) FROM t"); n != "1000" {
		t.Errorf("after the upgrade, t has %s rows, want 1000", n)
	}

	// A read replica streams from the primary.
	e.cli("db", "replicas", "adv", "1")
	if !eventually(5*time.Minute, 5*time.Second, func() bool {
		return e.psqlIn("adv", "SELECT count(*) FROM pg_stat_replication") == "1"
	}) {
		t.Error("no replica streaming from the primary after 5 minutes")
	}
	e.cli("db", "replicas", "adv", "0")
	e.waitReady("adv", 3*time.Minute)

	// The connection pooler answers queries for the database, under its own name.
	e.cli("db", "set", "adv", "pooling=on")
	e.waitReady("adv", 3*time.Minute)
	if !eventually(2*time.Minute, 3*time.Second, func() bool {
		out, err := e.run("", "shell", "-s", "adv", "--", `PGPASSWORD="$POSTGRES_PASSWORD" psql -h adv-pooler -U "$POSTGRES_USER" -d "$POSTGRES_DB" -XAtc "SELECT count(*) FROM t"`)
		return err == nil && strings.TrimSpace(out) == "1000"
	}) {
		t.Error("the pooler doesn't answer for the database")
	}

	// Point-in-time archiving takes a base backup and ships the log.
	e.cli("db", "pitr", "adv", "on")
	var st struct {
		Enabled     bool  `json:"enabled"`
		BaseBackups []any `json:"base_backups"`
	}
	if !eventually(6*time.Minute, 5*time.Second, func() bool {
		e.api("GET", e.svcPath("adv")+"/pitr", nil, &st)
		return st.Enabled && len(st.BaseBackups) > 0
	}) {
		t.Errorf("point-in-time archiving: enabled %v, %d base backups after 6 minutes", st.Enabled, len(st.BaseBackups))
	}

	// The admin stats come from queries run inside the container.
	var stats map[string]any
	e.mustAPI("GET", e.svcPath("adv")+"/stats", nil, &stats)
	if len(stats) == 0 {
		t.Error("no stats for the database")
	}
}
