# storefront-api

JSON REST API over Acme Storefront's data (Go, Postgres + S3). It shares the Postgres database and `schema.sql` with `shop`, `order-worker` and `sales-report`. Product images are stored in the S3 bucket. `GET /` serves a page documenting every endpoint, with curl examples.

## Endpoints

| Method and path | What |
|---|---|
| `GET /products` | List products. Filters: `category`, `q`, `in_stock=true`, `limit` |
| `GET /products/{id}` | One product |
| `POST /products` | Create. `name` and `price_cents` are required; `sku`, `category`, `description`, `stock` are optional |
| `PUT` or `PATCH /products/{id}` | Update the fields you send |
| `PUT` or `POST /products/{id}/image` | Upload an image (raw body, or multipart field `image`; at most 10 MB) to S3 at `products/<id>/image` |
| `GET /products/{id}/image` | Streams the image from S3 |
| `GET /orders` | Newest first. Filters: `status` (pending, paid, shipped, failed, cancelled), `limit`, `offset` |
| `GET /orders/{id}` | One order, with its items |
| `GET /stats` | Revenue (paid and shipped orders), today's revenue, average order, counts by status, last 7 days, top products, low-stock count |
| `GET /healthz` | `checks.postgres`, `checks.s3`; 503 when either is down |

Writes need `Authorization: Bearer $API_TOKEN` when `API_TOKEN` is set. Errors are returned as `{"error": "..."}` with a matching status code (400, 401, 404, 409, 413, 415, 422).

## Env

| Var | | |
|---|---|---|
| `DATABASE_URL` | required | Postgres (shared) |
| `S3_ENDPOINT`, `S3_BUCKET`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | required for images | Uses path-style addressing. The bucket must already exist. Without S3, everything else still works, but the image endpoints return 503 and `/healthz` reports S3 as down |
| `AWS_DEFAULT_REGION` | optional | Default `us-east-1` |
| `API_TOKEN` | optional | Bearer token for writes; if unset, writes are open |
| `PORT` | optional | Default 8080 |
