package web

import (
	"context"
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

	"github.com/buildytech/control-plane/internal/forge"
	"github.com/buildytech/control-plane/internal/store"
)

func (s *Server) getenv(key string) string {
	if s.cfg.Getenv == nil {
		return ""
	}
	return s.cfg.Getenv(key)
}

func (s *Server) forgeWebhookGitHub(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	secret := strings.TrimSpace(s.getenv("CP_GITHUB_WEBHOOK_SECRET"))
	if secret == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "github webhook secret not configured"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "failed to read request body"})
		return
	}
	ev, err := forge.ParseGitHubWebhook(r.Header, body, secret)
	if err != nil {
		s.writeWebhookError(w, forge.ProviderGitHub, err)
		return
	}
	s.ingestForgeEvent(w, r.Context(), ev)
}

func (s *Server) forgeWebhookGitLab(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	secret := strings.TrimSpace(s.getenv("CP_GITLAB_WEBHOOK_SECRET"))
	if secret == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "gitlab webhook secret not configured"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "failed to read request body"})
		return
	}
	ev, err := forge.ParseGitLabWebhook(r.Header, body, secret)
	if err != nil {
		s.writeWebhookError(w, forge.ProviderGitLab, err)
		return
	}
	s.ingestForgeEvent(w, r.Context(), ev)
}

func (s *Server) writeWebhookError(w http.ResponseWriter, provider string, err error) {
	switch {
	case errors.Is(err, forge.ErrWebhookNotConfigured):
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "webhook secret not configured"})
	case errors.Is(err, forge.ErrInvalidSignature):
		log.Printf("forge webhook %s: rejected invalid signature", provider)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid signature"})
	case errors.Is(err, forge.ErrMissingEventHeader), errors.Is(err, forge.ErrMalformedPayload):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "rejected"})
	}
}

func (s *Server) ingestForgeEvent(w http.ResponseWriter, ctx context.Context, ev forge.DeliveryEvent) {
	eventID, duplicate, err := s.saveForgeEvent(ev)
	if err != nil {
		log.Printf("forge webhook %s save error: %v", ev.Provider, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to persist event"})
		return
	}
	if duplicate {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"duplicate":  true,
			"deliveryId": ev.DeliveryID,
			"provider":   ev.Provider,
			"eventType":  ev.EventType,
		})
		return
	}

	store.AuditLog(s.app, "", "forge:"+ev.Provider, "forge.webhook."+ev.EventType, fmt.Sprintf("%s delivery=%s", ev.RepoFullName, ev.DeliveryID))
	s.handleForgeEventForDelivery(ev, eventID)
	if s.cfg.OnForgeEvent != nil {
		s.cfg.OnForgeEvent(ctx, ev)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":         true,
		"duplicate":  false,
		"deliveryId": ev.DeliveryID,
		"provider":   ev.Provider,
		"eventType":  ev.EventType,
	})
}

func (s *Server) saveForgeEvent(ev forge.DeliveryEvent) (eventID string, duplicate bool, err error) {
	if existing, err := s.app.FindFirstRecordByFilter(
		store.ForgeEvents,
		"provider = {:p} && delivery_id = {:d}",
		dbx.Params{"p": ev.Provider, "d": ev.DeliveryID},
	); err == nil {
		return existing.Id, true, nil
	}

	col, err := s.app.FindCollectionByNameOrId(store.ForgeEvents)
	if err != nil {
		return "", false, err
	}
	rec := core.NewRecord(col)
	rec.Set("delivery_id", ev.DeliveryID)
	rec.Set("provider", ev.Provider)
	rec.Set("event_type", ev.EventType)
	rec.Set("action", ev.Action)
	rec.Set("repo_full_name", ev.RepoFullName)
	rec.Set("installation_id", ev.InstallationID)
	rec.Set("ref", ev.Ref)
	rec.Set("head_sha", ev.HeadSHA)
	rec.Set("pr_number", ev.PRNumber)
	rec.Set("issue_number", ev.IssueNumber)
	rec.Set("check_name", ev.CheckName)
	rec.Set("check_conclusion", ev.CheckConclusion)
	rec.Set("sender", ev.Sender)
	received := ev.ReceivedAt
	if received.IsZero() {
		received = time.Now().UTC()
	}
	dt, _ := types.ParseDateTime(received.UTC())
	rec.Set("received_at", dt)
	rec.Set("raw_summary", ev.RawSummary)

	if err := s.app.Save(rec); err != nil {
		// Handle concurrent duplicate delivery racing past the initial lookup.
		if existing, findErr := s.app.FindFirstRecordByFilter(
			store.ForgeEvents,
			"provider = {:p} && delivery_id = {:d}",
			dbx.Params{"p": ev.Provider, "d": ev.DeliveryID},
		); findErr == nil {
			return existing.Id, true, nil
		}
		return "", false, err
	}
	return rec.Id, false, nil
}

func (s *Server) forgeAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.user(r) == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
		return
	}
	sub := strings.TrimPrefix(r.URL.Path, "/_cp/api/forge/")
	switch {
	case sub == "events" && r.Method == http.MethodGet:
		s.handleListForgeEvents(w, r)
	case sub == "checks" && r.Method == http.MethodGet:
		s.handleGetForgeChecks(w, r)
	case sub == "events" || sub == "checks":
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
	}
}

func (s *Server) handleListForgeEvents(w http.ResponseWriter, r *http.Request) {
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
	if repo := strings.TrimSpace(q.Get("repo")); repo != "" {
		clauses = append(clauses, "repo_full_name = {:repo}")
		params["repo"] = repo
	}
	if provider := strings.TrimSpace(q.Get("provider")); provider != "" {
		clauses = append(clauses, "provider = {:provider}")
		params["provider"] = provider
	}
	if evType := strings.TrimSpace(q.Get("event_type")); evType != "" {
		clauses = append(clauses, "event_type = {:event_type}")
		params["event_type"] = evType
	}
	filter := strings.Join(clauses, " && ")

	var (
		recs []*core.Record
		err  error
	)
	if len(params) > 0 {
		recs, err = s.app.FindRecordsByFilter(store.ForgeEvents, filter, "-created", limit, 0, params)
	} else {
		recs, err = s.app.FindRecordsByFilter(store.ForgeEvents, "", "-created", limit, 0)
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to query forge events"})
		return
	}

	events := make([]forge.DeliveryEvent, 0, len(recs))
	for _, rec := range recs {
		events = append(events, forge.DeliveryEvent{
			DeliveryID:      rec.GetString("delivery_id"),
			Provider:        rec.GetString("provider"),
			EventType:       rec.GetString("event_type"),
			Action:          rec.GetString("action"),
			RepoFullName:    rec.GetString("repo_full_name"),
			InstallationID:  int64(rec.GetFloat("installation_id")),
			Ref:             rec.GetString("ref"),
			HeadSHA:         rec.GetString("head_sha"),
			PRNumber:        rec.GetInt("pr_number"),
			IssueNumber:     rec.GetInt("issue_number"),
			CheckName:       rec.GetString("check_name"),
			CheckConclusion: rec.GetString("check_conclusion"),
			Sender:          rec.GetString("sender"),
			ReceivedAt:      rec.GetDateTime("received_at").Time().UTC(),
			RawSummary:      rec.GetString("raw_summary"),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"events": events,
		"count":  len(events),
	})
}

func (s *Server) handleGetForgeChecks(w http.ResponseWriter, r *http.Request) {
	if s.forgeChecks == nil || s.forgeChecks.Tokens == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "github app is not configured"})
		return
	}
	q := r.URL.Query()
	owner := strings.TrimSpace(q.Get("owner"))
	repo := strings.TrimSpace(q.Get("repo"))
	ref := strings.TrimSpace(q.Get("ref"))
	instRaw := strings.TrimSpace(q.Get("installation_id"))
	if owner == "" || repo == "" || ref == "" || instRaw == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "owner, repo, ref, and installation_id are required"})
		return
	}
	instID, err := strconv.ParseInt(instRaw, 10, 64)
	if err != nil || instID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "installation_id must be a positive integer"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	summary, err := s.forgeChecks.GetChecks(ctx, instID, owner, repo, ref)
	if err != nil {
		log.Printf("forge checks %s/%s@%s: %v", owner, repo, ref, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "failed to query forge checks"})
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
