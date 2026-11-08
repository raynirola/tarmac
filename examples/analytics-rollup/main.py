"""Acme Analytics roll-up job: runs once and exits (deploy as a cron service).

Reads new events from the Redis stream since the checkpoint stored in MongoDB, upserts hourly
aggregates per site / path / referrer / custom event, trims the processed entries and prints a
summary. Env: REDIS_URL, MONGODB_URI.
"""

import sys

import rollup


def main():
    r, db = rollup.connect()
    rollup.ensure_schema(db)
    if rollup.seed_if_needed(db):
        print(f"seeded a week of sample data for {rollup.SEED_SITE}")
    s = rollup.run_rollup(r, db)
    if s["skipped"]:
        print(f"roll-up skipped: {s['reason']}")
        return 0
    print(
        f"rolled up {s['entries']} events ({s['pageviews']} pageviews, {s['events']} custom events) "
        f"for {len(s['sites'])} site(s){': ' + ', '.join(s['sites']) if s['sites'] else ''} in {s['seconds']}s; "
        f"checkpoint {s['checkpoint']}, {s['remaining']} left in stream"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
