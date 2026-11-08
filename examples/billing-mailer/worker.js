// Acme billing-mailer: a worker with no HTTP. It consumes payment messages from
// RabbitMQ, records each payment in MySQL, marks the invoice paid once it is covered and
// writes a receipt email into the `emails` outbox table that the invoices app shows.
//
// Delivery is at-least-once: messages are acked only after the database transaction
// commits, and a redelivered message is recognised by its payment id (unique in
// `payments`), so it is acked without writing anything twice.

const amqp = require("amqplib");
const mysql = require("mysql2/promise");
const DDL = require("./schema");

const AMQP_URL = process.env.AMQP_URL;
const DATABASE_URL = process.env.DATABASE_URL;
const QUEUE = process.env.PAYMENTS_QUEUE || "payments";
const PREFETCH = 5;
const STARTUP_WINDOW_MS = 90_000;

const SYMBOLS = { USD: "$", EUR: "€", GBP: "£", AUD: "A$", CAD: "C$", JPY: "¥", INR: "₹" };
// Errors worth retrying: the server is away, restarting or busy.
const TRANSIENT = new Set([
  "ECONNREFUSED", "ECONNRESET", "ETIMEDOUT", "EPIPE", "ENOTFOUND", "EAI_AGAIN", "EHOSTUNREACH",
  "PROTOCOL_CONNECTION_LOST", "PROTOCOL_SEQUENCE_TIMEOUT", "ER_LOCK_DEADLOCK", "ER_LOCK_WAIT_TIMEOUT",
  "ER_CON_COUNT_ERROR", "ER_SERVER_SHUTDOWN", "ER_NO_SUCH_TABLE", "ER_BAD_DB_ERROR", "ER_ACCESS_DENIED_ERROR",
  "ER_TOO_MANY_USER_CONNECTIONS",
]);

const log = (msg, extra = {}) => console.log(JSON.stringify({ time: new Date().toISOString(), msg, ...extra }));
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

if (!AMQP_URL || !DATABASE_URL) {
  log("AMQP_URL and DATABASE_URL must both be set", { amqp: !!AMQP_URL, database: !!DATABASE_URL });
  process.exit(1);
}

const pool = mysql.createPool({
  uri: DATABASE_URL,
  connectionLimit: 2,
  connectTimeout: 5000,
  enableKeepAlive: true,
  charset: "utf8mb4",
});

let stopping = false;
let inFlight = 0;
let connection = null;

// --- database -----------------------------------------------------------------------------

async function ensureSchema() {
  const started = Date.now();
  for (;;) {
    try {
      const conn = await pool.getConnection();
      try {
        await conn.query("SELECT GET_LOCK('acme_invoices_schema', 30)");
        for (const stmt of DDL) await conn.query(stmt);
        await conn.query("SELECT RELEASE_LOCK('acme_invoices_schema')");
      } finally {
        conn.release();
      }
      log("database ready, schema in place");
      return;
    } catch (err) {
      const waited = Date.now() - started;
      if (waited > STARTUP_WINDOW_MS) {
        log("database still unreachable, giving up", { error: err.message });
        process.exit(1);
      }
      log("waiting for database", { error: err.code || err.message, waited_s: Math.round(waited / 1000) });
      await sleep(2000);
    }
  }
}

function money(amount, currency) {
  const [whole, frac = ""] = String(amount).split(".");
  const s = `${Number(whole).toLocaleString("en-US")}.${(frac + "00").slice(0, 2)}`;
  return SYMBOLS[currency] ? SYMBOLS[currency] + s : `${s} ${currency}`;
}

const cents = (v) => Math.round(Number(v) * 100);

// parse validates a message body; it returns the payment or throws a permanent error.
function parse(content) {
  let p;
  try {
    p = JSON.parse(content.toString("utf8"));
  } catch {
    throw Object.assign(new Error("message is not JSON"), { permanent: true });
  }
  const bad = (why) => Object.assign(new Error(`invalid payment: ${why}`), { permanent: true });
  if (typeof p.payment_id !== "string" || !/^[A-Za-z0-9_-]{1,64}$/.test(p.payment_id)) throw bad("payment_id");
  if (typeof p.invoice_number !== "string" || !p.invoice_number || p.invoice_number.length > 32) throw bad("invoice_number");
  if (!/^\d{1,10}(\.\d{1,2})?$/.test(String(p.amount))) throw bad("amount");
  if (p.card_last4 != null && !/^\d{4}$/.test(String(p.card_last4))) throw bad("card_last4");
  return {
    paymentId: p.payment_id,
    invoiceNumber: p.invoice_number,
    amount: String(p.amount),
    currency: typeof p.currency === "string" && /^[A-Z]{3}$/.test(p.currency) ? p.currency : "USD",
    brand: typeof p.card_brand === "string" ? p.card_brand.slice(0, 20) : null,
    last4: p.card_last4 != null ? String(p.card_last4) : null,
  };
}

// record writes the payment, the invoice status and the receipt in one transaction.
// It returns what happened, for the log.
async function record(p) {
  const conn = await pool.getConnection();
  try {
    await conn.beginTransaction();
    const [rows] = await conn.query(
      `SELECT i.id, i.number, i.status, c.name, c.email FROM invoices i
       JOIN customers c ON c.id = i.customer_id WHERE i.number = ? FOR UPDATE`,
      [p.invoiceNumber],
    );
    if (rows.length === 0) {
      await conn.rollback();
      return { outcome: "unknown-invoice" };
    }
    const inv = rows[0];
    try {
      await conn.query(
        "INSERT INTO payments (payment_id, invoice_id, amount, card_brand, card_last4) VALUES (?, ?, ?, ?, ?)",
        [p.paymentId, inv.id, p.amount, p.brand, p.last4],
      );
    } catch (err) {
      if (err.code === "ER_DUP_ENTRY") {
        await conn.rollback();
        return { outcome: "duplicate" };
      }
      throw err;
    }
    log("payment recorded", { payment_id: p.paymentId, invoice: inv.number, amount: p.amount });

    const [[t]] = await conn.query("SELECT total, paid FROM invoice_totals WHERE invoice_id = ?", [inv.id]);
    const covered = cents(t.paid) >= cents(t.total);
    let status = inv.status;
    if (covered && (status === "sent" || status === "draft")) {
      await conn.query("UPDATE invoices SET status = 'paid', paid_at = NOW() WHERE id = ?", [inv.id]);
      status = "paid";
      log("invoice marked paid", { invoice: inv.number, total: String(t.total) });
    } else if (status === "void") {
      log("payment received for a void invoice; left void", { invoice: inv.number });
    } else if (!covered) {
      log("invoice partly paid", { invoice: inv.number, paid: String(t.paid), total: String(t.total) });
    }

    const card = p.brand ? `${p.brand}${p.last4 ? ` ending ${p.last4}` : ""}` : p.last4 ? `card ending ${p.last4}` : "card";
    const remaining = Math.max(cents(t.total) - cents(t.paid), 0);
    const body = [
      `Hi ${inv.name},`,
      "",
      `We received your payment of ${money(p.amount, p.currency)} for invoice ${inv.number} (${card}).`,
      remaining > 0
        ? `${money((remaining / 100).toFixed(2), p.currency)} is still due on this invoice.`
        : "This invoice is now paid in full.",
      "",
      `Payment reference: ${p.paymentId}`,
      "",
      "Thank you,",
      "Acme Billing",
    ].join("\n");
    await conn.query(
      "INSERT INTO emails (payment_id, invoice_id, to_address, subject, body) VALUES (?, ?, ?, ?, ?)",
      [p.paymentId, inv.id, inv.email, `Receipt for invoice ${inv.number}`, body],
    );
    await conn.commit();
    log("receipt written to outbox", { invoice: inv.number, to: inv.email, payment_id: p.paymentId });
    return { outcome: "recorded", status };
  } catch (err) {
    await conn.rollback().catch(() => {});
    throw err;
  } finally {
    conn.release();
  }
}

// --- queue --------------------------------------------------------------------------------

async function handle(ch, msg) {
  inFlight++;
  const tag = { delivery: msg.fields.deliveryTag, redelivered: msg.fields.redelivered };
  try {
    let p;
    try {
      p = parse(msg.content);
    } catch (err) {
      log("dropping message", { ...tag, error: err.message });
      ch.ack(msg);
      return;
    }
    log("payment received", { ...tag, payment_id: p.paymentId, invoice: p.invoiceNumber, amount: p.amount });

    // Retry briefly in place for transient database trouble, then hand the message back
    // to the queue so it is redelivered later (to this or another worker).
    for (let attempt = 1; ; attempt++) {
      try {
        const res = await record(p);
        if (res.outcome === "duplicate") log("already processed (redelivery); acking", { payment_id: p.paymentId });
        if (res.outcome === "unknown-invoice") log("no such invoice; dropping", { invoice: p.invoiceNumber, payment_id: p.paymentId });
        ch.ack(msg);
        return;
      } catch (err) {
        const transient = TRANSIENT.has(err.code) || err.fatal || /connect|timeout|closed/i.test(err.message);
        if (!transient) {
          log("payment could not be recorded; requeueing", { payment_id: p.paymentId, error: err.code || err.message });
          await sleep(5000);
          ch.nack(msg, false, true);
          return;
        }
        if (attempt >= 5 || stopping) {
          log("database unavailable; requeueing", { payment_id: p.paymentId, error: err.code || err.message, attempts: attempt });
          ch.nack(msg, false, true);
          return;
        }
        const wait = Math.min(1000 * 2 ** (attempt - 1), 15000);
        log("database error; retrying", { payment_id: p.paymentId, error: err.code || err.message, attempt, retry_in_ms: wait });
        await sleep(wait);
      }
    }
  } catch (err) {
    // The channel went away mid-message; the broker redelivers it.
    log("could not settle message", { ...tag, error: err.message });
  } finally {
    inFlight--;
  }
}

async function connectAndConsume() {
  const started = Date.now();
  for (;;) {
    try {
      const conn = await amqp.connect(AMQP_URL, { heartbeat: 30 });
      conn.on("error", (err) => log("amqp connection error", { error: err.message }));
      conn.on("close", () => {
        connection = null;
        if (stopping) return;
        log("amqp connection closed; reconnecting");
        setTimeout(() => connectAndConsume().catch(fatal), 1000);
      });
      const ch = await conn.createChannel();
      ch.on("error", (err) => log("amqp channel error", { error: err.message }));
      // Durable, no extra arguments: the payments app declares it the same way.
      await ch.assertQueue(QUEUE, { durable: true });
      await ch.prefetch(PREFETCH);
      await ch.consume(QUEUE, (msg) => {
        if (msg === null) {
          log("consumer cancelled by the broker");
          conn.close().catch(() => {});
          return;
        }
        handle(ch, msg);
      }, { noAck: false });
      connection = conn;
      log("consuming", { queue: QUEUE, prefetch: PREFETCH });
      return;
    } catch (err) {
      const waited = Date.now() - started;
      if (waited > STARTUP_WINDOW_MS) {
        log("rabbitmq still unreachable, giving up", { error: err.message });
        process.exit(1);
      }
      log("waiting for rabbitmq", { error: err.code || err.message, waited_s: Math.round(waited / 1000) });
      await sleep(2000);
    }
  }
}

function fatal(err) {
  log("fatal", { error: err.message });
  process.exit(1);
}

async function shutdown(signal) {
  if (stopping) return;
  stopping = true;
  log("shutting down", { signal, in_flight: inFlight });
  const deadline = Date.now() + 10_000;
  while (inFlight > 0 && Date.now() < deadline) await sleep(100);
  if (connection) await connection.close().catch(() => {});
  await pool.end().catch(() => {});
  process.exit(0);
}

process.on("SIGTERM", () => shutdown("SIGTERM"));
process.on("SIGINT", () => shutdown("SIGINT"));

(async () => {
  log("billing-mailer starting", { queue: QUEUE });
  await ensureSchema();
  await connectAndConsume();
})().catch(fatal);
