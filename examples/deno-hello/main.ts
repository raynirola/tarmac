// A Deno HTTP server: answers on $PORT.
const port = Number(Deno.env.get("PORT") ?? 8000);

Deno.serve({ port }, () =>
  new Response(`<h1>Hello from Deno ${Deno.version.deno}</h1><p>Deployed on tarmac.</p>`, {
    headers: { "Content-Type": "text/html" },
  }));
