// Package telemetry provides a vendor- and metric-agnostic lifecycle event
// bus (Event + Sink) with stdlib-only adapters (NopSink, JSONLSink, WebhookSink,
// OTLPHTTPSink). Core Delivery Line emits neutral events without imposing any
// specific metrics database, dashboard, or KPI framework.
package telemetry

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Neutral Delivery Line lifecycle event names.
const (
	EventDeliveryStarted        = "delivery.started"
	EventDeliveryStageChanged   = "delivery.stage_changed"
	EventDeliveryVerifyFinished = "delivery.verify_finished"
	EventDeliveryApproved       = "delivery.approved"
	EventDeliveryCanceled       = "delivery.canceled"
	EventDeliveryFailed         = "delivery.failed"
)

// HeaderTelemetrySignature is the HMAC-SHA256 header emitted by WebhookSink when configured with a secret.
const HeaderTelemetrySignature = "X-Telemetry-Signature-256"

// Event is a neutral lifecycle event emitted by the Control Plane.
type Event struct {
	Name          string            `json:"name"`
	OccurredAt    time.Time         `json:"occurredAt"`
	WorkspaceID   string            `json:"workspaceId,omitempty"`
	DeliveryRunID string            `json:"deliveryRunId,omitempty"`
	Repo          string            `json:"repo,omitempty"`
	Stage         string            `json:"stage,omitempty"`
	Status        string            `json:"status,omitempty"`
	DurationMS    int64             `json:"durationMs,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Attributes    map[string]any    `json:"attributes,omitempty"`
}

// Sink receives lifecycle events from the Control Plane.
type Sink interface {
	Name() string
	Emit(ctx context.Context, ev Event) error
	Close() error
}

// NopSink discards all events.
type NopSink struct{}

func (NopSink) Name() string                      { return "none" }
func (NopSink) Emit(context.Context, Event) error { return nil }
func (NopSink) Close() error                      { return nil }

// MultiSink fans out events to multiple Sinks.
type MultiSink struct {
	Sinks []Sink
}

func (m *MultiSink) Name() string { return "multi" }

func (m *MultiSink) Emit(ctx context.Context, ev Event) error {
	var errs []error
	for _, s := range m.Sinks {
		if s == nil {
			continue
		}
		if err := s.Emit(ctx, ev); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *MultiSink) Close() error {
	var errs []error
	for _, s := range m.Sinks {
		if s == nil {
			continue
		}
		if err := s.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// JSONLSink writes one JSON-encoded Event per line in a thread-safe manner.
type JSONLSink struct {
	mu     sync.Mutex
	w      io.Writer
	closer io.Closer
}

// NewJSONLSink creates a JSONLSink backed by w.
func NewJSONLSink(w io.Writer) *JSONLSink {
	return &JSONLSink{w: w}
}

// NewJSONLFileSink opens or creates path in append-only mode for JSONL telemetry output.
func NewJSONLFileSink(path string) (*JSONLSink, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("telemetry: jsonl path is required")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("telemetry: mkdir %s: %w", dir, err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("telemetry: open %s: %w", path, err)
	}
	return &JSONLSink{w: f, closer: f}, nil
}

func (s *JSONLSink) Name() string { return "jsonl" }

func (s *JSONLSink) Emit(_ context.Context, ev Event) error {
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now().UTC()
	} else {
		ev.OccurredAt = ev.OccurredAt.UTC()
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.w == nil {
		return errors.New("telemetry: jsonl writer is closed")
	}
	_, err = s.w.Write(b)
	return err
}

func (s *JSONLSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closer != nil {
		err := s.closer.Close()
		s.closer = nil
		s.w = nil
		return err
	}
	return nil
}

// WebhookSink delivers Event JSON payloads via HTTP POST with optional HMAC-SHA256 signing.
type WebhookSink struct {
	endpoint string
	secret   string
	client   *http.Client
}

// NewWebhookSink creates a WebhookSink targeting endpoint.
func NewWebhookSink(endpoint, secret string, client *http.Client) (*WebhookSink, error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return nil, errors.New("telemetry: webhook url is required")
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &WebhookSink{endpoint: endpoint, secret: secret, client: client}, nil
}

func (s *WebhookSink) Name() string { return "webhook" }

func (s *WebhookSink) Emit(ctx context.Context, ev Event) error {
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now().UTC()
	} else {
		ev.OccurredAt = ev.OccurredAt.UTC()
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(s.secret) != "" {
		mac := hmac.New(sha256.New, []byte(s.secret))
		mac.Write(body)
		req.Header.Set(HeaderTelemetrySignature, "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("telemetry webhook: unexpected status %d", resp.StatusCode)
	}
	return nil
}

func (s *WebhookSink) Close() error { return nil }

// OTLPHTTPSink sends neutral events as OTLP/HTTP JSON ExportLogsServiceRequest payloads
// to any OpenTelemetry collector endpoint using only the Go standard library.
type OTLPHTTPSink struct {
	endpoint string
	headers  map[string]string
	client   *http.Client
}

// NewOTLPHTTPSink creates an OTLPHTTPSink targeting an OTLP/HTTP logs endpoint (e.g. http://collector:4318/v1/logs).
func NewOTLPHTTPSink(endpoint string, headers map[string]string, client *http.Client) (*OTLPHTTPSink, error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return nil, errors.New("telemetry: otlp-http url is required")
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	hdrs := map[string]string{}
	for k, v := range headers {
		hdrs[k] = v
	}
	return &OTLPHTTPSink{endpoint: endpoint, headers: hdrs, client: client}, nil
}

func (s *OTLPHTTPSink) Name() string { return "otlp-http" }

func (s *OTLPHTTPSink) Emit(ctx context.Context, ev Event) error {
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now().UTC()
	} else {
		ev.OccurredAt = ev.OccurredAt.UTC()
	}
	payload := buildOTLPLogsPayload(ev)
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range s.headers {
		req.Header.Set(k, v)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("telemetry otlp-http: unexpected status %d", resp.StatusCode)
	}
	return nil
}

func (s *OTLPHTTPSink) Close() error { return nil }

type otlpKeyValue struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

type otlpAnyValue struct {
	StringValue *string `json:"stringValue,omitempty"`
	IntValue    *string `json:"intValue,omitempty"`
	BoolValue   *bool   `json:"boolValue,omitempty"`
}

func otlpStr(k, v string) otlpKeyValue {
	return otlpKeyValue{Key: k, Value: otlpAnyValue{StringValue: &v}}
}

func otlpInt(k string, v int64) otlpKeyValue {
	s := strconv.FormatInt(v, 10)
	return otlpKeyValue{Key: k, Value: otlpAnyValue{IntValue: &s}}
}

func buildOTLPLogsPayload(ev Event) map[string]any {
	attrs := []otlpKeyValue{
		otlpStr("event.name", ev.Name),
	}
	if ev.WorkspaceID != "" {
		attrs = append(attrs, otlpStr("workspace.id", ev.WorkspaceID))
	}
	if ev.DeliveryRunID != "" {
		attrs = append(attrs, otlpStr("delivery.run_id", ev.DeliveryRunID))
	}
	if ev.Repo != "" {
		attrs = append(attrs, otlpStr("repo.full_name", ev.Repo))
	}
	if ev.Stage != "" {
		attrs = append(attrs, otlpStr("delivery.stage", ev.Stage))
	}
	if ev.Status != "" {
		attrs = append(attrs, otlpStr("delivery.status", ev.Status))
	}
	if ev.DurationMS > 0 {
		attrs = append(attrs, otlpInt("duration.ms", ev.DurationMS))
	}
	for k, v := range ev.Labels {
		attrs = append(attrs, otlpStr("label."+k, v))
	}
	for k, v := range ev.Attributes {
		switch tv := v.(type) {
		case string:
			attrs = append(attrs, otlpStr("attr."+k, tv))
		case bool:
			b := tv
			attrs = append(attrs, otlpKeyValue{Key: "attr." + k, Value: otlpAnyValue{BoolValue: &b}})
		case int:
			attrs = append(attrs, otlpInt("attr."+k, int64(tv)))
		case int64:
			attrs = append(attrs, otlpInt("attr."+k, tv))
		default:
			attrs = append(attrs, otlpStr("attr."+k, fmt.Sprint(v)))
		}
	}

	return map[string]any{
		"resourceLogs": []map[string]any{
			{
				"resource": map[string]any{
					"attributes": []otlpKeyValue{
						otlpStr("service.name", "control-plane"),
					},
				},
				"scopeLogs": []map[string]any{
					{
						"scope": map[string]any{
							"name": "buildytech/control-plane",
						},
						"logRecords": []map[string]any{
							{
								"timeUnixNano": strconv.FormatInt(ev.OccurredAt.UTC().UnixNano(), 10),
								"body": map[string]any{
									"stringValue": ev.Name,
								},
								"attributes": attrs,
							},
						},
					},
				},
			},
		},
	}
}

// FromEnv constructs a telemetry Sink from CP_TELEMETRY_* environment variables.
func FromEnv(getenv func(string) string) (Sink, error) {
	if getenv == nil {
		return NopSink{}, nil
	}
	kind := strings.ToLower(strings.TrimSpace(getenv("CP_TELEMETRY_SINK")))
	switch kind {
	case "", "none":
		return NopSink{}, nil
	case "jsonl":
		return NewJSONLFileSink(getenv("CP_TELEMETRY_PATH"))
	case "webhook":
		return NewWebhookSink(getenv("CP_TELEMETRY_URL"), getenv("CP_TELEMETRY_SECRET"), nil)
	case "otlp-http":
		return NewOTLPHTTPSink(getenv("CP_TELEMETRY_URL"), nil, nil)
	default:
		return nil, fmt.Errorf("telemetry: unsupported CP_TELEMETRY_SINK %q (expected none, jsonl, webhook, otlp-http)", kind)
	}
}
