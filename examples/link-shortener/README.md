# Globex Links (Deno + Deno KV)

A link shortener: paste a URL, optionally choose a custom slug, get a short link with a QR code,
click count and last-clicked time. `/admin` lists every link with its stats and lets you delete
links. Data is stored with Deno KV (SQLite-backed) at `$DATA_DIR/links.kv`. On first start it
seeds four sample links.

## Pages and endpoints

| Path | What |
|---|---|
| `GET /` | Create form (URL, optional custom slug, optional note) |
| `POST /links` | Create (form post) → 303 to `/l/:slug`. Re-submitting the same slug + URL shows the existing link instead of failing |
| `GET /:slug` | 302 to the destination, counts the click (`HEAD` doesn't count) |
| `GET /l/:slug` | Stats page: short URL, destination, clicks, last clicked, QR code |
| `GET /l/:slug/qr.svg` | QR code as SVG |
| `GET /admin` | All links (needs `ADMIN_TOKEN`; sign in with the form or `Authorization: Bearer …`) |
| `POST /admin/delete` | Delete a link and its stats |
| `POST /api/links` | JSON `{url, slug?, note?}` → 201 with the link and `short_url` |
| `GET /api/links` | JSON list (admin token required) |
| `GET /healthz` | `{"ok":true,"checks":{"kv":"ok"}}`, 503 if KV can't be opened |

Reserved slugs: `admin`, `api`, `healthz`, `l`, `new`, `static`.

## Environment

| Var | Required | Notes |
|---|---|---|
| `PORT` | no | default 8080 |
| `DATA_DIR` | yes in production | directory on the volume (e.g. `/data`); defaults to `./data` |
| `ADMIN_TOKEN` | no | enables `/admin` and `GET /api/links` |
| `PUBLIC_URL` | no | base for short URLs and QR codes; falls back to `TARMAC_PUBLIC_URL`, then the request's host |

## Volume

Mount a volume at `/data` and set `DATA_DIR=/data`.

## Notes

- Deno KV is still behind a flag; `deno.json` turns it on with `"unstable": ["kv"]`, so Railpack's
  start command (`deno run --allow-all main.ts`) works without extra flags.
- One dependency, `npm:qrcode` (pinned in `deno.json`, locked in `deno.lock`).

## Run locally

```sh
DATA_DIR=./data ADMIN_TOKEN=secret deno task start
```
