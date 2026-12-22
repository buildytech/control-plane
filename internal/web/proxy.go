package web

import (
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
)

// proxy forwards a request to the signed-in user's own factory-server cell (/v1/*). The control plane authenticates
// the user via its own session cookie, strips client cookies/authorization headers, and injects the cell's Bearer
// host token on the loopback hop.
func (s *Server) proxy(w http.ResponseWriter, r *http.Request) {
	u := s.user(r)
	nav := r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html")
	if u == nil {
		if nav {
			http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
			return
		}
		http.Error(w, `{"error":"sign in at /_cp/"}`, http.StatusUnauthorized)
		return
	}
	ws, _ := s.workspace(u)
	if ws == nil {
		http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
		return
	}
	c, err := s.cellOf(ws.Id)
	if err != nil || c.GetString("status") != "running" {
		if nav {
			http.Redirect(w, r, "/_cp/?asleep=1", http.StatusSeeOther)
			return
		}
		http.Error(w, `{"error":"the workspace is asleep: open it from /_cp/"}`, http.StatusServiceUnavailable)
		return
	}
	s.touch(ws.Id)
	target := "127.0.0.1:" + strconv.Itoa(c.GetInt("api_port"))
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = target
			pr.Out.Host = target // the cell accepts only a loopback Host
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Set("Authorization", "Bearer "+c.GetString("host_token"))
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "the workspace cell is not answering", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}
