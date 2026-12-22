package forge

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"testing"
)

func signHMAC256(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestVerifyGitHubSignature(t *testing.T) {
	body := []byte(`{"action":"opened"}`)
	secret := "whsec_test_123"
	valid := signHMAC256(secret, body)

	if err := VerifyGitHubSignature(secret, body, valid); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	if err := VerifyGitHubSignature("", body, valid); !errors.Is(err, ErrWebhookNotConfigured) {
		t.Fatalf("expected ErrWebhookNotConfigured, got %v", err)
	}
	if err := VerifyGitHubSignature(secret, body, ""); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for empty header, got %v", err)
	}
	if err := VerifyGitHubSignature(secret, body, "sha256=deadbeef"); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for short hex, got %v", err)
	}
	if err := VerifyGitHubSignature(secret, []byte(`{"action":"tampered"}`), valid); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for tampered body, got %v", err)
	}
}

func TestParseGitHubWebhook_Events(t *testing.T) {
	secret := "gh_secret"

	cases := []struct {
		name      string
		eventType string
		delivery  string
		body      string
		check     func(t *testing.T, ev DeliveryEvent)
	}{
		{
			name:      "issues",
			eventType: "issues",
			delivery:  "del-issue-1",
			body:      `{"action":"opened","repository":{"full_name":"buildytech/factory"},"installation":{"id":101},"sender":{"login":"alice"},"issue":{"number":14,"title":"Add CI harness"}}`,
			check: func(t *testing.T, ev DeliveryEvent) {
				if ev.IssueNumber != 14 || ev.Action != "opened" || ev.RepoFullName != "buildytech/factory" || ev.InstallationID != 101 || ev.Sender != "alice" {
					t.Fatalf("unexpected issue event: %+v", ev)
				}
			},
		},
		{
			name:      "pull_request",
			eventType: "pull_request",
			delivery:  "del-pr-1",
			body:      `{"action":"synchronize","repository":{"full_name":"buildytech/control-plane"},"installation":{"id":202},"sender":{"login":"bob"},"pull_request":{"number":7,"title":"Wire forge","head":{"ref":"feat/forge","sha":"abc1234"}}}`,
			check: func(t *testing.T, ev DeliveryEvent) {
				if ev.PRNumber != 7 || ev.Ref != "feat/forge" || ev.HeadSHA != "abc1234" || ev.Action != "synchronize" {
					t.Fatalf("unexpected pull_request event: %+v", ev)
				}
			},
		},
		{
			name:      "check_run",
			eventType: "check_run",
			delivery:  "del-cr-1",
			body:      `{"action":"completed","repository":{"full_name":"buildytech/factory"},"installation":{"id":101},"sender":{"login":"github-actions[bot]"},"check_run":{"name":"go-test","status":"completed","conclusion":"failure","head_sha":"def5678","check_suite":{"head_branch":"main"},"pull_requests":[{"number":9}]}}`,
			check: func(t *testing.T, ev DeliveryEvent) {
				if ev.CheckName != "go-test" || ev.CheckConclusion != "failure" || ev.HeadSHA != "def5678" || ev.Ref != "main" || ev.PRNumber != 9 {
					t.Fatalf("unexpected check_run event: %+v", ev)
				}
			},
		},
		{
			name:      "workflow_run",
			eventType: "workflow_run",
			delivery:  "del-wf-1",
			body:      `{"action":"completed","repository":{"full_name":"buildytech/factory"},"installation":{"id":101},"sender":{"login":"alice"},"workflow_run":{"name":"CI","status":"completed","conclusion":"success","head_sha":"999aaaa","head_branch":"main"}}`,
			check: func(t *testing.T, ev DeliveryEvent) {
				if ev.CheckName != "CI" || ev.CheckConclusion != "success" || ev.HeadSHA != "999aaaa" || ev.Ref != "main" {
					t.Fatalf("unexpected workflow_run event: %+v", ev)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			h.Set("X-GitHub-Event", tc.eventType)
			h.Set("X-GitHub-Delivery", tc.delivery)
			h.Set("X-Hub-Signature-256", signHMAC256(secret, []byte(tc.body)))

			ev, err := ParseGitHubWebhook(h, []byte(tc.body), secret)
			if err != nil {
				t.Fatalf("ParseGitHubWebhook: %v", err)
			}
			if ev.Provider != ProviderGitHub || ev.DeliveryID != tc.delivery || ev.EventType != tc.eventType {
				t.Fatalf("unexpected envelope: %+v", ev)
			}
			tc.check(t, ev)
		})
	}
}

func TestParseGitLabAndGitVerseWebhook(t *testing.T) {
	secret := "gl_secret_42"

	// GitLab token verification + merge_request normalization.
	glBody := []byte(`{"object_kind":"merge_request","user":{"username":"dev1"},"project":{"path_with_namespace":"org/repo"},"object_attributes":{"iid":12,"title":"Fix build","action":"open","source_branch":"fix/build","last_commit":{"id":"112233"}}}`)
	glHeaders := http.Header{}
	glHeaders.Set("X-Gitlab-Token", secret)
	glHeaders.Set("X-Gitlab-Event-UUID", "gl-uuid-1")

	ev, err := ParseGitLabWebhook(glHeaders, glBody, secret)
	if err != nil {
		t.Fatalf("ParseGitLabWebhook (gitlab): %v", err)
	}
	if ev.Provider != ProviderGitLab || ev.EventType != "pull_request" || ev.PRNumber != 12 || ev.HeadSHA != "112233" || ev.DeliveryID != "gl-uuid-1" {
		t.Fatalf("unexpected gitlab event: %+v", ev)
	}

	// Bad token rejected.
	badHeaders := http.Header{}
	badHeaders.Set("X-Gitlab-Token", "wrong")
	if _, err := ParseGitLabWebhook(badHeaders, glBody, secret); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature, got %v", err)
	}

	// GitVerse HMAC-SHA256 verification + pipeline normalization.
	gvBody := []byte(`{"object_kind":"pipeline","user":{"username":"ci"},"project":{"path_with_namespace":"buildy/app"},"object_attributes":{"status":"failed","ref":"main","sha":"aabbcc"}}`)
	gvHeaders := http.Header{}
	gvHeaders.Set("X-GitVerse-Event", "pipeline")
	gvHeaders.Set("X-GitVerse-Delivery", "gv-del-1")
	gvHeaders.Set("X-GitVerse-Signature-256", signHMAC256(secret, gvBody))

	ev2, err := ParseGitLabWebhook(gvHeaders, gvBody, secret)
	if err != nil {
		t.Fatalf("ParseGitLabWebhook (gitverse): %v", err)
	}
	if ev2.Provider != ProviderGitVerse || ev2.EventType != "workflow_run" || ev2.CheckConclusion != "failure" || ev2.DeliveryID != "gv-del-1" {
		t.Fatalf("unexpected gitverse event: %+v", ev2)
	}
}
