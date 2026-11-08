# shop

Acme Storefront's customer-facing shop (Node, Postgres + Valkey). One of five apps sharing one Postgres database: `shop`, `storefront-api`, `order-worker` and `sales-report` all run the same `schema.sql` (tables `products`, `orders`, `order_items`, `daily_reports`) on start, so whichever starts first creates it, with sample products and a few past orders.

Customers browse the catalog (categories, search), open product pages (each product gets generated SVG art, so no image files are needed), fill a cart kept in Valkey (key `cart:<cookie id>`, 14-day expiry) and check out with their name, email and address. Checkout creates a `pending` order with its items. `/orders/<id>` follows the order-worker as it moves the order to paid and then shipped, refreshing itself every few seconds.

## Pages

| Path | What |
|---|---|
| `/` | Catalog. `?q=` searches, `?category=` filters |
| `/products/<id>` | Product page, add to cart |
| `/art/<id>.svg` | Generated product art |
| `/cart` | Cart: change quantities, remove items |
| `/checkout` | Checkout form; POST creates the order |
| `/orders/<id>` | Order status and progress. The full address is shown only to the browser that placed the order, or to an admin |
| `/admin` | Add and edit products and stock, see recent orders (cancel pending ones) and the daily reports. Protected by `ADMIN_TOKEN` when it is set |
| `/healthz` | `{"ok":true,"checks":{"postgres":"ok","cache":"ok"}}`; 503 when either is down |

## Env

| Var | | |
|---|---|---|
| `DATABASE_URL` | required | Postgres (shared with the other storefront apps) |
| `REDIS_URL` | required | Valkey/Redis, for carts |
| `ADMIN_TOKEN` | optional | Protects `/admin`. If unset, the admin page is open to anyone and says so |
| `STORE_NAME` | optional | Default `Acme Storefront` |
| `CURRENCY` | optional | ISO code used to format prices, default `USD` |
| `API_PUBLIC_URL` | optional | storefront-api's public URL. When set, products that have an uploaded image show it, falling back to the SVG art |
| `PORT` | optional | Default 8080 |

The shop waits up to 90 s for Postgres and Valkey on start. If Valkey goes away, the catalog keeps working, cart pages show a clear error, and `/healthz` returns 503.
