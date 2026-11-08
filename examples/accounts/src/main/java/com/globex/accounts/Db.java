package com.globex.accounts;

import com.zaxxer.hikari.HikariConfig;
import com.zaxxer.hikari.HikariDataSource;

import java.net.URI;
import java.net.URLDecoder;
import java.nio.charset.StandardCharsets;
import java.sql.Connection;
import java.sql.ResultSet;
import java.sql.SQLException;
import java.sql.Statement;

/** Turns DATABASE_URL into a connection pool, waits for Postgres, creates the schema. */
final class Db {
    private Db() {}

    /** A JDBC URL plus credentials parsed from a postgres:// URL. */
    record Target(String jdbcUrl, String user, String password) {}

    /**
     * Parses postgres://user:pass@host:port/db?params into jdbc:postgresql://host:port/db?params
     * with the (URL-decoded) user and password split out, since JDBC can't take userinfo.
     */
    static Target parse(String url) {
        URI u = URI.create(url.trim());
        String scheme = u.getScheme();
        if (scheme == null || !(scheme.equals("postgres") || scheme.equals("postgresql"))) {
            throw new IllegalArgumentException("DATABASE_URL must start with postgres:// or postgresql://");
        }
        String user = null, password = null;
        String info = u.getRawUserInfo();
        if (info != null) {
            int colon = info.indexOf(':');
            user = decode(colon < 0 ? info : info.substring(0, colon));
            password = colon < 0 ? null : decode(info.substring(colon + 1));
        }
        String host = u.getHost();
        if (host == null) throw new IllegalArgumentException("DATABASE_URL has no host");
        if (host.contains(":") && !host.startsWith("[")) host = "[" + host + "]";
        int port = u.getPort() == -1 ? 5432 : u.getPort();
        String path = u.getRawPath() == null || u.getRawPath().isEmpty() ? "/postgres" : u.getRawPath();
        String jdbc = "jdbc:postgresql://" + host + ":" + port + path;
        if (u.getRawQuery() != null) jdbc += "?" + u.getRawQuery();
        return new Target(jdbc, user, password);
    }

    private static String decode(String s) {
        return URLDecoder.decode(s, StandardCharsets.UTF_8);
    }

    /** Builds the pool, retrying the first connection for up to ~90s while Postgres wakes up. */
    static HikariDataSource connect(String databaseUrl) throws InterruptedException {
        Target t = parse(databaseUrl);
        HikariConfig cfg = new HikariConfig();
        cfg.setJdbcUrl(t.jdbcUrl());
        if (t.user() != null) cfg.setUsername(t.user());
        if (t.password() != null) cfg.setPassword(t.password());
        cfg.setMaximumPoolSize(5);
        cfg.setMinimumIdle(1);
        cfg.setPoolName("accounts");
        cfg.setConnectionTimeout(5_000);
        cfg.setInitializationFailTimeout(-1); // don't fail construction; we probe below
        HikariDataSource ds = new HikariDataSource(cfg);

        long deadline = System.currentTimeMillis() + 90_000;
        int attempt = 0;
        while (true) {
            attempt++;
            try (Connection c = ds.getConnection(); Statement s = c.createStatement()) {
                s.execute("SELECT 1");
                System.out.println("connected to postgres (attempt " + attempt + ")");
                return ds;
            } catch (SQLException e) {
                if (System.currentTimeMillis() > deadline) {
                    ds.close();
                    throw new IllegalStateException("could not reach postgres within 90s: " + e.getMessage(), e);
                }
                System.out.println("waiting for postgres (attempt " + attempt + "): " + e.getMessage());
                Thread.sleep(2_000);
            }
        }
    }

    /** Creates tables idempotently and adds sample members the first time (users table empty). */
    static void migrate(HikariDataSource ds) throws SQLException {
        try (Connection c = ds.getConnection(); Statement s = c.createStatement()) {
            s.execute("""
                CREATE TABLE IF NOT EXISTS users (
                  id            BIGSERIAL PRIMARY KEY,
                  email         TEXT NOT NULL UNIQUE,
                  name          TEXT NOT NULL,
                  password_hash TEXT NOT NULL,
                  is_admin      BOOLEAN NOT NULL DEFAULT FALSE,
                  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
                  last_login_at TIMESTAMPTZ
                )""");
            s.execute("""
                CREATE TABLE IF NOT EXISTS sessions (
                  token_hash TEXT PRIMARY KEY,
                  user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
                  kind       TEXT NOT NULL CHECK (kind IN ('web','api')),
                  user_agent TEXT,
                  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
                  expires_at TIMESTAMPTZ NOT NULL
                )""");
            s.execute("CREATE INDEX IF NOT EXISTS sessions_user_idx ON sessions(user_id)");
            s.execute("DELETE FROM sessions WHERE expires_at < now()");

            try (ResultSet rs = s.executeQuery("SELECT count(*) FROM users")) {
                rs.next();
                if (rs.getLong(1) == 0) {
                    // Sample members so the admin list isn't empty. Their password hash is "!",
                    // which never verifies: nobody can sign in as them. They are not admins, so
                    // the first person to sign up still becomes the admin.
                    s.execute("""
                        INSERT INTO users (email, name, password_hash, created_at, last_login_at) VALUES
                          ('hank.scorpio@globex.example', 'Hank Scorpio', '!', now() - interval '41 days', now() - interval '2 days'),
                          ('mindy.simmons@globex.example', 'Mindy Simmons', '!', now() - interval '19 days', now() - interval '6 hours'),
                          ('frank.grimes@globex.example', 'Frank Grimes', '!', now() - interval '3 days', NULL)
                        ON CONFLICT (email) DO NOTHING""");
                    System.out.println("inserted sample members");
                }
            }
        }
    }
}
