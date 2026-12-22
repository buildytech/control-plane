package delivery

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/buildytech/control-plane/internal/forge"
	"github.com/buildytech/control-plane/internal/signals"
)

func TestEvaluatePolicy(t *testing.T) {
	allEnabled := PolicyOptions{AutoCIFix: true, AutoPRReview: true, AutoIssueIntake: true}

	t.Run("red ci check_run triggers ci_autofix even from github-actions[bot]", func(t *testing.T) {
		dec := Evaluate(forge.DeliveryEvent{
			EventType:       "check_run",
			Action:          "completed",
			RepoFullName:    "buildytech/factory",
			Ref:             "main",
			HeadSHA:         "abcdef1234567890",
			CheckName:       "go-test",
			CheckConclusion: "failure",
			Sender:          "github-actions[bot]",
		}, allEnabled)
		if !dec.Trigger || dec.Kind != TriggerCIAutofix {
			t.Fatalf("expected ci_autofix trigger, got %+v", dec)
		}
		if !strings.Contains(dec.Prompt, "go-test") || !strings.Contains(dec.Prompt, "abcdef123456") {
			t.Fatalf("unexpected prompt: %q", dec.Prompt)
		}
	})

	t.Run("green ci check_run does not trigger", func(t *testing.T) {
		dec := Evaluate(forge.DeliveryEvent{
			EventType:       "check_run",
			Action:          "completed",
			CheckName:       "go-test",
			CheckConclusion: "success",
		}, allEnabled)
		if dec.Trigger {
			t.Fatalf("expected no trigger for success, got %+v", dec)
		}
	})

	t.Run("in-progress workflow_run does not trigger", func(t *testing.T) {
		dec := Evaluate(forge.DeliveryEvent{
			EventType:       "workflow_run",
			Action:          "in_progress",
			CheckName:       "ci",
			CheckConclusion: "failure",
		}, allEnabled)
		if dec.Trigger {
			t.Fatalf("expected no trigger for in_progress, got %+v", dec)
		}
	})

	t.Run("pr review changes_requested triggers pr_review_fix", func(t *testing.T) {
		dec := Evaluate(forge.DeliveryEvent{
			EventType:   "pull_request_review",
			Action:      "submitted",
			PRNumber:    42,
			Ref:         "feat/x",
			HeadSHA:     "11223344",
			ReviewState: "changes_requested",
			Sender:      "alice",
		}, allEnabled)
		if !dec.Trigger || dec.Kind != TriggerPRReviewFix {
			t.Fatalf("expected pr_review_fix trigger, got %+v", dec)
		}
	})

	t.Run("pr comment mentioning @factory triggers pr_review_fix", func(t *testing.T) {
		dec := Evaluate(forge.DeliveryEvent{
			EventType:   "issue_comment",
			Action:      "created",
			PRNumber:    17,
			CommentBody: "Please @factory fix the lint error",
			Sender:      "bob",
		}, allEnabled)
		if !dec.Trigger || dec.Kind != TriggerPRReviewFix {
			t.Fatalf("expected pr_review_fix trigger, got %+v", dec)
		}
	})

	t.Run("bot comment is suppressed to prevent bot loops", func(t *testing.T) {
		dec := Evaluate(forge.DeliveryEvent{
			EventType:   "issue_comment",
			Action:      "created",
			PRNumber:    17,
			CommentBody: "@factory try again",
			Sender:      "dependabot[bot]",
		}, allEnabled)
		if dec.Trigger {
			t.Fatalf("expected bot loop suppression, got %+v", dec)
		}
	})

	t.Run("issue opened triggers issue_intake when enabled", func(t *testing.T) {
		dec := Evaluate(forge.DeliveryEvent{
			EventType:    "issues",
			Action:       "opened",
			RepoFullName: "buildytech/factory",
			IssueNumber:  9,
			Sender:       "carol",
			RawSummary:   "issue #9 opened: add health check",
		}, allEnabled)
		if !dec.Trigger || dec.Kind != TriggerIssueIntake {
			t.Fatalf("expected issue_intake trigger, got %+v", dec)
		}
	})

	t.Run("issue labeled with factory triggers issue_intake", func(t *testing.T) {
		dec := Evaluate(forge.DeliveryEvent{
			EventType:    "issues",
			Action:       "labeled",
			RepoFullName: "buildytech/factory",
			IssueNumber:  10,
			Label:        "factory",
			Sender:       "carol",
		}, allEnabled)
		if !dec.Trigger || dec.Kind != TriggerIssueIntake {
			t.Fatalf("expected issue_intake trigger, got %+v", dec)
		}
	})

	t.Run("closed issue does not trigger", func(t *testing.T) {
		dec := Evaluate(forge.DeliveryEvent{
			EventType:   "issues",
			Action:      "closed",
			IssueNumber: 10,
			Sender:      "carol",
		}, allEnabled)
		if dec.Trigger {
			t.Fatalf("expected no trigger for closed issue, got %+v", dec)
		}
	})

	t.Run("disabled policy flag suppresses trigger", func(t *testing.T) {
		dec := Evaluate(forge.DeliveryEvent{
			EventType:       "check_run",
			Action:          "completed",
			CheckName:       "ci",
			CheckConclusion: "failure",
		}, PolicyOptions{AutoCIFix: false})
		if dec.Trigger {
			t.Fatalf("expected disabled flag to suppress trigger, got %+v", dec)
		}
	})
}

func TestStateTransitionsAndApprovalGate(t *testing.T) {
	if !CanTransition(StageIntake, StageCode) {
		t.Fatal("expected intake -> code")
	}
	if !CanTransition(StageCode, StageVerify) {
		t.Fatal("expected code -> verify")
	}
	if !CanTransition(StageVerify, StageAwaitingApproval) {
		t.Fatal("expected verify -> awaiting_approval")
	}
	if !CanTransition(StageAwaitingApproval, StageApproved) {
		t.Fatal("expected awaiting_approval -> approved")
	}
	if !CanTransition(StageAwaitingApproval, StageCanceled) {
		t.Fatal("expected awaiting_approval -> canceled")
	}
	// Approval gate enforcement: automated stages must never jump directly to approved.
	for _, s := range []string{StageIntake, StageCode, StageVerify, StageApproved, StageCanceled, StageFailed} {
		if CanTransition(s, StageApproved) {
			t.Fatalf("stage %s must not transition directly to approved", s)
		}
	}
	// Terminal stages cannot transition anywhere.
	for _, term := range []string{StageApproved, StageCanceled, StageFailed} {
		if !IsTerminal(term) {
			t.Fatalf("expected %s to be terminal", term)
		}
		if CanTransition(term, StageCanceled) || CanTransition(term, StageCode) {
			t.Fatalf("terminal stage %s must not transition", term)
		}
	}
}

type stubExecutor struct {
	wsID      string
	sessID    string
	codeRes   CodeResult
	codeErr   error
	verRes    VerifyResult
	verErr    error
	createdWS bool
}

func (s *stubExecutor) CreateWorkspace(_ context.Context, _ string) (string, error) {
	s.createdWS = true
	if s.wsID == "" {
		return "ws_created", nil
	}
	return s.wsID, nil
}

func (s *stubExecutor) CreateSession(_ context.Context, _, _, _ string) (string, error) {
	if s.sessID == "" {
		return "sess_1", nil
	}
	return s.sessID, nil
}

func (s *stubExecutor) SendMessage(_ context.Context, _, _, _, _ string) (CodeResult, error) {
	return s.codeRes, s.codeErr
}

func (s *stubExecutor) StartVerification(_ context.Context, _, _, _ string, _ []string) (VerifyResult, error) {
	return s.verRes, s.verErr
}

func TestPipelineExecute_LandsInAwaitingApproval(t *testing.T) {
	exec := &stubExecutor{
		codeRes: CodeResult{RunID: "run_1", Status: "ok", Text: "patched test"},
		verRes:  VerifyResult{VerificationID: "ver_1", Status: "passed", Summary: "all gates passed"},
	}
	var stages []string
	st, err := (Pipeline{}).Execute(context.Background(), exec, RunRequest{
		WorkspaceName: "repo-ws",
		Prompt:        "Fix failing CI check",
		Commit:        "abc123",
	}, func(rs RunState) {
		stages = append(stages, rs.Stage)
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !exec.createdWS || st.CellWorkspaceID != "ws_created" {
		t.Fatalf("expected workspace auto-creation, got %+v", st)
	}
	if st.Stage != StageAwaitingApproval || st.Status != StatusAwaitingApproval {
		t.Fatalf("expected awaiting_approval, got %+v", st)
	}
	if st.FactorySessionID != "sess_1" || st.FactoryRunID != "run_1" || st.VerifyStatus != "passed" {
		t.Fatalf("unexpected run state fields: %+v", st)
	}
	if len(stages) < 3 || stages[len(stages)-1] != StageAwaitingApproval {
		t.Fatalf("unexpected stage progression: %v", stages)
	}
}

func TestPipelineExecute_VerificationFailure(t *testing.T) {
	exec := &stubExecutor{
		codeRes: CodeResult{RunID: "run_2", Status: "ok"},
		verRes:  VerifyResult{VerificationID: "ver_2", Status: "failed", Summary: "unit gate failed"},
	}
	st, err := (Pipeline{}).Execute(context.Background(), exec, RunRequest{
		CellWorkspaceID: "ws_existing",
		Prompt:          "Fix CI",
	}, nil)
	if err == nil {
		t.Fatal("expected error on verification failure")
	}
	if st.Stage != StageFailed || st.Status != StatusFailed || st.VerifyStatus != "failed" {
		t.Fatalf("expected failed state, got %+v", st)
	}
}

func TestPipelineExecute_CodeErrorAndCancel(t *testing.T) {
	exec := &stubExecutor{
		codeErr: errors.New("agent unreachable"),
	}
	st, err := (Pipeline{}).Execute(context.Background(), exec, RunRequest{
		CellWorkspaceID: "ws_existing",
		Prompt:          "Fix CI",
	}, nil)
	if err == nil || st.Stage != StageFailed {
		t.Fatalf("expected failed stage on code error, got st=%+v err=%v", st, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	execCancel := &stubExecutor{codeErr: context.Canceled}
	st2, err2 := (Pipeline{}).Execute(ctx, execCancel, RunRequest{
		CellWorkspaceID: "ws_existing",
		Prompt:          "Fix CI",
	}, nil)
	if !errors.Is(err2, context.Canceled) || st2.Stage != StageCanceled {
		t.Fatalf("expected canceled stage, got st=%+v err=%v", st2, err2)
	}
}

func TestEvaluateSignal(t *testing.T) {
	sig := signals.SignalEnvelope{
		ID:          "sig-1",
		Source:      "monitor.prod",
		Kind:        signals.KindIncident,
		Severity:    signals.SeverityCritical,
		TargetRepo:  "buildytech/app",
		Service:     "billing-api",
		Fingerprint: "billing-5xx",
		Summary:     "5xx spike on /charge",
		Links:       []string{"https://runbook.example/billing"},
	}
	dec, ok := EvaluateSignal(sig, "high")
	if !ok || !dec.Trigger || dec.Kind != TriggerSignalRemediation {
		t.Fatalf("expected signal_remediation trigger, got ok=%v dec=%+v", ok, dec)
	}

	// Below minimum severity.
	lowSig := sig
	lowSig.Severity = signals.SeverityMedium
	if dec, ok := EvaluateSignal(lowSig, "high"); ok || dec.Trigger {
		t.Fatalf("expected medium severity ignored when min=high, got %+v", dec)
	}

	// Non-remediation kind.
	changeSig := sig
	changeSig.Kind = signals.KindChange
	if dec, ok := EvaluateSignal(changeSig, "high"); ok || dec.Trigger {
		t.Fatalf("expected change kind ignored, got %+v", dec)
	}

	// Missing targetRepo.
	noRepo := sig
	noRepo.TargetRepo = ""
	if dec, ok := EvaluateSignal(noRepo, "high"); ok || dec.Trigger {
		t.Fatalf("expected missing targetRepo ignored, got %+v", dec)
	}
}
