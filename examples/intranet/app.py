"""Initech Intranet: employee directory, notices board and the lost-and-found.

Python standard library only (wsgiref + sqlite3). Data lives in $DATA_DIR/intranet.db.
"""

import datetime as dt
import html
import json
import os
import signal
import sqlite3
import sys
import threading
import time
import traceback
from socketserver import ThreadingMixIn
from urllib.parse import parse_qs, quote, unquote
from wsgiref.simple_server import WSGIRequestHandler, WSGIServer, make_server

PORT = int(os.environ.get("PORT", "8080"))
DATA_DIR = os.environ.get("DATA_DIR", "/data")
DB_PATH = os.path.join(DATA_DIR, "intranet.db")

DEPARTMENTS = ["Software", "Accounting", "Facilities", "Marketing", "Management", "Storage B"]
LF_STATUSES = {"lost": "Lost", "found": "Found", "returned": "Back with owner"}

SCHEMA = """
CREATE TABLE IF NOT EXISTS people (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  name       TEXT NOT NULL,
  title      TEXT NOT NULL DEFAULT '',
  department TEXT NOT NULL,
  desk       TEXT NOT NULL DEFAULT '',
  extension  TEXT NOT NULL DEFAULT '',
  birthday   TEXT,              -- YYYY-MM-DD, optional
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX IF NOT EXISTS people_department_idx ON people (department);
CREATE TABLE IF NOT EXISTS notices (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  title      TEXT NOT NULL,
  body       TEXT NOT NULL,
  author     TEXT NOT NULL,
  pinned     INTEGER NOT NULL DEFAULT 0,
  expires_on TEXT NOT NULL,     -- YYYY-MM-DD, last day the notice is shown
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS lost_found (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  item        TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  location    TEXT NOT NULL DEFAULT '',
  reporter    TEXT NOT NULL,
  status      TEXT NOT NULL DEFAULT 'lost' CHECK (status IN ('lost', 'found', 'returned')),
  created_at  TEXT NOT NULL DEFAULT (datetime('now')),
  updated_at  TEXT NOT NULL DEFAULT (datetime('now'))
);
"""

_local = threading.local()


def db():
    conn = getattr(_local, "conn", None)
    if conn is None:
        conn = sqlite3.connect(DB_PATH, timeout=10)
        conn.row_factory = sqlite3.Row
        conn.execute("PRAGMA foreign_keys = ON")
        conn.execute("PRAGMA busy_timeout = 5000")
        _local.conn = conn
    return conn


def today():
    return dt.date.today()


def init_db():
    """Wait for the data directory (volume) to be writable, then create the schema and seed it."""
    deadline = time.time() + 90
    while True:
        try:
            os.makedirs(DATA_DIR, exist_ok=True)
            conn = sqlite3.connect(DB_PATH, timeout=10)
            conn.execute("PRAGMA journal_mode = WAL")
            conn.executescript(SCHEMA)
            break
        except (OSError, sqlite3.Error) as exc:
            if time.time() >= deadline:
                raise
            print(f"intranet: waiting for {DATA_DIR} ({exc})", flush=True)
            time.sleep(2)
    with conn:
        if conn.execute("SELECT count(*) FROM people").fetchone()[0] == 0:
            seed(conn)
    conn.close()


def seed(conn):
    y = today().year
    people = [
        ("Peter Gibbons", "Software Engineer", "Software", "Cubicle 3B-14", "4012", f"1972-{today().month:02d}-{min(28, today().day + 3):02d}"),
        ("Michael Bolton", "Software Engineer", "Software", "Cubicle 3B-15", "4013", "1971-03-20"),
        ("Samir Nagheenanajar", "Software Engineer", "Software", "Cubicle 3B-16", "4014", "1970-07-04"),
        ("Milton Waddams", "Collator", "Storage B", "Basement, by the boiler", "0001", "1958-11-17"),
        ("Bill Lumbergh", "Division Vice President", "Management", "Corner office, 4th floor", "4400", "1960-02-29"),
        ("Joanna", "Server", "Facilities", "Chotchkie's (off-site)", "", None),
        ("Tom Smykowski", "Customer Liaison", "Marketing", "Cubicle 2A-02", "4200", "1955-12-01"),
        ("Nina", "Receptionist", "Facilities", "Front desk", "4000", f"1980-{today().month:02d}-{max(1, today().day - 2):02d}"),
        ("Bob Slydell", "Efficiency Consultant", "Management", "Conference room B", "4410", None),
        ("Bob Porter", "Efficiency Consultant", "Management", "Conference room B", "4411", None),
    ]
    conn.executemany(
        "INSERT INTO people (name, title, department, desk, extension, birthday) VALUES (?, ?, ?, ?, ?, ?)", people
    )
    t = today()
    notices = [
        ("New TPS report cover sheets", "Effective immediately, all TPS reports get the new cover sheet. Yeah. If you could go ahead and remember that, that would be great.",
         "Bill Lumbergh", 1, (t + dt.timedelta(days=30)).isoformat()),
        ("Hawaiian shirt day is Friday", "Please wear your Hawaiian shirt on Friday. Ties optional.", "Bill Lumbergh", 0, (t + dt.timedelta(days=4)).isoformat()),
        ("Fire drill rescheduled", "The fire drill is moved to next Tuesday. Please do not move desks to Storage B during the drill.", "Facilities", 0, (t + dt.timedelta(days=9)).isoformat()),
        ("Free cake in the break room", "Leftover birthday cake. Milton, there is no cake for you.", "Nina", 0, (t - dt.timedelta(days=3)).isoformat()),
    ]
    conn.executemany("INSERT INTO notices (title, body, author, pinned, expires_on) VALUES (?, ?, ?, ?, ?)", notices)
    lost = [
        ("Red Swingline stapler", "Red. Swingline. Mine. I was told I could keep it.", "Storage B, last seen on desk 3B-14", "Milton Waddams", "lost"),
        ("Fax machine parts", "Assorted plastic pieces found in a field off the highway.", "Parking lot", "Samir Nagheenanajar", "found"),
        ("Hawaiian shirt", "Size L, flowers. Left on a chair after the Friday meeting.", "Conference room B", "Nina", "found"),
        ("Coffee mug 'World's Okayest Boss'", "Returned to the owner after it was found in the break room.", "Break room", "Bill Lumbergh", "returned"),
    ]
    conn.executemany("INSERT INTO lost_found (item, description, location, reporter, status) VALUES (?, ?, ?, ?, ?)", lost)
    print(f"intranet: seeded sample data ({y})", flush=True)


# ---------------------------------------------------------------- helpers

def e(s):
    return html.escape("" if s is None else str(s), quote=True)


def dept_url(name):
    return "/departments/" + quote(name, safe="")


def parse_date(s):
    try:
        return dt.date.fromisoformat(s)
    except (TypeError, ValueError):
        return None


def birthday_label(b):
    d = parse_date(b)
    return d.strftime("%-d %B") if d else ""


def next_birthday_in_days(b):
    d = parse_date(b)
    if not d:
        return None
    t = today()
    for year in (t.year, t.year + 1):
        try:
            nb = d.replace(year=year)
        except ValueError:  # 29 Feb in a non-leap year
            nb = dt.date(year, 3, 1)
        if nb >= t:
            return (nb - t).days
    return None


CSS = """
:root{--slate:#334155;--slate-d:#1e293b;--slate-l:#f1f5f9;--line:#cbd5e1;--muted:#64748b;--amber:#f59e0b;--amber-d:#b45309;--amber-l:#fef3c7;--ok:#15803d;--bad:#b91c1c}
*{box-sizing:border-box}
body{margin:0;font:16px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;color:var(--slate-d);background:var(--slate-l)}
a{color:var(--amber-d)}
.wrap{max-width:1040px;margin:0 auto;padding:0 16px}
.top{background:var(--slate-d);color:#fff;border-bottom:4px solid var(--amber)}
.top .wrap{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:8px;padding-top:10px;padding-bottom:10px}
.brand{color:#fff;text-decoration:none;font-size:1.1rem;display:flex;align-items:center;gap:8px}.brand b{color:var(--amber)}
.logo{display:inline-grid;place-items:center;width:28px;height:28px;border-radius:4px;background:var(--amber);color:var(--slate-d);font-weight:800}
nav{display:flex;flex-wrap:wrap;gap:4px}nav a{color:#e2e8f0;text-decoration:none;padding:6px 10px;border-radius:4px}
nav a:hover,nav a[aria-current]{background:var(--slate);color:#fff}
main{padding-top:20px;padding-bottom:24px}footer{color:var(--muted);font-size:.85rem;padding-bottom:24px}
h1{font-size:1.5rem;margin:0 0 12px}h2{font-size:1.15rem;margin:0 0 10px}
.card{background:#fff;border:1px solid var(--line);border-radius:8px;padding:16px;margin-bottom:16px}
.cols{display:grid;gap:16px;grid-template-columns:1fr}@media(min-width:800px){.cols{grid-template-columns:3fr 2fr}}
.grid{display:grid;gap:12px;grid-template-columns:repeat(auto-fill,minmax(230px,1fr))}
.person{background:#fff;border:1px solid var(--line);border-left:5px solid var(--slate);border-radius:8px;padding:12px}
.person h3{margin:0;font-size:1.05rem}.person p{margin:2px 0;font-size:.92rem}
table{width:100%;border-collapse:collapse}th,td{text-align:left;padding:8px 6px;border-bottom:1px solid var(--line);vertical-align:top}
th{font-size:.8rem;text-transform:uppercase;letter-spacing:.04em;color:var(--muted)}.tbl{overflow-x:auto}
label{display:block;font-size:.9rem;font-weight:600;margin-bottom:10px}
input,select,textarea{display:block;width:100%;margin-top:4px;padding:8px 10px;border:1px solid var(--line);border-radius:6px;font:inherit;background:#fff;color:inherit}
textarea{min-height:110px}input[type=checkbox]{display:inline;width:auto;margin-right:6px}
input:focus,select:focus,textarea:focus{outline:2px solid var(--amber);border-color:var(--amber)}
.row{display:grid;gap:0 12px;grid-template-columns:repeat(auto-fit,minmax(180px,1fr))}
.btn,button{display:inline-block;background:var(--slate);color:#fff;border:0;border-radius:6px;padding:8px 13px;font:inherit;font-weight:600;cursor:pointer;text-decoration:none}
.btn.amber,button.amber{background:var(--amber);color:var(--slate-d)}.btn.ghost,button.ghost{background:transparent;color:var(--slate);border:1px solid var(--line)}
button.danger{background:var(--bad)}button.small,.btn.small{padding:4px 9px;font-size:.85rem}
.actions{display:flex;flex-wrap:wrap;gap:8px;align-items:center}form.inline{display:inline}
.search{display:flex;gap:8px}.search input{margin:0}
.flash{background:var(--amber-l);border:1px solid var(--amber);padding:10px 14px;border-radius:6px}
.err{background:#fee2e2;border:1px solid #fca5a5;color:var(--bad);padding:10px 14px;border-radius:6px}
.muted{color:var(--muted)}.empty{text-align:center;padding:24px 12px}
.notice{border:1px solid var(--line);border-radius:8px;padding:12px 14px;margin-bottom:10px;background:#fff}
.notice.pinned{border-color:var(--amber);background:var(--amber-l)}.notice h3{margin:0 0 4px;font-size:1.05rem}
.notice p{margin:4px 0;white-space:pre-wrap}.notice.expired{opacity:.65}
.chips{display:flex;flex-wrap:wrap;gap:6px}.chip{display:inline-block;padding:4px 10px;border-radius:999px;background:#fff;border:1px solid var(--line);text-decoration:none;color:var(--slate-d)}
.badge{display:inline-block;padding:1px 8px;border-radius:999px;font-size:.8rem;font-weight:600}
.b-lost{background:#fee2e2;color:var(--bad)}.b-found{background:var(--amber-l);color:var(--amber-d)}.b-returned{background:#dcfce7;color:var(--ok)}
"""

FLASH = {
    "person_added": "Added to the directory.",
    "person_saved": "Directory entry updated.",
    "person_deleted": "Removed from the directory. (Their paycheck may continue due to a glitch.)",
    "notice_posted": "Notice posted.",
    "notice_deleted": "Notice taken down.",
    "lf_added": "Logged in the lost-and-found.",
    "lf_updated": "Lost-and-found entry updated.",
}

NAV = [("/", "Home"), ("/people", "Directory"), ("/departments", "Departments"), ("/notices", "Notices"), ("/lost-and-found", "Lost & found")]


class Response:
    def __init__(self, body="", status="200 OK", headers=None, content_type="text/html; charset=utf-8"):
        self.body = body
        self.status = status
        self.headers = [("Content-Type", content_type)] + (headers or [])


def redirect(to):
    return Response("", "303 See Other", [("Location", to)])


def page(title, body, active="", query=None, status="200 OK"):
    msg = FLASH.get((query or {}).get("msg", ""), "")
    nav = "".join(
        f'<a href="{href}"{" aria-current=page" if href == active else ""}>{label}</a>' for href, label in NAV
    )
    doc = (
        '<!doctype html><html lang="en"><head><meta charset="utf-8">'
        '<meta name="viewport" content="width=device-width, initial-scale=1">'
        f"<title>{e(title)} &middot; Initech Intranet</title><style>{CSS}</style></head><body>"
        '<header class="top"><div class="wrap"><a class="brand" href="/"><span class="logo">I</span> Initech <b>Intranet</b></a>'
        f"<nav>{nav}</nav></div></header><main class=wrap>"
        + (f'<p class="flash">{e(msg)}</p>' if msg else "")
        + body
        + "</main><footer class=wrap>Initech Corporation intranet &middot; Is this good for the company?</footer></body></html>"
    )
    return Response(doc, status)


def error_page(status, title, message):
    return page(title, f'<section class="card empty"><h1>{e(title)}</h1><p>{e(message)}</p><p><a class="btn" href="/">Home</a></p></section>', status=status)


def errors_box(errors):
    if not errors:
        return ""
    return '<div class="err"><b>Please fix the following:</b><ul>' + "".join(f"<li>{e(x)}</li>" for x in errors) + "</ul></div>"


def options(values, selected):
    return "".join(f'<option value="{e(v)}"{" selected" if v == selected else ""}>{e(label)}</option>' for v, label in values)


def all_departments():
    rows = db().execute("SELECT DISTINCT department FROM people ORDER BY 1").fetchall()
    seen = list(DEPARTMENTS)
    for r in rows:
        if r[0] not in seen:
            seen.append(r[0])
    return seen


def person_card(p):
    bday = birthday_label(p["birthday"])
    return (
        f'<div class="person"><h3><a href="/people/{p["id"]}">{e(p["name"])}</a></h3>'
        f'<p>{e(p["title"])}</p><p><a href="{e(dept_url(p["department"]))}">{e(p["department"])}</a></p>'
        f'<p class="muted">Desk: {e(p["desk"] or "-")} &middot; Ext. {e(p["extension"] or "-")}</p>'
        + (f'<p class="muted">Birthday: {e(bday)}</p>' if bday else "")
        + "</div>"
    )


# ---------------------------------------------------------------- pages

def home(q):
    conn = db()
    t = today().isoformat()
    notices = conn.execute(
        "SELECT * FROM notices WHERE expires_on >= ? ORDER BY pinned DESC, created_at DESC LIMIT 5", (t,)
    ).fetchall()
    people = conn.execute("SELECT * FROM people WHERE birthday IS NOT NULL").fetchall()
    upcoming = sorted(
        ((d, p) for p in people if (d := next_birthday_in_days(p["birthday"])) is not None and d <= 30),
        key=lambda x: x[0],
    )
    lost = conn.execute("SELECT * FROM lost_found WHERE status != 'returned' ORDER BY created_at DESC LIMIT 5").fetchall()
    counts = conn.execute("SELECT department, count(*) n FROM people GROUP BY department ORDER BY n DESC").fetchall()

    h = ('<h1>Good morning, Initech</h1><form class="card search" method="get" action="/people">'
         '<input type="search" name="q" placeholder="Find a person, desk, extension..." aria-label="Search the directory">'
         '<button type="submit">Search</button></form><div class="cols"><div>'
         '<section class="card"><h2>Notices</h2>')
    if notices:
        h += "".join(notice_html(n) for n in notices)
    else:
        h += '<p class="muted">No current notices. Enjoy the silence.</p>'
    h += '<p><a href="/notices">All notices</a> &middot; <a href="/notices#post">Post a notice</a></p></section></div><div>'
    h += '<section class="card"><h2>Birthdays in the next 30 days</h2>'
    if upcoming:
        h += "<ul>" + "".join(
            f'<li><a href="/people/{p["id"]}">{e(p["name"])}</a> &middot; {e(birthday_label(p["birthday"]))}'
            f' <span class="muted">({"today!" if d == 0 else f"in {d} day" + ("" if d == 1 else "s")})</span></li>'
            for d, p in upcoming) + "</ul>"
    else:
        h += '<p class="muted">No birthdays coming up. No cake for anyone.</p>'
    h += '</section><section class="card"><h2>Where\'s my stapler?</h2>'
    if lost:
        h += "<ul>" + "".join(
            f'<li><span class="badge b-{e(i["status"])}">{e(LF_STATUSES[i["status"]])}</span> {e(i["item"])}</li>' for i in lost
        ) + "</ul>"
    else:
        h += '<p class="muted">Nothing lost. Everything is where it should be.</p>'
    h += '<p><a href="/lost-and-found">Open the lost-and-found</a></p></section>'
    h += '<section class="card"><h2>Departments</h2><div class="chips">' + "".join(
        f'<a class="chip" href="{e(dept_url(c["department"]))}">{e(c["department"])} ({c["n"]})</a>' for c in counts
    ) + "</div></section></div></div>"
    return page("Home", h, "/", q)


def people_list(q):
    term = q.get("q", "").strip()
    dept = q.get("department", "")
    sql, args = "SELECT * FROM people WHERE 1=1", []
    if term:
        like = "%" + term.replace("\\", "\\\\").replace("%", "\\%").replace("_", "\\_") + "%"
        sql += " AND (name LIKE ? ESCAPE '\\' OR title LIKE ? ESCAPE '\\' OR desk LIKE ? ESCAPE '\\' OR extension LIKE ? ESCAPE '\\' OR department LIKE ? ESCAPE '\\')"
        args += [like] * 5
    if dept:
        sql += " AND department = ?"
        args.append(dept)
    rows = db().execute(sql + " ORDER BY name COLLATE NOCASE", args).fetchall()
    h = ('<h1>Employee directory</h1><form class="card" method="get" action="/people"><div class="row">'
         f'<label>Search<input type="search" name="q" value="{e(term)}" placeholder="name, title, desk or extension"></label>'
         f'<label>Department<select name="department"><option value="">All departments</option>{options([(d, d) for d in all_departments()], dept)}</select></label></div>'
         '<div class="actions"><button type="submit">Search</button><a class="btn ghost" href="/people">Reset</a>'
         '<a class="btn amber" href="/people/new">Add a person</a></div></form>')
    if rows:
        h += f'<p class="muted">{len(rows)} {"person" if len(rows) == 1 else "people"}</p><div class="grid">' + "".join(person_card(p) for p in rows) + "</div>"
    else:
        h += ('<section class="card empty"><p><b>Nobody matches that search.</b></p>'
              '<p class="muted">Maybe they were let go and nobody told them. Try another search, or add them.</p></section>')
    return page("Directory", h, "/people", q)


def person_form(person=None, values=None, errors=None, status="200 OK"):
    v = {"name": "", "title": "", "department": "Software", "desk": "", "extension": "", "birthday": ""}
    if person:
        v.update({k: person[k] or "" for k in v})
    v.update(values or {})
    action = f"/people/{person['id']}/edit" if person else "/people"
    h = (f'<h1>{"Edit " + e(person["name"]) if person else "Add a person"}</h1>{errors_box(errors)}'
         f'<form class="card" method="post" action="{action}">'
         f'<label>Name<input name="name" required maxlength="100" value="{e(v["name"])}"></label>'
         f'<div class="row"><label>Title<input name="title" maxlength="100" value="{e(v["title"])}" placeholder="e.g. Software Engineer"></label>'
         f'<label>Department<input name="department" required maxlength="60" list="depts" value="{e(v["department"])}"></label></div>'
         '<datalist id="depts">' + "".join(f'<option value="{e(d)}">' for d in all_departments()) + "</datalist>"
         f'<div class="row"><label>Desk<input name="desk" maxlength="100" value="{e(v["desk"])}" placeholder="Cubicle 3B-14"></label>'
         f'<label>Extension<input name="extension" maxlength="10" inputmode="numeric" value="{e(v["extension"])}" placeholder="4012"></label>'
         f'<label>Birthday<input type="date" name="birthday" value="{e(v["birthday"])}"></label></div>'
         f'<div class="actions"><button class="amber" type="submit">{"Save" if person else "Add to directory"}</button>'
         f'<a class="btn ghost" href="{"/people/" + str(person["id"]) if person else "/people"}">Cancel</a></div></form>')
    return page("Edit person" if person else "Add a person", h, "/people", status=status)


def validate_person(form):
    v = {k: form.get(k, "").strip() for k in ("name", "title", "department", "desk", "extension", "birthday")}
    errors = []
    if not v["name"] or len(v["name"]) > 100:
        errors.append("Name is required (up to 100 characters).")
    if not v["department"] or len(v["department"]) > 60:
        errors.append("Department is required.")
    if len(v["title"]) > 100 or len(v["desk"]) > 100:
        errors.append("Title and desk are limited to 100 characters.")
    if v["extension"] and not (v["extension"].isdigit() and len(v["extension"]) <= 10):
        errors.append("Extension must be digits only (up to 10).")
    if v["birthday"] and not parse_date(v["birthday"]):
        errors.append("Birthday must be a date (YYYY-MM-DD).")
    return v, errors


def person_create(form):
    v, errors = validate_person(form)
    if errors:
        return person_form(None, v, errors, "422 Unprocessable Entity")
    with db() as conn:
        cur = conn.execute(
            "INSERT INTO people (name, title, department, desk, extension, birthday) VALUES (?, ?, ?, ?, ?, ?)",
            (v["name"], v["title"], v["department"], v["desk"], v["extension"], v["birthday"] or None),
        )
    return redirect(f"/people/{cur.lastrowid}?msg=person_added")


def get_person(pid):
    return db().execute("SELECT * FROM people WHERE id = ?", (pid,)).fetchone()


def person_show(pid, q):
    p = get_person(pid)
    if not p:
        return error_page("404 Not Found", "Person not found", "Nobody with that ID works here. Any more.")
    colleagues = db().execute(
        "SELECT * FROM people WHERE department = ? AND id != ? ORDER BY name COLLATE NOCASE LIMIT 12", (p["department"], pid)
    ).fetchall()
    bday = birthday_label(p["birthday"])
    h = (f'<p><a href="/people">&larr; Directory</a></p><section class="card"><h1>{e(p["name"])}</h1>'
         f'<div class="tbl"><table><tr><th>Title</th><td>{e(p["title"] or "-")}</td></tr>'
         f'<tr><th>Department</th><td><a href="{e(dept_url(p["department"]))}">{e(p["department"])}</a></td></tr>'
         f'<tr><th>Desk</th><td>{e(p["desk"] or "-")}</td></tr><tr><th>Extension</th><td>{e(p["extension"] or "-")}</td></tr>'
         f'<tr><th>Birthday</th><td>{e(bday or "-")}</td></tr></table></div>'
         f'<div class="actions" style="margin-top:12px"><a class="btn" href="/people/{pid}/edit">Edit</a>'
         f'<form class="inline" method="post" action="/people/{pid}/delete"><button class="danger" type="submit">Remove from directory</button></form></div></section>')
    if colleagues:
        h += f'<h2>Also in {e(p["department"])}</h2><div class="grid">' + "".join(person_card(c) for c in colleagues) + "</div>"
    return page(p["name"], h, "/people", q)


def person_update(pid, form):
    p = get_person(pid)
    if not p:
        return error_page("404 Not Found", "Person not found", "Nobody with that ID works here.")
    v, errors = validate_person(form)
    if errors:
        return person_form(p, v, errors, "422 Unprocessable Entity")
    with db() as conn:
        conn.execute(
            "UPDATE people SET name = ?, title = ?, department = ?, desk = ?, extension = ?, birthday = ? WHERE id = ?",
            (v["name"], v["title"], v["department"], v["desk"], v["extension"], v["birthday"] or None, pid),
        )
    return redirect(f"/people/{pid}?msg=person_saved")


def person_delete(pid):
    with db() as conn:
        conn.execute("DELETE FROM people WHERE id = ?", (pid,))
    return redirect("/people?msg=person_deleted")


def departments(q):
    rows = db().execute(
        "SELECT department, count(*) n, group_concat(name, ', ') names FROM people GROUP BY department ORDER BY department"
    ).fetchall()
    h = "<h1>Departments</h1>"
    if not rows:
        return page("Departments", h + '<section class="card empty"><p>No people in the directory yet.</p><p><a class="btn amber" href="/people/new">Add someone</a></p></section>', "/departments", q)
    h += '<div class="grid">' + "".join(
        f'<a class="person" style="text-decoration:none;color:inherit" href="{e(dept_url(r["department"]))}"><h3>{e(r["department"])}</h3>'
        f'<p class="muted">{r["n"]} {"person" if r["n"] == 1 else "people"}</p><p><small>{e(r["names"])}</small></p></a>'
        for r in rows) + "</div>"
    return page("Departments", h, "/departments", q)


def department_show(name, q):
    rows = db().execute("SELECT * FROM people WHERE department = ? ORDER BY name COLLATE NOCASE", (name,)).fetchall()
    h = f'<p><a href="/departments">&larr; Departments</a></p><h1>{e(name)}</h1>'
    if rows:
        exts = ", ".join(f'{e(p["name"].split()[0])} {e(p["extension"])}' for p in rows if p["extension"])
        h += f'<p class="muted">{len(rows)} {"person" if len(rows) == 1 else "people"}' + (f" &middot; Extensions: {exts}" if exts else "") + "</p>"
        h += '<div class="grid">' + "".join(person_card(p) for p in rows) + "</div>"
    else:
        h += '<section class="card empty"><p><b>Nobody in this department.</b></p><p class="muted">It may have been restructured.</p></section>'
    return page(name, h, "/departments", q)


def notice_html(n, deletable=False):
    exp = parse_date(n["expires_on"])
    expired = exp is not None and exp < today()
    left = (exp - today()).days if exp else None
    when = "expired " + exp.strftime("%-d %b") if expired else ("expires today" if left == 0 else f"until {exp.strftime('%-d %b')}") if exp else ""
    return (
        f'<div class="notice{" pinned" if n["pinned"] else ""}{" expired" if expired else ""}"><h3>{"&#128204; " if n["pinned"] else ""}{e(n["title"])}</h3>'
        f'<p>{e(n["body"])}</p><small class="muted">{e(n["author"])} &middot; {e(when)}</small>'
        + (f'<form class="inline" method="post" action="/notices/{n["id"]}/delete"> <button class="ghost small" type="submit">Take down</button></form>' if deletable else "")
        + "</div>"
    )


def notices(q, values=None, errors=None, status="200 OK"):
    t = today().isoformat()
    show_expired = q.get("expired") == "1"
    active = db().execute("SELECT * FROM notices WHERE expires_on >= ? ORDER BY pinned DESC, created_at DESC", (t,)).fetchall()
    expired = db().execute("SELECT * FROM notices WHERE expires_on < ? ORDER BY expires_on DESC LIMIT 50", (t,)).fetchall()
    v = {"title": "", "body": "", "author": "", "expires_on": (today() + dt.timedelta(days=7)).isoformat(), "pinned": ""}
    v.update(values or {})
    h = '<h1>Notices board</h1><div class="cols"><div>'
    h += "".join(notice_html(n, True) for n in active) if active else '<section class="card empty"><p><b>The board is empty.</b></p><p class="muted">Post something. Maybe about cake.</p></section>'
    if expired:
        if show_expired:
            h += f'<h2>Expired</h2>' + "".join(notice_html(n, True) for n in expired) + '<p><a href="/notices">Hide expired notices</a></p>'
        else:
            h += f'<p><a href="/notices?expired=1">Show {len(expired)} expired notice{"" if len(expired) == 1 else "s"}</a></p>'
    h += (f'</div><div><section class="card" id="post"><h2>Post a notice</h2>{errors_box(errors)}'
          '<form method="post" action="/notices">'
          f'<label>Title<input name="title" required maxlength="120" value="{e(v["title"])}"></label>'
          f'<label>Message<textarea name="body" required maxlength="2000">{e(v["body"])}</textarea></label>'
          f'<div class="row"><label>Posted by<input name="author" required maxlength="100" value="{e(v["author"])}"></label>'
          f'<label>Show until<input type="date" name="expires_on" required value="{e(v["expires_on"])}"></label></div>'
          f'<label style="font-weight:400"><input type="checkbox" name="pinned" value="1"{" checked" if v["pinned"] else ""}>Pin to the top</label>'
          '<button class="amber" type="submit">Post notice</button></form>'
          '<p class="muted"><small>Notices disappear from the board after their last day.</small></p></section></div></div>')
    return page("Notices", h, "/notices", q, status)


def notice_create(form):
    v = {k: form.get(k, "").strip() for k in ("title", "body", "author", "expires_on", "pinned")}
    errors = []
    if not v["title"] or len(v["title"]) > 120:
        errors.append("Title is required (up to 120 characters).")
    if not v["body"] or len(v["body"]) > 2000:
        errors.append("Message is required (up to 2,000 characters).")
    if not v["author"] or len(v["author"]) > 100:
        errors.append("Tell people who posted it.")
    exp = parse_date(v["expires_on"])
    if not exp:
        errors.append("Pick the last day to show the notice.")
    elif exp < today():
        errors.append("That date is in the past; the notice would be expired already.")
    elif exp > today() + dt.timedelta(days=366):
        errors.append("Notices can run for up to a year.")
    if errors:
        return notices({}, v, errors, "422 Unprocessable Entity")
    with db() as conn:
        conn.execute(
            "INSERT INTO notices (title, body, author, pinned, expires_on) VALUES (?, ?, ?, ?, ?)",
            (v["title"], v["body"].replace("\r\n", "\n"), v["author"], 1 if v["pinned"] else 0, exp.isoformat()),
        )
    return redirect("/notices?msg=notice_posted")


def notice_delete(nid):
    with db() as conn:
        conn.execute("DELETE FROM notices WHERE id = ?", (nid,))
    return redirect("/notices?msg=notice_deleted")


def lost_found(q, values=None, errors=None, status="200 OK"):
    flt = q.get("status", "")
    sql, args = "SELECT * FROM lost_found", []
    if flt in LF_STATUSES:
        sql += " WHERE status = ?"
        args.append(flt)
    else:
        flt = ""
    rows = db().execute(sql + " ORDER BY CASE status WHEN 'returned' THEN 1 ELSE 0 END, updated_at DESC, id DESC", args).fetchall()
    v = {"item": "", "description": "", "location": "", "reporter": "", "status": "lost"}
    v.update(values or {})
    h = ('<h1>Lost &amp; found</h1><p class="muted">Where\'s my stapler? Report things you lost, things you found, and reunite them.</p>'
         '<div class="cols"><div><div class="chips" style="margin-bottom:12px">'
         + "".join(f'<a class="chip"{" style=border-color:var(--amber)" if flt == k else ""} href="/lost-and-found{"?status=" + k if k else ""}">{l}</a>'
                   for k, l in [("", "Everything")] + list(LF_STATUSES.items())) + "</div>")
    if rows:
        for i in rows:
            h += (f'<div class="notice"><h3><span class="badge b-{e(i["status"])}">{e(LF_STATUSES[i["status"]])}</span> {e(i["item"])}</h3>'
                  + (f'<p>{e(i["description"])}</p>' if i["description"] else "")
                  + f'<small class="muted">{"Where" if i["status"] != "returned" else "Was"}: {e(i["location"] or "unknown")} &middot; reported by {e(i["reporter"])} &middot; {e(i["created_at"][:10])}</small>')
            if i["status"] != "returned":
                h += (f'<form method="post" action="/lost-and-found/{i["id"]}/status" class="actions" style="margin-top:8px">'
                      + ('<button class="small amber" name="status" value="found" type="submit">I found it</button>' if i["status"] == "lost" else "")
                      + '<button class="small" name="status" value="returned" type="submit">Back with its owner</button></form>')
            h += "</div>"
    else:
        h += '<section class="card empty"><p><b>Nothing here.</b></p><p class="muted">Nobody has lost anything. Not even a stapler.</p></section>'
    h += (f'</div><div><section class="card"><h2>Report an item</h2>{errors_box(errors)}<form method="post" action="/lost-and-found">'
          f'<label>What is it?<input name="item" required maxlength="120" value="{e(v["item"])}" placeholder="Red Swingline stapler"></label>'
          f'<label>I have...<select name="status">{options([("lost", "Lost it"), ("found", "Found it")], v["status"])}</select></label>'
          f'<label>Details<textarea name="description" maxlength="1000">{e(v["description"])}</textarea></label>'
          f'<label>Where<input name="location" maxlength="120" value="{e(v["location"])}" placeholder="Storage B"></label>'
          f'<label>Your name<input name="reporter" required maxlength="100" value="{e(v["reporter"])}"></label>'
          '<button class="amber" type="submit">Log it</button></form></section></div></div>')
    return page("Lost & found", h, "/lost-and-found", q, status)


def lf_create(form):
    v = {k: form.get(k, "").strip() for k in ("item", "description", "location", "reporter", "status")}
    errors = []
    if not v["item"] or len(v["item"]) > 120:
        errors.append("Say what the item is (up to 120 characters).")
    if not v["reporter"] or len(v["reporter"]) > 100:
        errors.append("Your name is required.")
    if v["status"] not in ("lost", "found"):
        errors.append("Choose whether you lost or found it.")
    if len(v["description"]) > 1000 or len(v["location"]) > 120:
        errors.append("Details or location are too long.")
    if errors:
        return lost_found({}, v, errors, "422 Unprocessable Entity")
    with db() as conn:
        conn.execute(
            "INSERT INTO lost_found (item, description, location, reporter, status) VALUES (?, ?, ?, ?, ?)",
            (v["item"], v["description"].replace("\r\n", "\n"), v["location"], v["reporter"], v["status"]),
        )
    return redirect("/lost-and-found?msg=lf_added")


def lf_status(iid, form):
    st = form.get("status", "")
    if st not in LF_STATUSES:
        return error_page("422 Unprocessable Entity", "Unknown status", "That status is not one we know about.")
    with db() as conn:
        cur = conn.execute("UPDATE lost_found SET status = ?, updated_at = datetime('now') WHERE id = ?", (st, iid))
    if cur.rowcount == 0:
        return error_page("404 Not Found", "Item not found", "That lost-and-found entry does not exist.")
    return redirect("/lost-and-found?msg=lf_updated")


def healthz():
    checks, ok = {}, True
    try:
        db().execute("SELECT 1").fetchone()
        checks["sqlite"] = "ok"
    except sqlite3.Error as exc:
        checks["sqlite"] = f"down: {exc}"
        ok = False
    if os.access(DATA_DIR, os.W_OK):
        checks["data_dir"] = "ok"
    else:
        checks["data_dir"] = f"down: {DATA_DIR} not writable"
        ok = False
    return Response(json.dumps({"ok": ok, "checks": checks}), "200 OK" if ok else "503 Service Unavailable", content_type="application/json")


# ---------------------------------------------------------------- routing

def read_form(environ):
    try:
        size = int(environ.get("CONTENT_LENGTH") or 0)
    except ValueError:
        size = 0
    if size > 65536:
        raise ValueError("form too large")
    raw = environ["wsgi.input"].read(size).decode("utf-8", "replace") if size else ""
    return {k: v[0] for k, v in parse_qs(raw, keep_blank_values=True).items()}


def route(environ):
    method = environ["REQUEST_METHOD"]
    path = environ.get("PATH_INFO", "/").rstrip("/") or "/"
    q = {k: v[0] for k, v in parse_qs(environ.get("QUERY_STRING", "")).items()}
    parts = path.strip("/").split("/") if path != "/" else []
    post = method == "POST"
    form = read_form(environ) if post else {}

    if path == "/healthz":
        return healthz()
    if not post and method not in ("GET", "HEAD"):
        return error_page("405 Method Not Allowed", "Method not allowed", "Use GET or POST.")
    if path == "/" and not post:
        return home(q)
    if parts[:1] == ["people"]:
        if len(parts) == 1:
            return person_create(form) if post else people_list(q)
        if parts[1] == "new" and len(parts) == 2 and not post:
            return person_form()
        if parts[1].isdigit():
            pid = int(parts[1])
            if len(parts) == 2 and not post:
                return person_show(pid, q)
            if len(parts) == 3 and parts[2] == "edit":
                if post:
                    return person_update(pid, form)
                p = get_person(pid)
                return person_form(p) if p else error_page("404 Not Found", "Person not found", "Nobody with that ID works here.")
            if len(parts) == 3 and parts[2] == "delete" and post:
                return person_delete(pid)
    if parts[:1] == ["departments"] and not post:
        if len(parts) == 1:
            return departments(q)
        if len(parts) == 2:
            return department_show(unquote(parts[1]), q)
    if parts[:1] == ["notices"]:
        if len(parts) == 1:
            return notice_create(form) if post else notices(q)
        if len(parts) == 3 and parts[1].isdigit() and parts[2] == "delete" and post:
            return notice_delete(int(parts[1]))
    if parts[:1] == ["lost-and-found"]:
        if len(parts) == 1:
            return lf_create(form) if post else lost_found(q)
        if len(parts) == 3 and parts[1].isdigit() and parts[2] == "status" and post:
            return lf_status(int(parts[1]), form)
    if path == "/api/people" and not post:
        rows = [dict(r) for r in db().execute("SELECT * FROM people ORDER BY name").fetchall()]
        return Response(json.dumps(rows), content_type="application/json")
    return error_page("404 Not Found", "Not found", "That page isn't here. Have you tried Storage B?")


def app(environ, start_response):
    try:
        resp = route(environ)
    except ValueError as exc:
        resp = error_page("413 Payload Too Large", "Too large", str(exc))
    except Exception:  # noqa: BLE001
        traceback.print_exc()
        resp = error_page("500 Internal Server Error", "Something went wrong", "An unexpected error occurred. It has been logged.")
    body = resp.body.encode("utf-8")
    start_response(resp.status, resp.headers + [("Content-Length", str(len(body)))])
    return [b"" if environ["REQUEST_METHOD"] == "HEAD" else body]


class ThreadingWSGIServer(ThreadingMixIn, WSGIServer):
    daemon_threads = True


class QuietHandler(WSGIRequestHandler):
    def log_message(self, fmt, *args):
        if "/healthz" not in (self.path or ""):
            sys.stderr.write("intranet: %s - %s\n" % (self.address_string(), fmt % args))


def main():
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))  # PID 1 in a container ignores SIGTERM otherwise
    init_db()
    httpd = make_server("0.0.0.0", PORT, app, server_class=ThreadingWSGIServer, handler_class=QuietHandler)
    print(f"intranet: listening on :{PORT}, data in {DB_PATH}", flush=True)
    try:
        httpd.serve_forever()
    except (KeyboardInterrupt, SystemExit):
        pass


if __name__ == "__main__":
    main()
