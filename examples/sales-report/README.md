# sales-report

Acme Storefront's daily sales report (Python cron job: it runs and exits). Start it with `python main.py`, and create the service with `--cron` (e.g. `0 1 * * *`). It shares the Postgres database and `schema.sql` with the other storefront apps.

Each run computes figures for yesterday (UTC) and for today so far:
- revenue (paid and shipped orders)
- orders placed, paid, pending and failed
- items sold and average order
- the top 5 products

It upserts one row per day into `daily_reports` (today's row has `partial = true`), prints a readable summary plus a low-stock list, and exits 0. It exits 1, with a one-line reason, on failure. It waits up to 90 s for the database. The shop's `/admin` page shows these reports.

## Env

| Var | | |
|---|---|---|
| `DATABASE_URL` | required | Postgres (shared) |

Dependencies are pinned in `requirements.txt` (psycopg 3 with its binary build).
