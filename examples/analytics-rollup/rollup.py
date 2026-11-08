"""Acme Analytics roll-up: Redis stream -> hourly MongoDB aggregates.

This module is duplicated verbatim in examples/analytics-rollup and examples/analytics-dashboard
(the two apps deploy separately). Keep the copies identical.

Collections (all upserted with $inc, keyed by a deterministic _id):
  hourly_sites      {site, hour, pageviews, events, visitors}
  hourly_pages      {site, hour, path, pageviews}
  hourly_referrers  {site, hour, referrer, pageviews}   referrer "" = direct / none
  hourly_events     {site, hour, name, count}           custom events (not pageviews)
  sites             {_id: site, first_seen, last_seen}
  rollup_state      {_id: "stream", last_id, ...}       the checkpoint; {_id: "seed"} marks sample data
"""

import datetime as dt
import os
import random
import time
import uuid

import pymongo
import redis
from pymongo import UpdateOne

STREAM = "an:events"
LOCK_KEY = "an:rollup:lock"
SEED_SITE = "acme-shop"
UTC = dt.timezone.utc


def connect(timeout=90):
    """Connect to Redis and MongoDB, retrying for up to `timeout` seconds."""
    redis_url = os.environ.get("REDIS_URL", "redis://127.0.0.1:6379")
    mongo_uri = os.environ.get("MONGODB_URI", "mongodb://127.0.0.1:27017/analytics")
    r = redis.Redis.from_url(redis_url, decode_responses=True, socket_timeout=5, socket_connect_timeout=5)
    client = pymongo.MongoClient(mongo_uri, tz_aware=True, serverSelectionTimeoutMS=3000)
    db = client.get_default_database(default="analytics")
    deadline = time.monotonic() + timeout
    for name, ping in (("redis", r.ping), ("mongodb", lambda: client.admin.command("ping"))):
        while True:
            try:
                ping()
                break
            except Exception as e:  # noqa: BLE001
                if time.monotonic() > deadline:
                    raise RuntimeError(f"{name} unreachable after {timeout}s: {e}") from e
                print(f"waiting for {name}: {e}", flush=True)
                time.sleep(2)
    return r, db


def ensure_schema(db):
    for coll, fields in (
        ("hourly_sites", [("site", 1), ("hour", 1)]),
        ("hourly_pages", [("site", 1), ("hour", 1)]),
        ("hourly_referrers", [("site", 1), ("hour", 1)]),
        ("hourly_events", [("site", 1), ("hour", 1)]),
    ):
        db[coll].create_index(fields)


def hour_of(ts_ms):
    t = dt.datetime.fromtimestamp(ts_ms / 1000, UTC)
    return t.replace(minute=0, second=0, microsecond=0)


def _id(*parts):
    return "|".join(p.isoformat() if isinstance(p, dt.datetime) else str(p) for p in parts)


def _next_id(stream_id):
    ms, seq = stream_id.split("-")
    return f"{ms}-{int(seq) + 1}"


def _apply(db, entries, r):
    """Aggregate one batch of stream entries and upsert it."""
    sites, pages, refs, events, seen = {}, {}, {}, {}, {}
    for _, f in entries:
        try:
            ts = int(f.get("ts", "0"))
        except ValueError:
            continue
        site = f.get("site")
        if not site or not ts:
            continue
        hour = hour_of(ts)
        name = f.get("event") or "pageview"
        s = sites.setdefault((site, hour), {"pageviews": 0, "events": 0})
        first, last = seen.get(site, (ts, ts))
        seen[site] = (min(first, ts), max(last, ts))
        if name == "pageview":
            s["pageviews"] += 1
            k = (site, hour, f.get("path") or "/")
            pages[k] = pages.get(k, 0) + 1
            k = (site, hour, f.get("ref") or "")
            refs[k] = refs.get(k, 0) + 1
        else:
            s["events"] += 1
            k = (site, hour, name)
            events[k] = events.get(k, 0) + 1

    def ops_for(counts, field, metric):
        return [
            UpdateOne(
                {"_id": _id(site, hour, key)},
                {"$inc": {metric: n}, "$setOnInsert": {"site": site, "hour": hour, field: key}},
                upsert=True,
            )
            for (site, hour, key), n in counts.items()
        ]

    site_ops = []
    for (site, hour), c in sites.items():
        # Unique visitors per hour come from the HyperLogLog the ingest keeps; set, not add.
        visitors = r.pfcount(f"an:uv:{site}:{int(hour.timestamp()) // 3600}")
        site_ops.append(
            UpdateOne(
                {"_id": _id(site, hour)},
                {"$inc": c, "$max": {"visitors": visitors}, "$setOnInsert": {"site": site, "hour": hour}},
                upsert=True,
            )
        )
    for coll, ops in (
        ("hourly_sites", site_ops),
        ("hourly_pages", ops_for(pages, "path", "pageviews")),
        ("hourly_referrers", ops_for(refs, "referrer", "pageviews")),
        ("hourly_events", ops_for(events, "name", "count")),
        (
            "sites",
            [
                UpdateOne(
                    {"_id": site},
                    {
                        "$min": {"first_seen": dt.datetime.fromtimestamp(a / 1000, UTC)},
                        "$max": {"last_seen": dt.datetime.fromtimestamp(b / 1000, UTC)},
                    },
                    upsert=True,
                )
                for site, (a, b) in seen.items()
            ],
        ),
    ):
        if ops:
            db[coll].bulk_write(ops, ordered=False)
    return sum(c["pageviews"] for c in sites.values()), sum(c["events"] for c in sites.values()), set(seen)


def run_rollup(r, db, batch=1000):
    """Process every stream entry after the checkpoint. Returns a summary dict.

    A Redis lock keeps the cron and the dashboard's button from double-counting. The checkpoint
    is saved after each batch, then processed entries are trimmed from the stream.
    """
    started = time.monotonic()
    token = uuid.uuid4().hex
    if not r.set(LOCK_KEY, token, nx=True, ex=300):
        return {"skipped": True, "reason": "another roll-up is running"}
    try:
        state = db.rollup_state.find_one({"_id": "stream"}) or {}
        last = state.get("last_id", "0-0")
        n_entries = n_pv = n_ev = 0
        sites = set()
        while True:
            entries = r.xrange(STREAM, min="(" + last, max="+", count=batch)
            if not entries:
                break
            pv, ev, s = _apply(db, entries, r)
            n_entries += len(entries)
            n_pv += pv
            n_ev += ev
            sites |= s
            last = entries[-1][0]
            db.rollup_state.update_one(
                {"_id": "stream"},
                {"$set": {"last_id": last, "updated_at": dt.datetime.now(UTC)}, "$inc": {"total_entries": len(entries)}},
                upsert=True,
            )
            r.xtrim(STREAM, minid=_next_id(last), approximate=False)
            r.expire(LOCK_KEY, 300)
        db.rollup_state.update_one(
            {"_id": "stream"}, {"$set": {"last_run_at": dt.datetime.now(UTC), "last_run_entries": n_entries}}, upsert=True
        )
        return {
            "skipped": False,
            "entries": n_entries,
            "pageviews": n_pv,
            "events": n_ev,
            "sites": sorted(sites),
            "checkpoint": last,
            "remaining": r.xlen(STREAM),
            "seconds": round(time.monotonic() - started, 3),
        }
    finally:
        if r.get(LOCK_KEY) == token:
            r.delete(LOCK_KEY)


# ---------- sample data ----------

_PAGES = [
    ("/", 30), ("/products", 14), ("/products/rocket-skates", 12), ("/products/giant-magnet", 7),
    ("/products/anvil", 6), ("/products/portable-hole", 5), ("/pricing", 8), ("/blog/spring-launch", 6),
    ("/cart", 5), ("/checkout", 3), ("/about", 2), ("/contact", 2),
]
_REFS = [
    ("", 40), ("google.com", 28), ("news.ycombinator.com", 8), ("duckduckgo.com", 6), ("twitter.com", 5),
    ("newsletter", 5), ("reddit.com", 4), ("github.com", 2), ("bing.com", 2),
]
_EVENTS = [("add_to_cart", 0.04), ("checkout", 0.012), ("signup", 0.008)]


def _split(total, weighted, rng):
    names = [n for n, _ in weighted]
    weights = [w for _, w in weighted]
    out = {}
    for name in rng.choices(names, weights=weights, k=total):
        out[name] = out.get(name, 0) + 1
    return out


def seed_if_needed(db):
    """Insert a week of plausible hourly aggregates for acme-shop, once ever."""
    try:
        db.rollup_state.insert_one({"_id": "seed", "site": SEED_SITE, "at": dt.datetime.now(UTC)})
    except pymongo.errors.DuplicateKeyError:
        return False
    rng = random.Random(1949)
    end = dt.datetime.now(UTC).replace(minute=0, second=0, microsecond=0)
    sites, pages, refs, events = [], [], [], []
    for h in range(7 * 24, 0, -1):
        hour = end - dt.timedelta(hours=h)
        local = (hour.hour - 5) % 24  # shoppers mostly in US Eastern
        diurnal = 0.15 + 0.85 * max(0.0, 1 - abs(local - 14) / 9) ** 1.5
        weekend = 0.7 if hour.weekday() >= 5 else 1.0
        growth = 1 + 0.25 * (7 * 24 - h) / (7 * 24)
        pv = max(0, int(rng.gauss(60, 8) * diurnal * weekend * growth))
        visitors = max(0, int(pv / rng.uniform(2.2, 3.0)))
        ev_counts = {n: int(pv * p * rng.uniform(0.6, 1.4) + rng.random()) for n, p in _EVENTS}
        sites.append({"_id": _id(SEED_SITE, hour), "site": SEED_SITE, "hour": hour, "pageviews": pv,
                      "visitors": visitors, "events": sum(ev_counts.values())})
        for path, n in _split(pv, _PAGES, rng).items():
            pages.append({"_id": _id(SEED_SITE, hour, path), "site": SEED_SITE, "hour": hour, "path": path, "pageviews": n})
        for ref, n in _split(pv, _REFS, rng).items():
            refs.append({"_id": _id(SEED_SITE, hour, ref), "site": SEED_SITE, "hour": hour, "referrer": ref, "pageviews": n})
        for name, n in ev_counts.items():
            if n:
                events.append({"_id": _id(SEED_SITE, hour, name), "site": SEED_SITE, "hour": hour, "name": name, "count": n})
    for coll, docs in (("hourly_sites", sites), ("hourly_pages", pages), ("hourly_referrers", refs), ("hourly_events", events)):
        if docs:
            # $inc-free insert; skip docs that already exist (live data for the same hour).
            db[coll].bulk_write(
                [UpdateOne({"_id": d["_id"]}, {"$setOnInsert": d}, upsert=True) for d in docs], ordered=False
            )
    db.sites.update_one(
        {"_id": SEED_SITE},
        {"$min": {"first_seen": end - dt.timedelta(days=7)}, "$max": {"last_seen": end}},
        upsert=True,
    )
    return True
