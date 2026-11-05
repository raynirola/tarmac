package main

// newServiceHTML is the new-service page: tiles for what runs your code, a logo grid of
// managed engines (one radio group, so either kind of choice replaces the other), the
// details that kind takes, and a bar that sums up the choice and creates it. Without
// JavaScript every field shows and the form still works.
const newServiceHTML = `{{define "crumbs"}}<span class="sep">/</span><a href="/p/{{.Project.Name}}">{{.Project.Name}}</a><span class="sep">/</span><a href="/p/{{.Project.Name}}/{{.Env.Name}}">{{.Env.Name}}</a><span class="sep">/</span><span>New service</span>{{end}}
{{define "content"}}{{$base := printf "/p/%s/%s" .Project.Name .Env.Name}}
<form class="create" id="create-service" method="post" action="{{$base}}/services">
<div class="section-head"><h1>New service</h1></div>
{{if not .CanEdit}}<p class="flash bad">You can look, but only developers and admins can add services to {{.Env.Name}}.</p>{{end}}

<div class="choices kinds" role="radiogroup" aria-label="Your code">
{{range .CodeKinds}}<label class="choice"><input type="radio" name="kind" value="{{.Value}}" data-label="{{.Name}}"{{if eq .Value $.Kind}} checked{{end}} required>
  {{.Icon}}<span><strong>{{.Name}}</strong><span class="d">{{.Blurb}}</span></span></label>{{end}}
</div>

<section class="panel">
  <h2>Managed services</h2>
  <p class="sub">Run by tarmac on {{.Env.Name}}'s private network, with backups and connection variables. Ready in seconds.</p>
  <nav class="tabbar" aria-label="Categories" data-cats><a href="#" class="on" data-cat="">All</a>{{range .Categories}}<a href="#" data-cat="{{index . 0}}">{{index . 1}}</a>{{end}}</nav>
  <div class="choices logos" role="radiogroup" aria-label="Managed services">
  {{range .Engines}}<label class="choice" data-category="{{.Category}}"><input type="radio" name="kind" value="{{.Type}}" data-label="{{.Short}}" data-versions="{{join .Versions ","}}"{{if eq .Type $.Kind}} checked{{end}}>
    <img src="{{.Icon}}" alt="" loading="lazy"><span><strong>{{.Short}}</strong><span class="d">{{.Blurb}}</span></span></label>{{end}}
  </div>
</section>

<section class="panel">
  <h2>Details</h2>
  <p class="sub" data-for="code">Create it, then deploy from GitHub, a Git repository, an image or the CLI.</p>
  <p class="sub" data-for="engine" hidden>Its connection variables can go straight to one of your services.</p>
  <div class="fields">
    <label class="field">Name<input name="name" autocomplete="off" spellcheck="false" placeholder="web" pattern="[a-z0-9]([a-z0-9\-]{0,38}[a-z0-9])?" title="lowercase letters, digits and dashes">
      <small>Other services reach it by this name. Leave empty for a default.</small></label>
    <label class="field" data-for="cron">Schedule (UTC)<input name="schedule" placeholder="0 3 * * *" spellcheck="false"><small>Five-field cron syntax. Runs never overlap.</small></label>
    <label class="field" data-for="code">Start command<input name="start_command" placeholder="e.g. npm start" spellcheck="false"><small>Optional: detected from the code.</small></label>
    <label class="field" data-for="app">Healthcheck path<input name="healthcheck_path" placeholder="/up" spellcheck="false"><small>Optional: must answer 2xx before traffic switches.</small></label>
    <label class="field" data-for="code">Volume<input name="volume_path" placeholder="e.g. /data" spellcheck="false" autocomplete="off"><small>Optional: a directory that outlives deploys, for uploads or SQLite.</small></label>
    <label class="field" data-for="code">Volume size<select name="volume_size_gb">{{range (list "1" "5" "10" "25" "50" "100")}}<option value="{{.}}"{{if eq . "5"}} selected{{end}}>{{.}} GB</option>{{end}}</select><small>A soft limit: tarmac warns from 90% full.</small></label>
    <label class="field" data-for="engine" hidden>Version<select name="version"><option value="">latest</option></select><small>Upgrade later from its settings.</small></label>
    <label class="field" data-for="engine" hidden>Give its variables to<select name="link"><option value="">no service yet</option>{{range .Apps}}<option{{if eq . $.Link}} selected{{end}}>{{.}}</option>{{end}}</select><small>Like DATABASE_URL; it redeploys with them.</small></label>
    <label class="field" data-for="engine" hidden>Variable prefix<input name="prefix" placeholder="e.g. CACHE" spellcheck="false"><small>Optional: prefixes its variable names, for two of a kind.</small></label>
  </div>
</section>

<div class="actionbar"><div>
  <span class="summary"><span>{{.Project.Name}}</span><span class="sep">/</span><span>{{.Env.Name}}</span><span class="sep">/</span><strong data-summary>New service</strong></span>
  <a class="button" href="{{$base}}">Cancel</a>
  <button class="primary"{{if not .CanEdit}} disabled{{end}}>Create service <span aria-hidden="true">→</span></button>
</div></div>
</form>
{{end}}`
