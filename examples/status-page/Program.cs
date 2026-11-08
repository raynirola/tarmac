// Globex status page: checks a list of URLs on a timer, keeps 24h of history (in memory and,
// when DATA_DIR is set, in a JSON file), and serves a public status page plus /api/status.
using System.Diagnostics;
using System.Net;
using System.Text;
using System.Text.Json;
using System.Text.Json.Serialization;

var port = Environment.GetEnvironmentVariable("PORT") is { Length: > 0 } p ? p : "8080";
var builder = WebApplication.CreateSlimBuilder(args);
builder.WebHost.UseUrls($"http://0.0.0.0:{port}");
builder.Logging.SetMinimumLevel(LogLevel.Information);
builder.Logging.AddFilter("Microsoft", LogLevel.Warning);
builder.Logging.AddFilter("System", LogLevel.Warning);

var config = MonitorConfig.FromEnvironment(port);
builder.Services.AddSingleton(config);
builder.Services.AddSingleton<Store>();
builder.Services.AddHostedService<Checker>();
builder.Services.AddHttpClient("checker", c =>
{
    c.Timeout = TimeSpan.FromSeconds(10);
    c.DefaultRequestHeaders.UserAgent.ParseAdd("GlobexStatus/1.0 (+uptime monitor)");
}).ConfigurePrimaryHttpMessageHandler(() => new SocketsHttpHandler
{
    AllowAutoRedirect = true,
    MaxAutomaticRedirections = 5,
    PooledConnectionLifetime = TimeSpan.FromMinutes(5),
});

var app = builder.Build();
var store = app.Services.GetRequiredService<Store>();

app.MapGet("/", (HttpContext ctx) => Results.Content(Html.Page(store, config), "text/html; charset=utf-8"));
app.MapGet("/api/status", () => Results.Json(store.Snapshot(config), Json.Options));
app.MapGet("/healthz", () =>
{
    // Healthy while the check loop is running; monitored sites being down doesn't make *us* unhealthy.
    var last = store.LastRound;
    var staleAfter = TimeSpan.FromSeconds(Math.Max(90, config.IntervalSeconds * 3));
    var loop = last is null ? "starting" : DateTimeOffset.UtcNow - last.Value < staleAfter ? "ok" : "stalled";
    var storage = store.PersistError is null ? (config.DataDir is null ? "memory" : "ok") : $"error: {store.PersistError}";
    var ok = loop != "stalled" && store.PersistError is null;
    return Results.Json(new Dictionary<string, object>
    {
        ["ok"] = ok,
        ["checks"] = new Dictionary<string, string> { ["checker"] = loop, ["storage"] = storage },
    }, Json.Options, statusCode: ok ? 200 : 503);
});
app.Run();

// ---------------------------------------------------------------------------------------------

record Target(string Name, string Url);

class MonitorConfig
{
    public required List<Target> Targets { get; init; }
    public required int IntervalSeconds { get; init; }
    public required bool SelfMonitor { get; init; }
    public string? DataDir { get; init; }

    public static MonitorConfig FromEnvironment(string port)
    {
        var raw = Environment.GetEnvironmentVariable("MONITOR_URLS") ?? "";
        var targets = new List<Target>();
        foreach (var part in raw.Split(new[] { ',', '\n' }, StringSplitOptions.RemoveEmptyEntries | StringSplitOptions.TrimEntries))
        {
            string name, url;
            var eq = part.IndexOf('=');
            var scheme = part.IndexOf("://", StringComparison.Ordinal);
            if (eq > 0 && (scheme < 0 || eq < scheme)) { name = part[..eq].Trim(); url = part[(eq + 1)..].Trim(); }
            else { url = part; name = ""; }
            if (!url.Contains("://")) url = "https://" + url;
            if (!Uri.TryCreate(url, UriKind.Absolute, out var uri) || (uri.Scheme != "http" && uri.Scheme != "https"))
            {
                Console.Error.WriteLine($"MONITOR_URLS: skipping invalid URL '{part}'");
                continue;
            }
            if (name.Length == 0) name = uri.Host;
            if (targets.Any(t => t.Name == name)) name = $"{name} ({targets.Count + 1})";
            targets.Add(new Target(name, uri.ToString()));
        }
        var self = targets.Count == 0;
        if (self) targets.Add(new Target("This status page", $"http://127.0.0.1:{port}/healthz"));

        var interval = int.TryParse(Environment.GetEnvironmentVariable("CHECK_SECONDS"), out var s) ? Math.Clamp(s, 5, 3600) : 30;
        var dataDir = Environment.GetEnvironmentVariable("DATA_DIR") is { Length: > 0 } d ? d : null;
        return new MonitorConfig { Targets = targets, IntervalSeconds = interval, SelfMonitor = self, DataDir = dataDir };
    }
}

class CheckResult
{
    public DateTimeOffset At { get; set; }
    public bool Ok { get; set; }
    public int Ms { get; set; }
    public int? Code { get; set; }
    public string? Error { get; set; }
}

class Incident
{
    public string Monitor { get; set; } = "";
    public DateTimeOffset Started { get; set; }
    public DateTimeOffset? Resolved { get; set; }
    public string Reason { get; set; } = "";
    public int Failures { get; set; }
}

class MonitorState
{
    public string Name { get; set; } = "";
    public string Url { get; set; } = "";
    public List<CheckResult> History { get; set; } = new();
    public int ConsecutiveFailures { get; set; }
}

class Persisted
{
    public Dictionary<string, MonitorState> Monitors { get; set; } = new();
    public List<Incident> Incidents { get; set; } = new();
}

static class Json
{
    public static readonly JsonSerializerOptions Options = new()
    {
        PropertyNamingPolicy = JsonNamingPolicy.SnakeCaseLower,
        DefaultIgnoreCondition = JsonIgnoreCondition.WhenWritingNull,
        TypeInfoResolver = new System.Text.Json.Serialization.Metadata.DefaultJsonTypeInfoResolver(),
    };
}

class Store
{
    public const int IncidentThreshold = 2; // consecutive failures before an incident opens
    static readonly TimeSpan Keep = TimeSpan.FromHours(24);
    readonly object _lock = new();
    readonly Persisted _data = new();
    readonly string? _file;
    readonly ILogger<Store> _log;
    public DateTimeOffset? LastRound { get; private set; }
    public string? PersistError { get; private set; }

    public Store(MonitorConfig cfg, ILogger<Store> log)
    {
        _log = log;
        if (cfg.DataDir is not null)
        {
            _file = Path.Combine(cfg.DataDir, "status-history.json");
            try
            {
                Directory.CreateDirectory(cfg.DataDir);
                if (File.Exists(_file))
                {
                    _data = JsonSerializer.Deserialize<Persisted>(File.ReadAllText(_file), Json.Options) ?? new();
                    _log.LogInformation("loaded history for {Count} monitors from {File}", _data.Monitors.Count, _file);
                }
            }
            catch (Exception e) { PersistError = e.Message; _log.LogWarning("could not load {File}: {Error}", _file, e.Message); }
        }
        // Keep history only for the monitors that are configured now (by URL).
        var wanted = cfg.Targets.ToDictionary(t => t.Url);
        foreach (var key in _data.Monitors.Keys.Where(k => !wanted.ContainsKey(k)).ToList()) _data.Monitors.Remove(key);
        foreach (var t in cfg.Targets)
        {
            if (!_data.Monitors.TryGetValue(t.Url, out var m)) _data.Monitors[t.Url] = m = new MonitorState { Url = t.Url };
            m.Name = t.Name;
        }
    }

    public void Record(Target t, CheckResult r)
    {
        lock (_lock)
        {
            var m = _data.Monitors[t.Url];
            m.History.Add(r);
            var cutoff = r.At - Keep;
            m.History.RemoveAll(h => h.At < cutoff);
            var open = _data.Incidents.LastOrDefault(i => i.Monitor == t.Url && i.Resolved is null);
            if (r.Ok)
            {
                m.ConsecutiveFailures = 0;
                if (open is not null) { open.Resolved = r.At; _log.LogInformation("{Name} recovered", t.Name); }
            }
            else
            {
                m.ConsecutiveFailures++;
                if (open is not null) { open.Failures++; open.Reason = r.Error ?? open.Reason; }
                else if (m.ConsecutiveFailures >= IncidentThreshold)
                {
                    var first = m.History[^IncidentThreshold];
                    _data.Incidents.Add(new Incident { Monitor = t.Url, Started = first.At, Reason = r.Error ?? "failed", Failures = m.ConsecutiveFailures });
                    _log.LogWarning("{Name} is down: {Reason}", t.Name, r.Error);
                }
            }
            // Keep 7 days of incidents, at most 200.
            _data.Incidents.RemoveAll(i => i.Resolved is { } end && end < r.At - TimeSpan.FromDays(7));
            if (_data.Incidents.Count > 200) _data.Incidents.RemoveRange(0, _data.Incidents.Count - 200);
        }
    }

    public void RoundFinished()
    {
        LastRound = DateTimeOffset.UtcNow;
        if (_file is null) return;
        try
        {
            string json;
            lock (_lock) json = JsonSerializer.Serialize(_data, Json.Options);
            var tmp = _file + ".tmp";
            File.WriteAllText(tmp, json);
            File.Move(tmp, _file, overwrite: true);
            PersistError = null;
        }
        catch (Exception e) { PersistError = e.Message; _log.LogWarning("could not save history: {Error}", e.Message); }
    }

    public record Bucket(DateTimeOffset Start, int Checks, int Failures)
    {
        public double? Uptime => Checks == 0 ? null : 100.0 * (Checks - Failures) / Checks;
    }

    public record MonitorView(string Name, string Url, string Status, int? LastMs, int? LastCode, string? LastError,
        DateTimeOffset? LastChecked, double? Uptime24h, int? AvgMs24h, int Checks24h, List<Bucket> Bars, List<int> RecentMs);

    public record IncidentView(string Monitor, DateTimeOffset Started, DateTimeOffset? Resolved, string Reason, int Failures, int DurationSeconds);

    public record SnapshotView(string Overall, DateTimeOffset GeneratedAt, int CheckSeconds, bool SelfMonitor, List<MonitorView> Monitors, List<IncidentView> Incidents);

    public const int BarCount = 48; // 30-minute bars over 24h

    public SnapshotView Snapshot(MonitorConfig cfg)
    {
        var now = DateTimeOffset.UtcNow;
        lock (_lock)
        {
            var views = new List<MonitorView>();
            foreach (var t in cfg.Targets)
            {
                var m = _data.Monitors[t.Url];
                var h = m.History;
                var last = h.LastOrDefault();
                var status = last is null ? "pending" : last.Ok ? "up" : m.ConsecutiveFailures >= IncidentThreshold ? "down" : "degraded";
                var span = TimeSpan.FromHours(24) / BarCount;
                var start = now - TimeSpan.FromHours(24);
                var bars = new List<Bucket>(BarCount);
                for (var i = 0; i < BarCount; i++)
                {
                    var bs = start + span * i; var be = bs + span;
                    int c = 0, f = 0;
                    foreach (var r in h) if (r.At >= bs && r.At < be) { c++; if (!r.Ok) f++; }
                    bars.Add(new Bucket(bs, c, f));
                }
                var okMs = h.Where(r => r.Ok).Select(r => r.Ms).ToList();
                views.Add(new MonitorView(t.Name, t.Url, status, last?.Ms, last?.Code, last?.Error, last?.At,
                    h.Count == 0 ? null : Math.Round(100.0 * h.Count(r => r.Ok) / h.Count, 2),
                    okMs.Count == 0 ? null : (int)okMs.Average(), h.Count, bars,
                    h.TakeLast(60).Select(r => r.Ok ? r.Ms : -1).ToList()));
            }
            var name = cfg.Targets.ToDictionary(t => t.Url, t => t.Name);
            var incidents = _data.Incidents.Where(i => name.ContainsKey(i.Monitor))
                .OrderByDescending(i => i.Started).Take(20)
                .Select(i => new IncidentView(name[i.Monitor], i.Started, i.Resolved, i.Reason, i.Failures,
                    (int)((i.Resolved ?? now) - i.Started).TotalSeconds)).ToList();
            var overall = views.All(v => v.Status == "pending") ? "pending"
                : views.Any(v => v.Status == "down") ? (views.All(v => v.Status is "down" or "pending") ? "major" : "partial")
                : views.Any(v => v.Status == "degraded") ? "degraded" : "operational";
            return new SnapshotView(overall, now, cfg.IntervalSeconds, cfg.SelfMonitor, views, incidents);
        }
    }
}

class Checker(MonitorConfig cfg, Store store, IHttpClientFactory http, ILogger<Checker> log) : BackgroundService
{
    protected override async Task ExecuteAsync(CancellationToken stop)
    {
        log.LogInformation("checking {Count} URLs every {Seconds}s{Self}", cfg.Targets.Count, cfg.IntervalSeconds,
            cfg.SelfMonitor ? " (MONITOR_URLS is empty: monitoring this page itself)" : "");
        await Task.Delay(1000, stop); // let Kestrel start so self-monitoring works on the first round
        using var timer = new PeriodicTimer(TimeSpan.FromSeconds(cfg.IntervalSeconds));
        do
        {
            try
            {
                await Task.WhenAll(cfg.Targets.Select(t => CheckOne(t, stop)));
                store.RoundFinished();
            }
            catch (OperationCanceledException) when (stop.IsCancellationRequested) { break; }
            catch (Exception e) { log.LogError(e, "check round failed"); }
        } while (await timer.WaitForNextTickAsync(stop));
    }

    async Task CheckOne(Target t, CancellationToken stop)
    {
        var client = http.CreateClient("checker");
        var sw = Stopwatch.StartNew();
        var result = new CheckResult { At = DateTimeOffset.UtcNow };
        try
        {
            using var req = new HttpRequestMessage(HttpMethod.Get, t.Url);
            using var resp = await client.SendAsync(req, HttpCompletionOption.ResponseHeadersRead, stop);
            result.Code = (int)resp.StatusCode;
            result.Ok = (int)resp.StatusCode < 400;
            if (!result.Ok) result.Error = $"HTTP {(int)resp.StatusCode} {resp.ReasonPhrase}";
        }
        catch (TaskCanceledException) when (!stop.IsCancellationRequested) { result.Error = "Timed out after 10s"; }
        catch (HttpRequestException e) { result.Error = e.InnerException?.Message ?? e.Message; }
        catch (Exception e) when (e is not OperationCanceledException) { result.Error = e.Message; }
        result.Ms = (int)sw.ElapsedMilliseconds;
        store.Record(t, result);
    }
}

static class Html
{
    static string E(string? s) => WebUtility.HtmlEncode(s ?? "");

    static string Ago(DateTimeOffset? t)
    {
        if (t is null) return "never";
        var s = (DateTimeOffset.UtcNow - t.Value).TotalSeconds;
        return s < 60 ? $"{(int)s}s ago" : s < 3600 ? $"{(int)(s / 60)}m ago" : s < 86400 ? $"{(int)(s / 3600)}h ago" : $"{(int)(s / 86400)}d ago";
    }

    static string Dur(int seconds) => seconds < 60 ? $"{seconds}s" : seconds < 3600 ? $"{seconds / 60}m {seconds % 60}s" : $"{seconds / 3600}h {seconds / 60 % 60}m";

    static string BarColor(double? up) => up is null ? "var(--none)" : up >= 99.9 ? "var(--up)" : up >= 95 ? "var(--warn)" : "var(--down)";

    static string Sparkline(List<int> ms)
    {
        if (ms.Count < 2) return "<div class=\"spark-empty\">Collecting response times…</div>";
        var max = Math.Max(50, ms.Where(x => x >= 0).DefaultIfEmpty(0).Max());
        const int w = 300, h = 44;
        var step = (double)w / (ms.Count - 1);
        var sb = new StringBuilder();
        var pts = new List<string>();
        for (var i = 0; i < ms.Count; i++)
        {
            var x = i * step;
            if (ms[i] < 0) { sb.Append($"<line x1=\"{x:0.#}\" y1=\"0\" x2=\"{x:0.#}\" y2=\"{h}\" stroke=\"#dc2626\" stroke-width=\"2\" opacity=\".55\"/>"); continue; }
            pts.Add($"{x:0.#},{h - 3 - (h - 6) * ms[i] / (double)max:0.#}");
        }
        var line = pts.Count > 1 ? $"<polyline points=\"{string.Join(' ', pts)}\" fill=\"none\" stroke=\"#7c3aed\" stroke-width=\"2\" stroke-linejoin=\"round\"/>" : "";
        return $"<svg class=\"spark\" viewBox=\"0 0 {w} {h}\" preserveAspectRatio=\"none\" role=\"img\" aria-label=\"Response times, last {ms.Count} checks\">{sb}{line}</svg><div class=\"spark-axis\"><span>last {ms.Count} checks</span><span>max {max} ms</span></div>";
    }

    public static string Page(Store store, MonitorConfig cfg)
    {
        var s = store.Snapshot(cfg);
        var (banner, bannerClass) = s.Overall switch
        {
            "operational" => ("All systems operational", "ok"),
            "degraded" => ("Some checks are failing", "warn"),
            "partial" => ("Partial outage", "bad"),
            "major" => ("Major outage", "bad"),
            _ => ("Running the first checks…", "pending"),
        };
        var sb = new StringBuilder();
        sb.Append($$"""
<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="{{Math.Max(15, cfg.IntervalSeconds)}}">
<title>{{E(banner)}} · Globex Status</title><meta name="theme-color" content="#7c3aed">
<style>
:root{--v:#7c3aed;--v1:#ede9fe;--ink:#1e1b2e;--mut:#5b5670;--line:#e7e4f0;--up:#16a34a;--warn:#f59e0b;--down:#dc2626;--none:#e5e7eb}
*{box-sizing:border-box}body{margin:0;font:15px/1.55 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;color:var(--ink);background:#faf9fd}
.wrap{max-width:860px;margin:0 auto;padding:0 18px}header{display:flex;align-items:center;gap:10px;height:64px;font-weight:700;font-size:1.05rem}
header .sub{margin-left:auto;color:var(--mut);font-weight:500;font-size:.88rem}
.banner{border-radius:14px;padding:18px 22px;color:#fff;font-weight:700;font-size:1.2rem;display:flex;align-items:center;gap:12px;margin:8px 0 24px}
.banner.ok{background:var(--up)}.banner.warn{background:var(--warn)}.banner.bad{background:var(--down)}.banner.pending{background:var(--v)}
.banner small{margin-left:auto;font-weight:500;opacity:.9;font-size:.85rem}
.card{background:#fff;border:1px solid var(--line);border-radius:14px;padding:18px 20px;margin-bottom:14px;box-shadow:0 1px 2px rgba(30,27,46,.05)}
.mon-head{display:flex;align-items:center;gap:10px;flex-wrap:wrap}.mon-head h2{font-size:1.05rem;margin:0}
.dot{width:11px;height:11px;border-radius:50%;flex:none}.dot.up{background:var(--up)}.dot.down{background:var(--down)}.dot.degraded{background:var(--warn)}.dot.pending{background:#a1a1aa}
.url{color:var(--mut);font-size:.85rem;word-break:break-all}.right{margin-left:auto;text-align:right;font-weight:600}
.state-up{color:var(--up)}.state-down{color:var(--down)}.state-degraded{color:#b45309}.state-pending{color:var(--mut)}
.bars{display:flex;gap:2px;height:34px;margin:14px 0 4px}.bars span{flex:1;border-radius:3px;min-width:2px}
.axis,.spark-axis{display:flex;justify-content:space-between;color:var(--mut);font-size:.78rem}
.meta{display:flex;flex-wrap:wrap;gap:6px 22px;margin-top:12px;font-size:.88rem;color:var(--mut)}.meta b{color:var(--ink)}
.spark{width:100%;height:44px;margin-top:12px;background:linear-gradient(#fff,#faf9fd);border-radius:6px}.spark-empty{color:var(--mut);font-size:.85rem;margin-top:12px}
.err{color:var(--down);font-size:.88rem;margin-top:8px}
h3{margin:28px 0 12px;font-size:1rem}
.inc{border-left:3px solid var(--down);padding:10px 14px;background:#fff;border-radius:0 10px 10px 0;margin-bottom:10px;border-top:1px solid var(--line);border-right:1px solid var(--line);border-bottom:1px solid var(--line)}
.inc.resolved{border-left-color:var(--up)}.inc small{color:var(--mut)}
.help{background:var(--v1);border:1px solid #ddd6fe;border-radius:14px;padding:16px 20px;color:#4c1d95;margin-bottom:20px}
code{background:#f4f2fa;padding:1px 5px;border-radius:5px;font-size:.88em}.help code{background:#fff}
footer{color:var(--mut);font-size:.82rem;padding:24px 0 40px;display:flex;justify-content:space-between;flex-wrap:wrap;gap:8px}
a{color:var(--v)}
</style></head><body><div class="wrap">
<header><svg width="26" height="26" viewBox="0 0 32 32" aria-hidden="true"><rect width="32" height="32" rx="9" fill="#7c3aed"/><circle cx="16" cy="16" r="7.5" fill="none" stroke="#fff" stroke-width="2.4"/><circle cx="21.5" cy="10.5" r="2.4" fill="#fff"/></svg>Globex Status<span class="sub">Checks every {{s.CheckSeconds}}s</span></header>
<div class="banner {{bannerClass}}">{{E(banner)}}<small>updated {{s.GeneratedAt:HH:mm:ss}} UTC</small></div>
""");
        if (s.SelfMonitor)
            sb.Append("""<div class="help"><b>No URLs configured, so this page is monitoring itself.</b><br>Set <code>MONITOR_URLS</code> to a comma-separated list, e.g. <code>Website=https://globex.example,API=https://api.globex.example/healthz</code>. Optional: <code>CHECK_SECONDS</code> (default 30) and <code>DATA_DIR</code> to keep history across restarts.</div>""");

        foreach (var m in s.Monitors)
        {
            var label = m.Status switch { "up" => "Operational", "down" => "Down", "degraded" => "Failing", _ => "Pending" };
            sb.Append($"""<section class="card"><div class="mon-head"><span class="dot {m.Status}"></span><div><h2>{E(m.Name)}</h2><div class="url">{E(m.Url)}</div></div><div class="right state-{m.Status}">{label}<br><small style="color:var(--mut);font-weight:500">{(m.Uptime24h is { } u ? $"{u:0.##}% uptime" : "no data yet")}</small></div></div>""");
            sb.Append("<div class=\"bars\" aria-label=\"Uptime over the last 24 hours in 30-minute bars\">");
            foreach (var b in m.Bars)
            {
                var tip = b.Checks == 0 ? "no data" : $"{b.Uptime:0.#}% up · {b.Checks} checks, {b.Failures} failed";
                sb.Append($"<span style=\"background:{BarColor(b.Uptime)}\" title=\"{b.Start:HH:mm} UTC · {E(tip)}\"></span>");
            }
            sb.Append("</div><div class=\"axis\"><span>24h ago</span><span>now</span></div>");
            sb.Append(Sparkline(m.RecentMs));
            sb.Append($"""<div class="meta"><span>Last check <b>{Ago(m.LastChecked)}</b></span><span>Response <b>{(m.LastMs is { } ms ? $"{ms} ms" : "–")}</b></span><span>Avg 24h <b>{(m.AvgMs24h is { } a ? $"{a} ms" : "–")}</b></span><span>Status <b>{(m.LastCode?.ToString() ?? "–")}</b></span><span>Checks 24h <b>{m.Checks24h}</b></span></div>""");
            if (m.LastError is not null && m.Status != "up") sb.Append($"<div class=\"err\">{E(m.LastError)}</div>");
            sb.Append("</section>");
        }

        sb.Append("<h3>Incidents</h3>");
        if (s.Incidents.Count == 0)
            sb.Append($"<div class=\"card\" style=\"color:var(--mut)\">No incidents in the last 7 days. An incident opens after {Store.IncidentThreshold} failed checks in a row.</div>");
        foreach (var i in s.Incidents)
        {
            var state = i.Resolved is null ? $"<b style=\"color:var(--down)\">Ongoing</b> for {Dur(i.DurationSeconds)}" : $"<b style=\"color:var(--up)\">Resolved</b> after {Dur(i.DurationSeconds)}";
            sb.Append($"<div class=\"inc{(i.Resolved is null ? "" : " resolved")}\"><b>{E(i.Monitor)}</b> · {state}<br><small>Started {i.Started:yyyy-MM-dd HH:mm} UTC · {i.Failures} failed checks · {E(i.Reason)}</small></div>");
        }
        sb.Append("""<footer><span>&copy; 2026 Globex Corporation</span><span><a href="/api/status">JSON API</a> · page refreshes automatically</span></footer></div></body></html>""");
        return sb.ToString();
    }
}
