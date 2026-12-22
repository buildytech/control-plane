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

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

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

// Config is everything the server needs besides the PocketBase app.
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
	DeliveryExecutor  func(ctx context.Context, ws *core.Record) (delivery.Executor, error) // optional executor factory (defaults to waking the workspace cell)
	SignalRegistry    *signals.Registry // optional signal adapter registry (defaults to signals.DefaultRegistry())
	SignalMinSeverity string            // optional minimum severity for signal remediation (defaults to CP_SIGNAL_MIN_SEVERITY or "high")
	TelemetrySink     telemetry.Sink    // optional neutral lifecycle telemetry sink (defaults to telemetry.FromEnv)
}

// Server is the control plane.
type Server struct {
	cfg  Config
	app  core.App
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
func New(app core.App, cfg Config) (*Server, error) {
	dCtx, dCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:            cfg,
		app:            app,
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

// Register mounts the routes on the PocketBase router.
func (s *Server) Register(se *core.ServeEvent) {
	h := http.HandlerFunc(s.ServeHTTP)
	se.Router.Any("/{path...}", func(e *core.RequestEvent) error { h(e.Response, e.Request); return nil })
	// The PocketBase admin UI and API are for operators on the machine itself, never through the public edge.
	se.Router.BindFunc(func(e *core.RequestEvent) error {
		p := e.Request.URL.Path
		if forwarded(e.Request) && (strings.HasPrefix(p, "/_/") || p == "/_" || strings.HasPrefix(p, "/api/")) {
			http.NotFound(e.Response, e.Request)
			return nil
		}
		return e.Next()
	})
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

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case strings.HasPrefix(p, "/gw/"):
		if forwarded(r) {
			http.NotFound(w, r)
			return
		}
		s.gw.ServeHTTP(w, r)
	case strings.HasPrefix(p, "/_cp/hooks/"):
		s.webhook(w, r)
	case strings.HasPrefix(p, "/_cp/api/forge/"):
		s.forgeAPI(w, r)
	case strings.HasPrefix(p, "/_cp/api/delivery/"):
		s.deliveryAPI(w, r)
	case p == "/_cp/api/signals" || strings.HasPrefix(p, "/_cp/api/signals/"):
		s.signalsAPI(w, r)
	case p == "/_cp/api/context/providers" || strings.HasPrefix(p, "/_cp/api/context/providers/"):
		s.contextProvidersAPI(w, r)
	case strings.HasPrefix(p, "/p/"):
		s.published(w, r)
	case p == "/_cp" || strings.HasPrefix(p, "/_cp/"):
		if r.Method == http.MethodPost && !sameOrigin(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		s.ui(w, r)
	default:
		s.proxy(w, r)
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

func (s *Server) user(r *http.Request) *core.Record {
	id := s.sess.User(r)
	if id == "" {
		return nil
	}
	u, err := s.app.FindRecordById(store.Users, id)
	if err != nil {
		return nil
	}
	return u
}

// workspace returns the user's workspace (the one they own, else the first they are a member of) and their role.
func (s *Server) workspace(u *core.Record) (*core.Record, string) {
	ms, err := s.app.FindRecordsByFilter(store.Members, "user = {:u}", "created", 10, 0, dbx.Params{"u": u.Id})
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
	ws, err := s.app.FindRecordById(store.Workspaces, pick.GetString("workspace"))
	if err != nil {
		return nil, ""
	}
	return ws, pick.GetString("role")
}

func (s *Server) limits(ws *core.Record) edition.Limits {
	if p, ok := s.ed.Plan(ws.GetString("plan")); ok {
		return p.Limits
	}
	return edition.Limits{Cells: 1, Projects: 2, Members: 1, SleepAfterMinutes: 15}
}

func (s *Server) cellOf(wsID string) (*core.Record, error) {
	return s.app.FindFirstRecordByFilter(store.Cells, "workspace = {:w}", dbx.Params{"w": wsID})
}

// ---- metering (the gateway's view of the data) ----

type meter struct{ s *Server }

func (m meter) Workspace(tok string) (string, bool) {
	id, ok := cells.CellOfKey(m.s.cfg.Secret, tok)
	if !ok {
		return "", false
	}
	if _, err := m.s.app.FindRecordById(store.Workspaces, id); err != nil {
		return "", false
	}
	m.s.touch(id)
	return id, true
}

func (m meter) Balance(ws string) (int64, error) { return ledger.Balance(m.s.app, ws) }

func (m meter) Record(ws string, u gateway.Usage) {
	col, err := m.s.app.FindCollectionByNameOrId(store.Usage)
	if err != nil {
		return
	}
	r := core.NewRecord(col)
	r.Set("workspace", ws)
	r.Set("provider", u.Provider)
	r.Set("model", u.Model)
	r.Set("prompt_tokens", u.PromptTokens)
	r.Set("completion_tokens", u.CompletionTokens)
	r.Set("reported_cost_usd", u.ReportedCostUSD)
	r.Set("credits", u.Credits)
	r.Set("ms", u.Millis)
	r.Set("status", u.Status)
	if err := m.s.app.Save(r); err != nil {
		log.Printf("usage: %v", err)
		return
	}
	if u.Credits > 0 {
		if err := ledger.Add(m.s.app, ws, ledger.KindUsage, -u.Credits, "usage:"+r.Id, u.Provider+"/"+u.Model); err != nil && !errors.Is(err, ledger.ErrDuplicate) {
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
		_ = s.app.Save(c)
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
	cs, err := s.app.FindRecordsByFilter(store.Cells, "status = 'running'", "", 500, 0)
	if err != nil {
		return
	}
	for _, c := range cs {
		ws, err := s.app.FindRecordById(store.Workspaces, c.GetString("workspace"))
		if err != nil {
			continue
		}
		after := time.Duration(max(s.limits(ws).SleepAfterMinutes, 5)) * time.Minute
		if time.Since(c.GetDateTime("last_active").Time()) > after {
			if err := s.sleepCell(context.Background(), c); err == nil {
				store.AuditLog(s.app, ws.Id, "system", "cell.sleep", fmt.Sprintf("idle > %s", after))
			}
		}
	}
}
