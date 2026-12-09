// Package edition loads and validates edition.json (ADR 0003 and ADR 0004 in buildytech/vibechat-desktop) against the
// one schema, schemas/edition.schema.json in this repository (the configurator vendors a pinned copy), and the
// compatibility table (compat.go).
// The manifest holds parameters only: provider keys, payment secrets and passwords are environment variables.
package edition

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/buildytech/control-plane/schemas"
)

// CurrentSchemaVersion is the edition.json schemaVersion this binary writes (edition migrate).
const CurrentSchemaVersion = 1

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
	// GigaChat marks Sber's GigaChat API (its own OAuth with the authorization key in KeyEnv): vibechat-server writes
	// it as the contour's "gigachat" block. Private profiles only (compat rule gigachat-provider).
	GigaChat *GigaChat `json:"gigachat,omitempty"`
	Models   []Model   `json:"models"`
}

// GigaChat is the GigaChat API contract of a provider: GIGACHAT_API_PERS, GIGACHAT_API_B2B or GIGACHAT_API_CORP.
type GigaChat struct {
	Scope string `json:"scope"`
}

// GigaChatKeyEnv is the name of the GigaChat authorization key (vibechat-server's contour EnvGigaChatKey).
const GigaChatKeyEnv = "VIBECHAT_GIGACHAT_AUTH_KEY"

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
	License       string       `json:"license,omitempty"`  // regular | extended: the tier the edition is assembled for
	Security      string       `json:"security,omitempty"` // basic (default) | hardware | max
	CursorSdk     *CursorSdk   `json:"cursorSdk,omitempty"`
}

// CursorSDKKeyEnv is the environment variable the cursor-sdk-bridge process receives the owner's Cursor API key as
// (buildytech/vibechat-desktop, server/internal/bridge/process.go). The running vibechat-server keeps the key only in
// secrets/cursor-key (0600) and does not read this variable; the name is what an operator puts in the server env file,
// and `control-plane install --apply` moves it from there into that file with `vibechat-server set-key`.
const CursorSDKKeyEnv = "CURSOR_API_KEY"

// CursorSdk is the cursorSdk block of edition.json (ADR 0004, private profiles with the Cursor SDK).
type CursorSdk struct {
	KeyEnv string `json:"keyEnv"`
}

// SecurityLevel returns the security level, basic when unset.
func (e *Edition) SecurityLevel() string {
	if e.Security == "" {
		return "basic"
	}
	return e.Security
}

// CursorSDKKey is the env name of the Cursor key: the edition's cursorSdk.keyEnv, or CursorSDKKeyEnv when the
// runtime is present and the field is omitted (older files). Empty when cursor-sdk is not a runtime.
func (e *Edition) CursorSDKKey() string {
	if !e.HasRuntime("cursor-sdk") {
		return ""
	}
	if e.CursorSdk != nil && e.CursorSdk.KeyEnv != "" {
		return e.CursorSdk.KeyEnv
	}
	return CursorSDKKeyEnv
}

// HasRuntime reports whether r is in runtimes.
func (e *Edition) HasRuntime(r string) bool {
	for _, x := range e.Runtimes {
		if x == r {
			return true
		}
	}
	return false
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
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemas.Edition))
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

// check applies the compatibility table without a license file (fail closed, never a silent fallback).
func (e *Edition) check() error {
	return Problems(Check(e, nil)).Err()
}

// Load reads and parses path.
func Load(path string) (*Edition, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(raw)
}
