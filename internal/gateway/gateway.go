// Package gateway is the shared provider gateway (ADR 0003 section 1): cells reach model providers only through it,
// with a per-cell token. It holds the operator's provider keys (environment variables named by the edition's keyEnv),
// refuses a run when the workspace has no credits left (balance precheck), forwards the OpenAI-compatible request,
// and meters the usage the provider reports (tokens, and cost when the provider reports it) into the credits ledger.
// A model without a price is in measurement mode: usage is recorded and charged 0.
package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/buildytech/control-plane/internal/edition"
)

// Usage is one metered request.
type Usage struct {
	Provider, Model                string
	PromptTokens, CompletionTokens int64
	ReportedCostUSD                float64
	Credits                        int64
	Millis                         int64
	Status                         int
}

// Meter connects the gateway to the control plane's data.
type Meter interface {
	// Workspace resolves a gateway token to the workspace of its cell.
	Workspace(token string) (string, bool)
	Balance(workspaceID string) (int64, error)
	Record(workspaceID string, u Usage)
}

// Gateway serves /gw/<provider>/v1/chat/completions.
type Gateway struct {
	Edition *edition.Edition
	Meter   Meter
	Client  *http.Client
	Getenv  func(string) string
}

const maxBody = 32 << 20

func (g *Gateway) getenv(k string) string {
	if g.Getenv != nil {
		return g.Getenv(k)
	}
	return os.Getenv(k)
}

func jsonErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": msg}})
}

func (g *Gateway) priced() bool {
	for _, p := range g.Edition.Providers {
		for _, m := range p.Models {
			if m.Price != nil {
				return true
			}
		}
	}
	return false
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/gw/")
	pid, tail, _ := strings.Cut(rest, "/")
	if r.Method != http.MethodPost || tail != "v1/chat/completions" {
		jsonErr(w, http.StatusNotFound, "only POST /gw/<provider>/v1/chat/completions")
		return
	}
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	ws, ok := g.Meter.Workspace(strings.TrimSpace(tok))
	if !ok {
		jsonErr(w, http.StatusUnauthorized, "unknown gateway token")
		return
	}
	prov, ok := g.Edition.Provider(pid)
	if !ok {
		jsonErr(w, http.StatusNotFound, "provider "+pid+" is not part of this edition")
		return
	}
	key := g.getenv(prov.KeyEnv)
	if key == "" {
		jsonErr(w, http.StatusServiceUnavailable, "provider "+pid+": "+prov.KeyEnv+" is not set on the control plane")
		return
	}
	if g.priced() {
		bal, err := g.Meter.Balance(ws)
		if err != nil || bal <= 0 {
			jsonErr(w, http.StatusPaymentRequired, "no credits left in this workspace: buy a credit pack or a plan")
			return
		}
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		jsonErr(w, http.StatusRequestEntityTooLarge, "request too large")
		return
	}
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		jsonErr(w, http.StatusBadRequest, "not JSON")
		return
	}
	if n, turns := repeatedToolCalls(req); n >= loopLimit || turns >= maxTurns {
		g.Meter.Record(ws, Usage{Provider: pid, Status: http.StatusConflict})
		msg := "agent loop stopped: the same tool call " + strconv.Itoa(n) + " times in the last " + strconv.Itoa(loopWindow) + " steps; rephrase the task"
		if turns >= maxTurns {
			msg = "agent run stopped after " + strconv.Itoa(turns) + " tool steps; split the task"
		}
		jsonErr(w, http.StatusConflict, msg)
		return
	}
	model, _ := req["model"].(string)
	if !knownModel(prov, model) {
		jsonErr(w, http.StatusBadRequest, "model "+model+" is not offered by "+pid)
		return
	}
	stream, _ := req["stream"].(bool)
	if stream { // ask for the usage chunk at the end of the stream
		so, _ := req["stream_options"].(map[string]any)
		if so == nil {
			so = map[string]any{}
		}
		so["include_usage"] = true
		req["stream_options"] = so
		body, _ = json.Marshal(req)
	}
	up, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, strings.TrimRight(prov.BaseURL, "/")+"/chat/completions", bytes.NewReader(body))
	up.Header.Set("Content-Type", "application/json")
	up.Header.Set("Authorization", "Bearer "+key)
	if a := r.Header.Get("Accept"); a != "" {
		up.Header.Set("Accept", a)
	}
	for k, v := range prov.Headers {
		up.Header.Set(k, v)
	}
	hc := g.Client
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Minute}
	}
	start := time.Now()
	res, err := hc.Do(up)
	if err != nil {
		g.Meter.Record(ws, Usage{Provider: pid, Model: model, Status: 502, Millis: time.Since(start).Milliseconds()})
		jsonErr(w, http.StatusBadGateway, "provider "+pid+" unreachable")
		return
	}
	defer res.Body.Close()
	for _, h := range []string{"Content-Type", "Retry-After"} {
		if v := res.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(res.StatusCode)
	u := copyAndMeter(w, res.Body)
	u.Provider, u.Model, u.Status, u.Millis = pid, model, res.StatusCode, time.Since(start).Milliseconds()
	u.Credits = price(prov, model, u)
	g.Meter.Record(ws, u)
	if u.Status != 200 {
		log.Printf("gateway: %s %s HTTP %d", pid, model, u.Status)
	}
}

// loopLimit: a run is stopped when one tool call (same name and arguments) fills loopLimit of its latest loopWindow
// assistant turns: a model stuck on an edit that changes nothing, alone or alternating with another call, would
// otherwise spend credits until the run's own limits. maxTurns caps a run's tool-call turns outright.
const (
	loopLimit  = 8
	loopWindow = 16
	maxTurns   = 150
)

// repeatedToolCalls is the count of the most frequent tool-call signature among the latest loopWindow assistant
// turns; turns is the run's total number of tool-call turns.
func repeatedToolCalls(req map[string]any) (top, turns int) {
	msgs, _ := req["messages"].([]any)
	seen := map[string]int{}
	window := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		m, _ := msgs[i].(map[string]any)
		if m["role"] != "assistant" {
			continue
		}
		tc, ok := m["tool_calls"].([]any)
		if !ok || len(tc) == 0 {
			continue
		}
		turns++
		if window >= loopWindow {
			continue
		}
		window++
		var sig strings.Builder
		for _, c := range tc {
			cm, _ := c.(map[string]any)
			f, _ := cm["function"].(map[string]any)
			fmt.Fprintf(&sig, "%v|%v;", f["name"], f["arguments"])
		}
		seen[sig.String()]++
		top = max(top, seen[sig.String()])
	}
	return top, turns
}

func knownModel(p *edition.Provider, model string) bool {
	for _, m := range p.Models {
		if m.Upstream == model || m.ID == model {
			return true
		}
	}
	return false
}

func price(p *edition.Provider, model string, u Usage) int64 {
	for _, m := range p.Models {
		if (m.Upstream == model || m.ID == model) && m.Price != nil {
			c := (float64(u.PromptTokens)*m.Price.InputPer1M + float64(u.CompletionTokens)*m.Price.OutputPer1M) / 1e6
			return int64(math.Ceil(c))
		}
	}
	return 0
}

type usageJSON struct {
	Usage *struct {
		PromptTokens     int64   `json:"prompt_tokens"`
		CompletionTokens int64   `json:"completion_tokens"`
		Cost             float64 `json:"cost"`
	} `json:"usage"`
}

// copyAndMeter streams the answer to the cell (flushing SSE) and keeps the last usage object it saw.
func copyAndMeter(w http.ResponseWriter, body io.Reader) Usage {
	var u Usage
	fl, _ := w.(http.Flusher)
	note := func(raw []byte) {
		var uj usageJSON
		if json.Unmarshal(raw, &uj) == nil && uj.Usage != nil {
			u.PromptTokens, u.CompletionTokens, u.ReportedCostUSD = uj.Usage.PromptTokens, uj.Usage.CompletionTokens, uj.Usage.Cost
		}
	}
	br := bufio.NewReaderSize(body, 64<<10)
	var whole bytes.Buffer
	sse := false
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			_, _ = w.Write(line)
			if d, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:")); ok {
				sse = true
				if d = bytes.TrimSpace(d); bytes.Contains(d, []byte(`"usage"`)) {
					note(d)
				}
				if fl != nil {
					fl.Flush()
				}
			} else if !sse && whole.Len() < 8<<20 {
				whole.Write(line)
			}
		}
		if err != nil {
			break
		}
	}
	if !sse {
		note(whole.Bytes())
	}
	if fl != nil {
		fl.Flush()
	}
	return u
}
