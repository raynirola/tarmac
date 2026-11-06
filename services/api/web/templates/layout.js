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
  navigator.clipboard?.writeText(b.dataset.copy).then(() => { const was = b.textContent; b.textContent = "Copied"; setTimeout(() => (b.textContent = was), 1200); });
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
    for (const a of bar.querySelectorAll("a")) a.classList.toggle("on", a.getAttribute("href") === "#" + tab.dataset.tab);
    for (const el of tab.querySelectorAll("pre.log:not([data-order=newest])")) el.scrollTop = el.scrollHeight;
    try { sessionStorage.setItem(key, tab.dataset.tab); } catch {}
    if (target && tab && target.tagName !== "DIALOG") target.scrollIntoView();
  };
  bar.addEventListener("click", (e) => {
    const a = e.target.closest("a");
    if (!a) return;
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