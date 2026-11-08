package com.globex.accounts;

import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;
import com.zaxxer.hikari.HikariDataSource;

import java.io.IOException;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.sql.Connection;
import java.sql.PreparedStatement;
import java.sql.ResultSet;
import java.sql.SQLException;
import java.sql.Statement;
import java.time.Duration;
import java.time.OffsetDateTime;
import java.time.format.DateTimeFormatter;
import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.Deque;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.Executors;
import java.util.regex.Pattern;

import static com.globex.accounts.Web.esc;

/**
 * Globex Accounts: sign up, sign in, sessions, profile, change password, an admin list of
 * users and a small JSON API (POST /api/login, GET /api/me) for other services.
 */
public final class App {
    private static final String COOKIE = "globex_session";
    private static final Duration WEB_SESSION = Duration.ofDays(14);
    private static final Duration API_TOKEN = Duration.ofDays(30);
    private static final Pattern EMAIL = Pattern.compile("^[^@\\s]{1,64}@[^@\\s]{1,190}\\.[^@\\s]{2,}$");
    private static final DateTimeFormatter DATE = DateTimeFormatter.ofPattern("d MMM yyyy");
    private static final DateTimeFormatter DATETIME = DateTimeFormatter.ofPattern("d MMM yyyy, HH:mm 'UTC'");

    private final HikariDataSource db;
    private final byte[] secret;
    /** Recent failed sign-ins per email, for a simple brute-force brake. */
    private final Map<String, Deque<Long>> failures = new ConcurrentHashMap<>();

    record User(long id, String email, String name, boolean admin, OffsetDateTime createdAt, OffsetDateTime lastLoginAt) {}

    /** The signed-in user plus the raw session token (needed for CSRF tokens and sign-out). */
    record Session(User user, String token) {}

    App(HikariDataSource db, byte[] secret) {
        this.db = db;
        this.secret = secret;
    }

    public static void main(String[] args) throws Exception {
        String url = System.getenv("DATABASE_URL");
        if (url == null || url.isBlank()) {
            System.err.println("DATABASE_URL is required (postgres://user:pass@host:5432/db)");
            System.exit(1);
        }
        String s = System.getenv("SESSION_SECRET");
        byte[] secret;
        if (s == null || s.isBlank()) {
            System.out.println("SESSION_SECRET not set: using a random one (forms open before a restart will need a reload)");
            secret = Crypto.randomBytes(32);
        } else {
            secret = s.getBytes(StandardCharsets.UTF_8);
        }
        int port = Integer.parseInt(System.getenv().getOrDefault("PORT", "8080"));

        HikariDataSource ds = Db.connect(url);
        Db.migrate(ds);

        App app = new App(ds, secret);
        HttpServer server = HttpServer.create(new InetSocketAddress("0.0.0.0", port), 64);
        server.createContext("/", app::handle);
        server.setExecutor(Executors.newVirtualThreadPerTaskExecutor());
        server.start();
        System.out.println("globex accounts listening on 0.0.0.0:" + port);
    }

    // ---------------------------------------------------------------- routing

    private void handle(HttpExchange ex) throws IOException {
        String m = ex.getRequestMethod();
        String path = ex.getRequestURI().getPath();
        try {
            switch (path) {
                case "/healthz" -> healthz(ex);
                case "/" -> home(ex);
                case "/signup" -> { if (isPost(m)) signup(ex); else signupPage(ex, null, "", ""); }
                case "/login" -> { if (isPost(m)) login(ex); else loginPage(ex, null, ""); }
                case "/logout" -> { if (isPost(m)) logout(ex); else Web.redirect(ex, "/"); }
                case "/profile" -> { if (isPost(m)) updateProfile(ex); else profile(ex); }
                case "/password" -> { if (isPost(m)) changePassword(ex); else passwordPage(ex, null); }
                case "/admin" -> admin(ex);
                case "/api/login" -> { if (isPost(m)) apiLogin(ex); else apiError(ex, 405, "use POST"); }
                case "/api/me" -> apiMe(ex);
                case "/api/logout" -> { if (isPost(m)) apiLogout(ex); else apiError(ex, 405, "use POST"); }
                default -> {
                    if (path.startsWith("/api/")) apiError(ex, 404, "not found");
                    else Web.html(ex, 404, page("Not found", null, "<h1>Page not found</h1><p><a href=\"/\">Back to Globex Accounts</a></p>"));
                }
            }
        } catch (SQLException e) {
            System.err.println("database error on " + m + " " + path + ": " + e.getMessage());
            if (path.startsWith("/api/")) apiError(ex, 503, "database unavailable");
            else Web.html(ex, 503, page("Unavailable", null, "<h1>We can't reach the database</h1><p>Try again in a moment.</p>"));
        } catch (Exception e) {
            System.err.println("error on " + m + " " + path + ": " + e);
            try {
                if (path.startsWith("/api/")) apiError(ex, 500, "internal error");
                else Web.html(ex, 500, page("Error", null, "<h1>Something went wrong</h1><p><a href=\"/\">Back</a></p>"));
            } catch (IOException ignored) {
                ex.close();
            }
        }
    }

    private static boolean isPost(String m) {
        return m.equals("POST");
    }

    // ---------------------------------------------------------------- health

    private void healthz(HttpExchange ex) throws IOException {
        String pg;
        boolean ok;
        try (Connection c = db.getConnection(); Statement s = c.createStatement()) {
            s.execute("SELECT 1");
            pg = "ok";
            ok = true;
        } catch (SQLException e) {
            pg = "down: " + e.getMessage();
            ok = false;
        }
        Map<String, Object> checks = new LinkedHashMap<>();
        checks.put("postgres", pg);
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("ok", ok);
        out.put("checks", checks);
        Web.json(ex, ok ? 200 : 503, Web.toJson(out));
    }

    // ---------------------------------------------------------------- pages

    private void home(HttpExchange ex) throws IOException, SQLException {
        Session s = session(ex);
        if (s != null) {
            Web.redirect(ex, "/profile");
            return;
        }
        long members;
        try (Connection c = db.getConnection(); Statement st = c.createStatement();
             ResultSet rs = st.executeQuery("SELECT count(*) FROM users")) {
            rs.next();
            members = rs.getLong(1);
        }
        Web.html(ex, 200, page("Welcome", null, """
            <section class="hero">
              <h1>One Globex account for every Globex app</h1>
              <p>Sign in once and use the same identity across the platform. Services check who you are
                 through a small JSON API.</p>
              <p class="actions"><a class="btn" href="/signup">Create an account</a>
                 <a class="btn secondary" href="/login">Sign in</a></p>
              <p class="muted">%d member%s so far.</p>
            </section>
            <section class="card">
              <h2>For developers</h2>
              <pre>curl -X POST $ACCOUNTS_URL/api/login \\
  -H 'content-type: application/json' \\
  -d '{"email":"you@globex.example","password":"…"}'
# → {"token":"…","expires_at":"…","user":{…}}

curl $ACCOUNTS_URL/api/me -H "authorization: Bearer $TOKEN"</pre>
            </section>
            """.formatted(members, members == 1 ? "" : "s")));
    }

    private void signupPage(HttpExchange ex, String error, String email, String name) throws IOException {
        Web.html(ex, error == null ? 200 : 400, page("Create account", null, """
            <section class="card narrow">
              <h1>Create your account</h1>
              %s
              <form method="post" action="/signup">
                <label>Name<input name="name" value="%s" required maxlength="80" autocomplete="name"></label>
                <label>Email<input type="email" name="email" value="%s" required maxlength="254" autocomplete="email"></label>
                <label>Password<input type="password" name="password" required minlength="8" maxlength="200" autocomplete="new-password"></label>
                <label>Confirm password<input type="password" name="confirm" required minlength="8" maxlength="200" autocomplete="new-password"></label>
                <button class="btn" type="submit">Create account</button>
              </form>
              <p class="muted">Already have one? <a href="/login">Sign in</a>. The first person to sign up becomes the administrator.</p>
            </section>
            """.formatted(alert(error), esc(name), esc(email))));
    }

    private void signup(HttpExchange ex) throws IOException, SQLException {
        Map<String, String> f = Web.form(Web.body(ex));
        String name = f.getOrDefault("name", "").strip();
        String email = f.getOrDefault("email", "").strip().toLowerCase();
        String password = f.getOrDefault("password", "");
        String confirm = f.getOrDefault("confirm", "");
        String error = null;
        if (name.isEmpty() || name.length() > 80) error = "Please enter your name (up to 80 characters).";
        else if (!EMAIL.matcher(email).matches() || email.length() > 254) error = "That doesn't look like an email address.";
        else if (password.length() < 8) error = "Passwords need at least 8 characters.";
        else if (password.length() > 200) error = "Passwords can be at most 200 characters.";
        else if (!password.equals(confirm)) error = "The two passwords don't match.";
        if (error != null) {
            signupPage(ex, error, email, name);
            return;
        }
        String hash = Crypto.hashPassword(password);
        long userId;
        try (Connection c = db.getConnection()) {
            c.setAutoCommit(false);
            try {
                // Serialize sign-ups so exactly one "first user" becomes admin.
                try (Statement st = c.createStatement()) {
                    st.execute("SELECT pg_advisory_xact_lock(7240001)");
                }
                try (PreparedStatement ps = c.prepareStatement("""
                        INSERT INTO users (email, name, password_hash, is_admin, last_login_at)
                        VALUES (?, ?, ?, NOT EXISTS (SELECT 1 FROM users WHERE is_admin), now())
                        ON CONFLICT (email) DO NOTHING RETURNING id""")) {
                    ps.setString(1, email);
                    ps.setString(2, name);
                    ps.setString(3, hash);
                    try (ResultSet rs = ps.executeQuery()) {
                        if (!rs.next()) {
                            c.rollback();
                            signupPage(ex, "An account with that email already exists. Try signing in.", email, name);
                            return;
                        }
                        userId = rs.getLong(1);
                    }
                }
                c.commit();
            } catch (SQLException e) {
                c.rollback();
                throw e;
            }
        }
        startWebSession(ex, userId);
        Web.redirect(ex, "/profile?ok=welcome");
    }

    private void loginPage(HttpExchange ex, String error, String email) throws IOException {
        Web.html(ex, error == null ? 200 : 401, page("Sign in", null, """
            <section class="card narrow">
              <h1>Sign in</h1>
              %s
              <form method="post" action="/login">
                <label>Email<input type="email" name="email" value="%s" required autocomplete="username"></label>
                <label>Password<input type="password" name="password" required autocomplete="current-password"></label>
                <button class="btn" type="submit">Sign in</button>
              </form>
              <p class="muted">New here? <a href="/signup">Create an account</a>.</p>
            </section>
            """.formatted(alert(error), esc(email))));
    }

    private void login(HttpExchange ex) throws IOException, SQLException {
        Map<String, String> f = Web.form(Web.body(ex));
        String email = f.getOrDefault("email", "").strip().toLowerCase();
        String password = f.getOrDefault("password", "");
        if (throttled(email)) {
            loginPage(ex, "Too many failed attempts for this email. Wait a few minutes and try again.", email);
            return;
        }
        Long id = authenticate(email, password);
        if (id == null) {
            loginPage(ex, "Wrong email or password.", email);
            return;
        }
        startWebSession(ex, id);
        Web.redirect(ex, "/profile");
    }

    private void logout(HttpExchange ex) throws IOException, SQLException {
        Session s = session(ex);
        Map<String, String> f = Web.form(Web.body(ex));
        if (s != null && csrfOk(s, f)) {
            deleteSession(s.token());
        }
        ex.getResponseHeaders().add("Set-Cookie", COOKIE + "=; Path=/; Max-Age=0; HttpOnly; SameSite=Lax" + (Web.secure(ex) ? "; Secure" : ""));
        Web.redirect(ex, "/login");
    }

    private void profile(HttpExchange ex) throws IOException, SQLException {
        Session s = requireSession(ex);
        if (s == null) return;
        String ok = Web.form(ex.getRequestURI().getRawQuery()).get("ok");
        String notice = switch (ok == null ? "" : ok) {
            case "welcome" -> s.user().admin()
                ? "Welcome to Globex! You're the first member, so you're the administrator."
                : "Welcome to Globex! Your account is ready.";
            case "name" -> "Your name was updated.";
            case "password" -> "Your password was changed. Other sessions and API tokens were signed out.";
            default -> null;
        };
        int web = 0, api = 0;
        try (Connection c = db.getConnection(); PreparedStatement ps = c.prepareStatement(
                "SELECT kind, count(*) FROM sessions WHERE user_id = ? AND expires_at > now() GROUP BY kind")) {
            ps.setLong(1, s.user().id());
            try (ResultSet rs = ps.executeQuery()) {
                while (rs.next()) {
                    if (rs.getString(1).equals("web")) web = rs.getInt(2);
                    else api = rs.getInt(2);
                }
            }
        }
        User u = s.user();
        Web.html(ex, 200, page("Your profile", s, """
            %s
            <section class="card">
              <div class="profile-head">
                <div class="avatar" aria-hidden="true">%s</div>
                <div><h1>%s</h1><p class="muted">%s</p></div>
              </div>
              <dl class="facts">
                <div><dt>Role</dt><dd>%s</dd></div>
                <div><dt>Member since</dt><dd>%s</dd></div>
                <div><dt>Signed-in browsers</dt><dd>%d</dd></div>
                <div><dt>Active API tokens</dt><dd>%d</dd></div>
              </dl>
            </section>
            <section class="card">
              <h2>Edit profile</h2>
              <form method="post" action="/profile">
                <input type="hidden" name="csrf" value="%s">
                <label>Name<input name="name" value="%s" required maxlength="80"></label>
                <button class="btn" type="submit">Save</button>
              </form>
            </section>
            """.formatted(notice == null ? "" : "<p class=\"notice\">" + esc(notice) + "</p>",
                esc(initials(u.name())), esc(u.name()), esc(u.email()),
                u.admin() ? "<span class=\"badge\">Administrator</span>" : "Member",
                esc(u.createdAt().format(DATE)), web, api, csrf(s), esc(u.name()))));
    }

    private void updateProfile(HttpExchange ex) throws IOException, SQLException {
        Session s = requireSession(ex);
        if (s == null) return;
        Map<String, String> f = Web.form(Web.body(ex));
        if (!csrfOk(s, f)) {
            forbidden(ex, s, "Your form expired. Go back, reload the page and try again.");
            return;
        }
        String name = f.getOrDefault("name", "").strip();
        if (name.isEmpty() || name.length() > 80) {
            Web.html(ex, 400, page("Your profile", s, alert("Please enter a name of up to 80 characters.") + "<p><a href=\"/profile\">Back to your profile</a></p>"));
            return;
        }
        try (Connection c = db.getConnection(); PreparedStatement ps = c.prepareStatement("UPDATE users SET name = ? WHERE id = ?")) {
            ps.setString(1, name);
            ps.setLong(2, s.user().id());
            ps.executeUpdate();
        }
        Web.redirect(ex, "/profile?ok=name");
    }

    private void passwordPage(HttpExchange ex, String error) throws IOException, SQLException {
        Session s = requireSession(ex);
        if (s == null) return;
        Web.html(ex, error == null ? 200 : 400, page("Change password", s, """
            <section class="card narrow">
              <h1>Change password</h1>
              %s
              <form method="post" action="/password">
                <input type="hidden" name="csrf" value="%s">
                <input type="hidden" name="username" value="%s" autocomplete="username">
                <label>Current password<input type="password" name="current" required autocomplete="current-password"></label>
                <label>New password<input type="password" name="password" required minlength="8" maxlength="200" autocomplete="new-password"></label>
                <label>Confirm new password<input type="password" name="confirm" required minlength="8" maxlength="200" autocomplete="new-password"></label>
                <button class="btn" type="submit">Change password</button>
              </form>
              <p class="muted">Changing your password signs out your other browsers and revokes your API tokens.</p>
            </section>
            """.formatted(alert(error), csrf(s), esc(s.user().email()))));
    }

    private void changePassword(HttpExchange ex) throws IOException, SQLException {
        Session s = requireSession(ex);
        if (s == null) return;
        Map<String, String> f = Web.form(Web.body(ex));
        if (!csrfOk(s, f)) {
            forbidden(ex, s, "Your form expired. Go back, reload the page and try again.");
            return;
        }
        String current = f.getOrDefault("current", "");
        String password = f.getOrDefault("password", "");
        String confirm = f.getOrDefault("confirm", "");
        String stored;
        try (Connection c = db.getConnection(); PreparedStatement ps = c.prepareStatement("SELECT password_hash FROM users WHERE id = ?")) {
            ps.setLong(1, s.user().id());
            try (ResultSet rs = ps.executeQuery()) {
                rs.next();
                stored = rs.getString(1);
            }
        }
        String error = null;
        if (!Crypto.verifyPassword(current, stored)) error = "Your current password is not correct.";
        else if (password.length() < 8) error = "Passwords need at least 8 characters.";
        else if (password.length() > 200) error = "Passwords can be at most 200 characters.";
        else if (!password.equals(confirm)) error = "The two new passwords don't match.";
        else if (password.equals(current)) error = "Pick a password different from your current one.";
        if (error != null) {
            passwordPage(ex, error);
            return;
        }
        String hash = Crypto.hashPassword(password);
        try (Connection c = db.getConnection()) {
            c.setAutoCommit(false);
            try (PreparedStatement up = c.prepareStatement("UPDATE users SET password_hash = ? WHERE id = ?");
                 PreparedStatement del = c.prepareStatement("DELETE FROM sessions WHERE user_id = ? AND token_hash <> ?")) {
                up.setString(1, hash);
                up.setLong(2, s.user().id());
                up.executeUpdate();
                del.setLong(1, s.user().id());
                del.setString(2, Crypto.sha256(s.token()));
                del.executeUpdate();
                c.commit();
            } catch (SQLException e) {
                c.rollback();
                throw e;
            }
        }
        Web.redirect(ex, "/profile?ok=password");
    }

    private void admin(HttpExchange ex) throws IOException, SQLException {
        Session s = requireSession(ex);
        if (s == null) return;
        if (!s.user().admin()) {
            forbidden(ex, s, "Only administrators can see the member list.");
            return;
        }
        StringBuilder rows = new StringBuilder();
        int count = 0;
        try (Connection c = db.getConnection(); Statement st = c.createStatement();
             ResultSet rs = st.executeQuery("""
                 SELECT u.id, u.email, u.name, u.is_admin, u.created_at, u.last_login_at, u.password_hash = '!' AS sample,
                        (SELECT count(*) FROM sessions x WHERE x.user_id = u.id AND x.expires_at > now()) AS sessions
                 FROM users u ORDER BY u.created_at DESC, u.id DESC LIMIT 500""")) {
            while (rs.next()) {
                count++;
                OffsetDateTime last = rs.getObject("last_login_at", OffsetDateTime.class);
                String tags = (rs.getBoolean("is_admin") ? " <span class=\"badge\">Admin</span>" : "")
                    + (rs.getBoolean("sample") ? " <span class=\"badge muted-badge\">Sample</span>" : "")
                    + (rs.getLong("id") == s.user().id() ? " <span class=\"badge muted-badge\">You</span>" : "");
                rows.append("<tr><td data-label=\"Member\"><strong>").append(esc(rs.getString("name"))).append("</strong>").append(tags)
                    .append("<br><span class=\"muted\">").append(esc(rs.getString("email"))).append("</span></td>")
                    .append("<td data-label=\"Joined\">").append(esc(rs.getObject("created_at", OffsetDateTime.class).format(DATE))).append("</td>")
                    .append("<td data-label=\"Last sign-in\">").append(last == null ? "<span class=\"muted\">never</span>" : esc(last.format(DATETIME))).append("</td>")
                    .append("<td data-label=\"Sessions\">").append(rs.getLong("sessions")).append("</td></tr>");
            }
        }
        Web.html(ex, 200, page("Members", s, """
            <section class="card">
              <h1>Members <span class="muted">(%d)</span></h1>
              <p class="muted">Sample members were added when the database was empty; they can't sign in.</p>
              %s
            </section>
            """.formatted(count, count == 0
                ? "<p class=\"empty\">No members yet.</p>"
                : "<table class=\"users\"><thead><tr><th>Member</th><th>Joined</th><th>Last sign-in</th><th>Sessions</th></tr></thead><tbody>" + rows + "</tbody></table>")));
    }

    private void forbidden(HttpExchange ex, Session s, String message) throws IOException {
        Web.html(ex, 403, page("Not allowed", s, "<section class=\"card\"><h1>Not allowed</h1><p>" + esc(message) + "</p><p><a href=\"/profile\">Back to your profile</a></p></section>"));
    }

    // ---------------------------------------------------------------- JSON API

    private void apiLogin(HttpExchange ex) throws IOException, SQLException {
        String body = Web.body(ex);
        String ct = ex.getRequestHeaders().getFirst("Content-Type");
        String email, password;
        if (ct != null && ct.toLowerCase().startsWith("application/json")) {
            Object parsed;
            try {
                parsed = Web.parseJson(body);
            } catch (IllegalArgumentException e) {
                apiError(ex, 400, "invalid JSON: " + e.getMessage());
                return;
            }
            if (!(parsed instanceof Map<?, ?> m)) {
                apiError(ex, 400, "expected a JSON object with email and password");
                return;
            }
            email = m.get("email") instanceof String e ? e : "";
            password = m.get("password") instanceof String p ? p : "";
        } else {
            Map<String, String> f = Web.form(body);
            email = f.getOrDefault("email", "");
            password = f.getOrDefault("password", "");
        }
        email = email.strip().toLowerCase();
        if (email.isEmpty() || password.isEmpty()) {
            apiError(ex, 400, "email and password are required");
            return;
        }
        if (throttled(email)) {
            apiError(ex, 429, "too many failed attempts; try again later");
            return;
        }
        Long id = authenticate(email, password);
        if (id == null) {
            apiError(ex, 401, "wrong email or password");
            return;
        }
        String token = Crypto.token();
        OffsetDateTime expires = createSession(id, token, "api", ex.getRequestHeaders().getFirst("User-Agent"), API_TOKEN);
        User u = userById(id);
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("token", token);
        out.put("token_type", "Bearer");
        out.put("expires_at", expires.toString());
        out.put("user", userJson(u));
        Web.json(ex, 200, Web.toJson(out));
    }

    private void apiMe(HttpExchange ex) throws IOException, SQLException {
        Session s = bearer(ex);
        if (s == null) {
            ex.getResponseHeaders().set("WWW-Authenticate", "Bearer");
            apiError(ex, 401, "missing or invalid bearer token");
            return;
        }
        Web.json(ex, 200, Web.toJson(userJson(s.user())));
    }

    private void apiLogout(HttpExchange ex) throws IOException, SQLException {
        Session s = bearer(ex);
        if (s == null) {
            apiError(ex, 401, "missing or invalid bearer token");
            return;
        }
        deleteSession(s.token());
        Web.json(ex, 200, "{\"ok\":true}");
    }

    private static Map<String, Object> userJson(User u) {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("id", u.id());
        m.put("email", u.email());
        m.put("name", u.name());
        m.put("admin", u.admin());
        m.put("created_at", u.createdAt().toString());
        return m;
    }

    private static void apiError(HttpExchange ex, int status, String message) throws IOException {
        Web.json(ex, status, Web.toJson(Map.of("error", message)));
    }

    // ---------------------------------------------------------------- auth plumbing

    /** Returns the user id when the password matches; records failures for throttling. */
    private Long authenticate(String email, String password) throws SQLException {
        Long id = null;
        String stored = null;
        try (Connection c = db.getConnection(); PreparedStatement ps = c.prepareStatement("SELECT id, password_hash FROM users WHERE email = ?")) {
            ps.setString(1, email);
            try (ResultSet rs = ps.executeQuery()) {
                if (rs.next()) {
                    id = rs.getLong(1);
                    stored = rs.getString(2);
                }
            }
        }
        boolean ok;
        if (id == null) {
            Crypto.burn(password);
            ok = false;
        } else {
            ok = Crypto.verifyPassword(password, stored);
        }
        if (!ok) {
            failures.computeIfAbsent(email, k -> new ArrayDeque<>());
            Deque<Long> d = failures.get(email);
            synchronized (d) { d.addLast(System.currentTimeMillis()); }
            return null;
        }
        failures.remove(email);
        try (Connection c = db.getConnection(); PreparedStatement ps = c.prepareStatement("UPDATE users SET last_login_at = now() WHERE id = ?")) {
            ps.setLong(1, id);
            ps.executeUpdate();
        }
        return id;
    }

    /** 10 failures within 15 minutes locks the email out until the oldest one ages out. */
    private boolean throttled(String email) {
        Deque<Long> d = failures.get(email);
        if (d == null) return false;
        long cutoff = System.currentTimeMillis() - Duration.ofMinutes(15).toMillis();
        synchronized (d) {
            while (!d.isEmpty() && d.peekFirst() < cutoff) d.pollFirst();
            if (d.isEmpty()) failures.remove(email, d);
            return d.size() >= 10;
        }
    }

    private void startWebSession(HttpExchange ex, long userId) throws SQLException {
        String token = Crypto.token();
        createSession(userId, token, "web", ex.getRequestHeaders().getFirst("User-Agent"), WEB_SESSION);
        ex.getResponseHeaders().add("Set-Cookie", COOKIE + "=" + token + "; Path=/; Max-Age=" + WEB_SESSION.toSeconds()
            + "; HttpOnly; SameSite=Lax" + (Web.secure(ex) ? "; Secure" : ""));
    }

    private OffsetDateTime createSession(long userId, String token, String kind, String userAgent, Duration ttl) throws SQLException {
        try (Connection c = db.getConnection(); PreparedStatement ps = c.prepareStatement(
                "INSERT INTO sessions (token_hash, user_id, kind, user_agent, expires_at) VALUES (?, ?, ?, ?, now() + ?::interval) RETURNING expires_at")) {
            ps.setString(1, Crypto.sha256(token));
            ps.setLong(2, userId);
            ps.setString(3, kind);
            ps.setString(4, userAgent == null ? null : userAgent.substring(0, Math.min(200, userAgent.length())));
            ps.setString(5, ttl.toSeconds() + " seconds");
            try (ResultSet rs = ps.executeQuery()) {
                rs.next();
                return rs.getObject(1, OffsetDateTime.class);
            }
        }
    }

    private void deleteSession(String token) throws SQLException {
        try (Connection c = db.getConnection(); PreparedStatement ps = c.prepareStatement("DELETE FROM sessions WHERE token_hash = ?")) {
            ps.setString(1, Crypto.sha256(token));
            ps.executeUpdate();
        }
    }

    private Session session(HttpExchange ex) throws SQLException {
        String token = Web.cookies(ex).get(COOKIE);
        return token == null || token.isEmpty() ? null : lookup(token, "web");
    }

    private Session bearer(HttpExchange ex) throws SQLException {
        String h = ex.getRequestHeaders().getFirst("Authorization");
        if (h == null || !h.regionMatches(true, 0, "Bearer ", 0, 7)) return null;
        String token = h.substring(7).strip();
        return token.isEmpty() ? null : lookup(token, "api");
    }

    private Session lookup(String token, String kind) throws SQLException {
        try (Connection c = db.getConnection(); PreparedStatement ps = c.prepareStatement("""
                SELECT u.id, u.email, u.name, u.is_admin, u.created_at, u.last_login_at
                FROM sessions s JOIN users u ON u.id = s.user_id
                WHERE s.token_hash = ? AND s.kind = ? AND s.expires_at > now()""")) {
            ps.setString(1, Crypto.sha256(token));
            ps.setString(2, kind);
            try (ResultSet rs = ps.executeQuery()) {
                return rs.next() ? new Session(readUser(rs), token) : null;
            }
        }
    }

    private User userById(long id) throws SQLException {
        try (Connection c = db.getConnection(); PreparedStatement ps = c.prepareStatement(
                "SELECT id, email, name, is_admin, created_at, last_login_at FROM users WHERE id = ?")) {
            ps.setLong(1, id);
            try (ResultSet rs = ps.executeQuery()) {
                rs.next();
                return readUser(rs);
            }
        }
    }

    private static User readUser(ResultSet rs) throws SQLException {
        return new User(rs.getLong(1), rs.getString(2), rs.getString(3), rs.getBoolean(4),
            rs.getObject(5, OffsetDateTime.class), rs.getObject(6, OffsetDateTime.class));
    }

    /** Redirects to /login (and returns null) when nobody is signed in. */
    private Session requireSession(HttpExchange ex) throws SQLException, IOException {
        Session s = session(ex);
        if (s == null) Web.redirect(ex, "/login");
        return s;
    }

    private String csrf(Session s) {
        return Crypto.hmac(secret, "csrf:" + s.token());
    }

    private boolean csrfOk(Session s, Map<String, String> form) {
        return Crypto.constantEquals(csrf(s), form.get("csrf"));
    }

    // ---------------------------------------------------------------- layout

    private static String initials(String name) {
        StringBuilder b = new StringBuilder();
        for (String part : name.strip().split("\\s+")) {
            if (!part.isEmpty() && b.length() < 2) b.appendCodePoint(Character.toUpperCase(part.codePointAt(0)));
        }
        return b.isEmpty() ? "?" : b.toString();
    }

    private static String alert(String error) {
        return error == null ? "" : "<p class=\"alert\" role=\"alert\">" + esc(error) + "</p>";
    }

    private String page(String title, Session s, String content) {
        StringBuilder nav = new StringBuilder();
        if (s == null) {
            nav.append("<a href=\"/login\">Sign in</a><a href=\"/signup\">Sign up</a>");
        } else {
            nav.append("<a href=\"/profile\">Profile</a><a href=\"/password\">Password</a>");
            if (s.user().admin()) nav.append("<a href=\"/admin\">Members</a>");
            nav.append("<form method=\"post\" action=\"/logout\"><input type=\"hidden\" name=\"csrf\" value=\"")
               .append(csrf(s)).append("\"><button type=\"submit\" class=\"link\">Sign out</button></form>");
        }
        return """
            <!doctype html>
            <html lang="en">
            <head>
            <meta charset="utf-8">
            <meta name="viewport" content="width=device-width, initial-scale=1">
            <title>%s · Globex Accounts</title>
            <style>
            :root{--brand:#7c3aed;--brand-dark:#5b21b6;--brand-soft:#f3e8ff;--ink:#1f1530;--muted:#6b6280;--line:#e7e1f0;--bg:#faf8fd;--card:#fff;--err:#b42318;--err-bg:#fef3f2;--ok:#05603a;--ok-bg:#ecfdf3}
            @media (prefers-color-scheme:dark){:root{--brand:#a78bfa;--brand-dark:#c4b5fd;--brand-soft:#2e1f4d;--ink:#ede9f6;--muted:#a59cb8;--line:#33294a;--bg:#140f1f;--card:#1d1630;--err:#fda29b;--err-bg:#3a1513;--ok:#75e0a7;--ok-bg:#0f2f22}}
            *{box-sizing:border-box}
            body{margin:0;font:16px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;color:var(--ink);background:var(--bg)}
            header{background:#7c3aed;color:#fff}
            .bar{max-width:880px;margin:0 auto;padding:12px 16px;display:flex;align-items:center;gap:16px;flex-wrap:wrap}
            .logo{font-weight:700;color:#fff;text-decoration:none;font-size:18px;display:flex;align-items:center;gap:8px}
            .logo span{display:inline-grid;place-items:center;width:28px;height:28px;border-radius:8px;background:#fff;color:#7c3aed;font-weight:800}
            nav{margin-left:auto;display:flex;gap:14px;align-items:center;flex-wrap:wrap}
            nav a,nav .link{color:#fff;text-decoration:none;opacity:.9;font:inherit;background:none;border:0;padding:0;cursor:pointer}
            nav a:hover,nav .link:hover{opacity:1;text-decoration:underline}
            nav form{margin:0}
            main{max-width:880px;margin:0 auto;padding:24px 16px 48px}
            h1{font-size:26px;line-height:1.2;margin:0 0 12px}
            h2{font-size:19px;margin:0 0 12px}
            a{color:var(--brand)}
            .card{background:var(--card);border:1px solid var(--line);border-radius:14px;padding:22px;margin-bottom:18px}
            .narrow{max-width:440px;margin-left:auto;margin-right:auto}
            .hero{padding:24px 0 12px}
            .hero h1{font-size:32px}
            .actions{display:flex;gap:10px;flex-wrap:wrap}
            label{display:block;font-weight:600;font-size:14px;margin-bottom:14px}
            input{display:block;width:100%%;margin-top:6px;padding:10px 12px;font:inherit;border:1px solid var(--line);border-radius:10px;background:var(--bg);color:var(--ink)}
            input:focus{outline:2px solid var(--brand);outline-offset:1px;border-color:transparent}
            .btn{display:inline-block;background:#7c3aed;color:#fff;border:0;border-radius:10px;padding:10px 18px;font:inherit;font-weight:600;text-decoration:none;cursor:pointer}
            .btn:hover{background:#6d28d9}
            .btn.secondary{background:transparent;color:var(--brand);border:1px solid var(--brand)}
            .muted{color:var(--muted)}
            .alert{background:var(--err-bg);color:var(--err);padding:10px 14px;border-radius:10px}
            .notice{background:var(--ok-bg);color:var(--ok);padding:10px 14px;border-radius:10px}
            .badge{display:inline-block;background:var(--brand-soft);color:var(--brand-dark);font-size:12px;font-weight:700;padding:2px 8px;border-radius:999px;vertical-align:middle}
            .muted-badge{background:var(--line);color:var(--muted)}
            pre{background:#1f1530;color:#e9e3f5;padding:14px;border-radius:10px;overflow:auto;font-size:13px}
            .profile-head{display:flex;gap:16px;align-items:center;margin-bottom:12px}
            .profile-head h1{margin:0}.profile-head p{margin:0}
            .avatar{width:56px;height:56px;border-radius:50%%;background:#7c3aed;color:#fff;display:grid;place-items:center;font-weight:700;font-size:20px;flex:none}
            .facts{display:grid;grid-template-columns:repeat(auto-fit,minmax(160px,1fr));gap:12px;margin:0}
            .facts div{background:var(--bg);border-radius:10px;padding:10px 12px}
            dt{font-size:13px;color:var(--muted)}dd{margin:0;font-weight:600}
            table.users{width:100%%;border-collapse:collapse}
            .users th,.users td{text-align:left;padding:10px 8px;border-bottom:1px solid var(--line);vertical-align:top}
            .users th{font-size:13px;color:var(--muted);font-weight:600}
            .empty{color:var(--muted);text-align:center;padding:24px}
            @media (max-width:600px){
              .users thead{display:none}.users tr{display:block;border-bottom:1px solid var(--line);padding:8px 0}
              .users td{display:flex;justify-content:space-between;gap:12px;border:0;padding:4px 0}
              .users td::before{content:attr(data-label);color:var(--muted);font-size:13px}
              .users td:first-child{display:block}.users td:first-child::before{content:none}
              .hero h1{font-size:26px}
            }
            </style>
            </head>
            <body>
            <header><div class="bar"><a class="logo" href="/"><span>G</span>Globex Accounts</a><nav>%s</nav></div></header>
            <main>
            %s
            </main>
            </body>
            </html>
            """.formatted(esc(title), nav, content);
    }
}
