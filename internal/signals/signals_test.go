package signals

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCanonicalAdapter_VerifyHMAC(t *testing.T) {
	a := CanonicalAdapter{}
	body := []byte(`{"id":"sig-1"}`)
	secret := "top-secret-key"

	// Valid via X-Signal-Signature-256.
	req := httptest.NewRequest(http.MethodPost, "/_cp/hooks/signals/canonical", bytes.NewReader(body))
	req.Header.Set(HeaderSignalSignature, SignHMACSHA256(body, secret))
	if err := a.Verify(req, body, secret); err != nil {
		t.Fatalf("expected valid signature, got %v", err)
	}

	// Valid via X-Factory-Signature-256 fallback.
	req2 := httptest.NewRequest(http.MethodPost, "/_cp/hooks/signals/canonical", bytes.NewReader(body))
	req2.Header.Set(HeaderFactorySignature, SignHMACSHA256(body, secret))
	if err := a.Verify(req2, body, secret); err != nil {
		t.Fatalf("expected valid factory signature, got %v", err)
	}

	// Invalid signature.
	reqBad := httptest.NewRequest(http.MethodPost, "/_cp/hooks/signals/canonical", bytes.NewReader(body))
	reqBad.Header.Set(HeaderSignalSignature, "sha256=0000000000000000000000000000000000000000000000000000000000000000")
	if err := a.Verify(reqBad, body, secret); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature, got %v", err)
	}

	// Missing signature.
	reqMissing := httptest.NewRequest(http.MethodPost, "/_cp/hooks/signals/canonical", bytes.NewReader(body))
	if err := a.Verify(reqMissing, body, secret); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature on missing header, got %v", err)
	}

	// Missing secret.
	if err := a.Verify(req, body, ""); !errors.Is(err, ErrSecretNotConfigured) {
		t.Fatalf("expected ErrSecretNotConfigured, got %v", err)
	}
}

func TestCanonicalAdapter_NormalizeRawAndCloudEvents(t *testing.T) {
	a := CanonicalAdapter{}

	// Raw SignalEnvelope JSON.
	rawPayload, _ := json.Marshal(SignalEnvelope{
		ID:          "evt-100",
		Source:      "obs.prod",
		Kind:        KindIncident,
		Severity:    SeverityCritical,
		TargetRepo:  "buildytech/demo",
		Service:     "checkout-api",
		Fingerprint: "checkout-500-spike",
		Summary:     "HTTP 5xx rate exceeded 5%",
		Attributes:  map[string]any{"region": "eu-1"},
		Links:       []string{"https://runbooks.example/checkout"},
		OccurredAt:  time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
	})
	req := httptest.NewRequest(http.MethodPost, "/_cp/hooks/signals/canonical", bytes.NewReader(rawPayload))
	env, err := a.Normalize(req, rawPayload)
	if err != nil {
		t.Fatalf("normalize raw: %v", err)
	}
	if env.ID != "evt-100" || env.Kind != KindIncident || env.Severity != SeverityCritical || env.TargetRepo != "buildytech/demo" {
		t.Fatalf("unexpected envelope: %+v", env)
	}

	// CloudEvents v1.0 JSON.
	cePayload := []byte(`{
		"specversion": "1.0",
		"id": "ce-42",
		"source": "urn:monitor:edge",
		"type": "com.example.signal.anomaly",
		"subject": "latency-p99",
		"time": "2026-12-22T11:30:00Z",
		"data": {
			"severity": "high",
			"targetRepo": "buildytech/edge",
			"service": "router",
			"summary": "p99 latency spiked above 900ms",
			"links": ["https://trace.example/42"],
			"attributes": {"p99_ms": 940}
		}
	}`)
	reqCE := httptest.NewRequest(http.MethodPost, "/_cp/hooks/signals/canonical", bytes.NewReader(cePayload))
	ceEnv, err := a.Normalize(reqCE, cePayload)
	if err != nil {
		t.Fatalf("normalize cloudevents: %v", err)
	}
	if ceEnv.ID != "ce-42" || ceEnv.Kind != KindAnomaly || ceEnv.Severity != SeverityHigh || ceEnv.Fingerprint != "latency-p99" {
		t.Fatalf("unexpected cloudevents envelope: %+v", ceEnv)
	}
	if ceEnv.Attributes["cloudevents.type"] != "com.example.signal.anomaly" {
		t.Fatalf("missing cloudevents.type attribute: %+v", ceEnv.Attributes)
	}

	// Invalid envelope (missing required fields).
	bad := []byte(`{"id":"x","source":"s","kind":"invalid","severity":"high","fingerprint":"fp","summary":"sum"}`)
	if _, err := a.Normalize(req, bad); !errors.Is(err, ErrInvalidEnvelope) {
		t.Fatalf("expected ErrInvalidEnvelope, got %v", err)
	}
}

type customPluginAdapter struct{}

func (customPluginAdapter) Name() string { return "custom-plugin" }
func (customPluginAdapter) Verify(_ *http.Request, _ []byte, secret string) error {
	if secret == "" {
		return ErrSecretNotConfigured
	}
	return nil
}
func (customPluginAdapter) Normalize(_ *http.Request, _ []byte) (SignalEnvelope, error) {
	return SignalEnvelope{
		ID:          "plug-1",
		Source:      "custom-plugin",
		Kind:        KindThreshold,
		Severity:    SeverityHigh,
		Fingerprint: "plug-fp",
		Summary:     "custom plugin signal",
		OccurredAt:  time.Now().UTC(),
	}, nil
}

func TestRegistry_RegisterCustomAdapter(t *testing.T) {
	reg := DefaultRegistry()
	if _, ok := reg.Get("canonical"); !ok {
		t.Fatal("default registry must contain canonical adapter")
	}
	if err := reg.Register(customPluginAdapter{}); err != nil {
		t.Fatalf("register custom adapter: %v", err)
	}
	got, ok := reg.Get("CUSTOM-PLUGIN")
	if !ok || got.Name() != "custom-plugin" {
		t.Fatalf("expected custom-plugin adapter, got %v (%v)", got, ok)
	}
	names := reg.Names()
	if len(names) != 2 || names[0] != "canonical" || names[1] != "custom-plugin" {
		t.Fatalf("unexpected names: %v", names)
	}
}
