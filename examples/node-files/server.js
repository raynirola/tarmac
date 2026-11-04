// Counts visits in a file under $DATA_DIR (default /data). Attach a volume there and the
// count survives redeploys: tarmac volume add /data
const fs = require("node:fs");
const http = require("node:http");
const path = require("node:path");

const dir = process.env.DATA_DIR || "/data";
const file = path.join(dir, "visits.log");
fs.mkdirSync(dir, { recursive: true });

http
  .createServer((req, res) => {
    if (req.url === "/up") return res.writeHead(200).end("ok");
    if (req.url !== "/") return res.writeHead(404).end();
    fs.appendFileSync(file, new Date().toISOString() + "\n");
    const visits = fs.readFileSync(file, "utf8").trim().split("\n").length;
    res.writeHead(200, { "Content-Type": "text/html" });
    res.end(`<h1>${visits} visits</h1><p>Stored in ${file} (deployment ${process.env.HOSTNAME}).</p>`);
  })
  .listen(process.env.PORT || 3000);
