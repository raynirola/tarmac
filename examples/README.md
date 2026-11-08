# Examples

One small app per runtime tarmac builds. Apps listen on `$PORT` and answer with a page naming their runtime. Everything but `docker-hello` (its own `Dockerfile`) is built by [Railpack](https://railpack.com)'s auto-detection, from the files listed. Deploy one with `tarmac deploy examples/<name>`; `just seed` deploys them all (see the README's Demo data).

| Example | Runtime | Railpack detects it by | Starts with |
|---|---|---|---|
| `node-hello` | Node | `package.json` | `npm run start` |
| `node-db` | Node, Postgres and Redis/Valkey clients | `package.json` | `npm run start`; uses `DATABASE_URL` and `REDIS_URL` when set |
| `node-files` | Node, writing to a volume | `package.json` | `npm run start`; counts visits in `$DATA_DIR` (attach a volume at `/data`) |
| `bun-hello` | Bun | `package.json` with `"packageManager": "bun@…"` | `bun run server.ts` |
| `deno-hello` | Deno | `deno.json` | `deno run main.ts` |
| `python-flask` | Python, Flask | `requirements.txt` naming Flask, `main.py` with `app` | gunicorn |
| `python-fastapi` | Python, FastAPI | `requirements.txt` naming FastAPI, `main.py` with `app` | uvicorn |
| `go-hello` | Go | `go.mod` | the built binary |
| `ruby-hello` | Ruby, plain Rack | `Gemfile`, `config.ru` | `bundle exec rackup` (WEBrick, so nothing compiles) |
| `rust-hello` | Rust, standard library only | `Cargo.toml`, `Cargo.lock` | the release binary |
| `java-hello` | Java 21, the JDK's `HttpServer` | `pom.xml` (no dependencies) | `java -jar target/*.jar` |
| `elixir-hello` | Elixir, OTP's `:gen_tcp` | `mix.exs`, `mix.lock` (empty: no dependencies) | the `mix release` |
| `dotnet-hello` | .NET 8, minimal ASP.NET | `dotnet-hello.csproj` | the published app |
| `php-hello` | PHP | `index.php` | Railpack's PHP server (FrankenPHP) |
| `static-site` | Static HTML | `index.html` | Caddy |
| `docker-hello` | Any, from a `Dockerfile` | `Dockerfile` (Railpack isn't used) | `python -m http.server $PORT` |
| `node-worker` | Node worker: no HTTP, logs every few seconds | `package.json` | `npm run start`; deploy with `--worker` |
| `cron-job` | Python scheduled job: runs and exits | `main.py` | `python main.py`; create the service with `--cron` first |

`elixir-hello` serves HTTP with OTP alone so it has no dependencies: a Plug or Phoenix app needs its `mix.lock` committed, which Railpack requires.
