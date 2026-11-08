"""Acme Invoices: customers, invoices with line items, a printable view and the receipt
outbox, on MySQL. Railpack serves it with gunicorn as main:app."""

import logging
import os
import secrets
import threading
import time
from datetime import date, datetime, timedelta
from decimal import ROUND_HALF_UP, Decimal, InvalidOperation
from urllib.parse import unquote, urlparse

import pymysql
from flask import Flask, abort, jsonify, redirect, render_template, request, url_for
from pymysql.cursors import DictCursor

from schema import DDL

logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
log = logging.getLogger("invoices")

app = Flask(__name__)

CURRENCY = (os.environ.get("CURRENCY") or "USD").strip().upper()
SYMBOLS = {"USD": "$", "EUR": "€", "GBP": "£", "AUD": "A$", "CAD": "C$", "JPY": "¥", "INR": "₹"}
PAYMENTS_PUBLIC_URL = (os.environ.get("PAYMENTS_PUBLIC_URL") or "").strip().rstrip("/")
STATUSES = ["draft", "sent", "paid", "void"]
CENT = Decimal("0.01")

state = {"ready": False, "error": "starting"}


# --- database ---------------------------------------------------------------------------

def connect():
    raw = os.environ.get("DATABASE_URL", "")
    if not raw:
        raise RuntimeError("DATABASE_URL is not set")
    u = urlparse(raw)
    return pymysql.connect(
        host=u.hostname or "localhost",
        port=u.port or 3306,
        user=unquote(u.username or ""),
        password=unquote(u.password or ""),
        database=unquote(u.path.lstrip("/")),
        charset="utf8mb4",
        cursorclass=DictCursor,
        connect_timeout=5,
        read_timeout=15,
        write_timeout=15,
    )


class DB:
    """A connection per request: `with DB() as cur:` commits on success, rolls back on error."""

    def __enter__(self):
        self.conn = connect()
        return self.conn.cursor()

    def __exit__(self, exc_type, *_):
        try:
            if exc_type is None:
                self.conn.commit()
            else:
                self.conn.rollback()
        finally:
            self.conn.close()


def init_db():
    """Wait for MySQL (up to ~90s, then keep trying slower), create the schema, seed once."""
    started = time.monotonic()
    while True:
        try:
            with DB() as cur:
                cur.execute("SELECT GET_LOCK('acme_invoices_schema', 30) AS got")
                try:
                    for stmt in DDL:
                        cur.execute(stmt)
                    seed(cur)
                finally:
                    cur.execute("SELECT RELEASE_LOCK('acme_invoices_schema')")
            state.update(ready=True, error=None)
            log.info("database ready")
            return
        except Exception as e:  # noqa: BLE001 - keep retrying whatever the cause
            state["error"] = str(e)
            waited = time.monotonic() - started
            log.warning("database not ready after %ds: %s", waited, e)
            time.sleep(2 if waited < 90 else 10)


def seed(cur):
    cur.execute("SELECT COUNT(*) AS n FROM customers")
    if cur.fetchone()["n"]:
        return
    log.info("inserting sample data")
    customers = [
        ("Initech Ltd", "ap@initech.example", "4120 Freidrich Lane\nAustin, TX 78744"),
        ("Globex Corporation", "billing@globex.example", "1 Globex Plaza\nCypress Creek, OR 97000"),
        ("Hooli", "payables@hooli.example", "1401 N Shoreline Blvd\nMountain View, CA 94043"),
    ]
    ids = []
    for c in customers:
        cur.execute("INSERT INTO customers (name, email, address) VALUES (%s, %s, %s)", c)
        ids.append(cur.lastrowid)
    today = date.today()
    invoices = [
        (ids[0], "paid", today - timedelta(days=30), Decimal("8.25"), "Thanks for your business.",
         [("Website redesign — discovery", 12, "95.00"), ("Hosting, annual", 1, "240.00")]),
        (ids[1], "sent", today - timedelta(days=6), Decimal("0"), "Net 30.",
         [("Consulting hours", 18.5, "120.00"), ("Travel expenses", 1, "312.40")]),
        (ids[2], "sent", today - timedelta(days=2), Decimal("7.50"), None,
         [("Support plan — monthly", 1, "499.00"), ("Extra seats", 5, "19.00")]),
        (ids[0], "draft", today, Decimal("8.25"), "Draft — waiting on the final hours.",
         [("Maintenance retainer", 1, "750.00")]),
    ]
    for customer_id, status, issued, tax, notes, items in invoices:
        invoice_id, number = insert_invoice(cur, customer_id, issued, issued + timedelta(days=30), tax, notes, [
            (d, Decimal(str(q)), Decimal(p)) for d, q, p in items])
        if status != "draft":
            cur.execute("UPDATE invoices SET status='sent', sent_at=%s WHERE id=%s", (issued, invoice_id))
        if status == "paid":
            cur.execute("SELECT total FROM invoice_totals WHERE invoice_id=%s", (invoice_id,))
            total = cur.fetchone()["total"]
            pid = "pay_sample" + secrets.token_hex(4)
            cur.execute("INSERT INTO payments (payment_id, invoice_id, amount, card_brand, card_last4, received_at) "
                        "VALUES (%s, %s, %s, 'Visa', '4242', %s)", (pid, invoice_id, total, issued + timedelta(days=3)))
            cur.execute("UPDATE invoices SET status='paid', paid_at=%s WHERE id=%s", (issued + timedelta(days=3), invoice_id))
            cur.execute("INSERT INTO emails (payment_id, invoice_id, to_address, subject, body, sent_at) VALUES (%s, %s, %s, %s, %s, %s)", (
                pid, invoice_id, customers[0][1], f"Receipt for invoice {number}",
                f"Hi {customers[0][0]},\n\nWe received your payment of {money(total)} for invoice {number} "
                f"(Visa ending 4242).\n\nPayment reference: {pid}\n\nThank you,\nAcme Billing",
                issued + timedelta(days=3)))


def insert_invoice(cur, customer_id, issued, due, tax_rate, notes, items):
    cur.execute("INSERT INTO invoices (number, customer_id, issue_date, due_date, tax_rate, notes) "
                "VALUES (%s, %s, %s, %s, %s, %s)",
                ("tmp-" + secrets.token_hex(8), customer_id, issued, due, tax_rate, notes))
    invoice_id = cur.lastrowid
    number = f"INV-{1000 + invoice_id}"
    cur.execute("UPDATE invoices SET number=%s WHERE id=%s", (number, invoice_id))
    replace_items(cur, invoice_id, items)
    return invoice_id, number


def replace_items(cur, invoice_id, items):
    cur.execute("DELETE FROM line_items WHERE invoice_id=%s", (invoice_id,))
    for pos, (desc, qty, price) in enumerate(items):
        cur.execute("INSERT INTO line_items (invoice_id, position, description, quantity, unit_price) "
                    "VALUES (%s, %s, %s, %s, %s)", (invoice_id, pos, desc, qty, price))


INVOICE_SELECT = """
SELECT i.*, c.name AS customer_name, c.email AS customer_email, c.address AS customer_address,
       t.subtotal, t.tax, t.total, t.paid, GREATEST(t.total - t.paid, 0) AS amount_due
FROM invoices i JOIN customers c ON c.id = i.customer_id JOIN invoice_totals t ON t.invoice_id = i.id
"""


def get_invoice(cur, number):
    cur.execute(INVOICE_SELECT + " WHERE i.number=%s", (number,))
    inv = cur.fetchone()
    if inv:
        cur.execute("SELECT * FROM line_items WHERE invoice_id=%s ORDER BY position, id", (inv["id"],))
        inv["items"] = cur.fetchall()
        for it in inv["items"]:
            it["amount"] = (it["quantity"] * it["unit_price"]).quantize(CENT, ROUND_HALF_UP)
        cur.execute("SELECT * FROM payments WHERE invoice_id=%s ORDER BY received_at", (inv["id"],))
        inv["payments"] = cur.fetchall()
    return inv


# --- helpers ----------------------------------------------------------------------------

def money(v):
    v = Decimal(v or 0).quantize(CENT, ROUND_HALF_UP)
    sym = SYMBOLS.get(CURRENCY)
    s = f"{v:,.2f}"
    return f"{sym}{s}" if sym else f"{s} {CURRENCY}"


def pay_url(inv):
    if PAYMENTS_PUBLIC_URL and inv["status"] == "sent" and inv["amount_due"] > 0:
        return f"{PAYMENTS_PUBLIC_URL}/pay/{inv['number']}"
    return None


app.jinja_env.filters["money"] = money
app.jinja_env.globals.update(pay_url=pay_url, currency=CURRENCY, statuses=STATUSES)


def parse_invoice_form(form, cur):
    """Returns (values, items, errors) from the new/edit form."""
    errors = []
    try:
        customer_id = int(form.get("customer_id", ""))
        cur.execute("SELECT id FROM customers WHERE id=%s", (customer_id,))
        if not cur.fetchone():
            raise ValueError
    except ValueError:
        customer_id = None
        errors.append("Choose a customer.")

    def parse_date(name, label):
        try:
            return date.fromisoformat(form.get(name, ""))
        except ValueError:
            errors.append(f"{label} must be a date (YYYY-MM-DD).")
            return None

    issued = parse_date("issue_date", "Issue date")
    due = parse_date("due_date", "Due date")
    if issued and due and due < issued:
        errors.append("Due date can't be before the issue date.")
    try:
        tax = Decimal(form.get("tax_rate") or "0")
        if not (0 <= tax <= 100):
            raise InvalidOperation
        tax = tax.quantize(CENT)
    except InvalidOperation:
        tax = Decimal(0)
        errors.append("Tax rate must be a percentage between 0 and 100.")

    items = []
    descs, qtys, prices = form.getlist("description"), form.getlist("quantity"), form.getlist("unit_price")
    for n, (d, q, p) in enumerate(zip(descs, qtys, prices), start=1):
        d, q, p = d.strip(), q.strip(), p.strip()
        if not (d or q or p):
            continue
        try:
            qd, pd = Decimal(q or "1"), Decimal(p)
            if qd <= 0 or pd < 0 or qd >= Decimal("1e8") or pd >= Decimal("1e10"):
                raise InvalidOperation
        except InvalidOperation:
            errors.append(f"Line {n}: quantity must be above 0 and unit price a non-negative amount.")
            continue
        if not d:
            errors.append(f"Line {n}: add a description.")
            continue
        items.append((d[:300], qd.quantize(CENT), pd.quantize(CENT)))
    if not items and not any("Line" in e for e in errors):
        errors.append("Add at least one line item.")
    values = {"customer_id": customer_id, "issue_date": issued, "due_date": due, "tax_rate": tax,
              "notes": (form.get("notes") or "").strip()[:5000] or None}
    return values, items, errors


@app.errorhandler(pymysql.err.OperationalError)
@app.errorhandler(pymysql.err.InterfaceError)
@app.errorhandler(RuntimeError)
def db_down(e):
    log.error("database error: %s", e)
    if request.path.startswith("/api/"):
        return jsonify(error="database unavailable"), 503
    return render_template("error.html", title="Database unavailable",
                           message="We couldn't reach the billing database. It may still be starting — try again in a moment."), 503


@app.errorhandler(404)
def not_found(_):
    if request.path.startswith("/api/"):
        return jsonify(error="not found"), 404
    return render_template("error.html", title="Not found", message="There's nothing at this address."), 404


# --- pages ------------------------------------------------------------------------------

@app.get("/")
def index():
    status = request.args.get("status", "")
    q = (request.args.get("q") or "").strip()
    sql, args = INVOICE_SELECT + " WHERE 1=1", []
    if status in STATUSES:
        sql += " AND i.status=%s"
        args.append(status)
    if q:
        sql += " AND (i.number LIKE %s OR c.name LIKE %s)"
        args += [f"%{q}%", f"%{q}%"]
    sql += " ORDER BY i.id DESC LIMIT 200"
    with DB() as cur:
        cur.execute(sql, args)
        invoices = cur.fetchall()
        cur.execute("""SELECT
            COALESCE(SUM(CASE WHEN i.status='sent' THEN GREATEST(t.total-t.paid,0) END),0) AS outstanding,
            COALESCE(SUM(CASE WHEN i.status='sent' AND i.due_date < CURDATE() THEN GREATEST(t.total-t.paid,0) END),0) AS overdue,
            COUNT(CASE WHEN i.status='draft' THEN 1 END) AS drafts
            FROM invoices i JOIN invoice_totals t ON t.invoice_id=i.id""")
        stats = cur.fetchone()
        cur.execute("SELECT COALESCE(SUM(amount),0) AS s FROM payments WHERE received_at >= NOW() - INTERVAL 30 DAY")
        stats["paid30"] = cur.fetchone()["s"]
    return render_template("index.html", invoices=invoices, stats=stats, status=status, q=q, today=date.today())


@app.route("/invoices/new", methods=["GET", "POST"])
def new_invoice():
    with DB() as cur:
        cur.execute("SELECT id, name FROM customers ORDER BY name")
        customers = cur.fetchall()
        if request.method == "POST":
            values, items, errors = parse_invoice_form(request.form, cur)
            if not errors:
                _, number = insert_invoice(cur, values["customer_id"], values["issue_date"], values["due_date"],
                                           values["tax_rate"], values["notes"], items)
                log.info("created invoice %s", number)
                return redirect(url_for("show_invoice", number=number), 303)
            return render_template("invoice_form.html", customers=customers, errors=errors, form=request.form,
                                   rows=form_rows(request.form), inv=None), 400
    if not customers:
        return redirect(url_for("customers", need="1"))
    today = date.today()
    form = {"issue_date": today.isoformat(), "due_date": (today + timedelta(days=30)).isoformat(), "tax_rate": "0",
            "customer_id": request.args.get("customer", "")}
    return render_template("invoice_form.html", customers=customers, errors=[], form=form, rows=form_rows(None), inv=None)


def form_rows(form, items=None):
    """Line-item rows for the form: what was submitted (or stored), plus blank rows to fill."""
    rows = []
    if form is not None:
        rows = [{"description": d, "quantity": q, "unit_price": p} for d, q, p in
                zip(form.getlist("description"), form.getlist("quantity"), form.getlist("unit_price")) if d or q or p]
    elif items:
        rows = [{"description": i["description"], "quantity": f"{i['quantity'].normalize():f}",
                 "unit_price": f"{i['unit_price']:.2f}"} for i in items]
    blank = max(3, 5 - len(rows)) if rows else 5
    return rows + [{"description": "", "quantity": "", "unit_price": ""}] * blank


@app.get("/invoices/<number>")
def show_invoice(number):
    with DB() as cur:
        inv = get_invoice(cur, number)
        if not inv:
            abort(404)
        cur.execute("SELECT id, to_address, subject, sent_at FROM emails WHERE invoice_id=%s ORDER BY id DESC", (inv["id"],))
        emails = cur.fetchall()
    return render_template("invoice.html", inv=inv, emails=emails, today=date.today(),
                           flash=request.args.get("msg"), payments_configured=bool(PAYMENTS_PUBLIC_URL))


@app.route("/invoices/<number>/edit", methods=["GET", "POST"])
def edit_invoice(number):
    with DB() as cur:
        inv = get_invoice(cur, number)
        if not inv:
            abort(404)
        if inv["status"] != "draft":
            return redirect(url_for("show_invoice", number=number, msg="Only drafts can be edited."), 303)
        cur.execute("SELECT id, name FROM customers ORDER BY name")
        customers = cur.fetchall()
        if request.method == "POST":
            values, items, errors = parse_invoice_form(request.form, cur)
            if not errors:
                cur.execute("UPDATE invoices SET customer_id=%s, issue_date=%s, due_date=%s, tax_rate=%s, notes=%s "
                            "WHERE id=%s AND status='draft'", (values["customer_id"], values["issue_date"],
                                                                values["due_date"], values["tax_rate"], values["notes"], inv["id"]))
                replace_items(cur, inv["id"], items)
                return redirect(url_for("show_invoice", number=number, msg="Invoice saved."), 303)
            return render_template("invoice_form.html", customers=customers, errors=errors, form=request.form,
                                   rows=form_rows(request.form), inv=inv), 400
    form = {"customer_id": str(inv["customer_id"]), "issue_date": inv["issue_date"].isoformat(),
            "due_date": inv["due_date"].isoformat(), "tax_rate": f"{inv['tax_rate'].normalize():f}", "notes": inv["notes"] or ""}
    return render_template("invoice_form.html", customers=customers, errors=[], form=form,
                           rows=form_rows(None, inv["items"]), inv=inv)


@app.post("/invoices/<number>/status")
def change_status(number):
    action = request.form.get("action")
    with DB() as cur:
        cur.execute("SELECT id FROM invoices WHERE number=%s FOR UPDATE", (number,))
        if not cur.fetchone():
            abort(404)
        inv = get_invoice(cur, number)
        st = inv["status"]
        if action == "send" and st == "draft":
            if not inv["items"] or inv["total"] <= 0:
                return redirect(url_for("show_invoice", number=number, msg="Add line items before sending."), 303)
            cur.execute("UPDATE invoices SET status='sent', sent_at=NOW() WHERE id=%s", (inv["id"],))
            inv["status"] = "sent"
            link = pay_url(inv)
            body = (f"Hi {inv['customer_name']},\n\nPlease find invoice {number} for {money(inv['amount_due'])}, "
                    f"due {inv['due_date']:%d %b %Y}.\n\n" + (f"Pay online: {link}\n\n" if link else "") +
                    "Thank you,\nAcme Billing")
            cur.execute("INSERT INTO emails (invoice_id, to_address, subject, body) VALUES (%s, %s, %s, %s)",
                        (inv["id"], inv["customer_email"], f"Invoice {number} from Acme", body))
            msg = f"Invoice sent to {inv['customer_email']}."
        elif action == "mark_paid" and st == "sent":
            pid = "manual_" + secrets.token_hex(6)
            if inv["amount_due"] > 0:
                cur.execute("INSERT INTO payments (payment_id, invoice_id, amount, card_brand) VALUES (%s, %s, %s, 'Manual')",
                            (pid, inv["id"], inv["amount_due"]))
            cur.execute("UPDATE invoices SET status='paid', paid_at=NOW() WHERE id=%s", (inv["id"],))
            msg = "Marked as paid."
        elif action == "void" and st in ("draft", "sent") and not inv["payments"]:
            cur.execute("UPDATE invoices SET status='void', voided_at=NOW() WHERE id=%s", (inv["id"],))
            msg = "Invoice voided."
        else:
            msg = "That change isn't possible for this invoice any more."
    log.info("invoice %s: %s -> %s", number, action, msg)
    return redirect(url_for("show_invoice", number=number, msg=msg), 303)


@app.get("/invoices/<number>/print")
def print_invoice(number):
    with DB() as cur:
        inv = get_invoice(cur, number)
    if not inv:
        abort(404)
    return render_template("print.html", inv=inv)


@app.route("/customers", methods=["GET", "POST"])
def customers():
    errors, form = [], {}
    with DB() as cur:
        if request.method == "POST":
            form = request.form
            name, email = form.get("name", "").strip(), form.get("email", "").strip()
            if not name:
                errors.append("Name is required.")
            if "@" not in email or len(email) > 200:
                errors.append("Enter a valid email address.")
            if not errors:
                cur.execute("INSERT INTO customers (name, email, address) VALUES (%s, %s, %s)",
                            (name[:200], email, form.get("address", "").strip()[:2000] or None))
                return redirect(url_for("new_invoice", customer=cur.lastrowid), 303)
        cur.execute("""SELECT c.*, COUNT(i.id) AS invoices,
                       COALESCE(SUM(CASE WHEN i.status='sent' THEN GREATEST(t.total-t.paid,0) END),0) AS outstanding
                       FROM customers c LEFT JOIN invoices i ON i.customer_id=c.id
                       LEFT JOIN invoice_totals t ON t.invoice_id=i.id GROUP BY c.id ORDER BY c.name""")
        rows = cur.fetchall()
    return render_template("customers.html", customers=rows, errors=errors, form=form,
                           need=request.args.get("need")), (400 if errors else 200)


@app.get("/outbox")
def outbox():
    with DB() as cur:
        cur.execute("""SELECT e.*, i.number FROM emails e LEFT JOIN invoices i ON i.id=e.invoice_id
                       ORDER BY e.sent_at DESC, e.id DESC LIMIT 100""")
        emails = cur.fetchall()
    return render_template("outbox.html", emails=emails, open_id=request.args.get("open", type=int))


# --- API and health -----------------------------------------------------------------------

@app.get("/api/invoices/<number>")
def api_invoice(number):
    with DB() as cur:
        cur.execute(INVOICE_SELECT + " WHERE i.number=%s", (number,))
        inv = cur.fetchone()
    if not inv:
        return jsonify(error="not found"), 404
    due = Decimal(inv["amount_due"]).quantize(CENT)
    return jsonify(
        number=inv["number"],
        status=inv["status"],
        customer_name=inv["customer_name"],
        currency=CURRENCY,
        total=f"{inv['total']:.2f}",
        amount_due=f"{due:.2f}",
        amount_due_cents=int(due * 100),
        issue_date=inv["issue_date"].isoformat(),
        due_date=inv["due_date"].isoformat(),
        payable=inv["status"] == "sent" and due > 0,
    )


@app.get("/healthz")
def healthz():
    try:
        conn = connect()
        try:
            with conn.cursor() as cur:
                cur.execute("SELECT 1 FROM invoices LIMIT 1")
        finally:
            conn.close()
        check = "ok"
    except Exception as e:  # noqa: BLE001
        check = f"error: {e}"
    ok = check == "ok" and state["ready"]
    if check == "ok" and not state["ready"]:
        check = "starting"
    return jsonify(ok=ok, checks={"mysql": check}), (200 if ok else 503)


threading.Thread(target=init_db, name="init-db", daemon=True).start()

if __name__ == "__main__":
    app.run(host="0.0.0.0", port=int(os.environ.get("PORT", "8080")))
