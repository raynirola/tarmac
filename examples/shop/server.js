// Acme Storefront: the customer-facing shop.
// Catalog, product pages, a cart kept in Valkey (keyed by a cookie), checkout into Postgres,
// order status pages that follow the order-worker, and a small /admin.
const http = require("node:http");
const crypto = require("node:crypto");
const fs = require("node:fs");
const path = require("node:path");
const { Pool } = require("pg");
const { createClient } = require("redis");
const { productSvg } = require("./art");

const PORT = Number(process.env.PORT || 8080);
const STORE_NAME = process.env.STORE_NAME || "Acme Storefront";
const ADMIN_TOKEN = process.env.ADMIN_TOKEN || "";
const API_PUBLIC_URL = (process.env.API_PUBLIC_URL || "").replace(/\/+$/, "");
const CART_TTL = 60 * 60 * 24 * 14; // two weeks
const SCHEMA = fs.readFileSync(path.join(__dirname, "schema.sql"), "utf8");

if (!process.env.DATABASE_URL) {
  console.error("DATABASE_URL is required");
  process.exit(1);
}
if (!process.env.REDIS_URL) {
  console.error("REDIS_URL is required");
  process.exit(1);
}

let fmt;
try {
  fmt = new Intl.NumberFormat("en-US", { style: "currency", currency: process.env.CURRENCY || "USD" });
} catch {
  console.warn(`CURRENCY=${process.env.CURRENCY} is not a valid ISO currency code; using USD`);
  fmt = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD" });
}
const money = (cents) => fmt.format(Number(cents || 0) / 100);

const pool = new Pool({ connectionString: process.env.DATABASE_URL, max: 5, idleTimeoutMillis: 30000 });
pool.on("error", (err) => console.error("postgres pool error:", err.message));

const cache = createClient({
  url: process.env.REDIS_URL,
  disableOfflineQueue: true, // fail fast while Valkey is away instead of hanging requests
  socket: { connectTimeout: 5000, reconnectStrategy: (n) => Math.min(250 * (n + 1), 3000) },
});
let cacheErrLogged = 0;
cache.on("error", (err) => {
  if (Date.now() - cacheErrLogged > 10000) console.error("valkey error:", err.message);
  cacheErrLogged = Date.now();
});

// ---------- helpers ----------

const esc = (v) =>
  String(v ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);

function parseCookies(req) {
  const out = {};
  for (const part of (req.headers.cookie || "").split(";")) {
    const i = part.indexOf("=");
    if (i > 0) out[part.slice(0, i).trim()] = decodeURIComponent(part.slice(i + 1).trim());
  }
  return out;
}

function cookie(name, value, maxAge) {
  return `${name}=${encodeURIComponent(value)}; Path=/; Max-Age=${maxAge}; HttpOnly; SameSite=Lax`;
}

function readForm(req, limit = 64 * 1024) {
  return new Promise((resolve, reject) => {
    let size = 0;
    const chunks = [];
    req.on("data", (c) => {
      size += c.length;
      if (size > limit) {
        reject(Object.assign(new Error("Form too large"), { status: 413 }));
        req.destroy();
      } else chunks.push(c);
    });
    req.on("end", () => resolve(new URLSearchParams(Buffer.concat(chunks).toString("utf8"))));
    req.on("error", reject);
  });
}

function send(res, status, body, headers = {}) {
  res.writeHead(status, { "Content-Type": "text/html; charset=utf-8", "Cache-Control": "no-store", ...headers });
  res.end(body);
}

const redirect = (res, to, headers = {}) => send(res, 303, "", { Location: to, ...headers });

function withTimeout(p, ms) {
  return Promise.race([p, new Promise((_, rej) => setTimeout(() => rej(new Error(`timed out after ${ms}ms`)), ms))]);
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

function intParam(v, min, max) {
  const n = Number.parseInt(String(v ?? ""), 10);
  if (!Number.isFinite(n) || n < min || n > max) return null;
  return n;
}

function parsePrice(v) {
  const s = String(v ?? "").trim().replace(/[^0-9.]/g, "");
  if (!/^\d+(\.\d{1,2})?$/.test(s)) return null;
  return Math.round(Number.parseFloat(s) * 100);
}

const STATUS_LABEL = {
  pending: "Received, waiting for payment",
  paid: "Paid, being packed",
  shipped: "Shipped",
  failed: "Could not be completed",
  cancelled: "Cancelled",
};

function badge(status) {
  return `<span class="badge s-${esc(status)}">${esc(status)}</span>`;
}

function productImg(p, cls = "art") {
  const svg = `/art/${p.id}.svg?v=${encodeURIComponent(p.name).slice(0, 40)}`;
  if (API_PUBLIC_URL && p.image_key) {
    return `<img class="${cls}" src="${esc(API_PUBLIC_URL)}/products/${p.id}/image" alt="${esc(p.name)}" loading="lazy" onerror="this.onerror=null;this.src='${esc(svg)}'">`;
  }
  return `<img class="${cls}" src="${esc(svg)}" alt="${esc(p.name)}" loading="lazy">`;
}

function stockNote(stock) {
  if (stock <= 0) return `<span class="stock out">Out of stock</span>`;
  if (stock < 10) return `<span class="stock low">Only ${stock} left</span>`;
  return `<span class="stock">In stock</span>`;
}

const CSS = `
:root{--brand:#2563eb;--brand-dark:#1d4ed8;--brand-soft:#eff6ff;--ink:#0f172a;--muted:#64748b;--line:#e2e8f0;--bg:#f8fafc;--card:#fff;--ok:#16a34a;--warn:#d97706;--bad:#dc2626}
*{box-sizing:border-box}body{margin:0;font:16px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;color:var(--ink);background:var(--bg)}
a{color:var(--brand)}header{background:var(--brand);color:#fff}header .in{max-width:1100px;margin:auto;padding:12px 16px;display:flex;gap:12px;align-items:center;flex-wrap:wrap}
header a{color:#fff;text-decoration:none}.logo{font-weight:700;font-size:1.2rem;display:flex;gap:8px;align-items:center}.logo i{display:inline-block;width:26px;height:26px;border-radius:7px;background:#fff;color:var(--brand);font-style:normal;text-align:center;line-height:26px}
header form{flex:1;min-width:180px;display:flex}header input{flex:1;border:0;border-radius:8px 0 0 8px;padding:8px 12px;font:inherit}header form button{border-radius:0 8px 8px 0;background:var(--brand-dark)}
.cartlink{background:rgba(255,255,255,.15);padding:7px 12px;border-radius:8px;white-space:nowrap}
main{max-width:1100px;margin:auto;padding:20px 16px 48px}h1{font-size:1.6rem;margin:.2em 0 .6em}h2{font-size:1.2rem;margin:1.6em 0 .6em}
.chips{display:flex;gap:8px;flex-wrap:wrap;margin-bottom:16px}.chip{padding:5px 12px;border-radius:999px;border:1px solid var(--line);background:#fff;text-decoration:none;color:var(--ink);font-size:.9rem}.chip.on{background:var(--brand);border-color:var(--brand);color:#fff}
.grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(220px,1fr));gap:16px}
.card{background:var(--card);border:1px solid var(--line);border-radius:12px;overflow:hidden;display:flex;flex-direction:column}
.card .body{padding:12px 14px;display:flex;flex-direction:column;gap:4px;flex:1}.card a.title{color:var(--ink);text-decoration:none;font-weight:600}
.art{width:100%;aspect-ratio:4/3;display:block;object-fit:cover;background:var(--brand-soft)}
.price{font-weight:700}.muted{color:var(--muted)}.small{font-size:.875rem}
.stock{font-size:.8rem;color:var(--ok)}.stock.low{color:var(--warn)}.stock.out{color:var(--bad)}
button,.btn{display:inline-block;background:var(--brand);color:#fff;border:0;border-radius:8px;padding:9px 16px;font:inherit;font-weight:600;cursor:pointer;text-decoration:none;text-align:center}
button:hover,.btn:hover{background:var(--brand-dark)}button:disabled{background:#94a3b8;cursor:not-allowed}.btn.ghost,button.ghost{background:#fff;color:var(--brand);border:1px solid var(--line)}
button.danger{background:#fff;color:var(--bad);border:1px solid #fecaca}
input,textarea,select{font:inherit;padding:8px 10px;border:1px solid #cbd5e1;border-radius:8px;width:100%;background:#fff}textarea{min-height:80px}
label{display:block;font-weight:600;font-size:.9rem;margin:10px 0 4px}
.row{display:flex;gap:8px;align-items:center;flex-wrap:wrap}.spacer{flex:1}
.panel{background:#fff;border:1px solid var(--line);border-radius:12px;padding:16px}
.product{display:grid;grid-template-columns:minmax(0,1fr) minmax(0,1fr);gap:24px}@media(max-width:720px){.product{grid-template-columns:1fr}}
.product .art{border-radius:12px}
table{width:100%;border-collapse:collapse;background:#fff}th,td{text-align:left;padding:9px 10px;border-bottom:1px solid var(--line);vertical-align:middle}th{font-size:.8rem;text-transform:uppercase;letter-spacing:.04em;color:var(--muted)}
.tablewrap{overflow-x:auto;border:1px solid var(--line);border-radius:12px}
.thumb{width:56px;height:42px;border-radius:6px;object-fit:cover}
.qty{width:72px}
.notice{padding:12px 14px;border-radius:10px;margin:0 0 16px;background:var(--brand-soft);border:1px solid #bfdbfe}.notice.err{background:#fef2f2;border-color:#fecaca;color:#991b1b}.notice.ok{background:#f0fdf4;border-color:#bbf7d0;color:#166534}
.badge{display:inline-block;padding:2px 9px;border-radius:999px;font-size:.78rem;font-weight:600;text-transform:capitalize}
.s-pending{background:#fef3c7;color:#92400e}.s-paid{background:#dbeafe;color:#1e40af}.s-shipped{background:#dcfce7;color:#166534}.s-failed,.s-cancelled{background:#fee2e2;color:#991b1b}
.steps{list-style:none;padding:0;margin:16px 0;display:grid;gap:10px}.steps li{display:flex;gap:12px;align-items:center}.dot{width:28px;height:28px;border-radius:50%;display:grid;place-items:center;background:#e2e8f0;color:#64748b;font-weight:700;font-size:.85rem;flex:none}.steps li.done .dot{background:var(--brand);color:#fff}.steps li.now .dot{background:#fff;border:3px solid var(--brand);color:var(--brand)}.steps li.bad .dot{background:var(--bad);color:#fff}
.empty{text-align:center;padding:40px 16px;color:var(--muted)}
details{background:#fff;border:1px solid var(--line);border-radius:10px;margin-bottom:8px}details summary{padding:10px 14px;cursor:pointer;display:flex;gap:10px;align-items:center}details .inner{padding:0 14px 14px}
.form-grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(160px,1fr));gap:0 12px}
footer{max-width:1100px;margin:auto;padding:0 16px 32px;color:var(--muted);font-size:.85rem}
`;

async function cartCount(cartId) {
  if (!cartId) return 0;
  try {
    const vals = await cache.hVals(`cart:${cartId}`);
    return vals.reduce((n, v) => n + Number(v || 0), 0);
  } catch {
    return null;
  }
}

async function layout(req, title, body, { q = "" } = {}) {
  const count = await cartCount(parseCookies(req).cart);
  return `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>${esc(title)} · ${esc(STORE_NAME)}</title><style>${CSS}</style></head><body>
<header><div class="in"><a class="logo" href="/"><i>${esc(STORE_NAME.trim()[0] || "A")}</i>${esc(STORE_NAME)}</a>
<form action="/" method="get" role="search"><input name="q" value="${esc(q)}" placeholder="Search products" aria-label="Search products"><button>Search</button></form>
<a class="cartlink" href="/cart">Cart${count === null ? "" : ` (${count})`}</a></div></header>
<main>${body}</main><footer>${esc(STORE_NAME)} · <a href="/admin">Admin</a></footer></body></html>`;
}

async function page(req, res, title, body, opts) {
  send(res, 200, await layout(req, title, body, opts));
}

async function errorPage(req, res, status, message) {
  const body = `<h1>${status === 404 ? "Not found" : "Something went wrong"}</h1><div class="notice err">${esc(message)}</div><p><a class="btn" href="/">Back to the shop</a></p>`;
  let html;
  try {
    html = await layout(req, status === 404 ? "Not found" : "Error", body);
  } catch {
    html = `<!doctype html><meta charset="utf-8"><h1>Error</h1><p>${esc(message)}</p>`;
  }
  send(res, status, html);
}

function ensureCartId(req, res) {
  let id = parseCookies(req).cart;
  if (!id || !/^[a-f0-9]{32}$/.test(id)) {
    id = crypto.randomBytes(16).toString("hex");
    res.setHeader("Set-Cookie", cookie("cart", id, CART_TTL));
  }
  return id;
}

async function loadCart(cartId) {
  if (!cartId) return [];
  const raw = await cache.hGetAll(`cart:${cartId}`);
  const ids = Object.keys(raw).map(Number).filter((n) => n > 0);
  if (!ids.length) return [];
  const { rows } = await pool.query("SELECT * FROM products WHERE id = ANY($1::int[]) ORDER BY name", [ids]);
  return rows.map((p) => ({ product: p, qty: Number(raw[p.id]) }));
}

// ---------- shop pages ----------

async function catalog(req, res, url) {
  const q = (url.searchParams.get("q") || "").trim().slice(0, 100);
  const category = (url.searchParams.get("category") || "").trim().slice(0, 60);
  const where = [];
  const args = [];
  if (q) {
    args.push(q.toLowerCase());
    where.push(`position($${args.length} in lower(name || ' ' || category || ' ' || description || ' ' || sku)) > 0`);
  }
  if (category) {
    args.push(category);
    where.push(`category = $${args.length}`);
  }
  const { rows: products } = await pool.query(
    `SELECT * FROM products ${where.length ? "WHERE " + where.join(" AND ") : ""} ORDER BY stock = 0, category, name LIMIT 200`,
    args,
  );
  const { rows: cats } = await pool.query("SELECT category, count(*)::int AS n FROM products GROUP BY category ORDER BY category");
  const chip = (label, c) => {
    const qs = new URLSearchParams();
    if (q) qs.set("q", q);
    if (c) qs.set("category", c);
    const s = qs.toString();
    return `<a class="chip${c === category ? " on" : ""}" href="/${s ? "?" + s : ""}">${esc(label)}</a>`;
  };
  const heading = q ? `Results for “${esc(q)}”` : category ? esc(category) : "All products";
  let body = `<h1>${heading}</h1><nav class="chips">${chip("All", "")}${cats.map((c) => chip(`${c.category} (${c.n})`, c.category)).join("")}</nav>`;
  if (!products.length) {
    body += `<div class="empty panel"><p><strong>No products found.</strong></p><p>${
      q || category ? `Try another search, or <a href="/">see everything</a>.` : `The catalog is empty. Add products in <a href="/admin">admin</a>.`
    }</p></div>`;
  } else {
    body += `<div class="grid">${products
      .map(
        (p) => `<article class="card"><a href="/products/${p.id}">${productImg(p)}</a><div class="body">
<span class="muted small">${esc(p.category)}</span><a class="title" href="/products/${p.id}">${esc(p.name)}</a>
<div class="row"><span class="price">${money(p.price_cents)}</span><span class="spacer"></span>${stockNote(p.stock)}</div>
<form method="post" action="/cart/add" class="row" style="margin-top:6px"><input type="hidden" name="product_id" value="${p.id}"><input type="hidden" name="qty" value="1">
<button ${p.stock <= 0 ? "disabled" : ""} style="width:100%">${p.stock <= 0 ? "Sold out" : "Add to cart"}</button></form></div></article>`,
      )
      .join("")}</div>`;
  }
  await page(req, res, q ? `Search: ${q}` : "Shop", body, { q });
}

async function productPage(req, res, id) {
  const { rows } = await pool.query("SELECT * FROM products WHERE id = $1", [id]);
  const p = rows[0];
  if (!p) return errorPage(req, res, 404, "That product does not exist (any more).");
  const max = Math.max(1, Math.min(p.stock, 20));
  const body = `<p class="small"><a href="/">Shop</a> › <a href="/?category=${encodeURIComponent(p.category)}">${esc(p.category)}</a></p>
<div class="product"><div>${productImg(p)}</div><div>
<h1>${esc(p.name)}</h1><p class="price" style="font-size:1.4rem;margin:0">${money(p.price_cents)}</p><p>${stockNote(p.stock)}</p>
<p>${esc(p.description) || '<span class="muted">No description yet.</span>'}</p>
<form method="post" action="/cart/add" class="panel"><input type="hidden" name="product_id" value="${p.id}">
<label for="qty">Quantity</label><div class="row"><input id="qty" class="qty" type="number" name="qty" min="1" max="${max}" value="1" ${p.stock <= 0 ? "disabled" : ""}>
<button ${p.stock <= 0 ? "disabled" : ""}>${p.stock <= 0 ? "Sold out" : "Add to cart"}</button></div></form>
<p class="muted small">SKU ${esc(p.sku)}</p></div></div>`;
  await page(req, res, p.name, body);
}

async function cartAdd(req, res) {
  const form = await readForm(req);
  const id = intParam(form.get("product_id"), 1, 2 ** 31 - 1);
  const qty = intParam(form.get("qty") || "1", 1, 99);
  if (!id || !qty) return errorPage(req, res, 400, "Pick a quantity between 1 and 99.");
  const { rows } = await pool.query("SELECT id, stock FROM products WHERE id = $1", [id]);
  if (!rows[0]) return errorPage(req, res, 404, "That product does not exist (any more).");
  const cartId = ensureCartId(req, res);
  const key = `cart:${cartId}`;
  const current = Number((await cache.hGet(key, String(id))) || 0);
  const next = Math.min(current + qty, 99, Math.max(rows[0].stock, 0));
  if (next <= 0) return redirect(res, `/cart?msg=${encodeURIComponent("Sorry, that product is out of stock.")}`);
  await cache.hSet(key, String(id), String(next));
  await cache.expire(key, CART_TTL);
  const note = next < current + qty ? "Added as many as we have in stock." : "Added to your cart.";
  redirect(res, `/cart?ok=${encodeURIComponent(note)}`);
}

async function cartUpdate(req, res) {
  const form = await readForm(req);
  const cartId = parseCookies(req).cart;
  if (!cartId) return redirect(res, "/cart");
  const key = `cart:${cartId}`;
  const id = intParam(form.get("product_id"), 1, 2 ** 31 - 1);
  const qty = form.get("remove") ? 0 : intParam(form.get("qty"), 0, 99);
  if (!id || qty === null) return redirect(res, `/cart?msg=${encodeURIComponent("Quantity must be between 0 and 99.")}`);
  if (qty === 0) await cache.hDel(key, String(id));
  else await cache.hSet(key, String(id), String(qty));
  redirect(res, "/cart");
}

async function cartPage(req, res, url) {
  const items = await loadCart(parseCookies(req).cart);
  const msg = url.searchParams.get("msg");
  const ok = url.searchParams.get("ok");
  let body = `<h1>Your cart</h1>${msg ? `<div class="notice err">${esc(msg)}</div>` : ""}${ok ? `<div class="notice ok">${esc(ok)}</div>` : ""}`;
  if (!items.length) {
    body += `<div class="empty panel"><p><strong>Your cart is empty.</strong></p><p><a class="btn" href="/">Browse the shop</a></p></div>`;
    return page(req, res, "Cart", body);
  }
  let total = 0;
  const rows = items
    .map(({ product: p, qty }) => {
      total += p.price_cents * qty;
      const warn = qty > p.stock ? `<div class="stock out">Only ${Math.max(p.stock, 0)} in stock</div>` : "";
      return `<tr><td>${productImg(p, "thumb")}</td><td><a href="/products/${p.id}">${esc(p.name)}</a>${warn}<div class="muted small">${money(p.price_cents)} each</div></td>
<td><form method="post" action="/cart/update" class="row"><input type="hidden" name="product_id" value="${p.id}"><input class="qty" type="number" name="qty" min="0" max="99" value="${qty}" aria-label="Quantity"><button class="ghost">Update</button><button class="danger" name="remove" value="1">Remove</button></form></td>
<td class="price">${money(p.price_cents * qty)}</td></tr>`;
    })
    .join("");
  body += `<div class="tablewrap"><table><thead><tr><th></th><th>Product</th><th>Quantity</th><th>Subtotal</th></tr></thead><tbody>${rows}</tbody>
<tfoot><tr><td></td><td colspan="2"><strong>Total</strong></td><td class="price">${money(total)}</td></tr></tfoot></table></div>
<p class="row" style="margin-top:16px"><a class="btn ghost" href="/">Keep shopping</a><span class="spacer"></span><a class="btn" href="/checkout">Checkout</a></p>`;
  await page(req, res, "Cart", body);
}

function checkoutForm(items, values = {}, error = "") {
  let total = 0;
  const lines = items
    .map(({ product: p, qty }) => {
      total += p.price_cents * qty;
      return `<tr><td>${esc(p.name)} × ${qty}</td><td class="price">${money(p.price_cents * qty)}</td></tr>`;
    })
    .join("");
  return `<h1>Checkout</h1>${error ? `<div class="notice err">${esc(error)}</div>` : ""}
<div class="product"><form method="post" action="/checkout" class="panel">
<label for="name">Full name</label><input id="name" name="name" required maxlength="120" autocomplete="name" value="${esc(values.name)}">
<label for="email">Email</label><input id="email" name="email" type="email" required maxlength="200" autocomplete="email" value="${esc(values.email)}">
<label for="address">Shipping address</label><textarea id="address" name="address" required maxlength="500" autocomplete="street-address">${esc(values.address)}</textarea>
<p class="muted small">This is a demo store: no real payment is taken. The order worker “charges” and ships your order.</p>
<button style="width:100%">Place order · ${money(total)}</button></form>
<div><div class="tablewrap"><table><tbody>${lines}</tbody><tfoot><tr><td><strong>Total</strong></td><td class="price">${money(total)}</td></tr></tfoot></table></div></div></div>`;
}

async function checkoutPage(req, res) {
  const items = await loadCart(parseCookies(req).cart);
  if (!items.length) return redirect(res, "/cart");
  await page(req, res, "Checkout", checkoutForm(items));
}

async function checkoutSubmit(req, res) {
  const form = await readForm(req);
  const cartId = parseCookies(req).cart;
  const items = await loadCart(cartId);
  if (!items.length) return redirect(res, `/cart?msg=${encodeURIComponent("Your cart is empty.")}`);
  const values = {
    name: (form.get("name") || "").trim().slice(0, 120),
    email: (form.get("email") || "").trim().slice(0, 200),
    address: (form.get("address") || "").trim().slice(0, 500),
  };
  const fail = async (msg) => send(res, 422, await layout(req, "Checkout", checkoutForm(items, values, msg)));
  if (!values.name) return fail("Please enter your name.");
  if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(values.email)) return fail("Please enter a valid email address.");
  if (values.address.length < 5) return fail("Please enter a full shipping address.");

  const client = await pool.connect();
  let orderId;
  try {
    await client.query("BEGIN");
    const ids = items.map((i) => i.product.id);
    const { rows: fresh } = await client.query("SELECT id, name, price_cents, stock FROM products WHERE id = ANY($1::int[])", [ids]);
    const byId = new Map(fresh.map((p) => [p.id, p]));
    for (const { product, qty } of items) {
      const p = byId.get(product.id);
      if (!p) throw Object.assign(new Error(`${product.name} is no longer available.`), { user: true });
      if (qty > p.stock)
        throw Object.assign(new Error(p.stock > 0 ? `Only ${p.stock} of ${p.name} left: please update your cart.` : `${p.name} just sold out: please remove it from your cart.`), { user: true });
    }
    const total = items.reduce((n, { product, qty }) => n + byId.get(product.id).price_cents * qty, 0);
    const { rows } = await client.query(
      "INSERT INTO orders (customer_name, customer_email, shipping_address, total_cents) VALUES ($1, $2, $3, $4) RETURNING id",
      [values.name, values.email, values.address, total],
    );
    orderId = rows[0].id;
    for (const { product, qty } of items) {
      const p = byId.get(product.id);
      await client.query(
        "INSERT INTO order_items (order_id, product_id, product_name, unit_price_cents, quantity) VALUES ($1, $2, $3, $4, $5)",
        [orderId, p.id, p.name, p.price_cents, qty],
      );
    }
    await client.query("COMMIT");
  } catch (err) {
    await client.query("ROLLBACK").catch(() => {});
    if (err.user) return fail(err.message);
    throw err;
  } finally {
    client.release();
  }
  console.log(`order #${orderId} placed by ${values.email}: ${items.length} line(s)`);
  await cache.del(`cart:${cartId}`).catch(() => {});
  const mine = (parseCookies(req).myorders || "").split(",").filter((s) => /^\d+$/.test(s));
  mine.unshift(String(orderId));
  redirect(res, `/orders/${orderId}?placed=1`, { "Set-Cookie": cookie("myorders", mine.slice(0, 20).join(","), 60 * 60 * 24 * 90) });
}

async function orderPage(req, res, id, url) {
  const { rows } = await pool.query("SELECT * FROM orders WHERE id = $1", [id]);
  const o = rows[0];
  if (!o) return errorPage(req, res, 404, `There is no order #${id}.`);
  const { rows: items } = await pool.query("SELECT * FROM order_items WHERE order_id = $1 ORDER BY id", [id]);
  // Full contact details only for the browser that placed the order (or an admin).
  const mine = (parseCookies(req).myorders || "").split(",").includes(String(o.id)) || isAdmin(req);
  const t = (d) => (d ? new Date(d).toLocaleString("en-US", { dateStyle: "medium", timeStyle: "short", timeZone: "UTC" }) + " UTC" : "");
  const failed = o.status === "failed" || o.status === "cancelled";
  const reached = { pending: 1, paid: 2, shipped: 3 }[o.status] || 1;
  const step = (n, title, when) => {
    let cls = n < reached || (n === reached && n === 3) ? "done" : n === reached ? "now" : "";
    if (failed && n === 2) cls = "bad";
    return `<li class="${cls}"><span class="dot">${cls === "bad" ? "!" : cls === "done" ? "✓" : n}</span><div><strong>${title}</strong><div class="muted small">${esc(when)}</div></div></li>`;
  };
  const live = o.status === "pending" || o.status === "paid";
  let body = url.searchParams.get("placed")
    ? `<div class="notice ok"><strong>Thank you${mine ? `, ${esc(o.customer_name.split(" ")[0])}` : ""}!</strong> Your order is placed. This page updates as we process it.</div>`
    : "";
  body += `<h1>Order #${o.id} ${badge(o.status)}</h1><p class="muted">${esc(STATUS_LABEL[o.status] || o.status)}</p>
<div class="product"><div class="panel"><h2 style="margin-top:0">Progress</h2><ol class="steps">
${step(1, "Order received", t(o.created_at))}
${failed ? step(2, o.status === "cancelled" ? "Cancelled" : "Payment failed", o.note) : step(2, "Payment taken", o.paid_at ? t(o.paid_at) : "waiting for the order worker")}
${failed ? "" : step(3, "Shipped", o.shipped_at ? t(o.shipped_at) : o.paid_at ? "being packed" : "")}
</ol>${o.note && !failed ? `<p class="muted small">${esc(o.note)}</p>` : ""}
${live ? `<p class="muted small">Refreshing automatically every few seconds…</p>` : ""}</div>
<div><div class="tablewrap"><table><tbody>${items
    .map((i) => `<tr><td>${esc(i.product_name)} × ${i.quantity}</td><td class="price">${money(i.unit_price_cents * i.quantity)}</td></tr>`)
    .join("")}</tbody><tfoot><tr><td><strong>Total</strong></td><td class="price">${money(o.total_cents)}</td></tr></tfoot></table></div>
${mine ? `<div class="panel" style="margin-top:16px"><strong>Ship to</strong><div>${esc(o.customer_name)}</div><div style="white-space:pre-line">${esc(o.shipping_address)}</div><div class="muted small">${esc(o.customer_email)}</div></div>` : ""}
</div></div><p style="margin-top:20px"><a class="btn ghost" href="/">Continue shopping</a></p>`;
  let html = await layout(req, `Order #${o.id}`, body);
  if (live) html = html.replace("<head>", '<head><meta http-equiv="refresh" content="4">');
  send(res, 200, html);
}

// ---------- admin ----------

const adminCookieValue = () => crypto.createHash("sha256").update(`acme-admin:${ADMIN_TOKEN}`).digest("hex");

function isAdmin(req) {
  if (!ADMIN_TOKEN) return true;
  const got = Buffer.from(parseCookies(req).admin || "");
  const want = Buffer.from(adminCookieValue());
  return got.length === want.length && crypto.timingSafeEqual(got, want);
}

async function adminLogin(req, res) {
  const form = await readForm(req);
  const token = Buffer.from(form.get("token") || "");
  const want = Buffer.from(ADMIN_TOKEN);
  if (!ADMIN_TOKEN || (token.length === want.length && crypto.timingSafeEqual(token, want))) {
    return redirect(res, "/admin", { "Set-Cookie": cookie("admin", adminCookieValue(), 60 * 60 * 12) });
  }
  send(res, 401, await layout(req, "Admin", loginForm("That token is not right.")));
}

function loginForm(error = "") {
  return `<h1>Admin</h1>${error ? `<div class="notice err">${esc(error)}</div>` : ""}<form method="post" action="/admin/login" class="panel" style="max-width:420px">
<label for="token">Admin token</label><input id="token" name="token" type="password" required autocomplete="current-password"><p><button>Sign in</button></p></form>`;
}

function productFields(p = {}) {
  return `<div class="form-grid"><div><label>Name</label><input name="name" required maxlength="120" value="${esc(p.name)}"></div>
<div><label>Category</label><input name="category" required maxlength="60" value="${esc(p.category)}" list="cats"></div>
<div><label>Price</label><input name="price" required inputmode="decimal" value="${p.price_cents != null ? (p.price_cents / 100).toFixed(2) : ""}" placeholder="19.99"></div>
<div><label>Stock</label><input name="stock" type="number" min="0" max="1000000" required value="${esc(p.stock ?? 0)}"></div></div>
<label>Description</label><textarea name="description" maxlength="2000">${esc(p.description)}</textarea>`;
}

function readProductForm(form) {
  const name = (form.get("name") || "").trim().slice(0, 120);
  const category = (form.get("category") || "").trim().slice(0, 60) || "General";
  const description = (form.get("description") || "").trim().slice(0, 2000);
  const price = parsePrice(form.get("price"));
  const stock = intParam(form.get("stock"), 0, 1000000);
  if (!name) return { error: "A product needs a name." };
  if (price === null) return { error: "Price must be a number like 19.99." };
  if (stock === null) return { error: "Stock must be a whole number, 0 or more." };
  return { name, category, description, price, stock };
}

async function adminPage(req, res, url) {
  if (!isAdmin(req)) return page(req, res, "Admin", loginForm());
  const [{ rows: products }, { rows: orders }, { rows: reports }, { rows: counts }] = await Promise.all([
    pool.query("SELECT * FROM products ORDER BY category, name"),
    pool.query(
      "SELECT o.*, (SELECT coalesce(sum(quantity), 0)::int FROM order_items WHERE order_id = o.id) AS items FROM orders o ORDER BY id DESC LIMIT 25",
    ),
    pool.query("SELECT * FROM daily_reports ORDER BY report_date DESC LIMIT 14"),
    pool.query("SELECT status, count(*)::int AS n FROM orders GROUP BY status"),
  ]);
  const msg = url.searchParams.get("msg");
  const ok = url.searchParams.get("ok");
  const cats = [...new Set(products.map((p) => p.category))];
  const countOf = (s) => counts.find((c) => c.status === s)?.n || 0;
  let body = `<div class="row"><h1>Admin</h1><span class="spacer"></span>${ADMIN_TOKEN ? `<form method="post" action="/admin/logout"><button class="ghost">Sign out</button></form>` : ""}</div>
${ADMIN_TOKEN ? "" : `<div class="notice">This page is open to anyone: set <code>ADMIN_TOKEN</code> to protect it.</div>`}
${msg ? `<div class="notice err">${esc(msg)}</div>` : ""}${ok ? `<div class="notice ok">${esc(ok)}</div>` : ""}
<p class="row">${["pending", "paid", "shipped", "failed", "cancelled"].map((s) => `${badge(s)} <strong>${countOf(s)}</strong>`).join(" &nbsp; ")}</p>
<datalist id="cats">${cats.map((c) => `<option value="${esc(c)}">`).join("")}</datalist>
<h2>Recent orders</h2>`;
  body += orders.length
    ? `<div class="tablewrap"><table><thead><tr><th>#</th><th>Customer</th><th>Items</th><th>Total</th><th>Status</th><th>Placed (UTC)</th><th></th></tr></thead><tbody>${orders
        .map(
          (o) => `<tr><td><a href="/orders/${o.id}">${o.id}</a></td><td>${esc(o.customer_name)}<div class="muted small">${esc(o.customer_email)}</div></td><td>${o.items}</td><td class="price">${money(o.total_cents)}</td><td>${badge(o.status)}${o.note ? `<div class="muted small">${esc(o.note)}</div>` : ""}</td>
<td class="small">${new Date(o.created_at).toISOString().slice(0, 16).replace("T", " ")}</td>
<td>${o.status === "pending" ? `<form method="post" action="/admin/orders/${o.id}/cancel"><button class="danger">Cancel</button></form>` : ""}</td></tr>`,
        )
        .join("")}</tbody></table></div>`
    : `<div class="empty panel">No orders yet.</div>`;
  body += `<h2>Daily reports</h2>`;
  body += reports.length
    ? `<div class="tablewrap"><table><thead><tr><th>Day</th><th>Orders</th><th>Paid</th><th>Items</th><th>Revenue</th><th>Top products</th><th>Generated (UTC)</th></tr></thead><tbody>${reports
        .map((r) => {
          const top = (Array.isArray(r.top_products) ? r.top_products : []).slice(0, 3).map((t) => `${esc(t.name)} (${esc(t.quantity)})`).join(", ");
          return `<tr><td>${new Date(r.report_date).toISOString().slice(0, 10)}${r.partial ? ' <span class="muted small">so far</span>' : ""}</td><td>${r.orders_count}</td><td>${r.paid_count}</td><td>${r.items_sold}</td><td class="price">${money(r.revenue_cents)}</td><td class="small">${top || "—"}</td><td class="small">${new Date(r.generated_at).toISOString().slice(0, 16).replace("T", " ")}</td></tr>`;
        })
        .join("")}</tbody></table></div>`
    : `<div class="empty panel">No reports yet. The sales-report cron job writes one row per day.</div>`;
  body += `<h2>Add a product</h2><form method="post" action="/admin/products" class="panel">${productFields()}<p><button>Add product</button></p></form>
<h2>Products (${products.length})</h2>`;
  body += products.length
    ? products
        .map(
          (p) => `<details><summary>${productImg(p, "thumb")}<span><strong>${esc(p.name)}</strong><div class="muted small">${esc(p.category)} · ${money(p.price_cents)} · ${p.stock} in stock</div></span></summary>
<div class="inner"><form method="post" action="/admin/products/${p.id}">${productFields(p)}<p class="row"><button>Save</button><span class="muted small">SKU ${esc(p.sku)}${p.image_key ? " · has uploaded image" : ""}</span></p></form></div></details>`,
        )
        .join("")
    : `<div class="empty panel">No products yet: add the first one above.</div>`;
  await page(req, res, "Admin", body);
}

async function adminCreateProduct(req, res) {
  if (!isAdmin(req)) return redirect(res, "/admin");
  const v = readProductForm(await readForm(req));
  if (v.error) return redirect(res, `/admin?msg=${encodeURIComponent(v.error)}`);
  const base = v.name.toUpperCase().replace(/[^A-Z0-9]+/g, "-").replace(/^-|-$/g, "").slice(0, 16) || "ITEM";
  const sku = `${base}-${crypto.randomBytes(2).toString("hex").toUpperCase()}`;
  const { rows } = await pool.query(
    "INSERT INTO products (sku, name, category, description, price_cents, stock) VALUES ($1, $2, $3, $4, $5, $6) RETURNING id",
    [sku, v.name, v.category, v.description, v.price, v.stock],
  );
  console.log(`admin: added product #${rows[0].id} ${v.name}`);
  redirect(res, `/admin?ok=${encodeURIComponent(`Added ${v.name}.`)}`);
}

async function adminUpdateProduct(req, res, id) {
  if (!isAdmin(req)) return redirect(res, "/admin");
  const v = readProductForm(await readForm(req));
  if (v.error) return redirect(res, `/admin?msg=${encodeURIComponent(v.error)}`);
  const { rowCount } = await pool.query(
    "UPDATE products SET name = $2, category = $3, description = $4, price_cents = $5, stock = $6, updated_at = now() WHERE id = $1",
    [id, v.name, v.category, v.description, v.price, v.stock],
  );
  if (!rowCount) return redirect(res, `/admin?msg=${encodeURIComponent("That product no longer exists.")}`);
  console.log(`admin: updated product #${id}`);
  redirect(res, `/admin?ok=${encodeURIComponent(`Saved ${v.name}.`)}`);
}

async function adminCancelOrder(req, res, id) {
  if (!isAdmin(req)) return redirect(res, "/admin");
  const { rowCount } = await pool.query(
    "UPDATE orders SET status = 'cancelled', note = 'Cancelled by the store', updated_at = now() WHERE id = $1 AND status = 'pending'",
    [id],
  );
  redirect(res, rowCount ? `/admin?ok=${encodeURIComponent(`Order #${id} cancelled.`)}` : `/admin?msg=${encodeURIComponent(`Order #${id} is no longer pending.`)}`);
}

// ---------- health & art ----------

async function healthz(res) {
  const checks = {};
  await Promise.all([
    withTimeout(pool.query("SELECT 1"), 3000).then(() => (checks.postgres = "ok"), (e) => (checks.postgres = `error: ${e.message}`)),
    withTimeout(cache.ping(), 3000).then(() => (checks.cache = "ok"), (e) => (checks.cache = `error: ${e.message}`)),
  ]);
  const ok = Object.values(checks).every((v) => v === "ok");
  res.writeHead(ok ? 200 : 503, { "Content-Type": "application/json", "Cache-Control": "no-store" });
  res.end(JSON.stringify({ ok, checks }));
}

async function art(res, id) {
  const { rows } = await pool.query("SELECT id, name, category FROM products WHERE id = $1", [id]);
  if (!rows[0]) return send(res, 404, "not found", { "Content-Type": "text/plain" });
  res.writeHead(200, { "Content-Type": "image/svg+xml", "Cache-Control": "public, max-age=3600" });
  res.end(productSvg(rows[0]));
}

// ---------- routing ----------

async function route(req, res) {
  const url = new URL(req.url, "http://localhost");
  const p = url.pathname;
  const m = (re) => p.match(re);
  const get = req.method === "GET" || req.method === "HEAD";
  const post = req.method === "POST";
  let r;
  if (p === "/healthz") return healthz(res);
  if (get && p === "/") return catalog(req, res, url);
  if (get && (r = m(/^\/products\/(\d{1,9})$/))) return productPage(req, res, Number(r[1]));
  if (get && (r = m(/^\/art\/(\d{1,9})\.svg$/))) return art(res, Number(r[1]));
  if (get && p === "/cart") return cartPage(req, res, url);
  if (post && p === "/cart/add") return cartAdd(req, res);
  if (post && p === "/cart/update") return cartUpdate(req, res);
  if (get && p === "/checkout") return checkoutPage(req, res);
  if (post && p === "/checkout") return checkoutSubmit(req, res);
  if (get && (r = m(/^\/orders\/(\d{1,9})$/))) return orderPage(req, res, Number(r[1]), url);
  if (get && p === "/admin") return adminPage(req, res, url);
  if (post && p === "/admin/login") return adminLogin(req, res);
  if (post && p === "/admin/logout") return redirect(res, "/admin", { "Set-Cookie": cookie("admin", "", 0) });
  if (post && p === "/admin/products") return adminCreateProduct(req, res);
  if (post && (r = m(/^\/admin\/products\/(\d{1,9})$/))) return adminUpdateProduct(req, res, Number(r[1]));
  if (post && (r = m(/^\/admin\/orders\/(\d{1,9})\/cancel$/))) return adminCancelOrder(req, res, Number(r[1]));
  if (get && p === "/favicon.ico") return send(res, 204, "");
  return errorPage(req, res, 404, "There is no page at this address.");
}

function friendly(err) {
  const m = String(err && err.message);
  if (/client is closed|connection is closed|socket|offline|ECONNREFUSED/i.test(m) && !/postgres/i.test(m))
    return "The cart service (Valkey) is unavailable right now. Please try again in a moment.";
  return "We hit an unexpected problem. Please try again in a moment.";
}

const server = http.createServer((req, res) => {
  route(req, res).catch(async (err) => {
    if (err.status === 413) return send(res, 413, "Form too large", { "Content-Type": "text/plain" });
    console.error(`${req.method} ${req.url} failed:`, err);
    if (!res.headersSent) await errorPage(req, res, 500, friendly(err)).catch(() => res.end());
    else res.end();
  });
});

async function connectWithRetry(name, fn, deadlineMs = 90000) {
  const start = Date.now();
  for (let attempt = 1; ; attempt++) {
    try {
      await fn();
      console.log(`${name}: connected`);
      return;
    } catch (err) {
      if (Date.now() - start > deadlineMs) throw new Error(`${name}: gave up after ${attempt} attempts: ${err.message}`);
      console.log(`${name}: not ready (${err.message}), retrying…`);
      await sleep(Math.min(1000 * attempt, 5000));
    }
  }
}

async function main() {
  await Promise.all([
    connectWithRetry("postgres", () => pool.query(SCHEMA)),
    // The client keeps reconnecting on its own (reconnectStrategy); we just wait until it is ready.
    (cache.connect().catch(() => {}),
    connectWithRetry("valkey", async () => {
      if (!cache.isReady) throw new Error("not connected yet");
      await cache.ping();
    })),
  ]);
  server.listen(PORT, "0.0.0.0", () => console.log(`${STORE_NAME} listening on 0.0.0.0:${PORT}`));
}

function shutdown() {
  console.log("shutting down");
  server.close();
  Promise.allSettled([pool.end(), cache.quit()]).finally(() => process.exit(0));
  setTimeout(() => process.exit(0), 5000).unref();
}
process.on("SIGTERM", shutdown);
process.on("SIGINT", shutdown);

main().catch((err) => {
  console.error(err.message);
  process.exit(1);
});
