# ingest: Acme Analytics collector (Rust, Redis)

Receives pageviews and custom events from websites and stores them in Redis. Part of a
three-app analytics demo: **ingest** (this) -> **analytics-rollup** (cron) -> **analytics-dashboard**.

Privacy: no cookies, no raw IPs or user agents stored. A visitor is
`sha256(daily salt + site + IP + user agent)` truncated to 16 hex chars; the salt is random,
kept in Redis and rotated daily, so visitors can't be followed across days. Query strings are
stripped from paths, referrers are reduced to their host. Bot user agents are ignored.

## Pages and endpoints

| | |
|---|---|
| `GET /` | What this is, the snippet to copy (with this service's own URL), stream stats |
| `GET /demo`, `/demo/...` | A small demo shop that embeds the snippet as site `acme-shop`; links simulate referrers (`?ref=`), "Add to cart" sends a custom event |
| `GET /t.js` | Tracking snippet: `<script defer src="https://<ingest>/t.js" data-site="my-site"></script>`. Sends a pageview with `navigator.sendBeacon`; `acmeAnalytics.track("signup")` sends custom events; `?ref=` / `?utm_source=` override the referrer |
| `POST /e` | JSON `{"site","path","referrer","event"?}` (any content type, so sendBeacon's text/plain works). 202 on success, 400 on bad input, 503 when Redis is down |
| `GET /p.gif?site=&path=&ref=&event=` | 1x1 pixel for no-JS tracking |
| `GET /healthz` | `{"ok":true,"checks":{"redis":"ok"}}`, 503 when Redis is down |

`/e` and `/p.gif` send CORS headers (`Access-Control-Allow-Origin: *`) and answer `OPTIONS`.

## Redis keys

- `an:events`: stream of raw events (`ts site path ref event vid`), capped with `XADD MAXLEN ~ STREAM_MAXLEN`. The roll-up trims what it has processed.
- `an:pv:{site}:{minute}`: pageviews per minute (2h TTL), `an:active:{site}`: sorted set of visitor hashes seen in the last 5 minutes (10 min TTL), `an:uv:{site}:{hour}`: HyperLogLog of hourly unique visitors (3 day TTL), `an:sites`: set of site ids, `an:salt:{day}`: the daily salt (2 day TTL).

## Env

| var | |
|---|---|
| `REDIS_URL` | required, `redis://user:pass@host:6379` (redis or valkey engine) |
| `STREAM_MAXLEN` | optional, approximate cap on the raw event stream, default 100000 |
| `PORT` | default 8080 |

No volume. Retries Redis for ~90s on start. Railpack builds it with Rust 1.88 (`rust-version` in Cargo.toml); release binary is ~2 MB and uses a few MB of RAM.
