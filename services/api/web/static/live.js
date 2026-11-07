"use strict";
(() => {
  const topics = (document.body.dataset.topics || "").split(/\s+/).filter(Boolean);
  if (!topics.length) return;
  const reloadSoon = (ms) => setTimeout(() => location.reload(), ms);
  const inProgress = document.body.dataset.live === "1";

  // How long to wait before trying again after a stream that didn't open, doubling each
  // time (kept across this tab's reloads) up to a cap, and forgotten once one opens.
  const backoffKey = "liveBackoff";
  const backoff = {
    next(first, cap) {
      let ms = 0;
      try { ms = Number(sessionStorage.getItem(backoffKey)) || 0; } catch (e) {}
      ms = ms ? Math.min(ms * 2, cap) : first;
      try { sessionStorage.setItem(backoffKey, String(ms)); } catch (e) {}
      return ms;
    },
    reset() { try { sessionStorage.removeItem(backoffKey); } catch (e) {} },
  };
  // No stream: a page whose work is in progress reloads now and then instead.
  const fallback = () => { if (inProgress) reloadSoon(backoff.next(2000, 60000)); };
  if (!("WebSocket" in window)) return fallback();
  const tooMany = 4429; // the user holds too many streams: wait, don't hammer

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

  let ws;
  const subscribeAll = () => topics.forEach((t) => ws.send(JSON.stringify({ subscribe: t, offset: offsetOf(t) })));
  const connect = () => {
    ws = new WebSocket((location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/v1/stream");
    let opened = false;
    ws.onopen = () => { opened = true; backoff.reset(); subscribeAll(); };
    ws.onclose = (ev) => {
      if (ev.code === tooMany) {
        // Try again later: a page in progress reloads, for what changed meanwhile.
        return setTimeout(inProgress ? () => location.reload() : connect, backoff.next(5000, 120000));
      }
      opened ? reloadSoon(3000) : fallback(); // e.g. the API restarted: come back fresh
    };
    ws.onmessage = onMessage;
  };

  const onMessage = (ev) => {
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
    } else if (d.kind === "op") { // a database's deployment
      const status = { running: "deploying", succeeded: "live", failed: "failed" }[d.op.status] || d.op.status;
      const known = document.querySelector('[data-op="' + d.op.id + '"]');
      each('[data-op="' + d.op.id + '"]', (el) => setBadge(el, status));
      if (!known && m.topic.startsWith("service:") && document.querySelector('[data-tab="deployments"]')) reloadSoon(300);
    }
  };
  connect();
})();
