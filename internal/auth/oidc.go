package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// Client is a registered OIDC client of one issuer.
type Client struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	RedirectURI  string
}

// Identity is what the control plane keeps from a sign-in.
type Identity struct {
	Issuer, Sub, Email, Name string
}

// Register performs RFC 7591 dynamic client registration at the issuer's registration_endpoint (from discovery).
func Register(ctx context.Context, issuer, redirectURI, clientName string) (Client, error) {
	p, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return Client{}, fmt.Errorf("oidc discovery %s: %w", issuer, err)
	}
	var meta struct {
		Registration string `json:"registration_endpoint"`
	}
	if err := p.Claims(&meta); err != nil || meta.Registration == "" {
		return Client{}, errors.New("oidc: the issuer has no registration_endpoint (RFC 7591 dynamic client registration is required)")
	}
	body, _ := json.Marshal(map[string]any{
		"redirect_uris":              []string{redirectURI},
		"client_name":                clientName,
		"grant_types":                []string{"authorization_code"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "client_secret_basic",
		"scope":                      "openid email profile",
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, meta.Registration, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return Client{}, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusCreated && res.StatusCode != http.StatusOK {
		return Client{}, fmt.Errorf("oidc registration: HTTP %d", res.StatusCode)
	}
	var out struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.ClientID == "" {
		return Client{}, errors.New("oidc registration: no client_id in the answer")
	}
	return Client{Issuer: issuer, ClientID: out.ClientID, ClientSecret: out.ClientSecret, RedirectURI: redirectURI}, nil
}

// Flow is one sign-in attempt (kept in a short-lived cookie by the caller).
type Flow struct {
	State, Nonce, Verifier string
}

// NewFlow makes state, nonce and a PKCE verifier.
func NewFlow() Flow {
	return Flow{State: RandomString(24), Nonce: RandomString(24), Verifier: RandomString(48)}
}

func challenge(v string) string {
	s := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(s[:])
}

func config(ctx context.Context, c Client) (*oauth2.Config, *oidc.Provider, error) {
	p, err := oidc.NewProvider(ctx, c.Issuer)
	if err != nil {
		return nil, nil, err
	}
	return &oauth2.Config{ClientID: c.ClientID, ClientSecret: c.ClientSecret, RedirectURL: c.RedirectURI, Endpoint: p.Endpoint(), Scopes: []string{oidc.ScopeOpenID, "email", "profile"}}, p, nil
}

// AuthURL is where the browser goes to sign in.
func AuthURL(ctx context.Context, c Client, f Flow) (string, error) {
	cfg, _, err := config(ctx, c)
	if err != nil {
		return "", err
	}
	return cfg.AuthCodeURL(f.State, oidc.Nonce(f.Nonce), oauth2.SetAuthURLParam("code_challenge", challenge(f.Verifier)), oauth2.SetAuthURLParam("code_challenge_method", "S256")), nil
}

// Exchange trades the code for tokens and verifies the ID token (issuer, audience, expiry, nonce).
func Exchange(ctx context.Context, c Client, f Flow, code string) (Identity, error) {
	cfg, p, err := config(ctx, c)
	if err != nil {
		return Identity{}, err
	}
	tok, err := cfg.Exchange(ctx, code, oauth2.SetAuthURLParam("code_verifier", f.Verifier))
	if err != nil {
		return Identity{}, fmt.Errorf("oidc token: %w", err)
	}
	raw, ok := tok.Extra("id_token").(string)
	if !ok {
		return Identity{}, errors.New("oidc: no id_token")
	}
	idt, err := p.Verifier(&oidc.Config{ClientID: c.ClientID}).Verify(ctx, raw)
	if err != nil {
		return Identity{}, fmt.Errorf("oidc id_token: %w", err)
	}
	if idt.Nonce != f.Nonce {
		return Identity{}, errors.New("oidc: nonce mismatch")
	}
	var cl struct {
		Email string `json:"email"`
		Name  string `json:"name"`
	}
	_ = idt.Claims(&cl)
	if cl.Email == "" {
		return Identity{}, errors.New("oidc: the issuer did not return an email (scope email)")
	}
	return Identity{Issuer: c.Issuer, Sub: idt.Subject, Email: cl.Email, Name: cl.Name}, nil
}
