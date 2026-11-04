const http = require("node:http");

const port = process.env.PORT || 3000;

http
  .createServer((req, res) => {
    res.writeHead(200, { "Content-Type": "text/html" });
    res.end(`<h1>Hello from Node ${process.version}</h1><p>Deployed on neocloud.</p>`);
  })
  .listen(port, () => console.log(`listening on ${port}`));
