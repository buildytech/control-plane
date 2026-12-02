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

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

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
		c, err := s.wake(ctx, ws)
		if err != nil {
			s.flash(w, r, "Could not wake the workspace: "+err.Error())
			return
		}
		t, err := s.client(c).Ticket(ctx)
		if err != nil {
			s.flash(w, r, "Could not sign in to the workspace: "+err.Error())
			return
		}
		store.AuditLog(s.app, ws.Id, u.Id, "cell.open", "")
		http.Redirect(w, r, "/auth/session?"+url.Values{"ticket": {t}, "next": {"/"}}.Encode(), http.StatusSeeOther)
	case p == "cell/sleep":
		if c, err := s.cellOf(ws.Id); err == nil {
			_ = s.sleepCell(ctx, c)
			store.AuditLog(s.app, ws.Id, u.Id, "cell.sleep", "manual")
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
	User                 *core.Record
	WS                   *core.Record
	Msg                  string
	Data                 map[string]any
	InviteOnly           bool
	Pocketbase           bool
	Issuers              []string
	Legal                []legalLink
	License              license.Effective
}

type legalLink struct{ ID, Title string }

func (s *Server) base(r *http.Request, u, ws *core.Record, _ string) page {
	pg := page{Ed: s.ed, Name: s.ed.Edition, Profile: s.ed.Profile, User: u, WS: ws, Msg: r.URL.Query().Get("msg"), Data: map[string]any{}, InviteOnly: s.inviteOnly()}
	if s.ed.Branding != nil {
		pg.Brand = s.ed.Branding.Name
	}
	if s.ed.Auth != nil {
		pg.Pocketbase = s.ed.Auth.Kind == "pocketbase"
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

// ---- sign-in (pocketbase adapter) ----

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if s.ed.Auth == nil || s.ed.Auth.Kind != "pocketbase" || !sameOrigin(r) {
		http.NotFound(w, r)
		return
	}
	u, err := s.app.FindAuthRecordByEmail(store.Users, strings.TrimSpace(r.FormValue("email")))
	if err != nil || !u.ValidatePassword(r.FormValue("password")) {
		time.Sleep(400 * time.Millisecond)
		s.flash(w, r, "Wrong email or password.")
		return
	}
	s.sess.Set(w, u.Id)
	store.AuditLog(s.app, "", u.Id, "auth.login", "pocketbase")
	http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
}

func (s *Server) checkInvite(code string) (*core.Record, error) {
	if !s.inviteOnly() {
		return nil, nil
	}
	inv, err := s.app.FindFirstRecordByFilter(store.Invites, "code_hash = {:h} && used_by = ''", dbx.Params{"h": HashInvite(code)})
	if err != nil {
		return nil, errors.New("this invite code is not valid (or was used)")
	}
	return inv, nil
}

func (s *Server) signup(w http.ResponseWriter, r *http.Request) {
	if s.ed.Auth == nil || s.ed.Auth.Kind != "pocketbase" || !sameOrigin(r) {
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
	if _, err := s.app.FindAuthRecordByEmail(store.Users, email); err == nil {
		s.flash(w, r, "This email has an account: sign in.")
		return
	}
	u, err := s.newUser(email, name, pw, inv)
	if err != nil {
		s.flash(w, r, "Sign-up failed: "+err.Error())
		return
	}
	s.sess.Set(w, u.Id)
	http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
}

// newUser creates the user, their workspace (pending under moderation) and the owner membership in one transaction.
func (s *Server) newUser(email, name, password string, inv *core.Record) (*core.Record, error) {
	var out *core.Record
	err := s.app.RunInTransaction(func(tx core.App) error {
		ucol, err := tx.FindCollectionByNameOrId(store.Users)
		if err != nil {
			return err
		}
		// The license limits the users of the installation (ADR 0004): regular and base mode allow one, the owner.
		n, err := tx.CountRecords(store.Users)
		if err != nil {
			return err
		}
		if !s.cfg.License.AllowsAnotherUser(int(n)) {
			return ErrLicenseUsers{Max: s.cfg.License.MaxUsers, Base: s.cfg.License.Base}
		}
		u := core.NewRecord(ucol)
		u.SetEmail(email)
		u.SetPassword(password)
		u.Set("name", name)
		if err := tx.Save(u); err != nil {
			return err
		}
		wcol, _ := tx.FindCollectionByNameOrId(store.Workspaces)
		ws := core.NewRecord(wcol)
		wsName := name
		if wsName == "" {
			wsName, _, _ = strings.Cut(email, "@")
		}
		ws.Set("name", wsName)
		ws.Set("owner", u.Id)
		st := "active"
		if s.moderated() && (inv == nil || !inv.GetBool("approved")) { // an operator's pre-approved invite skips review
			st = "pending"
		}
		ws.Set("status", st)
		if err := tx.Save(ws); err != nil {
			return err
		}
		mcol, _ := tx.FindCollectionByNameOrId(store.Members)
		m := core.NewRecord(mcol)
		m.Set("workspace", ws.Id)
		m.Set("user", u.Id)
		m.Set("role", "owner")
		if err := tx.Save(m); err != nil {
			return err
		}
		if inv != nil {
			inv.Set("used_by", u.Id)
			if err := tx.Save(inv); err != nil {
				return err
			}
		}
		out = u
		return nil
	})
	if err == nil {
		store.AuditLog(s.app, "", out.Id, "auth.signup", s.ed.Auth.Kind)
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

func (s *Server) application(u *core.Record) *core.Record {
	a, err := s.app.FindFirstRecordByFilter(store.Applications, "user = {:u}", dbx.Params{"u": u.Id})
	if err != nil {
		return nil
	}
	return a
}

func (s *Server) apply1(w http.ResponseWriter, r *http.Request, u, ws *core.Record) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/_cp/", http.StatusSeeOther)
		return
	}
	a := s.application(u)
	if a == nil {
		col, _ := s.app.FindCollectionByNameOrId(store.Applications)
		a = core.NewRecord(col)
		a.Set("user", u.Id)
	}
	a.Set("about", trim(r.FormValue("about"), 1500))
	a.Set("goal", trim(r.FormValue("goal"), 1500))
	a.Set("status", "submitted")
	if err := s.app.Save(a); err != nil {
		s.flash(w, r, "Could not save: "+err.Error())
		return
	}
	store.AuditLog(s.app, ws.Id, u.Id, "application.submit", "")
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
func Approve(app core.App, email string) error {
	u, err := app.FindAuthRecordByEmail(store.Users, email)
	if err != nil {
		return fmt.Errorf("no user %s", email)
	}
	ms, err := app.FindRecordsByFilter(store.Members, "user = {:u} && role = 'owner'", "", 10, 0, dbx.Params{"u": u.Id})
	if err != nil || len(ms) == 0 {
		return errors.New("the user owns no workspace")
	}
	for _, m := range ms {
		ws, err := app.FindRecordById(store.Workspaces, m.GetString("workspace"))
		if err != nil {
			continue
		}
		ws.Set("status", "active")
		if err := app.Save(ws); err != nil {
			return err
		}
		store.AuditLog(app, ws.Id, "operator", "workspace.approve", "")
	}
	if a, err := app.FindFirstRecordByFilter(store.Applications, "user = {:u}", dbx.Params{"u": u.Id}); err == nil {
		a.Set("status", "approved")
		_ = app.Save(a)
	}
	return nil
}

// ---- dashboard ----

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request, u, ws *core.Record, role string) {
	pg := s.base(r, u, ws, "")
	bal, _ := ledger.Balance(s.app, ws.Id)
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
	prs, _ := s.app.FindRecordsByFilter(store.Projects, "workspace = {:w}", "-created", 100, 0, dbx.Params{"w": ws.Id})
	pg.Data["Projects"] = prs
	if c, err := s.cellOf(ws.Id); err == nil {
		pg.Data["Cell"] = c
	}
	hist, _ := ledger.History(s.app, ws.Id, 12)
	pg.Data["Ledger"] = hist
	us, _ := s.app.FindRecordsByFilter(store.Usage, "workspace = {:w}", "-created", 8, 0, dbx.Params{"w": ws.Id})
	pg.Data["Usage"] = us
	var tot struct {
		P float64 `db:"p"`
		C float64 `db:"c"`
		N int     `db:"n"`
	}
	_ = s.app.DB().Select("COALESCE(SUM(prompt_tokens),0) AS p", "COALESCE(SUM(completion_tokens),0) AS c", "COUNT(*) AS n").From(store.Usage).Where(dbx.HashExp{"workspace": ws.Id}).One(&tot)
	pg.Data["UsageTotal"] = tot
	ms, _ := s.app.FindRecordsByFilter(store.Members, "workspace = {:w}", "created", 50, 0, dbx.Params{"w": ws.Id})
	var mem []map[string]string
	for _, m := range ms {
		if mu, err := s.app.FindRecordById(store.Users, m.GetString("user")); err == nil {
			mem = append(mem, map[string]string{"Email": mu.Email(), "Role": m.GetString("role")})
		}
	}
	pg.Data["Members"] = mem
	pays, _ := s.app.FindRecordsByFilter(store.Payments, "workspace = {:w}", "-created", 6, 0, dbx.Params{"w": ws.Id})
	pg.Data["Payments"] = pays
	aud, _ := s.app.FindRecordsByFilter(store.Audit, "workspace_id = {:w}", "-created", 10, 0, dbx.Params{"w": ws.Id})
	pg.Data["Audit"] = aud
	s.render(w, "dashboard", pg)
}

func (s *Server) createProject(ctx context.Context, w http.ResponseWriter, r *http.Request, u, ws *core.Record) {
	name, tmpl := trim(r.FormValue("name"), 80), r.FormValue("template")
	ok := false
	for _, t := range s.ed.Templates {
		ok = ok || t == tmpl
	}
	if !ok || name == "" {
		s.flash(w, r, "Pick a name and a template of this edition.")
		return
	}
	n, _ := s.app.CountRecords(store.Projects, dbx.HashExp{"workspace": ws.Id})
	if lim := s.limits(ws).Projects; lim > 0 && int(n) >= lim {
		s.flash(w, r, fmt.Sprintf("Your plan allows %d projects.", lim))
		return
	}
	c, err := s.wake(ctx, ws)
	if err != nil {
		s.flash(w, r, "Could not wake the workspace: "+err.Error())
		return
	}
	var out struct {
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
	}
	if err := s.client(c).Do(ctx, http.MethodPost, "/projects", map[string]string{"name": name, "templateId": tmpl}, &out); err != nil || out.Project.ID == "" {
		s.flash(w, r, fmt.Sprintf("The workspace could not create the project: %v", err))
		return
	}
	col, _ := s.app.FindCollectionByNameOrId(store.Projects)
	pr := core.NewRecord(col)
	pr.Set("workspace", ws.Id)
	pr.Set("name", name)
	pr.Set("template", tmpl)
	pr.Set("cell_project_id", out.Project.ID)
	if err := s.app.Save(pr); err != nil {
		s.flash(w, r, err.Error())
		return
	}
	store.AuditLog(s.app, ws.Id, u.Id, "project.create", tmpl)
	s.flash(w, r, "Project "+name+" created. Open the workspace to build it with the agent.")
}

func (s *Server) publishProject(w http.ResponseWriter, r *http.Request, u, ws *core.Record, id string) {
	pr, err := s.app.FindRecordById(store.Projects, id)
	if err != nil || pr.GetString("workspace") != ws.Id {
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
	store.AuditLog(s.app, ws.Id, u.Id, "project.publish", slug)
	s.flash(w, r, "Published at /p/"+slug+"/")
}

func (s *Server) addMember(w http.ResponseWriter, r *http.Request, u, ws *core.Record, role string) {
	if role != "owner" {
		s.flash(w, r, "Only the owner adds members.")
		return
	}
	n, _ := s.app.CountRecords(store.Members, dbx.HashExp{"workspace": ws.Id})
	if lim := s.limits(ws).Members; lim > 0 && int(n) >= lim {
		s.flash(w, r, fmt.Sprintf("Your plan allows %d members.", lim))
		return
	}
	mu, err := s.app.FindAuthRecordByEmail(store.Users, strings.TrimSpace(r.FormValue("email")))
	if err != nil {
		s.flash(w, r, "The member needs an account first (they sign up, then you add their email).")
		return
	}
	col, _ := s.app.FindCollectionByNameOrId(store.Members)
	m := core.NewRecord(col)
	m.Set("workspace", ws.Id)
	m.Set("user", mu.Id)
	m.Set("role", "member")
	if err := s.app.Save(m); err != nil {
		s.flash(w, r, "Could not add: "+err.Error())
		return
	}
	store.AuditLog(s.app, ws.Id, u.Id, "member.add", mu.Id)
	s.flash(w, r, "Member added.")
}

// ---- account: export and deletion (data subject rights) ----

func recs(rs []*core.Record, fields ...string) []map[string]any {
	out := []map[string]any{}
	for _, r := range rs {
		m := map[string]any{"id": r.Id, "created": r.GetDateTime("created").String()}
		for _, f := range fields {
			m[f] = r.Get(f)
		}
		out = append(out, m)
	}
	return out
}

func (s *Server) export(w http.ResponseWriter, u, ws *core.Record) {
	q := dbx.Params{"w": ws.Id}
	prs, _ := s.app.FindRecordsByFilter(store.Projects, "workspace = {:w}", "created", 0, 0, q)
	led, _ := s.app.FindRecordsByFilter(store.Ledger, "workspace = {:w}", "created", 0, 0, q)
	pays, _ := s.app.FindRecordsByFilter(store.Payments, "workspace = {:w}", "created", 0, 0, q)
	us, _ := s.app.FindRecordsByFilter(store.Usage, "workspace = {:w}", "created", 0, 0, q)
	out := map[string]any{
		"exportedAt": time.Now().UTC().Format(time.RFC3339),
		"user":       map[string]any{"id": u.Id, "email": u.Email(), "name": u.GetString("name"), "created": u.GetDateTime("created").String()},
		"workspace":  map[string]any{"id": ws.Id, "name": ws.GetString("name"), "plan": ws.GetString("plan"), "status": ws.GetString("status")},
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

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request, u, ws *core.Record, role string) {
	if r.FormValue("confirm") != u.Email() {
		s.flash(w, r, "Type your email to confirm the deletion.")
		return
	}
	if role == "owner" {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = s.cfg.Driver.Delete(ctx, ws.Id)
		prs, _ := s.app.FindRecordsByFilter(store.Projects, "workspace = {:w}", "", 0, 0, dbx.Params{"w": ws.Id})
		for _, p := range prs {
			if sl := p.GetString("published_slug"); sl != "" {
				_ = os.RemoveAll(s.publishedDir(sl))
			}
		}
	}
	store.AuditLog(s.app, ws.Id, "user", "account.delete", "")
	if err := s.app.Delete(u); err != nil { // cascades: memberships, the owned workspace and its records
		s.flash(w, r, "Deletion failed: "+err.Error())
		return
	}
	s.sess.Clear(w)
	http.Redirect(w, r, "/_cp/?msg="+url.QueryEscape("Your account and its data were deleted."), http.StatusSeeOther)
}

var _ = auth.RandomString
