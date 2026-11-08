# payments (Acme billing)

Ruby Rack app: a test-mode card checkout for Acme invoices. `/pay/<invoice number>` looks
the invoice up in the invoices app over the private network, shows the amount due and takes
a card. Only published test cards are accepted (4242 4242 4242 4242 and friends; Luhn,
expiry and CVC are checked; 4000 0000 0000 0002 is declined). The full card number is never
stored or logged: only the brand and last 4 digits leave the request.

An accepted payment is published (persistent, with publisher confirms) to the durable queue
`PAYMENTS_QUEUE` as JSON — `payment_id, invoice_number, amount, currency, card_brand,
card_last4, accepted_at` — and the customer sees a receipt. billing-mailer consumes it.

No database: recent payments are kept in memory, and in `$DATA_DIR/payments.json` if a
volume is mounted (optional).

## Pages and endpoints

| Path | What |
| --- | --- |
| `GET /` | Recent payments, queue/invoices/Stripe status, a form to pay by invoice number |
| `GET /pay/<number>` | Checkout (or "already paid" / "being processed") |
| `POST /pay/<number>` | Take the payment; a double submit lands on the same receipt |
| `GET /receipts/<payment id>` | Receipt |
| `GET /healthz` | `{"ok":true,"checks":{"amqp":"ok","invoices":"ok","stripe":"…"}}`, 503 when RabbitMQ or invoices is down |

## Environment

| Variable | | |
| --- | --- | --- |
| `AMQP_URL` | required | the RabbitMQ engine's `AMQP_URL` |
| `INVOICES_URL` | required | `http://${{invoices.TARMAC_PRIVATE_HOST}}:${{invoices.PORT}}` |
| `PAYMENTS_QUEUE` | optional | queue name, default `payments` (same value as billing-mailer) |
| `STRIPE_SECRET_KEY` | optional | only shown masked (last 4) as "test mode"; no calls are made |
| `DATA_DIR` | optional | volume for `payments.json` |
| `PORT` | | set by the platform |

Railpack runs `bundle exec rackup config.ru` (WEBrick). Gems: rack, rackup, webrick and amqp-client — all pure Ruby, nothing compiles (bunny was avoided: it depends on rbtree, a C extension).
