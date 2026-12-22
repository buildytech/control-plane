package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"

	"github.com/buildytech/control-plane/internal/cells"
	"github.com/buildytech/control-plane/internal/delivery"
	"github.com/buildytech/control-plane/internal/edition"
	"github.com/buildytech/control-plane/internal/store"
)

type testDeliveryExec struct {
	wsID   string
	sessID string
	runID  string
	verSt  string
	calls  int
}

func (e *testDeliveryExec) CreateWorkspace(_ context.Context, _ string) (string, error) {
	e.calls++
	if e.wsID == "" {
		return "ws_cell_1", nil
	}
	return e.wsID, nil
}

func (e *testDeliveryExec) CreateSession(_ context.Context, _, _, _ string) (string, error) {
	e.calls++
	if e.sessID == "" {
		return "sess_cell_1", nil
	}
	return e.sessID, nil
}

func (e *testDeliveryExec) SendMessage(_ context.Context, _, _, _, _ string) (delivery.CodeResult, error) {
	e.calls++
	runID := e.runID
	if runID == "" {
		runID = "run_cell_1"
	}
	return delivery.CodeResult{RunID: runID, Status: "ok", Text: "applied fix"}, nil
}

func (e *testDeliveryExec) StartVerification(_ context.Context, _, _, _ string, _ []string) (delivery.VerifyResult, error) {
	e.calls++
	st := e.verSt
	if st == "" {
		st = "passed"
	}
	return delivery.VerifyResult{VerificationID: "ver_cell_1", Status: st, Summary: "verification " + st}, nil
}

func createUserWorkspace(t *testing.T, app core.App, u *core.Record, name string) *core.Record {
	t.Helper()
	wsCol, err := app.FindCollectionByNameOrId(store.Workspaces)
	if err != nil {
		t.Fatalf("find workspaces: %v", err)
	}
	ws := core.NewRecord(wsCol)
	ws.Set("name", name)
	ws.Set("plan", "starter")
	ws.Set("owner", u.Id)
	ws.Set("status", "active")
	if err := app.Save(ws); err != nil {
		t.Fatalf("save workspace: %v", err)
	}
	mCol, err := app.FindCollectionByNameOrId(store.Members)
	if err != nil {
		t.Fatalf("find members: %v", err)
	}
	m := core.NewRecord(mCol)
	m.Set("workspace", ws.Id)
	m.Set("user", u.Id)
	m.Set("role", "owner")
	if err := app.Save(m); err != nil {
		t.Fatalf("save member: %v", err)
	}
	return ws
}

func TestDeliveryLine_WebhookToApprovalAndCancel(t *testing.T) {
	exec := &testDeliveryExec{}
	dir := t.TempDir()
	app := pocketbase.NewWithConfig(pocketbase.Config{
		DefaultDataDir:  filepath.Join(dir, "pb"),
		HideStartBanner: true,
	})
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	t.Cleanup(func() { _ = app.ResetBootstrapState() })
	if err := store.Ensure(app); err != nil {
		t.Fatalf("store.Ensure: %v", err)
	}

	ed := &edition.Edition{
		Edition:  "test-saas",
		Profile:  "saas-eu",
		Contour:  "eu",
		Branding: &edition.Branding{Name: "Test", AppDomain: "cp.example.test"},
	}
	env := map[string]string{"CP_GITHUB_WEBHOOK_SECRET": "gh_delivery_secret"}
	srv, err := New(app, Config{
		Edition:   ed,
		Secret:    []byte("0123456789abcdef0123456789abcdef"),
		Listen:    "127.0.0.1:8090",
		PublicURL: "https://cp.example.test",
		DataDir:   dir,
		Getenv:    func(k string) string { return env[k] },
		DeliveryExecutor: func(_ context.Context, _ *core.Record) (delivery.Executor, error) {
			return exec, nil
		},
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	t.Cleanup(srv.ShutdownDelivery)

	usersCol, _ := app.FindCollectionByNameOrId(store.Users)
	u := core.NewRecord(usersCol)
	u.SetEmail("lead@example.test")
	u.SetPassword("StrongTestPass123!")
	if err := app.Save(u); err != nil {
		t.Fatalf("save user: %v", err)
	}
	ws := createUserWorkspace(t, app, u, "primary-ws")
	cookie := authCookieFor(t, srv, u.Id)

	// 1. Unauthenticated access to /_cp/api/delivery/bindings must fail with 401.
	{
		req := httptest.NewRequest(http.MethodGet, "/_cp/api/delivery/bindings", nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 unauthenticated, got %d", rec.Code)
		}
	}

	// 2. Bind repository buildytech/factory to the user's workspace.
	{
		payload := []byte(`{"repoFullName":"buildytech/factory","workspaceId":"` + ws.Id + `","enabled":true,"autoCiFix":true,"autoPrReview":true}`)
		req := httptest.NewRequest(http.MethodPost, "/_cp/api/delivery/bindings", bytes.NewReader(payload))
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201 creating binding, got %d: %s", rec.Code, rec.Body.String())
		}
	}

	// 3. Send signed red-CI check_run webhook.
	body := []byte(`{"action":"completed","repository":{"full_name":"buildytech/factory"},"installation":{"id":101},"sender":{"login":"github-actions[bot]"},"check_run":{"name":"go-test","status":"completed","conclusion":"failure","head_sha":"deadbeef001122","check_suite":{"head_branch":"main"},"pull_requests":[{"number":12}]}}`)
	{
		req := httptest.NewRequest(http.MethodPost, "/_cp/hooks/github", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "check_run")
		req.Header.Set("X-GitHub-Delivery", "del-ci-fail-1")
		req.Header.Set("X-Hub-Signature-256", signGH("gh_delivery_secret", body))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("expected 202 for webhook, got %d: %s", rec.Code, rec.Body.String())
		}
	}
	srv.WaitDelivery()

	// 4. List delivery runs and assert awaiting_approval (human approval gate enforced).
	var runID string
	{
		req := httptest.NewRequest(http.MethodGet, "/_cp/api/delivery/runs?repo=buildytech/factory&stage=awaiting_approval", nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 listing runs, got %d: %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Runs []DeliveryRunDTO `json:"runs"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode runs: %v", err)
		}
		if len(out.Runs) != 1 {
			t.Fatalf("expected 1 run in awaiting_approval, got %d (%+v)", len(out.Runs), out.Runs)
		}
		r0 := out.Runs[0]
		if r0.TriggerKind != delivery.TriggerCIAutofix || r0.Stage != delivery.StageAwaitingApproval || r0.VerifyStatus != "passed" || r0.FactorySessionID != "sess_cell_1" || r0.CellWorkspaceID != "ws_cell_1" {
			t.Fatalf("unexpected delivery run: %+v", r0)
		}
		runID = r0.ID
	}

	// 5. Human approves the run -> stage transitions awaiting_approval -> approved.
	{
		req := httptest.NewRequest(http.MethodPost, "/_cp/api/delivery/runs/"+runID+"/approve", nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 on approve, got %d: %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Run DeliveryRunDTO `json:"run"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode approve: %v", err)
		}
		if out.Run.Stage != delivery.StageApproved || out.Run.ApprovedBy != "lead@example.test" || out.Run.ApprovedAt == "" {
			t.Fatalf("unexpected approved run: %+v", out.Run)
		}
	}

	// 6. Approving or canceling an already-approved run returns 409 Conflict.
	{
		req := httptest.NewRequest(http.MethodPost, "/_cp/api/delivery/runs/"+runID+"/cancel", nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("expected 409 canceling terminal run, got %d", rec.Code)
		}
	}

	// 7. Send a second red-CI webhook and cancel it at awaiting_approval.
	{
		req := httptest.NewRequest(http.MethodPost, "/_cp/hooks/github", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "check_run")
		req.Header.Set("X-GitHub-Delivery", "del-ci-fail-2")
		req.Header.Set("X-Hub-Signature-256", signGH("gh_delivery_secret", body))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("expected 202 for second webhook, got %d", rec.Code)
		}
	}
	srv.WaitDelivery()

	var run2ID string
	{
		req := httptest.NewRequest(http.MethodGet, "/_cp/api/delivery/runs?stage=awaiting_approval", nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var out struct {
			Runs []DeliveryRunDTO `json:"runs"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if len(out.Runs) != 1 {
			t.Fatalf("expected 1 awaiting_approval run, got %d", len(out.Runs))
		}
		run2ID = out.Runs[0].ID
	}
	{
		req := httptest.NewRequest(http.MethodPost, "/_cp/api/delivery/runs/"+run2ID+"/cancel", nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 on cancel, got %d: %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Run DeliveryRunDTO `json:"run"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if out.Run.Stage != delivery.StageCanceled {
			t.Fatalf("expected canceled stage, got %+v", out.Run)
		}
	}
}

// TestDeliveryLine_LiveFactoryServerSmoke exercises the full end-to-end Delivery Line path against
// a real compiled factory-server binary via cells.Process when FACTORY_SERVER_BIN is set.
func TestDeliveryLine_LiveFactoryServerSmoke(t *testing.T) {
	bin := os.Getenv("FACTORY_SERVER_BIN")
	if bin == "" {
		t.Skip("FACTORY_SERVER_BIN not set; skipping live factory-server smoke test")
	}
	dir := t.TempDir()
	app := pocketbase.NewWithConfig(pocketbase.Config{
		DefaultDataDir:  filepath.Join(dir, "pb"),
		HideStartBanner: true,
	})
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	t.Cleanup(func() { _ = app.ResetBootstrapState() })
	if err := store.Ensure(app); err != nil {
		t.Fatalf("store.Ensure: %v", err)
	}

	drv := &cells.Process{Root: filepath.Join(dir, "cells"), Server: bin}
	t.Cleanup(drv.StopAll)

	ed := &edition.Edition{
		Edition:  "smoke-saas",
		Profile:  "saas-eu",
		Contour:  "eu",
		Branding: &edition.Branding{Name: "Smoke", AppDomain: "cp.smoke.test"},
		Providers: []edition.Provider{
			{
				ID:    "mock",
				Label: "Mock",
				Models: []edition.Model{
					{ID: "local-test-model", Label: "Local Test"},
				},
			},
		},
	}
	env := map[string]string{"CP_GITHUB_WEBHOOK_SECRET": "gh_smoke_secret"}
	srv, err := New(app, Config{
		Edition:   ed,
		Secret:    []byte("0123456789abcdef0123456789abcdef"),
		Listen:    "127.0.0.1:8099",
		PublicURL: "https://cp.smoke.test",
		DataDir:   dir,
		Driver:    drv,
		Getenv:    func(k string) string { return env[k] },
	})
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	t.Cleanup(srv.ShutdownDelivery)

	usersCol, _ := app.FindCollectionByNameOrId(store.Users)
	u := core.NewRecord(usersCol)
	u.SetEmail("smoke@example.test")
	u.SetPassword("StrongTestPass123!")
	if err := app.Save(u); err != nil {
		t.Fatalf("save user: %v", err)
	}
	ws := createUserWorkspace(t, app, u, "smoke-ws")
	cookie := authCookieFor(t, srv, u.Id)

	// Bind repository via API.
	{
		payload := []byte(`{"repoFullName":"buildytech/factory","workspaceId":"` + ws.Id + `","enabled":true,"autoCiFix":true}`)
		req := httptest.NewRequest(http.MethodPost, "/_cp/api/delivery/bindings", bytes.NewReader(payload))
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("bind repo: HTTP %d %s", rec.Code, rec.Body.String())
		}
	}

	// Send signed red-CI webhook -> wakes real factory-server cell, creates workspace/session, runs prompt & verification.
	body := []byte(`{"action":"completed","repository":{"full_name":"buildytech/factory"},"installation":{"id":101},"sender":{"login":"github-actions[bot]"},"check_run":{"name":"unit-tests","status":"completed","conclusion":"failure","head_sha":"cafebabe1234","check_suite":{"head_branch":"main"}}}`)
	{
		req := httptest.NewRequest(http.MethodPost, "/_cp/hooks/github", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "check_run")
		req.Header.Set("X-GitHub-Delivery", "del-live-smoke-1")
		req.Header.Set("X-Hub-Signature-256", signGH("gh_smoke_secret", body))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("webhook: HTTP %d %s", rec.Code, rec.Body.String())
		}
	}
	srv.WaitDelivery()

	// Verify the run reached awaiting_approval with real factory-server IDs.
	req := httptest.NewRequest(http.MethodGet, "/_cp/api/delivery/runs?repo=buildytech/factory", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list runs: HTTP %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Runs []DeliveryRunDTO `json:"runs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode runs: %v", err)
	}
	if len(out.Runs) != 1 {
		t.Fatalf("expected 1 live run, got %d", len(out.Runs))
	}
	r0 := out.Runs[0]
	if r0.Stage != delivery.StageAwaitingApproval || r0.VerifyStatus != "passed" || r0.CellWorkspaceID == "" || r0.FactorySessionID == "" || r0.FactoryRunID == "" {
		t.Fatalf("live smoke run did not reach awaiting_approval cleanly: %+v", r0)
	}

	// Approve via human approval gate.
	reqApprove := httptest.NewRequest(http.MethodPost, "/_cp/api/delivery/runs/"+r0.ID+"/approve", nil)
	reqApprove.AddCookie(cookie)
	recApprove := httptest.NewRecorder()
	srv.ServeHTTP(recApprove, reqApprove)
	if recApprove.Code != http.StatusOK {
		t.Fatalf("approve: HTTP %d %s", recApprove.Code, recApprove.Body.String())
	}
}
