// Package auth holds the control plane's sign-in: an HMAC-signed session cookie, the local Entity adapter (built-in
// users with email and password) and the oidc adapter (any OpenID Connect issuer, client registered once by RFC 7591
// dynamic client registration). Only sub, email and name are kept from an identity.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Sessions signs and checks the session cookie (user id and expiry).
type Sessions struct {
	Key    []byte
	Cookie string
	Secure bool
	TTL    time.Duration
}

func (s *Sessions) sign(v string) string {
	m := hmac.New(sha256.New, s.Key)
	m.Write([]byte(v))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// Set starts a session for userID.
func (s *Sessions) Set(w http.ResponseWriter, userID string) {
	exp := time.Now().Add(s.TTL).Unix()
	v := userID + "." + strconv.FormatInt(exp, 10)
	http.SetCookie(w, &http.Cookie{Name: s.Cookie, Value: v + "." + s.sign(v), Path: "/", HttpOnly: true, Secure: s.Secure, SameSite: http.SameSiteLaxMode, MaxAge: int(s.TTL.Seconds())})
}

// Clear ends the session.
func (s *Sessions) Clear(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: s.Cookie, Value: "", Path: "/", HttpOnly: true, Secure: s.Secure, SameSite: http.SameSiteLaxMode, MaxAge: -1})
}

// User returns the signed-in user id or "".
func (s *Sessions) User(r *http.Request) string {
	c, err := r.Cookie(s.Cookie)
	if err != nil {
		return ""
	}
	i := strings.LastIndexByte(c.Value, '.')
	if i < 0 {
		return ""
	}
	v, sig := c.Value[:i], c.Value[i+1:]
	if !hmac.Equal([]byte(sig), []byte(s.sign(v))) {
		return ""
	}
	j := strings.LastIndexByte(v, '.')
	if j < 0 {
		return ""
	}
	exp, err := strconv.ParseInt(v[j+1:], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return ""
	}
	return v[:j]
}

// RandomString is n random bytes, base64url.
func RandomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
