// Acme order worker: no HTTP, just a loop.
//   pending -> paid     "charges" the order and takes the items out of stock (or fails it)
//   paid    -> shipped  once the order has been paid for SHIP_AFTER_SECONDS
// Several copies can run at once: each order is claimed with FOR UPDATE SKIP LOCKED.
const fs = require("node:fs");
const path = require("node:path");
const { Pool } = require("pg");

const POLL_SECONDS = Math.max(1, Number(process.env.POLL_SECONDS) || 3);
const SHIP_AFTER_SECONDS = Math.max(0, Number(process.env.SHIP_AFTER_SECONDS ?? 20) || 0);
const SCHEMA = fs.readFileSync(path.join(__dirname, "schema.sql"), "utf8");

if (!process.env.DATABASE_URL) {
  console.error("DATABASE_URL is required");
  process.exit(1);
}

const pool = new Pool({ connectionString: process.env.DATABASE_URL, max: 2 });
pool.on("error", (err) => log(`postgres pool error: ${err.message}`));

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const money = (c) => `$${(Number(c) / 100).toFixed(2)}`;
function log(msg) {
  console.log(`${new Date().toISOString()} ${msg}`);
}

let stopping = false;

// Claims one pending order and settles it inside a single transaction. Returns false when idle.
async function chargeNext() {
  const client = await pool.connect();
  try {
    await client.query("BEGIN");
    const { rows } = await client.query(
      "SELECT * FROM orders WHERE status = 'pending' ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED",
    );
    const order = rows[0];
    if (!order) {
      await client.query("COMMIT");
      return false;
    }
    const tag = `[order #${order.id}]`;
    const { rows: items } = await client.query(
      "SELECT * FROM order_items WHERE order_id = $1 ORDER BY product_id",
      [order.id],
    );
    const qty = items.reduce((n, i) => n + i.quantity, 0);
    log(`${tag} picked up: ${qty} item(s), ${money(order.total_cents)} for ${order.customer_email}`);

    // Lock the products in id order (no deadlocks between workers), then check stock.
    const ids = [...new Set(items.map((i) => i.product_id).filter(Boolean))];
    const { rows: products } = await client.query(
      "SELECT id, name, stock FROM products WHERE id = ANY($1::int[]) ORDER BY id FOR UPDATE",
      [ids],
    );
    const stock = new Map(products.map((p) => [p.id, p]));
    let problem = "";
    if (!items.length) problem = "Order has no items";
    for (const i of items) {
      const p = stock.get(i.product_id);
      if (!p) problem ||= `${i.product_name} is no longer sold`;
      else if (p.stock < i.quantity) problem ||= `Not enough stock for ${p.name} (wanted ${i.quantity}, have ${p.stock})`;
    }
    if (!problem && /\+decline@/i.test(order.customer_email)) problem = "Card declined (demo: email contains +decline)";

    log(`${tag} charging ${money(order.total_cents)}…`);
    await sleep(800 + Math.random() * 1200); // pretend to talk to a payment provider

    if (problem) {
      await client.query(
        "UPDATE orders SET status = 'failed', note = $2, updated_at = now() WHERE id = $1",
        [order.id, problem],
      );
      await client.query("COMMIT");
      log(`${tag} FAILED: ${problem}`);
      return true;
    }
    for (const i of items) {
      await client.query("UPDATE products SET stock = stock - $2, updated_at = now() WHERE id = $1", [i.product_id, i.quantity]);
      log(`${tag}   stock: ${stock.get(i.product_id).name} ${stock.get(i.product_id).stock} -> ${stock.get(i.product_id).stock - i.quantity}`);
    }
    await client.query(
      "UPDATE orders SET status = 'paid', paid_at = now(), note = $2, updated_at = now() WHERE id = $1",
      [order.id, `Payment captured, ships in about ${SHIP_AFTER_SECONDS}s`],
    );
    await client.query("COMMIT");
    log(`${tag} PAID ${money(order.total_cents)}; will ship after ${SHIP_AFTER_SECONDS}s`);
    return true;
  } catch (err) {
    await client.query("ROLLBACK").catch(() => {});
    throw err;
  } finally {
    client.release();
  }
}

async function shipDue() {
  const { rows } = await pool.query(
    `UPDATE orders SET status = 'shipped', shipped_at = now(), note = 'Handed to the carrier', updated_at = now()
     WHERE id IN (
       SELECT id FROM orders
       WHERE status = 'paid' AND paid_at <= now() - make_interval(secs => $1)
       ORDER BY id LIMIT 20 FOR UPDATE SKIP LOCKED
     )
     RETURNING id, customer_email`,
    [SHIP_AFTER_SECONDS],
  );
  for (const o of rows) log(`[order #${o.id}] SHIPPED to ${o.customer_email}`);
  return rows.length;
}

async function connectWithRetry() {
  const start = Date.now();
  for (let attempt = 1; ; attempt++) {
    try {
      await pool.query(SCHEMA);
      log("postgres: connected, schema ready");
      return;
    } catch (err) {
      if (Date.now() - start > 90000) throw new Error(`postgres: gave up after ${attempt} attempts: ${err.message}`);
      log(`postgres: not ready (${err.message}), retrying…`);
      await sleep(Math.min(1000 * attempt, 5000));
    }
  }
}

async function main() {
  await connectWithRetry();
  log(`order worker started: polling every ${POLL_SECONDS}s, shipping ${SHIP_AFTER_SECONDS}s after payment`);
  let idleSince = Date.now();
  let failures = 0;
  while (!stopping) {
    try {
      let worked = 0;
      while (!stopping && (await chargeNext())) worked++;
      worked += await shipDue();
      failures = 0;
      if (worked) idleSince = Date.now();
      else if (Date.now() - idleSince > 60000) {
        const { rows } = await pool.query("SELECT status, count(*)::int AS n FROM orders GROUP BY status ORDER BY status");
        log(`idle: no pending orders (${rows.map((r) => `${r.status}=${r.n}`).join(", ") || "no orders yet"})`);
        idleSince = Date.now();
      }
    } catch (err) {
      failures++;
      log(`error (${failures} in a row): ${err.message}`);
      if (failures >= 30) {
        log("too many consecutive errors, exiting so the platform restarts me");
        process.exit(1);
      }
    }
    if (!stopping) await sleep(POLL_SECONDS * 1000);
  }
  await pool.end();
  log("order worker stopped");
}

function stop(sig) {
  if (stopping) return;
  log(`${sig} received, finishing current order then exiting`);
  stopping = true;
  setTimeout(() => process.exit(0), 10000).unref();
}
process.on("SIGTERM", () => stop("SIGTERM"));
process.on("SIGINT", () => stop("SIGINT"));

main().catch((err) => {
  log(err.message);
  process.exit(1);
});
