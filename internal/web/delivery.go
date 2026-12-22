package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/buildytech/control-plane/internal/delivery"
	"github.com/buildytech/control-plane/internal/forge"
	"github.com/buildytech/control-plane/internal/store"
	"github.com/buildytech/control-plane/internal/telemetry"
)

// DeliveryBindingDTO is the JSON representation of a forge_bindings record.
type DeliveryBindingDTO struct {
	ID              string `json:"id"`
	RepoFullName    string `json:"repoFullName"`
	WorkspaceID     string `json:"workspaceId"`
	CellWorkspaceID string `json:"cellWorkspaceId,omitempty"`
	Enabled         bool   `json:"enabled"`
	AutoCIFix       bool   `json:"autoCiFix"`
	AutoPRReview    bool   `json:"autoPrReview"`
	AutoIssueIntake bool   `json:"autoIssueIntake"`
}

// DeliveryRunDTO is the JSON representation of a delivery_runs record.
type DeliveryRunDTO struct {
	ID               string `json:"id"`
	ForgeEventID     string `json:"forgeEventId,omitempty"`
	RepoFullName     string `json:"repoFullName"`
	WorkspaceID      string `json:"workspaceId"`
	CellWorkspaceID  string `json:"cellWorkspaceId,omitempty"`
	TriggerKind      string `json:"triggerKind"`
	Ref              string `json:"ref,omitempty"`
	HeadSHA          string `json:"headSha,omitempty"`
	PRNumber         int    `json:"prNumber,omitempty"`
	IssueNumber      int    `json:"issueNumber,omitempty"`
	Stage            string `json:"stage"`
	Status           string `json:"status"`
	FactorySessionID string `json:"factorySessionId,omitempty"`
	FactoryRunID     string `json:"factoryRunId,omitempty"`
	VerifyStatus     string `json:"verifyStatus,omitempty"`
	Summary          string `json:"summary,omitempty"`
	Error            string `json:"error,omitempty"`
	ApprovedBy       string `json:"approvedBy,omitempty"`
	ApprovedAt       string `json:"approvedAt,omitempty"`
}

// WaitDelivery blocks until all in-flight Delivery Line goroutines have finished.
func (s *Server) WaitDelivery() {
	s.deliveryWG.Wait()
}

// ShutdownDelivery cancels all in-flight Delivery Line goroutines and waits for them to exit.
func (s *Server) ShutdownDelivery() {
	if s.deliveryCancel != nil {
		s.deliveryCancel()
	}
	s.deliveryWG.Wait()
	if s.telemetry != nil {
		if err := s.telemetry.Close(); err != nil {
			log.Printf("telemetry close: %v", err)
		}
	}
}

func (s *Server) emitTelemetry(ev telemetry.Event) {
	if s.telemetry == nil {
		return
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now().UTC()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.telemetry.Emit(ctx, ev); err != nil {
		log.Printf("telemetry emit %s: %v", ev.Name, err)
	}
}

func (s *Server) handleForgeEventForDelivery(ev forge.DeliveryEvent, forgeEventID string) {
	repo := strings.TrimSpace(ev.RepoFullName)
	if repo == "" {
		return
	}
	binding, err := s.app.FindFirstRecordByFilter(
		store.ForgeBindings,
		"repo_full_name = {:repo} && enabled = true",
		dbx.Params{"repo": repo},
	)
	if err != nil || binding == nil {
		return
	}

	opts := delivery.PolicyOptions{
		AutoCIFix:       binding.GetBool("auto_ci_fix"),
		AutoPRReview:    binding.GetBool("auto_pr_review"),
		AutoIssueIntake: binding.GetBool("auto_issue_intake"),
	}
	dec := delivery.Evaluate(ev, opts)
	if !dec.Trigger {
		return
	}

	_ = s.startDeliveryRun(binding, forgeEventID, repo, ev.Ref, ev.HeadSHA, ev.PRNumber, ev.IssueNumber, "forge:"+ev.Provider, dec)
}

func (s *Server) startDeliveryRun(
	binding *core.Record,
	eventRef, repo, ref, headSHA string,
	prNum, issueNum int,
	actor string,
	dec delivery.Decision,
) bool {
	wsID := binding.GetString("workspace")
	col, err := s.app.FindCollectionByNameOrId(store.DeliveryRuns)
	if err != nil {
		log.Printf("delivery: find collection: %v", err)
		return false
	}
	runRec := core.NewRecord(col)
	runRec.Set("forge_event_id", eventRef)
	runRec.Set("repo_full_name", repo)
	runRec.Set("workspace", wsID)
	runRec.Set("cell_workspace_id", binding.GetString("cell_workspace_id"))
	runRec.Set("trigger_kind", dec.Kind)
	runRec.Set("ref", ref)
	runRec.Set("head_sha", headSHA)
	runRec.Set("pr_number", prNum)
	runRec.Set("issue_number", issueNum)
	runRec.Set("stage", delivery.StageIntake)
	runRec.Set("status", delivery.StatusRunning)
	runRec.Set("summary", dec.Reason)
	if err := s.app.Save(runRec); err != nil {
		log.Printf("delivery: save intake run: %v", err)
		return false
	}
	store.AuditLog(s.app, wsID, actor, "delivery.intake", fmt.Sprintf("run=%s repo=%s trigger=%s", runRec.Id, repo, dec.Kind))

	runID := runRec.Id
	bindingID := binding.Id
	cellWSID := binding.GetString("cell_workspace_id")

	s.emitTelemetry(telemetry.Event{
		Name:          telemetry.EventDeliveryStarted,
		WorkspaceID:   wsID,
		DeliveryRunID: runID,
		Repo:          repo,
		Stage:         delivery.StageIntake,
		Status:        delivery.StatusRunning,
		Labels:        map[string]string{"trigger": dec.Kind},
	})

	s.deliveryWG.Add(1)
	go func() {
		defer s.deliveryWG.Done()
		s.executeDeliveryRun(runID, bindingID, wsID, cellWSID, repo, headSHA, dec)
	}()
	return true
}

func (s *Server) executeDeliveryRun(runID, bindingID, wsID, cellWSID, repo, headSHA string, dec delivery.Decision) {
	startedAt := time.Now()
	runCtx, cancel := context.WithTimeout(s.deliveryCtx, 10*time.Minute)
	defer cancel()

	s.mu.Lock()
	s.activeRuns[runID] = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.activeRuns, runID)
		s.mu.Unlock()
	}()

	ws, err := s.app.FindRecordById(store.Workspaces, wsID)
	if err != nil {
		s.persistDeliveryFailure(runID, wsID, repo, startedAt, fmt.Errorf("workspace not found: %w", err))
		return
	}

	exec, err := s.deliveryExecutorFor(runCtx, ws)
	if err != nil {
		s.persistDeliveryFailure(runID, wsID, repo, startedAt, err)
		return
	}

	runtime := strings.TrimSpace(s.cfg.DeliveryRuntime)
	if runtime == "" {
		runtime = strings.TrimSpace(s.getenv("CP_DELIVERY_RUNTIME"))
	}
	modelID := strings.TrimSpace(s.cfg.DeliveryModel)
	if modelID == "" {
		modelID = strings.TrimSpace(s.getenv("CP_DELIVERY_MODEL"))
	}
	if modelID == "" {
		modelID = s.defaultEditionModel()
	}

	req := delivery.RunRequest{
		CellWorkspaceID: cellWSID,
		WorkspaceName:   sanitizeWorkspaceName(repo),
		Runtime:         runtime,
		ModelID:         modelID,
		SessionTitle:    fmt.Sprintf("%s: %s", dec.Kind, repo),
		Prompt:          dec.Prompt,
		Commit:          headSHA,
		Gates:           s.cfg.DeliveryGates,
	}

	lastStage := delivery.StageIntake
	verifyEmitted := false
	finalState, runErr := (delivery.Pipeline{}).Execute(runCtx, exec, req, func(st delivery.RunState) {
		s.persistDeliveryState(runID, bindingID, st)
		if st.Stage != "" && st.Stage != lastStage {
			lastStage = st.Stage
			s.emitTelemetry(telemetry.Event{
				Name:          telemetry.EventDeliveryStageChanged,
				WorkspaceID:   wsID,
				DeliveryRunID: runID,
				Repo:          repo,
				Stage:         st.Stage,
				Status:        st.Status,
				DurationMS:    time.Since(startedAt).Milliseconds(),
				Labels:        map[string]string{"trigger": dec.Kind},
			})
		}
		if st.VerifyStatus != "" && !verifyEmitted {
			verifyEmitted = true
			s.emitTelemetry(telemetry.Event{
				Name:          telemetry.EventDeliveryVerifyFinished,
				WorkspaceID:   wsID,
				DeliveryRunID: runID,
				Repo:          repo,
				Stage:         delivery.StageVerify,
				Status:        st.VerifyStatus,
				DurationMS:    time.Since(startedAt).Milliseconds(),
				Labels:        map[string]string{"trigger": dec.Kind},
			})
		}
	})
	if runErr != nil {
		log.Printf("delivery run %s ended with %s: %v", runID, finalState.Stage, runErr)
	}
	if finalState.Stage == delivery.StageAwaitingApproval {
		store.AuditLog(s.app, wsID, "system", "delivery.awaiting_approval", fmt.Sprintf("run=%s session=%s verify=%s", runID, finalState.FactorySessionID, finalState.VerifyStatus))
	} else if finalState.Stage == delivery.StageFailed {
		store.AuditLog(s.app, wsID, "system", "delivery.failed", fmt.Sprintf("run=%s err=%s", runID, finalState.Error))
		s.emitTelemetry(telemetry.Event{
			Name:          telemetry.EventDeliveryFailed,
			WorkspaceID:   wsID,
			DeliveryRunID: runID,
			Repo:          repo,
			Stage:         delivery.StageFailed,
			Status:        delivery.StatusFailed,
			DurationMS:    time.Since(startedAt).Milliseconds(),
			Labels:        map[string]string{"trigger": dec.Kind},
			Attributes:    map[string]any{"error": finalState.Error},
		})
	} else if finalState.Stage == delivery.StageCanceled {
		s.emitTelemetry(telemetry.Event{
			Name:          telemetry.EventDeliveryCanceled,
			WorkspaceID:   wsID,
			DeliveryRunID: runID,
			Repo:          repo,
			Stage:         delivery.StageCanceled,
			Status:        delivery.StatusCanceled,
			DurationMS:    time.Since(startedAt).Milliseconds(),
			Labels:        map[string]string{"trigger": dec.Kind},
		})
	}
}

func (s *Server) deliveryExecutorFor(ctx context.Context, ws *core.Record) (delivery.Executor, error) {
	if s.cfg.DeliveryExecutor != nil {
		return s.cfg.DeliveryExecutor(ctx, ws)
	}
	if s.cfg.Driver == nil {
		return nil, errors.New("delivery: cell driver not configured")
	}
	c, err := s.wake(ctx, ws)
	if err != nil {
		return nil, fmt.Errorf("wake cell: %w", err)
	}
	return delivery.NewCellsExecutor(s.client(c)), nil
}

func (s *Server) defaultEditionModel() string {
	if s.ed != nil {
		for _, p := range s.ed.Providers {
			if len(p.Models) > 0 && strings.TrimSpace(p.Models[0].ID) != "" {
				return p.Models[0].ID
			}
		}
	}
	return delivery.DefaultModelID
}

func sanitizeWorkspaceName(repo string) string {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return "delivery-workspace"
	}
	return strings.ReplaceAll(repo, "/", "-")
}

func (s *Server) persistDeliveryState(runID, bindingID string, st delivery.RunState) {
	rec, err := s.app.FindRecordById(store.DeliveryRuns, runID)
	if err != nil {
		return
	}
	// Never overwrite a terminal state set concurrently (for example by a human cancel).
	if delivery.IsTerminal(rec.GetString("stage")) {
		return
	}
	if st.CellWorkspaceID != "" {
		rec.Set("cell_workspace_id", st.CellWorkspaceID)
		if bindingID != "" {
			if b, err := s.app.FindRecordById(store.ForgeBindings, bindingID); err == nil && b.GetString("cell_workspace_id") == "" {
				b.Set("cell_workspace_id", st.CellWorkspaceID)
				_ = s.app.Save(b)
			}
		}
	}
	rec.Set("stage", st.Stage)
	rec.Set("status", st.Status)
	if st.FactorySessionID != "" {
		rec.Set("factory_session_id", st.FactorySessionID)
	}
	if st.FactoryRunID != "" {
		rec.Set("factory_run_id", st.FactoryRunID)
	}
	if st.VerifyStatus != "" {
		rec.Set("verify_status", st.VerifyStatus)
	}
	if st.Summary != "" {
		rec.Set("summary", st.Summary)
	}
	if st.Error != "" {
		rec.Set("error", st.Error)
	}
	_ = s.app.Save(rec)
}

func (s *Server) persistDeliveryFailure(runID, wsID, repo string, startedAt time.Time, err error) {
	stage := delivery.StageFailed
	status := delivery.StatusFailed
	evName := telemetry.EventDeliveryFailed
	msg := err.Error()
	if errors.Is(err, context.Canceled) {
		stage = delivery.StageCanceled
		status = delivery.StatusCanceled
		evName = telemetry.EventDeliveryCanceled
		msg = "canceled"
	}
	s.persistDeliveryState(runID, "", delivery.RunState{
		Stage:  stage,
		Status: status,
		Error:  msg,
	})
	store.AuditLog(s.app, wsID, "system", "delivery."+stage, fmt.Sprintf("run=%s err=%s", runID, msg))
	s.emitTelemetry(telemetry.Event{
		Name:          evName,
		WorkspaceID:   wsID,
		DeliveryRunID: runID,
		Repo:          repo,
		Stage:         stage,
		Status:        status,
		DurationMS:    time.Since(startedAt).Milliseconds(),
		Attributes:    map[string]any{"error": msg},
	})
}

func (s *Server) userWorkspaceIDs(u *core.Record) []string {
	ms, err := s.app.FindRecordsByFilter(store.Members, "user = {:u}", "created", 100, 0, dbx.Params{"u": u.Id})
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(ms))
	seen := map[string]struct{}{}
	for _, m := range ms {
		wsID := m.GetString("workspace")
		if wsID == "" {
			continue
		}
		if _, ok := seen[wsID]; ok {
			continue
		}
		seen[wsID] = struct{}{}
		out = append(out, wsID)
	}
	return out
}

func (s *Server) userHasWorkspace(u *core.Record, wsID string) bool {
	if u == nil || wsID == "" {
		return false
	}
	_, err := s.app.FindFirstRecordByFilter(
		store.Members,
		"user = {:u} && workspace = {:w}",
		dbx.Params{"u": u.Id, "w": wsID},
	)
	return err == nil
}

func (s *Server) deliveryAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u := s.user(r)
	if u == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
		return
	}
	sub := strings.TrimPrefix(r.URL.Path, "/_cp/api/delivery/")
	switch {
	case sub == "bindings" && r.Method == http.MethodGet:
		s.handleListDeliveryBindings(w, r, u)
	case sub == "bindings" && r.Method == http.MethodPost:
		s.handleUpsertDeliveryBinding(w, r, u)
	case sub == "bindings":
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	case sub == "runs" && r.Method == http.MethodGet:
		s.handleListDeliveryRuns(w, r, u)
	case sub == "runs":
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	case strings.HasPrefix(sub, "runs/"):
		rest := strings.TrimPrefix(sub, "runs/")
		parts := strings.Split(rest, "/")
		if len(parts) != 2 || parts[0] == "" {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
			return
		}
		runID, action := parts[0], parts[1]
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		switch action {
		case "approve":
			s.handleApproveDeliveryRun(w, r, u, runID)
		case "cancel":
			s.handleCancelDeliveryRun(w, r, u, runID)
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		}
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
	}
}

func (s *Server) handleListDeliveryBindings(w http.ResponseWriter, _ *http.Request, u *core.Record) {
	wsIDs := s.userWorkspaceIDs(u)
	if len(wsIDs) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"bindings": []DeliveryBindingDTO{}})
		return
	}
	clauses := make([]string, 0, len(wsIDs))
	params := dbx.Params{}
	for i, id := range wsIDs {
		k := fmt.Sprintf("w%d", i)
		clauses = append(clauses, "workspace = {:"+k+"}")
		params[k] = id
	}
	recs, err := s.app.FindRecordsByFilter(store.ForgeBindings, strings.Join(clauses, " || "), "-created", 200, 0, params)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to list bindings"})
		return
	}
	out := make([]DeliveryBindingDTO, 0, len(recs))
	for _, rec := range recs {
		out = append(out, bindingToDTO(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{"bindings": out})
}

func (s *Server) handleUpsertDeliveryBinding(w http.ResponseWriter, r *http.Request, u *core.Record) {
	var body struct {
		RepoFullName    string `json:"repoFullName"`
		WorkspaceID     string `json:"workspaceId"`
		CellWorkspaceID string `json:"cellWorkspaceId"`
		Enabled         *bool  `json:"enabled"`
		AutoCIFix       *bool  `json:"autoCiFix"`
		AutoPRReview    *bool  `json:"autoPrReview"`
		AutoIssueIntake *bool  `json:"autoIssueIntake"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}
	repo := strings.TrimSpace(body.RepoFullName)
	if repo == "" || !strings.Contains(repo, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "repoFullName must be in owner/repo format"})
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

	rec, err := s.app.FindFirstRecordByFilter(store.ForgeBindings, "repo_full_name = {:repo}", dbx.Params{"repo": repo})
	created := false
	if err != nil {
		col, cerr := s.app.FindCollectionByNameOrId(store.ForgeBindings)
		if cerr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "bindings collection unavailable"})
			return
		}
		rec = core.NewRecord(col)
		rec.Set("repo_full_name", repo)
		rec.Set("workspace", wsID)
		rec.Set("enabled", true)
		rec.Set("auto_ci_fix", true)
		rec.Set("auto_pr_review", true)
		rec.Set("auto_issue_intake", false)
		created = true
	} else if !s.userHasWorkspace(u, rec.GetString("workspace")) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "repository is bound to another workspace"})
		return
	} else {
		rec.Set("workspace", wsID)
	}

	if body.CellWorkspaceID != "" {
		rec.Set("cell_workspace_id", strings.TrimSpace(body.CellWorkspaceID))
	}
	if body.Enabled != nil {
		rec.Set("enabled", *body.Enabled)
	}
	if body.AutoCIFix != nil {
		rec.Set("auto_ci_fix", *body.AutoCIFix)
	}
	if body.AutoPRReview != nil {
		rec.Set("auto_pr_review", *body.AutoPRReview)
	}
	if body.AutoIssueIntake != nil {
		rec.Set("auto_issue_intake", *body.AutoIssueIntake)
	}

	if err := s.app.Save(rec); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to save binding"})
		return
	}
	store.AuditLog(s.app, wsID, u.Email(), "delivery.binding.upsert", fmt.Sprintf("repo=%s enabled=%v", repo, rec.GetBool("enabled")))
	code := http.StatusOK
	if created {
		code = http.StatusCreated
	}
	writeJSON(w, code, map[string]any{"binding": bindingToDTO(rec)})
}

func (s *Server) handleListDeliveryRuns(w http.ResponseWriter, r *http.Request, u *core.Record) {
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

	wsIDs := s.userWorkspaceIDs(u)
	if len(wsIDs) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"runs": []DeliveryRunDTO{}})
		return
	}

	wsClauses := make([]string, 0, len(wsIDs))
	params := dbx.Params{}
	for i, id := range wsIDs {
		k := fmt.Sprintf("w%d", i)
		wsClauses = append(wsClauses, "workspace = {:"+k+"}")
		params[k] = id
	}
	clauses := []string{"(" + strings.Join(wsClauses, " || ") + ")"}
	if repo := strings.TrimSpace(q.Get("repo")); repo != "" {
		clauses = append(clauses, "repo_full_name = {:repo}")
		params["repo"] = repo
	}
	if stage := strings.TrimSpace(q.Get("stage")); stage != "" {
		clauses = append(clauses, "stage = {:stage}")
		params["stage"] = stage
	}

	recs, err := s.app.FindRecordsByFilter(store.DeliveryRuns, strings.Join(clauses, " && "), "-created", limit, 0, params)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to query delivery runs"})
		return
	}
	runs := make([]DeliveryRunDTO, 0, len(recs))
	for _, rec := range recs {
		runs = append(runs, runToDTO(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (s *Server) handleApproveDeliveryRun(w http.ResponseWriter, _ *http.Request, u *core.Record, runID string) {
	rec, err := s.app.FindRecordById(store.DeliveryRuns, runID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "delivery run not found"})
		return
	}
	wsID := rec.GetString("workspace")
	if !s.userHasWorkspace(u, wsID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
		return
	}
	current := rec.GetString("stage")
	if !delivery.CanTransition(current, delivery.StageApproved) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": fmt.Sprintf("cannot approve run in stage %q", current)})
		return
	}
	approver := strings.TrimSpace(u.Email())
	if approver == "" {
		approver = u.Id
	}
	rec.Set("stage", delivery.StageApproved)
	rec.Set("status", delivery.StatusApproved)
	rec.Set("approved_by", approver)
	rec.Set("approved_at", store.Now())
	if err := s.app.Save(rec); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to save approval"})
		return
	}
	store.AuditLog(s.app, wsID, approver, "delivery.approve", fmt.Sprintf("run=%s repo=%s", rec.Id, rec.GetString("repo_full_name")))
	s.emitTelemetry(telemetry.Event{
		Name:          telemetry.EventDeliveryApproved,
		WorkspaceID:   wsID,
		DeliveryRunID: rec.Id,
		Repo:          rec.GetString("repo_full_name"),
		Stage:         delivery.StageApproved,
		Status:        delivery.StatusApproved,
		Attributes:    map[string]any{"approvedBy": approver},
	})
	writeJSON(w, http.StatusOK, map[string]any{"run": runToDTO(rec)})
}

func (s *Server) handleCancelDeliveryRun(w http.ResponseWriter, _ *http.Request, u *core.Record, runID string) {
	rec, err := s.app.FindRecordById(store.DeliveryRuns, runID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "delivery run not found"})
		return
	}
	wsID := rec.GetString("workspace")
	if !s.userHasWorkspace(u, wsID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
		return
	}
	current := rec.GetString("stage")
	if !delivery.CanTransition(current, delivery.StageCanceled) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": fmt.Sprintf("cannot cancel run in stage %q", current)})
		return
	}

	s.mu.Lock()
	cancelFn := s.activeRuns[runID]
	s.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}

	actor := strings.TrimSpace(u.Email())
	if actor == "" {
		actor = u.Id
	}
	rec.Set("stage", delivery.StageCanceled)
	rec.Set("status", delivery.StatusCanceled)
	if err := s.app.Save(rec); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to cancel run"})
		return
	}
	store.AuditLog(s.app, wsID, actor, "delivery.cancel", fmt.Sprintf("run=%s repo=%s", rec.Id, rec.GetString("repo_full_name")))
	s.emitTelemetry(telemetry.Event{
		Name:          telemetry.EventDeliveryCanceled,
		WorkspaceID:   wsID,
		DeliveryRunID: rec.Id,
		Repo:          rec.GetString("repo_full_name"),
		Stage:         delivery.StageCanceled,
		Status:        delivery.StatusCanceled,
		Attributes:    map[string]any{"canceledBy": actor},
	})
	writeJSON(w, http.StatusOK, map[string]any{"run": runToDTO(rec)})
}

func bindingToDTO(rec *core.Record) DeliveryBindingDTO {
	return DeliveryBindingDTO{
		ID:              rec.Id,
		RepoFullName:    rec.GetString("repo_full_name"),
		WorkspaceID:     rec.GetString("workspace"),
		CellWorkspaceID: rec.GetString("cell_workspace_id"),
		Enabled:         rec.GetBool("enabled"),
		AutoCIFix:       rec.GetBool("auto_ci_fix"),
		AutoPRReview:    rec.GetBool("auto_pr_review"),
		AutoIssueIntake: rec.GetBool("auto_issue_intake"),
	}
}

func runToDTO(rec *core.Record) DeliveryRunDTO {
	approvedAt := ""
	if dt := rec.GetDateTime("approved_at"); !dt.IsZero() {
		approvedAt = dt.Time().UTC().Format(time.RFC3339)
	}
	return DeliveryRunDTO{
		ID:               rec.Id,
		ForgeEventID:     rec.GetString("forge_event_id"),
		RepoFullName:     rec.GetString("repo_full_name"),
		WorkspaceID:      rec.GetString("workspace"),
		CellWorkspaceID:  rec.GetString("cell_workspace_id"),
		TriggerKind:      rec.GetString("trigger_kind"),
		Ref:              rec.GetString("ref"),
		HeadSHA:          rec.GetString("head_sha"),
		PRNumber:         rec.GetInt("pr_number"),
		IssueNumber:      rec.GetInt("issue_number"),
		Stage:            rec.GetString("stage"),
		Status:           rec.GetString("status"),
		FactorySessionID: rec.GetString("factory_session_id"),
		FactoryRunID:     rec.GetString("factory_run_id"),
		VerifyStatus:     rec.GetString("verify_status"),
		Summary:          rec.GetString("summary"),
		Error:            rec.GetString("error"),
		ApprovedBy:       rec.GetString("approved_by"),
		ApprovedAt:       approvedAt,
	}
}
