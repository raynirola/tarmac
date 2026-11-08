//! Acme Analytics ingest: the collector.
//!
//! Sites embed /t.js, which beacons pageviews to POST /e (or GET /p.gif without JS).
//! Each event is appended to a capped Redis stream (`an:events`, rolled up into MongoDB by
//! analytics-rollup) and bumps live counters the dashboard reads directly:
//!   an:pv:{site}:{minute}   pageviews per minute (2h TTL)
//!   an:active:{site}        sorted set of visitor hashes seen in the last 5 minutes (10 min TTL)
//!   an:uv:{site}:{hour}     HyperLogLog of visitor hashes per hour (3 day TTL)
//!   an:sites                set of site ids seen
//! Visitors are identified by sha256(daily salt + site + IP + user agent), truncated. Raw IPs
//! and user agents are never stored, and the salt rotates daily so hashes can't be linked
//! across days.

use std::{
    net::SocketAddr,
    sync::Arc,
    time::{Duration, SystemTime, UNIX_EPOCH},
};

use axum::{
    body::Bytes,
    extract::{ConnectInfo, DefaultBodyLimit, Path, Query, State},
    http::{header, HeaderMap, HeaderValue, StatusCode},
    response::{Html, IntoResponse, Response},
    routing::get,
    Json, Router,
};
use redis::aio::ConnectionManager;
use serde::Deserialize;
use serde_json::json;
use sha2::{Digest, Sha256};
use tokio::sync::Mutex;

const STREAM: &str = "an:events";
const DEMO_SITE: &str = "acme-shop";
const ACTIVE_WINDOW_MS: u64 = 5 * 60 * 1000;

#[derive(Clone)]
struct AppState {
    redis: ConnectionManager,
    maxlen: usize,
    salt: Arc<Mutex<(u64, String)>>,
}

#[tokio::main]
async fn main() {
    let port: u16 = std::env::var("PORT").ok().and_then(|p| p.parse().ok()).unwrap_or(8080);
    let redis_url = std::env::var("REDIS_URL").unwrap_or_else(|_| "redis://127.0.0.1:6379".into());
    let maxlen: usize = std::env::var("STREAM_MAXLEN")
        .ok()
        .and_then(|v| v.parse().ok())
        .unwrap_or(100_000);

    let redis = connect_redis(&redis_url).await;
    let state = AppState { redis, maxlen, salt: Arc::new(Mutex::new((0, String::new()))) };

    let app = Router::new()
        .route("/", get(index))
        .route("/demo", get(demo_home))
        .route("/demo/{*page}", get(demo_page))
        .route("/t.js", get(tracker_js))
        .route("/e", axum::routing::post(collect).options(preflight))
        .route("/p.gif", get(pixel).options(preflight))
        .route("/healthz", get(healthz))
        .layer(DefaultBodyLimit::max(8 * 1024))
        .with_state(state);

    let listener = tokio::net::TcpListener::bind(("0.0.0.0", port)).await.expect("bind");
    println!("ingest listening on 0.0.0.0:{port} (stream {STREAM}, MAXLEN ~{maxlen})");
    axum::serve(listener, app.into_make_service_with_connect_info::<SocketAddr>())
        .with_graceful_shutdown(async {
            let _ = tokio::signal::ctrl_c().await;
        })
        .await
        .expect("serve");
}

/// Retry for ~90s: the Redis engine may still be waking when we start.
async fn connect_redis(url: &str) -> ConnectionManager {
    let client = redis::Client::open(url).expect("REDIS_URL is not a valid redis:// URL");
    let deadline = std::time::Instant::now() + Duration::from_secs(90);
    loop {
        // One plain attempt first (ConnectionManager::new retries with its own long backoff).
        let probe = async {
            let mut c = client.get_multiplexed_async_connection().await?;
            redis::cmd("PING").query_async::<String>(&mut c).await
        };
        match tokio::time::timeout(Duration::from_secs(5), probe).await {
            Ok(Ok(_)) => match ConnectionManager::new(client.clone()).await {
                Ok(cm) => {
                    println!("connected to redis");
                    return cm;
                }
                Err(e) => eprintln!("redis not ready: {e}"),
            },
            Ok(Err(e)) => eprintln!("redis not ready: {e}"),
            Err(_) => eprintln!("redis not ready: timed out"),
        }
        if std::time::Instant::now() > deadline {
            eprintln!("giving up on redis after 90s");
            std::process::exit(1);
        }
        tokio::time::sleep(Duration::from_secs(2)).await;
    }
}

// ---------- collection ----------

#[derive(Deserialize, Default)]
struct EventIn {
    site: Option<String>,
    path: Option<String>,
    #[serde(default, alias = "ref")]
    referrer: Option<String>,
    #[serde(default, alias = "name")]
    event: Option<String>,
}

struct Event {
    site: String,
    path: String,
    referrer: String,
    event: String, // "pageview" or a custom name
}

fn now_ms() -> u64 {
    SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_millis() as u64
}

fn clean_site(s: &str) -> Option<String> {
    let s = s.trim().to_ascii_lowercase();
    let ok = !s.is_empty()
        && s.len() <= 64
        && s.chars().all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '.' || c == '_');
    ok.then_some(s)
}

fn clean_path(p: &str) -> String {
    // Path only: drop query strings and fragments (they often carry personal data).
    let p = p.split(['?', '#']).next().unwrap_or("").trim();
    let p: String = p.chars().filter(|c| !c.is_control()).take(300).collect();
    if p.starts_with('/') { p } else { format!("/{p}") }
}

/// Keep only the referrer's host ("news.ycombinator.com"), never the full URL.
fn clean_referrer(r: &str) -> String {
    let r = r.trim();
    let r = r.split_once("://").map(|(_, rest)| rest).unwrap_or(r);
    let host = r.split(['/', '?', '#']).next().unwrap_or("");
    let host = host.rsplit('@').next().unwrap_or("").to_ascii_lowercase();
    let host = host.strip_prefix("www.").unwrap_or(&host).to_string();
    if host.len() > 100
        || !host.chars().all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '.' || c == ':')
    {
        return String::new();
    }
    host
}

fn clean_event(e: Option<&str>) -> Option<String> {
    match e.map(str::trim) {
        None | Some("") => Some("pageview".into()),
        Some(e) => {
            let e: String = e
                .chars()
                .map(|c| if c.is_ascii_alphanumeric() || c == '-' || c == '_' || c == '.' { c } else { '_' })
                .take(48)
                .collect();
            Some(e.to_ascii_lowercase())
        }
    }
}

fn validate(input: EventIn) -> Result<Event, &'static str> {
    let site = input.site.as_deref().and_then(clean_site).ok_or("site is required: 1-64 chars of a-z 0-9 . - _")?;
    let path = clean_path(input.path.as_deref().unwrap_or("/"));
    let referrer = clean_referrer(input.referrer.as_deref().unwrap_or(""));
    let event = clean_event(input.event.as_deref()).ok_or("bad event name")?;
    Ok(Event { site, path, referrer, event })
}

fn client_ip(headers: &HeaderMap, peer: SocketAddr) -> String {
    headers
        .get("x-forwarded-for")
        .and_then(|v| v.to_str().ok())
        .and_then(|v| v.split(',').next())
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| peer.ip().to_string())
}

fn is_bot(ua: &str) -> bool {
    let ua = ua.to_ascii_lowercase();
    ["bot", "crawler", "spider", "headless", "lighthouse", "preview"].iter().any(|b| ua.contains(b))
}

fn random_hex() -> String {
    use std::io::Read;
    let mut buf = [0u8; 16];
    if std::fs::File::open("/dev/urandom").and_then(|mut f| f.read_exact(&mut buf)).is_err() {
        let n = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        buf = n.to_le_bytes();
    }
    buf.iter().map(|b| format!("{b:02x}")).collect()
}

/// The daily salt lives in Redis so every ingest replica hashes the same way; it expires
/// after two days and is never derivable from the date.
async fn daily_salt(st: &AppState) -> redis::RedisResult<String> {
    let day = now_ms() / 86_400_000;
    {
        let cached = st.salt.lock().await;
        if cached.0 == day {
            return Ok(cached.1.clone());
        }
    }
    let key = format!("an:salt:{day}");
    let mut conn = st.redis.clone();
    let _: Option<String> = redis::cmd("SET")
        .arg(&key).arg(random_hex()).arg("NX").arg("EX").arg(172_800)
        .query_async(&mut conn)
        .await?;
    let salt: String = redis::cmd("GET").arg(&key).query_async(&mut conn).await?;
    *st.salt.lock().await = (day, salt.clone());
    Ok(salt)
}

async fn record(st: &AppState, ev: Event, ip: &str, ua: &str) -> redis::RedisResult<()> {
    let salt = daily_salt(st).await?;
    let mut h = Sha256::new();
    for part in [salt.as_str(), ev.site.as_str(), ip, ua] {
        h.update(part.as_bytes());
        h.update([0u8]);
    }
    let vid: String = h.finalize()[..8].iter().map(|b| format!("{b:02x}")).collect();

    let ts = now_ms();
    let minute = ts / 60_000;
    let hour = ts / 3_600_000;
    let active = format!("an:active:{}", ev.site);
    let uv = format!("an:uv:{}:{hour}", ev.site);

    let mut p = redis::pipe();
    p.cmd("XADD").arg(STREAM).arg("MAXLEN").arg("~").arg(st.maxlen).arg("*")
        .arg("ts").arg(ts)
        .arg("site").arg(&ev.site)
        .arg("path").arg(&ev.path)
        .arg("ref").arg(&ev.referrer)
        .arg("event").arg(&ev.event)
        .arg("vid").arg(&vid)
        .ignore();
    p.cmd("SADD").arg("an:sites").arg(&ev.site).ignore();
    if ev.event == "pageview" {
        let pv = format!("an:pv:{}:{minute}", ev.site);
        p.cmd("INCR").arg(&pv).ignore();
        p.cmd("EXPIRE").arg(&pv).arg(7200).ignore();
    }
    p.cmd("ZADD").arg(&active).arg(ts).arg(&vid).ignore();
    p.cmd("ZREMRANGEBYSCORE").arg(&active).arg(0).arg(ts.saturating_sub(ACTIVE_WINDOW_MS)).ignore();
    p.cmd("EXPIRE").arg(&active).arg(600).ignore();
    p.cmd("PFADD").arg(&uv).arg(&vid).ignore();
    p.cmd("EXPIRE").arg(&uv).arg(3 * 86_400).ignore();
    let mut conn = st.redis.clone();
    p.query_async::<()>(&mut conn).await
}

fn cors(mut resp: Response) -> Response {
    let h = resp.headers_mut();
    h.insert(header::ACCESS_CONTROL_ALLOW_ORIGIN, HeaderValue::from_static("*"));
    h.insert(header::ACCESS_CONTROL_ALLOW_METHODS, HeaderValue::from_static("GET, POST, OPTIONS"));
    h.insert(header::ACCESS_CONTROL_ALLOW_HEADERS, HeaderValue::from_static("Content-Type"));
    h.insert(header::ACCESS_CONTROL_MAX_AGE, HeaderValue::from_static("86400"));
    resp
}

async fn preflight() -> Response {
    cors(StatusCode::NO_CONTENT.into_response())
}

async fn ingest(st: &AppState, headers: &HeaderMap, peer: SocketAddr, input: EventIn) -> Response {
    let ev = match validate(input) {
        Ok(ev) => ev,
        Err(msg) => return (StatusCode::BAD_REQUEST, Json(json!({"error": msg}))).into_response(),
    };
    let ua = headers.get(header::USER_AGENT).and_then(|v| v.to_str().ok()).unwrap_or("");
    if is_bot(ua) {
        return StatusCode::ACCEPTED.into_response();
    }
    let ip = client_ip(headers, peer);
    match record(st, ev, &ip, ua).await {
        Ok(()) => StatusCode::ACCEPTED.into_response(),
        Err(e) => {
            eprintln!("redis write failed: {e}");
            (StatusCode::SERVICE_UNAVAILABLE, Json(json!({"error": "storage unavailable"}))).into_response()
        }
    }
}

/// POST /e. sendBeacon sends text/plain, so the body is parsed as JSON whatever the content type.
async fn collect(
    State(st): State<AppState>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    let resp = match serde_json::from_slice::<EventIn>(&body) {
        Ok(input) => ingest(&st, &headers, peer, input).await,
        Err(_) => (
            StatusCode::BAD_REQUEST,
            Json(json!({"error": "body must be JSON: {\"site\":\"...\",\"path\":\"/...\",\"referrer\":\"...\",\"event\":\"optional\"}"})),
        )
            .into_response(),
    };
    cors(resp)
}

const GIF: &[u8] = &[
    0x47, 0x49, 0x46, 0x38, 0x39, 0x61, 0x01, 0x00, 0x01, 0x00, 0x80, 0x00, 0x00, 0x00, 0x00, 0x00,
    0xff, 0xff, 0xff, 0x21, 0xf9, 0x04, 0x01, 0x00, 0x00, 0x00, 0x00, 0x2c, 0x00, 0x00, 0x00, 0x00,
    0x01, 0x00, 0x01, 0x00, 0x00, 0x02, 0x02, 0x44, 0x01, 0x00, 0x3b,
];

/// GET /p.gif?site=&path=&ref=&event= : the no-JS fallback. Always returns the pixel.
async fn pixel(
    State(st): State<AppState>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    Query(q): Query<EventIn>,
) -> Response {
    let status = ingest(&st, &headers, peer, q).await.status();
    let mut resp = (
        [(header::CONTENT_TYPE, "image/gif"), (header::CACHE_CONTROL, "no-store, max-age=0")],
        GIF,
    )
        .into_response();
    resp.headers_mut().insert("x-ingest-status", HeaderValue::from(status.as_u16()));
    cors(resp)
}

const TRACKER_JS: &str = r#"/* Acme Analytics: no cookies, no personal data. Embed with
   <script defer src="https://INGEST/t.js" data-site="your-site"></script>
   Custom events: acmeAnalytics.track("signup") */
(function () {
  var s = document.currentScript;
  if (!s) return;
  var site = s.getAttribute("data-site");
  if (!site) return;
  var endpoint = new URL(s.src, location.href).origin + "/e";
  function referrer() {
    var q = new URLSearchParams(location.search);
    var tagged = q.get("ref") || q.get("utm_source");
    if (tagged) return tagged;
    try {
      if (document.referrer) {
        var u = new URL(document.referrer);
        if (u.host !== location.host) return u.host;
      }
    } catch (e) {}
    return "";
  }
  function send(name) {
    var body = JSON.stringify({ site: site, path: location.pathname, referrer: name ? "" : referrer(), event: name || undefined });
    if (navigator.sendBeacon && navigator.sendBeacon(endpoint, body)) return;
    try { fetch(endpoint, { method: "POST", body: body, keepalive: true, mode: "no-cors" }); } catch (e) {}
  }
  window.acmeAnalytics = { track: send };
  send();
})();
"#;

async fn tracker_js() -> Response {
    cors(
        (
            [
                (header::CONTENT_TYPE, "application/javascript; charset=utf-8"),
                (header::CACHE_CONTROL, "public, max-age=300"),
            ],
            TRACKER_JS,
        )
            .into_response(),
    )
}

async fn healthz(State(st): State<AppState>) -> Response {
    let mut conn = st.redis.clone();
    let ping = tokio::time::timeout(Duration::from_secs(2), redis::cmd("PING").query_async::<String>(&mut conn)).await;
    let ok = matches!(ping, Ok(Ok(_)));
    let code = if ok { StatusCode::OK } else { StatusCode::SERVICE_UNAVAILABLE };
    (code, Json(json!({"ok": ok, "checks": {"redis": if ok { "ok" } else { "down" }}}))).into_response()
}

// ---------- pages ----------

fn esc(s: &str) -> String {
    s.replace('&', "&amp;").replace('<', "&lt;").replace('>', "&gt;").replace('"', "&quot;").replace('\'', "&#39;")
}

/// The public origin of this service, as the browser sees it (proxies set X-Forwarded-*).
fn origin(headers: &HeaderMap) -> String {
    let get = |k: &str| headers.get(k).and_then(|v| v.to_str().ok()).map(|s| s.split(',').next().unwrap_or("").trim().to_string());
    let host = get("x-forwarded-host").or_else(|| get("host")).unwrap_or_else(|| "localhost:8080".into());
    let proto = get("x-forwarded-proto").unwrap_or_else(|| "http".into());
    format!("{proto}://{host}")
}

const CSS: &str = r#"
*{box-sizing:border-box}body{margin:0;font:16px/1.55 system-ui,-apple-system,Segoe UI,Roboto,sans-serif;color:#0f172a;background:#f8fafc}
header{background:#2563eb;color:#fff}header .in{max-width:880px;margin:0 auto;padding:14px 20px;display:flex;align-items:center;gap:12px;flex-wrap:wrap}
header a{color:#fff;text-decoration:none}header .logo{font-weight:700;font-size:18px}header nav{margin-left:auto;display:flex;gap:16px;font-size:15px}
main{max-width:880px;margin:0 auto;padding:24px 20px 48px}h1{font-size:28px;margin:0 0 8px}h2{font-size:19px;margin:28px 0 10px}
.card{background:#fff;border:1px solid #e2e8f0;border-radius:12px;padding:18px 20px;margin:14px 0}
pre{background:#0f172a;color:#e2e8f0;padding:14px;border-radius:10px;overflow:auto;font-size:13.5px;white-space:pre-wrap;word-break:break-all}
code{font:13.5px ui-monospace,SFMono-Regular,Menlo,monospace}p code{background:#eff6ff;color:#1d4ed8;padding:1px 5px;border-radius:5px}
.stats{display:grid;grid-template-columns:repeat(auto-fit,minmax(160px,1fr));gap:12px}.stat b{display:block;font-size:26px;color:#2563eb}.stat span{color:#64748b;font-size:14px}
.btn{display:inline-block;background:#2563eb;color:#fff;border:0;border-radius:8px;padding:10px 16px;font:inherit;font-weight:600;text-decoration:none;cursor:pointer}
.btn.alt{background:#eff6ff;color:#1d4ed8}a{color:#2563eb}.muted{color:#64748b}ul.links{padding-left:20px}
.shop{display:grid;grid-template-columns:repeat(auto-fit,minmax(200px,1fr));gap:12px}.shop .card{margin:0}
.toast{background:#ecfdf5;border:1px solid #a7f3d0;color:#065f46;padding:10px 14px;border-radius:8px;display:none}
"#;

fn page(title: &str, body: &str) -> Html<String> {
    Html(format!(
        r#"<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{t}</title><style>{CSS}</style></head><body>
<header><div class="in"><a class="logo" href="/">&#9650; Acme Analytics</a><span style="opacity:.8">ingest</span>
<nav><a href="/">Collector</a><a href="/demo">Demo site</a></nav></div></header>
<main>{body}</main></body></html>"#,
        t = esc(title)
    ))
}

async fn index(State(st): State<AppState>, headers: HeaderMap) -> Html<String> {
    let o = origin(&headers);
    let mut conn = st.redis.clone();
    let mut p = redis::pipe();
    p.cmd("XLEN").arg(STREAM).cmd("SCARD").arg("an:sites");
    let (stats, err) = match p.query_async::<(u64, u64)>(&mut conn).await {
        Ok((pending, sites)) => (
            format!(
                r#"<div class="stats"><div class="card stat"><b>{pending}</b><span>events waiting for roll-up</span></div>
<div class="card stat"><b>{sites}</b><span>sites seen</span></div><div class="card stat"><b>~{}</b><span>stream cap (STREAM_MAXLEN)</span></div></div>"#,
                st.maxlen
            ),
            "",
        ),
        Err(_) => (String::new(), r#"<div class="card" style="border-color:#fecaca;color:#991b1b">Redis is unreachable right now; events can't be stored.</div>"#),
    };
    let snippet = esc(&format!(r#"<script defer src="{o}/t.js" data-site="your-site"></script>"#));
    let pixel = esc(&format!(r#"<img src="{o}/p.gif?site=your-site&path=/pricing" alt="" width="1" height="1">"#));
    let curl = esc(&format!(
        r#"curl -X POST {o}/e -d '{{"site":"your-site","path":"/pricing","referrer":"news.ycombinator.com"}}'"#
    ));
    page(
        "Acme Analytics collector",
        &format!(
            r#"<h1>Privacy-friendly analytics collector</h1>
<p class="muted">This service receives pageviews from websites. No cookies, no raw IP addresses: each visitor is counted
with a hash of IP + browser + a salt that rotates every day, so nobody can be followed across days or sites.
Events land in a Redis stream; the roll-up job aggregates them hourly into MongoDB for the dashboard.</p>
{err}{stats}
<h2>1. Add the snippet to your site</h2>
<p>Paste this before <code>&lt;/head&gt;</code> and set <code>data-site</code> to your site's name:</p>
<pre><code>{snippet}</code></pre>
<p class="muted">Custom events: <code>acmeAnalytics.track("signup")</code>. Campaign links: add <code>?ref=newsletter</code> to a URL to attribute visits.</p>
<h2>2. No JavaScript? Use the pixel</h2>
<pre><code>{pixel}</code></pre>
<h2>3. Or send events from your server</h2>
<pre><code>{curl}</code></pre>
<h2>Try it</h2>
<p>The demo shop embeds the snippet as site <code>{DEMO_SITE}</code>. Click around and watch the dashboard's "live now" panel.</p>
<p><a class="btn" href="/demo">Open the demo site</a></p>"#
        ),
    )
}

const PRODUCTS: &[(&str, &str, &str)] = &[
    ("rocket-skates", "Rocket Skates", "$189"),
    ("giant-magnet", "Giant Magnet", "$74"),
    ("anvil", "Anvil (classic)", "$45"),
    ("portable-hole", "Portable Hole", "$120"),
];

fn demo_shell(title: &str, path_note: &str, body: &str) -> Html<String> {
    let nav = r#"<p><a href="/demo">Home</a> &middot; <a href="/demo/products">Products</a> &middot; <a href="/demo/pricing">Pricing</a> &middot; <a href="/demo/blog/spring-launch">Blog</a> &middot; <a href="/demo/about">About</a></p>"#;
    let html = page(
        title,
        &format!(
            r#"<div class="card" style="background:#eff6ff;border-color:#bfdbfe;font-size:14px">Demo shop: every page here embeds the
tracking snippet as <code>{DEMO_SITE}</code>. This visit was sent as <code>{path}</code>.
Arrive from a "referrer": <a href="?ref=news.ycombinator.com">Hacker News</a> &middot; <a href="?ref=google.com">Google</a> &middot; <a href="?ref=newsletter">Newsletter</a></div>
{nav}{body}
<script defer src="/t.js" data-site="{DEMO_SITE}"></script>
<noscript><img src="/p.gif?site={DEMO_SITE}&amp;path={path_q}" alt="" width="1" height="1"></noscript>"#,
            path = esc(path_note),
            path_q = esc(path_note),
        ),
    );
    html
}

async fn demo_home() -> Html<String> {
    let mut cards = String::new();
    for (slug, name, price) in PRODUCTS {
        cards.push_str(&format!(
            r#"<div class="card"><b>{name}</b><p class="muted">{price}</p><a href="/demo/products/{slug}">View</a></div>"#
        ));
    }
    demo_shell(
        "Acme Shop",
        "/demo",
        &format!(r#"<h1>Acme Shop</h1><p class="muted">Quality gadgets for ambitious coyotes since 1949.</p><div class="shop">{cards}</div>"#),
    )
}

async fn demo_page(Path(page): Path<String>) -> Response {
    let path = format!("/demo/{page}");
    let body = match page.as_str() {
        "products" => {
            let mut s = String::from("<h1>All products</h1><ul class=\"links\">");
            for (slug, name, price) in PRODUCTS {
                s.push_str(&format!(r#"<li><a href="/demo/products/{slug}">{name}</a> <span class="muted">{price}</span></li>"#));
            }
            s + "</ul>"
        }
        "pricing" => "<h1>Pricing</h1><p>Free shipping on orders over $100. Anvils ship separately (they're heavy).</p>".into(),
        "about" => "<h1>About Acme</h1><p>A Corporation Making Everything since 1949.</p>".into(),
        "blog/spring-launch" => "<h1>Spring launch: Rocket Skates v2</h1><p class=\"muted\">Now with brakes.</p>".into(),
        p if p.starts_with("products/") => {
            let slug = &p["products/".len()..];
            match PRODUCTS.iter().find(|(s, _, _)| *s == slug) {
                Some((_, name, price)) => format!(
                    r#"<h1>{name}</h1><p class="muted">{price}</p>
<p><button class="btn" type="button" onclick="acmeAnalytics.track('add_to_cart');document.getElementById('t').style.display='block'">Add to cart</button></p>
<p id="t" class="toast">Added! An <code>add_to_cart</code> event was sent.</p>"#
                ),
                None => return (StatusCode::NOT_FOUND, demo_shell("Not found", &path, "<h1>Product not found</h1>")).into_response(),
            }
        }
        _ => return (StatusCode::NOT_FOUND, demo_shell("Not found", &path, "<h1>Page not found</h1><p>Even 404s get counted.</p>")).into_response(),
    };
    demo_shell("Acme Shop", &path, &body).into_response()
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn cleaning() {
        assert_eq!(clean_referrer("https://www.Google.com/search?q=x"), "google.com");
        assert_eq!(clean_referrer("news.ycombinator.com"), "news.ycombinator.com");
        assert_eq!(clean_referrer("<script>"), "");
        assert_eq!(clean_path("/a?b=c#d"), "/a");
        assert_eq!(clean_path("x"), "/x");
        assert_eq!(clean_site("Acme-Shop"), Some("acme-shop".into()));
        assert_eq!(clean_site("bad site"), None);
        assert_eq!(clean_event(Some("Sign Up")), Some("sign_up".into()));
    }
}
