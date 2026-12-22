package forge

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func generateTestRSAKey(t *testing.T) (*rsa.PrivateKey, []byte, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	pkcs1 := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	pkcs8Bytes, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal PKCS8: %v", err)
	}
	pkcs8 := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: pkcs8Bytes,
	})
	return key, pkcs1, pkcs8
}

func TestParseRSAPrivateKey_PKCS1AndPKCS8(t *testing.T) {
	orig, pkcs1, pkcs8 := generateTestRSAKey(t)

	k1, err := ParseRSAPrivateKey(pkcs1)
	if err != nil {
		t.Fatalf("parse PKCS1: %v", err)
	}
	if k1.N.Cmp(orig.N) != 0 {
		t.Fatal("PKCS1 modulus mismatch")
	}

	k8, err := ParseRSAPrivateKey(pkcs8)
	if err != nil {
		t.Fatalf("parse PKCS8: %v", err)
	}
	if k8.N.Cmp(orig.N) != 0 {
		t.Fatal("PKCS8 modulus mismatch")
	}
}

func TestGitHubApp_AppJWT_RS256(t *testing.T) {
	key, pkcs1, _ := generateTestRSAKey(t)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	app, err := NewGitHubApp(GitHubAppConfig{
		AppID:         "123456",
		PrivateKeyPEM: pkcs1,
		Clock:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewGitHubApp: %v", err)
	}

	tok, err := app.AppJWT()
	if err != nil {
		t.Fatalf("AppJWT: %v", err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT parts, got %d", len(parts))
	}

	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode header: %v", err)
	}
	var hdr struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		t.Fatalf("unmarshal header: %v", err)
	}
	if hdr.Alg != "RS256" || hdr.Typ != "JWT" {
		t.Fatalf("unexpected JWT header: %+v", hdr)
	}

	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode claims: %v", err)
	}
	var claims struct {
		IAT int64  `json:"iat"`
		EXP int64  `json:"exp"`
		ISS string `json:"iss"`
	}
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		t.Fatalf("unmarshal claims: %v", err)
	}
	if claims.ISS != "123456" {
		t.Fatalf("iss=%q, want 123456", claims.ISS)
	}
	if claims.IAT != now.Add(-60*time.Second).Unix() {
		t.Fatalf("iat=%d, want %d", claims.IAT, now.Add(-60*time.Second).Unix())
	}
	if claims.EXP != now.Add(9*time.Minute).Unix() {
		t.Fatalf("exp=%d, want %d", claims.EXP, now.Add(9*time.Minute).Unix())
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode signature: %v", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sigBytes); err != nil {
		t.Fatalf("RS256 signature verification failed: %v", err)
	}
}

func TestGitHubApp_InstallationToken_CacheAndRefresh(t *testing.T) {
	_, _, pkcs8 := generateTestRSAKey(t)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method=%s, want POST", r.Method)
		}
		if r.URL.Path != "/app/installations/999/access_tokens" {
			t.Errorf("path=%s", r.URL.Path)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Errorf("missing Bearer JWT auth header")
		}
		var scope TokenScope
		if err := json.NewDecoder(r.Body).Decode(&scope); err != nil {
			t.Errorf("decode scope: %v", err)
		}
		if len(scope.Repositories) != 1 || scope.Repositories[0] != "control-plane" {
			t.Errorf("unexpected scope repositories: %+v", scope.Repositories)
		}
		if scope.Permissions["checks"] != "read" {
			t.Errorf("unexpected scope permissions: %+v", scope.Permissions)
		}

		n := calls.Add(1)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "ghs_token_" + string(rune('0'+n)),
			"expires_at": now.Add(10 * time.Minute).Format(time.RFC3339),
			"permissions": map[string]string{
				"checks": "read",
			},
			"repositories": []map[string]string{
				{"name": "control-plane"},
			},
		})
	}))
	defer srv.Close()

	app, err := NewGitHubApp(GitHubAppConfig{
		AppID:         "42",
		PrivateKeyPEM: pkcs8,
		APIBase:       srv.URL,
		Clock:         func() time.Time { return now },
		RefreshMargin: 2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("NewGitHubApp: %v", err)
	}

	scope := &TokenScope{
		Repositories: []string{"control-plane"},
		Permissions:  map[string]string{"checks": "read"},
	}

	tok1, err := app.InstallationToken(context.Background(), 999, scope)
	if err != nil {
		t.Fatalf("first InstallationToken: %v", err)
	}
	if tok1.Token != "ghs_token_1" || calls.Load() != 1 {
		t.Fatalf("tok1=%q calls=%d", tok1.Token, calls.Load())
	}

	// Still within cache window -> must not call upstream again.
	now = now.Add(5 * time.Minute)
	tok2, err := app.InstallationToken(context.Background(), 999, scope)
	if err != nil {
		t.Fatalf("cached InstallationToken: %v", err)
	}
	if tok2.Token != "ghs_token_1" || calls.Load() != 1 {
		t.Fatalf("expected cache hit: tok2=%q calls=%d", tok2.Token, calls.Load())
	}

	// Inside the 2-minute safety margin -> must refresh.
	now = now.Add(4 * time.Minute) // now = +9m, expires at +10m (< 2m left)
	tok3, err := app.InstallationToken(context.Background(), 999, scope)
	if err != nil {
		t.Fatalf("refreshed InstallationToken: %v", err)
	}
	if tok3.Token != "ghs_token_2" || calls.Load() != 2 {
		t.Fatalf("expected refresh: tok3=%q calls=%d", tok3.Token, calls.Load())
	}
}

func TestNewGitHubAppFromEnv(t *testing.T) {
	_, pkcs1, _ := generateTestRSAKey(t)

	// Unconfigured returns (nil, nil).
	app, err := NewGitHubAppFromEnv(func(string) string { return "" })
	if err != nil || app != nil {
		t.Fatalf("expected (nil, nil), got (%v, %v)", app, err)
	}

	// Key file works.
	keyPath := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(keyPath, pkcs1, 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"CP_GITHUB_APP_ID":               "777",
		"CP_GITHUB_APP_PRIVATE_KEY_FILE": keyPath,
	}
	app, err = NewGitHubAppFromEnv(func(k string) string { return env[k] })
	if err != nil || app == nil {
		t.Fatalf("expected valid app from key file, got (%v, %v)", app, err)
	}

	// Inline escaped key works.
	escaped := strings.ReplaceAll(string(pkcs1), "\n", "\\n")
	envInline := map[string]string{
		"CP_GITHUB_APP_ID":          "778",
		"CP_GITHUB_APP_PRIVATE_KEY": escaped,
	}
	app, err = NewGitHubAppFromEnv(func(k string) string { return envInline[k] })
	if err != nil || app == nil {
		t.Fatalf("expected valid app from inline key, got (%v, %v)", app, err)
	}
}
