package telemetry

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJSONLSink(t *testing.T) {
	var buf bytes.Buffer
	sink := NewJSONLSink(&buf)
	ev := Event{
		Name:          EventDeliveryStarted,
		OccurredAt:    time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC),
		WorkspaceID:   "ws-1",
		DeliveryRunID: "run-1",
		Repo:          "buildytech/demo",
		Stage:         "intake",
		Status:        "running",
	}
	if err := sink.Emit(context.Background(), ev); err != nil {
		t.Fatalf("emit: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 line, got %d", len(lines))
	}
	var got Event
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Name != EventDeliveryStarted || got.DeliveryRunID != "run-1" {
		t.Fatalf("unexpected event: %+v", got)
	}
}

func TestWebhookSink_HMAC(t *testing.T) {
	secret := "telemetry-secret"
	var gotSig string
	var gotBody []byte
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get(HeaderTelemetrySignature)
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer ts.Close()

	sink, err := NewWebhookSink(ts.URL, secret, ts.Client())
	if err != nil {
		t.Fatalf("new webhook sink: %v", err)
	}
	err = sink.Emit(context.Background(), Event{
		Name:          EventDeliveryApproved,
		DeliveryRunID: "run-9",
		Repo:          "buildytech/demo",
		Stage:         "approved",
		Status:        "approved",
	})
	if err != nil {
		t.Fatalf("emit: %v", err)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(gotBody)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if gotSig != wantSig {
		t.Fatalf("signature mismatch: got %q want %q", gotSig, wantSig)
	}
}

func TestOTLPHTTPSink(t *testing.T) {
	var payload map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected content-type: %q", r.Header.Get("Content-Type"))
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode otlp payload: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	sink, err := NewOTLPHTTPSink(ts.URL, nil, ts.Client())
	if err != nil {
		t.Fatalf("new otlp sink: %v", err)
	}
	err = sink.Emit(context.Background(), Event{
		Name:          EventDeliveryVerifyFinished,
		WorkspaceID:   "ws-2",
		DeliveryRunID: "run-2",
		Repo:          "buildytech/app",
		Stage:         "verify",
		Status:        "passed",
		DurationMS:    420,
		Labels:        map[string]string{"trigger": "signal_remediation"},
		Attributes:    map[string]any{"passed": true},
	})
	if err != nil {
		t.Fatalf("emit otlp: %v", err)
	}
	rl, ok := payload["resourceLogs"].([]any)
	if !ok || len(rl) != 1 {
		t.Fatalf("expected resourceLogs with 1 entry, got %#v", payload)
	}
}

func TestFromEnv(t *testing.T) {
	// Default none.
	s, err := FromEnv(func(string) string { return "" })
	if err != nil || s.Name() != "none" {
		t.Fatalf("expected NopSink, got %v (%v)", s, err)
	}

	// JSONL file sink.
	path := filepath.Join(t.TempDir(), "telemetry.jsonl")
	s2, err := FromEnv(func(k string) string {
		if k == "CP_TELEMETRY_SINK" {
			return "jsonl"
		}
		if k == "CP_TELEMETRY_PATH" {
			return path
		}
		return ""
	})
	if err != nil || s2.Name() != "jsonl" {
		t.Fatalf("expected jsonl sink, got %v (%v)", s2, err)
	}
	if err := s2.Emit(context.Background(), Event{Name: EventDeliveryStarted}); err != nil {
		t.Fatalf("emit to file: %v", err)
	}
	if err := s2.Close(); err != nil {
		t.Fatalf("close file sink: %v", err)
	}

	// Unknown sink.
	if _, err := FromEnv(func(k string) string {
		if k == "CP_TELEMETRY_SINK" {
			return "bogus"
		}
		return ""
	}); err == nil {
		t.Fatal("expected error for unknown sink")
	}
}
