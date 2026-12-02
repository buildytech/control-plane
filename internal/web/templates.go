package web

import (
	"html/template"
	"strings"
)

var funcs = template.FuncMap{
	"upper": strings.ToUpper,
	"date": func(v any) string {
		type dt interface{ String() string }
		if d, ok := v.(dt); ok {
			s := d.String()
			if len(s) >= 16 {
				return s[:16] + " UTC"
			}
			return s
		}
		return ""
	},
}

var tpl = template.Must(template.New("").Funcs(funcs).Parse(`
{{define "head"}}<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Brand}}</title><link rel="stylesheet" href="/_cp/style.css"></head><body>
<header class="top"><div class="wrap row"><strong>{{.Brand}}</strong><span class="pill">{{.Profile}}</span><span class="grow"></span>
{{if .User}}<span class="muted">{{.User.Email}}</span><form method="post" action="/_cp/logout"><button class="btn ghost sm">Sign out</button></form>{{end}}</div></header>
<main class="wrap">{{if .Msg}}<div class="banner">{{.Msg}}</div>{{end}}{{end}}

{{define "foot"}}</main><footer class="wrap muted small">{{range .Legal}}<a href="/_cp/legal/{{.ID}}">{{.Title}}</a> &middot; {{end}}edition {{.Name}} &middot; {{if .License.Base}}base mode (no valid license){{else}}license {{.License.Tier}}{{if .License.Test}} (TEST){{end}}{{end}}</footer></body></html>{{end}}

{{define "signin"}}{{template "head" .}}
<section class="hero"><h1>Build sites with an AI agent, in your browser.</h1><p class="muted">Each workspace runs in its own isolated cell. Invite-only pilot.</p></section>
<div class="grid2">
{{if .Pocketbase}}
<form class="card" method="post" action="/_cp/login"><h2>Sign in</h2>
<label>Email<input name="email" type="email" required autocomplete="email"></label>
<label>Password<input name="password" type="password" required autocomplete="current-password"></label>
<button class="btn">Sign in</button></form>
<form class="card" method="post" action="/_cp/signup"><h2>Create an account</h2>
<label>Name<input name="name" required autocomplete="name"></label>
<label>Email<input name="email" type="email" required autocomplete="email"></label>
<label>Password (10+ characters)<input name="password" type="password" minlength="10" required autocomplete="new-password"></label>
{{if .InviteOnly}}<label>Invite code<input name="invite" required></label>{{end}}
<label class="check"><input type="checkbox" name="consent" value="yes" required> I accept {{range $i, $l := .Legal}}{{if $i}}, {{end}}<a href="/_cp/legal/{{$l.ID}}" target="_blank">{{$l.Title}}</a>{{end}}</label>
<button class="btn">Create account</button></form>
{{else}}
<div class="card"><h2>Sign in</h2>
{{range $i, $is := .Issuers}}<form method="get" action="/_cp/oidc/{{$i}}/start">
{{if $.InviteOnly}}<label>Invite code (new accounts)<input name="invite"></label>{{end}}
<label class="check"><input type="checkbox" name="consent" value="yes" required> I accept {{range $j, $l := $.Legal}}{{if $j}}, {{end}}<a href="/_cp/legal/{{$l.ID}}" target="_blank">{{$l.Title}}</a>{{end}}</label>
<button class="btn">Continue with {{$is}}</button></form>{{end}}
</div>
{{end}}
</div>
{{template "foot" .}}{{end}}

{{define "dashboard"}}{{template "head" .}}{{$d := .Data}}
{{if not $d.Active}}
<section class="card"><h2>Your application</h2>
{{if $d.Application}}<p>Status: <strong>{{$d.Application.GetString "status"}}</strong>. We review applications by hand; the workspace opens after approval.</p>
{{else}}<p>This pilot is moderated: tell us about yourself and what you want to build.</p>
<form method="post" action="/_cp/apply"><label>About you<textarea name="about" required maxlength="1500"></textarea></label>
<label>What do you want to build?<textarea name="goal" required maxlength="1500"></textarea></label><button class="btn">Send</button></form>{{end}}
</section>
{{else}}
<div class="grid3">
<section class="card"><h3>Credits</h3><p class="big">{{$d.Balance}}</p><p class="muted small">Plan: {{if $d.Plan}}{{$d.Plan}}{{else}}none{{end}} &middot; {{$d.Limits.Projects}} projects, {{$d.Limits.Members}} members</p></section>
<section class="card"><h3>Workspace</h3>
{{with $d.Cell}}<p>Cell: <strong>{{.GetString "status"}}</strong> <span class="muted small">({{.GetString "driver"}}, last wake {{.GetInt "last_wake_ms"}} ms)</span></p>{{else}}<p class="muted">No cell yet: it is created with your first project.</p>{{end}}
<div class="row"><a class="btn" href="/_cp/open">Open Studio</a>
<form method="post" action="/_cp/cell/wake"><button class="btn ghost">Wake</button></form>
<form method="post" action="/_cp/cell/sleep"><button class="btn ghost">Sleep</button></form></div></section>
<section class="card"><h3>Usage</h3><p>{{$d.UsageTotal.N}} model calls</p><p class="muted small">{{printf "%.0f" $d.UsageTotal.P}} prompt / {{printf "%.0f" $d.UsageTotal.C}} completion tokens</p></section>
</div>

<section class="card"><h2>Projects</h2>
<form class="row" method="post" action="/_cp/projects"><input name="name" placeholder="Project name" required maxlength="80">
<select name="template">{{range $d.Templates}}<option>{{.}}</option>{{end}}</select><button class="btn">Create</button></form>
<table><tr><th>Name</th><th>Template</th><th>Published</th><th></th></tr>
{{range $d.Projects}}<tr><td>{{.GetString "name"}}</td><td>{{.GetString "template"}}</td>
<td>{{with .GetString "published_slug"}}<a href="/p/{{.}}/" target="_blank">/p/{{.}}/</a>{{else}}<span class="muted">-</span>{{end}}</td>
<td><form method="post" action="/_cp/projects/{{.Id}}/publish"><button class="btn ghost sm">Publish</button></form></td></tr>
{{else}}<tr><td colspan="4" class="muted">No projects yet.</td></tr>{{end}}</table>
<p class="muted small">Open Studio to build a project with the agent; Publish builds a Vite project into a static site.</p></section>

{{if $d.Plans}}<section class="card"><h2>Plans and credits</h2>
{{if eq $d.BillingMode "fake"}}<div class="banner warn">Payments are in TEST mode ({{$d.Gateway}}): no money moves.</div>{{end}}
<div class="grid3">{{range $d.Plans}}<form class="plan" method="post" action="/_cp/buy"><input type="hidden" name="item" value="plan:{{.ID}}">
<h3>{{.Name}}</h3><p class="big">{{.Price}} {{$d.Currency}}</p><p class="muted small">per {{.Period}} &middot; {{.Credits}} credits &middot; {{.Limits.Projects}} projects</p><button class="btn">Choose</button></form>{{end}}</div>
<div class="row">{{range $d.Packs}}<form method="post" action="/_cp/buy"><input type="hidden" name="item" value="pack:{{.ID}}"><button class="btn ghost">+{{.Credits}} credits for {{.Price}} {{$d.Currency}}</button></form>{{end}}</div>
</section>{{end}}

<div class="grid2">
<section class="card"><h3>Ledger</h3><table>{{range $d.Ledger}}<tr><td>{{date (.GetDateTime "created")}}</td><td>{{.GetString "kind"}}</td><td class="num">{{.GetInt "amount"}}</td><td class="muted small">{{.GetString "note"}}</td></tr>{{else}}<tr><td class="muted">Empty.</td></tr>{{end}}</table></section>
<section class="card"><h3>Recent model calls</h3><table>{{range $d.Usage}}<tr><td>{{.GetString "provider"}}/{{.GetString "model"}}</td><td class="num">{{.GetInt "prompt_tokens"}}+{{.GetInt "completion_tokens"}}</td><td class="num">{{.GetInt "credits"}} cr</td><td class="muted small">HTTP {{.GetInt "status"}}, {{.GetInt "ms"}} ms</td></tr>{{else}}<tr><td class="muted">None yet.</td></tr>{{end}}</table></section>
<section class="card"><h3>Members</h3><table>{{range $d.Members}}<tr><td>{{.Email}}</td><td>{{.Role}}</td></tr>{{end}}</table>
{{if eq $d.Role "owner"}}<form class="row" method="post" action="/_cp/members"><input name="email" type="email" placeholder="member@example.com" required><button class="btn ghost">Add</button></form>{{end}}</section>
<section class="card"><h3>Activity</h3><table>{{range $d.Audit}}<tr><td>{{date (.GetDateTime "created")}}</td><td>{{.GetString "action"}}</td><td class="muted small">{{.GetString "detail"}}</td></tr>{{end}}</table></section>
</div>
{{end}}
<section class="card"><h3>Your data</h3><div class="row"><a class="btn ghost" href="/_cp/account/export">Export my data (JSON)</a>
<form class="row" method="post" action="/_cp/account/delete"><input name="confirm" placeholder="type your email to delete"><button class="btn danger">Delete account</button></form></div></section>
{{template "foot" .}}{{end}}
`))

const css = `:root{--spacing:.25rem;--bg:#fff;--fg:#0a0a0a;--muted:#6b7280;--card:#fafafa;--border:#e5e7eb;--primary:#111827;--primary-fg:#fff;--warn:#fef3c7;--radius:.75rem;color-scheme:light dark}
@media (prefers-color-scheme:dark){:root{--bg:#0a0a0a;--fg:#fafafa;--muted:#9ca3af;--card:#141414;--border:#262626;--primary:#fafafa;--primary-fg:#0a0a0a;--warn:#3a2f0b}}
*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--fg);font:15px/1.5 system-ui,-apple-system,Segoe UI,Roboto,sans-serif}
a{color:inherit}.wrap{max-width:72rem;margin:0 auto;padding:0 calc(var(--spacing)*4)}.narrow{max-width:36rem;margin:3rem auto;padding:0 1rem}
.top{border-bottom:1px solid var(--border);padding:calc(var(--spacing)*3) 0;margin-bottom:calc(var(--spacing)*6)}
.row{display:flex;gap:calc(var(--spacing)*2);align-items:center;flex-wrap:wrap}.grow{flex:1}
.grid2,.grid3{display:grid;gap:calc(var(--spacing)*4);margin-bottom:calc(var(--spacing)*4)}
@media(min-width:48rem){.grid2{grid-template-columns:1fr 1fr}.grid3{grid-template-columns:repeat(3,1fr)}}
.card,.plan{background:var(--card);border:1px solid var(--border);border-radius:var(--radius);padding:calc(var(--spacing)*5);margin-bottom:calc(var(--spacing)*4)}
.plan{margin:0}h1{font-size:1.75rem;margin:.2em 0}h2{font-size:1.2rem;margin-top:0}h3{font-size:1rem;margin-top:0}
.hero{margin:calc(var(--spacing)*8) 0}.big{font-size:1.6rem;font-weight:600;margin:.2em 0}
.muted{color:var(--muted)}.small{font-size:.85rem}.pill{border:1px solid var(--border);border-radius:999px;padding:0 .6rem;font-size:.8rem}
label{display:block;margin-bottom:calc(var(--spacing)*3);font-size:.9rem}label.check{display:flex;gap:.5rem;align-items:flex-start}
input:not([type=checkbox]),select,textarea{display:block;width:100%;margin-top:.25rem;padding:.55rem .7rem;border:1px solid var(--border);border-radius:.5rem;background:var(--bg);color:var(--fg);font:inherit}
.row input,.row select{width:auto;flex:1;min-width:10rem;margin:0}textarea{min-height:5rem}
.btn{display:inline-block;border:1px solid var(--primary);background:var(--primary);color:var(--primary-fg);border-radius:.5rem;padding:.5rem .9rem;font:inherit;cursor:pointer;text-decoration:none}
.btn.ghost{background:transparent;color:var(--fg);border-color:var(--border)}.btn.sm{padding:.25rem .6rem;font-size:.85rem}.btn.danger{background:#b91c1c;border-color:#b91c1c;color:#fff}
.banner{border:1px solid var(--border);border-radius:.5rem;padding:.6rem .9rem;margin-bottom:1rem}.banner.warn{background:var(--warn)}
table{width:100%;border-collapse:collapse;margin-top:.5rem}td,th{text-align:left;padding:.4rem .3rem;border-bottom:1px solid var(--border);vertical-align:top}td.num{text-align:right;font-variant-numeric:tabular-nums}
footer{margin:3rem auto 2rem}form{margin:0}`
