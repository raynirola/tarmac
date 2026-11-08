// A Bun HTTP server: answers on $PORT.
const port = Number(process.env.PORT || 3000);

Bun.serve({
  port,
  fetch() {
    return new Response(`<h1>Hello from Bun ${Bun.version}</h1><p>Deployed on tarmac.</p>`, {
      headers: { "Content-Type": "text/html" },
    });
  },
});

console.log(`listening on ${port}`);
