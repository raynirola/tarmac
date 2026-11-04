// Uses whichever databases are attached: Postgres via DATABASE_URL, Redis/Valkey via REDIS_URL.
const http = require("node:http");
const { Pool } = require("pg");
const { createClient } = require("redis");

const port = process.env.PORT || 3000;
const pg = process.env.DATABASE_URL ? new Pool({ connectionString: process.env.DATABASE_URL }) : null;
const redis = process.env.REDIS_URL ? createClient({ url: process.env.REDIS_URL }) : null;

async function main() {
  if (pg) await pg.query("CREATE TABLE IF NOT EXISTS visits (id serial PRIMARY KEY, at timestamptz NOT NULL DEFAULT now())");
  if (redis) await redis.connect();

  http
    .createServer(async (req, res) => {
      if (req.url !== "/") return res.writeHead(404).end();
      try {
        const lines = [];
        if (pg) {
          await pg.query("INSERT INTO visits DEFAULT VALUES");
          const { rows } = await pg.query("SELECT count(*)::int AS n FROM visits");
          const { rows: v } = await pg.query("SHOW server_version");
          lines.push(`Postgres ${v[0].server_version}: ${rows[0].n} visits stored`);
        }
        if (redis) lines.push(`Redis: counter is ${await redis.incr("hits")}`);
        if (!lines.length) lines.push("No database attached. Try: tarmac db create postgres --attach node-db");
        res.writeHead(200, { "Content-Type": "text/html" });
        res.end(`<h1>node-db</h1><ul>${lines.map((l) => `<li>${l}</li>`).join("")}</ul>`);
      } catch (err) {
        console.error(err);
        res.writeHead(500).end(String(err));
      }
    })
    .listen(port, () => console.log(`listening on ${port}`));
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
