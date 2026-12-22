package delivery

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/buildytech/control-plane/internal/cells"
)

// Explicit Delivery Line stages.
const (
	StageIntake           = "intake"
	StageCode             = "code"
	StageVerify           = "verify"
	StageAwaitingApproval = "awaiting_approval"
	StageApproved         = "approved"
	StageCanceled         = "canceled"
	StageFailed           = "failed"
)

// High-level Delivery Line statuses.
const (
	StatusRunning          = "running"
	StatusAwaitingApproval = "awaiting_approval"
	StatusApproved         = "approved"
	StatusCanceled         = "canceled"
	StatusFailed           = "failed"
)

// Default agent runtime and model used when not overridden by configuration.
const (
	DefaultRuntime = "pi"
	DefaultModelID = "default"
)

// ErrInvalidTransition is returned when a stage transition violates the Delivery Line state machine
// or human approval gate rules.
var ErrInvalidTransition = errors.New("delivery: invalid stage transition")

// IsTerminal reports whether stage is a terminal Delivery Line stage.
func IsTerminal(stage string) bool {
	switch stage {
	case StageApproved, StageCanceled, StageFailed:
		return true
	default:
		return false
	}
}

// CanTransition reports whether moving from stage "from" to stage "to" is allowed by the
// Delivery Line state machine. Human approval (StageApproved) is only reachable from
// StageAwaitingApproval and never directly from automated execution stages.
func CanTransition(from, to string) bool {
	switch from {
	case StageIntake:
		return to == StageCode || to == StageFailed || to == StageCanceled
	case StageCode:
		return to == StageVerify || to == StageFailed || to == StageCanceled
	case StageVerify:
		return to == StageAwaitingApproval || to == StageFailed || to == StageCanceled
	case StageAwaitingApproval:
		return to == StageApproved || to == StageCanceled
	default:
		return false
	}
}

// CodeResult is the Execution Plane outcome of the code stage.
type CodeResult struct {
	RunID        string
	Status       string
	Text         string
	Error        string
	ToolCalls    int
	FilesChanged int
}

// VerifyResult is the Execution Plane outcome of the verification stage.
type VerifyResult struct {
	VerificationID string
	Status         string
	Summary        string
}

// Executor abstracts the factory-server /v1/* Execution Plane calls required by a Delivery Line.
type Executor interface {
	CreateWorkspace(ctx context.Context, name string) (string, error)
	CreateSession(ctx context.Context, workspaceID, runtime, title string) (string, error)
	SendMessage(ctx context.Context, workspaceID, sessionID, text, modelID string) (CodeResult, error)
	StartVerification(ctx context.Context, workspaceID, sessionID, commit string, gates []string) (VerifyResult, error)
}

// CellsExecutor adapts cells.Client to the delivery.Executor interface.
type CellsExecutor struct {
	Client cells.Client
}

// NewCellsExecutor wraps a cells.Client as a delivery.Executor.
func NewCellsExecutor(cl cells.Client) Executor {
	return CellsExecutor{Client: cl}
}

func (e CellsExecutor) CreateWorkspace(ctx context.Context, name string) (string, error) {
	return e.Client.CreateWorkspace(ctx, name)
}

func (e CellsExecutor) CreateSession(ctx context.Context, workspaceID, runtime, title string) (string, error) {
	sess, err := e.Client.CreateSession(ctx, workspaceID, runtime, title)
	if err != nil {
		return "", err
	}
	return sess.ID, nil
}

func (e CellsExecutor) SendMessage(ctx context.Context, workspaceID, sessionID, text, modelID string) (CodeResult, error) {
	out, err := e.Client.SendMessage(ctx, workspaceID, sessionID, text, modelID)
	if err != nil {
		return CodeResult{}, err
	}
	return CodeResult{
		RunID:        out.RunID,
		Status:       out.Status,
		Text:         out.Text,
		Error:        out.Error,
		ToolCalls:    out.ToolCalls,
		FilesChanged: out.FilesChanged,
	}, nil
}

func (e CellsExecutor) StartVerification(ctx context.Context, workspaceID, sessionID, commit string, gates []string) (VerifyResult, error) {
	rep, err := e.Client.StartVerification(ctx, workspaceID, sessionID, commit, gates)
	if err != nil {
		return VerifyResult{}, err
	}
	var passed, skipped, failed int
	for _, g := range rep.Gates {
		switch g.Status {
		case "passed":
			passed++
		case "skipped":
			skipped++
		default:
			failed++
		}
	}
	summary := fmt.Sprintf("verification %s: %s (passed=%d skipped=%d failed=%d)", rep.ID, rep.Status, passed, skipped, failed)
	return VerifyResult{
		VerificationID: rep.ID,
		Status:         rep.Status,
		Summary:        summary,
	}, nil
}

// RunRequest holds the inputs to execute a Delivery Line run on a factory-server cell.
type RunRequest struct {
	CellWorkspaceID string
	WorkspaceName   string
	Runtime         string
	ModelID         string
	SessionTitle    string
	Prompt          string
	Commit          string
	Gates           []string
}

// RunState is a snapshot of a Delivery Line run's progress.
type RunState struct {
	CellWorkspaceID  string
	Stage            string
	Status           string
	FactorySessionID string
	FactoryRunID     string
	VerifyStatus     string
	Summary          string
	Error            string
}

// StageHook is called whenever a Delivery Line run transitions to a new stage.
type StageHook func(state RunState)

// Pipeline executes the automated stages of a Delivery Line (intake -> code -> verify -> awaiting_approval).
// It strictly stops at StageAwaitingApproval and never performs autonomous approval or merge.
type Pipeline struct{}

// Execute runs the automated Delivery Line stages against exec.
func (Pipeline) Execute(ctx context.Context, exec Executor, req RunRequest, onStage StageHook) (RunState, error) {
	state := RunState{
		CellWorkspaceID: strings.TrimSpace(req.CellWorkspaceID),
		Stage:           StageIntake,
		Status:          StatusRunning,
	}
	notify := func() {
		if onStage != nil {
			onStage(state)
		}
	}
	fail := func(err error) (RunState, error) {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			state.Stage = StageCanceled
			state.Status = StatusCanceled
			state.Error = "canceled"
		} else {
			state.Stage = StageFailed
			state.Status = StatusFailed
			state.Error = err.Error()
		}
		notify()
		return state, err
	}

	if exec == nil {
		return fail(errors.New("delivery: executor is nil"))
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return fail(errors.New("delivery: prompt is empty"))
	}

	runtime := strings.TrimSpace(req.Runtime)
	if runtime == "" {
		runtime = DefaultRuntime
	}
	modelID := strings.TrimSpace(req.ModelID)
	if modelID == "" {
		modelID = DefaultModelID
	}

	if state.CellWorkspaceID == "" {
		wsName := strings.TrimSpace(req.WorkspaceName)
		if wsName == "" {
			wsName = "delivery-workspace"
		}
		wsID, err := exec.CreateWorkspace(ctx, wsName)
		if err != nil {
			return fail(fmt.Errorf("create cell workspace: %w", err))
		}
		state.CellWorkspaceID = wsID
	}

	// Stage: code
	if !CanTransition(state.Stage, StageCode) {
		return fail(ErrInvalidTransition)
	}
	state.Stage = StageCode
	state.Status = StatusRunning
	notify()

	sessID, err := exec.CreateSession(ctx, state.CellWorkspaceID, runtime, req.SessionTitle)
	if err != nil {
		return fail(fmt.Errorf("create session: %w", err))
	}
	state.FactorySessionID = sessID
	notify()

	codeRes, err := exec.SendMessage(ctx, state.CellWorkspaceID, sessID, req.Prompt, modelID)
	if err != nil {
		return fail(fmt.Errorf("send message: %w", err))
	}
	state.FactoryRunID = codeRes.RunID
	if codeRes.Status == "error" || codeRes.Status == "failed" {
		msg := strings.TrimSpace(codeRes.Error)
		if msg == "" {
			msg = "agent run failed"
		}
		return fail(fmt.Errorf("code stage: %s", msg))
	}

	// Stage: verify
	if !CanTransition(state.Stage, StageVerify) {
		return fail(ErrInvalidTransition)
	}
	state.Stage = StageVerify
	state.Status = StatusRunning
	notify()

	verRes, err := exec.StartVerification(ctx, state.CellWorkspaceID, sessID, req.Commit, req.Gates)
	if err != nil {
		return fail(fmt.Errorf("verification harness: %w", err))
	}
	state.VerifyStatus = verRes.Status
	if verRes.Summary != "" {
		state.Summary = verRes.Summary
	} else if codeRes.Text != "" {
		state.Summary = codeRes.Text
	}
	if !isVerificationPassing(verRes.Status) {
		return fail(fmt.Errorf("verification %s", verRes.Status))
	}

	// Stage: awaiting_approval (mandatory human approval gate; never auto-approved)
	if !CanTransition(state.Stage, StageAwaitingApproval) {
		return fail(ErrInvalidTransition)
	}
	state.Stage = StageAwaitingApproval
	state.Status = StatusAwaitingApproval
	if state.Summary == "" {
		state.Summary = "code and verification passed; awaiting human approval"
	}
	notify()
	return state, nil
}

func isVerificationPassing(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "passed", "ok", "skipped":
		return true
	default:
		return false
	}
}
