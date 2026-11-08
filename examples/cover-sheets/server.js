'use strict';
// Initech Cover Sheets: printable cover sheets for TPS reports.
// Reads TPS reports from the database shared with tps-reports; stores generated sheets in cover_sheets.

const http = require('node:http');
const fs = require('node:fs');
const path = require('node:path');
const crypto = require('node:crypto');
const { Pool } = require('pg');

const PORT = Number(process.env.PORT || 8080);
const DATABASE_URL = process.env.DATABASE_URL;
const TPS_URL = (process.env.TPS_REPORTS_PUBLIC_URL || '').replace(/\/+$/, '');
const LOCK_KEY = 7357; // shared with tps-reports: serialises schema creation + seeding
const SCHEMA = fs.readFileSync(path.join(__dirname, 'schema.sql'), 'utf8');

const TEMPLATES = {
  classic: { name: 'Classic (official Initech issue)', note: 'The standard cover sheet. Use it on every TPS report.' },
  urgent: { name: 'Urgent / high visibility', note: 'Bold hazard stripes for reports that needed to go out yesterday.' },
  lumbergh: { name: 'Lumbergh memo edition', note: 'Includes the full memo, so nobody can say they did not get it.' },
};
const PAPERS = { a4: 'A4 (210 x 297 mm)', letter: 'US Letter (8.5 x 11 in)' };
const PRIORITIES = { low: 'Low', normal: 'Normal', high: 'High', urgent: 'Urgent' };
const DEPARTMENTS = ['Software', 'Accounting', 'Facilities', 'Marketing', 'Management', 'Storage B'];

if (!DATABASE_URL) console.error('cover-sheets: DATABASE_URL is not set; pages will report the database as unavailable');
const pool = DATABASE_URL ? new Pool({ connectionString: DATABASE_URL, max: 3, connectionTimeoutMillis: 5000, idleTimeoutMillis: 30000 }) : null;
pool?.on('error', (err) => console.error('cover-sheets: idle client error:', err.message));

// ---------- startup: wait for the database, create schema, seed ----------
let ready = false;
let initPromise = null;

async function initOnce() {
  if (!pool) throw new Error('DATABASE_URL is not set');
  const client = await pool.connect();
  try {
    await client.query('SELECT pg_advisory_lock($1)', [LOCK_KEY]);
    try {
      await client.query(SCHEMA);
      const { rows } = await client.query('SELECT count(*)::int AS n FROM cover_sheets');
      if (rows[0].n === 0) await seed(client);
    } finally {
      await client.query('SELECT pg_advisory_unlock($1)', [LOCK_KEY]);
    }
  } finally {
    client.release();
  }
}

async function init(maxWaitMs) {
  const deadline = Date.now() + maxWaitMs;
  for (;;) {
    try {
      await initOnce();
      ready = true;
      console.log('cover-sheets: database ready');
      return;
    } catch (err) {
      if (Date.now() >= deadline) throw err;
      console.log(`cover-sheets: waiting for database (${err.message})`);
      await new Promise((r) => setTimeout(r, 2000));
    }
  }
}

function ensureReady() {
  if (ready) return Promise.resolve();
  if (!initPromise) {
    initPromise = init(10000).finally(() => { initPromise = null; });
  }
  return initPromise;
}

async function seed(client) {
  const samples = [
    ['classic', 'a4', 'Q3 TPS summary, now with cover sheet', 'Peter Gibbons', 'Software', '2026-09', 'normal'],
    ['lumbergh', 'letter', 'Y2K remediation follow-up', 'Michael Bolton', 'Software', '2026-10', 'high'],
  ];
  for (const [i, s] of samples.entries()) {
    const { rows } = await client.query('SELECT id FROM tps_reports WHERE title = $1 LIMIT 1', [s[2]]);
    await client.query(
      `INSERT INTO cover_sheets (report_id, serial, template, paper, title, author, department, period, priority, created_at)
       VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now() - make_interval(days => $10))`,
      [rows[0]?.id ?? null, newSerial(), ...s, 4 - i * 2],
    );
  }
}

// ---------- helpers ----------
const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c]);

function newSerial() {
  const y = new Date().getUTCFullYear();
  return `TPS-${y}-${crypto.randomBytes(4).toString('hex').toUpperCase()}`;
}

function ago(ts) {
  const d = (Date.now() - new Date(ts).getTime()) / 1000;
  if (d < 60) return 'just now';
  if (d < 3600) return `${Math.floor(d / 60)} min ago`;
  if (d < 86400) return `${Math.floor(d / 3600)} h ago`;
  if (d < 86400 * 14) return `${Math.floor(d / 86400)} days ago`;
  return new Date(ts).toISOString().slice(0, 10);
}

function options(map, selected) {
  return Object.entries(map).map(([v, l]) => `<option value="${esc(v)}"${v === selected ? ' selected' : ''}>${esc(l)}</option>`).join('');
}

// A barcode-ish SVG: deterministic bars derived from the serial (not a scannable symbology, just very official-looking).
function barcode(serial, height = 64) {
  const bytes = crypto.createHash('sha256').update(serial).digest();
  let x = 10;
  const bars = [];
  const quiet = (w) => { x += w; };
  const bar = (w) => { bars.push(`<rect x="${x}" y="0" width="${w}" height="${height}"/>`); x += w; };
  bar(2); quiet(1); bar(1); quiet(1); // start guard
  for (const b of bytes) {
    bar(1 + (b & 3) % 3);
    quiet(1 + ((b >> 2) & 1));
    bar(1 + ((b >> 3) & 1));
    quiet(1 + ((b >> 4) & 3) % 2);
  }
  bar(1); quiet(1); bar(2); // end guard
  const w = x + 10;
  return `<svg class="barcode" viewBox="0 0 ${w} ${height + 16}" preserveAspectRatio="none" role="img" aria-label="Barcode for ${esc(serial)}">`
    + `<g fill="#000">${bars.join('')}</g><text x="${w / 2}" y="${height + 13}" text-anchor="middle" font-family="monospace" font-size="11">${esc(serial)}</text></svg>`;
}

const CSS = `
:root{--slate:#334155;--slate-d:#1e293b;--slate-l:#f1f5f9;--line:#cbd5e1;--muted:#64748b;--amber:#f59e0b;--amber-d:#b45309;--amber-l:#fef3c7;--bad:#b91c1c}
*{box-sizing:border-box}
body{margin:0;font:16px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;color:var(--slate-d);background:var(--slate-l)}
a{color:var(--amber-d)}
.wrap{max-width:1000px;margin:0 auto;padding:0 16px}
.top{background:var(--slate-d);color:#fff;border-bottom:4px solid var(--amber)}
.top .wrap{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:8px;padding-top:10px;padding-bottom:10px}
.brand{color:#fff;text-decoration:none;font-size:1.1rem;display:flex;align-items:center;gap:8px}.brand b{color:var(--amber)}
.logo{display:inline-grid;place-items:center;width:28px;height:28px;border-radius:4px;background:var(--amber);color:var(--slate-d);font-weight:800}
nav{display:flex;flex-wrap:wrap;gap:4px}nav a{color:#e2e8f0;text-decoration:none;padding:6px 10px;border-radius:4px}nav a:hover{background:var(--slate);color:#fff}
main{padding-top:20px;padding-bottom:24px}footer{color:var(--muted);font-size:.85rem;padding-bottom:24px}
h1{font-size:1.5rem;margin:0 0 12px}h2{font-size:1.15rem;margin:0 0 10px}
.card{background:#fff;border:1px solid var(--line);border-radius:8px;padding:16px;margin-bottom:16px}
table{width:100%;border-collapse:collapse}th,td{text-align:left;padding:8px 6px;border-bottom:1px solid var(--line);vertical-align:top}
th{font-size:.8rem;text-transform:uppercase;letter-spacing:.04em;color:var(--muted)}.tbl{overflow-x:auto}
label{display:block;font-size:.9rem;font-weight:600;margin-bottom:10px}
input,select{display:block;width:100%;margin-top:4px;padding:8px 10px;border:1px solid var(--line);border-radius:6px;font:inherit;background:#fff;color:inherit}
input:focus,select:focus{outline:2px solid var(--amber);border-color:var(--amber)}
.row{display:grid;gap:0 12px;grid-template-columns:repeat(auto-fit,minmax(180px,1fr))}
fieldset{border:1px solid var(--line);border-radius:8px;padding:12px;margin:0 0 12px}legend{font-weight:700;padding:0 6px}
.radio{display:flex;gap:8px;align-items:flex-start;font-weight:400;margin-bottom:8px}.radio input{width:auto;margin-top:5px}
.btn,button{display:inline-block;background:var(--slate);color:#fff;border:0;border-radius:6px;padding:9px 14px;font:inherit;font-weight:600;cursor:pointer;text-decoration:none}
.btn.amber,button.amber{background:var(--amber);color:var(--slate-d)}.btn.ghost{background:transparent;color:var(--slate);border:1px solid var(--line)}
.actions{display:flex;flex-wrap:wrap;gap:8px}
.memo{background:var(--amber-l);border:1px dashed var(--amber-d);border-radius:8px;padding:12px 14px}
.err{background:#fee2e2;border:1px solid #fca5a5;color:var(--bad);padding:10px 14px;border-radius:6px}
.muted{color:var(--muted)}.empty{text-align:center;padding:28px 12px}
.pill{display:inline-block;padding:1px 8px;border-radius:999px;font-size:.8rem;background:var(--slate-l);border:1px solid var(--line)}
.mini{width:140px}
`;

function page(title, body, status = 200) {
  const nav = `<a href="/">History</a><a href="/new">New cover sheet</a>${TPS_URL ? `<a href="${esc(TPS_URL)}/">TPS reports &#8599;</a>` : ''}`;
  return {
    status,
    type: 'text/html; charset=utf-8',
    body: `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">`
      + `<title>${esc(title)} &middot; Initech Cover Sheets</title><style>${CSS}</style></head><body>`
      + `<header class="top"><div class="wrap"><a class="brand" href="/"><span class="logo">I</span> Initech <b>Cover Sheets</b></a><nav>${nav}</nav></div></header>`
      + `<main class="wrap">${body}</main><footer class="wrap">Initech Corporation &middot; Cover sheets for TPS reports, as per the memo.</footer></body></html>`,
  };
}

const errorPage = (status, title, msg) => page(title, `<section class="card empty"><h1>${esc(title)}</h1><p>${esc(msg)}</p><p><a class="btn" href="/">Back to history</a></p></section>`, status);

// ---------- handlers ----------
async function history(url) {
  const { rows } = await pool.query(
    `SELECT s.*, r.status AS report_status FROM cover_sheets s LEFT JOIN tps_reports r ON r.id = s.report_id
     ORDER BY s.created_at DESC, s.id DESC LIMIT 100`);
  const { rows: [stats] } = await pool.query(
    `SELECT (SELECT count(*)::int FROM cover_sheets) AS sheets,
            (SELECT count(*)::int FROM tps_reports r WHERE NOT EXISTS (SELECT 1 FROM cover_sheets s WHERE s.report_id = r.id)) AS naked`);
  let h = `<h1>Cover sheet history</h1>`;
  if (url.searchParams.get('msg') === 'created') h += `<p class="memo">Cover sheet generated. Print it, staple it (with your own stapler), done.</p>`;
  h += `<div class="memo"><b>MEMO:</b> We are putting new cover sheets on all the TPS reports before they go out now. `
    + `${stats.naked ? `There ${stats.naked === 1 ? 'is <b>1 report</b>' : `are <b>${stats.naked} reports</b>`} without a cover sheet. Yeah... if you could go ahead and fix that, that would be great.` : 'Every TPS report has a cover sheet. Great.'}</div>`
    + `<p><a class="btn amber" href="/new">Generate a cover sheet</a></p><section class="card">`;
  if (!rows.length) {
    h += `<div class="empty"><p><b>No cover sheets generated yet.</b></p><p class="muted">Pick a TPS report and print its first cover sheet.</p></div>`;
  } else {
    h += `<p class="muted">${stats.sheets} sheet${stats.sheets === 1 ? '' : 's'} generated</p><div class="tbl"><table><tr><th>Serial</th><th>Report</th><th>Template</th><th>Paper</th><th>Generated</th><th></th></tr>`;
    for (const s of rows) {
      h += `<tr><td><code>${esc(s.serial)}</code></td><td>${esc(s.title)}<br><small class="muted">${esc(s.author)} &middot; ${esc(s.department)} &middot; ${esc(s.period)}${s.report_id ? ` &middot; report #${s.report_id}` : ' &middot; typed in'}</small></td>`
        + `<td>${esc(TEMPLATES[s.template]?.name || s.template)}</td><td>${esc(s.paper.toUpperCase())}</td><td><small>${ago(s.created_at)}</small></td>`
        + `<td><a class="btn ghost" href="/sheets/${s.id}">Open</a></td></tr>`;
    }
    h += `</table></div>`;
  }
  return page('History', h + `</section>`);
}

async function newForm(url, values = {}, errors = []) {
  const { rows: reports } = await pool.query(
    `SELECT r.id, r.title, r.author, r.department, r.period, r.priority, r.status,
            (SELECT count(*)::int FROM cover_sheets s WHERE s.report_id = r.id) AS sheets
     FROM tps_reports r ORDER BY r.created_at DESC, r.id DESC LIMIT 200`);
  const v = { report_id: url.searchParams.get('report') || '', template: 'classic', paper: 'a4', title: '', author: '', department: 'Software', period: new Date().toISOString().slice(0, 7), priority: 'normal', ...values };
  let h = `<h1>New cover sheet</h1>`;
  if (errors.length) h += `<div class="err"><b>Please fix the following:</b><ul>${errors.map((e) => `<li>${esc(e)}</li>`).join('')}</ul></div>`;
  h += `<form class="card" method="post" action="/sheets"><fieldset><legend>1. Which TPS report?</legend>`;
  if (reports.length) {
    h += `<label>From the TPS reports database<select name="report_id"><option value="">Type the details in by hand (below)</option>`
      + reports.map((r) => `<option value="${r.id}"${String(r.id) === String(v.report_id) ? ' selected' : ''}>#${r.id} ${esc(r.title)} (${esc(r.author)}, ${esc(r.period)})${r.sheets ? '' : ' - no cover sheet yet!'}</option>`).join('')
      + `</select></label><p class="muted"><small>Choosing a report uses its details; the fields below are only for reports that are not in the system.</small></p>`;
  } else {
    h += `<p class="muted">No TPS reports in the database yet${TPS_URL ? ` (<a href="${esc(TPS_URL)}/reports/new">submit one</a>)` : ''}. Type the details in below.</p><input type="hidden" name="report_id" value="">`;
  }
  h += `<label>Title<input name="title" maxlength="200" value="${esc(v.title)}" placeholder="e.g. Q4 testing procedure changes"></label>`
    + `<div class="row"><label>Author<input name="author" maxlength="100" value="${esc(v.author)}" placeholder="Peter Gibbons"></label>`
    + `<label>Department<select name="department">${options(Object.fromEntries(DEPARTMENTS.map((d) => [d, d])), v.department)}</select></label>`
    + `<label>Period<input type="month" name="period" value="${esc(v.period)}"></label>`
    + `<label>Priority<select name="priority">${options(PRIORITIES, v.priority)}</select></label></div></fieldset>`
    + `<fieldset><legend>2. Template</legend>`
    + Object.entries(TEMPLATES).map(([k, t]) => `<label class="radio"><input type="radio" name="template" value="${k}"${k === v.template ? ' checked' : ''}><span><b>${esc(t.name)}</b><br><small class="muted">${esc(t.note)}</small></span></label>`).join('')
    + `</fieldset><fieldset><legend>3. Paper</legend>`
    + Object.entries(PAPERS).map(([k, l]) => `<label class="radio"><input type="radio" name="paper" value="${k}"${k === v.paper ? ' checked' : ''}><span>${esc(l)}</span></label>`).join('')
    + `</fieldset><div class="actions"><button class="amber" type="submit">Generate cover sheet</button><a class="btn ghost" href="/">Cancel</a></div></form>`;
  return page('New cover sheet', h, errors.length ? 422 : 200);
}

async function createSheet(url, form) {
  const v = Object.fromEntries(['report_id', 'template', 'paper', 'title', 'author', 'department', 'period', 'priority'].map((k) => [k, String(form.get(k) ?? '').trim()]));
  const errors = [];
  if (!TEMPLATES[v.template]) errors.push('Pick a template.');
  if (!PAPERS[v.paper]) errors.push('Pick a paper size.');
  let reportId = null;
  if (v.report_id) {
    if (!/^\d+$/.test(v.report_id)) errors.push('That report reference is not valid.');
    else {
      const { rows } = await pool.query('SELECT id, title, author, department, period, priority FROM tps_reports WHERE id = $1', [v.report_id]);
      if (!rows.length) errors.push(`TPS report #${v.report_id} does not exist (any more).`);
      else { reportId = rows[0].id; Object.assign(v, rows[0]); }
    }
  } else {
    if (!v.title || v.title.length > 200) errors.push('Title is required (up to 200 characters), or pick a report.');
    if (!v.author || v.author.length > 100) errors.push('Author is required (up to 100 characters).');
    if (!v.department || v.department.length > 60) errors.push('Department is required.');
    if (!/^\d{4}-(0[1-9]|1[0-2])$/.test(v.period)) errors.push('Period must be a month, like 2026-11.');
    if (!PRIORITIES[v.priority]) errors.push('Pick a priority.');
  }
  if (errors.length) return newForm(url, v, errors);
  const { rows } = await pool.query(
    `INSERT INTO cover_sheets (report_id, serial, template, paper, title, author, department, period, priority)
     VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING id`,
    [reportId, newSerial(), v.template, v.paper, v.title, v.author, v.department, v.period, v.priority]);
  return { status: 303, headers: { Location: `/sheets/${rows[0].id}?msg=created` }, body: '' };
}

async function showSheet(id, url) {
  const { rows } = await pool.query(
    `SELECT s.*, r.status AS report_status, r.reviewer FROM cover_sheets s LEFT JOIN tps_reports r ON r.id = s.report_id WHERE s.id = $1`, [id]);
  if (!rows.length) return errorPage(404, 'Cover sheet not found', `There is no cover sheet #${id}.`);
  const s = rows[0];
  const size = s.paper === 'letter' ? 'letter' : 'A4';
  const created = new Date(s.created_at);
  const stamp = created.toISOString().slice(0, 16).replace('T', ' ') + ' UTC';
  const urgent = s.template === 'urgent';
  const memoText = s.template === 'lumbergh'
    ? `<p><b>TO:</b> All staff<br><b>FROM:</b> Bill Lumbergh, Division VP<br><b>RE:</b> TPS report cover sheets</p>`
      + `<p>Effective immediately, all TPS reports must be accompanied by the new cover sheet before they go out. `
      + `Reports submitted without the cover sheet will be returned to the sender. Yeah, I'm going to need you to go ahead and make sure that happens. Thaaanks.</p>`
    : `<p><b>Reminder:</b> We are putting new cover sheets on all the TPS reports before they go out. Please use this sheet. Did you get the memo?</p>`;
  const sheetCss = `
@page{size:${size};margin:14mm}
.sheet{background:#fff;color:#000;max-width:${s.paper === 'letter' ? '8.5in' : '210mm'};min-height:${s.paper === 'letter' ? '11in' : '297mm'};margin:0 auto 24px;padding:16mm 14mm;border:1px solid var(--line);box-shadow:0 4px 18px rgba(15,23,42,.12);display:flex;flex-direction:column;gap:14px;font-family:"Helvetica Neue",Arial,sans-serif}
.sh-head{display:flex;justify-content:space-between;align-items:flex-start;gap:12px;border-bottom:4px solid #1e293b;padding-bottom:10px}
.sh-co{font-size:22pt;font-weight:800;letter-spacing:.02em}.sh-co small{display:block;font-size:9pt;font-weight:400;letter-spacing:.2em;text-transform:uppercase}
.sh-title{font-size:30pt;font-weight:800;text-align:center;letter-spacing:.06em;margin:6px 0;border:3px double #000;padding:8px}
.sh-sub{text-align:center;font-size:12pt;text-transform:uppercase;letter-spacing:.3em}
.sh-grid{display:grid;grid-template-columns:38% 1fr;border:2px solid #000}
.sh-grid div{padding:7px 10px;border-bottom:1px solid #000;font-size:12pt}.sh-grid div:nth-child(odd){background:#f1f5f9;font-weight:700;border-right:1px solid #000;text-transform:uppercase;font-size:10pt;letter-spacing:.08em}
.sh-grid div:nth-last-child(-n+2){border-bottom:0}
.barcode{width:100%;height:80px}
.sh-memo{border:2px dashed #b45309;padding:10px 12px;font-size:10.5pt;background:#fffbeb}
.sh-sign{display:grid;grid-template-columns:1fr 1fr;gap:18px;margin-top:auto;font-size:9pt}
.sh-sign div{border-top:1px solid #000;padding-top:4px}
.sh-urgent{background:repeating-linear-gradient(45deg,#f59e0b 0 14px,#1e293b 14px 28px);height:18px;-webkit-print-color-adjust:exact;print-color-adjust:exact}
.sh-stamp{display:inline-block;border:3px solid #b91c1c;color:#b91c1c;font-weight:800;padding:2px 10px;transform:rotate(-6deg);font-size:16pt;letter-spacing:.1em}
.toolbar{max-width:${s.paper === 'letter' ? '8.5in' : '210mm'};margin:0 auto 12px}
@media print{
  body{background:#fff}.top,footer,.toolbar,.no-print{display:none!important}main{padding:0;max-width:none}
  .sheet{border:0;box-shadow:none;margin:0;max-width:none;min-height:auto;height:calc(${s.paper === 'letter' ? '11in' : '297mm'} - 28mm - 1px);padding:0;page-break-after:always}
  .sh-grid div:nth-child(odd),.sh-memo{-webkit-print-color-adjust:exact;print-color-adjust:exact}
}`;
  const field = (k, val) => `<div>${esc(k)}</div><div>${esc(val)}</div>`;
  const body = `<style>${sheetCss}</style>`
    + `<div class="toolbar no-print">${url.searchParams.get('msg') === 'created' ? '<p class="memo">Cover sheet generated and saved to the history.</p>' : ''}`
    + `<div class="actions"><button class="amber" type="button" id="print">Print cover sheet</button><a class="btn ghost" href="/new${s.report_id ? `?report=${s.report_id}` : ''}">Another one</a><a class="btn ghost" href="/">History</a>`
    + `${s.report_id && TPS_URL ? `<a class="btn ghost" href="${esc(TPS_URL)}/reports/${s.report_id}">Open report #${s.report_id}</a>` : ''}</div>`
    + `<p class="muted"><small>Template: ${esc(TEMPLATES[s.template]?.name || s.template)} &middot; Paper: ${esc(PAPERS[s.paper] || s.paper)}. Use your browser's print (Ctrl/Cmd+P); the page is laid out for ${esc(size)}.</small></p></div>`
    + `<article class="sheet">${urgent ? '<div class="sh-urgent"></div>' : ''}`
    + `<div class="sh-head"><div class="sh-co">INITECH<small>Corporation</small></div><div style="text-align:right;font-size:9pt">Form TPS-CS/2<br>Rev. ${created.getUTCFullYear()}<br>${urgent ? '<span class="sh-stamp">URGENT</span>' : ''}</div></div>`
    + `<div class="sh-title">TPS REPORT</div><div class="sh-sub">Testing Procedure Specification &middot; Cover Sheet</div>`
    + `<div class="sh-grid">${field('Report title', s.title)}${field('Prepared by', s.author)}${field('Department', s.department)}${field('Reporting period', s.period)}`
    + `${field('Priority', PRIORITIES[s.priority] || s.priority)}${field('Report no.', s.report_id ? `#${s.report_id}` : 'Not on file')}`
    + `${s.report_status ? field('Status at print', s.report_status.replace('_', ' ')) : ''}${field('Sheet serial', s.serial)}${field('Generated', stamp)}</div>`
    + barcode(s.serial)
    + `<div class="sh-memo">${memoText}</div>`
    + `<div class="sh-sign"><div>Submitted by (signature)</div><div>Reviewed by${s.reviewer ? `: ${esc(s.reviewer)}` : ''}</div><div>Date</div><div>Stapler used (Swingline preferred)</div></div>`
    + `${urgent ? '<div class="sh-urgent"></div>' : ''}</article>`
    + `<script>document.getElementById('print').addEventListener('click',function(){window.print()});</script>`;
  return page(`Cover sheet ${s.serial}`, body);
}

async function health() {
  if (!pool) return { status: 503, type: 'application/json', body: JSON.stringify({ ok: false, checks: { postgres: 'down: DATABASE_URL not set' } }) };
  try {
    await pool.query('SELECT 1');
    return { status: 200, type: 'application/json', body: JSON.stringify({ ok: true, checks: { postgres: 'ok', schema: ready ? 'ok' : 'pending' } }) };
  } catch (err) {
    return { status: 503, type: 'application/json', body: JSON.stringify({ ok: false, checks: { postgres: `down: ${err.message}` } }) };
  }
}

function readForm(req) {
  return new Promise((resolve, reject) => {
    let data = '';
    req.setEncoding('utf8');
    req.on('data', (c) => {
      data += c;
      if (data.length > 65536) { reject(Object.assign(new Error('Form too large'), { status: 413 })); req.destroy(); }
    });
    req.on('end', () => resolve(new URLSearchParams(data)));
    req.on('error', reject);
  });
}

async function route(req, url) {
  const p = url.pathname.replace(/\/+$/, '') || '/';
  if (p === '/healthz') return health();
  if (!['GET', 'HEAD', 'POST'].includes(req.method)) return errorPage(405, 'Method not allowed', 'Try GET or POST.');
  try {
    await ensureReady();
  } catch (err) {
    console.error('cover-sheets: database unavailable:', err.message);
    return errorPage(503, 'Database unavailable', 'Could not reach the database (it may still be starting). Try again in a moment.');
  }
  if (p === '/' && req.method !== 'POST') return history(url);
  if (p === '/new' && req.method !== 'POST') return newForm(url);
  if (p === '/sheets' && req.method === 'POST') return createSheet(url, await readForm(req));
  const m = p.match(/^\/sheets\/(\d+)$/);
  if (m && req.method !== 'POST') return showSheet(Number(m[1]), url);
  if (p === '/api/sheets') {
    const { rows } = await pool.query('SELECT * FROM cover_sheets ORDER BY id DESC LIMIT 100');
    return { status: 200, type: 'application/json', body: JSON.stringify(rows) };
  }
  return errorPage(404, 'Not found', 'That page is not here. Have you checked Storage B?');
}

const DB_DOWN_CODES = new Set(['ECONNREFUSED', 'ECONNRESET', 'ENOTFOUND', 'ETIMEDOUT', 'EAI_AGAIN', 'EHOSTUNREACH', '57P01', '57P02', '57P03', '08000', '08001', '08003', '08006']);
const isDbDown = (err) => DB_DOWN_CODES.has(err.code) || /connection (terminated|timeout)|timeout exceeded when trying to connect/i.test(err.message || '');

const server = http.createServer(async (req, res) => {
  const url = new URL(req.url, 'http://localhost');
  let out;
  try {
    out = await route(req, url);
  } catch (err) {
    console.error('cover-sheets:', err.message);
    out = isDbDown(err)
      ? errorPage(503, 'Database unavailable', 'Lost the connection to the database. Try again in a moment.')
      : err.status === 413 ? errorPage(413, 'Too large', 'That form was too large.') : errorPage(500, 'Something went wrong', 'An unexpected error occurred. It has been logged.');
  }
  res.writeHead(out.status, { 'Content-Type': out.type || 'text/html; charset=utf-8', ...(out.headers || {}) });
  res.end(req.method === 'HEAD' ? undefined : out.body);
});

server.listen(PORT, '0.0.0.0', () => {
  console.log(`cover-sheets: listening on :${PORT}`);
  init(90000).catch((err) => console.error('cover-sheets: database not ready after 90s, will retry on demand:', err.message));
});

for (const sig of ['SIGTERM', 'SIGINT']) {
  process.on(sig, () => {
    server.close();
    (pool ? pool.end() : Promise.resolve()).finally(() => process.exit(0));
  });
}
