// Package forge implements Control Plane integrations with code forges:
// GitHub App RS256 authentication with short-lived installation tokens,
// signed webhook intake and SDLC event normalization (GitHub, GitLab, GitVerse),
// and normalized Forge CI check aggregation.
package forge

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultGitHubAPIBase is the default GitHub REST API base URL.
	DefaultGitHubAPIBase = "https://api.github.com"

	defaultRefreshMargin = 2 * time.Minute
	defaultHTTPTimeout   = 15 * time.Second
)

// DefaultLeastPrivilegePermissions returns the recommended least-privilege GitHub App
// installation permissions for Control Plane CI and PR workflows (never autonomous prod merge).
func DefaultLeastPrivilegePermissions() map[string]string {
	return map[string]string{
		"contents":      "read",
		"pull_requests": "write",
		"checks":        "read",
		"statuses":      "read",
	}
}

// TokenScope optionally narrows a GitHub App installation access token to specific
// repositories and permissions following least privilege.
type TokenScope struct {
	Repositories []string          `json:"repositories,omitempty"`
	Permissions  map[string]string `json:"permissions,omitempty"`
}

// InstallationToken is a short-lived GitHub App installation access token.
// Token values must never be logged.
type InstallationToken struct {
	Token        string            `json:"token"`
	ExpiresAt    time.Time         `json:"expires_at"`
	Permissions  map[string]string `json:"permissions,omitempty"`
	Repositories []string          `json:"repositories,omitempty"`
}

// TokenProvider mints or retrieves short-lived forge installation access tokens.
type TokenProvider interface {
	InstallationToken(ctx context.Context, installationID int64, scope *TokenScope) (InstallationToken, error)
}

// GitHubAppConfig configures a GitHubApp authenticator.
type GitHubAppConfig struct {
	AppID         string
	PrivateKeyPEM []byte
	APIBase       string
	HTTPClient    *http.Client
	Clock         func() time.Time
	RefreshMargin time.Duration
}

// GitHubApp authenticates as a GitHub App using RS256 JWTs and exchanges them for
// cached, short-lived installation access tokens.
type GitHubApp struct {
	appID         string
	key           *rsa.PrivateKey
	apiBase       string
	httpClient    *http.Client
	clock         func() time.Time
	refreshMargin time.Duration

	mu    sync.RWMutex
	cache map[string]InstallationToken
}

// ParseRSAPrivateKey parses a PEM-encoded PKCS#1 or PKCS#8 RSA private key.
func ParseRSAPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	if len(bytes.TrimSpace(pemBytes)) == 0 {
		return nil, errors.New("forge: empty private key PEM")
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("forge: invalid PEM block for RSA private key")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("forge: parse RSA private key: %w", err)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("forge: private key is not RSA")
	}
	return rsaKey, nil
}

// NewGitHubApp validates cfg and constructs a GitHubApp TokenProvider.
func NewGitHubApp(cfg GitHubAppConfig) (*GitHubApp, error) {
	appID := strings.TrimSpace(cfg.AppID)
	if appID == "" {
		return nil, errors.New("forge: GitHub App ID is required")
	}
	key, err := ParseRSAPrivateKey(cfg.PrivateKeyPEM)
	if err != nil {
		return nil, err
	}
	apiBase := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if apiBase == "" {
		apiBase = DefaultGitHubAPIBase
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	margin := cfg.RefreshMargin
	if margin <= 0 {
		margin = defaultRefreshMargin
	}
	return &GitHubApp{
		appID:         appID,
		key:           key,
		apiBase:       apiBase,
		httpClient:    client,
		clock:         clock,
		refreshMargin: margin,
		cache:         make(map[string]InstallationToken),
	}, nil
}

// NewGitHubAppFromEnv constructs a GitHubApp from CP_GITHUB_APP_* environment variables.
// Returns (nil, nil) when CP_GITHUB_APP_ID is unset.
func NewGitHubAppFromEnv(getenv func(string) string) (*GitHubApp, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	appID := strings.TrimSpace(getenv("CP_GITHUB_APP_ID"))
	if appID == "" {
		return nil, nil
	}
	var pemBytes []byte
	if keyFile := strings.TrimSpace(getenv("CP_GITHUB_APP_PRIVATE_KEY_FILE")); keyFile != "" {
		b, err := os.ReadFile(keyFile)
		if err != nil {
			return nil, fmt.Errorf("forge: read CP_GITHUB_APP_PRIVATE_KEY_FILE: %w", err)
		}
		pemBytes = b
	} else if raw := strings.TrimSpace(getenv("CP_GITHUB_APP_PRIVATE_KEY")); raw != "" {
		// Support single-line env values with literal newline escapes.
		pemBytes = []byte(strings.ReplaceAll(raw, "\\n", "\n"))
	} else {
		return nil, errors.New("forge: CP_GITHUB_APP_ID is set but neither CP_GITHUB_APP_PRIVATE_KEY_FILE nor CP_GITHUB_APP_PRIVATE_KEY is provided")
	}
	return NewGitHubApp(GitHubAppConfig{
		AppID:         appID,
		PrivateKeyPEM: pemBytes,
		APIBase:       getenv("CP_GITHUB_API_BASE"),
	})
}

// AppJWT signs a short-lived RS256 JWT for GitHub App authentication.
// Issued-at is set 60s in the past to allow clock drift; expiry is 9 minutes ahead (under GitHub's 10m maximum).
func (g *GitHubApp) AppJWT() (string, error) {
	now := g.clock().UTC()
	headerJSON, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}{
		Alg: "RS256",
		Typ: "JWT",
	})
	if err != nil {
		return "", err
	}
	claimsJSON, err := json.Marshal(struct {
		IAT int64  `json:"iat"`
		EXP int64  `json:"exp"`
		ISS string `json:"iss"`
	}{
		IAT: now.Add(-60 * time.Second).Unix(),
		EXP: now.Add(9 * time.Minute).Unix(),
		ISS: g.appID,
	})
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, g.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("forge: sign RS256 JWT: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// InstallationToken returns a cached or freshly minted short-lived installation access token.
func (g *GitHubApp) InstallationToken(ctx context.Context, installationID int64, scope *TokenScope) (InstallationToken, error) {
	if installationID <= 0 {
		return InstallationToken{}, errors.New("forge: installationID must be positive")
	}
	key := cacheKey(installationID, scope)
	now := g.clock().UTC()

	g.mu.RLock()
	if cached, ok := g.cache[key]; ok && now.Add(g.refreshMargin).Before(cached.ExpiresAt) {
		g.mu.RUnlock()
		return cached, nil
	}
	g.mu.RUnlock()

	jwtToken, err := g.AppJWT()
	if err != nil {
		return InstallationToken{}, err
	}

	var reqBody io.Reader
	if scope != nil && (len(scope.Repositories) > 0 || len(scope.Permissions) > 0) {
		b, err := json.Marshal(scope)
		if err != nil {
			return InstallationToken{}, err
		}
		reqBody = bytes.NewReader(b)
	}

	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", g.apiBase, installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, reqBody)
	if err != nil {
		return InstallationToken{}, err
	}
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := g.httpClient.Do(req)
	if err != nil {
		return InstallationToken{}, fmt.Errorf("forge: request installation token: %w", err)
	}
	defer res.Body.Close()

	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return InstallationToken{}, fmt.Errorf("forge: read installation token response: %w", err)
	}
	if res.StatusCode != http.StatusCreated && res.StatusCode != http.StatusOK {
		return InstallationToken{}, fmt.Errorf("forge: installation token exchange failed with HTTP %d", res.StatusCode)
	}

	var raw struct {
		Token        string            `json:"token"`
		ExpiresAt    time.Time         `json:"expires_at"`
		Permissions  map[string]string `json:"permissions"`
		Repositories []struct {
			Name string `json:"name"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return InstallationToken{}, fmt.Errorf("forge: decode installation token response: %w", err)
	}
	if raw.Token == "" {
		return InstallationToken{}, errors.New("forge: installation token response missing token")
	}
	if raw.ExpiresAt.IsZero() {
		raw.ExpiresAt = now.Add(time.Hour)
	}
	repos := make([]string, 0, len(raw.Repositories))
	for _, r := range raw.Repositories {
		if r.Name != "" {
			repos = append(repos, r.Name)
		}
	}

	tok := InstallationToken{
		Token:        raw.Token,
		ExpiresAt:    raw.ExpiresAt.UTC(),
		Permissions:  raw.Permissions,
		Repositories: repos,
	}

	g.mu.Lock()
	g.cache[key] = tok
	g.mu.Unlock()

	return tok, nil
}

func cacheKey(installationID int64, scope *TokenScope) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d", installationID)
	if scope == nil {
		return b.String()
	}
	if len(scope.Repositories) > 0 {
		repos := append([]string(nil), scope.Repositories...)
		sort.Strings(repos)
		b.WriteString("|r:")
		b.WriteString(strings.Join(repos, ","))
	}
	if len(scope.Permissions) > 0 {
		keys := make([]string, 0, len(scope.Permissions))
		for k := range scope.Permissions {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString("|p:")
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(scope.Permissions[k])
		}
	}
	return b.String()
}
