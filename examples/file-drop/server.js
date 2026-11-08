// File drop: upload files to a volume, list, download, delete and share them by link.
// Files are stored under generated ids (DATA_DIR/files/<id>); the original name is only metadata
// (DATA_DIR/meta/<id>.json), so nothing a user sends ever becomes part of a path.
const http = require("node:http");
const fs = require("node:fs");
const fsp = require("node:fs/promises");
const path = require("node:path");
const crypto = require("node:crypto");
const { pipeline } = require("node:stream/promises");
const busboy = require("busboy");

const PORT = Number(process.env.PORT || 8080);
const DATA_DIR = path.resolve(process.env.DATA_DIR || "./data");
const MAX_UPLOAD_MB = Math.max(1, Number(process.env.MAX_UPLOAD_MB) || 50);
const MAX_BYTES = MAX_UPLOAD_MB * 1024 * 1024;
const FILES = path.join(DATA_DIR, "files");
const META = path.join(DATA_DIR, "meta");
const TMP = path.join(DATA_DIR, "tmp");

const ID_RE = /^[a-f0-9]{32}$/;
const SHARE_RE = /^[A-Za-z0-9_-]{32}$/;

/** id -> metadata; the metadata files on disk are the source of truth, this is just a cache. */
const files = new Map();
const byShare = new Map();

// ---------- helpers ----------

const esc = (v) =>
  String(v ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);

function size(n) {
  if (n < 1024) return `${n} B`;
  const units = ["KB", "MB", "GB", "TB"];
  let i = -1;
  do {
    n /= 1024;
    i++;
  } while (n >= 1024 && i < units.length - 1);
  return `${n.toFixed(n < 10 ? 1 : 0)} ${units[i]}`;
}

function when(iso) {
  return new Date(iso).toLocaleString("en-US", { dateStyle: "medium", timeStyle: "short", timeZone: "UTC" }) + " UTC";
}

function cleanName(raw) {
  // Keep only the last path segment, drop control characters, cap the length.
  let name = String(raw || "").split(/[\\/]/).pop().replace(/[\u0000-\u001f\u007f]/g, "").trim();
  if (!name || name === "." || name === "..") name = "unnamed";
  if (name.length > 200) {
    const ext = path.extname(name).slice(0, 20);
    name = name.slice(0, 200 - ext.length) + ext;
  }
  return name;
}

function contentDisposition(name, type = "attachment") {
  const ascii = name.replace(/[^\x20-\x7e]/g, "_").replace(/["\\]/g, "_");
  return `${type}; filename="${ascii}"; filename*=UTF-8''${encodeURIComponent(name)}`;
}

function send(res, status, body, headers = {}) {
  res.writeHead(status, {
    "Content-Type": "text/html; charset=utf-8",
    "Cache-Control": "no-store",
    "X-Content-Type-Options": "nosniff",
    ...headers,
  });
  res.end(body);
}

const redirect = (res, to) => send(res, 303, "", { Location: to });

async function writeMeta(meta) {
  const tmp = path.join(TMP, `${meta.id}.json.${process.pid}`);
  await fsp.writeFile(tmp, JSON.stringify(meta, null, 2));
  await fsp.rename(tmp, path.join(META, `${meta.id}.json`));
}

async function loadIndex() {
  for (const f of await fsp.readdir(META)) {
    if (!f.endsWith(".json")) continue;
    try {
      const m = JSON.parse(await fsp.readFile(path.join(META, f), "utf8"));
      if (!ID_RE.test(m.id) || !fs.existsSync(path.join(FILES, m.id))) continue;
      files.set(m.id, m);
      byShare.set(m.share, m.id);
    } catch (err) {
      console.warn(`skipping unreadable metadata ${f}: ${err.message}`);
    }
  }
  // Leftovers from interrupted uploads.
  for (const f of await fsp.readdir(TMP)) await fsp.rm(path.join(TMP, f), { force: true });
}

function diskUsage() {
  const used = [...files.values()].reduce((n, m) => n + m.size, 0);
  try {
    const s = fs.statfsSync(DATA_DIR);
    return { used, total: s.blocks * s.bsize, free: s.bavail * s.bsize };
  } catch {
    return { used, total: 0, free: 0 };
  }
}

// ---------- pages ----------

const CSS = `
:root{--brand:#2563eb;--brand-dark:#1d4ed8;--soft:#eff6ff;--ink:#0f172a;--muted:#64748b;--line:#e2e8f0;--bad:#dc2626}
*{box-sizing:border-box}body{margin:0;font:16px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;color:var(--ink);background:#f8fafc}
header{background:var(--brand);color:#fff}header div{max-width:960px;margin:auto;padding:14px 16px;display:flex;align-items:center;gap:10px}header a{color:#fff;text-decoration:none;font-weight:700;font-size:1.2rem}
main{max-width:960px;margin:auto;padding:20px 16px 48px}h1{font-size:1.5rem;margin:.2em 0 .6em}h2{font-size:1.15rem;margin:1.6em 0 .6em}a{color:var(--brand)}
.panel{background:#fff;border:1px solid var(--line);border-radius:12px;padding:16px}
.drop{border:2px dashed #93c5fd;background:var(--soft);border-radius:12px;padding:20px;text-align:center}
.drop input[type=file]{max-width:100%;margin:8px 0}
button,.btn{display:inline-block;background:var(--brand);color:#fff;border:0;border-radius:8px;padding:8px 14px;font:inherit;font-weight:600;cursor:pointer;text-decoration:none}
button:hover,.btn:hover{background:var(--brand-dark)}.ghost{background:#fff;color:var(--brand);border:1px solid var(--line)}.ghost:hover{background:var(--soft)}
.danger{background:#fff;color:var(--bad);border:1px solid #fecaca}.danger:hover{background:#fef2f2}
.notice{padding:12px 14px;border-radius:10px;margin:0 0 16px;border:1px solid}.ok{background:#f0fdf4;border-color:#bbf7d0;color:#166534}.err{background:#fef2f2;border-color:#fecaca;color:#991b1b}
.bar{height:10px;background:#e2e8f0;border-radius:99px;overflow:hidden;margin:8px 0}.bar span{display:block;height:100%;background:var(--brand)}
.list{display:grid;gap:8px}.file{background:#fff;border:1px solid var(--line);border-radius:10px;padding:10px 14px;display:flex;gap:12px;align-items:center;flex-wrap:wrap}
.file .name{font-weight:600;word-break:break-all}.file .info{flex:1;min-width:200px}.muted{color:var(--muted)}.small{font-size:.85rem}
.actions{display:flex;gap:6px;flex-wrap:wrap}.actions form{margin:0}
.share{width:100%;font:inherit;font-size:.85rem;padding:6px 8px;border:1px solid var(--line);border-radius:6px;background:#f8fafc;color:var(--ink)}
.empty{text-align:center;padding:36px 16px;color:var(--muted)}
.icon{width:40px;height:40px;border-radius:8px;background:var(--soft);color:var(--brand);display:grid;place-items:center;font-weight:700;font-size:.7rem;flex:none;text-transform:uppercase}
`;

function layout(title, body) {
  return `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>${esc(title)} · File drop</title><style>${CSS}</style></head><body>
<header><div><a href="/">File drop</a></div></header><main>${body}</main>
<script>
document.querySelectorAll("[data-copy]").forEach(function (b) {
  b.hidden = false;
  b.addEventListener("click", function () {
    var input = document.getElementById(b.dataset.copy);
    input.select();
    (navigator.clipboard ? navigator.clipboard.writeText(input.value) : Promise.resolve(document.execCommand("copy")))
      .then(function () { b.textContent = "Copied"; setTimeout(function () { b.textContent = "Copy link"; }, 1500); });
  });
});
document.querySelectorAll("form[data-confirm]").forEach(function (f) {
  f.addEventListener("submit", function (e) { if (!confirm(f.dataset.confirm)) e.preventDefault(); });
});
</script></body></html>`;
}

function origin(req) {
  const proto = req.headers["x-forwarded-proto"] === "https" ? "https" : "http";
  return `${proto}://${req.headers.host || "localhost"}`;
}

function home(req, res, url) {
  const ok = url.searchParams.get("ok");
  const err = url.searchParams.get("err");
  const list = [...files.values()].sort((a, b) => b.uploaded_at.localeCompare(a.uploaded_at));
  const du = diskUsage();
  const pct = du.total ? Math.min(100, ((du.total - du.free) / du.total) * 100) : 0;
  const base = origin(req);
  let body = `<h1>Files</h1>${ok ? `<div class="notice ok">${esc(ok)}</div>` : ""}${err ? `<div class="notice err">${esc(err)}</div>` : ""}
<form class="drop" method="post" action="/upload" enctype="multipart/form-data">
<strong>Upload files</strong><div class="muted small">Up to ${MAX_UPLOAD_MB} MB each</div>
<input type="file" name="file" multiple required aria-label="Choose files"><div><button>Upload</button></div></form>
<h2>${list.length} file${list.length === 1 ? "" : "s"} · ${size(du.used)}</h2>`;
  if (!list.length) {
    body += `<div class="panel empty"><strong>No files yet.</strong><br>Upload something above, then share it with a link.</div>`;
  } else {
    body += `<div class="list">${list
      .map((m) => {
        const ext = (path.extname(m.name).slice(1, 5) || "file").replace(/[^a-z0-9]/gi, "");
        const link = `${base}/s/${m.share}`;
        return `<div class="file"><div class="icon">${esc(ext)}</div><div class="info"><div class="name">${esc(m.name)}</div>
<div class="muted small">${size(m.size)} · ${when(m.uploaded_at)} · ${m.downloads} download${m.downloads === 1 ? "" : "s"}</div>
<div class="row small" style="display:flex;gap:6px;margin-top:6px"><input class="share" id="l-${m.id}" value="${esc(link)}" readonly aria-label="Share link"><button type="button" class="ghost" data-copy="l-${m.id}" hidden>Copy link</button></div></div>
<div class="actions"><a class="btn ghost" href="/files/${m.id}">Download</a>
<form method="post" action="/files/${m.id}/delete" data-confirm="Delete ${esc(m.name)}? This cannot be undone."><button class="danger">Delete</button></form></div></div>`;
      })
      .join("")}</div>`;
  }
  body += `<h2>Disk</h2><div class="panel">${
    du.total
      ? `<div class="bar" role="img" aria-label="${pct.toFixed(0)}% of the volume used"><span style="width:${pct.toFixed(1)}%"></span></div>
<div class="small">${size(du.used)} in uploads · ${size(du.total - du.free)} of ${size(du.total)} used on the volume · ${size(du.free)} free</div>`
      : `<div class="small">${size(du.used)} in uploads</div>`
  }<div class="muted small">Stored in ${esc(DATA_DIR)}</div></div>`;
  send(res, 200, layout("Files", body));
}

function sharePage(res, m) {
  const body = `<div class="panel" style="max-width:520px;margin:24px auto;text-align:center">
<div class="icon" style="margin:0 auto 10px;width:56px;height:56px">${esc((path.extname(m.name).slice(1, 5) || "file").replace(/[^a-z0-9]/gi, ""))}</div>
<h1 style="word-break:break-all">${esc(m.name)}</h1><p class="muted">${size(m.size)} · shared ${when(m.uploaded_at)}</p>
<p><a class="btn" href="/s/${m.share}/download">Download</a></p></div>`;
  send(res, 200, layout(m.name, body), { "X-Robots-Tag": "noindex" });
}

function notFound(res, msg = "There is no file here. It may have been deleted.") {
  send(res, 404, layout("Not found", `<h1>Not found</h1><div class="notice err">${esc(msg)}</div><p><a class="btn" href="/">All files</a></p>`));
}

// ---------- actions ----------

function upload(req, res) {
  const type = req.headers["content-type"] || "";
  if (!type.startsWith("multipart/form-data")) return redirect(res, `/?err=${encodeURIComponent("Upload with the form (multipart/form-data).")}`);
  let bb;
  try {
    bb = busboy({ headers: req.headers, limits: { fileSize: MAX_BYTES, files: 20, fields: 10 }, defParamCharset: "utf8" });
  } catch (err) {
    return redirect(res, `/?err=${encodeURIComponent("That upload could not be read.")}`);
  }
  const saved = [];
  const rejected = [];
  const pending = [];

  bb.on("file", (_field, stream, info) => {
    if (!info.filename) return stream.resume(); // empty file input
    const id = crypto.randomBytes(16).toString("hex");
    const tmp = path.join(TMP, `${id}.part`);
    const name = cleanName(info.filename);
    let bytes = 0;
    let tooBig = false;
    stream.on("data", (c) => (bytes += c.length));
    stream.on("limit", () => (tooBig = true));
    pending.push(
      pipeline(stream, fs.createWriteStream(tmp, { flags: "wx" }))
        .then(async () => {
          if (tooBig) {
            await fsp.rm(tmp, { force: true });
            rejected.push(`${name} is larger than ${MAX_UPLOAD_MB} MB`);
            return;
          }
          await fsp.rename(tmp, path.join(FILES, id));
          const meta = {
            id,
            share: crypto.randomBytes(24).toString("base64url"),
            name,
            size: bytes,
            type: String(info.mimeType || "application/octet-stream").slice(0, 100),
            uploaded_at: new Date().toISOString(),
            downloads: 0,
          };
          await writeMeta(meta);
          files.set(id, meta);
          byShare.set(meta.share, id);
          saved.push(meta);
          console.log(`stored ${id} (${size(bytes)}): ${name}`);
        })
        .catch(async (err) => {
          await fsp.rm(tmp, { force: true });
          rejected.push(`${name} could not be saved (${err.code || err.message})`);
          console.error(`upload of ${name} failed:`, err.message);
        }),
    );
  });
  bb.on("filesLimit", () => rejected.push("At most 20 files per upload"));

  bb.on("close", async () => {
    await Promise.all(pending);
    const ok = saved.length ? `Uploaded ${saved.map((m) => m.name).join(", ")}.` : "";
    const err = rejected.join("; ") || (saved.length ? "" : "No file was chosen.");
    const qs = new URLSearchParams();
    if (ok) qs.set("ok", ok.slice(0, 500));
    if (err) qs.set("err", err.slice(0, 500));
    redirect(res, `/?${qs}`);
  });
  bb.on("error", async (err) => {
    console.error("upload error:", err.message);
    await Promise.allSettled(pending);
    if (!res.headersSent) redirect(res, `/?err=${encodeURIComponent("The upload was interrupted.")}`);
  });
  req.on("aborted", () => bb.destroy(new Error("client aborted")));
  req.pipe(bb);
}

async function download(req, res, m) {
  const file = path.join(FILES, m.id);
  let st;
  try {
    st = await fsp.stat(file);
  } catch {
    return notFound(res);
  }
  m.downloads += 1;
  writeMeta(m).catch((err) => console.warn(`could not update download count: ${err.message}`));
  // Always an attachment with a generic type: uploaded HTML or SVG must never render on our origin.
  res.writeHead(200, {
    "Content-Type": "application/octet-stream",
    "Content-Length": st.size,
    "Content-Disposition": contentDisposition(m.name),
    "X-Content-Type-Options": "nosniff",
    "Content-Security-Policy": "default-src 'none'; sandbox",
    "Cache-Control": "private, no-store",
  });
  if (req.method === "HEAD") return res.end();
  await pipeline(fs.createReadStream(file), res).catch(() => {});
}

async function remove(res, m) {
  files.delete(m.id);
  byShare.delete(m.share);
  await fsp.rm(path.join(META, `${m.id}.json`), { force: true });
  await fsp.rm(path.join(FILES, m.id), { force: true });
  console.log(`deleted ${m.id}: ${m.name}`);
  redirect(res, `/?ok=${encodeURIComponent(`Deleted ${m.name}.`)}`);
}

async function healthz(res) {
  const checks = {};
  try {
    const probe = path.join(TMP, `.health-${process.pid}`);
    await fsp.writeFile(probe, "ok");
    await fsp.rm(probe);
    checks.data_dir = "ok";
  } catch (err) {
    checks.data_dir = `error: ${err.code || err.message}`;
  }
  const ok = checks.data_dir === "ok";
  res.writeHead(ok ? 200 : 503, { "Content-Type": "application/json", "Cache-Control": "no-store" });
  res.end(JSON.stringify({ ok, checks }));
}

// ---------- routing ----------

async function route(req, res) {
  const url = new URL(req.url, "http://localhost");
  const p = url.pathname;
  const get = req.method === "GET" || req.method === "HEAD";
  let m;
  if (p === "/healthz") return healthz(res);
  if (get && p === "/") return home(req, res, url);
  if (req.method === "POST" && p === "/upload") return upload(req, res);
  if ((m = p.match(/^\/files\/([^/]+)$/)) && get) {
    const f = ID_RE.test(m[1]) && files.get(m[1]);
    return f ? download(req, res, f) : notFound(res);
  }
  if ((m = p.match(/^\/files\/([^/]+)\/delete$/)) && req.method === "POST") {
    const f = ID_RE.test(m[1]) && files.get(m[1]);
    return f ? remove(res, f) : redirect(res, `/?err=${encodeURIComponent("That file was already deleted.")}`);
  }
  if ((m = p.match(/^\/s\/([^/]+)(\/download)?$/)) && get) {
    const id = SHARE_RE.test(m[1]) && byShare.get(m[1]);
    const f = id && files.get(id);
    if (!f) return notFound(res, "This share link does not work: the file was deleted or the link is wrong.");
    return m[2] ? download(req, res, f) : sharePage(res, f);
  }
  if (get && p === "/favicon.ico") return send(res, 204, "");
  return notFound(res, "There is no page at this address.");
}

const server = http.createServer((req, res) => {
  route(req, res).catch((err) => {
    console.error(`${req.method} ${req.url} failed:`, err);
    if (!res.headersSent) send(res, 500, layout("Error", `<h1>Something went wrong</h1><div class="notice err">Please try again.</div>`));
    else res.end();
  });
});

async function main() {
  // The volume may be mounted a moment after start: retry for up to ~90s.
  const start = Date.now();
  for (let attempt = 1; ; attempt++) {
    try {
      for (const d of [FILES, META, TMP]) await fsp.mkdir(d, { recursive: true });
      await fsp.access(DATA_DIR, fs.constants.W_OK);
      break;
    } catch (err) {
      if (Date.now() - start > 90000) throw new Error(`DATA_DIR ${DATA_DIR} is not writable: ${err.message}`);
      console.log(`DATA_DIR not ready (${err.code || err.message}), retrying…`);
      await new Promise((r) => setTimeout(r, 2000));
    }
  }
  await loadIndex();
  server.listen(PORT, "0.0.0.0", () =>
    console.log(`file-drop listening on 0.0.0.0:${PORT}: ${files.size} file(s) in ${DATA_DIR}, max ${MAX_UPLOAD_MB} MB per file`),
  );
}

process.on("SIGTERM", () => server.close(() => process.exit(0)));
process.on("SIGINT", () => process.exit(0));

main().catch((err) => {
  console.error(err.message);
  process.exit(1);
});
