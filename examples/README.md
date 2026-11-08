# Examples

Twenty small but working apps, one or more per runtime tarmac builds, grouped the way `just seed` deploys them: three fictional companies whose services use the databases, queues, buckets and volumes tarmac gives them, and call each other over the environment's private network. Each folder has a README with its pages, endpoints and variables.

Every app listens on `$PORT`, answers `GET /healthz` with the state of what it depends on (`{"ok":true,"checks":{...}}`, 503 when something is down), waits for its databases at start, makes its own schema, and fills it with sample data the first time. Everything but `intranet` (its own `Dockerfile`) is built by [Railpack](https://railpack.com)'s auto-detection.

Deploy one with `tarmac deploy examples/<name>`, attaching what it needs (see its README); `just seed` deploys them all, wired together (see the README's Demo data).

## Acme: storefront (`storefront` project)

| App | Runtime | What it is | Uses |
|---|---|---|---|
| `shop` | Node | The shop: catalog, search, cart, checkout, order tracking, an admin for products, stock, orders and reports | Postgres, Valkey (carts) |
| `storefront-api` | Go | JSON API over the shop's data, with product images in a bucket | Postgres, S3 (SeaweedFS) |
| `order-worker` | Node, worker | Charges pending orders, takes stock, ships them | Postgres |
| `sales-report` | Python, cron job | Yesterday's and today's revenue and top products, saved for the shop's admin | Postgres |
| `file-drop` | Node | File sharing: upload, download, share links | A volume |

## Acme: billing (`billing` project)

| App | Runtime | What it is | Uses |
|---|---|---|---|
| `invoices` | Python, Flask | Customers, invoices with line items, printable invoices, the receipts outbox | MySQL |
| `payments` | Ruby, Rack | Checkout page for an invoice (test cards only); queues the payment | RabbitMQ, `invoices` over the private network |
| `billing-mailer` | Node, worker | Takes payments off the queue, marks invoices paid, writes receipts | RabbitMQ, MySQL |

## Acme: analytics (`analytics` project)

| App | Runtime | What it is | Uses |
|---|---|---|---|
| `ingest` | Rust | Privacy-friendly pageview collector: tracking snippet, pixel, live counters, a demo site | Redis |
| `analytics-rollup` | Python, cron job | Rolls the raw events up into hourly stats | Redis, MongoDB |
| `analytics-dashboard` | Python, FastAPI | Pageviews, visitors, top pages and referrers, live now | MongoDB, Redis |

## Globex (`marketing-site` and `platform` projects)

| App | Runtime | What it is | Uses |
|---|---|---|---|
| `marketing-site` | Static HTML (Caddy) | A product's marketing site: home, pricing, changelog, about | — |
| `waitlist` | Bun | Waitlist signups with referral links that move you up, admin and CSV export | SQLite on a volume |
| `accounts` | Java 21 | User accounts: sign up, sign in, sessions, profiles, a token API | Postgres |
| `chat` | Elixir (Plug, Bandit) | Real-time chat rooms over WebSockets | — |
| `link-shortener` | Deno | Short links with custom slugs, click counts and QR codes | Deno KV on a volume |
| `status-page` | .NET 8 | Uptime monitor and status page for a list of URLs | A volume (history) |

## Initech (`tps-reports` project)

| App | Runtime | What it is | Uses |
|---|---|---|---|
| `tps-reports` | PHP | TPS reports with a review workflow and a dashboard | Postgres |
| `cover-sheets` | Node | Printable cover sheets for those reports | Postgres (shared) |
| `intranet` | Python, its own `Dockerfile` | Employee directory, notices board, lost and found | SQLite on a volume |
