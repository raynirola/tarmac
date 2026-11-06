"use strict";
(() => {
  // A form's message shows once: drop it from the URL, so refreshes don't repeat it.
  const here = new URL(location.href);
  if (here.searchParams.has("flash") || here.searchParams.has("error")) {
    here.searchParams.delete("flash");
    here.searchParams.delete("error");
    history.replaceState(null, "", here);
  }

  // The new-service page: show the fields for the chosen kind, fill an engine's versions,
  // sum the choice up in the bar, and filter engines by category.
  const create = document.getElementById("create-service");
  if (create) {
    const form = create, version = form.elements.version, summary = form.querySelector("[data-summary]");
    let last = "";
    const sync = () => {
      const input = form.querySelector("input[name=kind]:checked");
      if (!input) return;
      const k = input.value, code = ["app", "worker", "cron"].includes(k);
      if (k !== last) {
        last = k;
        for (const el of form.querySelectorAll("[data-for]")) {
          const f = el.dataset.for;
          el.hidden = !(f === k || (f === "code" && code) || (f === "engine" && !code));
        }
        const versions = (input.dataset.versions || "").split(",").filter(Boolean);
        version.replaceChildren(new Option("latest (" + (versions[0] || "default") + ")", ""), ...versions.map(v => new Option(v, v)));
        form.elements.name.placeholder = { app: "web", worker: "worker", cron: "nightly" }[k] || k;
      }
      summary.textContent = input.dataset.label + (code ? "" : " " + (version.value || version.options[0].text.replace(/^latest \((.*)\)$/, "$1")));
    };
    form.addEventListener("change", sync);
    sync();
    const cats = form.querySelectorAll("[data-cat]");
    for (const tab of cats) tab.addEventListener("click", (e) => {
      e.preventDefault();
      for (const t of cats) t.classList.toggle("on", t === tab);
      for (const tile of form.querySelectorAll("[data-category]")) tile.hidden = tab.dataset.cat !== "" && tile.dataset.category !== tab.dataset.cat;
    });
  }

  // Log viewer: wraps each pre.log in a panel with a toolbar (filter, wrap, follow, copy,
  // download) and splits its text into lines, also as live.js appends to it: numbered,
  // ANSI codes dropped, timestamps dimmed, errors and warnings marked.
  const ansi = /\x1b\[[0-9;?]*[ -\/]*[@-~]/g;
  const stamp = /^\s*(\[?\d{4}-\d{2}-\d{2}[T ][\d:.,]+(Z|[+-]\d{2}:?\d{2})?\]?|\[?\d{2}:\d{2}:\d{2}(\.\d+)?\]?|[A-Z][a-z]{2} \d{1,2} \d{2}:\d{2}:\d{2})\s+/;
  const levelOf = (t) =>
    /\b(error|fatal|panic|exception|traceback|failed|failure|uncaught)\b|^\s*ERR\b/i.test(t) ? "error" :
    /\b(warn|warning|deprecated)\b/i.test(t) ? "warn" : /^(==>|✓|✔)/.test(t) ? "step" : "";
  const raw = new WeakMap(), full = new WeakMap(); // a line's message text (for highlighting), and all of it
  const fill = (msg, text, q) => {
    msg.replaceChildren();
    if (!q) return msg.append(text);
    const lower = text.toLowerCase();
    let at = 0;
    for (let i = lower.indexOf(q); i >= 0; i = lower.indexOf(q, at)) {
      msg.append(text.slice(at, i), Object.assign(document.createElement("mark"), { textContent: text.slice(i, i + q.length) }));
      at = i + q.length;
    }
    msg.append(text.slice(at));
  };
  // A deployment's log streams into its Build panel; from the first deploy step on, lines
  // move to the Deploy panel (data-split-to). Same steps as splitDeployLog in Go.
  const deployStep = /^==> (deploying |reusing image |restoring image |copying |copied the image |pulling |running pre-deploy|the service has volumes|starting (app|worker|cron) |scheduled job ready)/;
  const viewers = new Map(), kept = new WeakSet(); // kept: build lines that stay
  const route = (pre) => {
    const target = document.getElementById(pre.dataset.splitTo);
    if (!target) return;
    let moving = pre.dataset.splitDone === "1", moved = false;
    for (const ln of [...pre.querySelectorAll(".ln")]) {
      if (kept.has(ln)) continue;
      if (!moving && deployStep.test(full.get(ln) ?? ln.textContent)) { moving = true; pre.dataset.splitDone = "1"; }
      if (moving) { target.append(ln); moved = true; } else kept.add(ln);
    }
    if (moved) { viewers.get(target)?.refresh(); viewers.get(pre)?.refresh(); }
  };
  for (const pre of document.querySelectorAll("pre.log")) {
    // Live: a service's output always streams; a deploy's or run's only while it's in progress.
    const live = (!!pre.dataset.log && (pre.dataset.log.startsWith("service-logs:") || document.body.dataset.live === "1")) || pre.dataset.livePart === "1";
    const newest = pre.dataset.order === "newest";
    const view = Object.assign(document.createElement("div"), { className: "logview" });
    const bar = Object.assign(document.createElement("div"), { className: "logbar" });
    const meta = Object.assign(document.createElement("span"), { className: "logmeta" });
    const title = Object.assign(document.createElement("strong"), { textContent: pre.dataset.title || "Output" });
    const count = document.createElement("span");
    meta.append(title, count);
    const liveTag = Object.assign(document.createElement("span"), { className: "live", textContent: "Live" });
    if (live) meta.append(liveTag);
    const filter = Object.assign(document.createElement("input"), { type: "search", placeholder: "Filter lines", ariaLabel: "Filter lines" });
    const button = (label, pressed) => {
      const b = Object.assign(document.createElement("button"), { type: "button", textContent: label });
      if (pressed != null) b.setAttribute("aria-pressed", pressed);
      return b;
    };
    const wrap = button("Wrap", true), follow = live ? button("Follow", true) : null, copy = button("Copy"), save = button("Download");
    bar.append(meta, filter, wrap, ...(follow ? [follow] : []), copy, save);
    const none = Object.assign(document.createElement("div"), { className: "lognone", hidden: true });
    const jump = Object.assign(button("↓ Latest"), { className: "logjump", hidden: true });
    pre.before(view);
    view.append(bar, pre, none, jump);
    if (!newest) pre.classList.add("numbered");

    let open = null; // the last line, while its newline hasn't arrived
    const lines = () => pre.querySelectorAll(".ln");
    const q = () => filter.value.trim().toLowerCase();
    const show = (ln) => {
      const text = raw.get(ln) ?? ln.textContent, match = !q() || text.toLowerCase().includes(q());
      ln.hidden = !match;
      const msg = ln.querySelector(".msg");
      if (msg) fill(msg, raw.get(ln) ?? msg.textContent, match ? q() : "");
    };
    const tally = () => {
      const all = lines().length, shown = q() ? [...lines()].filter((l) => !l.hidden).length : all;
      count.textContent = q() ? shown + " of " + all + " lines" : all + (all === 1 ? " line" : " lines");
      none.textContent = q() ? "No lines match." : pre.dataset.empty || "No output yet.";
      none.hidden = q() ? !(all && !shown) : all > 0;
      pre.hidden = !all;
      if (pre.dataset.splitDone) liveTag.remove(); // the build is over; the deploy panel streams now
    };
    const render = (ln, text) => {
      text = text.replace(ansi, "").replace(/\r+$/, "");
      if (text.includes("\r")) text = text.slice(text.lastIndexOf("\r") + 1); // a terminal's carriage return
      full.set(ln, text);
      ln.replaceChildren();
      const ts = text.match(stamp);
      if (ts) ln.append(Object.assign(document.createElement("span"), { className: "ts", textContent: ts[0].trim() }));
      const body = ts ? text.slice(ts[0].length) : text;
      const msg = Object.assign(document.createElement("span"), { className: "msg" });
      ln.append(msg);
      raw.set(ln, body);
      const level = levelOf(body);
      if (level) ln.dataset.level = level; else delete ln.dataset.level;
      show(ln);
    };
    const add = (text) => { // text arriving in order; may end mid-line
      if (open && !open.isConnected) open = null;
      if (open) text = (full.get(open) ?? "") + text, open.remove(), open = null;
      const parts = text.split("\n");
      const tail = parts.pop(); // "" when the text ended with a newline
      const frag = document.createDocumentFragment();
      for (const t of parts) { const ln = Object.assign(document.createElement("span"), { className: "ln" }); render(ln, t); frag.append(ln); }
      if (tail) { open = Object.assign(document.createElement("span"), { className: "ln" }); render(open, tail); frag.append(open); }
      return frag;
    };
    // Server-rendered lines (search results) are already split; plain text gets split here.
    for (const ln of pre.querySelectorAll(".ln")) {
      const msg = ln.querySelector(".msg");
      if (msg) { raw.set(ln, msg.textContent); const level = levelOf(msg.textContent); if (level) ln.dataset.level = level; }
    }
    if (!pre.querySelector(".ln")) { const text = pre.textContent; pre.textContent = ""; pre.append(add(text)); }
    if (!pre.dataset.offset) open = null; // a snapshot's last line is whole; only byte-offset streams resume mid-line
    tally();
    if (!newest) pre.scrollTop = pre.scrollHeight;

    const atBottom = () => pre.scrollHeight - pre.scrollTop - pre.clientHeight < 40;
    new MutationObserver((records) => {
      let added = false;
      for (const r of records) for (const node of r.addedNodes) {
        if (node.nodeType !== Node.TEXT_NODE) continue;
        const text = node.data;
        node.replaceWith(add(text));
        added = true;
      }
      if (!added) return;
      if (pre.dataset.splitTo) route(pre);
      tally();
      if (follow && follow.getAttribute("aria-pressed") === "true") pre.scrollTop = pre.scrollHeight;
      else if (live) jump.hidden = false;
    }).observe(pre, { childList: true });
    pre.addEventListener("scroll", () => {
      if (!follow) return;
      const bottom = atBottom();
      follow.setAttribute("aria-pressed", bottom);
      if (bottom) jump.hidden = true;
    }, { passive: true });
    viewers.set(pre, { refresh: () => {
      tally();
      if (!follow || follow.getAttribute("aria-pressed") === "true") pre.scrollTop = pre.scrollHeight;
    } });
    jump.addEventListener("click", () => { pre.scrollTop = pre.scrollHeight; follow?.setAttribute("aria-pressed", true); jump.hidden = true; });
    follow?.addEventListener("click", () => {
      const on = follow.getAttribute("aria-pressed") !== "true";
      follow.setAttribute("aria-pressed", on);
      if (on) { pre.scrollTop = pre.scrollHeight; jump.hidden = true; }
    });
    wrap.addEventListener("click", () => wrap.setAttribute("aria-pressed", !pre.classList.toggle("nowrap")));
    filter.addEventListener("input", () => { for (const ln of lines()) show(ln); tally(); });
    filter.addEventListener("keydown", (e) => { if (e.key === "Escape") { filter.value = ""; filter.dispatchEvent(new Event("input")); } });
    const lineText = (l) => full.get(l) ?? [...l.children].map((c) => c.textContent).join("  ");
    const text = () => [...lines()].filter((l) => !l.hidden).map(lineText).join("\n");
    copy.addEventListener("click", () => navigator.clipboard?.writeText(text()).then(() => {
      copy.textContent = "Copied"; setTimeout(() => (copy.textContent = "Copy"), 1200);
    }));
    save.addEventListener("click", () => {
      const a = Object.assign(document.createElement("a"), {
        href: URL.createObjectURL(new Blob([text() + "\n"], { type: "text/plain" })),
        download: (pre.dataset.log || pre.dataset.title || "logs").replace(/[^a-z0-9_-]+/gi, "-").toLowerCase() + ".txt",
      });
      a.click();
      setTimeout(() => URL.revokeObjectURL(a.href), 1000);
    });
  }

  // The server split what was there already: those build lines stay; later ones route.
  for (const pre of document.querySelectorAll("pre.log[data-split-to]")) {
    if (pre.dataset.splitDone === "1") for (const ln of pre.querySelectorAll(".ln")) kept.add(ln);
    else route(pre);
  }

  // Charts: a crosshair snaps to the nearest point, with a dot on the line and a tooltip
  // (value first, then time). Arrow keys step through points when a chart has focus.
  for (const plot of document.querySelectorAll(".plot[data-ys]")) {
    const ys = plot.dataset.ys.split(",").map((y) => y === "-" ? NaN : Number(y)), tips = JSON.parse(plot.dataset.tips), n = ys.length;
    const el = (tag, cls) => Object.assign(document.createElement(tag), { className: cls });
    const cross = el("span", "cross"), dot = el("span", "hdot"), tip = el("div", "tip"), value = el("strong", ""), at = el("span", "");
    tip.append(value, at);
    plot.append(cross, dot, tip);
    let i = -1;
    const show = (to) => {
      i = Math.max(0, Math.min(n - 1, to));
      const x = i * 100 / (n - 1);
      cross.style.left = dot.style.left = tip.style.left = x + "%";
      dot.style.top = ys[i] + "%";
      dot.hidden = Number.isNaN(ys[i]);
      value.textContent = tips[i][1];
      at.textContent = tips[i][0];
      plot.classList.add("hover");
      const w = plot.clientWidth, half = tip.offsetWidth / 2, px = x / 100 * w;
      tip.classList.toggle("l", px < half);
      tip.classList.toggle("r", px > w - half);
    };
    const hide = () => { plot.classList.remove("hover"); i = -1; };
    plot.addEventListener("pointermove", (e) => {
      const r = plot.getBoundingClientRect();
      show(Math.round((e.clientX - r.left) / r.width * (n - 1)));
    });
    plot.addEventListener("pointerleave", hide);
    plot.addEventListener("focus", () => show(n - 1));
    plot.addEventListener("blur", hide);
    plot.addEventListener("keydown", (e) => {
      if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
      e.preventDefault();
      show((i < 0 ? n - 1 : i) + (e.key === "ArrowLeft" ? -1 : 1));
    });
  }

  // Add-variables modals: add and remove rows; pasting a .env (KEY=value lines) into a
  // name field, or several such lines into a value field, fills a row per variable, like
  // Vercel. Quoted values may span lines; "export " and comments are skipped.
  const dotenv = (text) => {
    const out = [], lines = text.replace(/\r\n?/g, "\n").split("\n");
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i].trim();
      if (!line || line.startsWith("#")) continue;
      const m = line.replace(/^export\s+/, "").match(/^([A-Za-z_][A-Za-z0-9_.-]*)\s*=\s*(.*)$/);
      if (!m) return null; // not a .env: paste it as is
      let value = m[2];
      const q = value[0];
      if ((q === '"' || q === "'") && !(value.length > 1 && value.endsWith(q))) {
        while (++i < lines.length) { // a quoted value over several lines
          value += "\n" + lines[i];
          if (lines[i].trimEnd().endsWith(q)) break;
        }
        value = value.trimEnd();
      }
      if ((q === '"' || q === "'") && value.length > 1 && value.endsWith(q)) {
        value = value.slice(1, -1);
        if (q === '"') value = value.replace(/\\n/g, "\n").replace(/\\"/g, '"');
      } else value = value.replace(/\s+#.*$/, ""); // an inline comment
      out.push([m[1], value]);
    }
    return out.length ? out : null;
  };
  for (const rows of document.querySelectorAll("[data-kv-rows]")) {
    const proto = rows.querySelector(".kv-row").cloneNode(true);
    const blank = () => { const r = proto.cloneNode(true); for (const i of r.querySelectorAll("input, textarea")) i.value = ""; return r; };
    const add = (after) => { const r = blank(); after ? after.after(r) : rows.append(r); return r; };
    rows.closest("form").querySelector("[data-kv-add]")?.addEventListener("click", () => add().querySelector("input").focus());
    // Enter in a value saves, like an input; Shift+Enter adds a line.
    rows.addEventListener("keydown", (e) => { if (e.key === "Enter" && !e.shiftKey && e.target.matches("textarea")) { e.preventDefault(); e.target.form.requestSubmit(); } });
    rows.addEventListener("click", (e) => {
      const b = e.target.closest("[data-kv-remove]");
      if (b && rows.querySelectorAll(".kv-row").length > 1) b.closest(".kv-row").remove();
    });
    rows.addEventListener("paste", (e) => {
      const input = e.target.closest("input, textarea");
      if (!input) return;
      const text = e.clipboardData?.getData("text") || "";
      const isValue = input.name === "value";
      if (isValue ? text.trim().split(/\r?\n/).filter((l) => l.trim() && !l.trim().startsWith("#")).length < 2 : !text.includes("=")) return;
      const pairs = dotenv(text);
      if (!pairs) return;
      e.preventDefault();
      let row = input.closest(".kv-row");
      for (const [i, [k, v]] of pairs.entries()) {
        if (i > 0) { // the next empty row, or a new one
          let next = row.nextElementSibling;
          while (next && next.querySelector("[name=key]").value) next = next.nextElementSibling;
          row = next || add();
        }
        row.querySelector("[name=key]").value = k;
        row.querySelector("[name=value]").value = v;
        row.classList.remove("flash-in"); void row.offsetWidth; row.classList.add("flash-in");
      }
      row.querySelector("[name=value]").focus();
    });
    rows.closest("dialog")?.addEventListener("close", () => { // start fresh next time
      for (const r of [...rows.querySelectorAll(".kv-row")].slice(1)) r.remove();
      for (const i of rows.querySelectorAll("input, textarea")) i.value = "";
    });
  }

  // Switches remembered per browser: <input data-remember="key">.
  for (const input of document.querySelectorAll("input[data-remember]")) {
    const key = "tarmac:" + input.dataset.remember;
    try { input.checked = localStorage.getItem(key) === "1"; } catch {}
    input.addEventListener("change", () => { try { localStorage.setItem(key, input.checked ? "1" : "0"); } catch {} });
  }

  // Grid or list: [data-views=key] buttons switch [data-view-target=key], remembered per browser.
  for (const seg of document.querySelectorAll("[data-views]")) {
    const key = seg.dataset.views, target = document.querySelector('[data-view-target="' + key + '"]');
    if (!target) continue;
    const buttons = seg.querySelectorAll("[data-view]");
    const set = (view) => {
      target.classList.toggle("list", view === "list");
      for (const b of buttons) b.setAttribute("aria-pressed", b.dataset.view === view);
      try { localStorage.setItem("tarmac:" + key + "-view", view); } catch {}
    };
    let saved = "grid";
    try { saved = localStorage.getItem("tarmac:" + key + "-view") || "grid"; } catch {}
    set(saved);
    for (const b of buttons) b.addEventListener("click", () => set(b.dataset.view));
  }

})();
