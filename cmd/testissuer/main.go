// testissuer is a minimal OpenID Connect issuer for local tests ONLY: discovery, JWKS, RFC 7591 dynamic client
// registration, an authorization endpoint with a plain form (any email is accepted, no password), and the token
// endpoint with PKCE (S256) and client_secret_basic. Keys and clients live in memory. Never expose it as an IdP.
//
//	testissuer -listen 127.0.0.1:8099 [-issuer http://127.0.0.1:8099]
package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"flag"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

type client struct {
	id, secret string
	redirects  []string
}

type grant struct {
	clientID, redirect, nonce, challenge, email, name string
	exp                                               time.Time
}

type issuer struct {
	url     string
	key     *rsa.PrivateKey
	signer  jose.Signer
	mu      sync.Mutex
	clients map[string]*client
	codes   map[string]*grant
}

func rnd(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

var form = template.Must(template.New("f").Parse(`<!doctype html><meta charset="utf-8"><title>Test issuer</title>
<style>body{font-family:system-ui;max-width:28rem;margin:3rem auto}input{display:block;width:100%;margin:.5rem 0;padding:.5rem}</style>
<h1>Test OIDC issuer</h1><p>For local tests only: any email signs in, no password.</p>
<form method="post"><input type="hidden" name="q" value="{{.}}">
<label>Email<input name="email" type="email" required value="tester@example.com"></label>
<label>Name<input name="name" value="Test User"></label><button>Sign in</button></form>`))

func (s *issuer) routes() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{
			"issuer": s.url, "authorization_endpoint": s.url + "/authorize", "token_endpoint": s.url + "/token",
			"jwks_uri": s.url + "/jwks", "registration_endpoint": s.url + "/register",
			"response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"}, "scopes_supported": []string{"openid", "email", "profile"},
			"code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"client_secret_basic"},
		})
	})
	m.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &s.key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	m.HandleFunc("POST /register", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			RedirectURIs []string `json:"redirect_uris"`
			ClientName   string   `json:"client_name"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil || len(in.RedirectURIs) == 0 {
			writeJSON(w, 400, map[string]string{"error": "invalid_redirect_uri"})
			return
		}
		c := &client{id: "c_" + rnd(12), secret: rnd(32), redirects: in.RedirectURIs}
		s.mu.Lock()
		s.clients[c.id] = c
		s.mu.Unlock()
		log.Printf("registered client %s (%s)", c.id, in.ClientName)
		writeJSON(w, 201, map[string]any{"client_id": c.id, "client_secret": c.secret, "redirect_uris": c.redirects, "client_name": in.ClientName,
			"token_endpoint_auth_method": "client_secret_basic", "client_id_issued_at": time.Now().Unix(), "client_secret_expires_at": 0})
	})
	m.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method == http.MethodPost {
			_ = r.ParseForm()
			q, _ = url.ParseQuery(r.PostForm.Get("q"))
		}
		s.mu.Lock()
		c := s.clients[q.Get("client_id")]
		s.mu.Unlock()
		redir := q.Get("redirect_uri")
		if c == nil || !contains(c.redirects, redir) || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" {
			http.Error(w, "bad client, redirect_uri, response_type or PKCE", 400)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_ = form.Execute(w, q.Encode())
			return
		}
		code := rnd(24)
		s.mu.Lock()
		s.codes[code] = &grant{clientID: c.id, redirect: redir, nonce: q.Get("nonce"), challenge: q.Get("code_challenge"),
			email: strings.TrimSpace(r.PostForm.Get("email")), name: strings.TrimSpace(r.PostForm.Get("name")), exp: time.Now().Add(time.Minute)}
		s.mu.Unlock()
		u, _ := url.Parse(redir)
		v := u.Query()
		v.Set("code", code)
		v.Set("state", q.Get("state"))
		u.RawQuery = v.Encode()
		http.Redirect(w, r, u.String(), http.StatusFound)
	})
	m.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		id, secret, ok := r.BasicAuth()
		s.mu.Lock()
		c := s.clients[id]
		g := s.codes[r.PostForm.Get("code")]
		delete(s.codes, r.PostForm.Get("code"))
		s.mu.Unlock()
		if !ok || c == nil || subtle.ConstantTimeCompare([]byte(secret), []byte(c.secret)) != 1 {
			writeJSON(w, 401, map[string]string{"error": "invalid_client"})
			return
		}
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if g == nil || g.clientID != id || g.redirect != r.PostForm.Get("redirect_uri") || time.Now().After(g.exp) ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			writeJSON(w, 400, map[string]string{"error": "invalid_grant"})
			return
		}
		sub := sha256.Sum256([]byte(strings.ToLower(g.email)))
		now := time.Now()
		claims := map[string]any{"iss": s.url, "sub": "u_" + base64.RawURLEncoding.EncodeToString(sub[:12]), "aud": id,
			"iat": now.Unix(), "exp": now.Add(10 * time.Minute).Unix(), "nonce": g.nonce, "email": g.email, "email_verified": true, "name": g.name}
		idt, err := jwt.Signed(s.signer).Claims(claims).Serialize()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "server_error"})
			return
		}
		writeJSON(w, 200, map[string]any{"access_token": rnd(24), "token_type": "Bearer", "expires_in": 600, "id_token": idt})
	})
	return m
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8099", "address")
	iss := flag.String("issuer", "", "issuer URL (default http://<listen>)")
	flag.Parse()
	if *iss == "" {
		*iss = "http://" + *listen
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		log.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		log.Fatal(err)
	}
	s := &issuer{url: strings.TrimRight(*iss, "/"), key: key, signer: signer, clients: map[string]*client{}, codes: map[string]*grant{}}
	log.Printf("testissuer (TEST ONLY) %s on %s", s.url, *listen)
	log.Fatal((&http.Server{Addr: *listen, Handler: s.routes(), ReadHeaderTimeout: 10 * time.Second}).ListenAndServe())
}
