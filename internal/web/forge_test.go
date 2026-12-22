package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"

	"github.com/buildytech/control-plane/internal/edition"
	"github.com/buildytech/control-plane/internal/forge"
	"github.com/buildytech/control-plane/internal/store"
)

type fakeForgeTokens struct{}

func (fakeForgeTokens) InstallationToken(_ context.Context, _ int64, _ *forge.TokenScope) (forge.InstallationToken, error) {
	return forge.InstallationToken{Token: "ghs_test_token", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func signGH(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func newTestServer(t *testing.T, env map[string]string, apiBase string, onEvent forge.EventHandler) (*Server, *core.Record) {
	t.Helper()
	dir := t.TempDir()
	app := pocketbase.NewWithConfig(pocketbase.Config{
		DefaultDataDir:  filepath.Join(dir, "pb"),
		HideStartBanner: true,
	})
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("bootstrap pocketbase: %v", err)
	}
	t.Cleanup(func() { _ = app.ResetBootstrapState() })
	if err := store.Ensure(app); err != nil {
		t.Fatalf("store.Ensure: %v", err)
	}

	ed := &edition.Edition{
		Edition: "test-saas",
		Profile: "saas-eu",
		Contour: "eu",
		Branding: &edition.Branding{
			Name:      "Test",
			AppDomain: "cp.example.test",
		},
	}

	srv, err := New(app, Config{
		Edition:      ed,
		Secret:       []byte("0123456789abcdef0123456789abcdef"),
		Listen:       "127.0.0.1:8090",
		PublicURL:    "https://cp.example.test",
		DataDir:      dir,
		Getenv:       func(k string) string { return env[k] },
		ForgeTokens:  fakeForgeTokens{},
		ForgeAPIBase: apiBase,
		OnForgeEvent: onEvent,
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}

	// Create a signed-in user for authenticated /_cp/api/forge/* tests.
	usersCol, err := app.FindCollectionByNameOrId(store.Users)
	if err != nil {
		t.Fatalf("find users collection: %v", err)
	}
	u := core.NewRecord(usersCol)
	u.SetEmail("operator@example.test")
	u.SetPassword("StrongTestPass123!")
	if err := app.Save(u); err != nil {
		t.Fatalf("save test user: %v", err)
	}
	return srv, u
}

func authCookieFor(t *testing.T, srv *Server, userID string) *http.Cookie {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.sess.Set(rec, userID)
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie")
	}
	return cookies[0]
}

func TestForgeWebhooksAndAPI_EndToEnd(t *testing.T) {
	ghAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/buildytech/control-plane/commits/main/check-runs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"check_runs": []map[string]any{
					{"name": "unit-tests", "status": "completed", "conclusion": "success", "details_url": "https://ci/run/1"},
				},
			})
		case "/repos/buildytech/control-plane/commits/main/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statuses": []map[string]any{
					{"context": "vet", "state": "success"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghAPI.Close()

	env := map[string]string{
		"CP_GITHUB_WEBHOOK_SECRET": "gh_wh_secret",
		"CP_GITLAB_WEBHOOK_SECRET": "gl_wh_secret",
	}
	var dispatched atomic.Int32
	srv, user := newTestServer(t, env, ghAPI.URL, func(_ context.Context, _ forge.DeliveryEvent) {
		dispatched.Add(1)
	})
	cookie := authCookieFor(t, srv, user.Id)

	// 1. Invalid GitHub signature -> 401.
	payload := []byte(`{"action":"opened","repository":{"full_name":"buildytech/control-plane"},"installation":{"id":321},"sender":{"login":"octocat"},"pull_request":{"number":42,"title":"Add forge","head":{"ref":"main","sha":"deadbeef"}}}`)
	reqBad := httptest.NewRequest(http.MethodPost, "/_cp/hooks/github", bytes.NewReader(payload))
	reqBad.Header.Set("X-GitHub-Event", "pull_request")
	reqBad.Header.Set("X-GitHub-Delivery", "del-42")
	reqBad.Header.Set("X-Hub-Signature-256", "sha256=0000000000000000000000000000000000000000000000000000000000000000")
	recBad := httptest.NewRecorder()
	srv.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("bad sig status=%d, want 401", recBad.Code)
	}

	// 2. Valid GitHub signature -> 202 Accepted, persisted, callback invoked once.
	reqOK := httptest.NewRequest(http.MethodPost, "/_cp/hooks/github", bytes.NewReader(payload))
	reqOK.Header.Set("X-GitHub-Event", "pull_request")
	reqOK.Header.Set("X-GitHub-Delivery", "del-42")
	reqOK.Header.Set("X-Hub-Signature-256", signGH("gh_wh_secret", payload))
	recOK := httptest.NewRecorder()
	srv.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusAccepted {
		t.Fatalf("valid sig status=%d body=%s, want 202", recOK.Code, recOK.Body.String())
	}
	if dispatched.Load() != 1 {
		t.Fatalf("dispatched=%d, want 1", dispatched.Load())
	}

	// 3. Duplicate delivery -> 200 OK with duplicate=true, callback NOT re-invoked.
	reqDup := httptest.NewRequest(http.MethodPost, "/_cp/hooks/github", bytes.NewReader(payload))
	reqDup.Header.Set("X-GitHub-Event", "pull_request")
	reqDup.Header.Set("X-GitHub-Delivery", "del-42")
	reqDup.Header.Set("X-Hub-Signature-256", signGH("gh_wh_secret", payload))
	recDup := httptest.NewRecorder()
	srv.ServeHTTP(recDup, reqDup)
	if recDup.Code != http.StatusOK {
		t.Fatalf("duplicate status=%d, want 200", recDup.Code)
	}
	var dupResp struct {
		OK        bool `json:"ok"`
		Duplicate bool `json:"duplicate"`
	}
	if err := json.Unmarshal(recDup.Body.Bytes(), &dupResp); err != nil || !dupResp.OK || !dupResp.Duplicate {
		t.Fatalf("unexpected duplicate response: %s", recDup.Body.String())
	}
	if dispatched.Load() != 1 {
		t.Fatalf("dispatched after dup=%d, want 1", dispatched.Load())
	}

	// 4. Valid GitLab webhook -> 202 Accepted.
	glPayload := []byte(`{"object_kind":"pipeline","user":{"username":"ci"},"project":{"path_with_namespace":"buildytech/control-plane"},"object_attributes":{"status":"success","ref":"main","sha":"cafe1234"}}`)
	reqGL := httptest.NewRequest(http.MethodPost, "/_cp/hooks/gitlab", bytes.NewReader(glPayload))
	reqGL.Header.Set("X-Gitlab-Token", "gl_wh_secret")
	reqGL.Header.Set("X-Gitlab-Event-UUID", "gl-del-1")
	recGL := httptest.NewRecorder()
	srv.ServeHTTP(recGL, reqGL)
	if recGL.Code != http.StatusAccepted {
		t.Fatalf("gitlab webhook status=%d body=%s, want 202", recGL.Code, recGL.Body.String())
	}

	// 5. Unauthenticated /_cp/api/forge/events -> 401.
	reqUnauth := httptest.NewRequest(http.MethodGet, "/_cp/api/forge/events", nil)
	recUnauth := httptest.NewRecorder()
	srv.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth events status=%d, want 401", recUnauth.Code)
	}

	// 6. Authenticated /_cp/api/forge/events with filter -> returns persisted event.
	reqEvents := httptest.NewRequest(http.MethodGet, "/_cp/api/forge/events?provider=github&repo=buildytech/control-plane&event_type=pull_request", nil)
	reqEvents.AddCookie(cookie)
	recEvents := httptest.NewRecorder()
	srv.ServeHTTP(recEvents, reqEvents)
	if recEvents.Code != http.StatusOK {
		t.Fatalf("events status=%d body=%s, want 200", recEvents.Code, recEvents.Body.String())
	}
	var eventsResp struct {
		Count  int                   `json:"count"`
		Events []forge.DeliveryEvent `json:"events"`
	}
	if err := json.Unmarshal(recEvents.Body.Bytes(), &eventsResp); err != nil {
		t.Fatalf("decode events response: %v", err)
	}
	if eventsResp.Count != 1 || len(eventsResp.Events) != 1 || eventsResp.Events[0].DeliveryID != "del-42" || eventsResp.Events[0].PRNumber != 42 {
		t.Fatalf("unexpected events response: %+v", eventsResp)
	}

	// 7. Authenticated /_cp/api/forge/checks -> live aggregated ChecksSummary.
	reqChecks := httptest.NewRequest(http.MethodGet, "/_cp/api/forge/checks?owner=buildytech&repo=control-plane&ref=main&installation_id=321", nil)
	reqChecks.AddCookie(cookie)
	recChecks := httptest.NewRecorder()
	srv.ServeHTTP(recChecks, reqChecks)
	if recChecks.Code != http.StatusOK {
		t.Fatalf("checks status=%d body=%s, want 200", recChecks.Code, recChecks.Body.String())
	}
	var summary forge.ChecksSummary
	if err := json.Unmarshal(recChecks.Body.Bytes(), &summary); err != nil {
		t.Fatalf("decode checks summary: %v", err)
	}
	if summary.OverallState != forge.ChecksStatePassed || summary.Total != 2 || summary.Passed != 2 {
		t.Fatalf("unexpected checks summary: %+v", summary)
	}
}

func TestForgeWebhook_FailClosedWhenUnconfigured(t *testing.T) {
	srv, _ := newTestServer(t, map[string]string{}, "", nil)
	req := httptest.NewRequest(http.MethodPost, "/_cp/hooks/github", bytes.NewReader([]byte("{}")))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured github webhook status=%d, want 503", rec.Code)
	}
}
