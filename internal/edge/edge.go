// Package edge puts several stands (control planes and private servers) behind one public host, for test boxes with a
// single public domain: a cookie picks the stand (/__stand/<name>), and /p/<stand>-<id>/ published sites route by
// their slug prefix. Production gives every edition its own domain and needs no edge.
package edge

import (
	"html/template"
	"net/http"
	"net/http/httputil"
	"sort"
	"strings"
)

// Stand is one backend.
type Stand struct {
	Name, Label, Addr, Home string // Home: where choosing the stand lands ("/_cp/" for a control plane, "/" for a server)
}

// Mount is a path prefix served by one backend with the prefix stripped (a test OIDC issuer at /__issuer).
type Mount struct{ Prefix, Addr string }

// Edge is the router.
type Edge struct {
	Stands map[string]Stand
	Mounts []Mount
	Cookie string
}

const pickPath = "/__stand/"

var pick = template.Must(template.New("p").Parse(`<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Test stands</title>
<style>body{font:15px/1.5 system-ui,sans-serif;max-width:40rem;margin:3rem auto;padding:0 1rem}a.s{display:block;border:1px solid #ddd;border-radius:.75rem;padding:1rem;margin:.6rem 0;text-decoration:none;color:inherit}small{color:#666}</style></head>
<body><h1>VibeBuildy test stands</h1><p><small>One public test host for several editions. Pick a stand; the choice is kept in a cookie. Configurator: <a href="https://buildytech.github.io/configurator/">buildytech.github.io/configurator</a></small></p>
{{range .}}<a class="s" href="/__stand/{{.Name}}"><strong>{{.Label}}</strong><br><small>{{.Name}}</small></a>{{end}}</body></html>`))

func (e *Edge) list() []Stand {
	var out []Stand
	for _, s := range e.Stands {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (e *Edge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p == "/__stand" || p == pickPath {
		w.Header().Set("Cache-Control", "no-store")
		_ = pick.Execute(w, e.list())
		return
	}
	if name, ok := strings.CutPrefix(p, pickPath); ok {
		s, found := e.Stands[name]
		if !found {
			http.NotFound(w, r)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: e.Cookie, Value: name, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode, MaxAge: 30 * 24 * 3600})
		http.Redirect(w, r, s.Home, http.StatusSeeOther)
		return
	}
	for _, m := range e.Mounts {
		if rest, ok := strings.CutPrefix(p, m.Prefix); ok && (rest == "" || rest[0] == '/') {
			addr := m.Addr
			rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
				pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = "http", addr, addr
				pr.Out.URL.Path = "/" + strings.TrimPrefix(rest, "/")
				pr.Out.URL.RawPath = ""
				pr.SetXForwarded()
			}}
			rp.ServeHTTP(w, r)
			return
		}
	}
	var st Stand
	found := false
	if rest, ok := strings.CutPrefix(p, "/p/"); ok { // published site: /p/<stand>-<id>/
		if name, _, ok := strings.Cut(rest, "-"); ok {
			st, found = e.Stands[name]
		}
	}
	if !found {
		if c, err := r.Cookie(e.Cookie); err == nil {
			st, found = e.Stands[c.Value]
		}
	}
	if !found {
		if r.Method == http.MethodGet {
			http.Redirect(w, r, pickPath, http.StatusSeeOther)
			return
		}
		http.Error(w, "pick a stand at /__stand/", http.StatusMisdirectedRequest)
		return
	}
	orig := r.Host
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = "http", st.Addr
			pr.Out.Host = st.Addr
			pr.SetXForwarded()
			pr.Out.Header.Set("X-Forwarded-Host", orig)
			pr.Out.Header.Set("X-Forwarded-Proto", "https")
			pr.Out.Header.Set("X-Edge-Stand", st.Name)
			if fwd := pr.In.Header.Get("X-Forwarded-For"); fwd != "" { // keep the chain from the tunnel
				pr.Out.Header.Set("X-Forwarded-For", fwd+", "+strings.Split(pr.In.RemoteAddr, ":")[0])
			}
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "stand "+st.Name+" is not answering", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}
