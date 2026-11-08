# Globex Accounts (Java 21)

A user-accounts service for the Globex workspace: sign up, sign in, sessions, profile, change
password, an admin member list, and a small JSON API other services use to check who someone is.
It runs on the JDK's built-in HttpServer, uses the PostgreSQL JDBC driver with HikariCP, and is built
into one runnable jar (`target/accounts.jar`, made by maven-shade).

Passwords are hashed with PBKDF2-HMAC-SHA512 (210,000 iterations, random salt). Session cookies are
`HttpOnly; SameSite=Lax`, and also `Secure` when the request came in over https (`X-Forwarded-Proto: https`).
Session and API tokens are stored only as SHA-256 hashes. Signed-in forms carry a CSRF token. After 10
failed sign-ins in 15 minutes, that email is locked out until the oldest failure is 15 minutes old.

## Pages

| Path | What |
|---|---|
| `GET /` | Landing page (redirects to `/profile` when signed in) |
| `GET/POST /signup` | Create an account. The first person to sign up becomes the administrator |
| `GET/POST /login` | Sign in |
| `POST /logout` | Sign out |
| `GET/POST /profile` | Your profile: role, member since, session counts; edit your name |
| `GET/POST /password` | Change password. This signs out your other browsers and revokes your API tokens |
| `GET /admin` | Member list (administrators only) |

## JSON API

| Endpoint | What |
|---|---|
| `POST /api/login` | Body `{"email","password"}` (JSON or form). Returns `{"token","token_type":"Bearer","expires_at","user"}`. Tokens last 30 days |
| `GET /api/me` | `Authorization: Bearer <token>`. Returns `{"id","email","name","admin","created_at"}`, or 401 |
| `POST /api/logout` | Revokes the bearer token |
| `GET /healthz` | `{"ok":true,"checks":{"postgres":"ok"}}`, or 503 when Postgres is down |

## Environment

| Variable | Required | Notes |
|---|---|---|
| `DATABASE_URL` | yes | `postgres://user:pass@host:5432/db`: map it to the postgres engine's `DATABASE_URL`. The app turns it into a JDBC URL plus user and password. Don't point it at the pgbouncer URL, because JDBC uses prepared statements |
| `SESSION_SECRET` | no | Signs CSRF tokens. If it isn't set, a random one is made at boot, so forms left open across a restart need a reload |
| `PORT` | no | Default 8080 |
| `JAVA_OPTS` | no | Default (from `railpack.json`): `-Xmx128m -Xss512k -XX:+UseSerialGC …` for a 256 MB container |

No volume needed.

## Start and data

Railpack detects Maven and runs `java $JAVA_OPTS -jar target/*jar`. The thin jar is written to
`target/thin/`, so that glob matches only the fat jar. On start, the app retries Postgres for up to 90s,
creates the `users` and `sessions` tables if they're missing, and adds three sample members the first
time (when `users` is empty). Sample members can't sign in (their hash is `!`) and aren't admins.

Build locally without installing Maven:

```sh
docker run --rm -v "$PWD":/app -w /app maven:3-eclipse-temurin-21 mvn -B -DskipTests package
DATABASE_URL=postgres://… java -Xmx128m -jar target/accounts.jar
```
