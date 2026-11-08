# analytics-dashboard: Acme Analytics dashboard (Python FastAPI)

Server-rendered dashboard for the events collected by **ingest** and aggregated by
**analytics-rollup**. Works without JavaScript (JS only refreshes the live panel).

## Pages

| | |
|---|---|
| `GET /` | Sites list: 24h pageviews and visits, a sparkline, live visitor count, roll-up status |
| `GET /sites/{site}?range=24h\|7d` | Pageviews per hour (inline SVG bars + visitors line), KPIs, top pages, top referrers, custom events, and a "Live now" panel read straight from Redis (visitors in the last 5 min, per-minute pageviews for the last 30 min, events awaiting roll-up) |
| `GET /sites/{site}/live.json` | Live panel data (used by the 10s refresh) |
| `POST /rollup` | "Run roll-up now": runs the same aggregation as the cron in-process, then redirects back with a summary |
| `GET /healthz` | `{"ok":true,"checks":{"mongodb":"ok","redis":"ok"}}`, 503 if either is down |

On first start it creates indexes and inserts a week of sample hourly data for `acme-shop`
(once ever), so the charts aren't empty. `rollup.py` is a copy of the one in analytics-rollup.

## Env

| var | |
|---|---|
| `MONGODB_URI` | required, same database as analytics-rollup |
| `REDIS_URL` | required, the ingest's Redis |
| `INGEST_PUBLIC_URL` | optional, the ingest's public URL; adds "Demo site" links to its `/demo` shop |
| `PORT` | default 8080 (Railpack starts `uvicorn main:app --port $PORT`) |

No volume.
