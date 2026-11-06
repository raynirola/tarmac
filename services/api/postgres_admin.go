package main

// Looking into and managing a Postgres database: its stats (connections, sizes, tables,
// vacuum health, unused indexes, slow queries), extensions, vacuuming, rotating its
// password, and a TCP tunnel to it for `tarmac db connect`. Everything runs as SQL through
// psql inside the database's container, over its local socket.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"tarmac/api/engines"
)

func needPostgres(svc Service) error {
	if svc.Engine != "postgres" {
		return badRequestf("%s isn't a Postgres database", svc.Name)
	}
	if svc.Status != svcReady || svc.Container == "" {
		return conflictf("%s is %s; try again once it's ready", svc.Name, svc.Status)
	}
	return nil
}

// psql runs one statement in the database and returns what it prints, unaligned.
// psql runs one statement. It reaches psql through the environment and stdin, not its
// arguments, since some set passwords (rotations, replicas' connection info).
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

func (st PGStats) DeadRows() (n int64) {
	for _, t := range st.Tables {
		n += t.Dead
	}
	return n
}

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

const pgQueriesQuery = `SELECT left(regexp_replace(query, '\s+', ' ', 'g'), 240) AS query, calls,
    round(total_exec_time::numeric, 1) AS total_ms, round(mean_exec_time::numeric, 2) AS mean_ms, rows
  FROM pg_stat_statements WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
  ORDER BY total_exec_time DESC LIMIT 10`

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

type PGExtension struct {
	Name      string  `json:"name"`
	Version   string  `json:"version"`
	Installed *string `json:"installed_version"`
	Comment   string  `json:"comment"`
}

func (s *server) postgresExtensions(ctx context.Context, svc Service) ([]PGExtension, error) {
	var exts []PGExtension
	if err := needPostgres(svc); err != nil {
		return nil, err
	}
	err := psqlJSON(ctx, svc, `SELECT name, default_version AS version, installed_version, comment
		FROM pg_available_extensions ORDER BY installed_version IS NULL, name`, &exts)
	return exts, err
}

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
		return notFoundf("no extension %q in this image; see the list of available ones", name)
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

var conninfoPassword = regexp.MustCompile(`password=('[^']*'|\S+)`)

// rotatePassword gives a database a new password, then everything that uses it: read
// replicas (their streaming connection) and linked services (redeployed with the new
// variables). Postgres changes it live, so connections opened with the old one keep
// working until they close; Redis and Valkey, whose password is in the server's
// arguments, restart with the new one (a few seconds).
func (s *server) rotatePassword(ctx context.Context, svc Service) error {
	password := engines.Password() // hex: safe inside SQL and conninfo quotes
	switch svc.Engine {
	case "postgres":
		if err := needPostgres(svc); err != nil {
			return err
		}
		if _, err := psql(ctx, svc, svc.Container, fmt.Sprintf(`ALTER USER "%s" PASSWORD '%s'`, svc.Credentials["user"], password)); err != nil {
			return err
		}
	case "mysql":
		if svc.Status != svcReady || svc.Container == "" {
			return conflictf("%s is %s; try again once it's ready", svc.Name, svc.Status)
		}
		if err := mysqlSetPassword(ctx, svc, password); err != nil {
			return err
		}
	case "mongodb":
		if svc.Status != svcReady || svc.Container == "" {
			return conflictf("%s is %s; try again once it's ready", svc.Name, svc.Status)
		}
		if _, err := runner.ExecOutput(ctx, svc.Container, engines.MongoSetPassword(svc.Credentials, password)); err != nil {
			return fmt.Errorf("changing MongoDB's password: %w", err) // mongosh exits non-zero if it's refused
		}
	default:
		if _, err := keyValueCLI(svc); err != nil {
			return err
		}
	}
	creds := engines.Credentials{}
	for k, v := range svc.Credentials {
		creds[k] = v
	}
	creds["password"] = password
	sealed, err := s.keys.sealJSON(ctx, svc.env.project.WorkspaceID, kindCredentials, creds)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, `UPDATE services SET credentials = $2 WHERE id = $1`, svc.ID, sealed); err != nil {
		return err
	}
	svc.Credentials = creds
	if svc.Engine != "postgres" && svc.Engine != "mysql" && svc.Engine != "mongodb" { // the rest read it when they start
		if _, err := s.restartService(ctx, svc); err != nil {
			return err
		}
	}
	for i := range runningReplicas(ctx, svc) {
		replica := replicaContainer(svc, i)
		info, err := psql(ctx, svc, replica, "SHOW primary_conninfo")
		if err != nil {
			return fmt.Errorf("replica %d: %w", i+1, err)
		}
		info = conninfoPassword.ReplaceAllString(info, "password="+password)
		if _, err := psql(ctx, svc, replica, "ALTER SYSTEM SET primary_conninfo = '"+strings.ReplaceAll(info, "'", "''")+"'"); err != nil {
			return fmt.Errorf("replica %d: %w", i+1, err)
		}
		if _, err := psql(ctx, svc, replica, "SELECT pg_reload_conf()"); err != nil {
			return fmt.Errorf("replica %d: %w", i+1, err)
		}
	}
	users, err := s.linkedBy(ctx, svc.ID)
	if err != nil {
		return err
	}
	for _, u := range users {
		u.env = svc.env
		if _, err := s.release(ctx, u, "the password of "+svc.Name+" changed"); err != nil {
			return err
		}
	}
	return nil
}

// --- the API

func (s *server) pathPostgres(r *http.Request) (Service, error) {
	svc, err := s.pathService(r)
	if err == nil {
		err = needPostgres(svc)
	}
	return svc, err
}

// handleStats is a database's own statistics: Postgres's or Redis's (kv_admin.go).
func (s *server) handleStats(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var st any
	if err == nil && svc.Engine == "postgres" {
		st, err = s.postgresStats(r.Context(), svc)
	} else if err == nil && svc.Engine == "mysql" {
		st, err = s.mysqlStats(r.Context(), svc)
	} else if err == nil {
		st, err = s.keyValueStats(r.Context(), svc)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) handleListExtensions(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathPostgres(r)
	var exts []PGExtension
	if err == nil {
		exts, err = s.postgresExtensions(r.Context(), svc)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, exts)
}

// handleSetExtension installs (PUT) or uninstalls (DELETE) /extensions/{name}.
func (s *server) handleSetExtension(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathPostgres(r)
	if err == nil {
		auditNote(r.Context(), "extension", r.PathValue("name"))
		err = s.setExtension(r.Context(), svc, r.PathValue("name"), r.Method == http.MethodPut)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleVacuum takes {"table"?}; without one, it vacuums the whole database.
func (s *server) handleVacuum(w http.ResponseWriter, r *http.Request) {
	var req struct{ Table string }
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, err)
			return
		}
	}
	svc, err := s.pathPostgres(r)
	if err == nil {
		err = s.vacuum(context.WithoutCancel(r.Context()), svc, req.Table)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleRotatePassword(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleAdmin); err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathService(r)
	if err == nil {
		err = s.rotatePassword(context.WithoutCancel(r.Context()), svc)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleConnection gives the database's URL for a host and port the caller forwards,
// like tarmac db connect's tunnel: GET .../connection?host=127.0.0.1&port=5433.
func (s *server) handleConnection(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleDeveloper); err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathService(r)
	if err == nil && !svc.engineBacked() {
		err = badRequestf("%s isn't a database", svc.Name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	e, _ := engines.Get(svc.Engine)
	port, _ := strconv.Atoi(r.URL.Query().Get("port"))
	host := r.URL.Query().Get("host")
	if host == "" {
		host = "127.0.0.1"
	}
	writeJSON(w, http.StatusOK, map[string]any{"url": e.URL(svc.Credentials, host, port), "engine": svc.Engine,
		"user": svc.Credentials["user"], "database": svc.Credentials["database"]})
}

const tunnelUpgradeID = "tarmac-tunnel"

// handleTunnel turns the request into a raw TCP connection to the database's port,
// wherever it runs: tarmac db connect listens locally and opens one per client connection.
func (s *server) handleTunnel(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleDeveloper); err != nil {
		writeErr(w, err)
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), tunnelUpgradeID) {
		writeErr(w, badRequestf("this endpoint needs `Upgrade: %s`; use `tarmac db connect`", tunnelUpgradeID))
		return
	}
	svc, err := s.pathService(r)
	if err == nil && (!svc.engineBacked() || svc.HostPort == 0) {
		err = conflictf("%s isn't a running database", svc.Name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	upstream, err := nodeDialer(ctx, "tcp", hostPortAddr(fleet.node(svc.NodeID), svc.HostPort))
	cancel()
	if err != nil {
		writeErr(w, fmt.Errorf("reaching %s: %w", svc.Name, err))
		return
	}
	defer upstream.Close()
	conn, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		writeErr(w, err)
		return
	}
	defer conn.Close()
	fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: %s\r\nConnection: Upgrade\r\n\r\n", tunnelUpgradeID)
	done := make(chan struct{}, 2)
	go func() { io.Copy(upstream, buf); done <- struct{}{} }()
	go func() { io.Copy(conn, upstream); done <- struct{}{} }()
	<-done // either side closing ends the tunnel
}

// --- the dashboard

func (s *server) actionVacuum(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathPostgres(r)
	table := r.FormValue("table")
	if err == nil {
		err = s.vacuum(context.WithoutCancel(r.Context()), svc, table)
	}
	what := "the database"
	if table != "" {
		what = table
	}
	done(w, r, pathURL(r)+"#stats", err, "Vacuumed "+what+".")
}

func (s *server) actionExtension(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathPostgres(r)
	name, install := r.FormValue("name"), r.FormValue("remove") == ""
	if err == nil {
		err = s.setExtension(r.Context(), svc, name, install)
	}
	msg := "Installed " + name + "."
	if !install {
		msg = "Uninstalled " + name + "."
	}
	done(w, r, pathURL(r)+"#extensions", err, msg)
}

func (s *server) actionRotatePassword(w http.ResponseWriter, r *http.Request) {
	err := s.viaAPI(r, s.handleRotatePassword, nil, nil)
	done(w, r, pathURL(r)+"#config", err, "New password set. Linked services are redeploying with it.")
}
