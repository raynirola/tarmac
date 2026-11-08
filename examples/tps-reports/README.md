# Initech TPS Reports (PHP + Postgres)

Submit, find and review TPS reports. Yeah, if you could go ahead and put a cover sheet on those, that would be great.

- Submit reports (title, author, department, period, priority, body)
- List, filter (status, department, priority, period) and search (title/body/author)
- Review workflow: `submitted -> reviewed -> approved`, or `sent back` (comment required) from either step;
  sent-back reports can be revised and resubmitted. Every step is recorded with actor, comment and time.
- Dashboard: counts per status, review queue by priority, recent activity, per-department totals.

Plain PHP 8.3+ with PDO (`pdo_pgsql`), no framework. `index.php` is the front controller (Railpack's
PHP provider serves it with FrankenPHP/Caddy `php_server`, which falls back to `index.php`).
`composer.json` declares `ext-pdo_pgsql` so Railpack installs the extension; there are no packages.

Shares its database with `examples/cover-sheets`. Both apps run the identical `schema.sql`
(`src/schema.sql` here) under Postgres advisory lock 7357; this app seeds sample reports when
`tps_reports` is empty.

## Pages / endpoints
| Route | |
|---|---|
| `GET /` | dashboard |
| `GET /reports?q=&status=&department=&priority=&period=` | list / filter / search |
| `GET /reports/new`, `POST /reports` | submit |
| `GET /reports/{id}` | view, review form, history |
| `POST /reports/{id}/review` | `action=review|approve|send_back|resubmit`, `actor`, `comment` |
| `GET/POST /reports/{id}/edit` | revise a sent-back report (resubmits it) |
| `GET /api/reports`, `GET /api/reports/{id}` | JSON |
| `GET /healthz` | `{"ok":true,"checks":{"postgres":"ok"}}`, 503 when the database is down |

## Env
- `DATABASE_URL` (required): `postgres://user:pass@host:5432/db` (postgres engine). `?sslmode=` is honoured.
- `COVER_SHEETS_PUBLIC_URL` (optional): public URL of cover-sheets; adds "Print cover sheet" links.
- `PORT`: set by the platform (Railpack's Caddyfile listens on it).

PHP has no start hook, so the first request after boot connects (retrying up to 20 s while the
database wakes) and creates the schema; a marker file in the temp dir skips that afterwards.

## Local run
```sh
php -S 0.0.0.0:8080 index.php   # needs pdo_pgsql
```
