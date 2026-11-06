// Service icons: a database's engine logo; an app's runtime (Node, Next.js, Python,
// Laravel...), as its build detected it; and, for an app with a public URL, its own
// favicon, fetched from the running app and cached, falling back to the runtime icon.
// Logos are devicon's, from a CDN; anything without one gets a lettered tile.

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// deviconBase is where the logos are, a pinned release of devicon on a CDN.
const deviconBase = "https://cdn.jsdelivr.net/gh/devicons/devicon@v2.16.0/icons/"

// icons maps runtimes and engines to devicon paths.
var icons = map[string]string{
	"node": "nodejs/nodejs-original", "next": "nextjs/nextjs-original", "bun": "bun/bun-original",
	"deno": "denojs/denojs-original", "nuxt": "nuxtjs/nuxtjs-original", "astro": "astro/astro-original",
	"vite": "vitejs/vitejs-original", "react": "react/react-original", "svelte": "svelte/svelte-original",
	"python": "python/python-original", "django": "django/django-plain", "flask": "flask/flask-original",
	"fastapi": "fastapi/fastapi-original", "go": "go/go-original", "php": "php/php-original",
	"laravel": "laravel/laravel-original", "ruby": "ruby/ruby-original", "rails": "rails/rails-plain",
	"rust": "rust/rust-original", "java": "java/java-original", "elixir": "elixir/elixir-original",
	"dotnet": "dotnetcore/dotnetcore-original", "static": "html5/html5-original", "docker": "docker/docker-original",
	"postgres": "postgresql/postgresql-original", "mysql": "mysql/mysql-original", "redis": "redis/redis-original",
	"rabbitmq": "rabbitmq/rabbitmq-original", "mongodb": "mongodb/mongodb-original",
}

// runtimeFromInfo reads Railpack's build info: the provider it detected, refined by the
// framework it found (metadata like nodeRuntime: next, pythonRuntime: django).
func runtimeFromInfo(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var info struct {
		Providers []string          `json:"detectedProviders"`
		Metadata  map[string]string `json:"metadata"`
	}
	if json.Unmarshal(b, &info) != nil || len(info.Providers) == 0 {
		return ""
	}
	p := info.Providers[0]
	if alias, ok := map[string]string{"golang": "go", "staticfile": "static", "dotnet": "dotnet"}[p]; ok {
		p = alias // Railpack's provider names, as icons name them
	}
	for _, k := range []string{p + "Runtime", p + "Framework"} {
		if v := strings.ToLower(info.Metadata[k]); v != "" && icons[v] != "" {
			return v
		}
	}
	if p == "php" && info.Metadata["phpRuntime"] == "" && strings.Contains(strings.ToLower(info.Metadata["providers"]), "laravel") {
		return "laravel"
	}
	return p
}

// guessRuntime recognizes what an image runs from its environment and command: for
// builds from before runtimes were recorded, and Dockerfiles.
func guessRuntime(ctx context.Context, image string) string {
	c, err := runner.ImageConfig(ctx, image)
	if err != nil {
		return ""
	}
	env, _ := json.Marshal(c.Env)
	cmd, _ := json.Marshal(c.Cmd)
	entry, _ := json.Marshal(c.Entrypoint)
	out := string(env) + " " + string(cmd) + " " + string(entry)
	has := func(s ...string) bool {
		for _, x := range s {
			if strings.Contains(out, x) {
				return true
			}
		}
		return false
	}
	switch {
	case has("IS_LARAVEL=true", "artisan"):
		return "laravel"
	case has("NEXT_TELEMETRY_DISABLED", `"next"`):
		return "next"
	case has("BUN_INSTALL", `"bun"`):
		return "bun"
	case has("DENO_"):
		return "deno"
	case has("NODE_ENV", "NPM_CONFIG", "NODE_VERSION", `"node"`, `"npm"`):
		return "node"
	case has("uvicorn", "fastapi"):
		return "fastapi"
	case has("manage.py", "DJANGO_"):
		return "django"
	case has("PIP_", "PYTHON", "/.venv/"):
		return "python"
	case has("GOPATH", "GOLANG"):
		return "go"
	case has("COMPOSER", "PHP_"):
		return "php"
	case has("RAILS_ENV"):
		return "rails"
	case has("BUNDLE_", "GEM_HOME", "RUBY_"):
		return "ruby"
	case has("CARGO_HOME", "RUSTUP"):
		return "rust"
	case has("JAVA_HOME"):
		return "java"
	case has("nginx", "caddy"):
		return "static"
	}
	return "docker"
}

// serviceRuntime is what an app's latest build runs. Builds from before this was
// recorded are recognized from their image once, and the answer kept.
func (s *server) serviceRuntime(ctx context.Context, svc Service) string {
	var id, runtime, image string
	err := s.db.QueryRow(ctx, `SELECT id, runtime, COALESCE(image, '') FROM deployments WHERE service_id = $1 AND image IS NOT NULL
		ORDER BY (runtime <> '') DESC, created_at DESC LIMIT 1`, svc.ID).Scan(&id, &runtime, &image)
	if err != nil || runtime != "" || image == "" {
		return runtime
	}
	if runtime = guessRuntime(ctx, image); runtime != "" {
		s.db.Exec(ctx, `UPDATE deployments SET runtime = $2 WHERE id = $1`, id, runtime)
	}
	return runtime
}

// IconKey is the service's engine, or its app's runtime.
func (svc Service) IconKey() string {
	if svc.engineBacked() {
		return svc.Engine
	}
	return svc.Runtime
}

// iconURL is the logo for a runtime or engine, or a lettered tile for one without.
func iconURL(key string) string {
	if p, ok := icons[key]; ok {
		return deviconBase + p + ".svg"
	}
	return monogram(key)
}

// monogram is a lettered tile, for what has no logo.
func monogram(key string) string {
	letter := "?"
	if key != "" {
		letter = strings.ToUpper(key[:1])
	}
	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" rx="7" fill="#71717a"/>`+
		`<text x="16" y="21.5" font-family="system-ui,sans-serif" font-size="16" font-weight="600" text-anchor="middle" fill="#fff">%s</text></svg>`, letter)
	return "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svg))
}

// serviceIcon is an <img> for a service: its favicon if it's a public app, else its
// runtime's or engine's logo; each falls back to the next, then to a lettered tile.
func serviceIcon(svc Service) template.HTML {
	runtime, letter := iconURL(svc.IconKey()), monogram(cmpOr(svc.IconKey(), svc.Name))
	title := cmpOr(svc.IconKey(), svc.Type)
	src, onerror := runtime, fmt.Sprintf("this.onerror=null;this.src='%s'", letter)
	if svc.Type == typeApp && svc.Live != nil && svc.URL != "" {
		src = fmt.Sprintf("/p/%s/%s/%s/favicon", url.PathEscape(svc.Project), url.PathEscape(svc.Environment), url.PathEscape(svc.Name))
		onerror = fmt.Sprintf("this.onerror=function(){this.onerror=null;this.src='%s'};this.src='%s'", letter, runtime)
	}
	return template.HTML(fmt.Sprintf(`<img class="svc-icon" src="%s" alt="" title="%s" onerror="%s">`,
		template.HTMLEscapeString(src), template.HTMLEscapeString(title), template.HTMLEscapeString(onerror)))
}

// --- favicons

// favicon is an app's icon as fetched, and when; data is nil when it has none.
type favicon struct {
	data  []byte
	ctype string
	at    time.Time
}

// favicons keeps what handleFavicon found for each app, for an hour.
var favicons sync.Map // live deployment ID → favicon (data nil: none)

// iconLink matches a <link> tag; linkAttr, its rel and href attributes.
var (
	iconLink = regexp.MustCompile(`(?is)<link\b[^>]*>`)
	linkAttr = regexp.MustCompile(`(?is)\b(rel|href)\s*=\s*["']?([^"'\s>]+)`)
)

// handleFavicon serves a public app's favicon, from its live deployment: the icon its
// home page links to, or /favicon.ico. 404 if it has none (the page falls back).
// What it finds, or that there's nothing, is kept for an hour per deployment.
func (s *server) handleFavicon(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	if err == nil {
		svc, err = s.describe(r.Context(), svc, false)
	}
	if err != nil || svc.Live == nil || len(svc.Live.Instances) == 0 {
		http.NotFound(w, r)
		return
	}
	key := svc.Live.ID
	if c, ok := favicons.Load(key); ok && time.Since(c.(favicon).at) < time.Hour {
		serveFavicon(w, r, c.(favicon))
		return
	}
	in := svc.Live.Instances[0]
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	f := faviconFetcher{ctx: ctx, base: "http://" + hostPortAddr(fleet.node(in.Node), in.HostPort),
		host: strings.TrimPrefix(strings.TrimPrefix(svc.URL, "https://"), "http://")}
	icon := f.fetch()
	icon.at = time.Now()
	favicons.Store(key, icon)
	serveFavicon(w, r, icon)
}

// faviconFetcher asks one of an app's containers for pages, directly at base, as
// requests to host would.
type faviconFetcher struct {
	ctx        context.Context
	base, host string
}

// get returns up to limit bytes of path and its content type, or nil when the request
// fails or isn't answered with 200.
func (f faviconFetcher) get(path string, limit int64) ([]byte, string) {
	req, err := http.NewRequestWithContext(f.ctx, http.MethodGet, f.base+path, nil)
	if err != nil {
		return nil, ""
	}
	req.Host = f.host
	resp, err := nodeHTTP.Do(req)
	if err != nil {
		return nil, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, ""
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
	return b, resp.Header.Get("Content-Type")
}

// fetch finds the app's icon: the first of those its home page links to, then
// /favicon.ico, that answers with an image. The result's data is nil when none does.
func (f faviconFetcher) fetch() favicon {
	var paths []string
	if page, _ := f.get("/", 256<<10); page != nil {
		paths = faviconLinks(page)
	}
	for _, p := range append(paths, "/favicon.ico") {
		if b, ctype := f.get(p, 512<<10); len(b) > 0 {
			ctype = cmpOr(strings.Split(ctype, ";")[0], http.DetectContentType(b))
			if bytes.HasPrefix(bytes.TrimSpace(b), []byte("<svg")) || strings.Contains(ctype, "svg") {
				ctype = "image/svg+xml"
			}
			if strings.HasPrefix(ctype, "image/") || ctype == "application/octet-stream" {
				return favicon{data: b, ctype: ctype}
			}
		}
	}
	return favicon{}
}

// faviconLinks lists the paths of the icons an HTML page links to on its own site, in
// the order it links them; mask icons and icons elsewhere are left out.
func faviconLinks(page []byte) []string {
	var paths []string
	for _, tag := range iconLink.FindAll(page, -1) {
		var rel, href string
		for _, m := range linkAttr.FindAllSubmatch(tag, -1) {
			if strings.EqualFold(string(m[1]), "rel") {
				rel = strings.ToLower(string(m[2]))
			} else {
				href = string(m[2])
			}
		}
		if strings.Contains(rel, "icon") && !strings.Contains(rel, "mask") && href != "" {
			if u, err := url.Parse(href); err == nil && u.Host == "" && u.Scheme == "" { // this app's own, not elsewhere
				paths = append(paths, "/"+strings.TrimPrefix(u.Path, "/"))
			}
		}
	}
	return paths
}

// serveFavicon writes f, cached privately for an hour, or a 404 cached for ten minutes
// when the app has no icon. An SVG can't run script.
func serveFavicon(w http.ResponseWriter, r *http.Request, f favicon) {
	if f.data == nil {
		w.Header().Set("Cache-Control", "max-age=600")
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", f.ctype)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'") // an SVG can't run script
	w.Write(f.data)
}
