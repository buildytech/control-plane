package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"

	"github.com/buildytech/control-plane/internal/contextreg"
	"github.com/buildytech/control-plane/internal/delivery"
	"github.com/buildytech/control-plane/internal/edition"
	"github.com/buildytech/control-plane/internal/signals"
	"github.com/buildytech/control-plane/internal/store"
	"github.com/buildytech/control-plane/internal/telemetry"
)

type recordingSink struct {
	mu     sync.Mutex
	events []telemetry.Event
	closed bool
}

func (r *recordingSink) Name() string { return "recording" }
func (r *recordingSink) Emit(_ context.Context, ev telemetry.Event) error {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
	return nil
}
func (r *recordingSink) Close() error {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	return nil
}
func (r *recordingSink) snapshot() []telemetry.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]telemetry.Event, len(r.events))
	copy(out, r.events)
	return out
}

func TestAgnosticPlugins_EndToEnd(t *testing.T) {
	exec := &testDeliveryExec{}
	sink := &recordingSink{}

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
	env := map[string]string{
		"CP_SIGNAL_WEBHOOK_SECRET": "sig_webhook_secret",
	}
	srv, err := New(app, Config{
		Edition:       ed,
		Secret:        []byte("0123456789abcdef0123456789abcdef"),
		Listen:        "127.0.0.1:8090",
		PublicURL:     "https://cp.example.test",
		DataDir:       dir,
		Getenv:        func(k string) string { return env[k] },
		TelemetrySink: sink,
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
	u.SetEmail("ops@example.test")
	u.SetPassword("StrongTestPass123!")
	if err := app.Save(u); err != nil {
		t.Fatalf("save user: %v", err)
	}
	ws := createUserWorkspace(t, app, u, "ops-ws")
	cookie := authCookieFor(t, srv, u.Id)

	// 1. Bind target repository buildytech/checkout to ops-ws.
	{
		body := []byte(`{"repoFullName":"buildytech/checkout","workspaceId":"` + ws.Id + `","enabled":true}`)
		req := httptest.NewRequest(http.MethodPost, "/_cp/api/delivery/bindings", bytes.NewReader(body))
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("bind repo: status=%d body=%s", rec.Code, rec.Body.String())
		}
	}

	// 2. Register, list, and delete an MCP context provider.
	var providerID string
	{
		// Reject embedded credentials in URL.
		badBody := []byte(`{"name":"bad","url":"https://u:p@mcp.example.com/v1"}`)
		req := httptest.NewRequest(http.MethodPost, "/_cp/api/context/providers", bytes.NewReader(badBody))
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for embedded URL credentials, got %d", rec.Code)
		}

		// Valid provider defaults to readOnly=true, enabled=true, derived egressHost.
		okBody := []byte(`{"workspaceId":"` + ws.Id + `","name":"org-knowledge","url":"https://mcp.kb.example.com/v1/mcp","allowedTools":["search_docs","read_doc"],"authSecretRef":"KB_MCP_TOKEN"}`)
		req2 := httptest.NewRequest(http.MethodPost, "/_cp/api/context/providers", bytes.NewReader(okBody))
		req2.AddCookie(cookie)
		rec2 := httptest.NewRecorder()
		srv.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusCreated {
			t.Fatalf("create provider: status=%d body=%s", rec2.Code, rec2.Body.String())
		}
		var resp struct {
			Provider contextreg.Provider `json:"provider"`
		}
		if err := json.Unmarshal(rec2.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode provider: %v", err)
		}
		providerID = resp.Provider.ID
		if !resp.Provider.ReadOnly || !resp.Provider.Enabled || len(resp.Provider.EgressHosts) != 1 || resp.Provider.EgressHosts[0] != "mcp.kb.example.com" {
			t.Fatalf("unexpected provider defaults: %+v", resp.Provider)
		}

		// List providers.
		req3 := httptest.NewRequest(http.MethodGet, "/_cp/api/context/providers", nil)
		req3.AddCookie(cookie)
		rec3 := httptest.NewRecorder()
		srv.ServeHTTP(rec3, req3)
		if rec3.Code != http.StatusOK {
			t.Fatalf("list providers: status=%d", rec3.Code)
		}
		var listResp struct {
			Providers []contextreg.Provider `json:"providers"`
		}
		_ = json.Unmarshal(rec3.Body.Bytes(), &listResp)
		if len(listResp.Providers) != 1 || listResp.Providers[0].ID != providerID {
			t.Fatalf("expected 1 provider, got %+v", listResp.Providers)
		}

		// Delete provider.
		req4 := httptest.NewRequest(http.MethodDelete, "/_cp/api/context/providers/"+providerID, nil)
		req4.AddCookie(cookie)
		rec4 := httptest.NewRecorder()
		srv.ServeHTTP(rec4, req4)
		if rec4.Code != http.StatusOK {
			t.Fatalf("delete provider: status=%d body=%s", rec4.Code, rec4.Body.String())
		}
	}

	// 3. Unknown signal adapter returns 404; invalid signature returns 401.
	{
		req := httptest.NewRequest(http.MethodPost, "/_cp/hooks/signals/unknown", bytes.NewReader([]byte(`{}`)))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for unknown adapter, got %d", rec.Code)
		}

		reqBad := httptest.NewRequest(http.MethodPost, "/_cp/hooks/signals/canonical", bytes.NewReader([]byte(`{}`)))
		reqBad.Header.Set(signals.HeaderSignalSignature, "sha256=deadbeef")
		recBad := httptest.NewRecorder()
		srv.ServeHTTP(recBad, reqBad)
		if recBad.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for bad signature, got %d", recBad.Code)
		}
	}

	// 4. Send signed canonical SignalEnvelope (incident, critical) -> triggers Delivery Line.
	sigPayload, _ := json.Marshal(signals.SignalEnvelope{
		ID:          "sig-crit-1",
		Source:      "obs.cluster-a",
		Kind:        signals.KindIncident,
		Severity:    signals.SeverityCritical,
		TargetRepo:  "buildytech/checkout",
		Service:     "checkout-api",
		Fingerprint: "checkout-db-timeout",
		Summary:     "Database connection pool exhausted on checkout-api",
		Attributes:  map[string]any{"region": "eu-central"},
		Links:       []string{"https://runbook.example/db-pool"},
		OccurredAt:  time.Now().UTC(),
	})
	sigHeader := signals.SignHMACSHA256(sigPayload, env["CP_SIGNAL_WEBHOOK_SECRET"])

	{
		req := httptest.NewRequest(http.MethodPost, "/_cp/hooks/signals/canonical", bytes.NewReader(sigPayload))
		req.Header.Set(signals.HeaderSignalSignature, sigHeader)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("signal ingest: status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp["status"] != "accepted" || resp["deliveryTriggered"] != true {
			t.Fatalf("expected accepted & deliveryTriggered=true, got %+v", resp)
		}
	}

	// 5. Replay same signal -> 200 duplicate, does not spawn a second delivery run.
	{
		req := httptest.NewRequest(http.MethodPost, "/_cp/hooks/signals/canonical", bytes.NewReader(sigPayload))
		req.Header.Set(signals.HeaderSignalSignature, sigHeader)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("signal duplicate: status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp["status"] != "duplicate" {
			t.Fatalf("expected duplicate status, got %+v", resp)
		}
	}

	// Wait for Delivery Line goroutine to finish and pause at awaiting_approval.
	srv.WaitDelivery()

	// 6. Verify GET /_cp/api/signals returns the persisted signal.
	{
		req := httptest.NewRequest(http.MethodGet, "/_cp/api/signals?source=obs.cluster-a&kind=incident&severity=critical", nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("list signals: status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Signals []SignalDTO `json:"signals"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if len(resp.Signals) != 1 || resp.Signals[0].Fingerprint != "checkout-db-timeout" {
			t.Fatalf("unexpected signals list: %+v", resp.Signals)
		}
	}

	// 7. Verify Delivery Run stopped at awaiting_approval and approve it.
	var runID string
	{
		req := httptest.NewRequest(http.MethodGet, "/_cp/api/delivery/runs?repo=buildytech/checkout", nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("list runs: status=%d", rec.Code)
		}
		var resp struct {
			Runs []DeliveryRunDTO `json:"runs"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if len(resp.Runs) != 1 {
			t.Fatalf("expected exactly 1 delivery run, got %d", len(resp.Runs))
		}
		run := resp.Runs[0]
		if run.TriggerKind != delivery.TriggerSignalRemediation || run.Stage != delivery.StageAwaitingApproval {
			t.Fatalf("unexpected delivery run: %+v", run)
		}
		runID = run.ID
	}

	{
		req := httptest.NewRequest(http.MethodPost, "/_cp/api/delivery/runs/"+runID+"/approve", nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("approve run: status=%d body=%s", rec.Code, rec.Body.String())
		}
	}

	// 8. Verify neutral TelemetrySink captured all lifecycle events.
	events := sink.snapshot()
	seen := map[string]int{}
	for _, ev := range events {
		seen[ev.Name]++
	}
	for _, required := range []string{
		telemetry.EventDeliveryStarted,
		telemetry.EventDeliveryStageChanged,
		telemetry.EventDeliveryVerifyFinished,
		telemetry.EventDeliveryApproved,
	} {
		if seen[required] == 0 {
			t.Fatalf("expected telemetry event %q to be emitted, got counts=%+v", required, seen)
		}
	}
}
