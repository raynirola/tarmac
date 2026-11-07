for (const el of document.querySelectorAll("pre.log:not([data-order=newest])")) el.scrollTop = el.scrollHeight;
const openTarget = () => {
  const t = location.hash && document.getElementById(location.hash.slice(1));
  if (t && t.tagName === "DETAILS") t.open = true;
  if (t && t.tagName === "DIALOG" && !t.open) t.showModal();
};
// Inline titles: Enter or leaving the field saves a change; Escape undoes it.
for (const t of document.querySelectorAll("form.title-edit input.title")) {
  t.addEventListener("keydown", (e) => { if (e.key === "Escape") { t.value = t.defaultValue; t.blur(); } });
  t.addEventListener("blur", () => { if (t.value.trim() && t.value !== t.defaultValue) t.form.requestSubmit(); else t.value = t.defaultValue; });
}
// Buttons that open a modal (data-modal="its id", data-key fills its key) and close it (data-close).
document.addEventListener("click", (e) => {
  const open = e.target.closest("[data-modal]"), close = e.target.closest("[data-close]");
  if (open) {
    const d = document.getElementById(open.dataset.modal);
    if (d && open.dataset.key) {
      d.querySelector("[name=key]").value = open.dataset.key;
      for (const el of d.querySelectorAll("[data-key-label]")) el.textContent = open.dataset.key;
      const v = d.querySelector("[name=value]"), sec = d.querySelector("input[type=checkbox][name=secret]");
      if (v) { v.value = open.dataset.value || ""; v.required = !("value" in open.dataset); }
      if (sec) sec.checked = open.dataset.secret === "1";
    }
    open.closest("details.menu")?.removeAttribute("open");
    d?.showModal();
  }
  if (close) close.closest("dialog")?.close();
});
// Copy buttons (data-copy="text") and list filters (data-filter="#list": hides rows that don't match).
document.addEventListener("click", (e) => {
  const b = e.target.closest("[data-copy]");
  if (!b) return;
  navigator.clipboard?.writeText(b.dataset.copy).then(() => {
    if (b.classList.contains("icon-btn")) { // the copy icon turns into a check, then back
      clearTimeout(b._done); b.classList.add("done"); b.setAttribute("aria-label", "Copied");
      b._done = setTimeout(() => { b.classList.remove("done"); b.setAttribute("aria-label", "Copy value"); }, 1500);
      return;
    }
    const was = b.textContent; b.textContent = "Copied"; setTimeout(() => (b.textContent = was), 1200);
  });
});
// Masked values: the eye shows and hides the value; copying never needs it shown.
document.addEventListener("click", (e) => {
  const b = e.target.closest("[data-reveal]");
  if (!b) return;
  const box = b.closest(".mval"), shown = box.classList.toggle("shown");
  box.querySelector("[data-mask]").hidden = shown;
  box.querySelector("[data-real]").hidden = !shown;
  b.setAttribute("aria-label", shown ? "Hide value" : "Show value"); b.title = shown ? "Hide" : "Show";
});
for (const input of document.querySelectorAll("[data-filter]")) input.addEventListener("input", () => {
  const q = input.value.trim().toLowerCase();
  for (const row of document.querySelector(input.dataset.filter).children) row.hidden = q !== "" && !row.textContent.toLowerCase().includes(q);
});
// The terminal: xterm.js (loaded when first opened) on the service's /terminal WebSocket.
const termBox = document.querySelector("[data-terminal]");
if (termBox) {
  const openBtn = document.querySelector("[data-term-open]"), fullBtn = document.querySelector("[data-term-full]");
  const load = (tag, attrs) => new Promise((ok, fail) => { const el = Object.assign(document.createElement(tag), attrs); el.onload = ok; el.onerror = fail; document.head.append(el); });
  let term, fit, ws;
  const connect = () => {
    ws = new WebSocket((location.protocol === "https:" ? "wss://" : "ws://") + location.host + termBox.dataset.terminal);
    ws.binaryType = "arraybuffer";
    const size = () => ws.readyState === 1 && ws.send(JSON.stringify({ cols: term.cols, rows: term.rows }));
    ws.onopen = () => { fit.fit(); size(); term.focus(); openBtn.textContent = "Reconnect"; };
    ws.onmessage = (e) => term.write(new Uint8Array(e.data));
    ws.onclose = (e) => term.write("\r\n\x1b[90m[" + (e.reason || "disconnected") + "]\x1b[0m\r\n");
    term.onResize(size);
  };
  openBtn.addEventListener("click", async () => {
    if (!term) {
      openBtn.disabled = true;
      await load("link", { rel: "stylesheet", href: "https://cdn.jsdelivr.net/npm/@xterm/xterm@5.5.0/css/xterm.css" });
      await load("script", { src: "https://cdn.jsdelivr.net/npm/@xterm/xterm@5.5.0/lib/xterm.js" });
      await load("script", { src: "https://cdn.jsdelivr.net/npm/@xterm/addon-fit@0.10.0/lib/addon-fit.js" });
      openBtn.disabled = false;
      termBox.hidden = false; fullBtn.hidden = false;
      term = new Terminal({ cursorBlink: true, fontSize: 13, fontFamily: "ui-monospace, SFMono-Regular, Menlo, monospace", theme: { background: "#0b0b0f" } });
      fit = new FitAddon.FitAddon();
      term.loadAddon(fit);
      term.open(termBox);
      term.onData((d) => ws && ws.readyState === 1 && ws.send(new TextEncoder().encode(d)));
      addEventListener("resize", () => fit.fit());
    } else if (ws) ws.close();
    connect();
  });
  fullBtn.addEventListener("click", () => {
    const full = termBox.classList.toggle("full");
    document.body.classList.toggle("term-full", full);
    fullBtn.textContent = full ? "Exit full screen" : "Full screen";
    fit.fit(); term.focus();
  });
}
// Menus float above the page (cards would clip them), and close on scroll.
for (const m of document.querySelectorAll("details.menu")) m.addEventListener("toggle", () => {
  if (!m.open) return;
  const body = m.querySelector(".menu-body"), r = m.querySelector("summary").getBoundingClientRect();
  Object.assign(body.style, { position: "fixed", left: "auto", right: (innerWidth - r.right) + "px", top: (r.bottom + 6) + "px" });
  const h = body.getBoundingClientRect().height;
  if (r.bottom + 6 + h > innerHeight) body.style.top = Math.max(6, r.top - 6 - h) + "px";
});
document.addEventListener("scroll", () => { for (const m of document.querySelectorAll("details.menu[open]")) m.open = false; }, { capture: true, passive: true });
// Tabs: one section at a time. A #fragment names a tab (data-tab, so the browser does not jump to it) or something inside one; the last tab is remembered per page.
const bar = document.querySelector(".tabbar"), tabs = [...document.querySelectorAll("section.tab")];
if (bar && tabs.length) {
  const key = "tab:" + location.pathname;
  const show = (id) => {
    const target = id && document.getElementById(id); // something inside a tab, e.g. #variables
    let tab = target ? target.closest("section.tab") : tabs.find((t) => t.dataset.tab === id);
    if (!tab) { let saved = null; try { saved = sessionStorage.getItem(key); } catch {} tab = tabs.find((t) => t.dataset.tab === saved) || tabs[0]; }
    for (const t of tabs) t.hidden = t !== tab;
    for (const a of bar.querySelectorAll("a[href^='#']")) a.classList.toggle("on", a.getAttribute("href") === "#" + tab.dataset.tab);
    for (const el of tab.querySelectorAll("pre.log:not([data-order=newest])")) el.scrollTop = el.scrollHeight;
    try { sessionStorage.setItem(key, tab.dataset.tab); } catch {}
    if (target && tab && target.tagName !== "DIALOG") target.scrollIntoView();
  };
  bar.addEventListener("click", (e) => {
    const a = e.target.closest("a");
    if (!a || !a.getAttribute("href").startsWith("#")) return; // a link to another page
    e.preventDefault();
    history.replaceState(null, "", a.getAttribute("href"));
    show(a.getAttribute("href").slice(1));
  });
  addEventListener("hashchange", () => show(location.hash.slice(1)));
  show(location.hash.slice(1));
}
for (const d of document.querySelectorAll("dialog[data-autoshow]")) { // e.g. a key's value
  d.showModal();
  d.addEventListener("close", () => { const u = new URL(location.href); u.searchParams.delete("key"); history.replaceState(null, "", u); });
}
for (const d of document.querySelectorAll("dialog.modal")) {
  d.addEventListener("close", () => { if (location.hash === "#" + d.id) history.replaceState(null, "", location.pathname + location.search); });
  d.addEventListener("click", (e) => { if (e.target === d) d.close(); }); // the backdrop
}
openTarget(); addEventListener("hashchange", openTarget);
document.addEventListener("click", (e) => { for (const m of document.querySelectorAll("details.menu[open]")) if (!m.contains(e.target)) m.open = false; });
// Toasts: a message from the form that led here slides in, and leaves after a while (errors stay until dismissed).
for (const t of document.querySelectorAll(".toast")) {
  const bye = () => { t.classList.add("out"); setTimeout(() => t.remove(), 300); };
  t.querySelector(".toast-x")?.addEventListener("click", bye);
  if (!t.classList.contains("bad")) setTimeout(bye, 5000);
}
// Search (⌘K or /): jump to a project, an environment, or a page. Projects come from the API on first open.
const palette = document.getElementById("palette");
if (palette) {
  const input = palette.querySelector("input"), list = palette.querySelector(".palette-list");
  let items = [{ t: "Projects", k: "Overview", href: "/" }, { t: "Workspace settings", k: "Page", href: "/workspace" }, { t: "Account settings", k: "Page", href: "/account" }];
  let loaded = false, sel = 0;
  const draw = () => {
    const q = input.value.trim().toLowerCase();
    const hits = items.filter((i) => !q || (i.t + " " + i.k).toLowerCase().includes(q)).slice(0, 40);
    sel = Math.min(sel, Math.max(0, hits.length - 1));
    list.replaceChildren(...hits.map((i, n) => {
      const li = document.createElement("li"), a = Object.assign(document.createElement("a"), { href: i.href });
      a.setAttribute("role", "option"); a.setAttribute("aria-selected", n === sel);
      a.append(i.t, Object.assign(document.createElement("span"), { className: "k", textContent: i.k }));
      li.append(a); return li;
    }));
    if (!hits.length) list.innerHTML = '<li class="none">Nothing matches.</li>';
  };
  const open = async () => {
    if (palette.open) return;
    input.value = ""; sel = 0; draw(); palette.showModal(); input.focus();
    if (loaded) return;
    loaded = true;
    try {
      const projects = await (await fetch("/v1/projects", { headers: { Accept: "application/json" } })).json();
      for (const p of projects || []) {
        items.push({ t: p.name, k: "Project", href: "/p/" + p.name });
        for (const e of p.environments || []) items.push({ t: p.name + " / " + e.name, k: "Environment", href: "/p/" + p.name + "/" + e.name });
      }
      draw();
    } catch {}
  };
  document.querySelector("[data-palette]")?.addEventListener("click", open);
  addEventListener("keydown", (e) => {
    const typing = /^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement?.tagName) || document.activeElement?.isContentEditable;
    if ((e.key === "k" && (e.metaKey || e.ctrlKey)) || (e.key === "/" && !typing)) { e.preventDefault(); open(); }
  });
  input.addEventListener("input", () => { sel = 0; draw(); });
  input.addEventListener("keydown", (e) => {
    const n = list.querySelectorAll("a").length;
    if (e.key === "ArrowDown" || e.key === "ArrowUp") { e.preventDefault(); sel = (sel + (e.key === "ArrowDown" ? 1 : n - 1)) % Math.max(n, 1); draw(); }
    if (e.key === "Enter") { const a = list.querySelectorAll("a")[sel]; if (a) location.href = a.href; }
  });
  palette.addEventListener("click", (e) => { if (e.target === palette) palette.close(); });
}
