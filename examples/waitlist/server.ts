// Globex Lens waitlist: signup form, referral links that move people up, position lookup,
// and an admin page with CSV export. Bun.serve + bun:sqlite, no dependencies.
import { Database } from "bun:sqlite";
import { mkdirSync } from "node:fs";
import { join } from "node:path";
import { randomBytes, timingSafeEqual } from "node:crypto";

const PORT = Number(process.env.PORT ?? 8080);
const DATA_DIR = process.env.DATA_DIR || "./data";
const ADMIN_TOKEN = process.env.ADMIN_TOKEN ?? "";
const REFERRAL_BOOST = 5; // each confirmed referral moves you up this many places

// ---------- database ----------
let db: Database;
let dbError = "";

function openDb(): Database {
  mkdirSync(DATA_DIR, { recursive: true });
  const d = new Database(join(DATA_DIR, "waitlist.sqlite"), { create: true });
  d.exec("PRAGMA journal_mode = WAL; PRAGMA busy_timeout = 5000; PRAGMA foreign_keys = ON;");
  d.exec(`CREATE TABLE IF NOT EXISTS signups (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    email       TEXT NOT NULL UNIQUE COLLATE NOCASE,
    name        TEXT NOT NULL,
    company     TEXT NOT NULL DEFAULT '',
    role        TEXT NOT NULL DEFAULT '',
    code        TEXT NOT NULL UNIQUE,
    referred_by INTEGER REFERENCES signups(id),
    created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
  )`);
  d.exec("CREATE INDEX IF NOT EXISTS signups_referred_by ON signups(referred_by)");
  // Single-use form tokens: double-submit protection that works without JS.
  d.exec(`CREATE TABLE IF NOT EXISTS form_tokens (
    token      TEXT PRIMARY KEY,
    signup_id  INTEGER,
    created_at INTEGER NOT NULL
  )`);
  return d;
}

async function connect() {
  const deadline = Date.now() + 90_000;
  for (;;) {
    try {
      db = openDb();
      dbError = "";
      seed();
      return;
    } catch (e) {
      dbError = String(e);
      if (Date.now() > deadline) throw e;
      console.error("database not ready, retrying:", dbError);
      await Bun.sleep(2000);
    }
  }
}

function newCode(): string {
  return randomBytes(6).toString("base64url").replace(/[-_]/g, "x").slice(0, 8);
}

function seed() {
  const { n } = db.query("SELECT COUNT(*) AS n FROM signups").get() as { n: number };
  if (n > 0) return;
  const people: [string, string, string, string, number | null, number][] = [
    ["Hank Scorpio", "hank@globex.example", "Globex", "Founder", null, 9],
    ["Frank Grimes", "frank@powerplant.example", "Springfield Nuclear", "Engineer", 1, 8],
    ["Peter Gibbons", "peter@initech.example", "Initech", "Software engineer", null, 7],
    ["Samir Nagheenanajar", "samir@initech.example", "Initech", "Software engineer", 3, 6],
    ["Michael Bolton", "michael@initech.example", "Initech", "Engineering manager", 3, 6],
    ["Elaine Benes", "elaine@pendant.example", "Pendant Publishing", "Product manager", null, 4],
    ["Jian Yang", "jian@hooli.example", "Hooli", "Founder", null, 2],
    ["Monica Hall", "monica@raviga.example", "Raviga", "Investor", 7, 1],
  ];
  const ins = db.prepare(
    "INSERT INTO signups (name, email, company, role, code, referred_by, created_at) VALUES (?, ?, ?, ?, ?, ?, strftime('%Y-%m-%dT%H:%M:%SZ','now', ?))",
  );
  db.transaction(() => {
    for (const [name, email, company, role, ref, daysAgo] of people) {
      ins.run(name, email, company, role, newCode(), ref, `-${daysAgo} days`);
    }
  })();
  console.log(`seeded ${people.length} sample signups`);
}

// Position: order by (join order - REFERRAL_BOOST * referrals); ties by join time.
const RANKED = `
  WITH ranked AS (
    SELECT s.*,
      (SELECT COUNT(*) FROM signups r WHERE r.referred_by = s.id) AS referrals,
      r2.name AS referrer_name
    FROM signups s LEFT JOIN signups r2 ON r2.id = s.referred_by
  )
  SELECT *, ROW_NUMBER() OVER (ORDER BY (id - ${REFERRAL_BOOST} * referrals), id) AS position
  FROM ranked`;

type Row = {
  id: number; email: string; name: string; company: string; role: string; code: string;
  referred_by: number | null; created_at: string; referrals: number; referrer_name: string | null; position: number;
};

function byCode(code: string): Row | null {
  return db.query(`SELECT * FROM (${RANKED}) WHERE code = ?`).get(code) as Row | null;
}
function byEmail(email: string): Row | null {
  return db.query(`SELECT * FROM (${RANKED}) WHERE email = ? COLLATE NOCASE`).get(email) as Row | null;
}
function total(): number {
  return (db.query("SELECT COUNT(*) AS n FROM signups").get() as { n: number }).n;
}

// ---------- html helpers ----------
const esc = (s: unknown) =>
  String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]!);

const CSS = `
:root{--v:#7c3aed;--v6:#6d28d9;--v1:#ede9fe;--v0:#f5f3ff;--ink:#1e1b2e;--mut:#5b5670;--line:#e7e4f0}
*{box-sizing:border-box}body{margin:0;font:16px/1.55 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;color:var(--ink);background:radial-gradient(900px 420px at 85% -10%,var(--v1),transparent 60%),#fff;min-height:100vh}
a{color:var(--v)}.wrap{max-width:980px;margin:0 auto;padding:0 20px}
header{display:flex;align-items:center;gap:10px;height:64px;font-weight:700}header a{color:var(--ink);text-decoration:none;display:flex;align-items:center;gap:10px}
header nav{margin-left:auto;display:flex;gap:18px;font-weight:500}header nav a{color:var(--mut)}
.grid{display:grid;grid-template-columns:1.1fr 1fr;gap:40px;align-items:start;padding:40px 0 64px}
@media(max-width:820px){.grid{grid-template-columns:1fr;padding-top:16px}}
h1{font-size:clamp(2rem,4.5vw,2.9rem);line-height:1.15;letter-spacing:-.02em;margin:.2em 0 .4em}
.eyebrow{font-size:.8rem;font-weight:700;letter-spacing:.08em;text-transform:uppercase;color:var(--v)}
.lead{color:var(--mut);font-size:1.12rem}
.card{background:#fff;border:1px solid var(--line);border-radius:16px;padding:26px;box-shadow:0 1px 2px rgba(30,27,46,.06),0 10px 30px rgba(30,27,46,.07)}
form{display:grid;gap:14px}label{display:grid;gap:6px;font-weight:600;font-size:.92rem}
input,select{font:inherit;padding:11px 12px;border:1px solid #d6d1e6;border-radius:10px;width:100%;background:#fff}
input:focus,select:focus{outline:2px solid var(--v1);border-color:var(--v)}
.row{display:grid;grid-template-columns:1fr 1fr;gap:12px}@media(max-width:480px){.row{grid-template-columns:1fr}}
button,.btn{font:inherit;font-weight:600;background:var(--v);color:#fff;border:0;border-radius:10px;padding:12px 18px;cursor:pointer;text-decoration:none;display:inline-block;text-align:center}
button:hover,.btn:hover{background:var(--v6)}button[disabled]{opacity:.6;cursor:wait}
.btn.ghost{background:#fff;color:var(--ink);border:1px solid var(--line)}
.err{background:#fef2f2;border:1px solid #fecaca;color:#991b1b;padding:10px 14px;border-radius:10px}
.note{background:var(--v0);border:1px solid var(--v1);padding:10px 14px;border-radius:10px;color:var(--v6)}
.muted{color:var(--mut)}small{color:var(--mut)}
.big{font-size:4rem;font-weight:800;color:var(--v);letter-spacing:-.04em;line-height:1}
.share{display:flex;gap:8px}.share input{font-family:ui-monospace,Menlo,monospace;font-size:.9rem}
.checks{list-style:none;padding:0}.checks li{padding-left:26px;position:relative;margin:8px 0}
.checks li:before{content:"✓";position:absolute;left:0;color:var(--v);font-weight:800}
table{width:100%;border-collapse:collapse;font-size:.92rem}th,td{text-align:left;padding:10px 8px;border-bottom:1px solid var(--line);vertical-align:top}
th{font-size:.78rem;text-transform:uppercase;letter-spacing:.05em;color:var(--mut)}
.scroll{overflow-x:auto}.pill{background:var(--v1);color:var(--v6);border-radius:999px;padding:1px 9px;font-weight:700;font-size:.8rem}
.stats{display:flex;gap:28px;flex-wrap:wrap;margin:8px 0 20px}.stats b{display:block;font-size:1.6rem;color:var(--v)}
footer{border-top:1px solid var(--line);padding:24px 0;color:var(--mut);font-size:.88rem}
`;

const LOGO = `<svg width="28" height="28" viewBox="0 0 32 32" aria-hidden="true"><rect width="32" height="32" rx="9" fill="#7c3aed"/><circle cx="16" cy="16" r="7.5" fill="none" stroke="#fff" stroke-width="2.4"/><circle cx="21.5" cy="10.5" r="2.4" fill="#fff"/></svg>`;

function layout(title: string, body: string, status = 200, headers: Record<string, string> = {}) {
  const html = `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>${esc(title)}</title><meta name="theme-color" content="#7c3aed"><style>${CSS}</style></head><body>
<div class="wrap"><header><a href="/">${LOGO} Globex Lens</a><nav><a href="/position">Check my spot</a></nav></header></div>
<main class="wrap">${body}</main>
<footer><div class="wrap">&copy; 2026 Globex Corporation · Early access to Lens, request tracing for teams.</div></footer>
<script>document.addEventListener("submit",e=>{const b=e.target.querySelector("button[type=submit]");if(b&&!e.target.dataset.sent){e.target.dataset.sent=1;setTimeout(()=>{b.disabled=true;b.textContent="Saving…"},0)}else if(b){e.preventDefault()}});
document.querySelectorAll("[data-copy]").forEach(b=>b.addEventListener("click",()=>{const i=document.getElementById(b.dataset.copy);navigator.clipboard&&navigator.clipboard.writeText(i.value);b.textContent="Copied"}));</script>
</body></html>`;
  return new Response(html, { status, headers: { "Content-Type": "text/html; charset=utf-8", ...headers } });
}

function baseUrl(req: Request): string {
  const env = process.env.PUBLIC_URL || process.env.TARMAC_PUBLIC_URL;
  if (env) return env.replace(/\/$/, "");
  const u = new URL(req.url);
  const proto = req.headers.get("x-forwarded-proto") ?? u.protocol.replace(":", "");
  const host = req.headers.get("x-forwarded-host") ?? req.headers.get("host") ?? u.host;
  return `${proto}://${host}`;
}

function issueToken(): string {
  const t = randomBytes(16).toString("hex");
  db.query("INSERT INTO form_tokens (token, created_at) VALUES (?, ?)").run(t, Date.now());
  db.query("DELETE FROM form_tokens WHERE created_at < ?").run(Date.now() - 86_400_000);
  return t;
}

const ROLES = ["Software engineer", "Engineering manager", "SRE / DevOps", "Founder", "Product manager", "Other"];

function homePage(req: Request, opts: { ref?: string; error?: string; values?: Record<string, string> } = {}) {
  const v = opts.values ?? {};
  const referrer = opts.ref ? byCode(opts.ref) : null;
  const token = issueToken();
  const count = total();
  return layout("Join the Globex Lens waitlist", `
<div class="grid">
  <div>
    <span class="eyebrow">Private beta</span>
    <h1>Get early access to Globex Lens</h1>
    <p class="lead">Lens traces every request across your services and points at the line of code that made it slow. We're letting new teams in every week.</p>
    <ul class="checks"><li>Free for side projects, forever</li><li>Your own referral link: every friend who joins moves you up ${REFERRAL_BOOST} places</li><li>No spam: one email when it's your turn</li></ul>
    <p class="muted"><b>${count.toLocaleString("en-US")}</b> people are already on the list.</p>
  </div>
  <div class="card">
    ${referrer ? `<p class="note">${esc(referrer.name)} invited you. Joining moves them up the list.</p>` : ""}
    ${opts.error ? `<p class="err" role="alert">${esc(opts.error)}</p>` : ""}
    <form method="post" action="/join">
      <input type="hidden" name="token" value="${token}">
      <input type="hidden" name="ref" value="${esc(referrer ? referrer.code : "")}">
      <label>Work email <input type="email" name="email" required maxlength="200" autocomplete="email" value="${esc(v.email)}" placeholder="you@company.com"></label>
      <label>Full name <input name="name" required maxlength="100" autocomplete="name" value="${esc(v.name)}"></label>
      <div class="row">
        <label>Company <input name="company" maxlength="100" autocomplete="organization" value="${esc(v.company)}"></label>
        <label>Role <select name="role">${["", ...ROLES].map((r) => `<option${r === v.role ? " selected" : ""} value="${esc(r)}">${r ? esc(r) : "Choose…"}</option>`).join("")}</select></label>
      </div>
      <button type="submit">Join the waitlist</button>
      <small>Already signed up? <a href="/position">Check your spot</a>.</small>
    </form>
  </div>
</div>`);
}

function statusPage(req: Request, row: Row, fresh: boolean) {
  const link = `${baseUrl(req)}/r/${row.code}`;
  const n = total();
  const ahead = row.position - 1;
  return layout(`You're #${row.position} on the Globex Lens waitlist`, `
<div class="grid">
  <div>
    <span class="eyebrow">${fresh ? "You're on the list" : "Your spot"}</span>
    <h1>${fresh ? `Thanks, ${esc(row.name.split(" ")[0])}!` : `Hi ${esc(row.name.split(" ")[0])}`}</h1>
    <p class="lead">You're number</p>
    <div class="big">#${row.position}</div>
    <p class="muted">of ${n.toLocaleString("en-US")} · ${ahead === 0 ? "you're first in line" : `${ahead} ${ahead === 1 ? "person" : "people"} ahead of you`}</p>
    <p class="muted">Signed up as ${esc(row.email)}${row.referrer_name ? `, invited by ${esc(row.referrer_name)}` : ""}.</p>
  </div>
  <div class="card">
    <h2 style="margin-top:0">Share to move up</h2>
    <p class="muted">Every person who joins with your link moves you up ${REFERRAL_BOOST} places.</p>
    <div class="share"><input id="link" readonly value="${esc(link)}" onfocus="this.select()"><button type="button" data-copy="link">Copy</button></div>
    <div class="stats"><div><b>${row.referrals}</b><small>${row.referrals === 1 ? "friend joined" : "friends joined"}</small></div><div><b>${row.referrals * REFERRAL_BOOST}</b><small>places gained</small></div></div>
    <p><a class="btn ghost" href="mailto:?subject=${encodeURIComponent("Early access to Globex Lens")}&body=${encodeURIComponent(`I'm on the Globex Lens waitlist. Join with my link: ${link}`)}">Share by email</a></p>
    <small>Bookmark this page to check back: <a href="/s/${esc(row.code)}">/s/${esc(row.code)}</a></small>
  </div>
</div>`);
}

function positionPage(opts: { error?: string; email?: string } = {}) {
  return layout("Check your spot · Globex Lens", `
<div class="grid"><div><span class="eyebrow">Waitlist</span><h1>Check your spot</h1><p class="lead">Enter the email you signed up with to see your position and your referral link.</p></div>
<div class="card">${opts.error ? `<p class="err" role="alert">${esc(opts.error)}</p>` : ""}
<form method="post" action="/position"><label>Email <input type="email" name="email" required value="${esc(opts.email)}" autocomplete="email"></label><button type="submit">Look up my spot</button>
<small>Not on the list yet? <a href="/">Join here</a>.</small></form></div></div>`);
}

// ---------- admin ----------
function adminAuthorized(req: Request, url: URL): "ok" | "disabled" | "denied" {
  if (!ADMIN_TOKEN) return "disabled";
  const auth = req.headers.get("authorization") ?? "";
  let given = url.searchParams.get("token") ?? "";
  if (auth.startsWith("Bearer ")) given = auth.slice(7);
  const cookie = (req.headers.get("cookie") ?? "").match(/(?:^|;\s*)wl_admin=([^;]+)/);
  if (!given && cookie) given = decodeURIComponent(cookie[1]);
  const a = Buffer.from(given), b = Buffer.from(ADMIN_TOKEN);
  return a.length === b.length && timingSafeEqual(a, b) ? "ok" : "denied";
}

function allRows(): Row[] {
  return db.query(`SELECT * FROM (${RANKED}) ORDER BY position`).all() as Row[];
}

function adminPage(rows: Row[], q: string) {
  const shown = q
    ? rows.filter((r) => [r.email, r.name, r.company, r.role].some((f) => f.toLowerCase().includes(q.toLowerCase())))
    : rows;
  const refs = rows.reduce((s, r) => s + (r.referred_by ? 1 : 0), 0);
  const today = rows.filter((r) => Date.now() - Date.parse(r.created_at) < 86_400_000).length;
  return layout("Admin · Waitlist", `
<div style="padding:24px 0 64px">
  <div style="display:flex;justify-content:space-between;align-items:center;flex-wrap:wrap;gap:12px"><h1 style="margin:0">Signups</h1>
  <div style="display:flex;gap:8px"><a class="btn ghost" href="/admin/export.csv">Export CSV</a><form method="post" action="/admin/logout"><button class="btn ghost" style="color:var(--ink)">Sign out</button></form></div></div>
  <div class="stats"><div><b>${rows.length}</b><small>total</small></div><div><b>${today}</b><small>last 24h</small></div><div><b>${refs}</b><small>via referral</small></div></div>
  <form method="get" action="/admin" style="display:flex;gap:8px;max-width:420px;margin-bottom:16px"><input name="q" value="${esc(q)}" placeholder="Search email, name, company"><button>Search</button></form>
  ${shown.length === 0 ? `<p class="note">${q ? "No signups match that search." : "No signups yet. Share the waitlist page to get the first one."}</p>` : `
  <div class="card scroll" style="padding:8px 16px"><table><thead><tr><th>#</th><th>Name</th><th>Email</th><th>Company</th><th>Role</th><th>Referrals</th><th>Invited by</th><th>Joined</th></tr></thead><tbody>
  ${shown.map((r) => `<tr><td><span class="pill">${r.position}</span></td><td>${esc(r.name)}</td><td><a href="mailto:${esc(r.email)}">${esc(r.email)}</a></td><td>${esc(r.company)}</td><td>${esc(r.role)}</td><td>${r.referrals}</td><td>${esc(r.referrer_name ?? "")}</td><td><small>${esc(r.created_at.slice(0, 16).replace("T", " "))}</small></td></tr>`).join("")}
  </tbody></table></div>`}
</div>`);
}

function adminLogin(error = "", disabled = false) {
  return layout("Admin sign-in · Waitlist", `<div class="grid"><div><h1>Admin</h1><p class="lead">${disabled ? "The admin page is turned off. Set the <code>ADMIN_TOKEN</code> environment variable to enable it." : "Enter the admin token to see signups and export them."}</p></div>
${disabled ? "" : `<div class="card">${error ? `<p class="err">${esc(error)}</p>` : ""}<form method="post" action="/admin/login"><label>Admin token <input type="password" name="token" required autocomplete="current-password"></label><button type="submit">Sign in</button></form></div>`}</div>`,
    disabled ? 404 : error ? 401 : 200);
}

function csvCell(v: unknown): string {
  let s = String(v ?? "");
  if (/^[=+\-@\t\r]/.test(s)) s = "'" + s; // neutralise spreadsheet formulas
  return /[",\n\r]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s;
}

// ---------- routes ----------
async function form(req: Request): Promise<Record<string, string>> {
  const fd = await req.formData();
  const out: Record<string, string> = {};
  for (const [k, v] of fd.entries()) out[k] = typeof v === "string" ? v.trim() : "";
  return out;
}

const redirect = (to: string, headers: Record<string, string> = {}) =>
  new Response(null, { status: 303, headers: { Location: to, ...headers } });

const EMAIL_RE = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;

async function handle(req: Request): Promise<Response> {
  const url = new URL(req.url);
  const path = url.pathname;
  const method = req.method;

  if (path === "/healthz") {
    let state = "ok";
    try { db.query("SELECT 1").get(); } catch (e) { state = `error: ${dbError || e}`; }
    const ok = state === "ok";
    return Response.json({ ok, checks: { sqlite: state } }, { status: ok ? 200 : 503 });
  }
  if (!db) return new Response("Starting up, try again in a moment.", { status: 503 });

  if (path === "/" && method === "GET") return homePage(req, { ref: url.searchParams.get("ref") ?? undefined });

  if (path.startsWith("/r/") && method === "GET") {
    const code = path.slice(3);
    return byCode(code) ? homePage(req, { ref: code }) : redirect("/");
  }

  if (path === "/join" && method === "POST") {
    const f = await form(req);
    const values = { email: f.email ?? "", name: f.name ?? "", company: f.company ?? "", role: f.role ?? "" };
    // Double-submit protection: each rendered form has a single-use token. A second POST with the
    // same token (double click, refresh, back+resubmit) goes to the signup the first one created.
    const tok = db.query("SELECT signup_id FROM form_tokens WHERE token = ?").get(f.token ?? "") as { signup_id: number | null } | null;
    if (!tok) return homePage(req, { ref: f.ref, values, error: "This form expired. Please submit it again." });
    if (tok.signup_id) {
      const prev = db.query("SELECT code FROM signups WHERE id = ?").get(tok.signup_id) as { code: string } | null;
      if (prev) return redirect(`/s/${prev.code}`);
    }
    if (!EMAIL_RE.test(values.email) || values.email.length > 200) return homePage(req, { ref: f.ref, values, error: "Please enter a valid email address." });
    if (!values.name || values.name.length > 100) return homePage(req, { ref: f.ref, values, error: "Please tell us your name." });
    if (values.company.length > 100) return homePage(req, { ref: f.ref, values, error: "Company name is too long." });
    if (values.role && !ROLES.includes(values.role)) values.role = "Other";

    const existing = byEmail(values.email);
    if (existing) return redirect(`/s/${existing.code}`); // already on the list: show their spot
    const referrer = f.ref ? byCode(f.ref) : null;
    const code = newCode();
    const result = db.transaction(() => {
      const r = db.query("INSERT INTO signups (email, name, company, role, code, referred_by) VALUES (?, ?, ?, ?, ?, ?) RETURNING id")
        .get(values.email, values.name, values.company, values.role, code, referrer?.id ?? null) as { id: number };
      db.query("UPDATE form_tokens SET signup_id = ? WHERE token = ?").run(r.id, f.token);
      return r;
    })();
    console.log(`signup #${result.id} ${values.email}${referrer ? ` (ref ${referrer.code})` : ""}`);
    return redirect(`/s/${code}?new=1`);
  }

  if (path.startsWith("/s/") && method === "GET") {
    const row = byCode(path.slice(3));
    if (!row) return layout("Not found", `<div class="card" style="margin:40px 0"><h1>We couldn't find that spot</h1><p><a href="/position">Look up by email</a> or <a href="/">join the waitlist</a>.</p></div>`, 404);
    return statusPage(req, row, url.searchParams.get("new") === "1");
  }

  if (path === "/position") {
    if (method === "GET") return positionPage();
    if (method === "POST") {
      const f = await form(req);
      const row = f.email ? byEmail(f.email) : null;
      return row ? redirect(`/s/${row.code}`) : positionPage({ email: f.email, error: "That email isn't on the waitlist yet." });
    }
  }

  if (path === "/api/position" && method === "GET") {
    const row = byEmail(url.searchParams.get("email") ?? "") ?? byCode(url.searchParams.get("code") ?? "");
    if (!row) return Response.json({ error: "not found" }, { status: 404 });
    return Response.json({ position: row.position, total: total(), referrals: row.referrals, referral_url: `${baseUrl(req)}/r/${row.code}` });
  }

  if (path === "/admin/login" && method === "POST") {
    if (!ADMIN_TOKEN) return adminLogin("", true);
    const f = await form(req);
    const a = Buffer.from(f.token ?? ""), b = Buffer.from(ADMIN_TOKEN);
    if (!(a.length === b.length && timingSafeEqual(a, b))) return adminLogin("That token isn't right.");
    return redirect("/admin", { "Set-Cookie": `wl_admin=${encodeURIComponent(ADMIN_TOKEN)}; Path=/admin; HttpOnly; SameSite=Lax; Max-Age=604800` });
  }
  if (path === "/admin/logout" && method === "POST") {
    return redirect("/admin", { "Set-Cookie": "wl_admin=; Path=/admin; HttpOnly; Max-Age=0" });
  }
  if (path === "/admin" || path === "/admin/export.csv") {
    const auth = adminAuthorized(req, url);
    if (auth === "disabled") return adminLogin("", true);
    if (auth === "denied") {
      if (path.endsWith(".csv")) return new Response("unauthorized\n", { status: 401 });
      return adminLogin(url.searchParams.has("token") ? "That token isn't right." : "");
    }
    const rows = allRows();
    if (path === "/admin") return adminPage(rows, url.searchParams.get("q") ?? "");
    const header = ["position", "name", "email", "company", "role", "referrals", "invited_by", "referral_code", "joined_at"];
    const lines = [header.join(",")].concat(
      rows.map((r) => [r.position, r.name, r.email, r.company, r.role, r.referrals, r.referrer_name ?? "", r.code, r.created_at].map(csvCell).join(",")),
    );
    return new Response(lines.join("\r\n") + "\r\n", {
      headers: { "Content-Type": "text/csv; charset=utf-8", "Content-Disposition": `attachment; filename="waitlist-${new Date().toISOString().slice(0, 10)}.csv"` },
    });
  }

  return layout("Not found", `<div class="card" style="margin:40px 0"><h1>Page not found</h1><p><a href="/">Back to the waitlist</a></p></div>`, 404);
}

const server = Bun.serve({
  port: PORT,
  hostname: "0.0.0.0",
  async fetch(req) {
    try {
      return await handle(req);
    } catch (e) {
      console.error(e);
      return layout("Error", `<div class="card" style="margin:40px 0"><h1>Something went wrong</h1><p class="muted">Please try again.</p></div>`, 500);
    }
  },
});
console.log(`waitlist listening on http://0.0.0.0:${server.port} (data in ${DATA_DIR})`);
connect().catch((e) => {
  console.error("could not open database:", e);
});
