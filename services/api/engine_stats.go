// A database's own statistics, through the API: each engine with stats has a reader
// (Postgres's in postgres_stats.go, MySQL's in mysql_admin.go, Redis's and Valkey's in
// kv_admin.go).

package main

import (
	"context"
	"net/http"
)

// engineStatsReader reads one engine's statistics from a running database.
type engineStatsReader func(s *server, ctx context.Context, svc Service) (any, error)

// engineStatsReaders are the stats readers by engine type. Any other service is read as
// a Redis or Valkey server (keyValueStats), which refuses what isn't one.
var engineStatsReaders = map[string]engineStatsReader{
	"postgres": func(s *server, ctx context.Context, svc Service) (any, error) { return s.postgresStats(ctx, svc) },
	"mysql":    func(s *server, ctx context.Context, svc Service) (any, error) { return s.mysqlStats(ctx, svc) },
}

// engineStats reads svc's statistics with its engine's reader.
func (s *server) engineStats(ctx context.Context, svc Service) (any, error) {
	if read, ok := engineStatsReaders[svc.Engine]; ok {
		return read(s, ctx, svc)
	}
	return s.keyValueStats(ctx, svc)
}

// handleStats is a database's own statistics: Postgres's, MySQL's, or Redis's.
func (s *server) handleStats(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var st any
	if err == nil {
		st, err = s.engineStats(r.Context(), svc)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}
