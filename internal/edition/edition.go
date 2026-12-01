// Package edition loads and validates edition.json (ADR 0003 in buildytech/vibechat-desktop) against the one schema,
// buildytech/configurator schema/edition.schema.json, vendored here at a pinned commit (schema/SOURCE.json).
// The manifest holds parameters only: provider keys, payment secrets and passwords are environment variables.
package edition

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed schema/edition.schema.json
var schemaJSON []byte

//go:embed schema/SOURCE.json
var sourceJSON []byte

// Model is one model of a provider; Price is in credits per million tokens (nil: measurement mode, charged 0).
type Model struct {
	ID            string `json:"id"`
	Label         string `json:"label"`
	Upstream      string `json:"upstream"`
	ContextWindow int    `json:"contextWindow"`
	MaxTokens     int    `json:"maxTokens"`
	Price         *struct {
		InputPer1M  float64 `json:"inputPer1M"`
		OutputPer1M float64 `json:"outputPer1M"`
	} `json:"price,omitempty"`
}

// Provider is an OpenAI-compatible model provider (the same block as vibechat-server's contour.json "openai").
type Provider struct {
	ID           string            `json:"id"`
	Label        string            `json:"label"`
	Jurisdiction string            `json:"jurisdiction"`
	BaseURL      string            `json:"baseUrl"`
	KeyEnv       string            `json:"keyEnv"`
	Headers      map[string]string `json:"headers,omitempty"`
	Quirks       json.RawMessage   `json:"quirks,omitempty"`
	Body         json.RawMessage   `json:"body,omitempty"`
	Models       []Model           `json:"models"`
}

type Issuer struct {
	Issuer       string `json:"issuer"`
	Label        string `json:"label,omitempty"`
	Registration string `json:"registration"`
}

type Auth struct {
	Kind    string   `json:"kind"`
	Issuers []Issuer `json:"issuers,omitempty"`
}

type Access struct {
	Signup            string `json:"signup,omitempty"`
	Questionnaire     bool   `json:"questionnaire,omitempty"`
	PreviewModeration string `json:"previewModeration,omitempty"`
}

type Billing struct {
	Gateway        string  `json:"gateway"`
	Currency       string  `json:"currency"`
	Mode           string  `json:"mode"`
	CreditsPerUnit float64 `json:"creditsPerUnit,omitempty"`
	Fiscal         string  `json:"fiscal,omitempty"`
}

type Limits struct {
	Cells             int `json:"cells,omitempty"`
	Projects          int `json:"projects,omitempty"`
	Members           int `json:"members,omitempty"`
	RunsPerDay        int `json:"runsPerDay,omitempty"`
	SleepAfterMinutes int `json:"sleepAfterMinutes,omitempty"`
}

type Plan struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Price   float64 `json:"price"`
	Period  string  `json:"period"`
	Credits int64   `json:"credits"`
	Limits  Limits  `json:"limits,omitempty"`
}

type CreditPack struct {
	ID      string  `json:"id"`
	Price   float64 `json:"price"`
	Credits int64   `json:"credits"`
}

type Branding struct {
	Name          string `json:"name"`
	Logo          string `json:"logo,omitempty"`
	Skin          string `json:"skin,omitempty"`
	AppDomain     string `json:"appDomain"`
	PreviewDomain string `json:"previewDomain"`
	PublishDomain string `json:"publishDomain,omitempty"`
}

type Legal struct {
	OperatorName    string `json:"operatorName,omitempty"`
	OperatorContact string `json:"operatorContact,omitempty"`
	Offer           string `json:"offer,omitempty"`
	Privacy         string `json:"privacy,omitempty"`
	Cookies         string `json:"cookies,omitempty"`
	DPA             string `json:"dpa,omitempty"`
}

// Edition is edition.json.
type Edition struct {
	SchemaVersion int          `json:"schemaVersion"`
	Edition       string       `json:"edition"`
	Profile       string       `json:"profile"`
	Contour       string       `json:"contour"`
	DataRegion    string       `json:"dataRegion"`
	Channel       string       `json:"channel"`
	Runtimes      []string     `json:"runtimes"`
	Providers     []Provider   `json:"providers"`
	Templates     []string     `json:"templates"`
	Auth          *Auth        `json:"auth,omitempty"`
	Access        *Access      `json:"access,omitempty"`
	Billing       *Billing     `json:"billing,omitempty"`
	Plans         []Plan       `json:"plans,omitempty"`
	CreditPacks   []CreditPack `json:"creditPacks,omitempty"`
	Branding      *Branding    `json:"branding,omitempty"`
	Legal         *Legal       `json:"legal,omitempty"`
	License       string       `json:"license,omitempty"`
}

// SaaS reports whether the profile runs a control plane.
func (e *Edition) SaaS() bool { return strings.HasPrefix(e.Profile, "saas-") }

// Provider finds a provider by id.
func (e *Edition) Provider(id string) (*Provider, bool) {
	for i := range e.Providers {
		if e.Providers[i].ID == id {
			return &e.Providers[i], true
		}
	}
	return nil, false
}

// Plan finds a plan by id.
func (e *Edition) Plan(id string) (*Plan, bool) {
	for i := range e.Plans {
		if e.Plans[i].ID == id {
			return &e.Plans[i], true
		}
	}
	return nil, false
}

// Pack finds a credit pack by id.
func (e *Edition) Pack(id string) (*CreditPack, bool) {
	for i := range e.CreditPacks {
		if e.CreditPacks[i].ID == id {
			return &e.CreditPacks[i], true
		}
	}
	return nil, false
}

var compiled *jsonschema.Schema

func schema() (*jsonschema.Schema, error) {
	if compiled != nil {
		return compiled, nil
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaJSON))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("edition.schema.json", doc); err != nil {
		return nil, err
	}
	s, err := c.Compile("edition.schema.json")
	if err != nil {
		return nil, err
	}
	compiled = s
	return s, nil
}

// Parse validates raw against the schema and decodes it (unknown fields are errors in both steps).
func Parse(raw []byte) (*Edition, error) {
	s, err := schema()
	if err != nil {
		return nil, fmt.Errorf("edition schema: %w", err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("edition.json: %w", err)
	}
	if err := s.Validate(inst); err != nil {
		return nil, fmt.Errorf("edition.json does not match the schema: %v", err)
	}
	var e Edition
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		return nil, fmt.Errorf("edition.json: %w", err)
	}
	if err := e.check(); err != nil {
		return nil, fmt.Errorf("edition.json: %w", err)
	}
	return &e, nil
}

// check holds the rules the schema cannot express (fail closed, never a silent fallback).
func (e *Edition) check() error {
	for _, rt := range e.Runtimes {
		if rt == "cursor-sdk" && e.SaaS() {
			return fmt.Errorf("runtimes: cursor-sdk is not allowed in %s (Cursor may not be resold; private profiles only)", e.Profile)
		}
	}
	seen := map[string]bool{}
	for _, p := range e.Providers {
		if seen[p.ID] {
			return fmt.Errorf("providers: duplicate id %q", p.ID)
		}
		seen[p.ID] = true
		if e.Contour == "ru" && p.Jurisdiction != "ru" {
			return fmt.Errorf("providers.%s: jurisdiction %q is outside the RU contour", p.ID, p.Jurisdiction)
		}
	}
	if e.SaaS() && e.Auth != nil && e.Auth.Kind == "oidc" && len(e.Auth.Issuers) == 0 {
		return fmt.Errorf("auth: oidc needs at least one issuer")
	}
	return nil
}

// Load reads and parses path.
func Load(path string) (*Edition, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(raw)
}

// Source is where the vendored schema comes from.
type Source struct {
	Repo   string `json:"repo"`
	Path   string `json:"path"`
	Commit string `json:"commit"`
	SHA256 string `json:"sha256"`
}

// SchemaSource returns the pin of the vendored schema and its bytes.
func SchemaSource() (Source, []byte) {
	var s Source
	_ = json.Unmarshal(sourceJSON, &s)
	return s, schemaJSON
}
