# Initech Intranet (Python stdlib + SQLite, own Dockerfile)

- Employee directory: name, title, department, desk, extension, birthday; add / edit / remove; search
- Department pages with everyone's desk and extension
- Notices board: posts with a last day; expired notices drop off the board (viewable on request); pinning
- Lost & found ("where's my stapler?"): report lost or found items, mark found / back with owner
- Home: current notices, birthdays in the next 30 days, open lost-and-found items

Python standard library only (`wsgiref` with a threading server, `sqlite3`). Built from its own
`Dockerfile` (python:3.12-slim, runs as non-root user `initech`, uid 10001). Seeds sample data on
first start.

## Pages / endpoints
`/`, `/people?q=&department=`, `/people/new`, `/people/{id}`, `/people/{id}/edit`, `POST /people/{id}/delete`,
`/departments`, `/departments/{name}`, `/notices` (`?expired=1`), `POST /notices/{id}/delete`,
`/lost-and-found?status=lost|found|returned`, `POST /lost-and-found/{id}/status`, `/api/people`,
`/healthz` (`{"ok":true,"checks":{"sqlite":"ok","data_dir":"ok"}}`, 503 otherwise).

## Env / volume
- `DATA_DIR` (default `/data`): directory for `intranet.db`. Mount a volume there (writable by uid 10001).
- `PORT` (default 8080).
