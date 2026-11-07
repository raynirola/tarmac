// Looking into and managing a Postgres database: its stats (connections, sizes, tables,
// vacuum health, unused indexes, slow queries), its extensions, and vacuuming. Everything
// runs as SQL through psql (postgres_psql.go); the API is in postgres_admin.go.

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// PGTable is one user table's size, row counts, scans and vacuum state.
type PGTable struct {
	Schema   string     `json:"schema"`
	Name     string     `json:"name"`
	Rows     int64      `json:"rows"`
	Data     int64      `json:"data_bytes"`
	Indexes  int64      `json:"index_bytes"`
	SeqScan  int64      `json:"seq_scans"`
	IdxScan  int64      `json:"index_scans"`
	Dead     int64      `json:"dead_rows"`
	Vacuumed *time.Time `json:"last_vacuum"`
	XIDAge   int64      `json:"xid_age"`
}

// DeadPct is the share of the table's rows that are dead, awaiting vacuum.
func (t PGTable) DeadPct() float64 {
	if t.Rows+t.Dead == 0 {
		return 0
	}
	return float64(t.Dead) * 100 / float64(t.Rows+t.Dead)
}

// Bloated tables have enough dead rows that a vacuum is worth running.
func (t PGTable) Bloated() bool { return t.Dead > 50 && t.DeadPct() > 20 }

// Qualified is the table's name as SQL, schema included unless it's public.
func (t PGTable) Qualified() string {
	if t.Schema == "public" {
		return t.Name
	}
	return t.Schema + "." + t.Name
}

// PGStats is a Postgres database's health at a glance, as pgStatsQuery returns it, plus
// its costliest queries when pg_stat_statements is on.
type PGStats struct {
	Connections struct {
		Total, Active, Idle, Max int
		IdleTxn                  int `json:"idle_txn"`
	} `json:"connections"`
	CacheHit *float64 `json:"cache_hit_pct"` // nil before anything was read
	Size     struct {
		Database, Tables, Indexes, WAL int64
	} `json:"size"`
	Tables        []PGTable `json:"tables"`
	UnusedIndexes []struct {
		Name, Table string
		Size        int64
	} `json:"unused_indexes"`
	QueryStats bool   `json:"query_stats"` // pg_stat_statements is loaded and installed
	Version    string `json:"version"`     // the server's, e.g. 18.6
	Queries    []struct {
		Query   string  `json:"query"`
		Calls   int64   `json:"calls"`
		TotalMS float64 `json:"total_ms"`
		MeanMS  float64 `json:"mean_ms"`
		Rows    int64   `json:"rows"`
	} `json:"queries,omitempty"`
}

// CacheHitText is the cache hit rate like "99.5%", or "–" before anything was read.
func (st PGStats) CacheHitText() string {
	if st.CacheHit == nil {
		return "–"
	}
	return strconv.FormatFloat(*st.CacheHit, 'f', -1, 64) + "%"
}

// ByDead lists the tables with dead rows, most first.
func (st PGStats) ByDead() []PGTable {
	var out []PGTable
	for _, t := range st.Tables {
		if t.Dead > 0 {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b PGTable) int { return cmp.Compare(b.Dead, a.Dead) })
	return out
}

// System is what the database holds besides user tables and indexes: catalogs, TOAST
// of system tables, free space.
func (st PGStats) System() int64 { return max(0, st.Size.Database-st.Size.Tables-st.Size.Indexes) }

// DeadRows counts the dead rows across all tables.
func (st PGStats) DeadRows() (n int64) {
	for _, t := range st.Tables {
		n += t.Dead
	}
	return n
}

// Bloated counts the tables worth vacuuming (PGTable.Bloated).
func (st PGStats) Bloated() (n int) {
	for _, t := range st.Tables {
		if t.Bloated() {
			n++
		}
	}
	return n
}

// FreezeRisk counts tables nearing the transaction ID wraparound autovacuum guards
// against (it forces a freeze at 200M by default).
func (st PGStats) FreezeRisk() (n int) {
	for _, t := range st.Tables {
		if t.XIDAge > 150_000_000 {
			n++
		}
	}
	return n
}

// pgStatsQuery returns everything in PGStats but the queries, as one JSON object.
const pgStatsQuery = `SELECT json_build_object(
  'connections', (SELECT json_build_object('total', count(*), 'active', count(*) FILTER (WHERE state = 'active'),
      'idle', count(*) FILTER (WHERE state = 'idle'), 'idle_txn', count(*) FILTER (WHERE state LIKE 'idle in transaction%'),
      'max', current_setting('max_connections')::int)
    FROM pg_stat_activity WHERE backend_type = 'client backend'),
  'cache_hit_pct', (SELECT round(100.0 * sum(blks_hit) / nullif(sum(blks_hit) + sum(blks_read), 0), 1)
    FROM pg_stat_database WHERE datname = current_database()),
  'size', (SELECT json_build_object('database', pg_database_size(current_database()),
      'tables', coalesce(sum(pg_table_size(relid)), 0), 'indexes', coalesce(sum(pg_indexes_size(relid)), 0),
      'wal', (SELECT coalesce(sum(size), 0) FROM pg_ls_waldir()))
    FROM pg_stat_user_tables),
  'tables', (SELECT coalesce(json_agg(t ORDER BY pg_total_relation_size(t.relid) DESC), '[]') FROM (
      SELECT s.relid, s.schemaname AS schema, s.relname AS name, n_live_tup AS rows, pg_table_size(s.relid) AS data_bytes,
        pg_indexes_size(s.relid) AS index_bytes, coalesce(seq_scan, 0) AS seq_scans, coalesce(idx_scan, 0) AS index_scans,
        n_dead_tup AS dead_rows, greatest(last_vacuum, last_autovacuum) AS last_vacuum, age(c.relfrozenxid) AS xid_age
      FROM pg_stat_user_tables s JOIN pg_class c ON c.oid = s.relid) t),
  'unused_indexes', (SELECT coalesce(json_agg(i ORDER BY i.size DESC), '[]') FROM (
      SELECT s.indexrelname AS name, s.relname AS table, pg_relation_size(s.indexrelid) AS size
      FROM pg_stat_user_indexes s JOIN pg_index x ON x.indexrelid = s.indexrelid
      WHERE s.idx_scan = 0 AND NOT x.indisunique AND NOT x.indisprimary) i),
  'version', split_part(current_setting('server_version'), ' ', 1),
  'query_stats', EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_stat_statements')
    AND current_setting('shared_preload_libraries') LIKE '%pg_stat_statements%')`

// pgQueriesQuery lists the database's ten costliest statements from pg_stat_statements.
const pgQueriesQuery = `SELECT left(regexp_replace(query, '\s+', ' ', 'g'), 240) AS query, calls,
    round(total_exec_time::numeric, 1) AS total_ms, round(mean_exec_time::numeric, 2) AS mean_ms, rows
  FROM pg_stat_statements WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
  ORDER BY total_exec_time DESC LIMIT 10`

// postgresStats reads a running Postgres database's stats.
func (s *server) postgresStats(ctx context.Context, svc Service) (PGStats, error) {
	var st PGStats
	if err := needPostgres(svc); err != nil {
		return st, err
	}
	// The top queries are asked alongside the rest, and used if pg_stat_statements turns
	// out to be on (without it, that query fails, and is ignored).
	var top PGStats
	queriesErr := make(chan error, 1)
	go func() { queriesErr <- psqlJSON(ctx, svc, pgQueriesQuery, &top.Queries) }()
	out, err := psql(ctx, svc, svc.Container, pgStatsQuery)
	if err == nil {
		err = json.Unmarshal([]byte(out), &st)
	}
	qerr := <-queriesErr
	if err == nil && st.QueryStats {
		st.Queries, err = top.Queries, qerr
	}
	return st, err
}

// PGExtension is an extension the database's image ships, and its installed version if
// it's installed.
type PGExtension struct {
	Name      string  `json:"name"`
	Version   string  `json:"version"`
	Installed *string `json:"installed_version"`
	Comment   string  `json:"comment"`
}

// postgresExtensions lists the extensions available to a running Postgres database,
// installed ones first.
func (s *server) postgresExtensions(ctx context.Context, svc Service) ([]PGExtension, error) {
	var exts []PGExtension
	if err := needPostgres(svc); err != nil {
		return nil, err
	}
	err := psqlJSON(ctx, svc, `SELECT name, default_version AS version, installed_version, comment
		FROM pg_available_extensions ORDER BY installed_version IS NULL, name`, &exts)
	return exts, err
}

// extensionName is what an extension's name may be, so it's safe to quote into SQL.
var extensionName = regexp.MustCompile(`^[a-z0-9_-]+$`)

// setExtension installs or uninstalls an extension the database's image ships.
func (s *server) setExtension(ctx context.Context, svc Service, name string, install bool) error {
	exts, err := s.postgresExtensions(ctx, svc)
	if err != nil {
		return err
	}
	found := false
	for _, x := range exts {
		found = found || x.Name == name
	}
	if !extensionName.MatchString(name) || !found {
		return notFoundf("no extension %q for this database; see the list of available ones", name)
	}
	if !install && name == "plpgsql" {
		return badRequestf("plpgsql is Postgres's own procedural language; it stays")
	}
	stmt := `CREATE EXTENSION IF NOT EXISTS "` + name + `"`
	if !install {
		stmt = `DROP EXTENSION IF EXISTS "` + name + `"`
	}
	_, err = psql(ctx, svc, svc.Container, stmt)
	return err
}

// vacuum runs VACUUM (ANALYZE) on one table, or the whole database when table is "".
func (s *server) vacuum(ctx context.Context, svc Service, table string) error {
	if err := needPostgres(svc); err != nil {
		return err
	}
	stmt := "VACUUM (ANALYZE)"
	if table != "" {
		st, err := s.postgresStats(ctx, svc)
		if err != nil {
			return err
		}
		var target *PGTable
		for i, t := range st.Tables {
			if t.Qualified() == table {
				target = &st.Tables[i]
			}
		}
		if target == nil {
			return notFoundf("no table %s", table)
		}
		stmt += fmt.Sprintf(` "%s"."%s"`, strings.ReplaceAll(target.Schema, `"`, `""`), strings.ReplaceAll(target.Name, `"`, `""`))
	}
	_, err := psql(ctx, svc, svc.Container, stmt)
	return err
}
