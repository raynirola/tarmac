// Looking into a Redis or Valkey server: its stats (memory, keys, hit rate, clients,
// throughput, persistence, per-command latency) from INFO, and its keys: browsing them
// with SCAN, a value's contents, setting and deleting keys. Key names and values travel
// as command arguments, never spliced into commands; listing and reading run as Lua
// scripts that return JSON, so binary-safe names survive.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"tarmac/api/engines"
)

// KVKeyspace is one logical database's key counts and average TTL, from INFO.
type KVKeyspace struct {
	Name           string
	Keys, Expiring int64
	AvgTTL         time.Duration
}

// KVCommand is one command's call count and time spent, from INFO's commandstats.
type KVCommand struct {
	Name    string
	Calls   int64
	PerCall float64 // microseconds
	Total   time.Duration
}

// KVStats is a Redis or Valkey server's state, from INFO and SLOWLOG LEN.
type KVStats struct {
	Version                     string
	Uptime                      time.Duration
	Clients, Blocked, Rejected  int64
	UsedMemory, PeakMemory, RSS int64
	MaxMemory                   int64 // 0: no limit
	Policy                      string
	Fragmentation               float64
	OpsPerSec, Commands, Conns  int64
	SlowLog                     int64
	Hits, Misses                int64
	Evicted, Expired            int64
	Keyspaces                   []KVKeyspace
	CommandStats                []KVCommand // most time first
	AOF                         bool
	LastSave                    time.Time
	ChangesSinceSave            int64
	LastSaveOK, LastAOFWrite    bool
}

// Keys counts the keys across every keyspace.
func (st KVStats) Keys() (n int64) {
	for _, k := range st.Keyspaces {
		n += k.Keys
	}
	return n
}

// HitRate is the share of key lookups that found the key, like "93.1%", or "–" before
// any.
func (st KVStats) HitRate() string {
	if st.Hits+st.Misses == 0 {
		return "–"
	}
	return strconv.FormatFloat(float64(st.Hits)*100/float64(st.Hits+st.Misses), 'f', 1, 64) + "%"
}

// MemoryPct is the share of maxmemory in use, when there's a limit.
func (st KVStats) MemoryPct() string {
	if st.MaxMemory == 0 {
		return ""
	}
	return strconv.FormatFloat(float64(st.UsedMemory)*100/float64(st.MaxMemory), 'f', 0, 64) + "%"
}

// UptimeText is like "3d 4h" or "12m".
func (st KVStats) UptimeText() string {
	d := st.Uptime
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
	case d >= time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dm", int(d.Minutes()))
}

// keyValueCLI is the command-line client in svc's container. It refuses a service that
// isn't a running Redis or Valkey server.
func keyValueCLI(svc Service) (string, error) {
	e, _ := engines.Get(svc.Engine)
	cli, ok := e.(engines.CommandLine)
	if !ok || e.Category() != "cache" {
		return "", badRequestf("%s isn't a Redis or Valkey server", svc.Name)
	}
	if err := needRunningEngine(svc); err != nil {
		return "", err
	}
	return cli.CLI(), nil
}

// kvCommand runs one of the platform's own fixed commands (the stats') as the admin
// user and returns its raw output; args are passed as they are, one argument each. An
// error reply is a bad request.
func kvCommand(ctx context.Context, svc Service, args ...string) (string, error) {
	return runKV(ctx, svc, engines.KeyValueClient, args)
}

// kvDataCommand runs one command on the server's keys as the app account, which has no
// server administration, and returns its raw output: everything carrying what a user
// typed (key names, patterns, values) goes through here.
func kvDataCommand(ctx context.Context, svc Service, args ...string) (string, error) {
	return runKV(ctx, svc, engines.KeyValueAppClient, args)
}

// runKV runs args with the client that client signs in, in svc's container.
func runKV(ctx context.Context, svc Service, client func(cli string, c engines.Credentials) []string, args []string) (string, error) {
	cli, err := keyValueCLI(svc)
	if err != nil {
		return "", err
	}
	out, err := runner.ExecOutput(ctx, svc.Container, append(append(client(cli, svc.Credentials), "--raw"), args...))
	if err != nil {
		slog.Warn("running a key-value command", "service", svc.ID, "err", err)
		return "", &apiError{http.StatusServiceUnavailable, svc.Name + " didn't answer; try again in a moment"}
	}
	if strings.HasPrefix(out, "ERR ") || strings.HasPrefix(out, "WRONGTYPE") || strings.HasPrefix(out, "NOSCRIPT") || strings.HasPrefix(out, "NOPERM") {
		return "", badRequestf("%s", out)
	}
	return out, nil
}

// keyValueStats reads a running Redis or Valkey server's stats.
func (s *server) keyValueStats(ctx context.Context, svc Service) (KVStats, error) {
	var st KVStats
	slowlog := make(chan string, 1) // asked alongside INFO: each is a round trip
	go func() {
		n, _ := kvCommand(ctx, svc, "SLOWLOG", "LEN")
		slowlog <- n
	}()
	out, err := kvCommand(ctx, svc, "INFO", "all")
	if err != nil {
		return st, err
	}
	info := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), ":")
		if !ok {
			continue
		}
		info[k] = v
		fields := map[string]string{}
		for _, f := range strings.Split(v, ",") {
			name, n, _ := strings.Cut(f, "=")
			fields[name] = n
		}
		atoi := func(k string) int64 { n, _ := strconv.ParseInt(fields[k], 10, 64); return n }
		switch {
		case strings.HasPrefix(k, "db") && fields["keys"] != "": // db0:keys=1,expires=0,avg_ttl=0
			st.Keyspaces = append(st.Keyspaces, KVKeyspace{Name: k, Keys: atoi("keys"), Expiring: atoi("expires"),
				AvgTTL: time.Duration(atoi("avg_ttl")) * time.Millisecond})
		case strings.HasPrefix(k, "cmdstat_"): // cmdstat_get:calls=21,usec=175,usec_per_call=8.33,...
			per, _ := strconv.ParseFloat(fields["usec_per_call"], 64)
			st.CommandStats = append(st.CommandStats, KVCommand{Name: strings.ToUpper(strings.TrimPrefix(k, "cmdstat_")),
				Calls: atoi("calls"), PerCall: per, Total: time.Duration(atoi("usec")) * time.Microsecond})
		}
	}
	slices.SortFunc(st.CommandStats, func(a, b KVCommand) int { return int(b.Total - a.Total) })
	num := func(k string) int64 { n, _ := strconv.ParseInt(info[k], 10, 64); return n }
	st.Version = cmpOr(info["valkey_version"], info["redis_version"])
	st.Uptime = time.Duration(num("uptime_in_seconds")) * time.Second
	st.Clients, st.Blocked, st.Rejected = num("connected_clients"), num("blocked_clients"), num("rejected_connections")
	st.UsedMemory, st.PeakMemory, st.RSS, st.MaxMemory = num("used_memory"), num("used_memory_peak"), num("used_memory_rss"), num("maxmemory")
	st.Policy = info["maxmemory_policy"]
	st.Fragmentation, _ = strconv.ParseFloat(info["mem_fragmentation_ratio"], 64)
	st.OpsPerSec, st.Commands, st.Conns = num("instantaneous_ops_per_sec"), num("total_commands_processed"), num("total_connections_received")
	st.Hits, st.Misses, st.Evicted, st.Expired = num("keyspace_hits"), num("keyspace_misses"), num("evicted_keys"), num("expired_keys")
	st.AOF = info["aof_enabled"] == "1"
	if t := num("rdb_last_save_time"); t > 0 {
		st.LastSave = time.Unix(t, 0)
	}
	st.ChangesSinceSave = num("rdb_changes_since_last_save")
	st.LastSaveOK, st.LastAOFWrite = info["rdb_last_bgsave_status"] == "ok", info["aof_last_write_status"] == "ok"
	st.SlowLog, _ = strconv.ParseInt(strings.TrimSpace(<-slowlog), 10, 64)
	return st, nil
}

// --- keys

// KVKey is one key in a listing: its type, TTL and size.
type KVKey struct {
	Key  string `json:"key"`
	Type string `json:"type"`
	TTL  int64  `json:"ttl"`  // seconds; -1: none
	Size int64  `json:"size"` // bytes for strings, elements otherwise
}

// SizeText is like "12 bytes" or "7 fields".
func (k KVKey) SizeText() string {
	unit := map[string]string{"string": "bytes", "hash": "fields", "list": "items", "set": "members", "zset": "members", "stream": "entries"}[k.Type]
	return strconv.FormatInt(k.Size, 10) + " " + cmpOr(unit, "")
}

// KVPage is one page of a key listing, and the cursor for the next.
type KVPage struct {
	Keys   []KVKey `json:"keys"`
	Cursor string  `json:"cursor"` // "0" at the end
}

// kvScanScript runs one SCAN and returns the keys with their types, TTLs and sizes, as
// JSON.
const kvScanScript = `local r = redis.call('SCAN', ARGV[1], 'MATCH', ARGV[2], 'COUNT', ARGV[3])
local keys = {}
for i, k in ipairs(r[2]) do
  local t = redis.call('TYPE', k)['ok']
  local size = 0
  if t == 'string' then size = redis.call('STRLEN', k)
  elseif t == 'hash' then size = redis.call('HLEN', k)
  elseif t == 'list' then size = redis.call('LLEN', k)
  elseif t == 'set' then size = redis.call('SCARD', k)
  elseif t == 'zset' then size = redis.call('ZCARD', k)
  elseif t == 'stream' then size = redis.call('XLEN', k) end
  keys[i] = {key = k, type = t, ttl = redis.call('TTL', k), size = size}
end
return cjson.encode({cursor = r[1], keys = keys})`

// scanKeys lists keys matching pattern from cursor, about count at a time; SCAN may return
// fewer, so it keeps going until it has count or reaches the end.
func (s *server) scanKeys(ctx context.Context, svc Service, pattern, cursor string, count int) (KVPage, error) {
	page := KVPage{Cursor: cmpOr(cursor, "0")}
	for range 20 {
		out, err := kvDataCommand(ctx, svc, "EVAL", kvScanScript, "0", page.Cursor, cmpOr(pattern, "*"), strconv.Itoa(count))
		if err != nil {
			return page, err
		}
		var r struct {
			Cursor string          `json:"cursor"`
			Keys   json.RawMessage `json:"keys"`
		}
		if err := json.Unmarshal([]byte(out), &r); err != nil {
			return page, err
		}
		var keys []KVKey
		if len(r.Keys) > 0 && r.Keys[0] == '[' { // an empty Lua table encodes as {}
			json.Unmarshal(r.Keys, &keys)
		}
		page.Keys, page.Cursor = append(page.Keys, keys...), r.Cursor
		if page.Cursor == "0" || len(page.Keys) >= count {
			break
		}
	}
	slices.SortFunc(page.Keys, func(a, b KVKey) int { return strings.Compare(a.Key, b.Key) })
	return page, nil
}

// kvReadScript returns a key's type, TTL, and value (the first part of a large one), as
// JSON.
const kvReadScript = `local k = KEYS[1]
local t = redis.call('TYPE', k)['ok']
local v
if t == 'string' then v = redis.call('GETRANGE', k, 0, 65535)
elseif t == 'hash' then v = redis.call('HSCAN', k, 0, 'COUNT', 200)[2]
elseif t == 'list' then v = redis.call('LRANGE', k, 0, 199)
elseif t == 'set' then v = redis.call('SSCAN', k, 0, 'COUNT', 200)[2]
elseif t == 'zset' then v = redis.call('ZRANGE', k, 0, 199, 'WITHSCORES')
elseif t == 'stream' then
  v = {}
  for i, e in ipairs(redis.call('XREVRANGE', k, '+', '-', 'COUNT', 50)) do v[i] = cjson.encode(e) end
end
return cjson.encode({type = t, ttl = redis.call('TTL', k), value = v})`

// KVValue is a key's value, in the field that fits its type.
type KVValue struct {
	Key   string
	Type  string
	TTL   int64
	Value string     // strings
	Items []string   // lists, sets, streams (an entry each)
	Pairs [][]string // hashes (field, value) and sorted sets (member, score)
}

// readKey returns a key's value, or the first part of a large one.
func (s *server) readKey(ctx context.Context, svc Service, key string) (KVValue, error) {
	v := KVValue{Key: key}
	out, err := kvDataCommand(ctx, svc, "EVAL", kvReadScript, "1", key)
	if err != nil {
		return v, err
	}
	var r struct {
		Type  string          `json:"type"`
		TTL   int64           `json:"ttl"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		return v, err
	}
	v.Type, v.TTL = r.Type, r.TTL
	if v.Type == "none" {
		return v, notFoundf("no key %q", key)
	}
	var list []string
	switch v.Type {
	case "string":
		json.Unmarshal(r.Value, &v.Value)
	case "hash", "zset":
		json.Unmarshal(r.Value, &list)
		for i := 0; i+1 < len(list); i += 2 {
			v.Pairs = append(v.Pairs, []string{list[i], list[i+1]})
		}
	default:
		json.Unmarshal(r.Value, &v.Items)
	}
	return v, nil
}

// setKey sets a string key, expiring after ttl seconds if ttl > 0.
func (s *server) setKey(ctx context.Context, svc Service, key, value string, ttl int) error {
	if key == "" {
		return badRequestf("a key, please")
	}
	args := []string{"SET", key, value}
	if ttl > 0 {
		args = append(args, "EX", strconv.Itoa(ttl))
	}
	_, err := kvDataCommand(ctx, svc, args...)
	return err
}

// deleteKey removes a key (UNLINK: its memory is freed in the background).
func (s *server) deleteKey(ctx context.Context, svc Service, key string) error {
	_, err := kvDataCommand(ctx, svc, "UNLINK", key)
	return err
}

// --- the API: GET .../keys?match=&cursor=, GET .../keys/value?key=, PUT .../keys {key, value, ttl},
// DELETE .../keys?key=

// handleKeys lists, reads, sets and deletes keys, by method (see above). Values are
// data, so it's for developers.
func (s *server) handleKeys(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleDeveloper); err != nil { // values are data
		writeErr(w, err)
		return
	}
	svc, err := s.pathService(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	q := r.URL.Query()
	switch r.Method {
	case http.MethodGet:
		if key := q.Get("key"); key != "" {
			v, err := s.readKey(r.Context(), svc, key)
			if err != nil {
				writeErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, v)
			return
		}
		page, err := s.scanKeys(r.Context(), svc, q.Get("match"), q.Get("cursor"), 100)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, page)
	case http.MethodPut, http.MethodPost:
		var req struct {
			Key, Value string
			TTL        int
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, err)
			return
		}
		if err := s.setKey(r.Context(), svc, req.Key, req.Value, req.TTL); err != nil {
			writeErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		if err := s.deleteKey(r.Context(), svc, q.Get("key")); err != nil {
			writeErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// --- the dashboard

// actionSetKey is the dashboard's form for setting a string key.
func (s *server) actionSetKey(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err == nil {
		err = need(r.Context(), roleDeveloper)
	}
	if err == nil {
		ttl, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("ttl")))
		err = s.setKey(r.Context(), svc, r.FormValue("key"), r.FormValue("value"), ttl)
	}
	done(w, r, pathURL(r)+"#keys", err, "Saved "+r.FormValue("key")+".")
}

// actionDeleteKey is the dashboard's delete button for a key.
func (s *server) actionDeleteKey(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err == nil {
		err = need(r.Context(), roleDeveloper)
	}
	if err == nil {
		err = s.deleteKey(r.Context(), svc, r.FormValue("key"))
	}
	done(w, r, pathURL(r)+"#keys", err, "Deleted "+r.FormValue("key")+".")
}
