package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Overall CI check states returned by ChecksSummary.
const (
	ChecksStatePassed  = "passed"
	ChecksStateFailed  = "failed"
	ChecksStatePending = "pending"
	ChecksStateUnknown = "unknown"
)

// CheckItem is a single normalized CI check run or commit status.
type CheckItem struct {
	Name        string     `json:"name"`
	Source      string     `json:"source,omitempty"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion,omitempty"`
	DetailsURL  string     `json:"detailsUrl,omitempty"`
	StartedAt   *time.Time `json:"startedAt,omitempty"`
	CompletedAt *time.Time `json:"completedAt,omitempty"`
}

// ChecksSummary is the aggregated Forge CI status for a commit or ref.
type ChecksSummary struct {
	Repo         string      `json:"repo"`
	Ref          string      `json:"ref"`
	OverallState string      `json:"overallState"`
	Total        int         `json:"total"`
	Passed       int         `json:"passed"`
	Failed       int         `json:"failed"`
	Pending      int         `json:"pending"`
	Checks       []CheckItem `json:"checks"`
}

// ChecksClient queries GitHub Checks and Commit Status APIs using a TokenProvider.
type ChecksClient struct {
	Tokens     TokenProvider
	APIBase    string
	HTTPClient *http.Client
}

// GetChecks queries both GitHub Check Runs and Commit Statuses for owner/repo at ref
// and returns a normalized ChecksSummary.
func (c *ChecksClient) GetChecks(ctx context.Context, installationID int64, owner, repo, ref string) (ChecksSummary, error) {
	if c == nil || c.Tokens == nil {
		return ChecksSummary{}, errors.New("forge: checks client has no token provider")
	}
	if err := validatePathSegment("owner", owner); err != nil {
		return ChecksSummary{}, err
	}
	if err := validatePathSegment("repo", repo); err != nil {
		return ChecksSummary{}, err
	}
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.Contains(ref, "..") {
		return ChecksSummary{}, errors.New("forge: invalid ref")
	}

	tok, err := c.Tokens.InstallationToken(ctx, installationID, &TokenScope{
		Repositories: []string{repo},
		Permissions: map[string]string{
			"checks":   "read",
			"statuses": "read",
		},
	})
	if err != nil {
		return ChecksSummary{}, err
	}

	base := strings.TrimRight(strings.TrimSpace(c.APIBase), "/")
	if base == "" {
		base = DefaultGitHubAPIBase
	}
	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}

	escapedOwner := url.PathEscape(owner)
	escapedRepo := url.PathEscape(repo)
	escapedRef := url.PathEscape(ref)

	checkRuns, err := fetchCheckRuns(ctx, httpClient, base, tok.Token, escapedOwner, escapedRepo, escapedRef)
	if err != nil {
		return ChecksSummary{}, err
	}
	statuses, err := fetchCommitStatuses(ctx, httpClient, base, tok.Token, escapedOwner, escapedRepo, escapedRef)
	if err != nil {
		return ChecksSummary{}, err
	}

	items := make([]CheckItem, 0, len(checkRuns)+len(statuses))
	items = append(items, checkRuns...)
	items = append(items, statuses...)

	return SummarizeChecks(owner+"/"+repo, ref, items), nil
}

// SummarizeChecks aggregates a slice of normalized CheckItem values into a ChecksSummary.
func SummarizeChecks(repo, ref string, items []CheckItem) ChecksSummary {
	summary := ChecksSummary{
		Repo:   repo,
		Ref:    ref,
		Total:  len(items),
		Checks: items,
	}
	if summary.Checks == nil {
		summary.Checks = []CheckItem{}
	}

	for _, item := range items {
		switch classifyCheck(item) {
		case ChecksStatePassed:
			summary.Passed++
		case ChecksStateFailed:
			summary.Failed++
		default:
			summary.Pending++
		}
	}

	switch {
	case summary.Total == 0:
		summary.OverallState = ChecksStateUnknown
	case summary.Failed > 0:
		summary.OverallState = ChecksStateFailed
	case summary.Pending > 0:
		summary.OverallState = ChecksStatePending
	default:
		summary.OverallState = ChecksStatePassed
	}

	return summary
}

func classifyCheck(item CheckItem) string {
	status := strings.ToLower(strings.TrimSpace(item.Status))
	conclusion := strings.ToLower(strings.TrimSpace(item.Conclusion))
	if status != "completed" {
		return ChecksStatePending
	}
	switch conclusion {
	case "success", "neutral", "skipped":
		return ChecksStatePassed
	case "failure", "timed_out", "cancelled", "action_required", "stale", "error":
		return ChecksStateFailed
	case "", "pending":
		return ChecksStatePending
	default:
		return ChecksStateFailed
	}
}

func fetchCheckRuns(ctx context.Context, client *http.Client, apiBase, token, owner, repo, ref string) ([]CheckItem, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/commits/%s/check-runs?per_page=100", apiBase, owner, repo, ref)
	body, err := githubGET(ctx, client, endpoint, token)
	if err != nil {
		return nil, fmt.Errorf("forge: fetch check-runs: %w", err)
	}
	var resp struct {
		CheckRuns []struct {
			Name        string     `json:"name"`
			Status      string     `json:"status"`
			Conclusion  string     `json:"conclusion"`
			DetailsURL  string     `json:"details_url"`
			HTMLURL     string     `json:"html_url"`
			StartedAt   *time.Time `json:"started_at"`
			CompletedAt *time.Time `json:"completed_at"`
		} `json:"check_runs"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("forge: decode check-runs: %w", err)
	}
	items := make([]CheckItem, 0, len(resp.CheckRuns))
	for _, cr := range resp.CheckRuns {
		details := cr.DetailsURL
		if details == "" {
			details = cr.HTMLURL
		}
		items = append(items, CheckItem{
			Name:        cr.Name,
			Source:      "check_run",
			Status:      cr.Status,
			Conclusion:  cr.Conclusion,
			DetailsURL:  details,
			StartedAt:   cr.StartedAt,
			CompletedAt: cr.CompletedAt,
		})
	}
	return items, nil
}

func fetchCommitStatuses(ctx context.Context, client *http.Client, apiBase, token, owner, repo, ref string) ([]CheckItem, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/commits/%s/status", apiBase, owner, repo, ref)
	body, err := githubGET(ctx, client, endpoint, token)
	if err != nil {
		return nil, fmt.Errorf("forge: fetch commit status: %w", err)
	}
	var resp struct {
		Statuses []struct {
			Context   string     `json:"context"`
			State     string     `json:"state"`
			TargetURL string     `json:"target_url"`
			CreatedAt *time.Time `json:"created_at"`
			UpdatedAt *time.Time `json:"updated_at"`
		} `json:"statuses"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("forge: decode commit status: %w", err)
	}
	items := make([]CheckItem, 0, len(resp.Statuses))
	for _, st := range resp.Statuses {
		status := "completed"
		conclusion := strings.ToLower(strings.TrimSpace(st.State))
		if conclusion == "pending" || conclusion == "" {
			status = "in_progress"
			conclusion = "pending"
		}
		var completedAt *time.Time
		if status == "completed" {
			completedAt = st.UpdatedAt
		}
		items = append(items, CheckItem{
			Name:        st.Context,
			Source:      "commit_status",
			Status:      status,
			Conclusion:  conclusion,
			DetailsURL:  st.TargetURL,
			StartedAt:   st.CreatedAt,
			CompletedAt: completedAt,
		})
	}
	return items, nil
}

func githubGET(ctx context.Context, client *http.Client, endpoint, token string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return body, nil
}

func validatePathSegment(field, v string) error {
	v = strings.TrimSpace(v)
	if v == "" || strings.Contains(v, "/") || strings.Contains(v, "\\") || strings.Contains(v, "..") {
		return fmt.Errorf("forge: invalid %s", field)
	}
	return nil
}
