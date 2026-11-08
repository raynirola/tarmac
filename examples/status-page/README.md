# Globex Status (.NET 8 minimal API)

An uptime monitor with a public status page. It checks a list of URLs every `CHECK_SECONDS`,
and shows each one's current state, response time (last 60 checks), 24h uptime as 48 half-hour
bars, and incidents. An incident opens after 2 failed checks in a row and resolves on the next
success. A check fails on a connection error, a 10s timeout or an HTTP status ≥ 400.

History (24h of checks, 7 days of incidents) is kept in memory and, when `DATA_DIR` is set,
written to `$DATA_DIR/status-history.json` after every round so restarts keep it.

If `MONITOR_URLS` is empty, it monitors its own `/healthz` and the page explains how to configure it.

## Pages and endpoints

| Path | What |
|---|---|
| `GET /` | Status page (auto-refreshes) |
| `GET /api/status` | JSON: overall state, per-monitor status/uptime/bars/recent response times, incidents |
| `GET /healthz` | `{"ok":true,"checks":{"checker":"ok","storage":"ok"}}`; 503 if the check loop stalls or history can't be saved. Monitored sites being down does not make this unhealthy |

## Environment

| Var | Required | Notes |
|---|---|---|
| `PORT` | no | default 8080 |
| `MONITOR_URLS` | no | comma-separated; each entry `url` or `Name=url`, e.g. `Website=https://globex.example,API=http://api:8080/healthz`. A bare host gets `https://` |
| `CHECK_SECONDS` | no | default 30 (5–3600) |
| `DATA_DIR` | no | directory on a volume (e.g. `/data`) to keep history across restarts |

## Volume

Optional: mount a volume at `/data` and set `DATA_DIR=/data`.

## Memory

Built with workstation, non-concurrent GC and invariant globalization (see the `.csproj`), so it
idles at a few tens of MB.

## Run locally

```sh
docker run --rm -p 8080:8080 -v "$PWD":/src -w /src -e MONITOR_URLS="Example=https://example.com" mcr.microsoft.com/dotnet/sdk:8.0 dotnet run
```
