# analytics-rollup: Acme Analytics roll-up job (Python cron)

Runs once and exits (deploy as a cron service, e.g. every 5 minutes). Reads new events from the
ingest's Redis stream `an:events` after the checkpoint stored in MongoDB, aggregates them per hour
into MongoDB (upserts with `$inc`), saves the checkpoint, trims the processed entries from the
stream and prints a summary:

    rolled up 7 events (5 pageviews, 2 custom events) for 2 site(s): acme-shop, blog.example in 0.012s; checkpoint 1794142828505-0, 0 left in stream

Start: `python main.py` (Railpack detects it). Exit code 0 on success, non-zero if Redis/MongoDB
stay unreachable for ~90s.

## Collections

`hourly_sites` (pageviews, custom events, unique visitors from the ingest's hourly HyperLogLog),
`hourly_pages`, `hourly_referrers`, `hourly_events`, `sites`, `rollup_state` (checkpoint).
The first run against an empty database also inserts a week of sample hourly data for `acme-shop`
(once ever, marked in `rollup_state`).

A Redis lock (`an:rollup:lock`) stops this job and the dashboard's "Run roll-up now" button from
running at the same time. `rollup.py` is shared with analytics-dashboard by copy: keep both
copies identical.

## Env

| var | |
|---|---|
| `REDIS_URL` | required, the same Redis the ingest writes to |
| `MONGODB_URI` | required, `mongodb://user:pass@host:27017/db` (database from the URI, default `analytics`) |

No volume.
