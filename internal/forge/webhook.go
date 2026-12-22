package forge

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Supported forge webhook providers.
const (
	ProviderGitHub   = "github"
	ProviderGitLab   = "gitlab"
	ProviderGitVerse = "gitverse"
)

// Sentinel errors returned by webhook verification and parsing.
var (
	ErrWebhookNotConfigured = errors.New("forge: webhook secret not configured")
	ErrInvalidSignature     = errors.New("forge: invalid webhook signature")
	ErrMissingEventHeader   = errors.New("forge: missing webhook event header")
	ErrMalformedPayload     = errors.New("forge: malformed webhook JSON payload")
)

// DeliveryEvent is a normalized SDLC webhook event ingested by the Control Plane.
type DeliveryEvent struct {
	DeliveryID      string    `json:"deliveryId"`
	Provider        string    `json:"provider"`
	EventType       string    `json:"eventType"`
	Action          string    `json:"action,omitempty"`
	RepoFullName    string    `json:"repoFullName,omitempty"`
	InstallationID  int64     `json:"installationId,omitempty"`
	Ref             string    `json:"ref,omitempty"`
	HeadSHA         string    `json:"headSha,omitempty"`
	PRNumber        int       `json:"prNumber,omitempty"`
	IssueNumber     int       `json:"issueNumber,omitempty"`
	CheckName       string    `json:"checkName,omitempty"`
	CheckConclusion string    `json:"checkConclusion,omitempty"`
	Sender          string    `json:"sender,omitempty"`
	ReviewState     string    `json:"reviewState,omitempty"`
	CommentBody     string    `json:"commentBody,omitempty"`
	Label           string    `json:"label,omitempty"`
	ReceivedAt      time.Time `json:"receivedAt"`
	RawSummary      string    `json:"rawSummary,omitempty"`
}

// EventHandler is invoked when a new, non-duplicate DeliveryEvent is accepted.
type EventHandler func(ctx context.Context, ev DeliveryEvent)

// VerifyGitHubSignature verifies an HMAC-SHA256 webhook signature header ("sha256=<hex>")
// using constant-time comparison.
func VerifyGitHubSignature(secret string, body []byte, sigHeader string) error {
	if secret == "" {
		return ErrWebhookNotConfigured
	}
	sigHeader = strings.TrimSpace(sigHeader)
	if !strings.HasPrefix(sigHeader, "sha256=") {
		return ErrInvalidSignature
	}
	gotHex := strings.TrimPrefix(sigHeader, "sha256=")
	got, err := hex.DecodeString(gotHex)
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

// VerifyGitLabWebhook verifies a GitLab or GitVerse webhook using HMAC-SHA256 signature headers
// when present, or constant-time secret token headers (X-Gitlab-Token / X-GitVerse-Token).
// Returns the detected provider name ("gitlab" or "gitverse").
func VerifyGitLabWebhook(secret string, headers http.Header, body []byte) (string, error) {
	if secret == "" {
		return "", ErrWebhookNotConfigured
	}
	provider := ProviderGitLab
	if headers.Get("X-GitVerse-Event") != "" || headers.Get("X-GitVerse-Token") != "" || headers.Get("X-GitVerse-Signature-256") != "" {
		provider = ProviderGitVerse
	}

	if sig := strings.TrimSpace(headers.Get("X-GitVerse-Signature-256")); sig != "" {
		if err := VerifyGitHubSignature(secret, body, sig); err != nil {
			return provider, err
		}
		return provider, nil
	}
	if sig := strings.TrimSpace(headers.Get("X-Hub-Signature-256")); sig != "" {
		if err := VerifyGitHubSignature(secret, body, sig); err != nil {
			return provider, err
		}
		return provider, nil
	}

	tok := headers.Get("X-GitVerse-Token")
	if tok == "" {
		tok = headers.Get("X-Gitlab-Token")
	}
	if tok == "" {
		return provider, ErrInvalidSignature
	}
	if subtle.ConstantTimeCompare([]byte(tok), []byte(secret)) != 1 {
		return provider, ErrInvalidSignature
	}
	return provider, nil
}

// ParseGitHubWebhook verifies the HMAC-SHA256 signature and normalizes a GitHub webhook
// payload into a DeliveryEvent.
func ParseGitHubWebhook(headers http.Header, body []byte, secret string) (DeliveryEvent, error) {
	if err := VerifyGitHubSignature(secret, body, headers.Get("X-Hub-Signature-256")); err != nil {
		return DeliveryEvent{}, err
	}
	eventType := strings.TrimSpace(headers.Get("X-GitHub-Event"))
	if eventType == "" {
		return DeliveryEvent{}, ErrMissingEventHeader
	}
	deliveryID := strings.TrimSpace(headers.Get("X-GitHub-Delivery"))
	if deliveryID == "" {
		deliveryID = fallbackDeliveryID(ProviderGitHub, eventType, body)
	}

	var p githubPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return DeliveryEvent{}, fmt.Errorf("%w: %v", ErrMalformedPayload, err)
	}

	ev := DeliveryEvent{
		DeliveryID:     deliveryID,
		Provider:       ProviderGitHub,
		EventType:      eventType,
		Action:         p.Action,
		RepoFullName:   p.Repository.FullName,
		InstallationID: p.Installation.ID,
		Sender:         p.Sender.Login,
		ReceivedAt:     time.Now().UTC(),
	}

	switch eventType {
	case "issues":
		ev.IssueNumber = p.Issue.Number
		ev.Label = p.Label.Name
		ev.RawSummary = compactSummary(fmt.Sprintf("issue #%d %s: %s", p.Issue.Number, p.Action, p.Issue.Title))
	case "pull_request":
		ev.PRNumber = p.PullRequest.Number
		if ev.PRNumber == 0 {
			ev.PRNumber = p.Number
		}
		ev.Ref = p.PullRequest.Head.Ref
		ev.HeadSHA = p.PullRequest.Head.SHA
		ev.RawSummary = compactSummary(fmt.Sprintf("pr #%d %s: %s", ev.PRNumber, p.Action, p.PullRequest.Title))
	case "pull_request_review":
		ev.PRNumber = p.PullRequest.Number
		ev.Ref = p.PullRequest.Head.Ref
		ev.HeadSHA = p.Review.CommitID
		if ev.HeadSHA == "" {
			ev.HeadSHA = p.PullRequest.Head.SHA
		}
		ev.ReviewState = p.Review.State
		ev.CommentBody = compactSummary(p.Review.Body)
		ev.RawSummary = compactSummary(fmt.Sprintf("pr #%d review %s (%s)", ev.PRNumber, p.Action, p.Review.State))
	case "pull_request_review_comment":
		ev.PRNumber = p.PullRequest.Number
		ev.Ref = p.PullRequest.Head.Ref
		ev.HeadSHA = p.Comment.CommitID
		if ev.HeadSHA == "" {
			ev.HeadSHA = p.PullRequest.Head.SHA
		}
		ev.CommentBody = compactSummary(p.Comment.Body)
		ev.RawSummary = compactSummary(fmt.Sprintf("pr #%d review comment %s", ev.PRNumber, p.Action))
	case "issue_comment":
		ev.IssueNumber = p.Issue.Number
		if len(p.Issue.PullRequest) > 0 && string(p.Issue.PullRequest) != "null" {
			ev.PRNumber = p.Issue.Number
		}
		ev.CommentBody = compactSummary(p.Comment.Body)
		ev.RawSummary = compactSummary(fmt.Sprintf("issue #%d comment %s", p.Issue.Number, p.Action))
	case "check_run":
		ev.CheckName = p.CheckRun.Name
		ev.CheckConclusion = p.CheckRun.Conclusion
		if ev.CheckConclusion == "" {
			ev.CheckConclusion = p.CheckRun.Status
		}
		ev.HeadSHA = p.CheckRun.HeadSHA
		ev.Ref = p.CheckRun.CheckSuite.HeadBranch
		if len(p.CheckRun.PullRequests) > 0 {
			ev.PRNumber = p.CheckRun.PullRequests[0].Number
		}
		ev.RawSummary = compactSummary(fmt.Sprintf("check_run %s %s (%s)", ev.CheckName, p.Action, ev.CheckConclusion))
	case "check_suite":
		ev.CheckName = p.CheckSuite.App.Name
		if ev.CheckName == "" {
			ev.CheckName = "check_suite"
		}
		ev.CheckConclusion = p.CheckSuite.Conclusion
		if ev.CheckConclusion == "" {
			ev.CheckConclusion = p.CheckSuite.Status
		}
		ev.HeadSHA = p.CheckSuite.HeadSHA
		ev.Ref = p.CheckSuite.HeadBranch
		if len(p.CheckSuite.PullRequests) > 0 {
			ev.PRNumber = p.CheckSuite.PullRequests[0].Number
		}
		ev.RawSummary = compactSummary(fmt.Sprintf("check_suite %s %s (%s)", ev.CheckName, p.Action, ev.CheckConclusion))
	case "workflow_run":
		ev.CheckName = p.WorkflowRun.Name
		ev.CheckConclusion = p.WorkflowRun.Conclusion
		if ev.CheckConclusion == "" {
			ev.CheckConclusion = p.WorkflowRun.Status
		}
		ev.HeadSHA = p.WorkflowRun.HeadSHA
		ev.Ref = p.WorkflowRun.HeadBranch
		if len(p.WorkflowRun.PullRequests) > 0 {
			ev.PRNumber = p.WorkflowRun.PullRequests[0].Number
		}
		ev.RawSummary = compactSummary(fmt.Sprintf("workflow_run %s %s (%s)", ev.CheckName, p.Action, ev.CheckConclusion))
	default:
		ev.Ref = p.Ref
		ev.HeadSHA = p.After
		ev.RawSummary = compactSummary(fmt.Sprintf("%s %s", eventType, p.Action))
	}

	return ev, nil
}

// ParseGitLabWebhook verifies the token or HMAC signature and normalizes a GitLab or GitVerse
// webhook payload into a DeliveryEvent.
func ParseGitLabWebhook(headers http.Header, body []byte, secret string) (DeliveryEvent, error) {
	provider, err := VerifyGitLabWebhook(secret, headers, body)
	if err != nil {
		return DeliveryEvent{}, err
	}

	var p gitlabPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return DeliveryEvent{}, fmt.Errorf("%w: %v", ErrMalformedPayload, err)
	}

	eventType := strings.TrimSpace(p.ObjectKind)
	if eventType == "" {
		eventType = strings.TrimSpace(headers.Get("X-GitVerse-Event"))
	}
	if eventType == "" {
		eventType = strings.TrimSpace(headers.Get("X-Gitlab-Event"))
	}
	if eventType == "" {
		return DeliveryEvent{}, ErrMissingEventHeader
	}

	deliveryID := strings.TrimSpace(headers.Get("X-Gitlab-Event-UUID"))
	if deliveryID == "" {
		deliveryID = strings.TrimSpace(headers.Get("X-Gitlab-Webhook-UUID"))
	}
	if deliveryID == "" {
		deliveryID = strings.TrimSpace(headers.Get("X-GitVerse-Delivery"))
	}
	if deliveryID == "" {
		deliveryID = fallbackDeliveryID(provider, eventType, body)
	}

	sender := p.User.Username
	if sender == "" {
		sender = p.UserUsername
	}
	repo := p.Project.PathWithNamespace
	if repo == "" {
		repo = p.Repository.FullName
	}

	ev := DeliveryEvent{
		DeliveryID:   deliveryID,
		Provider:     provider,
		EventType:    eventType,
		Action:       p.ObjectAttributes.Action,
		RepoFullName: repo,
		Sender:       sender,
		ReceivedAt:   time.Now().UTC(),
	}

	switch eventType {
	case "issue":
		ev.EventType = "issues"
		ev.IssueNumber = p.ObjectAttributes.IID
		ev.RawSummary = compactSummary(fmt.Sprintf("issue #%d %s: %s", ev.IssueNumber, ev.Action, p.ObjectAttributes.Title))
	case "merge_request":
		ev.EventType = "pull_request"
		ev.PRNumber = p.ObjectAttributes.IID
		ev.Ref = p.ObjectAttributes.SourceBranch
		ev.HeadSHA = p.ObjectAttributes.LastCommit.ID
		ev.RawSummary = compactSummary(fmt.Sprintf("mr !%d %s: %s", ev.PRNumber, ev.Action, p.ObjectAttributes.Title))
	case "note":
		ev.EventType = "issue_comment"
		if p.MergeRequest.IID > 0 {
			ev.PRNumber = p.MergeRequest.IID
		}
		if p.Issue.IID > 0 {
			ev.IssueNumber = p.Issue.IID
		}
		ev.CommentBody = compactSummary(p.ObjectAttributes.Note)
		ev.RawSummary = compactSummary(fmt.Sprintf("note on %s", p.ObjectAttributes.NoteableType))
	case "pipeline":
		ev.EventType = "workflow_run"
		ev.Action = p.ObjectAttributes.Status
		ev.Ref = p.ObjectAttributes.Ref
		ev.HeadSHA = p.ObjectAttributes.SHA
		ev.CheckName = "pipeline"
		ev.CheckConclusion = normalizeGitLabConclusion(p.ObjectAttributes.Status)
		ev.RawSummary = compactSummary(fmt.Sprintf("pipeline %s (%s)", ev.Ref, ev.CheckConclusion))
	case "build", "job":
		ev.EventType = "check_run"
		ev.Action = p.BuildStatus
		ev.Ref = p.Ref
		ev.HeadSHA = p.SHA
		ev.CheckName = p.BuildName
		ev.CheckConclusion = normalizeGitLabConclusion(p.BuildStatus)
		ev.RawSummary = compactSummary(fmt.Sprintf("job %s (%s)", ev.CheckName, ev.CheckConclusion))
	default:
		ev.Ref = p.Ref
		ev.HeadSHA = p.After
		ev.RawSummary = compactSummary(fmt.Sprintf("%s %s", eventType, ev.Action))
	}

	return ev, nil
}

func normalizeGitLabConclusion(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "success", "passed":
		return "success"
	case "failed":
		return "failure"
	case "canceled", "cancelled":
		return "cancelled"
	case "skipped":
		return "skipped"
	default:
		return strings.ToLower(strings.TrimSpace(status))
	}
}

func fallbackDeliveryID(provider, eventType string, body []byte) string {
	sum := sha256.Sum256(body)
	return fmt.Sprintf("%s:%s:%s", provider, eventType, hex.EncodeToString(sum[:16]))
}

func compactSummary(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 240 {
		return s[:240]
	}
	return s
}

type githubPayload struct {
	Action string `json:"action"`
	Number int    `json:"number"`
	Ref    string `json:"ref"`
	After  string `json:"after"`

	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`

	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`

	Sender struct {
		Login string `json:"login"`
	} `json:"sender"`

	Issue struct {
		Number      int             `json:"number"`
		Title       string          `json:"title"`
		PullRequest json.RawMessage `json:"pull_request"`
	} `json:"issue"`

	PullRequest struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Head   struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
	} `json:"pull_request"`

	Label struct {
		Name string `json:"name"`
	} `json:"label"`

	Review struct {
		State    string `json:"state"`
		Body     string `json:"body"`
		CommitID string `json:"commit_id"`
	} `json:"review"`

	Comment struct {
		CommitID string `json:"commit_id"`
		Body     string `json:"body"`
	} `json:"comment"`

	CheckRun struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		HeadSHA    string `json:"head_sha"`
		CheckSuite struct {
			HeadBranch string `json:"head_branch"`
		} `json:"check_suite"`
		PullRequests []struct {
			Number int `json:"number"`
		} `json:"pull_requests"`
	} `json:"check_run"`

	CheckSuite struct {
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		HeadSHA    string `json:"head_sha"`
		HeadBranch string `json:"head_branch"`
		App        struct {
			Name string `json:"name"`
		} `json:"app"`
		PullRequests []struct {
			Number int `json:"number"`
		} `json:"pull_requests"`
	} `json:"check_suite"`

	WorkflowRun struct {
		Name         string `json:"name"`
		Status       string `json:"status"`
		Conclusion   string `json:"conclusion"`
		HeadSHA      string `json:"head_sha"`
		HeadBranch   string `json:"head_branch"`
		PullRequests []struct {
			Number int `json:"number"`
		} `json:"pull_requests"`
	} `json:"workflow_run"`
}

type gitlabPayload struct {
	ObjectKind   string `json:"object_kind"`
	UserUsername string `json:"user_username"`
	Ref          string `json:"ref"`
	After        string `json:"after"`
	SHA          string `json:"sha"`
	BuildName    string `json:"build_name"`
	BuildStatus  string `json:"build_status"`

	User struct {
		Username string `json:"username"`
	} `json:"user"`

	Project struct {
		PathWithNamespace string `json:"path_with_namespace"`
	} `json:"project"`

	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`

	ObjectAttributes struct {
		IID          int    `json:"iid"`
		Title        string `json:"title"`
		Action       string `json:"action"`
		Status       string `json:"status"`
		Ref          string `json:"ref"`
		SHA          string `json:"sha"`
		SourceBranch string `json:"source_branch"`
		NoteableType string `json:"noteable_type"`
		Note         string `json:"note"`
		LastCommit   struct {
			ID string `json:"id"`
		} `json:"last_commit"`
	} `json:"object_attributes"`

	MergeRequest struct {
		IID int `json:"iid"`
	} `json:"merge_request"`

	Issue struct {
		IID int `json:"iid"`
	} `json:"issue"`
}
