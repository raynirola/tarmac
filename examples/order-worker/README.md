# order-worker

Acme Storefront's order processor (Node worker, no HTTP: deploy it as a worker). It shares the Postgres database and `schema.sql` with `shop`, `storefront-api` and `sales-report`.

Each loop:
1. Claims the oldest `pending` order (`FOR UPDATE SKIP LOCKED`, so several copies can run side by side), locks the products in that order, and "charges" it (a short fake delay).
   - If stock suffices, it decrements stock and sets the order to `paid`.
   - Otherwise it sets the order to `failed` and records why in `note`.
   - Emails containing `+decline@` simulate a declined card.
2. Moves `paid` orders to `shipped` once they have been paid for `SHIP_AFTER_SECONDS`.
3. Sleeps `POLL_SECONDS` when there is nothing to do, and logs an idle summary about once a minute.

Every step is logged with its order number, e.g. `[order #7] PAID $149.00` and `[order #7] SHIPPED to sam@example.com`. The worker exits after 30 consecutive errors so the platform restarts it, and finishes the current order on SIGTERM.

## Env

| Var | | |
|---|---|---|
| `DATABASE_URL` | required | Postgres (shared) |
| `POLL_SECONDS` | optional | Idle poll interval, default 3 |
| `SHIP_AFTER_SECONDS` | optional | Delay between paid and shipped, default 20 |
