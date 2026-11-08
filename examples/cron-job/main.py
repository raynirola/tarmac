"""A scheduled job: runs to completion and exits. Create it as a cron service, then deploy:

    tarmac service create nightly-report --cron "0 3 * * *"
    tarmac deploy -s nightly-report examples/cron-job
"""

import datetime
import os
import random


def main():
    now = datetime.datetime.now(datetime.timezone.utc)
    service = os.environ.get("TARMAC_SERVICE", "local")
    print(f"{service}: report run starting at {now:%Y-%m-%d %H:%M:%S} UTC")
    orders = random.randint(80, 140)
    revenue = sum(random.uniform(9, 120) for _ in range(orders))
    print(f"{orders} orders, ${revenue:,.2f} revenue in the last day")
    print("report done")


if __name__ == "__main__":
    main()
