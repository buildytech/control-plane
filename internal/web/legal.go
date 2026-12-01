package web

import (
	"html/template"
	"net/http"
)

// Legal documents are TEMPLATES until a lawyer reviews them (ADR 0003: compliance pack). Each page says so.
var legalDocs = map[string]struct{ Title, Body string }{
	"offer-ru-v1":     {"Public offer (RU, template)", `The operator {{.Op}} offers access to the service "{{.Brand}}" on the terms below. Paying a plan or a credit pack accepts this offer. Credits are spent on model usage in the workspace at the rates shown in the account; unspent plan credits expire at the end of the period, credit packs do not expire. A receipt is issued under 54-FZ through the payment provider. Refunds of unspent credit packs: on request to {{.Contact}} within 14 days. Projects and their files belong to the user.`},
	"pd-policy-ru-v1": {"Personal data policy (RU, template)", `The operator {{.Op}} processes the email, the name and the questionnaire answers to provide the service (152-FZ), on servers in Russia. Model requests are sent to the providers chosen in this edition (Russian providers in the RU contour). We keep payment records as the law requires. You can export your data and delete your account in the account page. Contact: {{.Contact}}.`},
	"terms-eu-v1":     {"Terms of service (EU, template)", `{{.Brand}} is operated by {{.Op}}. Plans and credit packs are prepaid; credits are spent on model usage. Generated code belongs to you. Acceptable use: no illegal content, no attacks, no circumvention of limits. Service levels: see the published SLOs; this is a pilot. Contact: {{.Contact}}.`},
	"privacy-eu-v1":   {"Privacy notice (EU, template)", `Controller: {{.Op}} ({{.Contact}}). We process your email, name and sign-in identifier (OpenID Connect subject) to run your account (GDPR art. 6(1)(b)), and usage records for billing. Model requests go to the providers of this edition. You may access, export, correct and erase your data from the account page.`},
	"cookies-eu-v1":   {"Cookies (EU, template)", `We set only strictly necessary cookies: the session cookie of the account, the workspace session cookie and, behind the shared test edge, a stand selection cookie. No analytics or advertising cookies.`},
	"dpa-eu-v1":       {"Data processing agreement (EU, template)", `For business customers: {{.Op}} processes personal data in projects on the customer's instructions only, with sub-processors listed on request, and deletes the data at the end of the contract.`},
}

var legalTpl = template.Must(template.New("legal").Parse(`<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>{{.Title}}</title><link rel="stylesheet" href="/_cp/style.css"></head>
<body><main class="narrow"><div class="banner warn">TEMPLATE: not reviewed by a lawyer. Do not rely on this text.</div><h1>{{.Title}}</h1><p>{{.Body}}</p><p><a href="/_cp/">Back</a></p></main></body></html>`))

func (s *Server) legalLinks() []legalLink {
	var out []legalLink
	if l := s.ed.Legal; l != nil {
		for _, id := range []string{l.Offer, l.Privacy, l.Cookies, l.DPA} {
			if d, ok := legalDocs[id]; ok {
				out = append(out, legalLink{id, d.Title})
			}
		}
	}
	return out
}

func (s *Server) legal(w http.ResponseWriter, r *http.Request, id string) {
	ok := false
	for _, l := range s.legalLinks() {
		ok = ok || l.ID == id
	}
	d, found := legalDocs[id]
	if !ok || !found {
		http.NotFound(w, r)
		return
	}
	op, contact, brand := "the operator", "the operator", s.ed.Edition
	if s.ed.Legal != nil && s.ed.Legal.OperatorName != "" {
		op = s.ed.Legal.OperatorName
	}
	if s.ed.Legal != nil && s.ed.Legal.OperatorContact != "" {
		contact = s.ed.Legal.OperatorContact
	}
	if s.ed.Branding != nil {
		brand = s.ed.Branding.Name
	}
	body, err := template.New("b").Parse(d.Body)
	if err != nil {
		http.Error(w, "template", http.StatusInternalServerError)
		return
	}
	var sb stringsBuilder
	_ = body.Execute(&sb, map[string]string{"Op": op, "Contact": contact, "Brand": brand})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = legalTpl.Execute(w, map[string]any{"Title": d.Title, "Body": template.HTML(sb.String())})
}

type stringsBuilder struct{ b []byte }

func (s *stringsBuilder) Write(p []byte) (int, error) { s.b = append(s.b, p...); return len(p), nil }
func (s *stringsBuilder) String() string              { return string(s.b) }
