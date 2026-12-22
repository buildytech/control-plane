package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"


	"github.com/buildytech/control-plane/internal/auth"
	"github.com/buildytech/control-plane/internal/ledger"
	"github.com/buildytech/control-plane/internal/license"
	"github.com/buildytech/control-plane/internal/store"
)

// HashInvite is how invite codes are stored (sha256 hex; the code itself is shown once by the CLI).
func HashInvite(code string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(code)))
	return hex.EncodeToString(sum[:])
}

func (s *Server) moderated() bool {
	a := s.ed.Access
	return a != nil && (a.PreviewModeration == "manual" || a.Questionnaire)
}

func (s *Server) inviteOnly() bool { return s.ed.Access != nil && s.ed.Access.Signup == "invite" }

func (s *Server) ui(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/_cp"), "/")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	switch {
	case p == "style.css":
		w.Header().Set("Content-Type", "text/css")
		w.Header().Set("Cache-Control", "max-age=300")
		_, _ = w.Write([]byte(css))
		return
	case p == "healthz":
		w.Header().Set("Content-Type", "application/json")
		l := s.cfg.License
		_, _ = w.Write([]byte(`{"ok":true,"edition":` + strconv.Quote(s.ed.Edition) + `,"profile":` + strconv.Quote(s.ed.Profile) +
			`,"license":{"tier":` + strconv.Quote(l.Tier) + `,"base":` + strconv.FormatBool(l.Base) + `,"maxUsers":` + strconv.Itoa(l.MaxUsers) +
			`,"test":` + strconv.FormatBool(l.Test) + `}}`))
		return
	case strings.HasPrefix(p, "legal/"):
		s.legal(w, r, strings.TrimPrefix(p, "legal/"))
		return
	case p == "login-link":
		s.loginLink(w, r)
		return
	case p == "login" && r.Method == http.MethodPost:
		s.login(w, r)
		return
	case p == "signup" && r.Method == http.MethodPost:
		s.signup(w, r)
		return
	case p == "logout" && r.Method == http.MethodPost:
		s.sess.Clear(w)
		http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
		return
	case strings.HasPrefix(p, "oidc/"):
		s.oidcRoute(w, r, strings.TrimPrefix(p, "oidc/"))
		return
	}
	u := s.user(r)
	if u == nil {
		if p != "" {
			http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
			return
		}
		s.render(w, "signin", s.base(r, nil, nil, ""))
		return
	}
	ws, role := s.workspace(u)
	if ws == nil {
		http.Error(w, "no workspace", http.StatusForbidden)
		return
	}
	if p == "apply" {
		s.apply1(w, r, u, ws)
		return
	}
	if p == "account/export" {
		s.export(w, u, ws)
		return
	}
	if r.Method == http.MethodGet && p == "" {
		s.dashboard(w, r, u, ws, role)
		return
	}
	if strings.HasPrefix(p, "fakepay/") {
		s.fakePay(w, r, u, ws, strings.TrimPrefix(p, "fakepay/"))
		return
	}
	if r.Method != http.MethodPost && p != "open" {
		http.NotFound(w, r)
		return
	}
	if p == "account/delete" {
		s.deleteAccount(w, r, u, ws, role)
		return
	}
	if ws.GetString("status") != "active" {
		s.flash(w, r, "Your application is waiting for review: this action opens after approval.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	switch {
	case p == "buy":
		s.buy(w, r, u, ws)
	case p == "projects":
		s.createProject(ctx, w, r, u, ws)
	case strings.HasPrefix(p, "projects/") && strings.HasSuffix(p, "/publish"):
		s.publishProject(w, r, u, ws, strings.TrimSuffix(strings.TrimPrefix(p, "projects/"), "/publish"))
	case p == "open":
		if _, err := s.wake(ctx, ws); err != nil {
			s.flash(w, r, "Could not wake the workspace: "+err.Error())
			return
		}
		store.AuditLog(s.store, ws.ID, u.ID, "cell.open", "")
		http.Redirect(w, r, "/v1/host/hello", http.StatusSeeOther)
	case p == "cell/sleep":
		if c, err := s.cellOf(ws.ID); err == nil {
			_ = s.sleepCell(ctx, c)
			store.AuditLog(s.store, ws.ID, u.ID, "cell.sleep", "manual")
		}
		http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
	case p == "cell/wake":
		if _, err := s.wake(ctx, ws); err != nil {
			s.flash(w, r, "Could not wake the workspace: "+err.Error())
			return
		}
		http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
	case p == "members":
		s.addMember(w, r, u, ws, role)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) flash(w http.ResponseWriter, r *http.Request, msg string) {
	http.Redirect(w, r, "/_cp/?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

type page struct {
	Ed                   any
	Name, Profile, Brand string
	User                 *store.Record
	WS                   *store.Record
	Msg                  string
	Data                 map[string]any
	InviteOnly           bool
	LocalAuth           bool
	Issuers              []string
	Legal                []legalLink
	License              license.Effective
}

type legalLink struct{ ID, Title string }

func (s *Server) base(r *http.Request, u, ws *store.Record, _ string) page {
	pg := page{Ed: s.ed, Name: s.ed.Edition, Profile: s.ed.Profile, User: u, WS: ws, Msg: r.URL.Query().Get("msg"), Data: map[string]any{}, InviteOnly: s.inviteOnly()}
	if s.ed.Branding != nil {
		pg.Brand = s.ed.Branding.Name
	}
	if s.ed.Auth != nil {
		pg.LocalAuth = s.ed.Auth.Kind == "local"
		for _, is := range s.ed.Auth.Issuers {
			l := is.Label
			if l == "" {
				l = is.Issuer
			}
			pg.Issuers = append(pg.Issuers, l)
		}
	}
	pg.Legal = s.legalLinks()
	pg.License = s.cfg.License
	return pg
}

func (s *Server) render(w http.ResponseWriter, name string, pg page) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tpl.ExecuteTemplate(w, name, pg); err != nil {
		fmt.Fprintf(w, "template: %v", err)
	}
}

// ---- sign-in (local Entity adapter) ----

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if s.ed.Auth == nil || s.ed.Auth.Kind != "local" || !sameOrigin(r) {
		http.NotFound(w, r)
		return
	}
	u, err := s.store.FindUserByEmail(strings.TrimSpace(r.FormValue("email")))
	if err != nil || !u.ValidatePassword(r.FormValue("password")) {
		time.Sleep(400 * time.Millisecond)
		s.flash(w, r, "Wrong email or password.")
		return
	}
	s.sess.Set(w, u.ID)
	store.AuditLog(s.store, "", u.ID, "auth.login", "local")
	http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
}

func (s *Server) checkInvite(code string) (*store.Record, error) {
	if !s.inviteOnly() {
		return nil, nil
	}
	inv, err := s.store.FindFirst(store.Invites, "code_hash = ? AND used_by = ''", HashInvite(code))
	if err != nil {
		return nil, errors.New("this invite code is not valid (or was used)")
	}
	return inv, nil
}

func (s *Server) signup(w http.ResponseWriter, r *http.Request) {
	if s.ed.Auth == nil || s.ed.Auth.Kind != "local" || !sameOrigin(r) {
		http.NotFound(w, r)
		return
	}
	email, pw, name := strings.TrimSpace(r.FormValue("email")), r.FormValue("password"), strings.TrimSpace(r.FormValue("name"))
	if r.FormValue("consent") != "yes" {
		s.flash(w, r, "Please accept the terms and the personal data policy.")
		return
	}
	if len(pw) < 10 {
		s.flash(w, r, "The password needs at least 10 characters.")
		return
	}
	inv, err := s.checkInvite(r.FormValue("invite"))
	if err != nil {
		s.flash(w, r, err.Error())
		return
	}
	if _, err := s.store.FindUserByEmail(email); err == nil {
		s.flash(w, r, "This email has an account: sign in.")
		return
	}
	u, err := s.newUser(email, name, pw, inv)
	if err != nil {
		s.flash(w, r, "Sign-up failed: "+err.Error())
		return
	}
	s.sess.Set(w, u.ID)
	http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
}

// newUser creates the user, their workspace (pending under moderation) and the owner membership in one transaction.
func (s *Server) newUser(email, name, password string, inv *store.Record) (*store.Record, error) {
	var out *store.Record
	err := s.store.RunInTransaction(func(tx *store.Store) error {
		// The license limits the users of the installation (ADR 0004): regular and base mode allow one, the owner.
		n, err := tx.Count(store.Users, "")
		if err != nil {
			return err
		}
		if !s.cfg.License.AllowsAnotherUser(int(n)) {
			return ErrLicenseUsers{Max: s.cfg.License.MaxUsers, Base: s.cfg.License.Base}
		}
		u := tx.NewRecord(store.Users)
		u.SetEmail(email)
		u.SetPassword(password)
		u.Set("name", name)
		if err := tx.Save(u); err != nil {
			return err
		}
		ws := tx.NewRecord(store.Workspaces)
		wsName := name
		if wsName == "" {
			wsName, _, _ = strings.Cut(email, "@")
		}
		ws.Set("name", wsName)
		ws.Set("owner", u.ID)
		st := "active"
		if s.moderated() && (inv == nil || !inv.GetBool("approved")) { // an operator's pre-approved invite skips review
			st = "pending"
		}
		ws.Set("status", st)
		if err := tx.Save(ws); err != nil {
			return err
		}
		m := tx.NewRecord(store.Members)
		m.Set("workspace", ws.ID)
		m.Set("user", u.ID)
		m.Set("role", "owner")
		if err := tx.Save(m); err != nil {
			return err
		}
		if inv != nil {
			inv.Set("used_by", u.ID)
			if err := tx.Save(inv); err != nil {
				return err
			}
		}
		out = u
		return nil
	})
	if err == nil {
		store.AuditLog(s.store, "", out.ID, "auth.signup", s.ed.Auth.Kind)
	}
	return out, err
}

// ErrLicenseUsers: the license allows no more users.
type ErrLicenseUsers struct {
	Max  int
	Base bool
}

func (e ErrLicenseUsers) Error() string {
	if e.Base {
		return fmt.Sprintf("this installation runs without a valid license (base mode) and allows %d user", e.Max)
	}
	return fmt.Sprintf("the license of this installation (regular) allows %d user; more users need the extended license", e.Max)
}

// ---- questionnaire (manual moderation) ----

func (s *Server) application(u *store.Record) *store.Record {
	a, err := s.store.FindFirst(store.Applications, "user = ?", u.ID)
	if err != nil {
		return nil
	}
	return a
}

func (s *Server) apply1(w http.ResponseWriter, r *http.Request, u, ws *store.Record) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
		return
	}
	a := s.application(u)
	if a == nil {
		a = s.store.NewRecord(store.Applications)
		a.Set("user", u.ID)
	}
	a.Set("about", trim(r.FormValue("about"), 1500))
	a.Set("goal", trim(r.FormValue("goal"), 1500))
	a.Set("status", "submitted")
	if err := s.store.Save(a); err != nil {
		s.flash(w, r, "Could not save: "+err.Error())
		return
	}
	store.AuditLog(s.store, ws.ID, u.ID, "application.submit", "")
	s.flash(w, r, "Thank you. We review applications by hand and will write to you.")
}

func trim(v string, n int) string {
	v = strings.TrimSpace(v)
	if len(v) > n {
		return v[:n]
	}
	return v
}

// Approve activates a user's workspace (operator CLI: control-plane approve <email>).
func Approve(app *store.Store, email string) error {
	u, err := app.FindUserByEmail(email)
	if err != nil {
		return fmt.Errorf("no user %s", email)
	}
	ms, err := app.FindMany(store.Members, "user = ? AND role = 'owner'", "", 10, 0, u.ID)
	if err != nil || len(ms) == 0 {
		return errors.New("the user owns no workspace")
	}
	for _, m := range ms {
		ws, err := app.FindByID(store.Workspaces, m.GetString("workspace"))
		if err != nil {
			continue
		}
		ws.Set("status", "active")
		if err := app.Save(ws); err != nil {
			return err
		}
		store.AuditLog(app, ws.ID, "operator", "workspace.approve", "")
	}
	if a, err := app.FindFirst(store.Applications, "user = ?", u.ID); err == nil {
		a.Set("status", "approved")
		_ = app.Save(a)
	}
	return nil
}

// ---- dashboard ----

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request, u, ws *store.Record, role string) {
	pg := s.base(r, u, ws, "")
	bal, _ := ledger.Balance(s.store, ws.ID)
	pg.Data["Balance"] = bal
	pg.Data["Role"] = role
	pg.Data["Plan"] = ws.GetString("plan")
	pg.Data["Limits"] = s.limits(ws)
	pg.Data["Active"] = ws.GetString("status") == "active"
	pg.Data["Application"] = s.application(u)
	pg.Data["Questionnaire"] = s.ed.Access != nil && s.ed.Access.Questionnaire
	pg.Data["Plans"] = s.ed.Plans
	pg.Data["Packs"] = s.ed.CreditPacks
	if s.ed.Billing != nil {
		pg.Data["Currency"] = s.ed.Billing.Currency
		pg.Data["BillingMode"] = s.ed.Billing.Mode
		pg.Data["Gateway"] = s.ed.Billing.Gateway
	}
	pg.Data["Templates"] = s.ed.Templates
	prs, _ := s.store.FindMany(store.Projects, "workspace = ?", "created_at DESC", 100, 0, ws.ID)
	pg.Data["Projects"] = prs
	if c, err := s.cellOf(ws.ID); err == nil {
		pg.Data["Cell"] = c
	}
	hist, _ := ledger.History(s.store, ws.ID, 12)
	pg.Data["Ledger"] = hist
	us, _ := s.store.FindMany(store.Usage, "workspace = ?", "created_at DESC", 8, 0, ws.ID)
	pg.Data["Usage"] = us
	var tot struct {
		P float64 `db:"p"`
		C float64 `db:"c"`
		N int     `db:"n"`
	}
	_ = s.store.DB().QueryRow("SELECT COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(completion_tokens),0), COUNT(*) FROM usage WHERE workspace = ?", ws.ID).Scan(&tot.P, &tot.C, &tot.N)
	pg.Data["UsageTotal"] = tot
	ms, _ := s.store.FindMany(store.Members, "workspace = ?", "created_at ASC", 50, 0, ws.ID)
	var mem []map[string]string
	for _, m := range ms {
		if mu, err := s.store.FindByID(store.Users, m.GetString("user")); err == nil {
			mem = append(mem, map[string]string{"Email": mu.Email(), "Role": m.GetString("role")})
		}
	}
	pg.Data["Members"] = mem
	pays, _ := s.store.FindMany(store.Payments, "workspace = ?", "created_at DESC", 6, 0, ws.ID)
	pg.Data["Payments"] = pays
	aud, _ := s.store.FindMany(store.Audit, "workspace_id = ?", "created_at DESC", 10, 0, ws.ID)
	pg.Data["Audit"] = aud
	s.render(w, "dashboard", pg)
}

func (s *Server) createProject(ctx context.Context, w http.ResponseWriter, r *http.Request, u, ws *store.Record) {
	name, tmpl := trim(r.FormValue("name"), 80), r.FormValue("template")
	ok := false
	for _, t := range s.ed.Templates {
		ok = ok || t == tmpl
	}
	if !ok || name == "" {
		s.flash(w, r, "Pick a name and a template of this edition.")
		return
	}
	n, _ := s.store.Count(store.Projects, "workspace = ?", ws.ID)
	if lim := s.limits(ws).Projects; lim > 0 && int(n) >= lim {
		s.flash(w, r, fmt.Sprintf("Your plan allows %d projects.", lim))
		return
	}
	c, err := s.wake(ctx, ws)
	if err != nil {
		s.flash(w, r, "Could not wake the workspace: "+err.Error())
		return
	}
	wsID, err := s.client(c).CreateWorkspace(ctx, name)
	if err != nil || wsID == "" {
		s.flash(w, r, fmt.Sprintf("The workspace could not create the project: %v", err))
		return
	}
	pr := s.store.NewRecord(store.Projects)
	pr.Set("workspace", ws.ID)
	pr.Set("name", name)
	pr.Set("template", tmpl)
	pr.Set("cell_project_id", wsID)
	if err := s.store.Save(pr); err != nil {
		s.flash(w, r, err.Error())
		return
	}
	store.AuditLog(s.store, ws.ID, u.ID, "project.create", tmpl)
	s.flash(w, r, "Project "+name+" created. Open the workspace to build it with the agent.")
}

func (s *Server) publishProject(w http.ResponseWriter, r *http.Request, u, ws *store.Record, id string) {
	pr, err := s.store.FindByID(store.Projects, id)
	if err != nil || pr.GetString("workspace") != ws.ID {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	defer cancel()
	slug, err := s.publish(ctx, ws, pr)
	if err != nil {
		s.flash(w, r, "Publish failed: "+err.Error())
		return
	}
	store.AuditLog(s.store, ws.ID, u.ID, "project.publish", slug)
	s.flash(w, r, "Published at /p/"+slug+"/")
}

func (s *Server) addMember(w http.ResponseWriter, r *http.Request, u, ws *store.Record, role string) {
	if role != "owner" {
		s.flash(w, r, "Only the owner adds members.")
		return
	}
	n, _ := s.store.Count(store.Members, "workspace = ?", ws.ID)
	if lim := s.limits(ws).Members; lim > 0 && int(n) >= lim {
		s.flash(w, r, fmt.Sprintf("Your plan allows %d members.", lim))
		return
	}
	mu, err := s.store.FindUserByEmail(strings.TrimSpace(r.FormValue("email")))
	if err != nil {
		s.flash(w, r, "The member needs an account first (they sign up, then you add their email).")
		return
	}
	m := s.store.NewRecord(store.Members)
	m.Set("workspace", ws.ID)
	m.Set("user", mu.ID)
	m.Set("role", "member")
	if err := s.store.Save(m); err != nil {
		s.flash(w, r, "Could not add: "+err.Error())
		return
	}
	store.AuditLog(s.store, ws.ID, u.ID, "member.add", mu.ID)
	s.flash(w, r, "Member added.")
}

// ---- account: export and deletion (data subject rights) ----

func recs(rs []*store.Record, fields ...string) []map[string]any {
	out := []map[string]any{}
	for _, r := range rs {
		m := map[string]any{"id": r.ID, "created": r.GetString("created_at")}
		for _, f := range fields {
			m[f] = r.Get(f)
		}
		out = append(out, m)
	}
	return out
}

func (s *Server) export(w http.ResponseWriter, u, ws *store.Record) {
	prs, _ := s.store.FindMany(store.Projects, "workspace = ?", "created_at ASC", 0, 0, ws.ID)
	led, _ := s.store.FindMany(store.Ledger, "workspace = ?", "created_at ASC", 0, 0, ws.ID)
	pays, _ := s.store.FindMany(store.Payments, "workspace = ?", "created_at ASC", 0, 0, ws.ID)
	us, _ := s.store.FindMany(store.Usage, "workspace = ?", "created_at ASC", 0, 0, ws.ID)
	out := map[string]any{
		"exportedAt": time.Now().UTC().Format(time.RFC3339),
		"user":       map[string]any{"id": u.ID, "email": u.Email(), "name": u.GetString("name"), "created": u.GetString("created_at")},
		"workspace":  map[string]any{"id": ws.ID, "name": ws.GetString("name"), "plan": ws.GetString("plan"), "status": ws.GetString("status")},
		"projects":   recs(prs, "name", "template", "published_slug"),
		"ledger":     recs(led, "kind", "amount", "ref", "note"),
		"payments":   recs(pays, "gateway", "status", "amount", "currency", "credits", "item"),
		"usage":      recs(us, "provider", "model", "prompt_tokens", "completion_tokens", "credits"),
		"note":       "Project files: open the workspace and download each project as a ZIP (Studio: Export).",
	}
	if a := s.application(u); a != nil {
		out["application"] = map[string]any{"about": a.GetString("about"), "goal": a.GetString("goal"), "status": a.GetString("status")}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="account-export.json"`)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request, u, ws *store.Record, role string) {
	if r.FormValue("confirm") != u.Email() {
		s.flash(w, r, "Type your email to confirm the deletion.")
		return
	}
	if role == "owner" {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = s.cfg.Driver.Delete(ctx, ws.ID)
		prs, _ := s.store.FindMany(store.Projects, "workspace = ?", "", 0, 0, ws.ID)
		for _, p := range prs {
			if sl := p.GetString("published_slug"); sl != "" {
				_ = os.RemoveAll(s.publishedDir(sl))
			}
		}
	}
	store.AuditLog(s.store, ws.ID, "user", "account.delete", "")
	if err := s.store.Delete(u); err != nil { // cascades: memberships, the owned workspace and its records
		s.flash(w, r, "Deletion failed: "+err.Error())
		return
	}
	s.sess.Clear(w)
	http.Redirect(w, r, "/_cp/?msg="+url.QueryEscape("Your account and its data were deleted."), http.StatusSeeOther)
}

var _ = auth.RandomString
