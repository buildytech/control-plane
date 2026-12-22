// Package cells provisions and runs cells: one factory-server Execution Plane instance per workspace. The control
// plane talks to a cell on a loopback address using the cell's Bearer host token over the language-neutral /v1/* API.
// A cell never holds a provider key: its contour points every provider at the control plane's gateway (/gw/<provider>/v1)
// with a per-cell gateway token (FACTORY_GW_KEY).
package cells

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/buildytech/control-plane/internal/edition"
)

// Spec is what a driver needs to create a cell.
type Spec struct {
	ID          string // cell id (the workspace id)
	ContourJSON []byte // the cell's contour.json (no secrets)
	GatewayKey  string // the per-cell gateway token (env FACTORY_GW_KEY of the cell, never on disk)
}

// Info is a created cell.
type Info struct {
	APIPort, PreviewPort int
	DataDir              string
	HostToken            string // the cell's Bearer host token (kept by the control plane)
}

// Driver runs cells: "process" (local processes, for a single box and tests) or "incus" (one container per cell).
type Driver interface {
	Name() string
	Create(ctx context.Context, s Spec) (Info, error)
	Start(ctx context.Context, s Spec, in Info) error
	Stop(ctx context.Context, id string) error
	Running(id string) bool
	Delete(ctx context.Context, id string) error
}

// GatewayKey derives a cell's gateway token from the control plane secret (no storage, rotates with the secret).
func GatewayKey(secret []byte, cellID string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("gw:" + cellID))
	return "gw_" + cellID + "_" + hex.EncodeToString(m.Sum(nil))
}

// CellOfKey returns the cell id of a gateway token if it is valid.
func CellOfKey(secret []byte, key string) (string, bool) {
	rest, ok := strings.CutPrefix(key, "gw_")
	if !ok {
		return "", false
	}
	i := strings.LastIndexByte(rest, '_')
	if i <= 0 {
		return "", false
	}
	id := rest[:i]
	return id, hmac.Equal([]byte(GatewayKey(secret, id)), []byte(key))
}

// ParseTokenOutput extracts the raw Bearer token from "factory-server token new" output:
//
//	id=<id> label=<label> scopes=<scopes>
//	token=<raw>
func ParseTokenOutput(out string) (string, error) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if tok, ok := strings.CutPrefix(line, "token="); ok {
			tok = strings.TrimSpace(tok)
			if tok != "" {
				return tok, nil
			}
		}
	}
	return "", errors.New("token new: missing token= line in factory-server output")
}

// Contour builds the cell's contour.json from the edition: runtime pi, every provider through the gateway at gwBase
// (http://127.0.0.1:<port>/gw), the provider's quirks and body presets kept.
func Contour(e *edition.Edition, gwBase, piNode, piDir string) ([]byte, error) {
	if len(e.Providers) == 0 {
		return nil, errors.New("cells: the edition has no provider for Pi")
	}
	type model struct {
		ID            string `json:"id"`
		Label         string `json:"label"`
		Upstream      string `json:"upstream,omitempty"`
		ContextWindow int    `json:"contextWindow,omitempty"`
		MaxTokens     int    `json:"maxTokens,omitempty"`
	}
	type block struct {
		ID      string          `json:"id"`
		Label   string          `json:"label,omitempty"`
		BaseURL string          `json:"baseUrl"`
		KeyEnv  string          `json:"keyEnv"`
		Quirks  json.RawMessage `json:"quirks,omitempty"`
		Body    json.RawMessage `json:"body,omitempty"`
		Models  []model         `json:"models"`
	}
	blocks := []block{}
	for _, p := range e.Providers {
		b := block{ID: p.ID, Label: p.Label, BaseURL: strings.TrimRight(gwBase, "/") + "/" + p.ID + "/v1", KeyEnv: "FACTORY_GW_KEY", Quirks: p.Quirks, Body: p.Body}
		for _, m := range p.Models {
			b.Models = append(b.Models, model{m.ID, m.Label, m.Upstream, m.ContextWindow, m.MaxTokens})
		}
		blocks = append(blocks, b)
	}
	c := map[string]any{"contour": e.Contour, "runtime": "pi", "provider": "openai", "openai": blocks}
	pi := map[string]string{}
	if piNode != "" {
		pi["node"] = piNode
	}
	if piDir != "" {
		pi["dir"] = piDir
	}
	if len(pi) > 0 {
		c["pi"] = pi
	}
	return json.MarshalIndent(c, "", "  ")
}

// FreePort asks the system for a free loopback port.
func FreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// Client calls a cell's /v1/* Execution Plane API with its Bearer host token.
type Client struct {
	Port  int
	Token string
	HTTP  *http.Client
}

func (c Client) base() string { return "http://127.0.0.1:" + strconv.Itoa(c.Port) }

func (c Client) do(ctx context.Context, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = strings.NewReader(string(raw))
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base()+"/v1"+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		return fmt.Errorf("cell %s %s: HTTP %d %s", method, path, res.StatusCode, e.Error)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// Hello calls GET /v1/host/hello (public); nil error means the cell answers.
func (c Client) Hello(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base()+"/v1/host/hello", nil)
	if err != nil {
		return err
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 3 * time.Second}
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("hello: HTTP %d", res.StatusCode)
	}
	return nil
}

// CreateWorkspace creates a workspace inside the cell via POST /v1/workspaces and returns its workspace id.
func (c Client) CreateWorkspace(ctx context.Context, name string) (string, error) {
	var out struct {
		Workspace struct {
			ID string `json:"id"`
		} `json:"workspace"`
	}
	if err := c.do(ctx, http.MethodPost, "/workspaces", map[string]string{"name": name}, &out); err != nil {
		return "", err
	}
	if out.Workspace.ID == "" {
		return "", errors.New("cell POST /workspaces: empty workspace id")
	}
	return out.Workspace.ID, nil
}

// Do performs a generic /v1/* API call (tests and e2e driver).
func (c Client) Do(ctx context.Context, method, path string, body, out any) error {
	return c.do(ctx, method, path, body, out)
}

// Session represents an agent session created on factory-server.
type Session struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspaceId"`
	Runtime     string `json:"runtime"`
	Status      string `json:"status"`
}

// MessageOutcome is the response returned by POST /v1/workspaces/{workspaceId}/sessions/{sessionId}/messages.
type MessageOutcome struct {
	Status       string `json:"status"`
	Text         string `json:"text"`
	Error        string `json:"error,omitempty"`
	RunID        string `json:"runId"`
	ToolCalls    int    `json:"toolCalls"`
	FilesChanged int    `json:"filesChanged"`
}

// VerificationGate is a single gate outcome in a VerificationReport.
type VerificationGate struct {
	Gate       string `json:"gate"`
	Status     string `json:"status"`
	Required   bool   `json:"required"`
	DurationMs int64  `json:"durationMs,omitempty"`
	Summary    string `json:"summary,omitempty"`
	Command    string `json:"command,omitempty"`
}

// VerificationReport is the response returned by POST/GET /v1/workspaces/{workspaceId}/verifications.
type VerificationReport struct {
	ID          string             `json:"id"`
	WorkspaceID string             `json:"workspaceId"`
	SessionID   string             `json:"sessionId,omitempty"`
	Commit      string             `json:"commit,omitempty"`
	Status      string             `json:"status"`
	Gates       []VerificationGate `json:"gates"`
}

// CreateSession creates a new coding-agent session inside a cell workspace via POST /v1/workspaces/{workspaceId}/sessions.
func (c Client) CreateSession(ctx context.Context, workspaceID, runtime, title string) (Session, error) {
	body := map[string]any{}
	if strings.TrimSpace(runtime) != "" {
		body["runtime"] = strings.TrimSpace(runtime)
	}
	if strings.TrimSpace(title) != "" {
		body["title"] = strings.TrimSpace(title)
	}
	var out struct {
		Session Session `json:"session"`
	}
	if err := c.do(ctx, http.MethodPost, "/workspaces/"+workspaceID+"/sessions", body, &out); err != nil {
		return Session{}, err
	}
	if out.Session.ID == "" {
		return Session{}, errors.New("cell POST /sessions: empty session id")
	}
	return out.Session, nil
}

// SendMessage runs a prompt in an existing session via POST /v1/workspaces/{workspaceId}/sessions/{sessionId}/messages.
func (c Client) SendMessage(ctx context.Context, workspaceID, sessionID, text, modelID string) (MessageOutcome, error) {
	body := map[string]any{
		"text":    text,
		"modelId": modelID,
	}
	var out MessageOutcome
	if err := c.do(ctx, http.MethodPost, "/workspaces/"+workspaceID+"/sessions/"+sessionID+"/messages", body, &out); err != nil {
		return MessageOutcome{}, err
	}
	return out, nil
}

// StartVerification runs the workspace Verification Harness via POST /v1/workspaces/{workspaceId}/verifications.
func (c Client) StartVerification(ctx context.Context, workspaceID, sessionID, commit string, gates []string) (VerificationReport, error) {
	body := map[string]any{}
	if strings.TrimSpace(sessionID) != "" {
		body["sessionId"] = strings.TrimSpace(sessionID)
	}
	if strings.TrimSpace(commit) != "" {
		body["commit"] = strings.TrimSpace(commit)
	}
	if len(gates) > 0 {
		body["gates"] = gates
	}
	var out struct {
		Verification VerificationReport `json:"verification"`
	}
	if err := c.do(ctx, http.MethodPost, "/workspaces/"+workspaceID+"/verifications", body, &out); err != nil {
		return VerificationReport{}, err
	}
	if out.Verification.ID == "" {
		return VerificationReport{}, errors.New("cell POST /verifications: empty verification id")
	}
	return out.Verification, nil
}

// GetVerification fetches a recorded verification report via GET /v1/workspaces/{workspaceId}/verifications/{verificationId}.
func (c Client) GetVerification(ctx context.Context, workspaceID, verificationID string) (VerificationReport, error) {
	var out struct {
		Verification VerificationReport `json:"verification"`
	}
	if err := c.do(ctx, http.MethodGet, "/workspaces/"+workspaceID+"/verifications/"+verificationID, nil, &out); err != nil {
		return VerificationReport{}, err
	}
	return out.Verification, nil
}
