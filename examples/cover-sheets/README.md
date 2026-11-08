# Initech Cover Sheets (Node + Postgres)

Did you get the memo? Generates printable cover sheets for TPS reports.

- Pick a TPS report from the database shared with `tps-reports` (or type the details by hand)
- Choose a template (classic, urgent hazard-stripe, Lumbergh memo edition) and paper (A4 / Letter)
- Get a print-optimised page (`@page` size + `@media print`) with a barcode-ish SVG of the sheet
  serial and the "new cover sheet" memo reminder
- History of every sheet generated (table `cover_sheets`), plus a count of reports still without one

Node 22+, one dependency (`pg`). Runs the same `schema.sql` as tps-reports (keep the two copies
identical) under advisory lock 7357, and seeds two sample sheets when `cover_sheets` is empty.
Starts listening immediately, then retries the database for up to 90 s (pages return 503 meanwhile).

## Pages / endpoints
| Route | |
|---|---|
| `GET /` | history |
| `GET /new?report={id}` | form (report preselected) |
| `POST /sheets` | generate (`report_id` or `title/author/department/period/priority`, `template`, `paper`) |
| `GET /sheets/{id}` | the printable sheet |
| `GET /api/sheets` | JSON |
| `GET /healthz` | `{"ok":true,"checks":{"postgres":"ok","schema":"ok"}}`, 503 when the database is down |

## Env
- `DATABASE_URL` (required): the same Postgres as tps-reports.
- `TPS_REPORTS_PUBLIC_URL` (optional): public URL of tps-reports, for links back to reports.
- `PORT` (default 8080).
