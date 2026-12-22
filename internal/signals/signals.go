// Package signals defines the Control Plane's vendor- and stack-agnostic operational
// signal contract (SignalEnvelope), the pluggable Adapter interface, and a thread-safe
// adapter Registry. Vendor-specific webhook formats plug in as Adapters without
// modifying core routing, storage, or Delivery Line orchestration.
package signals

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Canonical signal kinds.
const (
	KindIncident  = "incident"
	KindAnomaly   = "anomaly"
	KindThreshold = "threshold"
	KindChange    = "change"
	KindCustom    = "custom"
)

// Canonical severity levels.
const (
	SeverityCritical = "critical"
	SeverityHigh     = "high"
	SeverityMedium   = "medium"
	SeverityLow      = "low"
	SeverityInfo     = "info"
)

// Signature headers accepted by the canonical adapter.
const (
	HeaderSignalSignature  = "X-Signal-Signature-256"
	HeaderFactorySignature = "X-Factory-Signature-256"
	HeaderSignalDelivery   = "X-Signal-Delivery"
)

// Sentinel errors returned by adapters and registries.
var (
	ErrUnknownAdapter      = errors.New("signals: unknown adapter")
	ErrSecretNotConfigured = errors.New("signals: webhook secret not configured")
	ErrInvalidSignature    = errors.New("signals: invalid signature")
	ErrMalformedPayload    = errors.New("signals: malformed payload")
	ErrInvalidEnvelope     = errors.New("signals: invalid envelope")
)

// SignalEnvelope is the canonical operational event contract accepted by the Control Plane.
type SignalEnvelope struct {
	ID          string         `json:"id"`
	Source      string         `json:"source"`
	Kind        string         `json:"kind"`
	Severity    string         `json:"severity"`
	TargetRepo  string         `json:"targetRepo,omitempty"`
	Service     string         `json:"service,omitempty"`
	Fingerprint string         `json:"fingerprint"`
	Summary     string         `json:"summary"`
	Attributes  map[string]any `json:"attributes,omitempty"`
	Links       []string       `json:"links,omitempty"`
	OccurredAt  time.Time      `json:"occurredAt"`
}

// Validate checks that a SignalEnvelope satisfies the canonical contract.
func (e SignalEnvelope) Validate() error {
	if strings.TrimSpace(e.ID) == "" {
		return fmt.Errorf("%w: id is required", ErrInvalidEnvelope)
	}
	if strings.TrimSpace(e.Source) == "" {
		return fmt.Errorf("%w: source is required", ErrInvalidEnvelope)
	}
	if !IsValidKind(e.Kind) {
		return fmt.Errorf("%w: unsupported kind %q", ErrInvalidEnvelope, e.Kind)
	}
	if !IsValidSeverity(e.Severity) {
		return fmt.Errorf("%w: unsupported severity %q", ErrInvalidEnvelope, e.Severity)
	}
	if strings.TrimSpace(e.Fingerprint) == "" {
		return fmt.Errorf("%w: fingerprint is required", ErrInvalidEnvelope)
	}
	if strings.TrimSpace(e.Summary) == "" {
		return fmt.Errorf("%w: summary is required", ErrInvalidEnvelope)
	}
	if repo := strings.TrimSpace(e.TargetRepo); repo != "" && !strings.Contains(repo, "/") {
		return fmt.Errorf("%w: targetRepo must be in owner/repo format", ErrInvalidEnvelope)
	}
	if e.OccurredAt.IsZero() {
		return fmt.Errorf("%w: occurredAt is required", ErrInvalidEnvelope)
	}
	return nil
}

// IsValidKind reports whether kind is one of the canonical signal kinds.
func IsValidKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case KindIncident, KindAnomaly, KindThreshold, KindChange, KindCustom:
		return true
	default:
		return false
	}
}

// IsValidSeverity reports whether sev is one of the canonical severity levels.
func IsValidSeverity(sev string) bool {
	return SeverityRank(sev) > 0
}

// SeverityRank returns an ordered numeric rank for canonical severities (0 if unknown).
func SeverityRank(sev string) int {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case SeverityInfo:
		return 1
	case SeverityLow:
		return 2
	case SeverityMedium:
		return 3
	case SeverityHigh:
		return 4
	case SeverityCritical:
		return 5
	default:
		return 0
	}
}

// SeverityAtLeast reports whether actual severity is at least min severity.
func SeverityAtLeast(actual, min string) bool {
	a := SeverityRank(actual)
	m := SeverityRank(min)
	return a > 0 && m > 0 && a >= m
}

// Adapter verifies and normalizes an external HTTP signal payload into a canonical SignalEnvelope.
type Adapter interface {
	Name() string
	Verify(r *http.Request, body []byte, secret string) error
	Normalize(r *http.Request, body []byte) (SignalEnvelope, error)
}

// Registry is a thread-safe registry of signal adapters keyed by lowercase adapter name.
type Registry struct {
	mu       sync.RWMutex
	adapters map[string]Adapter
}

// NewRegistry creates an empty adapter Registry.
func NewRegistry() *Registry {
	return &Registry{adapters: map[string]Adapter{}}
}

// DefaultRegistry creates a Registry pre-populated with the vendor-neutral canonical adapter.
func DefaultRegistry() *Registry {
	reg := NewRegistry()
	_ = reg.Register(CanonicalAdapter{})
	return reg
}

// Register adds or replaces an Adapter in the Registry.
func (r *Registry) Register(a Adapter) error {
	if a == nil {
		return errors.New("signals: adapter is nil")
	}
	name := strings.ToLower(strings.TrimSpace(a.Name()))
	if name == "" {
		return errors.New("signals: adapter name is required")
	}
	r.mu.Lock()
	r.adapters[name] = a
	r.mu.Unlock()
	return nil
}

// Get returns the Adapter registered under name.
func (r *Registry) Get(name string) (Adapter, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	r.mu.RLock()
	a, ok := r.adapters[key]
	r.mu.RUnlock()
	return a, ok
}

// Names returns the sorted list of registered adapter names.
func (r *Registry) Names() []string {
	r.mu.RLock()
	out := make([]string, 0, len(r.adapters))
	for name := range r.adapters {
		out = append(out, name)
	}
	r.mu.RUnlock()
	sort.Strings(out)
	return out
}

// SignHMACSHA256 computes a canonical "sha256=<hex>" HMAC-SHA256 signature for body.
func SignHMACSHA256(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyHMACSHA256 verifies a "sha256=<hex>" HMAC-SHA256 header against body using constant-time comparison.
func VerifyHMACSHA256(sigHeader string, body []byte, secret string) error {
	if strings.TrimSpace(secret) == "" {
		return ErrSecretNotConfigured
	}
	sigHeader = strings.TrimSpace(sigHeader)
	if len(sigHeader) < 7 || !strings.EqualFold(sigHeader[:7], "sha256=") {
		return ErrInvalidSignature
	}
	got, err := hex.DecodeString(strings.TrimSpace(sigHeader[7:]))
	if err != nil || len(got) != sha256.Size {
		return ErrInvalidSignature
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expected := mac.Sum(nil)
	if !hmac.Equal(got, expected) {
		return ErrInvalidSignature
	}
	return nil
}

// CanonicalAdapter is the built-in vendor-neutral adapter accepting raw SignalEnvelope JSON
// or CloudEvents v1.0 JSON payloads signed with HMAC-SHA256.
type CanonicalAdapter struct{}

// Name returns "canonical".
func (CanonicalAdapter) Name() string { return "canonical" }

// Verify validates the HMAC-SHA256 signature from X-Signal-Signature-256 or X-Factory-Signature-256.
func (CanonicalAdapter) Verify(r *http.Request, body []byte, secret string) error {
	if strings.TrimSpace(secret) == "" {
		return ErrSecretNotConfigured
	}
	if r == nil {
		return ErrInvalidSignature
	}
	sig := strings.TrimSpace(r.Header.Get(HeaderSignalSignature))
	if sig == "" {
		sig = strings.TrimSpace(r.Header.Get(HeaderFactorySignature))
	}
	return VerifyHMACSHA256(sig, body, secret)
}

type cloudEventPayload struct {
	SpecVersion string         `json:"specversion"`
	ID          string         `json:"id"`
	Source      string         `json:"source"`
	Type        string         `json:"type"`
	Subject     string         `json:"subject"`
	Time        string         `json:"time"`
	Data        map[string]any `json:"data"`
}

// Normalize parses either a CloudEvents v1.0 JSON envelope or a raw SignalEnvelope JSON payload.
func (CanonicalAdapter) Normalize(r *http.Request, body []byte) (SignalEnvelope, error) {
	if len(strings.TrimSpace(string(body))) == 0 {
		return SignalEnvelope{}, fmt.Errorf("%w: empty body", ErrMalformedPayload)
	}

	var probe struct {
		SpecVersion string `json:"specversion"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return SignalEnvelope{}, fmt.Errorf("%w: %v", ErrMalformedPayload, err)
	}

	var env SignalEnvelope
	if strings.TrimSpace(probe.SpecVersion) == "1.0" {
		var ce cloudEventPayload
		if err := json.Unmarshal(body, &ce); err != nil {
			return SignalEnvelope{}, fmt.Errorf("%w: %v", ErrMalformedPayload, err)
		}
		env = normalizeCloudEvent(ce)
	} else {
		if err := json.Unmarshal(body, &env); err != nil {
			return SignalEnvelope{}, fmt.Errorf("%w: %v", ErrMalformedPayload, err)
		}
	}

	if strings.TrimSpace(env.ID) == "" && r != nil {
		env.ID = strings.TrimSpace(r.Header.Get(HeaderSignalDelivery))
	}
	env.ID = strings.TrimSpace(env.ID)
	env.Source = strings.TrimSpace(env.Source)
	env.Kind = strings.ToLower(strings.TrimSpace(env.Kind))
	env.Severity = strings.ToLower(strings.TrimSpace(env.Severity))
	env.TargetRepo = strings.TrimSpace(env.TargetRepo)
	env.Service = strings.TrimSpace(env.Service)
	env.Fingerprint = strings.TrimSpace(env.Fingerprint)
	env.Summary = strings.TrimSpace(env.Summary)
	if env.OccurredAt.IsZero() {
		env.OccurredAt = time.Now().UTC()
	} else {
		env.OccurredAt = env.OccurredAt.UTC()
	}

	if err := env.Validate(); err != nil {
		return SignalEnvelope{}, err
	}
	return env, nil
}

func normalizeCloudEvent(ce cloudEventPayload) SignalEnvelope {
	data := ce.Data
	if data == nil {
		data = map[string]any{}
	}
	strField := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := data[k]; ok {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
		}
		return ""
	}

	kind := strings.ToLower(strField("kind"))
	if !IsValidKind(kind) {
		kind = inferKindFromType(ce.Type)
	}
	sev := strings.ToLower(strField("severity"))
	if !IsValidSeverity(sev) {
		sev = SeverityMedium
	}
	fingerprint := strField("fingerprint")
	if fingerprint == "" {
		fingerprint = strings.TrimSpace(ce.Subject)
	}
	if fingerprint == "" {
		fingerprint = strings.TrimSpace(ce.ID)
	}
	summary := strField("summary")
	if summary == "" {
		summary = strings.TrimSpace(ce.Subject)
	}
	if summary == "" {
		summary = strings.TrimSpace(ce.Type)
	}

	var links []string
	if rawLinks, ok := data["links"].([]any); ok {
		for _, item := range rawLinks {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				links = append(links, strings.TrimSpace(s))
			}
		}
	}

	attrs := map[string]any{}
	if nested, ok := data["attributes"].(map[string]any); ok {
		for k, v := range nested {
			attrs[k] = v
		}
	}
	if strings.TrimSpace(ce.Type) != "" {
		attrs["cloudevents.type"] = strings.TrimSpace(ce.Type)
	}
	if strings.TrimSpace(ce.Subject) != "" {
		attrs["cloudevents.subject"] = strings.TrimSpace(ce.Subject)
	}

	var occurred time.Time
	if strings.TrimSpace(ce.Time) != "" {
		if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(ce.Time)); err == nil {
			occurred = t.UTC()
		}
	}

	return SignalEnvelope{
		ID:          strings.TrimSpace(ce.ID),
		Source:      strings.TrimSpace(ce.Source),
		Kind:        kind,
		Severity:    sev,
		TargetRepo:  strField("targetRepo", "target_repo"),
		Service:     strField("service"),
		Fingerprint: fingerprint,
		Summary:     summary,
		Attributes:  attrs,
		Links:       links,
		OccurredAt:  occurred,
	}
}

func inferKindFromType(ceType string) string {
	lower := strings.ToLower(strings.TrimSpace(ceType))
	switch {
	case strings.Contains(lower, "incident"):
		return KindIncident
	case strings.Contains(lower, "anomaly"):
		return KindAnomaly
	case strings.Contains(lower, "threshold"):
		return KindThreshold
	case strings.Contains(lower, "change"):
		return KindChange
	default:
		return KindCustom
	}
}
