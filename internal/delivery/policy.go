// Package delivery implements the Control Plane Delivery Line orchestrator:
// evaluating normalized Forge webhook events against repository trigger policies,
// dispatching coding and verification runs to factory-server cells over /v1/*,
// and enforcing a mandatory human approval gate before any merge or release.
package delivery

import (
	"fmt"
	"strings"

	"github.com/buildytech/control-plane/internal/forge"
	"github.com/buildytech/control-plane/internal/signals"
)

// Trigger kinds supported by the Delivery Line policy evaluator.
const (
	TriggerCIAutofix   = "ci_autofix"
	TriggerPRReviewFix = "pr_review_fix"
	TriggerIssueIntake       = "issue_intake"
	TriggerSignalRemediation = "signal_remediation"
)

// PolicyOptions mirrors the per-repository automation flags in forge_bindings.
type PolicyOptions struct {
	AutoCIFix       bool
	AutoPRReview    bool
	AutoIssueIntake bool
}

// Decision is the outcome of evaluating a normalized DeliveryEvent.
type Decision struct {
	Trigger bool
	Kind    string
	Reason  string
	Prompt  string
}

// Evaluate decides whether a normalized forge.DeliveryEvent should start a Delivery Line run
// and constructs the structured agent prompt when it does.
func Evaluate(ev forge.DeliveryEvent, opts PolicyOptions) Decision {
	evType := strings.ToLower(strings.TrimSpace(ev.EventType))
	action := strings.ToLower(strings.TrimSpace(ev.Action))

	switch evType {
	case "check_run", "check_suite", "workflow_run", "pipeline", "job", "build":
		if !opts.AutoCIFix {
			return Decision{Reason: "auto_ci_fix disabled"}
		}
		if isInProgressAction(action) {
			return Decision{Reason: "ci event still in progress"}
		}
		conclusion := strings.ToLower(strings.TrimSpace(ev.CheckConclusion))
		if !isFailureConclusion(conclusion) {
			return Decision{Reason: "non-failing ci conclusion"}
		}
		name := strings.TrimSpace(ev.CheckName)
		if name == "" {
			name = evType
		}
		ref := strings.TrimSpace(ev.Ref)
		if ref == "" {
			ref = "default"
		}
		sha := shortSHA(ev.HeadSHA)
		prompt := fmt.Sprintf(
			"CI check %s failed on %s (%s): inspect failing logs, fix the root cause, run verification harness, and prepare changes for human review.",
			name, ref, sha,
		)
		return Decision{
			Trigger: true,
			Kind:    TriggerCIAutofix,
			Reason:  fmt.Sprintf("ci check %s concluded with %s", name, conclusion),
			Prompt:  prompt,
		}

	case "pull_request_review":
		if isBotSender(ev.Sender) {
			return Decision{Reason: "ignored bot sender"}
		}
		if !opts.AutoPRReview {
			return Decision{Reason: "auto_pr_review disabled"}
		}
		if action != "" && action != "submitted" {
			return Decision{Reason: "non-submitted review action"}
		}
		state := strings.ToLower(strings.TrimSpace(ev.ReviewState))
		if state != "changes_requested" && !strings.Contains(strings.ToLower(ev.RawSummary), "changes_requested") {
			return Decision{Reason: "review did not request changes"}
		}
		prompt := fmt.Sprintf(
			"Pull request #%d on %s (%s) received changes_requested review from %s: address every review comment, run verification harness, and prepare updated changes for human review.",
			ev.PRNumber, fallbackRef(ev.Ref), shortSHA(ev.HeadSHA), fallbackSender(ev.Sender),
		)
		if body := strings.TrimSpace(ev.CommentBody); body != "" {
			prompt += " Review note: " + body
		}
		return Decision{
			Trigger: true,
			Kind:    TriggerPRReviewFix,
			Reason:  fmt.Sprintf("pr #%d review requested changes", ev.PRNumber),
			Prompt:  prompt,
		}

	case "pull_request_review_comment", "issue_comment":
		if isBotSender(ev.Sender) {
			return Decision{Reason: "ignored bot sender"}
		}
		if !opts.AutoPRReview {
			return Decision{Reason: "auto_pr_review disabled"}
		}
		if ev.PRNumber <= 0 {
			return Decision{Reason: "comment is not on a pull request"}
		}
		if action != "" && action != "created" {
			return Decision{Reason: "non-created comment action"}
		}
		if !hasFactoryMention(ev.CommentBody) && !hasFactoryMention(ev.RawSummary) {
			return Decision{Reason: "comment does not mention @factory or /factory"}
		}
		prompt := fmt.Sprintf(
			"Pull request #%d on %s (%s) received an actionable comment from %s: apply the requested changes, run verification harness, and prepare changes for human review.",
			ev.PRNumber, fallbackRef(ev.Ref), shortSHA(ev.HeadSHA), fallbackSender(ev.Sender),
		)
		if body := strings.TrimSpace(ev.CommentBody); body != "" {
			prompt += " Comment: " + body
		}
		return Decision{
			Trigger: true,
			Kind:    TriggerPRReviewFix,
			Reason:  fmt.Sprintf("pr #%d actionable comment from %s", ev.PRNumber, fallbackSender(ev.Sender)),
			Prompt:  prompt,
		}

	case "issues":
		if isBotSender(ev.Sender) {
			return Decision{Reason: "ignored bot sender"}
		}
		if !opts.AutoIssueIntake {
			return Decision{Reason: "auto_issue_intake disabled"}
		}
		switch action {
		case "opened":
			prompt := fmt.Sprintf(
				"Issue #%d opened in %s (%s): analyze requirements, implement the minimal verified change, run verification harness, and prepare changes for human review.",
				ev.IssueNumber, ev.RepoFullName, strings.TrimSpace(ev.RawSummary),
			)
			return Decision{
				Trigger: true,
				Kind:    TriggerIssueIntake,
				Reason:  fmt.Sprintf("issue #%d opened", ev.IssueNumber),
				Prompt:  prompt,
			}
		case "labeled":
			if !isFactoryLabel(ev.Label) && !isFactoryLabelFromSummary(ev.RawSummary) {
				return Decision{Reason: "issue label is not an agent opt-in label"}
			}
			prompt := fmt.Sprintf(
				"Issue #%d labeled %q in %s (%s): analyze requirements, implement the minimal verified change, run verification harness, and prepare changes for human review.",
				ev.IssueNumber, ev.Label, ev.RepoFullName, strings.TrimSpace(ev.RawSummary),
			)
			return Decision{
				Trigger: true,
				Kind:    TriggerIssueIntake,
				Reason:  fmt.Sprintf("issue #%d labeled for agent intake", ev.IssueNumber),
				Prompt:  prompt,
			}
		default:
			return Decision{Reason: "non-actionable issue action"}
		}

	default:
		return Decision{Reason: "unsupported event type"}
	}
}

func isBotSender(sender string) bool {
	s := strings.ToLower(strings.TrimSpace(sender))
	if s == "" {
		return false
	}
	return strings.HasSuffix(s, "[bot]") || s == "factory-bot" || s == "buildy-bot"
}

func isInProgressAction(action string) bool {
	switch action {
	case "created", "in_progress", "queued", "requested", "running", "pending":
		return true
	default:
		return false
	}
}

func isFailureConclusion(c string) bool {
	switch c {
	case "failure", "timed_out", "action_required", "failed":
		return true
	default:
		return false
	}
}

func hasFactoryMention(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "@factory") || strings.Contains(lower, "/factory")
}

func isFactoryLabel(label string) bool {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "factory", "agent", "auto-fix", "autofix":
		return true
	default:
		return false
	}
}

func isFactoryLabelFromSummary(summary string) bool {
	lower := strings.ToLower(summary)
	return strings.Contains(lower, "label:factory") || strings.Contains(lower, "label:agent")
}

func shortSHA(sha string) string {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return "unknown"
	}
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func fallbackRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "default"
	}
	return ref
}

func fallbackSender(sender string) string {
	sender = strings.TrimSpace(sender)
	if sender == "" {
		return "reviewer"
	}
	return sender
}

// EvaluateSignal decides whether a canonical SignalEnvelope should trigger a
// signal_remediation Delivery Line run. It activates for incident, anomaly, and
// threshold signals at or above minSeverity (default "high") that name a targetRepo.
func EvaluateSignal(sig signals.SignalEnvelope, minSeverity string) (Decision, bool) {
	kind := strings.ToLower(strings.TrimSpace(sig.Kind))
	switch kind {
	case signals.KindIncident, signals.KindAnomaly, signals.KindThreshold:
		// eligible
	default:
		return Decision{Reason: "signal kind does not trigger remediation"}, false
	}

	minSev := strings.ToLower(strings.TrimSpace(minSeverity))
	if !signals.IsValidSeverity(minSev) {
		minSev = signals.SeverityHigh
	}
	if !signals.SeverityAtLeast(sig.Severity, minSev) {
		return Decision{Reason: fmt.Sprintf("signal severity %q below minimum %q", sig.Severity, minSev)}, false
	}

	repo := strings.TrimSpace(sig.TargetRepo)
	if repo == "" || !strings.Contains(repo, "/") {
		return Decision{Reason: "signal has no targetRepo in owner/repo format"}, false
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Operational %s (%s severity) from %s affecting %s", kind, sig.Severity, sig.Source, repo)
	if svc := strings.TrimSpace(sig.Service); svc != "" {
		fmt.Fprintf(&b, " (service: %s)", svc)
	}
	fmt.Fprintf(&b, " [fingerprint=%s]: %s. Diagnose the root cause, implement the minimal safe fix, run verification harness, and prepare changes for human review.", sig.Fingerprint, strings.TrimSpace(sig.Summary))
	if len(sig.Links) > 0 {
		fmt.Fprintf(&b, " References: %s", strings.Join(sig.Links, ", "))
	}

	dec := Decision{
		Trigger: true,
		Kind:    TriggerSignalRemediation,
		Reason:  fmt.Sprintf("%s %s from %s (%s)", sig.Severity, kind, sig.Source, sig.Fingerprint),
		Prompt:  b.String(),
	}
	return dec, true
}
