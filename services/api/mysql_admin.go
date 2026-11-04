package main

// Looking into a MySQL database: connections, the InnoDB buffer pool's hit rate,
// throughput, slow queries, its tables' sizes, and its costliest statements (from
// performance_schema, which MySQL keeps by default). One SQL query, run as root inside
// the container, returns it all as JSON.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"tarmac/api/engines"
)

type MyTable struct {
	Name    string `json:"name"`
	Rows    int64  `json:"rows"` // InnoDB's estimate
	Data    int64  `json:"data"`
	Indexes int64  `json:"indexes"`
	Engine  string `json:"engine"`
}

type MyStats struct {
	Version        string    `json:"version"`
	Uptime         int64     `json:"uptime"`
	Connected      int64     `json:"connected"`
	Running        int64     `json:"running"`
	MaxConnections int64     `json:"max_connections"`
	Aborted        int64     `json:"aborted"`
	Questions      int64     `json:"questions"`
	Slow           int64     `json:"slow"`
	Reads          int64     `json:"reads"`         // buffer pool misses, read from disk
	ReadRequests   int64     `json:"read_requests"` // all logical reads
	BufferPool     int64     `json:"buffer_pool"`
	Tables         []MyTable `json:"tables"`
	Queries        []MyQuery `json:"queries"`
}

type MyQuery struct {
	Query   string  `json:"query"`
	Calls   int64   `json:"calls"`
	TotalMS float64 `json:"total_ms"`
	MeanMS  float64 `json:"mean_ms"`
	Rows    int64   `json:"rows"`
}

func (st MyStats) HitRate() string {
	if st.ReadRequests == 0 {
		return "–"
	}
	return strconv.FormatFloat(100-float64(st.Reads)*100/float64(st.ReadRequests), 'f', 1, 64) + "%"
}

// QPS is the average queries per second since it started.
func (st MyStats) QPS() string {
	if st.Uptime == 0 {
		return "0"
	}
	return strconv.FormatFloat(float64(st.Questions)/float64(st.Uptime), 'f', 1, 64)
}

func (st MyStats) Size() (n int64) {
	for _, t := range st.Tables {
		n += t.Data + t.Indexes
	}
	return n
}

func (st MyStats) UptimeText() string {
	return KVStats{Uptime: time.Duration(st.Uptime) * time.Second}.UptimeText()
}

const myStatsQuery = `SELECT JSON_OBJECT(
  'version', VERSION(),
  'uptime', CAST((SELECT VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Uptime') AS SIGNED),
  'connected', CAST((SELECT VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Threads_connected') AS SIGNED),
  'running', CAST((SELECT VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Threads_running') AS SIGNED),
  'aborted', CAST((SELECT VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Aborted_connects') AS SIGNED),
  'questions', CAST((SELECT VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Questions') AS SIGNED),
  'slow', CAST((SELECT VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Slow_queries') AS SIGNED),
  'reads', CAST((SELECT VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Innodb_buffer_pool_reads') AS SIGNED),
  'read_requests', CAST((SELECT VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Innodb_buffer_pool_read_requests') AS SIGNED),
  'max_connections', @@max_connections,
  'buffer_pool', @@innodb_buffer_pool_size,
  'tables', (SELECT COALESCE(JSON_ARRAYAGG(JSON_OBJECT('name', TABLE_NAME, 'rows', COALESCE(TABLE_ROWS, 0),
      'data', COALESCE(DATA_LENGTH, 0), 'indexes', COALESCE(INDEX_LENGTH, 0), 'engine', COALESCE(ENGINE, ''))), JSON_ARRAY())
    FROM information_schema.TABLES WHERE TABLE_SCHEMA = '%[1]s' AND TABLE_TYPE = 'BASE TABLE'),
  'queries', (SELECT COALESCE(JSON_ARRAYAGG(JSON_OBJECT('query', LEFT(DIGEST_TEXT, 240), 'calls', COUNT_STAR,
      'total_ms', ROUND(SUM_TIMER_WAIT / 1e9, 1), 'mean_ms', ROUND(AVG_TIMER_WAIT / 1e9, 2), 'rows', SUM_ROWS_SENT)), JSON_ARRAY())
    FROM (SELECT * FROM performance_schema.events_statements_summary_by_digest
      WHERE SCHEMA_NAME = '%[1]s' AND DIGEST_TEXT IS NOT NULL ORDER BY SUM_TIMER_WAIT DESC LIMIT 10) q))`

func (s *server) mysqlStats(ctx context.Context, svc Service) (MyStats, error) {
	var st MyStats
	if svc.Engine != "mysql" {
		return st, badRequestf("%s isn't a MySQL database", svc.Name)
	}
	if svc.Status != svcReady || svc.Container == "" {
		return st, conflictf("%s is %s; try again once it's ready", svc.Name, svc.Status)
	}
	db := strings.ReplaceAll(svc.Credentials["database"], "'", "") // a name we made: letters, digits, _
	out, err := dockerOutput(ctx, append([]string{"exec", svc.Container}, engines.MySQLAsRoot(fmt.Sprintf(myStatsQuery, db))...)...)
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return st, fmt.Errorf("reading MySQL's stats: %w", err)
	}
	slices.SortFunc(st.Tables, func(a, b MyTable) int { return cmp.Compare(b.Data+b.Indexes, a.Data+a.Indexes) })
	slices.SortFunc(st.Queries, func(a, b MyQuery) int { return cmp.Compare(b.TotalMS, a.TotalMS) })
	return st, nil
}

// mysqlSetPassword changes the app user's password, live.
func mysqlSetPassword(ctx context.Context, svc Service, password string) error {
	user := strings.ReplaceAll(svc.Credentials["user"], "'", "")
	return runInContainer(ctx, svc.Container, [][]string{engines.MySQLAsRoot(fmt.Sprintf("ALTER USER '%s'@'%%' IDENTIFIED BY '%s'", user, password))})
}
