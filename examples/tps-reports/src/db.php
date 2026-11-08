<?php
declare(strict_types=1);

// Database access for TPS Reports. DATABASE_URL arrives as postgres://user:pass@host:port/db.

const TPS_LOCK_KEY = 7357; // shared with cover-sheets: serialises schema creation + seeding

const STATUSES = [
    'submitted' => 'Submitted',
    'reviewed'  => 'Reviewed',
    'approved'  => 'Approved',
    'sent_back' => 'Sent back',
];
const PRIORITIES = ['low' => 'Low', 'normal' => 'Normal', 'high' => 'High', 'urgent' => 'Urgent (yeah...)'];
const DEPARTMENTS = ['Software', 'Accounting', 'Facilities', 'Marketing', 'Management', 'Storage B'];

// Allowed review transitions: action => [from statuses, to status, label]
const TRANSITIONS = [
    'review'    => [['submitted'], 'reviewed', 'Mark reviewed'],
    'approve'   => [['reviewed'], 'approved', 'Approve'],
    'send_back' => [['submitted', 'reviewed'], 'sent_back', 'Send back'],
    'resubmit'  => [['sent_back'], 'submitted', 'Resubmit'],
];

final class DbUnavailable extends RuntimeException {}

function dsn_from_url(string $url): array
{
    $p = parse_url($url);
    if ($p === false || empty($p['host'])) {
        throw new DbUnavailable('DATABASE_URL is not a valid postgres:// URL');
    }
    $dsn = sprintf(
        'pgsql:host=%s;port=%d;dbname=%s;connect_timeout=5',
        $p['host'],
        $p['port'] ?? 5432,
        rawurldecode(ltrim($p['path'] ?? '', '/')) ?: 'postgres'
    );
    if (!empty($p['query'])) {
        parse_str($p['query'], $q);
        if (!empty($q['sslmode']) && preg_match('/^[a-z-]+$/', (string)$q['sslmode'])) {
            $dsn .= ';sslmode=' . $q['sslmode'];
        }
    }
    return [$dsn, isset($p['user']) ? rawurldecode($p['user']) : null, isset($p['pass']) ? rawurldecode($p['pass']) : null];
}

/** Connect, retrying for up to $waitSeconds (the database may still be waking up). */
function db_connect(float $waitSeconds): PDO
{
    $url = getenv('DATABASE_URL');
    if (!$url) {
        throw new DbUnavailable('DATABASE_URL is not set');
    }
    [$dsn, $user, $pass] = dsn_from_url($url);
    $deadline = microtime(true) + $waitSeconds;
    while (true) {
        try {
            return new PDO($dsn, $user, $pass, [
                PDO::ATTR_ERRMODE => PDO::ERRMODE_EXCEPTION,
                PDO::ATTR_DEFAULT_FETCH_MODE => PDO::FETCH_ASSOC,
                PDO::ATTR_EMULATE_PREPARES => true, // safe behind pgbouncer transaction pooling
            ]);
        } catch (PDOException $e) {
            if (microtime(true) >= $deadline) {
                error_log('tps-reports: database connection failed: ' . $e->getMessage());
                throw new DbUnavailable('Could not reach the database (it may still be starting).');
            }
            usleep(1_000_000);
        }
    }
}

/** The request's connection, with the schema ensured once per container. */
function db(): PDO
{
    static $pdo = null;
    if ($pdo === null) {
        $pdo = db_connect(20.0);
        ensure_schema($pdo);
    }
    return $pdo;
}

function ensure_schema(PDO $pdo): void
{
    $flag = sys_get_temp_dir() . '/tps-reports-schema-' . md5((string)getenv('DATABASE_URL') . filemtime(__DIR__ . '/schema.sql'));
    if (is_file($flag)) {
        return;
    }
    $pdo->query('SELECT pg_advisory_lock(' . TPS_LOCK_KEY . ')');
    try {
        $pdo->exec(file_get_contents(__DIR__ . '/schema.sql'));
        if ((int)$pdo->query('SELECT count(*) FROM tps_reports')->fetchColumn() === 0) {
            seed($pdo);
        }
    } finally {
        $pdo->query('SELECT pg_advisory_unlock(' . TPS_LOCK_KEY . ')');
    }
    @file_put_contents($flag, date('c'));
}

function seed(PDO $pdo): void
{
    $reports = [
        ['Q3 TPS summary, now with cover sheet', 'Peter Gibbons', 'Software', '2026-09', 'normal',
         "Summary of testing procedure changes for Q3.\n\nAll 2-digit year fields have been reviewed. Cover sheet attached this time. I got the memo.", 'approved', 'Bill Lumbergh'],
        ['Y2K remediation follow-up', 'Michael Bolton', 'Software', '2026-10', 'high',
         "Status of the remaining date-field fixes in the banking module.\n\nNo, I will not change my name. He's the one who should change.", 'reviewed', 'Bill Lumbergh'],
        ['Fractions-of-a-cent rounding audit', 'Samir Nagheenanajar', 'Accounting', '2026-10', 'urgent',
         "Reconciliation of rounding behaviour in the interest calculation batch. Numbers look fine. Totally fine.", 'submitted', null],
        ['Stapler inventory and allocation', 'Milton Waddams', 'Storage B', '2026-10', 'low',
         "Request to have my red Swingline stapler returned. I was told I could keep it. Also the basement is quite warm.", 'sent_back', 'Bill Lumbergh'],
        ['Printer PC LOAD LETTER incident review', 'Peter Gibbons', 'Facilities', '2026-11', 'high',
         "Root cause analysis of the recurring PC LOAD LETTER error on the 3rd floor printer. Recommend replacement. Or a field trip.", 'submitted', null],
        ['Hawaiian shirt Friday proposal', 'Tom Smykowski', 'Management', '2026-11', 'normal',
         "Proposal to formalise Hawaiian shirt day. I deal with the customers so the engineers don't have to. I have people skills.", 'submitted', null],
    ];
    $ins = $pdo->prepare('INSERT INTO tps_reports (title, author, department, period, priority, body, status, reviewer, created_at, updated_at)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, now() - make_interval(days => ?), now() - make_interval(days => ?)) RETURNING id');
    $ev = $pdo->prepare('INSERT INTO tps_report_events (report_id, action, from_status, to_status, actor, comment, created_at)
        VALUES (?, ?, ?, ?, ?, ?, now() - make_interval(days => ?))');
    foreach ($reports as $i => [$title, $author, $dept, $period, $prio, $body, $status, $reviewer]) {
        $age = (count($reports) - $i) * 3;
        $ins->execute([$title, $author, $dept, $period, $prio, $body, $status, $reviewer, $age, max(0, $age - 2)]);
        $id = (int)$ins->fetchColumn();
        $ev->execute([$id, 'submit', null, 'submitted', $author, '', $age]);
        if ($status === 'reviewed' || $status === 'approved') {
            $ev->execute([$id, 'review', 'submitted', 'reviewed', $reviewer, "Yeah, I'm gonna need you to go ahead and double-check the totals.", max(0, $age - 1)]);
        }
        if ($status === 'approved') {
            $ev->execute([$id, 'approve', 'reviewed', 'approved', $reviewer, "Great. That'd be great.", max(0, $age - 2)]);
        }
        if ($status === 'sent_back') {
            $ev->execute([$id, 'send_back', 'submitted', 'sent_back', $reviewer, "Did you see the memo? New cover sheets go on all TPS reports.", max(0, $age - 2)]);
        }
    }
}
