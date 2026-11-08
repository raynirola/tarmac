// Globex link shortener: short links with custom slugs, click counts, last-clicked time, a QR code
// per link, and a token-protected admin list. Deno + Deno KV (stored in DATA_DIR).
import QRCode from "qrcode";

const PORT = Number(Deno.env.get("PORT") ?? 8080);
const DATA_DIR = Deno.env.get("DATA_DIR") || "./data";
const ADMIN_TOKEN = Deno.env.get("ADMIN_TOKEN") ?? "";
const RESERVED = new Set(["admin", "api", "healthz", "l", "new", "static", "favicon.ico", "robots.txt"]);
const SLUG_RE = /^[A-Za-z0-9][A-Za-z0-9_-]{1,39}$/;

type Link = { slug: string; url: string; createdAt: string; note?: string };
type LinkView = Link & { clicks: number; lastClickedAt: string | null };

// ---------- storage ----------
let kv: Deno.Kv | null = null;
let kvError = "";

async function connect() {
  const deadline = Date.now() + 90_000;
  for (;;) {
    try {
      await Deno.mkdir(DATA_DIR, { recursive: true });
      kv = await Deno.openKv(`${DATA_DIR}/links.kv`);
      kvError = "";
      await seed();
      console.log(`link shortener ready (data in ${DATA_DIR}/links.kv)`);
      return;
    } catch (e) {
      kvError = String(e);
      if (Date.now() > deadline) throw e;
      console.error("storage not ready, retrying:", kvError);
      await new Promise((r) => setTimeout(r, 2000));
    }
  }
}

async function seed() {
  const it = kv!.list({ prefix: ["links"] }, { limit: 1 });
  for await (const _ of it) return;
  const samples: [string, string, string, number, number][] = [
    ["lens", "https://deno.com/blog", "Launch blog post", 128, 2],
    ["docs", "https://docs.deno.com/deploy/kv/manual/", "Deno KV manual", 57, 30],
    ["hiring", "https://github.com/denoland", "Careers page", 19, 300],
    ["survey", "https://example.com/survey?utm_source=newsletter", "Q4 customer survey", 4, 1500],
  ];
  for (const [slug, url, note, clicks, minsAgo] of samples) {
    const link: Link = { slug, url, note, createdAt: new Date(Date.now() - 86_400_000 * 3).toISOString() };
    await kv!.atomic()
      .check({ key: ["links", slug], versionstamp: null })
      .set(["links", slug], link)
      .set(["clicks", slug], new Deno.KvU64(BigInt(clicks)))
      .set(["last", slug], new Date(Date.now() - minsAgo * 60_000).toISOString())
      .commit();
  }
  console.log(`seeded ${samples.length} sample links`);
}

async function getLink(slug: string): Promise<LinkView | null> {
  const [l, c, t] = await kv!.getMany<[Link, Deno.KvU64, string]>([["links", slug], ["clicks", slug], ["last", slug]]);
  if (!l.value) return null;
  return { ...l.value, clicks: Number(c.value?.value ?? 0n), lastClickedAt: t.value ?? null };
}

async function allLinks(): Promise<LinkView[]> {
  const links: Link[] = [];
  for await (const e of kv!.list<Link>({ prefix: ["links"] })) links.push(e.value);
  const out: LinkView[] = [];
  for (let i = 0; i < links.length; i += 5) { // getMany takes at most 10 keys
    const chunk = links.slice(i, i + 5);
    const res = await kv!.getMany(chunk.flatMap((l) => [["clicks", l.slug], ["last", l.slug]]));
    chunk.forEach((l, j) => {
      const c = res[j * 2].value as Deno.KvU64 | null;
      out.push({ ...l, clicks: Number(c?.value ?? 0n), lastClickedAt: (res[j * 2 + 1].value as string | null) ?? null });
    });
  }
  return out.sort((a, b) => b.createdAt.localeCompare(a.createdAt));
}

function randomSlug(): string {
  const abc = "abcdefghjkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789";
  const bytes = crypto.getRandomValues(new Uint8Array(6));
  return Array.from(bytes, (b) => abc[b % abc.length]).join("");
}

type CreateResult = { ok: true; slug: string; existed: boolean } | { ok: false; error: string };

async function createLink(rawUrl: string, rawSlug: string, note: string): Promise<CreateResult> {
  let url: URL;
  try {
    url = new URL(/^[a-z][a-z0-9+.-]*:\/\//i.test(rawUrl) ? rawUrl : `https://${rawUrl}`);
  } catch {
    return { ok: false, error: "That doesn't look like a valid URL." };
  }
  if (url.protocol !== "http:" && url.protocol !== "https:") return { ok: false, error: "Only http and https links can be shortened." };
  if (url.href.length > 2000) return { ok: false, error: "That URL is too long (2000 characters max)." };
  if (note.length > 120) return { ok: false, error: "Keep the note under 120 characters." };
  const custom = rawSlug.trim();
  if (custom && (!SLUG_RE.test(custom) || RESERVED.has(custom.toLowerCase()))) {
    return { ok: false, error: "Custom slugs are 2–40 letters, numbers, - or _, and can't be a reserved word (admin, api, l, …)." };
  }
  for (let attempt = 0; attempt < 5; attempt++) {
    const slug = custom || randomSlug();
    const link: Link = { slug, url: url.href, createdAt: new Date().toISOString(), ...(note ? { note } : {}) };
    const res = await kv!.atomic().check({ key: ["links", slug], versionstamp: null }).set(["links", slug], link).commit();
    if (res.ok) return { ok: true, slug, existed: false };
    if (custom) {
      // Same slug for the same URL (e.g. a double submit) is fine: show the existing link.
      const existing = await kv!.get<Link>(["links", slug]);
      if (existing.value?.url === url.href) return { ok: true, slug, existed: true };
      return { ok: false, error: `The slug “${custom}” is already taken. Try another one.` };
    }
  }
  return { ok: false, error: "Couldn't generate a free slug, please try again." };
}

async function recordClick(slug: string) {
  await kv!.atomic().sum(["clicks", slug], 1n).set(["last", slug], new Date().toISOString()).commit();
}

async function deleteLink(slug: string) {
  await kv!.atomic().delete(["links", slug]).delete(["clicks", slug]).delete(["last", slug]).commit();
}

// ---------- html ----------
const esc = (s: unknown) =>
  String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]!);

function baseUrl(req: Request): string {
  const env = Deno.env.get("PUBLIC_URL") || Deno.env.get("TARMAC_PUBLIC_URL");
  if (env) return env.replace(/\/$/, "");
  const u = new URL(req.url);
  const proto = req.headers.get("x-forwarded-proto") ?? u.protocol.replace(":", "");
  const host = req.headers.get("x-forwarded-host") ?? req.headers.get("host") ?? u.host;
  return `${proto}://${host}`;
}

function ago(iso: string | null): string {
  if (!iso) return "never";
  const s = (Date.now() - Date.parse(iso)) / 1000;
  if (s < 60) return "just now";
  if (s < 3600) return `${Math.floor(s / 60)} min ago`;
  if (s < 86400) return `${Math.floor(s / 3600)} h ago`;
  return `${Math.floor(s / 86400)} d ago`;
}

const CSS = `
:root{--v:#7c3aed;--v6:#6d28d9;--v1:#ede9fe;--v0:#f5f3ff;--ink:#1e1b2e;--mut:#5b5670;--line:#e7e4f0}
*{box-sizing:border-box}body{margin:0;font:16px/1.55 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;color:var(--ink);background:radial-gradient(800px 380px at 90% -10%,var(--v1),transparent 60%),#faf9fd;min-height:100vh}
a{color:var(--v)}.wrap{max-width:820px;margin:0 auto;padding:0 18px}
header{display:flex;align-items:center;gap:10px;height:64px;font-weight:700}header a{color:var(--ink);text-decoration:none;display:flex;align-items:center;gap:10px}
header nav{margin-left:auto;display:flex;gap:16px;font-weight:500}header nav a{color:var(--mut)}
h1{font-size:clamp(1.8rem,4vw,2.5rem);letter-spacing:-.02em;line-height:1.15;margin:.4em 0 .3em}
.lead{color:var(--mut);font-size:1.08rem;margin-top:0}
.card{background:#fff;border:1px solid var(--line);border-radius:16px;padding:22px;box-shadow:0 1px 2px rgba(30,27,46,.05),0 10px 28px rgba(30,27,46,.06);margin:18px 0}
form.create{display:grid;grid-template-columns:1fr auto;gap:12px}
.slugrow{display:flex;align-items:center;border:1px solid #d6d1e6;border-radius:10px;overflow:hidden;background:#fff}.slugrow span{padding:0 0 0 12px;color:var(--mut);white-space:nowrap;font-size:.92rem}.slugrow input{border:0;padding-left:2px}
label{display:grid;gap:6px;font-weight:600;font-size:.9rem}
input{font:inherit;padding:11px 12px;border:1px solid #d6d1e6;border-radius:10px;width:100%;background:#fff;min-width:0}
input:focus{outline:2px solid var(--v1);border-color:var(--v)}
.fields{display:grid;grid-template-columns:1fr 1fr;gap:12px;grid-column:1/-1}
@media(max-width:600px){form.create,.fields{grid-template-columns:1fr}}
button,.btn{font:inherit;font-weight:600;background:var(--v);color:#fff;border:0;border-radius:10px;padding:11px 18px;cursor:pointer;text-decoration:none;display:inline-block;white-space:nowrap}
button:hover,.btn:hover{background:var(--v6)}.btn.ghost,button.ghost{background:#fff;color:var(--ink);border:1px solid var(--line)}
button.danger{background:#fff;color:#b91c1c;border:1px solid #fecaca;padding:6px 10px;font-size:.85rem}
.err{background:#fef2f2;border:1px solid #fecaca;color:#991b1b;padding:10px 14px;border-radius:10px;grid-column:1/-1;margin:0}
.ok{background:#f0fdf4;border:1px solid #bbf7d0;color:#166534;padding:10px 14px;border-radius:10px}
.short{font:600 1.35rem ui-monospace,Menlo,monospace;color:var(--v);word-break:break-all}
.detail{display:grid;grid-template-columns:1fr 220px;gap:24px;align-items:start}@media(max-width:640px){.detail{grid-template-columns:1fr}}
.qr{background:#fff;border:1px solid var(--line);border-radius:12px;padding:10px}.qr svg{width:100%;height:auto;display:block}
.stats{display:flex;gap:28px;flex-wrap:wrap;margin:16px 0}.stats b{display:block;font-size:1.7rem;color:var(--v)}.stats small{color:var(--mut)}
.dest{color:var(--mut);word-break:break-all}
table{width:100%;border-collapse:collapse;font-size:.92rem}th,td{text-align:left;padding:10px 8px;border-bottom:1px solid var(--line);vertical-align:middle}
th{font-size:.75rem;text-transform:uppercase;letter-spacing:.05em;color:var(--mut)}td.num{text-align:right;font-variant-numeric:tabular-nums}
.scroll{overflow-x:auto}.trunc{max-width:260px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;display:block}
.muted{color:var(--mut)}footer{color:var(--mut);font-size:.85rem;padding:28px 0}
`;

const LOGO = `<svg width="28" height="28" viewBox="0 0 32 32" aria-hidden="true"><rect width="32" height="32" rx="9" fill="#7c3aed"/><path d="M13.5 18.5l5-5M12 15l-2 2a3.5 3.5 0 005 5l2-2M20 17l2-2a3.5 3.5 0 00-5-5l-2 2" fill="none" stroke="#fff" stroke-width="2.2" stroke-linecap="round"/></svg>`;

function page(title: string, body: string, status = 200, headers: Record<string, string> = {}) {
  return new Response(
    `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>${esc(title)}</title><meta name="theme-color" content="#7c3aed"><style>${CSS}</style></head><body>
<div class="wrap"><header><a href="/">${LOGO} Globex Links</a><nav><a href="/">New link</a><a href="/admin">Admin</a></nav></header>
<main>${body}</main><footer>&copy; 2026 Globex Corporation · glbx short links</footer></div>
<script>document.querySelectorAll("[data-copy]").forEach(b=>b.addEventListener("click",()=>{navigator.clipboard&&navigator.clipboard.writeText(b.dataset.copy);b.textContent="Copied"}));
document.querySelectorAll("form").forEach(f=>f.addEventListener("submit",e=>{if(f.dataset.sent){e.preventDefault();return}f.dataset.sent=1}));</script></body></html>`,
    { status, headers: { "Content-Type": "text/html; charset=utf-8", ...headers } },
  );
}

function homePage(req: Request, opts: { error?: string; url?: string; slug?: string; note?: string } = {}, status = 200) {
  const base = baseUrl(req).replace(/^https?:\/\//, "");
  return page("Globex Links: shorten a URL", `
<h1>Short links your team can trust</h1>
<p class="lead">Paste a long URL, pick a slug if you like, and get a short link with a QR code and click stats.</p>
<div class="card">
<form class="create" method="post" action="/links">
  ${opts.error ? `<p class="err" role="alert">${esc(opts.error)}</p>` : ""}
  <label style="grid-column:1/-1">Long URL <input name="url" required maxlength="2000" inputmode="url" placeholder="https://example.com/a/very/long/path?utm_source=…" value="${esc(opts.url)}"></label>
  <div class="fields">
    <label>Custom slug <span class="muted" style="font-weight:400">(optional)</span><div class="slugrow"><span>${esc(base)}/</span><input name="slug" maxlength="40" pattern="[A-Za-z0-9][A-Za-z0-9_\\-]{1,39}" placeholder="launch" value="${esc(opts.slug)}"></div></label>
    <label>Note <span class="muted" style="font-weight:400">(optional)</span><input name="note" maxlength="120" placeholder="Where this link is used" value="${esc(opts.note)}"></label>
  </div>
  <button type="submit" style="grid-column:1/-1;justify-self:start">Shorten link</button>
</form>
</div>
<p class="muted">Every short link gets a stats page at <code>/l/&lt;slug&gt;</code> with its QR code. The full list lives in <a href="/admin">admin</a>.</p>`, status);
}

async function detailPage(req: Request, l: LinkView, created: "new" | "existed" | null) {
  const short = `${baseUrl(req)}/${l.slug}`;
  const qr = await QRCode.toString(short, { type: "svg", margin: 1, color: { dark: "#1e1b2e", light: "#ffffff" } });
  return page(`${l.slug} · Globex Links`, `
${created === "new" ? `<p class="ok">Your short link is ready.</p>` : created === "existed" ? `<p class="ok">That slug already points to this URL, here it is.</p>` : ""}
<div class="card detail">
  <div>
    <div class="short">${esc(short.replace(/^https?:\/\//, ""))}</div>
    <p class="dest">→ <a href="${esc(l.url)}" rel="noopener noreferrer">${esc(l.url)}</a></p>
    ${l.note ? `<p class="muted">${esc(l.note)}</p>` : ""}
    <div class="stats"><div><b>${l.clicks.toLocaleString("en-US")}</b><small>clicks</small></div><div><b style="font-size:1.1rem;line-height:2.1">${esc(ago(l.lastClickedAt))}</b><small>last clicked</small></div><div><b style="font-size:1.1rem;line-height:2.1">${esc(l.createdAt.slice(0, 10))}</b><small>created</small></div></div>
    <p style="display:flex;gap:8px;flex-wrap:wrap"><button type="button" data-copy="${esc(short)}">Copy link</button><a class="btn ghost" href="/l/${encodeURIComponent(l.slug)}/qr.svg" download="${esc(l.slug)}-qr.svg">Download QR</a><a class="btn ghost" href="/">New link</a></p>
  </div>
  <div class="qr" aria-label="QR code for ${esc(short)}">${qr}</div>
</div>`);
}

function adminLogin(req: Request, error = "") {
  if (!ADMIN_TOKEN) {
    return page("Admin · Globex Links", `<div class="card"><h1>Admin is turned off</h1><p class="muted">Set the <code>ADMIN_TOKEN</code> environment variable to see and manage all links.</p></div>`, 404);
  }
  return page("Admin sign-in · Globex Links", `<div class="card" style="max-width:420px"><h1>Admin</h1>${error ? `<p class="err">${esc(error)}</p>` : ""}
<form method="post" action="/admin/login" style="display:grid;gap:12px"><label>Admin token <input type="password" name="token" required autocomplete="current-password"></label><button type="submit">Sign in</button></form></div>`, error ? 401 : 200);
}

function adminAuth(req: Request): "ok" | "disabled" | "denied" {
  if (!ADMIN_TOKEN) return "disabled";
  const auth = req.headers.get("authorization") ?? "";
  let given = auth.startsWith("Bearer ") ? auth.slice(7) : "";
  const m = (req.headers.get("cookie") ?? "").match(/(?:^|;\s*)gl_admin=([^;]+)/);
  if (!given && m) given = decodeURIComponent(m[1]);
  return safeEqual(given, ADMIN_TOKEN) ? "ok" : "denied";
}

function safeEqual(a: string, b: string): boolean {
  const x = new TextEncoder().encode(a), y = new TextEncoder().encode(b);
  if (x.length !== y.length) return false;
  let d = 0;
  for (let i = 0; i < x.length; i++) d |= x[i] ^ y[i];
  return d === 0;
}

async function adminPage(req: Request, flash = "") {
  const links = await allLinks();
  const base = baseUrl(req);
  const total = links.reduce((s, l) => s + l.clicks, 0);
  return page("Admin · Globex Links", `
<div style="display:flex;justify-content:space-between;align-items:center;flex-wrap:wrap;gap:12px"><h1>All links</h1>
<form method="post" action="/admin/logout"><button class="ghost">Sign out</button></form></div>
${flash ? `<p class="ok">${esc(flash)}</p>` : ""}
<div class="stats"><div><b>${links.length}</b><small>links</small></div><div><b>${total.toLocaleString("en-US")}</b><small>total clicks</small></div></div>
${links.length === 0 ? `<div class="card muted">No links yet. <a href="/">Create the first one</a>.</div>` : `
<div class="card scroll" style="padding:6px 14px"><table>
<thead><tr><th>Short link</th><th>Destination</th><th style="text-align:right">Clicks</th><th>Last clicked</th><th>Created</th><th></th></tr></thead><tbody>
${links.map((l) => `<tr><td><a href="/l/${encodeURIComponent(l.slug)}"><b>/${esc(l.slug)}</b></a>${l.note ? `<br><small class="muted">${esc(l.note)}</small>` : ""}</td>
<td><a class="trunc" href="${esc(l.url)}" title="${esc(l.url)}" rel="noopener noreferrer">${esc(l.url)}</a></td><td class="num">${l.clicks}</td><td>${esc(ago(l.lastClickedAt))}</td><td>${esc(l.createdAt.slice(0, 10))}</td>
<td><form method="post" action="/admin/delete" onsubmit="return confirm('Delete /${esc(l.slug)}? Its stats are deleted too.')"><input type="hidden" name="slug" value="${esc(l.slug)}"><button class="danger">Delete</button></form></td></tr>`).join("")}
</tbody></table></div>`}
<p class="muted">Short links are served at <code>${esc(base)}/&lt;slug&gt;</code>. JSON: <code>GET /api/links</code> with <code>Authorization: Bearer …</code>.</p>`);
}

const redirect = (to: string, status = 303, headers: Record<string, string> = {}) =>
  new Response(null, { status, headers: { Location: to, ...headers } });

async function formFields(req: Request): Promise<Record<string, string>> {
  const ct = req.headers.get("content-type") ?? "";
  if (ct.includes("application/json")) {
    const j = await req.json().catch(() => ({}));
    return Object.fromEntries(Object.entries(j ?? {}).map(([k, v]) => [k, String(v ?? "").trim()]));
  }
  const fd = await req.formData();
  const out: Record<string, string> = {};
  for (const [k, v] of fd.entries()) out[k] = typeof v === "string" ? v.trim() : "";
  return out;
}

// ---------- routes ----------
async function handle(req: Request): Promise<Response> {
  const url = new URL(req.url);
  let path = url.pathname;
  try { path = decodeURIComponent(path); } catch { /* keep raw */ }
  const method = req.method;

  if (path === "/healthz") {
    let state = kv ? "ok" : kvError ? `error: ${kvError}` : "starting";
    if (kv) {
      try { await kv.get(["health"]); } catch (e) { state = `error: ${e}`; }
    }
    const ok = state === "ok";
    return Response.json({ ok, checks: { kv: state } }, { status: ok ? 200 : 503 });
  }
  if (!kv) return new Response("Starting up, try again in a moment.\n", { status: 503 });

  if (path === "/" && method === "GET") return homePage(req);
  if (path === "/robots.txt") return new Response("User-agent: *\nDisallow: /\n");
  if (path === "/favicon.ico") return new Response(null, { status: 204 });

  if ((path === "/links" || path === "/api/links") && method === "POST") {
    const f = await formFields(req);
    const r = await createLink(f.url ?? "", f.slug ?? "", f.note ?? "");
    if (path === "/api/links") {
      if (!r.ok) return Response.json({ error: r.error }, { status: 400 });
      const l = (await getLink(r.slug))!;
      return Response.json({ ...l, short_url: `${baseUrl(req)}/${l.slug}` }, { status: r.existed ? 200 : 201 });
    }
    if (!r.ok) return homePage(req, { error: r.error, url: f.url, slug: f.slug, note: f.note }, 400);
    return redirect(`/l/${encodeURIComponent(r.slug)}?created=${r.existed ? "existed" : "new"}`);
  }

  if (path === "/api/links" && method === "GET") {
    if (adminAuth(req) !== "ok") return Response.json({ error: "unauthorized" }, { status: 401 });
    const base = baseUrl(req);
    return Response.json((await allLinks()).map((l) => ({ ...l, short_url: `${base}/${l.slug}` })));
  }

  const qrMatch = path.match(/^\/l\/([^/]+)\/qr\.svg$/);
  if (qrMatch && method === "GET") {
    const l = await getLink(qrMatch[1]);
    if (!l) return new Response("not found\n", { status: 404 });
    const svg = await QRCode.toString(`${baseUrl(req)}/${l.slug}`, { type: "svg", margin: 2 });
    return new Response(svg, { headers: { "Content-Type": "image/svg+xml", "Cache-Control": "public, max-age=3600" } });
  }
  const detail = path.match(/^\/l\/([^/]+)$/);
  if (detail && method === "GET") {
    const l = await getLink(detail[1]);
    if (!l) return page("Not found", `<div class="card"><h1>No link called “${esc(detail[1])}”</h1><p><a href="/">Create it</a></p></div>`, 404);
    const c = url.searchParams.get("created");
    return detailPage(req, l, c === "new" || c === "existed" ? c : null);
  }

  if (path === "/admin/login" && method === "POST") {
    if (!ADMIN_TOKEN) return adminLogin(req);
    const f = await formFields(req);
    if (!safeEqual(f.token ?? "", ADMIN_TOKEN)) return adminLogin(req, "That token isn't right.");
    return redirect("/admin", 303, { "Set-Cookie": `gl_admin=${encodeURIComponent(ADMIN_TOKEN)}; Path=/; HttpOnly; SameSite=Lax; Max-Age=604800` });
  }
  if (path === "/admin/logout" && method === "POST") return redirect("/admin", 303, { "Set-Cookie": "gl_admin=; Path=/; HttpOnly; Max-Age=0" });
  if (path === "/admin" && method === "GET") {
    const a = adminAuth(req);
    if (a !== "ok") return adminLogin(req);
    const deleted = url.searchParams.get("deleted");
    return adminPage(req, deleted ? `Deleted /${deleted}.` : "");
  }
  if (path === "/admin/delete" && method === "POST") {
    if (adminAuth(req) !== "ok") return adminLogin(req, "Please sign in again.");
    const f = await formFields(req);
    if (f.slug) await deleteLink(f.slug);
    return redirect(`/admin?deleted=${encodeURIComponent(f.slug ?? "")}`);
  }

  // Short link redirect: GET /<slug>
  const slug = path.slice(1);
  if ((method === "GET" || method === "HEAD") && SLUG_RE.test(slug)) {
    const l = await kv.get<Link>(["links", slug]);
    if (l.value) {
      if (method === "GET") await recordClick(slug);
      return new Response(null, { status: 302, headers: { Location: l.value.url, "Cache-Control": "no-store", "Referrer-Policy": "unsafe-url" } });
    }
  }
  return page("Not found", `<div class="card"><h1>That short link doesn't exist</h1><p class="muted">It may have been deleted or mistyped.</p><p><a class="btn" href="/">Create a link</a></p></div>`, 404);
}

Deno.serve({ port: PORT, hostname: "0.0.0.0" }, async (req) => {
  try {
    return await handle(req);
  } catch (e) {
    console.error(e);
    return page("Error", `<div class="card"><h1>Something went wrong</h1><p class="muted">Please try again.</p></div>`, 500);
  }
});
connect().catch((e) => console.error("could not open Deno KV:", e));
