package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"

	"github.com/buildytech/control-plane/internal/delivery"
	"github.com/buildytech/control-plane/internal/signals"
	"github.com/buildytech/control-plane/internal/store"
)

// SignalDTO is the JSON representation of a persisted operational signal record.
type SignalDTO struct {
	ID          string         `json:"id"`
	DeliveryID  string         `json:"deliveryId"`
	Source      string         `json:"source"`
	Adapter     string         `json:"adapter"`
	Kind        string         `json:"kind"`
	Severity    string         `json:"severity"`
	TargetRepo  string         `json:"targetRepo,omitempty"`
	Service     string         `json:"service,omitempty"`
	Fingerprint string         `json:"fingerprint"`
	Summary     string         `json:"summary"`
	Attributes  map[string]any `json:"attributes,omitempty"`
	Links       []string       `json:"links,omitempty"`
	OccurredAt  string         `json:"occurredAt,omitempty"`
	ReceivedAt  string         `json:"receivedAt,omitempty"`
}

func (s *Server) signalWebhook(w http.ResponseWriter, r *http.Request, adapterName string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	adapterName = strings.ToLower(strings.TrimSpace(adapterName))
	if adapterName == "" || strings.Contains(adapterName, "/") {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown signal adapter"})
		return
	}
	adapter, ok := s.signals.Get(adapterName)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown signal adapter"})
		return
	}
	secret := strings.TrimSpace(s.getenv("CP_SIGNAL_WEBHOOK_SECRET"))
	if secret == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "signal webhook secret not configured"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "failed to read request body"})
		return
	}
	if err := adapter.Verify(r, body, secret); err != nil {
		switch {
		case errors.Is(err, signals.ErrSecretNotConfigured):
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "signal webhook secret not configured"})
		case errors.Is(err, signals.ErrInvalidSignature):
			log.Printf("signal webhook %s: rejected invalid signature", adapterName)
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid signature"})
		default:
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "signature verification failed"})
		}
		return
	}
	env, err := adapter.Normalize(r, body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	// Deduplicate by (source, delivery_id).
	if existing, err := s.app.FindFirstRecordByFilter(
		store.Signals,
		"source = {:src} && delivery_id = {:did}",
		dbx.Params{"src": env.Source, "did": env.ID},
	); err == nil && existing != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "duplicate",
			"id":     existing.Id,
		})
		return
	}

	col, err := s.app.FindCollectionByNameOrId(store.Signals)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "signals collection unavailable"})
		return
	}
	rec := core.NewRecord(col)
	rec.Set("delivery_id", env.ID)
	rec.Set("source", env.Source)
	rec.Set("adapter", adapter.Name())
	rec.Set("kind", env.Kind)
	rec.Set("severity", env.Severity)
	rec.Set("target_repo", env.TargetRepo)
	rec.Set("service", env.Service)
	rec.Set("fingerprint", env.Fingerprint)
	rec.Set("summary", env.Summary)
	if env.Attributes != nil {
		rec.Set("attributes_json", env.Attributes)
	}
	if len(env.Links) > 0 {
		rec.Set("links_json", env.Links)
	}
	if dt, err := types.ParseDateTime(env.OccurredAt.UTC()); err == nil {
		rec.Set("occurred_at", dt)
	}
	rec.Set("received_at", store.Now())

	if err := s.app.Save(rec); err != nil {
		// Handle concurrent duplicate race gracefully.
		if existing, ferr := s.app.FindFirstRecordByFilter(
			store.Signals,
			"source = {:src} && delivery_id = {:did}",
			dbx.Params{"src": env.Source, "did": env.ID},
		); ferr == nil && existing != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": "duplicate",
				"id":     existing.Id,
			})
			return
		}
		log.Printf("signal webhook %s: save error: %v", adapterName, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to persist signal"})
		return
	}

	store.AuditLog(s.app, "", "signal:"+adapter.Name(), "signal.ingest",
		fmt.Sprintf("id=%s source=%s kind=%s severity=%s repo=%s fp=%s", rec.Id, env.Source, env.Kind, env.Severity, env.TargetRepo, env.Fingerprint))

	triggered := s.handleSignalForDelivery(env, rec.Id)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"status":            "accepted",
		"id":                rec.Id,
		"deliveryTriggered": triggered,
	})
}

func (s *Server) signalMinSeverity() string {
	if v := strings.TrimSpace(s.cfg.SignalMinSeverity); v != "" {
		return v
	}
	if v := strings.TrimSpace(s.getenv("CP_SIGNAL_MIN_SEVERITY")); v != "" {
		return v
	}
	return signals.SeverityHigh
}

func (s *Server) handleSignalForDelivery(env signals.SignalEnvelope, signalRecordID string) bool {
	dec, ok := delivery.EvaluateSignal(env, s.signalMinSeverity())
	if !ok || !dec.Trigger {
		return false
	}
	repo := strings.TrimSpace(env.TargetRepo)
	binding, err := s.app.FindFirstRecordByFilter(
		store.ForgeBindings,
		"repo_full_name = {:repo} && enabled = true",
		dbx.Params{"repo": repo},
	)
	if err != nil || binding == nil {
		return false
	}
	return s.startDeliveryRun(binding, "signal:"+signalRecordID, repo, "", "", 0, 0, "signal:"+env.Source, dec)
}

func (s *Server) signalsAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.user(r) == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
		return
	}
	if r.URL.Path != "/_cp/api/signals" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}

	q := r.URL.Query()
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid limit"})
			return
		}
		if n > 200 {
			n = 200
		}
		limit = n
	}

	var clauses []string
	params := dbx.Params{}
	if src := strings.TrimSpace(q.Get("source")); src != "" {
		clauses = append(clauses, "source = {:src}")
		params["src"] = src
	}
	if repo := strings.TrimSpace(q.Get("repo")); repo != "" {
		clauses = append(clauses, "target_repo = {:repo}")
		params["repo"] = repo
	}
	if kind := strings.ToLower(strings.TrimSpace(q.Get("kind"))); kind != "" {
		clauses = append(clauses, "kind = {:kind}")
		params["kind"] = kind
	}
	if sev := strings.ToLower(strings.TrimSpace(q.Get("severity"))); sev != "" {
		clauses = append(clauses, "severity = {:sev}")
		params["sev"] = sev
	}

	filter := strings.Join(clauses, " && ")
	recs, err := s.app.FindRecordsByFilter(store.Signals, filter, "-created", limit, 0, params)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to query signals"})
		return
	}
	out := make([]SignalDTO, 0, len(recs))
	for _, rec := range recs {
		out = append(out, signalRecordToDTO(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{"signals": out})
}

func signalRecordToDTO(rec *core.Record) SignalDTO {
	var attrs map[string]any
	if raw := rec.GetString("attributes_json"); raw != "" && raw != "null" {
		_ = json.Unmarshal([]byte(raw), &attrs)
	}
	var links []string
	if raw := rec.GetString("links_json"); raw != "" && raw != "null" {
		_ = json.Unmarshal([]byte(raw), &links)
	}
	occ := ""
	if dt := rec.GetDateTime("occurred_at"); !dt.IsZero() {
		occ = dt.Time().UTC().Format(time.RFC3339)
	}
	recv := ""
	if dt := rec.GetDateTime("received_at"); !dt.IsZero() {
		recv = dt.Time().UTC().Format(time.RFC3339)
	}
	return SignalDTO{
		ID:          rec.Id,
		DeliveryID:  rec.GetString("delivery_id"),
		Source:      rec.GetString("source"),
		Adapter:     rec.GetString("adapter"),
		Kind:        rec.GetString("kind"),
		Severity:    rec.GetString("severity"),
		TargetRepo:  rec.GetString("target_repo"),
		Service:     rec.GetString("service"),
		Fingerprint: rec.GetString("fingerprint"),
		Summary:     rec.GetString("summary"),
		Attributes:  attrs,
		Links:       links,
		OccurredAt:  occ,
		ReceivedAt:  recv,
	}
}
