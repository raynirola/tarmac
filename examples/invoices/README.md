# invoices (Acme billing)

Python Flask app on MySQL: customers, invoices with line items (quantity × unit price, a
tax rate), totals, statuses draft → sent → paid (or void), a printable invoice and the
email outbox. Part of the Acme billing flow: **invoices → payments → billing-mailer**.

Sent invoices show a **Pay** link to the payments app (`PAYMENTS_PUBLIC_URL/pay/<number>`).
After a card payment, billing-mailer marks the invoice paid and writes a receipt into the
`emails` table, which shows up on the Outbox page.

The app owns the schema (`schema.py`: customers, invoices, line_items, payments, emails and
the `invoice_totals` view); billing-mailer runs the same statements so either can start
first. Sample customers and invoices are inserted when the tables are empty.

## Pages and endpoints

| Path | What |
| --- | --- |
| `GET /` | Invoices with status filters, search and totals (outstanding, overdue, paid in 30 days) |
| `GET/POST /invoices/new` | New invoice (draft) with line items |
| `GET /invoices/<number>` | Invoice, payments, emails, actions (send, record offline payment, void) |
| `GET/POST /invoices/<number>/edit` | Edit a draft |
| `POST /invoices/<number>/status` | `action=send`, `mark_paid` or `void` |
| `GET /invoices/<number>/print` | Printable invoice |
| `GET/POST /customers` | Customers and a form to add one |
| `GET /outbox` | Invoice and receipt emails, newest first |
| `GET /api/invoices/<number>` | JSON for the payments app: `number, status, customer_name, currency, total, amount_due, amount_due_cents, due_date, payable` |
| `GET /healthz` | `{"ok":true,"checks":{"mysql":"ok"}}`, 503 while MySQL is down or the schema isn't ready |

## Environment

| Variable | | |
| --- | --- | --- |
| `DATABASE_URL` | required | `mysql://user:pass@host:3306/db` (the MySQL engine's `DATABASE_URL`) |
| `PAYMENTS_PUBLIC_URL` | optional | public URL of the payments app (`${{payments.TARMAC_PUBLIC_URL}}`); without it there's no Pay link |
| `CURRENCY` | optional | ISO code, default `USD` |
| `PORT` | | set by the platform |

No volume. Railpack runs `gunicorn main:app`; `gunicorn.conf.py` sets one worker with 4 threads.
