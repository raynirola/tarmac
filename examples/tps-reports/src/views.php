<?php
declare(strict_types=1);

function e(?string $s): string
{
    return htmlspecialchars((string)$s, ENT_QUOTES | ENT_SUBSTITUTE, 'UTF-8');
}

function url(string $path, array $query = []): string
{
    $query = array_filter($query, fn($v) => $v !== null && $v !== '');
    return $path . ($query ? '?' . http_build_query($query) : '');
}

function when(?string $ts): string
{
    if (!$ts) return '';
    $t = strtotime($ts);
    $d = time() - $t;
    if ($d < 60) return 'just now';
    if ($d < 3600) return intdiv($d, 60) . ' min ago';
    if ($d < 86400) return intdiv($d, 3600) . ' h ago';
    if ($d < 86400 * 14) return intdiv($d, 86400) . ' days ago';
    return date('j M Y', $t);
}

function badge(string $status): string
{
    return '<span class="badge s-' . e($status) . '">' . e(STATUSES[$status] ?? $status) . '</span>';
}

function prio(string $p): string
{
    return '<span class="prio p-' . e($p) . '">' . e(PRIORITIES[$p] ?? $p) . '</span>';
}

function options(array $values, ?string $selected, bool $assoc = true): string
{
    $out = '';
    foreach ($values as $k => $label) {
        $v = $assoc ? (string)$k : (string)$label;
        $out .= '<option value="' . e($v) . '"' . ($v === (string)$selected ? ' selected' : '') . '>' . e((string)$label) . '</option>';
    }
    return $out;
}

const FLASH = [
    'created'   => 'TPS report submitted. Remember: cover sheet.',
    'updated'   => 'Report updated and resubmitted.',
    'review'    => 'Marked as reviewed.',
    'approve'   => 'Approved. That would be great.',
    'send_back' => 'Sent back to the author.',
    'resubmit'  => 'Resubmitted for review.',
];

function layout(string $title, string $body, string $active = ''): void
{
    $flash = FLASH[$_GET['msg'] ?? ''] ?? '';
    $nav = '';
    foreach (['/' => 'Dashboard', '/reports' => 'Reports', '/reports/new' => 'Submit report'] as $href => $label) {
        $nav .= '<a href="' . $href . '"' . ($active === $href ? ' aria-current="page"' : '') . '>' . $label . '</a>';
    }
    $cover = getenv('COVER_SHEETS_PUBLIC_URL');
    if ($cover) {
        $nav .= '<a href="' . e(rtrim($cover, '/')) . '/">Cover sheets &#8599;</a>';
    }
    header('Content-Type: text/html; charset=utf-8');
    echo '<!doctype html><html lang="en"><head><meta charset="utf-8">'
        . '<meta name="viewport" content="width=device-width, initial-scale=1">'
        . '<title>' . e($title) . ' &middot; Initech TPS Reports</title><style>' . CSS . '</style></head><body>'
        . '<header class="top"><div class="wrap"><a class="brand" href="/"><span class="logo">I</span> Initech <b>TPS Reports</b></a>'
        . '<nav>' . $nav . '</nav></div></header>'
        . '<main class="wrap">' . ($flash ? '<p class="flash">' . e($flash) . '</p>' : '') . $body . '</main>'
        . '<footer class="wrap">Initech Corporation &middot; Testing Procedure Specification reports &middot; Please use the new cover sheet.</footer>'
        . '</body></html>';
}

function error_page(int $code, string $title, string $message): void
{
    http_response_code($code);
    layout($title, '<section class="card empty"><h1>' . e($title) . '</h1><p>' . e($message) . '</p><p><a class="btn" href="/">Back to the dashboard</a></p></section>');
}

const CSS = <<<'CSS'
:root{--slate:#334155;--slate-d:#1e293b;--slate-l:#f1f5f9;--line:#cbd5e1;--muted:#64748b;--amber:#f59e0b;--amber-d:#b45309;--amber-l:#fef3c7;--ok:#15803d;--bad:#b91c1c}
*{box-sizing:border-box}
body{margin:0;font:16px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;color:var(--slate-d);background:var(--slate-l)}
a{color:var(--amber-d)}
.wrap{max-width:1040px;margin:0 auto;padding:0 16px}
.top{background:var(--slate-d);color:#fff;border-bottom:4px solid var(--amber)}
.top .wrap{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:8px;padding-top:10px;padding-bottom:10px}
.brand{color:#fff;text-decoration:none;font-size:1.1rem;display:flex;align-items:center;gap:8px}
.brand b{color:var(--amber)}
.logo{display:inline-grid;place-items:center;width:28px;height:28px;border-radius:4px;background:var(--amber);color:var(--slate-d);font-weight:800}
nav{display:flex;flex-wrap:wrap;gap:4px}
nav a{color:#e2e8f0;text-decoration:none;padding:6px 10px;border-radius:4px}
nav a:hover,nav a[aria-current]{background:var(--slate);color:#fff}
main{padding-top:20px;padding-bottom:24px}
footer{color:var(--muted);font-size:.85rem;padding-bottom:24px}
h1{font-size:1.5rem;margin:0 0 12px}
h2{font-size:1.15rem;margin:0 0 10px}
.card{background:#fff;border:1px solid var(--line);border-radius:8px;padding:16px;margin-bottom:16px}
.grid{display:grid;gap:12px;grid-template-columns:repeat(auto-fit,minmax(150px,1fr));margin-bottom:16px}
.stat{background:#fff;border:1px solid var(--line);border-left:5px solid var(--slate);border-radius:8px;padding:12px 14px;text-decoration:none;color:inherit}
.stat b{display:block;font-size:2rem;line-height:1.1}
.stat span{color:var(--muted);font-size:.9rem}
.stat.amber{border-left-color:var(--amber)}
.cols{display:grid;gap:16px;grid-template-columns:1fr}
@media(min-width:800px){.cols{grid-template-columns:2fr 1fr}}
table{width:100%;border-collapse:collapse}
th,td{text-align:left;padding:8px 6px;border-bottom:1px solid var(--line);vertical-align:top}
th{font-size:.8rem;text-transform:uppercase;letter-spacing:.04em;color:var(--muted)}
.tbl{overflow-x:auto}
.badge{display:inline-block;padding:1px 8px;border-radius:999px;font-size:.8rem;font-weight:600;white-space:nowrap}
.s-submitted{background:#e0e7ff;color:#3730a3}.s-reviewed{background:var(--amber-l);color:var(--amber-d)}
.s-approved{background:#dcfce7;color:var(--ok)}.s-sent_back{background:#fee2e2;color:var(--bad)}
.prio{font-size:.85rem;white-space:nowrap}.p-high{color:var(--amber-d);font-weight:600}.p-urgent{color:var(--bad);font-weight:700}.p-low{color:var(--muted)}
form.filters{display:flex;flex-wrap:wrap;gap:8px;align-items:end}
form.filters label{flex:1 1 140px}
label{display:block;font-size:.9rem;font-weight:600;margin-bottom:10px}
input,select,textarea{display:block;width:100%;margin-top:4px;padding:8px 10px;border:1px solid var(--line);border-radius:6px;font:inherit;background:#fff;color:inherit}
textarea{min-height:160px}
input:focus,select:focus,textarea:focus{outline:2px solid var(--amber);border-color:var(--amber)}
.row{display:grid;gap:0 12px;grid-template-columns:repeat(auto-fit,minmax(180px,1fr))}
.btn,button{display:inline-block;background:var(--slate);color:#fff;border:0;border-radius:6px;padding:9px 14px;font:inherit;font-weight:600;cursor:pointer;text-decoration:none}
.btn:hover,button:hover{background:var(--slate-d)}
.btn.amber,button.amber{background:var(--amber);color:var(--slate-d)}
button.danger{background:var(--bad)}
.btn.ghost{background:transparent;color:var(--slate);border:1px solid var(--line)}
.actions{display:flex;flex-wrap:wrap;gap:8px}
.flash{background:var(--amber-l);border:1px solid var(--amber);padding:10px 14px;border-radius:6px}
.err{background:#fee2e2;border:1px solid #fca5a5;color:var(--bad);padding:10px 14px;border-radius:6px}
.muted{color:var(--muted)}
.meta{display:flex;flex-wrap:wrap;gap:6px 16px;color:var(--muted);font-size:.9rem;margin-bottom:12px}
.body{white-space:pre-wrap;background:var(--slate-l);border-radius:6px;padding:12px;border:1px dashed var(--line)}
.timeline{list-style:none;margin:0;padding:0}
.timeline li{border-left:3px solid var(--line);padding:0 0 12px 12px;margin-left:4px}
.timeline li.t-approve{border-color:var(--ok)}.timeline li.t-send_back{border-color:var(--bad)}.timeline li.t-review{border-color:var(--amber)}
.timeline q{display:block;margin-top:4px;font-style:italic}
.empty{text-align:center;padding:32px 16px}
.memo{background:var(--amber-l);border:1px dashed var(--amber-d);border-radius:8px;padding:12px 14px;font-size:.9rem}
.bar{display:flex;height:10px;border-radius:5px;overflow:hidden;background:var(--line)}
.bar i{display:block}
CSS;
