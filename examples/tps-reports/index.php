<?php
declare(strict_types=1);

// Initech TPS Reports: front controller. Every request that isn't a static file lands here.

require __DIR__ . '/src/db.php';
require __DIR__ . '/src/views.php';

$method = $_SERVER['REQUEST_METHOD'] ?? 'GET';
$path = rtrim(parse_url($_SERVER['REQUEST_URI'] ?? '/', PHP_URL_PATH) ?: '/', '/') ?: '/';

try {
    route($method, $path);
} catch (DbUnavailable $e) {
    error_page(503, 'Database unavailable', $e->getMessage() . ' Try again in a moment.');
} catch (Throwable $e) {
    error_log('tps-reports: ' . $e);
    error_page(500, 'Something went wrong', 'The server hit an unexpected error. It has been logged. Probably a case of the Mondays.');
}

function route(string $method, string $path): void
{
    if ($path === '/healthz') {
        healthz();
        return;
    }
    if ($path === '/' && $method === 'GET') {
        dashboard();
        return;
    }
    if ($path === '/reports' && $method === 'GET') {
        list_reports();
        return;
    }
    if ($path === '/reports/new' && $method === 'GET') {
        report_form(null, [], []);
        return;
    }
    if ($path === '/reports' && $method === 'POST') {
        create_report();
        return;
    }
    if (preg_match('#^/reports/(\d+)$#', $path, $m) && $method === 'GET') {
        show_report((int)$m[1]);
        return;
    }
    if (preg_match('#^/reports/(\d+)/edit$#', $path, $m)) {
        $method === 'POST' ? update_report((int)$m[1]) : edit_report((int)$m[1]);
        return;
    }
    if (preg_match('#^/reports/(\d+)/review$#', $path, $m) && $method === 'POST') {
        review_report((int)$m[1]);
        return;
    }
    if (str_starts_with($path, '/api/reports')) {
        api($path);
        return;
    }
    error_page(404, 'Not found', "We couldn't find that page. Maybe it was moved to Storage B.");
}

function healthz(): void
{
    header('Content-Type: application/json');
    try {
        $pdo = db_connect(0);
        $pdo->query('SELECT 1');
        echo json_encode(['ok' => true, 'checks' => ['postgres' => 'ok']]);
    } catch (Throwable $e) {
        http_response_code(503);
        echo json_encode(['ok' => false, 'checks' => ['postgres' => 'down: ' . $e->getMessage()]]);
    }
}

function find_report(int $id): ?array
{
    $st = db()->prepare('SELECT * FROM tps_reports WHERE id = ?');
    $st->execute([$id]);
    return $st->fetch() ?: null;
}

function redirect(string $to): void
{
    header('Location: ' . $to, true, 303);
}

function dashboard(): void
{
    $pdo = db();
    $counts = array_fill_keys(array_keys(STATUSES), 0);
    foreach ($pdo->query('SELECT status, count(*) AS n FROM tps_reports GROUP BY status') as $r) {
        $counts[$r['status']] = (int)$r['n'];
    }
    $total = array_sum($counts);
    $byDept = $pdo->query("SELECT department, count(*) AS n, count(*) FILTER (WHERE status = 'approved') AS approved
        FROM tps_reports GROUP BY department ORDER BY n DESC, department")->fetchAll();
    $queue = $pdo->query("SELECT * FROM tps_reports WHERE status IN ('submitted', 'reviewed')
        ORDER BY CASE priority WHEN 'urgent' THEN 0 WHEN 'high' THEN 1 WHEN 'normal' THEN 2 ELSE 3 END, created_at LIMIT 8")->fetchAll();
    $events = $pdo->query('SELECT e.*, r.title FROM tps_report_events e JOIN tps_reports r ON r.id = e.report_id
        ORDER BY e.created_at DESC, e.id DESC LIMIT 8')->fetchAll();

    $h = '<h1>Dashboard</h1><div class="grid">'
        . '<a class="stat" href="/reports"><b>' . $total . '</b><span>Total reports</span></a>';
    foreach (STATUSES as $k => $label) {
        $h .= '<a class="stat' . ($k === 'submitted' || $k === 'reviewed' ? ' amber' : '') . '" href="' . e(url('/reports', ['status' => $k])) . '"><b>'
            . $counts[$k] . '</b><span>' . e($label) . '</span></a>';
    }
    $h .= '</div><div class="cols"><div>';
    $h .= '<section class="card"><h2>Awaiting review</h2>';
    if (!$queue) {
        $h .= '<p class="muted">Nothing in the queue. Everyone is either very productive or out of the office.</p>';
    } else {
        $h .= '<div class="tbl"><table><tr><th>Report</th><th>Priority</th><th>Status</th><th>Submitted</th></tr>';
        foreach ($queue as $r) {
            $h .= '<tr><td><a href="/reports/' . $r['id'] . '">' . e($r['title']) . '</a><br><small class="muted">' . e($r['author']) . ' &middot; ' . e($r['department']) . '</small></td>'
                . '<td>' . prio($r['priority']) . '</td><td>' . badge($r['status']) . '</td><td><small>' . when($r['created_at']) . '</small></td></tr>';
        }
        $h .= '</table></div>';
    }
    $h .= '</section><section class="card"><h2>Recent activity</h2>';
    if (!$events) {
        $h .= '<p class="muted">No activity yet.</p>';
    } else {
        $h .= '<ul class="timeline">';
        foreach ($events as $ev) {
            $h .= '<li class="t-' . e($ev['action']) . '"><b>' . e($ev['actor']) . '</b> ' . e(action_verb($ev['action']))
                . ' <a href="/reports/' . $ev['report_id'] . '">' . e($ev['title']) . '</a> <small class="muted">' . when($ev['created_at']) . '</small>'
                . ($ev['comment'] !== '' ? '<q>' . e($ev['comment']) . '</q>' : '') . '</li>';
        }
        $h .= '</ul>';
    }
    $h .= '</section></div><div><section class="card"><h2>By department</h2>';
    if (!$byDept) {
        $h .= '<p class="muted">No reports yet.</p>';
    } else {
        $h .= '<table>';
        foreach ($byDept as $d) {
            $pct = $d['n'] ? round(100 * $d['approved'] / $d['n']) : 0;
            $h .= '<tr><td><a href="' . e(url('/reports', ['department' => $d['department']])) . '">' . e($d['department']) . '</a>'
                . '<div class="bar" title="' . $pct . '% approved"><i style="width:' . $pct . '%;background:var(--ok)"></i></div></td><td>' . (int)$d['n'] . '</td></tr>';
        }
        $h .= '</table><p class="muted"><small>Green bar: share approved.</small></p>';
    }
    $h .= '</section><div class="memo"><b>MEMO:</b> Effective immediately, all TPS reports must go out with the new cover sheet. '
        . 'If you could go ahead and remember that, that would be great.</div>'
        . '<p><a class="btn amber" href="/reports/new">Submit a TPS report</a></p></div></div>';
    layout('Dashboard', $h, '/');
}

function action_verb(string $a): string
{
    return ['submit' => 'submitted', 'review' => 'reviewed', 'approve' => 'approved', 'send_back' => 'sent back', 'resubmit' => 'resubmitted', 'edit' => 'edited'][$a] ?? $a;
}

function list_reports(): void
{
    $f = [
        'q' => trim((string)($_GET['q'] ?? '')),
        'status' => (string)($_GET['status'] ?? ''),
        'department' => (string)($_GET['department'] ?? ''),
        'priority' => (string)($_GET['priority'] ?? ''),
        'period' => trim((string)($_GET['period'] ?? '')),
    ];
    $where = [];
    $args = [];
    if ($f['q'] !== '') {
        $where[] = "(title ILIKE :q OR body ILIKE :q OR author ILIKE :q)";
        $args['q'] = '%' . addcslashes($f['q'], '%_\\') . '%';
    }
    foreach (['status' => STATUSES, 'priority' => PRIORITIES] as $k => $allowed) {
        if (isset($allowed[$f[$k]])) {
            $where[] = "$k = :$k";
            $args[$k] = $f[$k];
        } else {
            $f[$k] = '';
        }
    }
    if ($f['department'] !== '') {
        $where[] = 'department = :department';
        $args['department'] = $f['department'];
    }
    if ($f['period'] !== '') {
        $where[] = 'period = :period';
        $args['period'] = $f['period'];
    }
    $sql = 'SELECT * FROM tps_reports' . ($where ? ' WHERE ' . implode(' AND ', $where) : '') . ' ORDER BY created_at DESC, id DESC LIMIT 200';
    $st = db()->prepare($sql);
    $st->execute($args);
    $rows = $st->fetchAll();
    $depts = db()->query('SELECT DISTINCT department FROM tps_reports ORDER BY 1')->fetchAll(PDO::FETCH_COLUMN);
    $depts = array_values(array_unique(array_merge(DEPARTMENTS, $depts)));

    $h = '<h1>TPS reports</h1><form class="card filters" method="get" action="/reports">'
        . '<label>Search<input type="search" name="q" value="' . e($f['q']) . '" placeholder="title, body or author"></label>'
        . '<label>Status<select name="status"><option value="">Any</option>' . options(STATUSES, $f['status']) . '</select></label>'
        . '<label>Department<select name="department"><option value="">Any</option>' . options($depts, $f['department'], false) . '</select></label>'
        . '<label>Priority<select name="priority"><option value="">Any</option>' . options(PRIORITIES, $f['priority']) . '</select></label>'
        . '<label>Period<input type="month" name="period" value="' . e($f['period']) . '"></label>'
        . '<div class="actions" style="margin-bottom:10px"><button type="submit">Filter</button><a class="btn ghost" href="/reports">Reset</a></div></form>';
    $h .= '<section class="card">';
    if (!$rows) {
        $h .= '<div class="empty"><p><b>No TPS reports match.</b></p><p class="muted">Try a different filter, or be the first to file one.</p>'
            . '<p><a class="btn amber" href="/reports/new">Submit a report</a></p></div>';
    } else {
        $h .= '<p class="muted">' . count($rows) . ' report' . (count($rows) === 1 ? '' : 's') . '</p><div class="tbl"><table>'
            . '<tr><th>#</th><th>Title</th><th>Department</th><th>Period</th><th>Priority</th><th>Status</th><th>Updated</th></tr>';
        foreach ($rows as $r) {
            $h .= '<tr><td>' . $r['id'] . '</td><td><a href="/reports/' . $r['id'] . '">' . e($r['title']) . '</a><br><small class="muted">' . e($r['author']) . '</small></td>'
                . '<td>' . e($r['department']) . '</td><td>' . e($r['period']) . '</td><td>' . prio($r['priority']) . '</td><td>' . badge($r['status']) . '</td>'
                . '<td><small>' . when($r['updated_at']) . '</small></td></tr>';
        }
        $h .= '</table></div>';
    }
    $h .= '</section>';
    layout('Reports', $h, '/reports');
}

function validate_report(array $in): array
{
    $v = [
        'title' => trim((string)($in['title'] ?? '')),
        'author' => trim((string)($in['author'] ?? '')),
        'department' => trim((string)($in['department'] ?? '')),
        'period' => trim((string)($in['period'] ?? '')),
        'priority' => (string)($in['priority'] ?? 'normal'),
        'body' => trim(str_replace("\r\n", "\n", (string)($in['body'] ?? ''))),
    ];
    $errors = [];
    if ($v['title'] === '' || mb_strlen($v['title']) > 200) $errors[] = 'Title is required (up to 200 characters).';
    if ($v['author'] === '' || mb_strlen($v['author']) > 100) $errors[] = 'Your name is required (up to 100 characters).';
    if ($v['department'] === '' || mb_strlen($v['department']) > 60) $errors[] = 'Pick a department.';
    if (!preg_match('/^\d{4}-(0[1-9]|1[0-2])$/', $v['period'])) $errors[] = 'Period must be a month, like 2026-11.';
    if (!isset(PRIORITIES[$v['priority']])) $errors[] = 'Pick a valid priority.';
    if ($v['body'] === '') $errors[] = 'The report body is empty. Even a TPS report needs some content.';
    if (mb_strlen($v['body']) > 20000) $errors[] = 'The report body is too long (20,000 characters max).';
    return [$v, $errors];
}

function report_form(?array $report, array $values, array $errors): void
{
    $editing = $report !== null;
    $v = $values + ($report ?? []) + ['title' => '', 'author' => '', 'department' => 'Software', 'period' => date('Y-m'), 'priority' => 'normal', 'body' => ''];
    $h = '<h1>' . ($editing ? 'Revise and resubmit #' . (int)$report['id'] : 'Submit a TPS report') . '</h1>';
    if ($errors) {
        $h .= '<div class="err"><b>Please fix the following:</b><ul>';
        foreach ($errors as $err) $h .= '<li>' . e($err) . '</li>';
        $h .= '</ul></div>';
    }
    $h .= '<form class="card" method="post" action="' . ($editing ? '/reports/' . (int)$report['id'] . '/edit' : '/reports') . '">'
        . '<label>Title<input name="title" required maxlength="200" value="' . e($v['title']) . '" placeholder="e.g. Q4 testing procedure changes"></label>'
        . '<div class="row"><label>Your name<input name="author" required maxlength="100" value="' . e($v['author']) . '" placeholder="Peter Gibbons"></label>'
        . '<label>Department<select name="department">' . options(DEPARTMENTS, $v['department'], false) . '</select></label>'
        . '<label>Period<input type="month" name="period" required value="' . e($v['period']) . '"></label>'
        . '<label>Priority<select name="priority">' . options(PRIORITIES, $v['priority']) . '</select></label></div>'
        . '<label>Report<textarea name="body" required maxlength="20000" placeholder="Testing procedure changes, findings, next steps...">' . e($v['body']) . '</textarea></label>'
        . '<div class="actions"><button class="amber" type="submit">' . ($editing ? 'Resubmit report' : 'Submit report') . '</button>'
        . '<a class="btn ghost" href="' . ($editing ? '/reports/' . (int)$report['id'] : '/reports') . '">Cancel</a></div></form>'
        . '<p class="memo">Reminder: did you put the new cover sheet on it? There is a printable one in the Cover Sheets app.</p>';
    layout($editing ? 'Revise report' : 'Submit report', $h, $editing ? '' : '/reports/new');
}

function create_report(): void
{
    [$v, $errors] = validate_report($_POST);
    if ($errors) {
        http_response_code(422);
        report_form(null, $v, $errors);
        return;
    }
    $pdo = db();
    $pdo->beginTransaction();
    $st = $pdo->prepare('INSERT INTO tps_reports (title, author, department, period, priority, body) VALUES (?, ?, ?, ?, ?, ?) RETURNING id');
    $st->execute([$v['title'], $v['author'], $v['department'], $v['period'], $v['priority'], $v['body']]);
    $id = (int)$st->fetchColumn();
    $pdo->prepare("INSERT INTO tps_report_events (report_id, action, from_status, to_status, actor) VALUES (?, 'submit', NULL, 'submitted', ?)")
        ->execute([$id, $v['author']]);
    $pdo->commit();
    redirect('/reports/' . $id . '?msg=created');
}

function edit_report(int $id): void
{
    $r = find_report($id);
    if (!$r) {
        error_page(404, 'Report not found', "There's no TPS report #$id.");
        return;
    }
    if ($r['status'] !== 'sent_back') {
        error_page(409, 'Not editable', 'Only reports that were sent back can be revised.');
        return;
    }
    report_form($r, [], []);
}

function update_report(int $id): void
{
    $r = find_report($id);
    if (!$r) {
        error_page(404, 'Report not found', "There's no TPS report #$id.");
        return;
    }
    if ($r['status'] !== 'sent_back') {
        error_page(409, 'Not editable', 'Only reports that were sent back can be revised.');
        return;
    }
    [$v, $errors] = validate_report($_POST);
    if ($errors) {
        http_response_code(422);
        report_form($r, $v, $errors);
        return;
    }
    $pdo = db();
    $pdo->beginTransaction();
    $st = $pdo->prepare("UPDATE tps_reports SET title = ?, author = ?, department = ?, period = ?, priority = ?, body = ?, status = 'submitted', updated_at = now()
        WHERE id = ? AND status = 'sent_back'");
    $st->execute([$v['title'], $v['author'], $v['department'], $v['period'], $v['priority'], $v['body'], $id]);
    if ($st->rowCount() === 1) {
        $pdo->prepare("INSERT INTO tps_report_events (report_id, action, from_status, to_status, actor, comment) VALUES (?, 'resubmit', 'sent_back', 'submitted', ?, 'Revised and resubmitted.')")
            ->execute([$id, $v['author']]);
    }
    $pdo->commit();
    redirect('/reports/' . $id . '?msg=updated');
}

function review_report(int $id): void
{
    $action = (string)($_POST['action'] ?? '');
    $actor = trim((string)($_POST['actor'] ?? ''));
    $comment = trim(str_replace("\r\n", "\n", (string)($_POST['comment'] ?? '')));
    $r = find_report($id);
    if (!$r) {
        error_page(404, 'Report not found', "There's no TPS report #$id.");
        return;
    }
    $errors = [];
    if (!isset(TRANSITIONS[$action])) {
        $errors[] = 'Unknown review action.';
    } elseif (!in_array($r['status'], TRANSITIONS[$action][0], true)) {
        $errors[] = 'This report is ' . (STATUSES[$r['status']] ?? $r['status']) . ', so it can\'t be "' . TRANSITIONS[$action][2] . '" right now. Someone may have beaten you to it.';
    }
    if ($actor === '' || mb_strlen($actor) > 100) $errors[] = 'Your name is required.';
    if ($action === 'send_back' && $comment === '') $errors[] = 'Tell the author why it is being sent back (a comment is required).';
    if (mb_strlen($comment) > 4000) $errors[] = 'Comment is too long (4,000 characters max).';
    if ($errors) {
        http_response_code(422);
        show_report($id, $errors, ['action' => $action, 'actor' => $actor, 'comment' => $comment]);
        return;
    }
    [$from, $to] = TRANSITIONS[$action];
    $pdo = db();
    $pdo->beginTransaction();
    $reviewerSql = $action === 'resubmit' ? 'reviewer' : ':actor';
    $st = $pdo->prepare("UPDATE tps_reports SET status = :to, reviewer = $reviewerSql, updated_at = now() WHERE id = :id AND status = :from");
    $params = ['to' => $to, 'id' => $id, 'from' => $r['status']];
    if ($action !== 'resubmit') $params['actor'] = $actor;
    $st->execute($params);
    if ($st->rowCount() !== 1) {
        $pdo->rollBack();
        http_response_code(409);
        show_report($id, ['The report changed while you were looking at it. Please review it again.'], []);
        return;
    }
    $pdo->prepare('INSERT INTO tps_report_events (report_id, action, from_status, to_status, actor, comment) VALUES (?, ?, ?, ?, ?, ?)')
        ->execute([$id, $action, $r['status'], $to, $actor, $comment]);
    $pdo->commit();
    redirect('/reports/' . $id . '?msg=' . $action);
}

function show_report(int $id, array $errors = [], array $old = []): void
{
    $r = find_report($id);
    if (!$r) {
        error_page(404, 'Report not found', "There's no TPS report #$id. Check Storage B?");
        return;
    }
    $st = db()->prepare('SELECT * FROM tps_report_events WHERE report_id = ? ORDER BY created_at, id');
    $st->execute([$id]);
    $events = $st->fetchAll();
    $sheets = 0;
    try {
        $c = db()->prepare('SELECT count(*) FROM cover_sheets WHERE report_id = ?');
        $c->execute([$id]);
        $sheets = (int)$c->fetchColumn();
    } catch (PDOException) {
    }

    $h = '<p><a href="/reports">&larr; All reports</a></p><div class="cols"><div><article class="card">'
        . '<h1>' . e($r['title']) . '</h1><div class="meta"><span>#' . $r['id'] . '</span>' . badge($r['status']) . prio($r['priority'])
        . '<span>' . e($r['department']) . '</span><span>Period ' . e($r['period']) . '</span><span>by ' . e($r['author']) . '</span>'
        . '<span>filed ' . when($r['created_at']) . '</span></div><div class="body">' . e($r['body']) . '</div>';
    $cover = getenv('COVER_SHEETS_PUBLIC_URL');
    $h .= '<p class="muted">' . ($sheets ? "Cover sheets printed: $sheets. " : '<b>No cover sheet on file.</b> Did you get the memo? ');
    if ($cover) {
        $h .= '<a class="btn amber" href="' . e(rtrim($cover, '/') . '/new?report=' . $r['id']) . '">Print cover sheet</a>';
    }
    $h .= '</p>';
    if ($r['status'] === 'sent_back') {
        $h .= '<p><a class="btn" href="/reports/' . $r['id'] . '/edit">Revise and resubmit</a></p>';
    }
    $h .= '</article></div><div><section class="card"><h2>Review</h2>';
    if ($errors) {
        $h .= '<div class="err"><ul>';
        foreach ($errors as $err) $h .= '<li>' . e($err) . '</li>';
        $h .= '</ul></div>';
    }
    $avail = array_filter(TRANSITIONS, fn($t) => in_array($r['status'], $t[0], true));
    if ($r['status'] === 'approved') {
        $h .= '<p>Approved' . ($r['reviewer'] ? ' by <b>' . e($r['reviewer']) . '</b>' : '') . '. Nothing left to do. That would be great.</p>';
    } else {
        $h .= '<form method="post" action="/reports/' . $r['id'] . '/review">'
            . '<label>Your name<input name="actor" required maxlength="100" value="' . e($old['actor'] ?? '') . '" placeholder="Bill Lumbergh"></label>'
            . '<label>Comment<textarea name="comment" style="min-height:90px" maxlength="4000" placeholder="Yeah... I\'m gonna need you to...">' . e($old['comment'] ?? '') . '</textarea></label>'
            . '<div class="actions">';
        foreach ($avail as $key => [, , $label]) {
            $cls = $key === 'send_back' ? 'danger' : ($key === 'approve' || $key === 'review' ? 'amber' : '');
            $h .= '<button type="submit" name="action" value="' . e($key) . '" class="' . $cls . '">' . e($label) . '</button>';
        }
        $h .= '</div><p class="muted"><small>Sending back requires a comment.</small></p></form>';
    }
    $h .= '</section><section class="card"><h2>History</h2><ul class="timeline">';
    foreach ($events as $ev) {
        $h .= '<li class="t-' . e($ev['action']) . '"><b>' . e($ev['actor']) . '</b> ' . e(action_verb($ev['action']))
            . ($ev['from_status'] ? ' <small class="muted">(' . e(STATUSES[$ev['from_status']] ?? $ev['from_status']) . ' &rarr; ' . e(STATUSES[$ev['to_status']] ?? $ev['to_status']) . ')</small>' : '')
            . '<br><small class="muted">' . e(date('j M Y H:i', strtotime($ev['created_at']))) . '</small>'
            . ($ev['comment'] !== '' ? '<q>' . e($ev['comment']) . '</q>' : '') . '</li>';
    }
    $h .= '</ul></section></div></div>';
    layout($r['title'], $h);
}

/** Small JSON API: GET /api/reports and /api/reports/{id}. */
function api(string $path): void
{
    header('Content-Type: application/json');
    if ($path === '/api/reports') {
        echo json_encode(db()->query('SELECT id, title, author, department, period, priority, status, reviewer, created_at, updated_at FROM tps_reports ORDER BY id DESC LIMIT 200')->fetchAll());
        return;
    }
    if (preg_match('#^/api/reports/(\d+)$#', $path, $m) && ($r = find_report((int)$m[1]))) {
        echo json_encode($r);
        return;
    }
    http_response_code(404);
    echo json_encode(['error' => 'not found']);
}
