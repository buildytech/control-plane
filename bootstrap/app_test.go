package bootstrap_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"go.laravel.com/console"

	"github.com/buildytech/control-plane/bootstrap"
	cpconfig "github.com/buildytech/control-plane/config"
	"github.com/buildytech/control-plane/internal/edition"
	"github.com/buildytech/control-plane/internal/license"
	"github.com/buildytech/control-plane/internal/store"
	cpweb "github.com/buildytech/control-plane/internal/web"
)

func testEdition() *edition.Edition {
	return &edition.Edition{
		Edition:  "test-saas",
		Profile:  "saas",
		Contour:  "eu",
		Branding: &edition.Branding{Name: "Test CP", AppDomain: "cp.example.test"},
		Auth:     &edition.Auth{Kind: "local"},
		Plans: []edition.Plan{
			{ID: "free", Name: "Free", Limits: edition.Limits{Cells: 1, Projects: 2, Members: 1, SleepAfterMinutes: 15}},
		},
	}
}

func TestLaravelAppHTTPAndSecurityHeaders(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CP_DATA", dir)
	t.Setenv("DATABASE_URL", "")
	t.Setenv("APP_KEY", "")
	if err := cpconfig.PrepareLaravelEnv(dir, "127.0.0.1:8090"); err != nil {
		t.Fatalf("PrepareLaravelEnv: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, "control-plane.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	srv, err := cpweb.New(st, cpweb.Config{
		Edition:   testEdition(),
		Secret:    bytes.Repeat([]byte("k"), 32),
		Listen:    "127.0.0.1:8090",
		PublicURL: "https://cp.example.test",
		DataDir:   dir,
		License:   license.BaseMode("test"),
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}

	app, err := bootstrap.New(srv)
	if err != nil {
		t.Fatalf("bootstrap.New: %v", err)
	}
	defer app.Close()

	// 1. /_cp/healthz served through Laravel Go router with SecurityHeaders middleware.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/_cp/healthz", nil)
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/_cp/healthz status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected Laravel SecurityHeaders X-Content-Type-Options=nosniff, got %q", rec.Header().Get("X-Content-Type-Options"))
	}
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode healthz JSON: %v", err)
	}
	if ok, _ := health["ok"].(bool); !ok {
		t.Fatalf("healthz ok = %v, want true", health["ok"])
	}

	// 2. /gw/ rejects forwarded external requests (loopback-only gateway).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/gw/openai/v1/chat/completions", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.10")
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("/gw/ forwarded status = %d, want 404", rec.Code)
	}

	// 3. /_cp/api/signals requires authentication (401 JSON).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/_cp/api/signals", nil)
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/_cp/api/signals unauth status = %d, want 401", rec.Code)
	}

	// 4. /_cp/api/context/providers requires authentication (401 JSON).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/_cp/api/context/providers", nil)
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/_cp/api/context/providers unauth status = %d, want 401", rec.Code)
	}

	// 5. /_cp/login rejects cross-site POST (403 Same-Origin guard).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/_cp/login", strings.NewReader("email=a@b.c"))
	req.Host = "cp.example.test"
	req.Header.Set("Origin", "https://evil.example")
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST /_cp/login status = %d, want 403", rec.Code)
	}
}

func TestLaravelMigrationsAndEntityCommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CP_DATA", dir)
	t.Setenv("DATABASE_URL", "")
	t.Setenv("APP_KEY", "")
	if err := cpconfig.PrepareLaravelEnv(dir, "127.0.0.1:8090"); err != nil {
		t.Fatalf("PrepareLaravelEnv: %v", err)
	}

	app, err := bootstrap.NewConsole()
	if err != nil {
		t.Fatalf("bootstrap.NewConsole: %v", err)
	}
	defer app.Close()

	ctx := context.Background()

	// Run Laravel Go migrate --force to create all 20 Entity v3 tables + _entity_meta.
	var migOut bytes.Buffer
	if err := app.Call(ctx, console.New(nil, &migOut, &migOut), "migrate", "--force"); err != nil {
		t.Fatalf("migrate --force: %v\noutput: %s", err, migOut.String())
	}

	// entity:fingerprint prints the canonical 3:... digest.
	var fpOut bytes.Buffer
	if err := app.Call(ctx, console.New(nil, &fpOut, &fpOut), "entity:fingerprint"); err != nil {
		t.Fatalf("entity:fingerprint: %v", err)
	}
	fp := strings.TrimSpace(fpOut.String())
	if !strings.HasPrefix(fp, "3:") {
		t.Fatalf("entity:fingerprint = %q, want 3: prefix", fp)
	}

	// entity:ddl prints CREATE TABLE statements.
	var ddlOut bytes.Buffer
	if err := app.Call(ctx, console.New(nil, &ddlOut, &ddlOut), "entity:ddl"); err != nil {
		t.Fatalf("entity:ddl: %v", err)
	}
	if !strings.Contains(ddlOut.String(), `CREATE TABLE IF NOT EXISTS "delivery_runs"`) {
		t.Fatalf("entity:ddl missing delivery_runs table")
	}

	// entity:bind verifies zero drift on the migrated database.
	var bindOut bytes.Buffer
	if err := app.Call(ctx, console.New(nil, &bindOut, &bindOut), "entity:bind"); err != nil {
		t.Fatalf("entity:bind failed: %v\noutput: %s", err, bindOut.String())
	}
	var rep store.BindReport
	if err := json.Unmarshal(bindOut.Bytes(), &rep); err != nil {
		t.Fatalf("decode entity:bind JSON: %v\nraw: %s", err, bindOut.String())
	}
	if !rep.OK || rep.TableCount != 20 || rep.Fingerprint != fp {
		t.Fatalf("unexpected bind report: %+v", rep)
	}
}
