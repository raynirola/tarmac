"""Acme sales report: a cron job that runs, writes to daily_reports, prints a summary and exits.

Computes yesterday's full day and today so far (UTC), upserts one row per day into
daily_reports (today's row is marked partial), and prints a readable summary.
Exit code 0 on success, 1 on failure.

    DATABASE_URL=postgres://... python main.py
"""

import json
import os
import pathlib
import sys
import time
from datetime import date, datetime, timedelta, timezone

import psycopg

SCHEMA = (pathlib.Path(__file__).parent / "schema.sql").read_text()
PAID = ("paid", "shipped")


def connect(dsn):
    """Connect, waiting up to ~90s for the database to wake up, and make sure the schema exists."""
    deadline = time.monotonic() + 90
    attempt = 0
    while True:
        attempt += 1
        try:
            conn = psycopg.connect(dsn, connect_timeout=10, autocommit=False)
            with conn.transaction():
                conn.execute(SCHEMA)  # no parameters: sent as one batch
            return conn
        except psycopg.OperationalError as err:
            if time.monotonic() > deadline:
                raise
            print(f"postgres not ready ({str(err).strip().splitlines()[0]}), retrying...", flush=True)
            time.sleep(min(attempt * 2, 10))


def summarize(conn, day):
    start = datetime(day.year, day.month, day.day, tzinfo=timezone.utc)
    end = start + timedelta(days=1)
    row = conn.execute(
        """
        SELECT count(*)::int,
               count(*) FILTER (WHERE status = ANY(%(paid)s))::int,
               coalesce(sum(total_cents) FILTER (WHERE status = ANY(%(paid)s)), 0)::bigint,
               count(*) FILTER (WHERE status = 'failed')::int,
               count(*) FILTER (WHERE status = 'pending')::int
        FROM orders WHERE created_at >= %(start)s AND created_at < %(end)s
        """,
        {"paid": list(PAID), "start": start, "end": end},
    ).fetchone()
    orders, paid, revenue, failed, pending = row
    items_sold = conn.execute(
        """
        SELECT coalesce(sum(i.quantity), 0)::int FROM order_items i JOIN orders o ON o.id = i.order_id
        WHERE o.status = ANY(%(paid)s) AND o.created_at >= %(start)s AND o.created_at < %(end)s
        """,
        {"paid": list(PAID), "start": start, "end": end},
    ).fetchone()[0]
    top = [
        {"product_id": pid, "name": name, "quantity": qty, "revenue_cents": rev}
        for pid, name, qty, rev in conn.execute(
            """
            SELECT i.product_id, max(i.product_name), sum(i.quantity)::int, sum(i.quantity * i.unit_price_cents)::bigint
            FROM order_items i JOIN orders o ON o.id = i.order_id
            WHERE o.status = ANY(%(paid)s) AND o.created_at >= %(start)s AND o.created_at < %(end)s
            GROUP BY i.product_id ORDER BY 3 DESC, 4 DESC LIMIT 5
            """,
            {"paid": list(PAID), "start": start, "end": end},
        ).fetchall()
    ]
    return {
        "day": day,
        "orders": orders,
        "paid": paid,
        "failed": failed,
        "pending": pending,
        "revenue_cents": int(revenue),
        "items_sold": items_sold,
        "top": top,
    }


def save(conn, s, partial):
    conn.execute(
        """
        INSERT INTO daily_reports (report_date, partial, orders_count, paid_count, revenue_cents, items_sold, top_products, generated_at)
        VALUES (%s, %s, %s, %s, %s, %s, %s::jsonb, now())
        ON CONFLICT (report_date) DO UPDATE SET
          partial = EXCLUDED.partial, orders_count = EXCLUDED.orders_count, paid_count = EXCLUDED.paid_count,
          revenue_cents = EXCLUDED.revenue_cents, items_sold = EXCLUDED.items_sold,
          top_products = EXCLUDED.top_products, generated_at = now()
        """,
        (s["day"], partial, s["orders"], s["paid"], s["revenue_cents"], s["items_sold"], json.dumps(s["top"])),
    )


def money(cents):
    return f"${cents / 100:,.2f}"


def render(title, s, previous=None):
    lines = [title, "-" * len(title)]
    change = ""
    if previous is not None and previous["revenue_cents"]:
        pct = (s["revenue_cents"] - previous["revenue_cents"]) * 100 / previous["revenue_cents"]
        change = f"  ({pct:+.0f}% vs the day before)"
    lines.append(f"  Revenue      {money(s['revenue_cents'])}{change}")
    lines.append(f"  Orders       {s['orders']} placed, {s['paid']} paid, {s['pending']} pending, {s['failed']} failed")
    lines.append(f"  Items sold   {s['items_sold']}")
    if s["paid"]:
        lines.append(f"  Avg order    {money(s['revenue_cents'] // s['paid'])}")
    if s["top"]:
        lines.append("  Top products")
        width = max(len(t["name"]) for t in s["top"])
        for i, t in enumerate(s["top"], 1):
            lines.append(f"    {i}. {t['name']:<{width}}  x{t['quantity']:<4} {money(t['revenue_cents'])}")
    else:
        lines.append("  No paid orders.")
    return "\n".join(lines)


def main():
    dsn = os.environ.get("DATABASE_URL")
    if not dsn:
        print("DATABASE_URL is required", file=sys.stderr)
        return 1
    service = os.environ.get("TARMAC_SERVICE", "sales-report")
    now = datetime.now(timezone.utc)
    today = now.date()
    yesterday = today - timedelta(days=1)
    print(f"{service}: sales report run at {now:%Y-%m-%d %H:%M:%S} UTC", flush=True)

    with connect(dsn) as conn:
        with conn.transaction():
            before = summarize(conn, yesterday - timedelta(days=1))
            y = summarize(conn, yesterday)
            t = summarize(conn, today)
            save(conn, y, partial=False)
            save(conn, t, partial=True)
        stock = conn.execute("SELECT name, stock FROM products WHERE stock < 5 ORDER BY stock, name LIMIT 10").fetchall()

    print()
    print(render(f"Yesterday, {yesterday:%a %d %b %Y}", y, before))
    print()
    print(render(f"Today so far, {today:%a %d %b %Y} (until {now:%H:%M} UTC)", t))
    print()
    if stock:
        print("Low stock: " + ", ".join(f"{name} ({n})" for name, n in stock))
    else:
        print("Stock levels look fine.")
    print(f"\nSaved reports for {yesterday} and {today} (partial) to daily_reports.")
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception as err:  # print a clear one-line reason and fail the run
        print(f"sales report FAILED: {type(err).__name__}: {err}", file=sys.stderr)
        sys.exit(1)
