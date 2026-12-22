// Package web is the control plane's HTTP surface on one public host: the account UI under /_cp/ (sign-up, sign-in,
// workspace, credits, payments, projects, cell sleep and wake, members, export and deletion), payment webhooks under
// /_cp/hooks/, published sites under /p/<slug>/, the provider gateway under /gw/ (loopback only, for cells), and
// everything else proxied to the signed-in user's own factory-server cell (/v1/* Execution Plane API).
package web

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"


	"github.com/buildytech/control-plane/internal/auth"
	"github.com/buildytech/control-plane/internal/billing"
	"github.com/buildytech/control-plane/internal/cells"
	"github.com/buildytech/control-plane/internal/delivery"
	"github.com/buildytech/control-plane/internal/edition"
	"github.com/buildytech/control-plane/internal/forge"
	"github.com/buildytech/control-plane/internal/gateway"
	"github.com/buildytech/control-plane/internal/ledger"
	"github.com/buildytech/control-plane/internal/license"
	"github.com/buildytech/control-plane/internal/signals"
	"github.com/buildytech/control-plane/internal/store"
	"github.com/buildytech/control-plane/internal/telemetry"
)

// Config is everything the server needs besides the Entity store.
type Config struct {
	Edition    *edition.Edition
	Secret     []byte // HMAC secret: sessions, gateway tokens, OIDC flow cookies
	Listen     string // the control plane's own loopback address (cells reach the gateway there)
	PublicURL  string // https://<appDomain> (redirect URIs, links)
	DataDir    string // control plane data (cells, published sites)
	Driver     cells.Driver
	PiNode     string
	PiDir      string
	SlugPrefix string // prefix of published slugs (unique across stands behind one edge)
	Getenv     func(string) string
	License    license.Effective // what the license allows (base mode when missing or invalid)
	MasterKey    []byte              // encrypts secrets in the database (CP_MASTER_KEY)
	ForgeTokens  forge.TokenProvider // optional override for GitHub App token minting (defaults to CP_GITHUB_APP_*)
	ForgeAPIBase string              // optional GitHub API base override (defaults to CP_GITHUB_API_BASE)
	OnForgeEvent     forge.EventHandler                                            // optional callback invoked on newly accepted forge webhook events
	DeliveryRuntime  string                                                        // optional agent runtime override for Delivery Line runs
	DeliveryModel    string                                                        // optional model id override for Delivery Line runs
	DeliveryGates    []string                                                      // optional verification gates override for Delivery Line runs
	DeliveryExecutor  func(ctx context.Context, ws *store.Record) (delivery.Executor, error) // optional executor factory (defaults to waking the workspace cell)
	SignalRegistry    *signals.Registry // optional signal adapter registry (defaults to signals.DefaultRegistry())
	SignalMinSeverity string            // optional minimum severity for signal remediation (defaults to CP_SIGNAL_MIN_SEVERITY or "high")
	TelemetrySink     telemetry.Sink    // optional neutral lifecycle telemetry sink (defaults to telemetry.FromEnv)
}

// Server is the control plane.
type Server struct {
	cfg  Config
	store *store.Store
	ed   *edition.Edition
	sess *auth.Sessions
	pay         billing.Gateway
	gw          *gateway.Gateway
	forgeChecks *forge.ChecksClient
	signals     *signals.Registry
	telemetry   telemetry.Sink

	mu             sync.Mutex
	wakeMu         map[string]*sync.Mutex
	touched        map[string]time.Time
	oidc           map[int]auth.Client
	activeRuns     map[string]context.CancelFunc
	deliveryCtx    context.Context
	deliveryCancel context.CancelFunc
	deliveryWG     sync.WaitGroup
}

// New builds the server; it does not start cells.
func New(app *store.Store, cfg Config) (*Server, error) {
	dCtx, dCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:            cfg,
		store: app,
		ed:             cfg.Edition,
		wakeMu:         map[string]*sync.Mutex{},
		touched:        map[string]time.Time{},
		oidc:           map[int]auth.Client{},
		activeRuns:     map[string]context.CancelFunc{},
		deliveryCtx:    dCtx,
		deliveryCancel: dCancel,
	}
	secure := strings.HasPrefix(cfg.PublicURL, "https://")
	s.sess = &auth.Sessions{Key: cfg.Secret, Cookie: "cp_" + cookieSafe(cfg.Edition.Edition), Secure: secure, TTL: 14 * 24 * time.Hour}
	if cfg.Edition.Billing != nil {
		p, err := billing.New(cfg.Edition.Billing.Gateway, cfg.Edition.Billing.Mode, "/_cp/fakepay")
		if err != nil {
			return nil, err
		}
		s.pay = p
	}
	s.gw = &gateway.Gateway{Edition: cfg.Edition, Meter: meter{s}, Getenv: cfg.Getenv}
	forgeTokens := cfg.ForgeTokens
	if forgeTokens == nil {
		appAuth, err := forge.NewGitHubAppFromEnv(cfg.Getenv)
		if err != nil {
			return nil, err
		}
		if appAuth != nil {
			forgeTokens = appAuth
		}
	}
	if forgeTokens != nil {
		apiBase := strings.TrimSpace(cfg.ForgeAPIBase)
		if apiBase == "" && cfg.Getenv != nil {
			apiBase = strings.TrimSpace(cfg.Getenv("CP_GITHUB_API_BASE"))
		}
		s.forgeChecks = &forge.ChecksClient{
			Tokens:  forgeTokens,
			APIBase: apiBase,
		}
	}
	if cfg.SignalRegistry != nil {
		s.signals = cfg.SignalRegistry
	} else {
		s.signals = signals.DefaultRegistry()
	}
	if cfg.TelemetrySink != nil {
		s.telemetry = cfg.TelemetrySink
	} else {
		sink, err := telemetry.FromEnv(cfg.Getenv)
		if err != nil {
			return nil, err
		}
		s.telemetry = sink
	}
	return s, nil
}

func cookieSafe(v string) string {
	var b strings.Builder
	for _, r := range v {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// forwarded: the request came through a proxy (the edge, ngrok), so it is from the internet.
func forwarded(r *http.Request) bool {
	if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Forwarded") != "" || r.Header.Get("X-Edge-Stand") != "" {
		return true
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

// ServeGateway serves the loopback-only LLM and MCP provider gateway under /gw/.
func (s *Server) ServeGateway(w http.ResponseWriter, r *http.Request) {
	if forwarded(r) {
		http.NotFound(w, r)
		return
	}
	s.gw.ServeHTTP(w, r)
}

// ServeWebhook handles signed Forge, Signal, and payment gateway webhooks under /_cp/hooks/.
func (s *Server) ServeWebhook(w http.ResponseWriter, r *http.Request) { s.webhook(w, r) }

// ServeForgeAPI handles authenticated Forge event and CI check queries under /_cp/api/forge/.
func (s *Server) ServeForgeAPI(w http.ResponseWriter, r *http.Request) { s.forgeAPI(w, r) }

// ServeDeliveryAPI handles Delivery Line run management and human approval gates under /_cp/api/delivery/.
func (s *Server) ServeDeliveryAPI(w http.ResponseWriter, r *http.Request) { s.deliveryAPI(w, r) }

// ServeSignalsAPI handles operational signal queries under /_cp/api/signals.
func (s *Server) ServeSignalsAPI(w http.ResponseWriter, r *http.Request) { s.signalsAPI(w, r) }

// ServeContextProvidersAPI handles read-only MCP context provider CRUD under /_cp/api/context/providers.
func (s *Server) ServeContextProvidersAPI(w http.ResponseWriter, r *http.Request) { s.contextProvidersAPI(w, r) }

// ServePublished serves published static sites under /p/<slug>/.
func (s *Server) ServePublished(w http.ResponseWriter, r *http.Request) { s.published(w, r) }

// ServeUI serves the Control Plane account UI, auth endpoints, and /_cp/healthz with Same-Origin protection on POST.
func (s *Server) ServeUI(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	s.ui(w, r)
}

// ServeProxy proxies authenticated requests to the workspace's factory-server Execution Plane cell (/v1/*).
func (s *Server) ServeProxy(w http.ResponseWriter, r *http.Request) { s.proxy(w, r) }

// Store returns the underlying Entity v3 SQLite store.
func (s *Server) Store() *store.Store { return s.store }

// ServeHTTP dispatches Control Plane HTTP routes directly when Server is used standalone.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case strings.HasPrefix(p, "/gw/"):
		s.ServeGateway(w, r)
	case strings.HasPrefix(p, "/_cp/hooks/"):
		s.ServeWebhook(w, r)
	case strings.HasPrefix(p, "/_cp/api/forge/"):
		s.ServeForgeAPI(w, r)
	case strings.HasPrefix(p, "/_cp/api/delivery/"):
		s.ServeDeliveryAPI(w, r)
	case p == "/_cp/api/signals" || strings.HasPrefix(p, "/_cp/api/signals/"):
		s.ServeSignalsAPI(w, r)
	case p == "/_cp/api/context/providers" || strings.HasPrefix(p, "/_cp/api/context/providers/"):
		s.ServeContextProvidersAPI(w, r)
	case strings.HasPrefix(p, "/p/"):
		s.ServePublished(w, r)
	case p == "/_cp" || strings.HasPrefix(p, "/_cp/"):
		s.ServeUI(w, r)
	default:
		s.ServeProxy(w, r)
	}
}

// sameOrigin: a POST from our own pages (the Origin header, when sent, names this host).
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" || o == "null" {
		return r.Header.Get("Sec-Fetch-Site") == "" || r.Header.Get("Sec-Fetch-Site") == "same-origin"
	}
	u, err := url.Parse(o)
	if err != nil {
		return false
	}
	host := r.Host
	if xf := r.Header.Get("X-Forwarded-Host"); xf != "" {
		host = xf
	}
	return strings.EqualFold(u.Host, host)
}

// ---- data helpers ----

func (s *Server) user(r *http.Request) *store.Record {
	id := s.sess.User(r)
	if id == "" {
		return nil
	}
	u, err := s.store.FindByID(store.Users, id)
	if err != nil {
		return nil
	}
	return u
}

// workspace returns the user's workspace (the one they own, else the first they are a member of) and their role.
func (s *Server) workspace(u *store.Record) (*store.Record, string) {
	ms, err := s.store.FindMany(store.Members, "user = ?", "created_at ASC", 10, 0, u.ID)
	if err != nil || len(ms) == 0 {
		return nil, ""
	}
	pick := ms[0]
	for _, m := range ms {
		if m.GetString("role") == "owner" {
			pick = m
			break
		}
	}
	ws, err := s.store.FindByID(store.Workspaces, pick.GetString("workspace"))
	if err != nil {
		return nil, ""
	}
	return ws, pick.GetString("role")
}

func (s *Server) limits(ws *store.Record) edition.Limits {
	if p, ok := s.ed.Plan(ws.GetString("plan")); ok {
		return p.Limits
	}
	return edition.Limits{Cells: 1, Projects: 2, Members: 1, SleepAfterMinutes: 15}
}

func (s *Server) cellOf(wsID string) (*store.Record, error) {
	return s.store.FindFirst(store.Cells, "workspace = ?", wsID)
}

// ---- metering (the gateway's view of the data) ----

type meter struct{ s *Server }

func (m meter) Workspace(tok string) (string, bool) {
	id, ok := cells.CellOfKey(m.s.cfg.Secret, tok)
	if !ok {
		return "", false
	}
	if _, err := m.s.store.FindByID(store.Workspaces, id); err != nil {
		return "", false
	}
	m.s.touch(id)
	return id, true
}

func (m meter) Balance(ws string) (int64, error) { return ledger.Balance(m.s.store, ws) }

func (m meter) Record(ws string, u gateway.Usage) {
	r := m.s.store.NewRecord(store.Usage)
	r.Set("workspace", ws)
	r.Set("provider", u.Provider)
	r.Set("model", u.Model)
	r.Set("prompt_tokens", u.PromptTokens)
	r.Set("completion_tokens", u.CompletionTokens)
	r.Set("reported_cost_usd", u.ReportedCostUSD)
	r.Set("credits", u.Credits)
	r.Set("ms", u.Millis)
	r.Set("status", u.Status)
	if err := m.s.store.Save(r); err != nil {
		log.Printf("usage: %v", err)
		return
	}
	if u.Credits > 0 {
		if err := ledger.Add(m.s.store, ws, ledger.KindUsage, -u.Credits, "usage:"+r.ID, u.Provider+"/"+u.Model); err != nil && !errors.Is(err, ledger.ErrDuplicate) {
			log.Printf("ledger usage: %v", err)
		}
	}
}

func (s *Server) touch(wsID string) {
	s.mu.Lock()
	last := s.touched[wsID]
	now := time.Now()
	if now.Sub(last) < 30*time.Second {
		s.mu.Unlock()
		return
	}
	s.touched[wsID] = now
	s.mu.Unlock()
	if c, err := s.cellOf(wsID); err == nil {
		c.Set("last_active", store.Now())
		_ = s.store.Save(c)
	}
}

// Background runs the sleep reaper and the webhook inbox retry until ctx ends.
func (s *Server) Background(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.reap()
			s.drainInbox()
		}
	}
}

func (s *Server) reap() {
	cs, err := s.store.FindMany(store.Cells, "status = ?", "", 500, 0, "running")
	if err != nil {
		return
	}
	for _, c := range cs {
		ws, err := s.store.FindByID(store.Workspaces, c.GetString("workspace"))
		if err != nil {
			continue
		}
		after := time.Duration(max(s.limits(ws).SleepAfterMinutes, 5)) * time.Minute
		if time.Since(c.GetTime("last_active")) > after {
			if err := s.sleepCell(context.Background(), c); err == nil {
				store.AuditLog(s.store, ws.ID, "system", "cell.sleep", fmt.Sprintf("idle > %s", after))
			}
		}
	}
}
