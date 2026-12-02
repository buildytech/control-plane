package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buildytech/control-plane/internal/edition"
)

type meter struct {
	mu   sync.Mutex
	bal  int64
	recs []Usage
}

func (m *meter) Workspace(t string) (string, bool) { return "ws1", t == "good" }
func (m *meter) Balance(string) (int64, error)     { return m.bal, nil }
func (m *meter) Record(_ string, u Usage) {
	m.mu.Lock()
	m.recs = append(m.recs, u)
	m.mu.Unlock()
}

// records waits for n metered requests: the gateway records usage after it has finished the response, so the client
// can return first, and a plain read of recs would race with the handler.
func (m *meter) records(n int) []Usage {
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		got := append([]Usage(nil), m.recs...)
		m.mu.Unlock()
		if len(got) >= n || time.Now().After(deadline) {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func setup(t *testing.T, upstream http.HandlerFunc, priced bool) (*meter, *httptest.Server) {
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	e := &edition.Edition{Providers: []edition.Provider{{ID: "p", BaseURL: up.URL + "/v1", KeyEnv: "VIBECHAT_P_KEY",
		Models: []edition.Model{{ID: "m", Upstream: "up-m"}}}}}
	if priced {
		e.Providers[0].Models[0].Price = &struct {
			InputPer1M  float64 `json:"inputPer1M"`
			OutputPer1M float64 `json:"outputPer1M"`
		}{1000, 2000}
	}
	m := &meter{bal: 10}
	g := &Gateway{Edition: e, Meter: m, Getenv: func(k string) string {
		if k == "VIBECHAT_P_KEY" {
			return "secret"
		}
		return ""
	}}
	s := httptest.NewServer(g)
	t.Cleanup(s.Close)
	return m, s
}

func post(t *testing.T, url, tok, body string) *http.Response {
	req, _ := http.NewRequest("POST", url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestStreamMeteredAndKeyAdded(t *testing.T) {
	m, s := setup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(401)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if so, _ := req["stream_options"].(map[string]any); so["include_usage"] != true {
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":500,\"cost\":0.01}}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}, true)
	res := post(t, s.URL+"/gw/p/v1/chat/completions", "good", `{"model":"up-m","stream":true,"messages":[]}`)
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || !strings.Contains(string(b), "[DONE]") {
		t.Fatalf("%d %s", res.StatusCode, b)
	}
	if recs := m.records(1); len(recs) != 1 || recs[0].PromptTokens != 1000 || recs[0].CompletionTokens != 500 || recs[0].Credits != 2 || recs[0].ReportedCostUSD != 0.01 {
		t.Fatalf("usage %+v", recs)
	}
}

func TestRefusals(t *testing.T) {
	m, s := setup(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}, true)
	if res := post(t, s.URL+"/gw/p/v1/chat/completions", "bad", `{"model":"up-m"}`); res.StatusCode != 401 {
		t.Fatalf("bad token: %d", res.StatusCode)
	}
	if res := post(t, s.URL+"/gw/x/v1/chat/completions", "good", `{"model":"up-m"}`); res.StatusCode != 404 {
		t.Fatalf("unknown provider: %d", res.StatusCode)
	}
	if res := post(t, s.URL+"/gw/p/v1/chat/completions", "good", `{"model":"other"}`); res.StatusCode != 400 {
		t.Fatalf("unknown model: %d", res.StatusCode)
	}
	m.bal = 0
	if res := post(t, s.URL+"/gw/p/v1/chat/completions", "good", `{"model":"up-m"}`); res.StatusCode != 402 {
		t.Fatalf("no credits: %d", res.StatusCode)
	}
}

func TestMeasurementModeChargesZero(t *testing.T) {
	m, s := setup(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"usage":{"prompt_tokens":7,"completion_tokens":3}}`)
	}, false)
	m.bal = 0 // unpriced: no precheck
	res := post(t, s.URL+"/gw/p/v1/chat/completions", "good", `{"model":"m"}`)
	if recs := m.records(1); res.StatusCode != 200 || len(recs) != 1 || recs[0].Credits != 0 || recs[0].PromptTokens != 7 {
		t.Fatalf("%d %+v", res.StatusCode, recs)
	}
}

func TestLoopGuard(t *testing.T) {
	calls := 0
	_, s := setup(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}, false)
	turn := `{"role":"assistant","tool_calls":[{"id":"x","type":"function","function":{"name":"edit","arguments":"{\"a\":1}"}}]},{"role":"tool","tool_call_id":"x","content":"No changes"}`
	msgs := `{"role":"user","content":"go"}`
	for i := 0; i < 8; i++ {
		msgs += "," + turn
	}
	if res := post(t, s.URL+"/gw/p/v1/chat/completions", "good", `{"model":"m","messages":[`+msgs+`]}`); res.StatusCode != http.StatusConflict {
		t.Fatalf("loop: %d", res.StatusCode)
	}
	other := `{"role":"assistant","tool_calls":[{"id":"y","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"y","content":"ok"}`
	alt := `{"role":"user","content":"go"}`
	for i := 0; i < 8; i++ {
		alt += "," + turn + "," + other
	}
	if res := post(t, s.URL+"/gw/p/v1/chat/completions", "good", `{"model":"m","messages":[`+alt+`]}`); res.StatusCode != http.StatusConflict {
		t.Fatalf("alternating loop: %d", res.StatusCode)
	}
	mixed := `{"role":"user","content":"go"}`
	for i := 0; i < 5; i++ {
		mixed += "," + turn + "," + other
	}
	if res := post(t, s.URL+"/gw/p/v1/chat/completions", "good", `{"model":"m","messages":[`+mixed+`]}`); res.StatusCode != 200 || calls != 1 {
		t.Fatalf("not a loop: %d calls %d", res.StatusCode, calls)
	}
}
