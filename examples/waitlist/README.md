# Globex waitlist (Bun + SQLite)

The early-access waitlist for Globex Lens. People sign up (email, name, company, role), see their
position, and get a referral link: every friend who joins with it moves them up 5 places. An admin
page lists signups and exports them as CSV. No dependencies: `Bun.serve` + `bun:sqlite`.

Data lives in `$DATA_DIR/waitlist.sqlite` (WAL mode). On first start it seeds 8 sample signups.

## Pages and endpoints

| Path | What |
|---|---|
| `GET /` | Landing page with the signup form (`?ref=CODE` also works) |
| `GET /r/:code` | Referral link: the signup form, credited to `code` |
| `POST /join` | Create a signup, then 303 to `/s/:code`. Each form carries a single-use token, so a double click or resubmit lands on the same signup instead of erroring or creating a second one; an email already on the list goes to its spot |
| `GET /s/:code` | "You're #42": position, people ahead, referral link, referral count |
| `GET/POST /position` | Look up your spot by email |
| `GET /api/position?email=…` or `?code=…` | JSON `{position,total,referrals,referral_url}` |
| `GET /admin` | Signups table with search (needs `ADMIN_TOKEN`; sign in with the form, `?token=`, or `Authorization: Bearer`) |
| `GET /admin/export.csv` | CSV export of all signups |
| `GET /healthz` | `{"ok":true,"checks":{"sqlite":"ok"}}`, 503 if the database can't be opened |

## Environment

| Var | Required | Notes |
|---|---|---|
| `PORT` | no | default 8080 |
| `DATA_DIR` | yes in production | directory on the volume (e.g. `/data`); defaults to `./data` |
| `ADMIN_TOKEN` | no | enables `/admin`; without it the admin pages return 404 |
| `PUBLIC_URL` | no | base for referral links; falls back to `TARMAC_PUBLIC_URL`, then the request's host |

## Volume

Mount a volume at `/data` and set `DATA_DIR=/data`.

## Run locally

```sh
DATA_DIR=./data ADMIN_TOKEN=secret bun run server.ts
```

Railpack detects Bun from `"packageManager": "bun@1.2.22"` and starts it with `bun run start`.
There are no dependencies, so there is no `bun.lock`.
