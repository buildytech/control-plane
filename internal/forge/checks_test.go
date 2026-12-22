package forge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type stubTokenProvider struct {
	token string
	err   error
	calls int
}

func (s *stubTokenProvider) InstallationToken(_ context.Context, _ int64, _ *TokenScope) (InstallationToken, error) {
	s.calls++
	if s.err != nil {
		return InstallationToken{}, s.err
	}
	return InstallationToken{Token: s.token, ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func TestChecksClient_GetChecks_AggregatesCheckRunsAndStatuses(t *testing.T) {
	cases := []struct {
		name         string
		checkRuns    []map[string]any
		statuses     []map[string]any
		wantOverall  string
		wantTotal    int
		wantPassed   int
		wantFailed   int
		wantPending  int
	}{
		{
			name: "all passed",
			checkRuns: []map[string]any{
				{"name": "go-test", "status": "completed", "conclusion": "success", "details_url": "https://ci/1"},
				{"name": "lint", "status": "completed", "conclusion": "skipped"},
			},
			statuses: []map[string]any{
				{"context": "deploy/preview", "state": "success", "target_url": "https://preview/1"},
			},
			wantOverall: ChecksStatePassed,
			wantTotal:   3,
			wantPassed:  3,
		},
		{
			name: "failed overrides pending and passed",
			checkRuns: []map[string]any{
				{"name": "go-test", "status": "completed", "conclusion": "failure"},
				{"name": "e2e", "status": "in_progress", "conclusion": ""},
			},
			statuses: []map[string]any{
				{"context": "security", "state": "success"},
			},
			wantOverall: ChecksStateFailed,
			wantTotal:   3,
			wantPassed:  1,
			wantFailed:  1,
			wantPending: 1,
		},
		{
			name: "pending when no failures",
			checkRuns: []map[string]any{
				{"name": "go-test", "status": "completed", "conclusion": "success"},
			},
			statuses: []map[string]any{
				{"context": "ci/build", "state": "pending"},
			},
			wantOverall: ChecksStatePending,
			wantTotal:   2,
			wantPassed:  1,
			wantPending: 1,
		},
		{
			name:        "unknown when empty",
			wantOverall: ChecksStateUnknown,
			wantTotal:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer ghs_stub" {
					t.Errorf("unexpected Authorization: %q", r.Header.Get("Authorization"))
				}
				switch r.URL.Path {
				case "/repos/buildytech/factory/commits/abc123/check-runs":
					_ = json.NewEncoder(w).Encode(map[string]any{"check_runs": tc.checkRuns})
				case "/repos/buildytech/factory/commits/abc123/status":
					_ = json.NewEncoder(w).Encode(map[string]any{"statuses": tc.statuses})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			stub := &stubTokenProvider{token: "ghs_stub"}
			client := &ChecksClient{Tokens: stub, APIBase: srv.URL}

			got, err := client.GetChecks(context.Background(), 55, "buildytech", "factory", "abc123")
			if err != nil {
				t.Fatalf("GetChecks: %v", err)
			}
			if got.OverallState != tc.wantOverall || got.Total != tc.wantTotal || got.Passed != tc.wantPassed || got.Failed != tc.wantFailed || got.Pending != tc.wantPending {
				t.Fatalf("got %+v, want overall=%s total=%d passed=%d failed=%d pending=%d",
					got, tc.wantOverall, tc.wantTotal, tc.wantPassed, tc.wantFailed, tc.wantPending)
			}
			if got.Repo != "buildytech/factory" || got.Ref != "abc123" {
				t.Fatalf("unexpected repo/ref: %+v", got)
			}
		})
	}
}

func TestChecksClient_RejectsTraversal(t *testing.T) {
	client := &ChecksClient{Tokens: &stubTokenProvider{token: "t"}}
	if _, err := client.GetChecks(context.Background(), 1, "../bad", "repo", "main"); err == nil {
		t.Fatal("expected error for traversal owner")
	}
	if _, err := client.GetChecks(context.Background(), 1, "owner", "a/b", "main"); err == nil {
		t.Fatal("expected error for slash in repo")
	}
}
