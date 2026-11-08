"""Acme Analytics dashboard.

Charts and top lists come from the hourly aggregates in MongoDB (written by analytics-rollup or the
"Run roll-up now" button); the "live now" panel reads the ingest's Redis counters directly.
Env: MONGODB_URI, REDIS_URL, INGEST_PUBLIC_URL (optional), PORT.
"""

import datetime as dt
import os
import threading
from contextlib import asynccontextmanager
from html import escape
from urllib.parse import quote

from fastapi import FastAPI, Request
from fastapi.responses import HTMLResponse, JSONResponse, RedirectResponse

import rollup

UTC = dt.timezone.utc
INGEST_URL = os.environ.get("INGEST_PUBLIC_URL", "").rstrip("/")
deps = {}


@asynccontextmanager
async def lifespan(_app):
    def init():
        r, db = rollup.connect()
        rollup.ensure_schema(db)
        if rollup.seed_if_needed(db):
            print(f"seeded a week of sample data for {rollup.SEED_SITE}", flush=True)
        deps.update(r=r, db=db)

    t = threading.Thread(target=init)
    t.start()
    t.join()
    if not deps:
        raise RuntimeError("could not reach MongoDB/Redis")
    yield


app = FastAPI(lifespan=lifespan, docs_url=None, redoc_url=None, openapi_url=None)


# ---------- data ----------


def now_hour():
    return dt.datetime.now(UTC).replace(minute=0, second=0, microsecond=0)


def known_sites():
    db, r = deps["db"], deps["r"]
    sites = {d["_id"] for d in db.sites.find({}, {"_id": 1})}
    try:
        sites |= set(r.smembers("an:sites"))
    except Exception:  # noqa: BLE001
        pass
    return sorted(sites)


def hourly_series(site, hours):
    end = now_hour()
    start = end - dt.timedelta(hours=hours - 1)
    rows = {
        d["hour"]: d
        for d in deps["db"].hourly_sites.find({"site": site, "hour": {"$gte": start}}, {"hour": 1, "pageviews": 1, "visitors": 1})
    }
    out = []
    for i in range(hours):
        h = start + dt.timedelta(hours=i)
        d = rows.get(h, {})
        out.append((h, d.get("pageviews", 0), d.get("visitors", 0)))
    return out


def top(coll, site, since, field, metric="pageviews", limit=10):
    return list(
        deps["db"][coll].aggregate(
            [
                {"$match": {"site": site, "hour": {"$gte": since}}},
                {"$group": {"_id": f"${field}", "n": {"$sum": f"${metric}"}}},
                {"$sort": {"n": -1, "_id": 1}},
                {"$limit": limit},
            ]
        )
    )


def live(site):
    """Live counters straight from Redis (not yet rolled up). None when Redis is down."""
    r = deps["r"]
    try:
        now_ms = int(dt.datetime.now(UTC).timestamp() * 1000)
        minute = now_ms // 60000
        p = r.pipeline(transaction=False)
        p.zcount(f"an:active:{site}", now_ms - 5 * 60 * 1000, "+inf")
        p.mget([f"an:pv:{site}:{m}" for m in range(minute - 29, minute + 1)])
        p.xlen(rollup.STREAM)
        active, per_min, pending = p.execute()
        per_min = [int(v or 0) for v in per_min]
        return {"active": active, "per_minute": per_min, "last30": sum(per_min), "pending": pending}
    except Exception:  # noqa: BLE001
        return None


# ---------- rendering ----------

CSS = """
*{box-sizing:border-box}body{margin:0;font:15px/1.5 system-ui,-apple-system,Segoe UI,Roboto,sans-serif;color:#0f172a;background:#f8fafc}
header{background:#2563eb;color:#fff}header .in{max-width:1080px;margin:0 auto;padding:14px 20px;display:flex;align-items:center;gap:14px;flex-wrap:wrap}
header a{color:#fff;text-decoration:none}.logo{font-weight:700;font-size:18px}header nav{margin-left:auto;display:flex;gap:16px;flex-wrap:wrap}
main{max-width:1080px;margin:0 auto;padding:22px 20px 48px}h1{font-size:26px;margin:0}h2{font-size:16px;margin:0 0 10px}
a{color:#2563eb}.muted{color:#64748b}.small{font-size:13px}
.card{background:#fff;border:1px solid #e2e8f0;border-radius:12px;padding:16px 18px}
.grid{display:grid;gap:14px}.g2{grid-template-columns:repeat(auto-fit,minmax(300px,1fr))}.g4{grid-template-columns:repeat(auto-fit,minmax(150px,1fr))}
.kpi b{display:block;font-size:26px;font-variant-numeric:tabular-nums}.kpi span{color:#64748b;font-size:13px}
.top{display:flex;align-items:center;gap:12px;flex-wrap:wrap;margin-bottom:16px}.top .sp{flex:1}
.btn{display:inline-block;background:#2563eb;color:#fff;border:0;border-radius:8px;padding:9px 14px;font:inherit;font-weight:600;text-decoration:none;cursor:pointer}
.btn.alt{background:#eff6ff;color:#1d4ed8}.seg a{padding:6px 12px;border:1px solid #cbd5e1;text-decoration:none;color:#334155;background:#fff}
.seg a:first-child{border-radius:8px 0 0 8px}.seg a:last-child{border-radius:0 8px 8px 0;border-left:0}.seg a.on{background:#2563eb;border-color:#2563eb;color:#fff}
table{width:100%;border-collapse:collapse}td{padding:6px 0;border-top:1px solid #f1f5f9;vertical-align:middle}td.n{text-align:right;font-variant-numeric:tabular-nums;width:70px}
.bar{position:relative}.bar i{position:absolute;inset:3px auto 3px 0;background:#dbeafe;border-radius:4px;z-index:0}.bar span{position:relative;z-index:1;padding-left:6px;word-break:break-all}
.flash{background:#ecfdf5;border:1px solid #a7f3d0;color:#065f46;padding:10px 14px;border-radius:8px;margin-bottom:14px}
.err{background:#fef2f2;border-color:#fecaca;color:#991b1b}.live{border-color:#bfdbfe;background:#f8fbff}
.dot{display:inline-block;width:9px;height:9px;border-radius:50%;background:#22c55e;margin-right:6px;box-shadow:0 0 0 3px #dcfce7}
.site{display:block;text-decoration:none;color:inherit}.site:hover{border-color:#93c5fd}
svg text{font:11px system-ui,sans-serif;fill:#64748b}.empty{padding:28px;text-align:center;color:#64748b}
"""


def page(title, body, flash=None):
    demo = f'<a href="{escape(INGEST_URL)}/demo">Demo site &#8599;</a>' if INGEST_URL else ""
    fl = ""
    if flash:
        cls = "flash err" if flash.startswith("!") else "flash"
        fl = f'<div class="{cls}">{escape(flash.lstrip("!"))}</div>'
    return HTMLResponse(
        f"""<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{escape(title)}</title><style>{CSS}</style></head><body>
<header><div class="in"><a class="logo" href="/">&#9650; Acme Analytics</a><nav><a href="/">Sites</a>{demo}</nav></div></header>
<main>{fl}{body}</main></body></html>"""
    )


def rollup_form(next_path):
    return (
        f'<form method="post" action="/rollup" style="margin:0"><input type="hidden" name="next" value="{escape(next_path)}">'
        '<button class="btn" type="submit">Run roll-up now</button></form>'
    )


def nice_max(v):
    """Smallest 4 * step >= v where step is 1, 1.5, 2, 2.5 or 5 times a power of ten (clean gridlines)."""
    mag = 1
    while True:
        for m in (1, 1.5, 2, 2.5, 5) if mag >= 10 else (1, 2, 5):
            if 4 * m * mag >= v:
                return int(4 * m * mag)
        mag *= 10


def chart(series, daily_labels):
    """Server-rendered SVG: pageview bars per hour, visitors as a line."""
    W, H, L, B, T = 720, 220, 40, 24, 10
    pw, ph = W - L - 8, H - B - T
    ymax = nice_max(max([p for _, p, _ in series] + [1]))
    n = len(series)
    bw = pw / n
    out = [f'<svg viewBox="0 0 {W} {H}" width="100%" role="img" aria-label="Pageviews per hour">']
    for i in range(5):
        v = ymax * i / 4
        y = T + ph - ph * i / 4
        out.append(f'<line x1="{L}" x2="{W - 8}" y1="{y:.1f}" y2="{y:.1f}" stroke="#e2e8f0"/>')
        out.append(f'<text x="{L - 6}" y="{y + 4:.1f}" text-anchor="end">{int(v)}</text>')
    pts = []
    for i, (h, pv, vis) in enumerate(series):
        x = L + i * bw
        bh = ph * pv / ymax
        label = f"{h:%a %d %b %H:00} UTC: {pv} pageviews, {vis} visitors"
        out.append(
            f'<rect x="{x + bw * 0.12:.1f}" y="{T + ph - bh:.1f}" width="{max(bw * 0.76, 1):.1f}" height="{bh:.1f}" '
            f'rx="{min(3, bw / 4):.1f}" fill="#2563eb"><title>{label}</title></rect>'
        )
        pts.append(f"{x + bw / 2:.1f},{T + ph - ph * vis / ymax:.1f}")
        if (daily_labels and h.hour == 0) or (not daily_labels and h.hour % 3 == 0):
            text = f"{h:%a %d}" if daily_labels else f"{h:%H:00}"
            out.append(f'<text x="{x + bw / 2:.1f}" y="{H - 6}" text-anchor="middle">{text}</text>')
    out.append(f'<polyline points="{" ".join(pts)}" fill="none" stroke="#f59e0b" stroke-width="2" stroke-linejoin="round"/>')
    out.append("</svg>")
    return "".join(out)


def spark(values, w=240, h=40, color="#2563eb"):
    m = max(values + [1])
    n = len(values)
    if n < 2:
        return ""
    pts = " ".join(f"{i * w / (n - 1):.1f},{h - 2 - (h - 4) * v / m:.1f}" for i, v in enumerate(values))
    return (
        f'<svg viewBox="0 0 {w} {h}" width="100%" height="{h}" preserveAspectRatio="none" aria-hidden="true">'
        f'<polyline points="0,{h} {pts} {w},{h}" fill="#dbeafe" stroke="none"/>'
        f'<polyline points="{pts}" fill="none" stroke="{color}" stroke-width="2"/></svg>'
    )


def top_table(rows, empty, fmt=lambda k: k):
    if not rows:
        return f'<p class="muted">{empty}</p>'
    m = max(r["n"] for r in rows) or 1
    trs = "".join(
        f'<tr><td class="bar"><i style="width:{100 * r["n"] / m:.0f}%"></i><span>{escape(fmt(r["_id"]))}</span></td>'
        f'<td class="n">{r["n"]:,}</td></tr>'
        for r in rows
    )
    return f"<table>{trs}</table>"


def live_panel(site, lv):
    if lv is None:
        return '<div class="card live"><h2>Live now</h2><p class="muted">Redis is unreachable: live counters unavailable.</p></div>'
    return f"""<div class="card live" id="live" data-site="{escape(site)}"><h2><span class="dot"></span>Live now</h2>
<div class="grid g4"><div class="kpi"><b data-k="active">{lv["active"]}</b><span>visitors (last 5 min)</span></div>
<div class="kpi"><b data-k="last30">{lv["last30"]}</b><span>pageviews (last 30 min)</span></div>
<div class="kpi"><b data-k="pending">{lv["pending"]}</b><span>events awaiting roll-up</span></div></div>
<div data-k="spark" style="margin-top:8px">{spark(lv["per_minute"])}</div>
<p class="small muted" style="margin:4px 0 0">Per-minute pageviews, straight from the collector. Updates every 10s.</p></div>"""


LIVE_JS = """<script>
(function(){var el=document.getElementById('live');if(!el)return;
setInterval(function(){fetch('/sites/'+encodeURIComponent(el.dataset.site)+'/live.json').then(function(r){return r.json()}).then(function(d){
if(!d.ok)return;['active','last30','pending'].forEach(function(k){el.querySelector('[data-k='+k+']').textContent=d[k]});
el.querySelector('[data-k=spark]').innerHTML=d.spark;}).catch(function(){})},10000);})();
</script>"""


# ---------- routes ----------


@app.get("/", response_class=HTMLResponse)
def index(msg: str = ""):
    db, r = deps["db"], deps["r"]
    sites = known_sites()
    since = now_hour() - dt.timedelta(hours=23)
    totals = {
        d["_id"]: d
        for d in db.hourly_sites.aggregate(
            [
                {"$match": {"hour": {"$gte": since}}},
                {"$group": {"_id": "$site", "pv": {"$sum": "$pageviews"}, "vis": {"$sum": "$visitors"}}},
            ]
        )
    }
    cards = []
    for s in sites:
        t = totals.get(s, {})
        lv = live(s)
        series = [p for _, p, _ in hourly_series(s, 24)]
        active = f'<span class="dot"></span>{lv["active"]} live' if lv else "live: n/a"
        cards.append(
            f"""<a class="card site" href="/sites/{quote(s)}"><div style="display:flex;justify-content:space-between;gap:8px">
<b>{escape(s)}</b><span class="small muted">{active}</span></div>
<div class="grid g4" style="grid-template-columns:1fr 1fr;margin:8px 0"><div class="kpi"><b>{t.get("pv", 0):,}</b><span>pageviews, 24h</span></div>
<div class="kpi"><b>{t.get("vis", 0):,}</b><span>visits, 24h</span></div></div>{spark(series)}</a>"""
        )
    state = db.rollup_state.find_one({"_id": "stream"}) or {}
    last = state.get("last_run_at")
    try:
        pending = r.xlen(rollup.STREAM)
        pend = f"{pending:,} event(s) waiting in the stream"
    except Exception:  # noqa: BLE001
        pend = "stream unavailable (Redis down)"
    status = f"Last roll-up: {last:%Y-%m-%d %H:%M} UTC" if last else "No roll-up has run yet"
    demo = (
        f'<p class="small">Generate traffic: click around the <a href="{escape(INGEST_URL)}/demo">demo shop</a>, then run the roll-up.</p>'
        if INGEST_URL
        else '<p class="small muted">Set INGEST_PUBLIC_URL to link to the collector\'s demo site.</p>'
    )
    body = f"""<div class="top"><div><h1>Sites</h1><div class="small muted">{status} &middot; {pend}</div></div><div class="sp"></div>{rollup_form("/")}</div>
{demo}
<div class="grid g2">{"".join(cards) or '<div class="card empty">No sites yet. Embed the tracking snippet from the collector and send a pageview.</div>'}</div>"""
    return page("Acme Analytics", body, msg)


@app.get("/sites/{site}", response_class=HTMLResponse)
def site_view(site: str, range: str = "24h", msg: str = ""):  # noqa: A002
    if site not in known_sites():
        return HTMLResponse(page("Not found", f'<div class="card empty">No data for site <b>{escape(site)}</b>. <a href="/">Back to sites</a></div>').body, 404)
    hours = 168 if range == "7d" else 24
    rng = "7d" if hours == 168 else "24h"
    series = hourly_series(site, hours)
    since = series[0][0]
    pv = sum(p for _, p, _ in series)
    vis = sum(v for _, _, v in series)
    peak = max(series, key=lambda s: s[1])
    pages = top("hourly_pages", site, since, "path")
    refs = top("hourly_referrers", site, since, "referrer")
    events = top("hourly_events", site, since, "name", metric="count")
    lv = live(site)
    q = quote(site)
    seg = "".join(f'<a class="{"on" if k == rng else ""}" href="/sites/{q}?range={k}">{label}</a>' for k, label in (("24h", "24 hours"), ("7d", "7 days")))
    chart_html = chart(series, hours > 24) if pv else '<div class="empty">No pageviews in this period yet. Rolled-up data appears here; run the roll-up after sending events.</div>'
    body = f"""<div class="top"><div><div class="small"><a href="/">&larr; Sites</a></div><h1>{escape(site)}</h1></div><div class="sp"></div>
<div class="seg">{seg}</div>{rollup_form(f"/sites/{q}?range={rng}")}</div>
<div class="grid" style="gap:14px">
{live_panel(site, lv)}
<div class="grid g4">
<div class="card kpi"><b>{pv:,}</b><span>pageviews</span></div>
<div class="card kpi"><b>{vis:,}</b><span>visits (hourly unique visitors)</span></div>
<div class="card kpi"><b>{(pv / vis if vis else 0):.1f}</b><span>pages per visit</span></div>
<div class="card kpi"><b>{peak[1]:,}</b><span>peak hour: {peak[0]:%a %H:00} UTC</span></div></div>
<div class="card"><h2>Pageviews per hour <span class="small muted">&middot; <span style="color:#2563eb">&#9632;</span> pageviews <span style="color:#f59e0b">&#9473;</span> visitors &middot; UTC</span></h2>{chart_html}</div>
<div class="grid g2">
<div class="card"><h2>Top pages</h2>{top_table(pages, "No pages yet.")}</div>
<div class="card"><h2>Top referrers</h2>{top_table(refs, "No referrers yet.", lambda k: k or "Direct / none")}</div>
</div>
<div class="card"><h2>Custom events</h2>{top_table(events, "No custom events yet. Call acmeAnalytics.track(&quot;signup&quot;) from your site.")}</div>
</div>{LIVE_JS}"""
    return page(f"{site} · Acme Analytics", body, msg)


@app.get("/sites/{site}/live.json")
def site_live(site: str):
    lv = live(site)
    if lv is None:
        return JSONResponse({"ok": False}, 503)
    return {"ok": True, "active": lv["active"], "last30": lv["last30"], "pending": lv["pending"], "spark": spark(lv["per_minute"])}


@app.post("/rollup")
async def run_now(request: Request):
    # Parse the urlencoded form by hand: avoids the python-multipart dependency.
    from urllib.parse import parse_qs

    form = parse_qs((await request.body()).decode("utf-8", "replace"))
    nxt = (form.get("next") or ["/"])[0]
    if not nxt.startswith("/") or nxt.startswith("//") or "\\" in nxt:
        nxt = "/"
    from starlette.concurrency import run_in_threadpool

    try:
        s = await run_in_threadpool(rollup.run_rollup, deps["r"], deps["db"])
        if s["skipped"]:
            msg = f"Roll-up skipped: {s['reason']}."
        else:
            msg = (
                f"Rolled up {s['entries']} event(s): {s['pageviews']} pageview(s), {s['events']} custom event(s)"
                f"{' for ' + ', '.join(s['sites']) if s['sites'] else ''} in {s['seconds']}s."
            )
    except Exception as e:  # noqa: BLE001
        msg = f"!Roll-up failed: {e}"
    sep = "&" if "?" in nxt else "?"
    return RedirectResponse(f"{nxt}{sep}msg={quote(msg)}", status_code=303)


@app.get("/healthz")
def healthz():
    checks = {}
    try:
        deps["db"].client.admin.command("ping")
        checks["mongodb"] = "ok"
    except Exception:  # noqa: BLE001
        checks["mongodb"] = "down"
    try:
        deps["r"].ping()
        checks["redis"] = "ok"
    except Exception:  # noqa: BLE001
        checks["redis"] = "down"
    ok = all(v == "ok" for v in checks.values())
    return JSONResponse({"ok": ok, "checks": checks}, 200 if ok else 503)


if __name__ == "__main__":
    import uvicorn

    uvicorn.run(app, host="0.0.0.0", port=int(os.environ.get("PORT", "8080")))
