# billing-mailer (Acme billing)

Node worker, no HTTP. Consumes payment messages from the durable RabbitMQ queue
`PAYMENTS_QUEUE` (manual acks, prefetch 5), and for each one, in a single MySQL transaction:

1. records the payment in `payments` (`payment_id` is unique, so a redelivered message is
   recognised and acked without doing anything twice),
2. marks the invoice `paid` once its payments cover the total,
3. writes a receipt email (`to_address, subject, body, sent_at`) into the `emails` outbox,
   which the invoices app shows on its Outbox page.

The message is acked only after the commit. On transient database errors (connection lost,
deadlock, server restarting, …) it retries in place 5 times with backoff (~15 s), then nacks
with requeue so it comes back later. Malformed messages and unknown invoices are logged and
dropped. With tarmac's quorum queues, a message requeued 20 times (the `delivery_limit`) is
discarded by RabbitMQ.

The invoices app owns the schema, but the mailer runs the same idempotent statements
(`schema.js`, identical to `invoices/schema.py`) at start, so it can start first. It waits
up to 90 s for MySQL and RabbitMQ before exiting (to be restarted), and reconnects to
RabbitMQ if the connection drops. Each step is logged as a JSON line.

## Environment

| Variable | | |
| --- | --- | --- |
| `AMQP_URL` | required | the RabbitMQ engine's `AMQP_URL` |
| `DATABASE_URL` | required | the MySQL engine's `DATABASE_URL` (same database as invoices) |
| `PAYMENTS_QUEUE` | optional | default `payments` (same value as the payments app) |

No volume, no port. Start: `npm start` (`node worker.js`).
