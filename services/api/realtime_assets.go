package main

// The dashboard's live updates (realtime.go): a page lists the topics it shows in
// <body data-topics>, marks status badges with data-deployment / data-service / data-run,
// and log blocks with data-log (and data-offset, the bytes already rendered). Without
// WebSockets, pages that would change reload every few seconds instead (data-live).

import (
	"io"
	"net/http"
)

func handleLiveJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	io.WriteString(w, liveJS)
}

const liveJS = `"use strict";
(() => {
  const topics = (document.body.dataset.topics || "").split(/\s+/).filter(Boolean);
  if (!topics.length) return;
  const reloadSoon = (ms) => setTimeout(() => location.reload(), ms);
  const fallback = () => { if (document.body.dataset.live === "1") reloadSoon(2000); };
  if (!("WebSocket" in window)) return fallback();

  const logs = {};
  document.querySelectorAll("[data-log]").forEach((el) => { logs[el.dataset.log] = el; });
  const offsetOf = (t) => (logs[t] && logs[t].dataset.offset ? Number(logs[t].dataset.offset) : 0);
  const busy = ["queued", "building", "deploying", "provisioning", "running", "awaiting_approval"];
  const codeTypes = ["app", "worker", "cron"];
  const badgeClass =(s) => ({ succeeded: "live", completed: "live", running: "building" })[s] || s;
  const setBadge = (el, status) => {
    const was = el.textContent.trim();
    if (was === status) return;
    el.textContent = status;
    el.className = "badge " + badgeClass(status);
    // Something finished: reload once, for the actions and details that come with it.
    if (el.dataset.reload && busy.includes(was) && !busy.includes(status)) reloadSoon(700);
  };
  const each = (sel, fn) => document.querySelectorAll(sel).forEach(fn);

  const ws = new WebSocket((location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/v1/stream");
  let opened = false;
  const subscribeAll = () => topics.forEach((t) => ws.send(JSON.stringify({ subscribe: t, offset: offsetOf(t) })));
  ws.onopen = () => { opened = true; subscribeAll(); };
  ws.onclose = () => (opened ? reloadSoon(3000) : fallback()); // e.g. the API restarted: come back fresh

  ws.onmessage = (ev) => {
    const m = JSON.parse(ev.data);
    if (m.type === "lagged") return subscribeAll();
    if (m.type === "log") {
      const el = logs[m.topic];
      if (!el) return;
      if (!el.dataset.started && offsetOf(m.topic) === 0) el.textContent = ""; // the "waiting" placeholder
      el.dataset.started = "1";
      const atBottom = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
      el.append(m.text);
      if (m.offset != null) el.dataset.offset = m.offset + new Blob([m.text]).size;
      if (atBottom) el.scrollTop = el.scrollHeight;
      return;
    }
    if (m.type !== "state") return;
    const d = m.data;
    if (d.kind === "deployment") {
      const dep = d.deployment;
      const known = document.querySelector('[data-deployment="' + dep.id + '"]');
      each('[data-deployment="' + dep.id + '"]', (el) => setBadge(el, dep.status));
      each('[data-service="' + dep.service_id + '"]', (el) => setBadge(el, dep.status)); // an app's status is its latest deployment's
      // A new deployment of a service whose page lists them: show it.
      if (!known && m.topic.startsWith("service:") && document.querySelector("[data-deployment]")) reloadSoon(300);
    } else if (d.kind === "service") {
      if (codeTypes.includes(d.service.type)) return; // their status is their latest deployment's, above
      each('[data-service="' + d.service.id + '"]', (el) => setBadge(el, d.service.status));
    } else if (d.kind === "run") {
      each('[data-run="' + d.run.id + '"]', (el) => setBadge(el, d.run.status));
    }
  };
})();
`
