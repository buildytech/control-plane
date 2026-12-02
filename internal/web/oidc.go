package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/buildytech/control-plane/internal/auth"
	"github.com/buildytech/control-plane/internal/secretbox"
	"github.com/buildytech/control-plane/internal/store"
)

const flowCookie = "cp_oidc_flow"

type flowState struct {
	auth.Flow
	Issuer int    `json:"i"`
	Invite string `json:"inv,omitempty"`
	Exp    int64  `json:"exp"`
}

func (s *Server) redirectURI() string { return s.cfg.PublicURL + "/_cp/oidc/callback" }

// oidcClient returns the registered client of issuer i, registering it once by RFC 7591 (kept in oidc_clients).
func (s *Server) oidcClient(ctx context.Context, i int) (auth.Client, error) {
	s.mu.Lock()
	c, ok := s.oidc[i]
	s.mu.Unlock()
	if ok {
		return c, nil
	}
	is := s.ed.Auth.Issuers[i]
	redirect := s.redirectURI()
	if rec, err := s.app.FindFirstRecordByFilter(store.OIDCClients, "issuer = {:i} && redirect_uri = {:r}", dbx.Params{"i": is.Issuer, "r": redirect}); err == nil {
		sec, err := secretbox.Open(s.cfg.MasterKey, rec.GetString("client_secret"))
		if err != nil {
			return auth.Client{}, err
		}
		c = auth.Client{Issuer: is.Issuer, ClientID: rec.GetString("client_id"), ClientSecret: sec, RedirectURI: redirect}
	} else {
		name := s.ed.Edition
		if s.ed.Branding != nil {
			name = s.ed.Branding.Name
		}
		c, err = auth.Register(ctx, is.Issuer, redirect, name)
		if err != nil {
			return auth.Client{}, err
		}
		col, _ := s.app.FindCollectionByNameOrId(store.OIDCClients)
		rec := core.NewRecord(col)
		rec.Set("issuer", is.Issuer)
		rec.Set("client_id", c.ClientID)
		sealed, err := secretbox.Seal(s.cfg.MasterKey, c.ClientSecret)
		if err != nil {
			return auth.Client{}, err
		}
		rec.Set("client_secret", sealed)
		rec.Set("redirect_uri", redirect)
		if err := s.app.Save(rec); err != nil {
			return auth.Client{}, err
		}
	}
	s.mu.Lock()
	s.oidc[i] = c
	s.mu.Unlock()
	return c, nil
}

func (s *Server) signFlow(f flowState) string {
	raw, _ := json.Marshal(f)
	v := base64.RawURLEncoding.EncodeToString(raw)
	m := hmac.New(sha256.New, s.cfg.Secret)
	m.Write([]byte("flow:" + v))
	return v + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *Server) readFlow(r *http.Request) (flowState, bool) {
	c, err := r.Cookie(flowCookie)
	if err != nil {
		return flowState{}, false
	}
	v, sig, ok := strings.Cut(c.Value, ".")
	if !ok {
		return flowState{}, false
	}
	m := hmac.New(sha256.New, s.cfg.Secret)
	m.Write([]byte("flow:" + v))
	if !hmac.Equal([]byte(sig), []byte(base64.RawURLEncoding.EncodeToString(m.Sum(nil)))) {
		return flowState{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(v)
	var f flowState
	if err != nil || json.Unmarshal(raw, &f) != nil || time.Now().Unix() > f.Exp {
		return flowState{}, false
	}
	return f, true
}

func (s *Server) oidcRoute(w http.ResponseWriter, r *http.Request, rest string) {
	if s.ed.Auth == nil || s.ed.Auth.Kind != "oidc" {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if rest == "callback" {
		s.oidcCallback(ctx, w, r)
		return
	}
	idx, act, _ := strings.Cut(rest, "/")
	i, err := strconv.Atoi(idx)
	if err != nil || i < 0 || i >= len(s.ed.Auth.Issuers) || act != "start" {
		http.NotFound(w, r)
		return
	}
	c, err := s.oidcClient(ctx, i)
	if err != nil {
		s.flash(w, r, "Sign-in provider unavailable: "+err.Error())
		return
	}
	f := flowState{Flow: auth.NewFlow(), Issuer: i, Invite: trim(r.FormValue("invite"), 100), Exp: time.Now().Add(10 * time.Minute).Unix()}
	u, err := auth.AuthURL(ctx, c, f.Flow)
	if err != nil {
		s.flash(w, r, err.Error())
		return
	}
	http.SetCookie(w, &http.Cookie{Name: flowCookie, Value: s.signFlow(f), Path: "/_cp/oidc/", HttpOnly: true, Secure: s.sess.Secure, SameSite: http.SameSiteLaxMode, MaxAge: 600})
	http.Redirect(w, r, u, http.StatusFound)
}

func (s *Server) oidcCallback(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	f, ok := s.readFlow(r)
	http.SetCookie(w, &http.Cookie{Name: flowCookie, Value: "", Path: "/_cp/oidc/", MaxAge: -1})
	if !ok || r.URL.Query().Get("state") != f.State {
		s.flash(w, r, "The sign-in expired: try again.")
		return
	}
	c, err := s.oidcClient(ctx, f.Issuer)
	if err != nil {
		s.flash(w, r, err.Error())
		return
	}
	id, err := auth.Exchange(ctx, c, f.Flow, r.URL.Query().Get("code"))
	if err != nil {
		s.flash(w, r, "Sign-in failed: "+err.Error())
		return
	}
	if ir, err := s.app.FindFirstRecordByFilter(store.Identities, "issuer = {:i} && sub = {:s}", dbx.Params{"i": id.Issuer, "s": id.Sub}); err == nil {
		s.sess.Set(w, ir.GetString("user"))
		store.AuditLog(s.app, "", ir.GetString("user"), "auth.login", "oidc")
		http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
		return
	}
	if id.Email == "" {
		s.flash(w, r, "The provider did not share an email address.")
		return
	}
	if _, err := s.app.FindAuthRecordByEmail(store.Users, id.Email); err == nil {
		s.flash(w, r, "This email has an account with another sign-in method.")
		return
	}
	inv, err := s.checkInvite(f.Invite)
	if err != nil {
		s.flash(w, r, err.Error())
		return
	}
	u, err := s.newUser(id.Email, id.Name, auth.RandomString(24), inv)
	if err != nil {
		s.flash(w, r, "Sign-up failed: "+err.Error())
		return
	}
	col, _ := s.app.FindCollectionByNameOrId(store.Identities)
	ir := core.NewRecord(col)
	ir.Set("user", u.Id)
	ir.Set("issuer", id.Issuer)
	ir.Set("sub", id.Sub)
	if err := s.app.Save(ir); err != nil {
		s.flash(w, r, err.Error())
		return
	}
	s.sess.Set(w, u.Id)
	http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
}
