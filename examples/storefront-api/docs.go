package main

import (
	"html/template"
	"net/http"
)

var docsPage = template.Must(template.New("docs").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Acme Storefront API</title>
<style>
:root{--brand:#2563eb;--ink:#0f172a;--muted:#64748b;--line:#e2e8f0}
*{box-sizing:border-box}body{margin:0;font:16px/1.55 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;color:var(--ink);background:#f8fafc}
header{background:var(--brand);color:#fff;padding:20px 16px}header div,main{max-width:900px;margin:auto}header h1{margin:0;font-size:1.5rem}header p{margin:4px 0 0;opacity:.85}
main{padding:16px 16px 48px}h2{margin-top:2em;font-size:1.15rem}
.ep{background:#fff;border:1px solid var(--line);border-radius:12px;padding:12px 16px;margin:12px 0}
.ep h3{margin:0 0 4px;font-size:1rem;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;word-break:break-all}
.m{display:inline-block;min-width:58px;padding:1px 8px;border-radius:6px;font-size:.8rem;text-align:center;color:#fff;background:#16a34a;margin-right:6px}
.m.post{background:var(--brand)}.m.put{background:#d97706}.m.patch{background:#9333ea}
.lock{font-size:.75rem;color:#92400e;background:#fef3c7;border-radius:6px;padding:1px 6px;margin-left:6px;font-family:system-ui,sans-serif}
pre{background:#0f172a;color:#e2e8f0;padding:10px 12px;border-radius:8px;overflow-x:auto;font-size:.85rem;margin:8px 0 0}
code{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.9em}p code{background:#eff6ff;padding:1px 5px;border-radius:4px}
.note{background:#eff6ff;border:1px solid #bfdbfe;border-radius:10px;padding:10px 14px}
</style></head><body>
<header><div><h1>Acme Storefront API</h1><p>JSON over the shop's products and orders · images in S3</p></div></header>
<main>
<p class="note">Base URL: <code>{{.Base}}</code>. Money is in cents (<code>price_cents</code>, <code>total_cents</code>). Errors look like <code>{"error": "..."}</code>.
{{if .Protected}}Writes (marked <span class="lock">token</span>) need <code>Authorization: Bearer $API_TOKEN</code>.{{else}}<code>API_TOKEN</code> is not set, so writes are open to anyone who can reach this service.{{end}}</p>

<h2>Products</h2>
<div class="ep"><h3><span class="m">GET</span>/products</h3>List products. Filters: <code>category</code>, <code>q</code> (search), <code>in_stock=true</code>, <code>limit</code> (default 100).
<pre>curl '{{.Base}}/products?category=Kitchen&amp;q=knife'</pre></div>
<div class="ep"><h3><span class="m">GET</span>/products/{id}</h3>One product.<pre>curl {{.Base}}/products/1</pre></div>
<div class="ep"><h3><span class="m post">POST</span>/products{{if .Protected}}<span class="lock">token</span>{{end}}</h3>Create a product. <code>name</code> and <code>price_cents</code> are required; <code>sku</code>, <code>category</code>, <code>description</code>, <code>stock</code> are optional.
<pre>curl -X POST {{.Base}}/products {{.Auth}}-H 'Content-Type: application/json' \
  -d '{"name":"Enamel Pin","category":"Accessories","price_cents":900,"stock":50}'</pre></div>
<div class="ep"><h3><span class="m patch">PATCH</span>/products/{id}{{if .Protected}}<span class="lock">token</span>{{end}}</h3>Update any of the fields above (<code>PUT</code> works the same: fields you leave out are kept).
<pre>curl -X PATCH {{.Base}}/products/1 {{.Auth}}-H 'Content-Type: application/json' -d '{"stock":75,"price_cents":2200}'</pre></div>

<h2>Product images</h2>
<div class="ep"><h3><span class="m put">PUT</span>/products/{id}/image{{if .Protected}}<span class="lock">token</span>{{end}}</h3>Upload an image (max 10 MB), stored in the S3 bucket. Send raw bytes, or a multipart field named <code>image</code> with <code>POST</code>.
<pre>curl -X PUT {{.Base}}/products/1/image {{.Auth}}-H 'Content-Type: image/png' --data-binary @tee.png
curl -X POST {{.Base}}/products/1/image {{.Auth}}-F image=@tee.jpg</pre></div>
<div class="ep"><h3><span class="m">GET</span>/products/{id}/image</h3>Streams the image back from S3 (404 when the product has none).<pre>curl -o tee.png {{.Base}}/products/1/image</pre></div>

<h2>Orders</h2>
<div class="ep"><h3><span class="m">GET</span>/orders</h3>Newest first. Filters: <code>status</code> (pending, paid, shipped, failed, cancelled), <code>limit</code> (default 50), <code>offset</code>.
<pre>curl '{{.Base}}/orders?status=pending'</pre></div>
<div class="ep"><h3><span class="m">GET</span>/orders/{id}</h3>One order with its items.<pre>curl {{.Base}}/orders/1</pre></div>

<h2>Stats</h2>
<div class="ep"><h3><span class="m">GET</span>/stats</h3>Revenue (paid and shipped orders), today's revenue, average order, order counts by status, the last 7 days, top products, low-stock count.
<pre>curl {{.Base}}/stats</pre></div>
<div class="ep"><h3><span class="m">GET</span>/healthz</h3>Postgres and S3 checks; 503 when either is down.<pre>curl {{.Base}}/healthz</pre></div>
</main></body></html>`))

func (s *server) docs(w http.ResponseWriter, r *http.Request) {
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	auth := ""
	if s.apiToken != "" {
		auth = `-H "Authorization: Bearer $API_TOKEN" `
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = docsPage.Execute(w, map[string]any{
		"Base":      scheme + "://" + r.Host,
		"Protected": s.apiToken != "",
		"Auth":      auth,
	})
}
