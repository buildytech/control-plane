package web

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/buildytech/control-plane/internal/billing"
	"github.com/buildytech/control-plane/internal/ledger"
	"github.com/buildytech/control-plane/internal/store"
)

func (s *Server) buy(w http.ResponseWriter, r *http.Request, u, ws *core.Record) {
	if s.pay == nil {
		http.Error(w, "this edition has no billing", http.StatusNotFound)
		return
	}
	item := r.FormValue("item")
	kind, id, _ := strings.Cut(item, ":")
	var amount float64
	var credits int64
	var desc string
	switch kind {
	case "plan":
		p, ok := s.ed.Plan(id)
		if !ok {
			http.Error(w, "unknown plan", http.StatusBadRequest)
			return
		}
		amount, credits, desc = p.Price, p.Credits, s.ed.Branding.Name+": plan "+p.Name+" ("+p.Period+")"
	case "pack":
		p, ok := s.ed.Pack(id)
		if !ok {
			http.Error(w, "unknown pack", http.StatusBadRequest)
			return
		}
		amount, credits, desc = p.Price, p.Credits, s.ed.Branding.Name+fmt.Sprintf(": %d credits", p.Credits)
	default:
		http.Error(w, "unknown item", http.StatusBadRequest)
		return
	}
	col, _ := s.app.FindCollectionByNameOrId(store.Payments)
	rec := core.NewRecord(col)
	rec.Set("workspace", ws.Id)
	rec.Set("gateway", s.pay.Name())
	rec.Set("status", "pending")
	rec.Set("amount", amount)
	rec.Set("currency", s.ed.Billing.Currency)
	rec.Set("credits", credits)
	rec.Set("item", item)
	inv := time.Now().UnixMilli() % 2_000_000_000
	rec.Set("inv_id", inv)
	if err := s.app.Save(rec); err != nil {
		http.Error(w, "payment record: "+err.Error(), http.StatusInternalServerError)
		return
	}
	p := billing.Payment{ID: rec.Id, InvID: inv, Amount: amount, Currency: s.ed.Billing.Currency, Description: desc, Email: u.Email(), ReturnURL: s.cfg.PublicURL + "/_cp/?paid=" + rec.Id}
	url, ext, err := s.pay.Create(r.Context(), p)
	if err != nil {
		rec.Set("status", "failed")
		_ = s.app.Save(rec)
		http.Error(w, "payment gateway: "+err.Error(), http.StatusBadGateway)
		return
	}
	rec.Set("external_id", ext)
	rec.Set("confirm_url", url)
	_ = s.app.Save(rec)
	store.AuditLog(s.app, ws.Id, u.Id, "payment.create", item)
	http.Redirect(w, r, url, http.StatusSeeOther)
}

func (s *Server) paymentOf(rec *core.Record) billing.Payment {
	return billing.Payment{ID: rec.Id, InvID: int64(rec.GetInt("inv_id")), Amount: rec.GetFloat("amount"), Currency: rec.GetString("currency")}
}

var fakeTpl = template.Must(template.New("fake").Parse(`<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Test payment</title><link rel="stylesheet" href="/_cp/style.css"></head><body><main class="narrow">
<div class="banner warn">TEST MODE: no money moves. This page stands in for the {{.Gateway}} checkout and sends the gateway's own webhook format.</div>
<h1>Pay {{printf "%.2f" .Amount}} {{.Currency}}</h1><p class="muted">Payment {{.ID}} &middot; {{.Item}}</p>
<form method="post"><button class="btn">Pay (test)</button> <a class="btn ghost" href="/_cp/">Cancel</a></form></main></body></html>`))

// fakePay is the stand-in checkout of fake mode: "Pay" delivers the gateway's webhook to our own hook endpoint over
// HTTP, so the parser, the inbox and the ledger run exactly as with the real gateway.
func (s *Server) fakePay(w http.ResponseWriter, r *http.Request, u, ws *core.Record, rest string) {
	if s.pay == nil || s.pay.Live() {
		http.NotFound(w, r)
		return
	}
	_, id, _ := strings.Cut(rest, "/")
	rec, err := s.app.FindRecordById(store.Payments, id)
	if err != nil || rec.GetString("workspace") != ws.Id {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet {
		_ = fakeTpl.Execute(w, map[string]any{"Gateway": s.pay.Name(), "Amount": rec.GetFloat("amount"), "Currency": rec.GetString("currency"), "ID": rec.Id, "Item": rec.GetString("item")})
		return
	}
	ct, body, err := s.pay.FakeWebhook(s.paymentOf(rec), rec.GetString("external_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://"+s.cfg.Listen+"/_cp/hooks/"+s.pay.Name(), bytes.NewReader(body))
	req.Header.Set("Content-Type", ct)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		http.Error(w, "webhook: "+err.Error(), http.StatusBadGateway)
		return
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		http.Error(w, fmt.Sprintf("webhook answered HTTP %d", res.StatusCode), http.StatusBadGateway)
		return
	}
	http.Redirect(w, r, "/_cp/?paid="+rec.Id, http.StatusSeeOther)
}

// webhook: verify, store in the inbox (accepted), then apply; a failed apply stays in the inbox for the retry loop.
func (s *Server) webhook(w http.ResponseWriter, r *http.Request) {
	gw := strings.TrimPrefix(r.URL.Path, "/_cp/hooks/")
	switch gw {
	case "github":
		s.forgeWebhookGitHub(w, r)
		return
	case "gitlab":
		s.forgeWebhookGitLab(w, r)
		return
	}
	if strings.HasPrefix(gw, "signals/") {
		s.signalWebhook(w, r, strings.TrimPrefix(gw, "signals/"))
		return
	}
	if s.pay == nil || gw != s.pay.Name() || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	if !s.pay.Live() && forwarded(r) { // fake mode: only our own stand-in checkout may deliver events
		http.Error(w, "test mode accepts webhooks from this machine only", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read", http.StatusBadRequest)
		return
	}
	ev, err := s.pay.Parse(r.Context(), r, body)
	if err != nil {
		log.Printf("webhook %s: %v", gw, err)
		http.Error(w, "rejected", http.StatusBadRequest)
		return
	}
	col, _ := s.app.FindCollectionByNameOrId(store.Inbox)
	in, err := s.app.FindFirstRecordByFilter(store.Inbox, "event_id = {:e}", dbx.Params{"e": ev.EventID})
	if err != nil {
		in = core.NewRecord(col)
		in.Set("gateway", gw)
		in.Set("event_id", ev.EventID)
		in.Set("payload", map[string]any{"paymentId": ev.PaymentID, "status": ev.Status, "amount": ev.Amount, "currency": ev.Currency})
		if err := s.app.Save(in); err != nil {
			http.Error(w, "inbox", http.StatusInternalServerError)
			return
		}
	}
	if !in.GetBool("processed") {
		s.apply(in, ev)
	}
	s.pay.Ack(w, ev)
}

func (s *Server) apply(in *core.Record, ev billing.Event) {
	err := s.applyEvent(ev)
	if err != nil {
		in.Set("error", err.Error())
	} else {
		in.Set("processed", true)
		in.Set("error", "")
	}
	_ = s.app.Save(in)
}

func (s *Server) applyEvent(ev billing.Event) error {
	rec, err := s.app.FindRecordById(store.Payments, ev.PaymentID)
	if err != nil {
		return fmt.Errorf("unknown payment %s", ev.PaymentID)
	}
	switch ev.Status {
	case "canceled":
		if rec.GetString("status") == "pending" {
			rec.Set("status", "canceled")
			return s.app.Save(rec)
		}
		return nil
	case "succeeded":
	default:
		return nil
	}
	if ev.Amount+0.005 < rec.GetFloat("amount") {
		return fmt.Errorf("paid %.2f, expected %.2f", ev.Amount, rec.GetFloat("amount"))
	}
	wsID := rec.GetString("workspace")
	item := rec.GetString("item")
	kind := ledger.KindPurchase
	if strings.HasPrefix(item, "plan:") {
		kind = ledger.KindPlan
	}
	if err := ledger.Add(s.app, wsID, kind, int64(rec.GetFloat("credits")), "pay:"+rec.Id, item); err != nil && !errors.Is(err, ledger.ErrDuplicate) {
		return err
	}
	if kind == ledger.KindPlan {
		if ws, err := s.app.FindRecordById(store.Workspaces, wsID); err == nil {
			ws.Set("plan", strings.TrimPrefix(item, "plan:"))
			_ = s.app.Save(ws)
		}
	}
	rec.Set("status", "paid")
	if err := s.app.Save(rec); err != nil {
		return err
	}
	store.AuditLog(s.app, wsID, "gateway:"+rec.GetString("gateway"), "payment.paid", item)
	return nil
}

func (s *Server) drainInbox() {
	rs, err := s.app.FindRecordsByFilter(store.Inbox, "processed = false", "created", 100, 0)
	if err != nil {
		return
	}
	for _, in := range rs {
		p := in.Get("payload")
		var m map[string]any
		switch v := p.(type) {
		case map[string]any:
			m = v
		default:
			_ = in.UnmarshalJSONField("payload", &m)
		}
		ev := billing.Event{EventID: in.GetString("event_id")}
		ev.PaymentID, _ = m["paymentId"].(string)
		ev.Status, _ = m["status"].(string)
		ev.Amount, _ = m["amount"].(float64)
		s.apply(in, ev)
	}
}
