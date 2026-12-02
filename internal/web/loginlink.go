package web

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/buildytech/control-plane/internal/auth"
	"github.com/buildytech/control-plane/internal/secretbox"
	"github.com/buildytech/control-plane/internal/store"
)

// LoginLinkTTL is how long an emergency sign-in link lives.
const LoginLinkTTL = 10 * time.Minute

func hashToken(t string) string {
	h := sha256.Sum256([]byte("login-link:" + t))
	return hex.EncodeToString(h[:])
}

// NewLoginLink makes a one-time emergency sign-in link for email (control-plane admin login-link, ADR 0004 section 4):
// for an owner locked out by a broken login provider. Only its hash is stored; it is written to the audit log.
func NewLoginLink(app core.App, email string) (string, error) {
	u, err := app.FindAuthRecordByEmail(store.Users, email)
	if err != nil {
		return "", fmt.Errorf("no user %s", email)
	}
	tok := auth.RandomString(32)
	col, err := app.FindCollectionByNameOrId(store.LoginLinks)
	if err != nil {
		return "", err
	}
	r := core.NewRecord(col)
	r.Set("user", u.Id)
	r.Set("token_hash", hashToken(tok))
	r.Set("expires", time.Now().Add(LoginLinkTTL).Unix())
	r.Set("used", false)
	if err := app.Save(r); err != nil {
		return "", err
	}
	store.AuditLog(app, "", "operator", "auth.login-link.issued", u.Id)
	return "/_cp/login-link?t=" + tok, nil
}

var loginLinkPage = template.Must(template.New("ll").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><link rel="stylesheet" href="/_cp/style.css"><title>Emergency sign-in</title></head>
<body><main class="wrap"><h1>Emergency sign-in</h1><p>This one-time link was made on the server with <code>control-plane admin login-link</code>.</p>
<form method="post" action="/_cp/login-link"><input type="hidden" name="t" value="{{.}}"><button>Sign in</button></form></main></body></html>`))

// loginLink: GET shows a button (link scanners must not spend the link), POST signs in once.
func (s *Server) loginLink(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Referrer-Policy", "no-referrer")
		_ = loginLinkPage.Execute(w, r.URL.Query().Get("t"))
		return
	}
	if r.Method != http.MethodPost || !sameOrigin(r) {
		http.NotFound(w, r)
		return
	}
	uid, err := s.useLoginLink(r.FormValue("t"))
	if err != nil {
		time.Sleep(400 * time.Millisecond)
		s.flash(w, r, err.Error())
		return
	}
	s.sess.Set(w, uid)
	store.AuditLog(s.app, "", uid, "auth.login", "login-link")
	http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
}

func (s *Server) useLoginLink(tok string) (string, error) {
	bad := errors.New("this sign-in link is not valid, was used or expired: make a new one on the server")
	if tok == "" {
		return "", bad
	}
	var uid string
	err := s.app.RunInTransaction(func(tx core.App) error {
		rec, err := tx.FindFirstRecordByFilter(store.LoginLinks, "token_hash = {:h} && used = false", dbx.Params{"h": hashToken(tok)})
		if err != nil || int64(rec.GetFloat("expires")) < time.Now().Unix() {
			return bad
		}
		rec.Set("used", true)
		if err := tx.Save(rec); err != nil {
			return err
		}
		uid = rec.GetString("user")
		return nil
	})
	return uid, err
}

// SealSecrets encrypts client secrets stored in plain text by earlier versions (once, at start).
func (s *Server) SealSecrets() error {
	rs, err := s.app.FindAllRecords(store.OIDCClients)
	if err != nil {
		return err
	}
	for _, r := range rs {
		v := r.GetString("client_secret")
		if v == "" || secretbox.Sealed(v) {
			continue
		}
		sealed, err := secretbox.Seal(s.cfg.MasterKey, v)
		if err != nil {
			return err
		}
		r.Set("client_secret", sealed)
		if err := s.app.Save(r); err != nil {
			return err
		}
	}
	return nil
}
