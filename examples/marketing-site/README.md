# Globex marketing site (static HTML + Caddy)

The marketing site for Globex Lens, a fictional request-tracing tool: home (hero, features,
testimonials, stats), pricing (three tiers, comparison table, FAQ), changelog, about/contact
(with security and careers sections) and a 404 page. Plain HTML and one stylesheet, inline SVG
illustrations, no external assets and no JavaScript (the mobile menu is a CSS checkbox toggle).

Railpack detects it as a static site (`index.html` at the root) and serves it with Caddy using
the `Caddyfile` in this folder, which is Railpack's default plus two additions:

- `GET /healthz` → `{"ok":true,"checks":{"static":"ok"}}`
- `GET /waitlist` → 302 to `$WAITLIST_URL` (Caddy reads env vars at start). Every "Join the waitlist"
  button links to `/waitlist`, so the static pages never need to know the URL. Without
  `WAITLIST_URL` it redirects to `/join`, a page explaining how to wire it up.

Clean URLs work (`/pricing` serves `pricing.html`), unknown paths get `404.html` with a 404 status.

## Pages

`/`, `/pricing`, `/changelog`, `/about` (`#contact`, `#security`, `#careers`), `/join`, `404.html`.

## Environment

| Var | Required | Notes |
|---|---|---|
| `PORT` | no | default 8080 |
| `WAITLIST_URL` | no | public URL of the waitlist app, e.g. `${{waitlist.TARMAC_PUBLIC_URL}}` |

No volume.

## Run locally

```sh
docker run --rm -p 8080:8080 -e WAITLIST_URL=http://localhost:8081 -v "$PWD":/srv -w /srv caddy:2 caddy run --config Caddyfile --adapter caddyfile
```
