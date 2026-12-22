package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/buildytech/control-plane/internal/contextreg"
	"github.com/buildytech/control-plane/internal/store"
)

func (s *Server) contextProvidersAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u := s.user(r)
	if u == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
		return
	}

	if r.URL.Path == "/_cp/api/context/providers" {
		switch r.Method {
		case http.MethodGet:
			s.handleListContextProviders(w, r, u)
		case http.MethodPost:
			s.handleUpsertContextProvider(w, r, u)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		}
		return
	}

	id := strings.TrimPrefix(r.URL.Path, "/_cp/api/context/providers/")
	if id == "" || strings.Contains(id, "/") {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	if r.Method != http.MethodDelete {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	s.handleDeleteContextProvider(w, r, u, id)
}

func (s *Server) handleListContextProviders(w http.ResponseWriter, r *http.Request, u *core.Record) {
	wsFilter := strings.TrimSpace(r.URL.Query().Get("workspaceId"))
	var wsIDs []string
	if wsFilter != "" {
		if !s.userHasWorkspace(u, wsFilter) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden workspace"})
			return
		}
		wsIDs = []string{wsFilter}
	} else {
		wsIDs = s.userWorkspaceIDs(u)
	}
	if len(wsIDs) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"providers": []contextreg.Provider{}})
		return
	}

	clauses := make([]string, 0, len(wsIDs))
	params := dbx.Params{}
	for i, id := range wsIDs {
		k := fmt.Sprintf("w%d", i)
		clauses = append(clauses, "workspace = {:"+k+"}")
		params[k] = id
	}
	recs, err := s.app.FindRecordsByFilter(store.ContextProviders, strings.Join(clauses, " || "), "name", 200, 0, params)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to list context providers"})
		return
	}
	out := make([]contextreg.Provider, 0, len(recs))
	for _, rec := range recs {
		out = append(out, contextProviderRecordToDTO(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": out})
}

func (s *Server) handleUpsertContextProvider(w http.ResponseWriter, r *http.Request, u *core.Record) {
	var body struct {
		WorkspaceID   string   `json:"workspaceId"`
		Name          string   `json:"name"`
		URL           string   `json:"url"`
		EgressHosts   []string `json:"egressHosts"`
		AllowedTools  []string `json:"allowedTools"`
		ReadOnly      *bool    `json:"readOnly"`
		AuthSecretRef string   `json:"authSecretRef"`
		Enabled       *bool    `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}

	wsID := strings.TrimSpace(body.WorkspaceID)
	if wsID == "" {
		ws, _ := s.workspace(u)
		if ws == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "no workspace available for user"})
			return
		}
		wsID = ws.Id
	} else if !s.userHasWorkspace(u, wsID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden workspace"})
		return
	}

	readOnly := true
	if body.ReadOnly != nil {
		readOnly = *body.ReadOnly
	}
	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	}

	p := contextreg.Provider{
		WorkspaceID:   wsID,
		Name:          body.Name,
		URL:           body.URL,
		EgressHosts:   body.EgressHosts,
		AllowedTools:  body.AllowedTools,
		ReadOnly:      readOnly,
		AuthSecretRef: body.AuthSecretRef,
		Enabled:       enabled,
	}
	if err := p.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	rec, err := s.app.FindFirstRecordByFilter(
		store.ContextProviders,
		"workspace = {:ws} && name = {:name}",
		dbx.Params{"ws": wsID, "name": p.Name},
	)
	created := false
	if err != nil {
		col, cerr := s.app.FindCollectionByNameOrId(store.ContextProviders)
		if cerr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "context_providers collection unavailable"})
			return
		}
		rec = core.NewRecord(col)
		rec.Set("workspace", wsID)
		rec.Set("name", p.Name)
		created = true
	}

	rec.Set("url", p.URL)
	rec.Set("egress_hosts_json", p.EgressHosts)
	rec.Set("allowed_tools_json", p.AllowedTools)
	rec.Set("read_only", p.ReadOnly)
	rec.Set("auth_secret_ref", p.AuthSecretRef)
	rec.Set("enabled", p.Enabled)

	if err := s.app.Save(rec); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to save context provider"})
		return
	}

	store.AuditLog(s.app, wsID, u.Email(), "context.provider.upsert",
		fmt.Sprintf("id=%s name=%s readOnly=%v enabled=%v", rec.Id, p.Name, p.ReadOnly, p.Enabled))

	code := http.StatusOK
	if created {
		code = http.StatusCreated
	}
	writeJSON(w, code, map[string]any{"provider": contextProviderRecordToDTO(rec)})
}

func (s *Server) handleDeleteContextProvider(w http.ResponseWriter, _ *http.Request, u *core.Record, id string) {
	rec, err := s.app.FindRecordById(store.ContextProviders, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "context provider not found"})
		return
	}
	wsID := rec.GetString("workspace")
	if !s.userHasWorkspace(u, wsID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
		return
	}
	name := rec.GetString("name")
	if err := s.app.Delete(rec); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to delete context provider"})
		return
	}
	store.AuditLog(s.app, wsID, u.Email(), "context.provider.delete", fmt.Sprintf("id=%s name=%s", id, name))
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

func contextProviderRecordToDTO(rec *core.Record) contextreg.Provider {
	var hosts []string
	if raw := rec.GetString("egress_hosts_json"); raw != "" && raw != "null" {
		_ = json.Unmarshal([]byte(raw), &hosts)
	}
	var tools []string
	if raw := rec.GetString("allowed_tools_json"); raw != "" && raw != "null" {
		_ = json.Unmarshal([]byte(raw), &tools)
	}
	return contextreg.Provider{
		ID:            rec.Id,
		WorkspaceID:   rec.GetString("workspace"),
		Name:          rec.GetString("name"),
		URL:           rec.GetString("url"),
		EgressHosts:   hosts,
		AllowedTools:  tools,
		ReadOnly:      rec.GetBool("read_only"),
		AuthSecretRef: rec.GetString("auth_secret_ref"),
		Enabled:       rec.GetBool("enabled"),
	}
}
