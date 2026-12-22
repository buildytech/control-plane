// Package store defines the control plane's PocketBase collections (created at boot, idempotent) and small helpers.
// Only minimal personal data is stored: the users collection keeps email and name; OIDC identities keep the issuer and
// sub. Rules are nil (superuser-only through /api): every read and write goes through the control plane's own handlers.
package store

import (
	"fmt"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
)

// Collection names.
const (
	Users        = "users"
	Workspaces   = "workspaces"
	Members      = "members"
	Projects     = "projects"
	Ledger       = "ledger"
	Payments     = "payments"
	Inbox        = "inbox"
	Cells        = "cells"
	Usage        = "usage"
	Audit        = "audit"
	Invites      = "invites"
	Applications = "applications"
	Identities   = "identities"
	OIDCClients  = "oidc_clients"
	LoginLinks   = "login_links"
	ForgeEvents   = "forge_events"
	ForgeBindings = "forge_bindings"
	DeliveryRuns     = "delivery_runs"
	Signals          = "signals"
	ContextProviders = "context_providers"
)

func text(name string, required bool) *core.TextField {
	return &core.TextField{Name: name, Required: required, Max: 2000}
}

func hidden(name string) *core.TextField { return &core.TextField{Name: name, Hidden: true, Max: 4000} }

func num(name string) *core.NumberField { return &core.NumberField{Name: name} }

func json(name string) *core.JSONField { return &core.JSONField{Name: name, MaxSize: 1 << 20} }

func created() *core.AutodateField { return &core.AutodateField{Name: "created", OnCreate: true} }

func updated() *core.AutodateField {
	return &core.AutodateField{Name: "updated", OnCreate: true, OnUpdate: true}
}

func rel(app core.App, name, target string, required bool) (*core.RelationField, error) {
	c, err := app.FindCollectionByNameOrId(target)
	if err != nil {
		return nil, fmt.Errorf("relation %s: %w", name, err)
	}
	return &core.RelationField{Name: name, CollectionId: c.Id, MaxSelect: 1, Required: required, CascadeDelete: true}, nil
}

type spec struct {
	name    string
	fields  func(app core.App) ([]core.Field, error)
	indexes [][4]string // name, unique ("1"), columns, where
}

func specs() []spec {
	r := func(app core.App, fs ...any) ([]core.Field, error) {
		out := []core.Field{}
		for _, f := range fs {
			switch v := f.(type) {
			case core.Field:
				out = append(out, v)
			case [3]string: // relation: name, target, required
				rf, err := rel(app, v[0], v[1], v[2] == "1")
				if err != nil {
					return nil, err
				}
				out = append(out, rf)
			}
		}
		return append(out, created(), updated()), nil
	}
	return []spec{
		{Workspaces, func(a core.App) ([]core.Field, error) {
			return r(a, text("name", true), text("plan", false), [3]string{"owner", Users, "1"}, text("status", false))
		}, nil},
		{Members, func(a core.App) ([]core.Field, error) {
			return r(a, [3]string{"workspace", Workspaces, "1"}, [3]string{"user", Users, "1"}, text("role", true))
		}, [][4]string{{"idx_members_ws_user", "1", "workspace, user", ""}}},
		{Cells, func(a core.App) ([]core.Field, error) {
			return r(a, [3]string{"workspace", Workspaces, "1"}, text("driver", true), text("status", true), num("api_port"), num("preview_port"),
				text("data_dir", false), hidden("host_token"), hidden("gw_token_hash"), &core.DateField{Name: "last_active"}, num("last_wake_ms"))
		}, [][4]string{{"idx_cells_ws", "1", "workspace", ""}}},
		{Projects, func(a core.App) ([]core.Field, error) {
			return r(a, [3]string{"workspace", Workspaces, "1"}, text("name", true), text("template", true), text("cell_project_id", false),
				text("published_slug", false), &core.DateField{Name: "published_at"})
		}, [][4]string{{"idx_projects_slug", "1", "published_slug", "published_slug != ''"}}},
		{Ledger, func(a core.App) ([]core.Field, error) {
			return r(a, [3]string{"workspace", Workspaces, "1"}, text("kind", true), num("amount"), text("ref", true), text("note", false))
		}, [][4]string{{"idx_ledger_ref", "1", "ref", ""}}},
		{Payments, func(a core.App) ([]core.Field, error) {
			return r(a, [3]string{"workspace", Workspaces, "1"}, text("gateway", true), text("external_id", false), text("status", true),
				num("amount"), text("currency", true), num("credits"), text("item", true), text("confirm_url", false), num("inv_id"))
		}, nil},
		{Inbox, func(a core.App) ([]core.Field, error) {
			return r(a, text("gateway", true), json("payload"), text("event_id", false), &core.BoolField{Name: "processed"}, text("error", false))
		}, nil},
		{Usage, func(a core.App) ([]core.Field, error) {
			return r(a, [3]string{"workspace", Workspaces, "1"}, text("provider", true), text("model", false), num("prompt_tokens"),
				num("completion_tokens"), num("reported_cost_usd"), num("credits"), num("ms"), num("status"))
		}, nil},
		{Audit, func(a core.App) ([]core.Field, error) {
			return r(a, text("workspace_id", false), text("actor", false), text("action", true), text("detail", false))
		}, nil},
		{Invites, func(a core.App) ([]core.Field, error) {
			return r(a, hidden("code_hash"), text("note", false), text("used_by", false), &core.BoolField{Name: "approved"})
		}, [][4]string{{"idx_invites_hash", "1", "code_hash", ""}}},
		{Applications, func(a core.App) ([]core.Field, error) {
			return r(a, [3]string{"user", Users, "1"}, text("about", false), text("goal", false), text("status", true))
		}, nil},
		{Identities, func(a core.App) ([]core.Field, error) {
			return r(a, [3]string{"user", Users, "1"}, text("issuer", true), text("sub", true))
		}, [][4]string{{"idx_identities_iss_sub", "1", "issuer, sub", ""}}},
		{OIDCClients, func(a core.App) ([]core.Field, error) {
			return r(a, text("issuer", true), text("client_id", true), hidden("client_secret"), text("redirect_uri", true))
		}, [][4]string{{"idx_oidc_clients_issuer", "1", "issuer, redirect_uri", ""}}},
		{LoginLinks, func(a core.App) ([]core.Field, error) {
			return r(a, [3]string{"user", Users, "1"}, hidden("token_hash"), num("expires"), &core.BoolField{Name: "used"})
		}, [][4]string{{"idx_login_links_hash", "1", "token_hash", ""}}},
		{ForgeEvents, func(a core.App) ([]core.Field, error) {
			return r(a,
				text("delivery_id", true),
				text("provider", true),
				text("event_type", true),
				text("action", false),
				text("repo_full_name", false),
				num("installation_id"),
				text("ref", false),
				text("head_sha", false),
				num("pr_number"),
				num("issue_number"),
				text("check_name", false),
				text("check_conclusion", false),
				text("sender", false),
				&core.DateField{Name: "received_at"},
				text("raw_summary", false),
			)
		}, [][4]string{
			{"idx_forge_events_delivery", "1", "provider, delivery_id", ""},
			{"idx_forge_events_repo", "0", "repo_full_name", ""},
		}},
		{ForgeBindings, func(a core.App) ([]core.Field, error) {
			return r(a,
				text("repo_full_name", true),
				[3]string{"workspace", Workspaces, "1"},
				text("cell_workspace_id", false),
				&core.BoolField{Name: "enabled"},
				&core.BoolField{Name: "auto_ci_fix"},
				&core.BoolField{Name: "auto_pr_review"},
				&core.BoolField{Name: "auto_issue_intake"},
			)
		}, [][4]string{
			{"idx_forge_bindings_repo", "1", "repo_full_name", ""},
			{"idx_forge_bindings_ws", "0", "workspace", ""},
		}},
		{DeliveryRuns, func(a core.App) ([]core.Field, error) {
			return r(a,
				text("forge_event_id", false),
				text("repo_full_name", true),
				[3]string{"workspace", Workspaces, "1"},
				text("cell_workspace_id", false),
				text("trigger_kind", true),
				text("ref", false),
				text("head_sha", false),
				num("pr_number"),
				num("issue_number"),
				text("stage", true),
				text("status", true),
				text("factory_session_id", false),
				text("factory_run_id", false),
				text("verify_status", false),
				text("summary", false),
				text("error", false),
				text("approved_by", false),
				&core.DateField{Name: "approved_at"},
			)
		}, [][4]string{
			{"idx_delivery_runs_ws", "0", "workspace", ""},
			{"idx_delivery_runs_repo", "0", "repo_full_name", ""},
		}},
		{Signals, func(a core.App) ([]core.Field, error) {
			return r(a,
				text("delivery_id", true),
				text("source", true),
				text("adapter", true),
				text("kind", true),
				text("severity", true),
				text("target_repo", false),
				text("service", false),
				text("fingerprint", true),
				text("summary", true),
				json("attributes_json"),
				json("links_json"),
				&core.DateField{Name: "occurred_at"},
				&core.DateField{Name: "received_at"},
			)
		}, [][4]string{
			{"idx_signals_delivery", "1", "source, delivery_id", ""},
			{"idx_signals_fingerprint", "0", "source, fingerprint", ""},
		}},
		{ContextProviders, func(a core.App) ([]core.Field, error) {
			return r(a,
				[3]string{"workspace", Workspaces, "1"},
				text("name", true),
				text("url", true),
				json("egress_hosts_json"),
				json("allowed_tools_json"),
				&core.BoolField{Name: "read_only"},
				text("auth_secret_ref", false),
				&core.BoolField{Name: "enabled"},
			)
		}, [][4]string{
			{"idx_context_providers_ws_name", "1", "workspace, name", ""},
		}},
	}
}

// Ensure creates the collections that do not exist yet (fields of an existing collection are left alone).
func Ensure(app core.App) error {
	for _, s := range specs() {
		if _, err := app.FindCollectionByNameOrId(s.name); err == nil {
			continue
		}
		c := core.NewBaseCollection(s.name)
		fs, err := s.fields(app)
		if err != nil {
			return err
		}
		for _, f := range fs {
			c.Fields.Add(f)
		}
		for _, ix := range s.indexes {
			c.AddIndex(ix[0], ix[1] == "1", ix[2], ix[3])
		}
		if err := app.Save(c); err != nil {
			return fmt.Errorf("collection %s: %w", s.name, err)
		}
	}
	return nil
}

// UpsertSuperuser creates the first superuser (or resets its password) from the environment at boot.
func UpsertSuperuser(app core.App, email, password string) error {
	if email == "" || password == "" {
		return nil
	}
	rec, err := app.FindAuthRecordByEmail(core.CollectionNameSuperusers, email)
	if err != nil {
		col, cerr := app.FindCollectionByNameOrId(core.CollectionNameSuperusers)
		if cerr != nil {
			return cerr
		}
		rec = core.NewRecord(col)
		rec.SetEmail(email)
	}
	rec.SetPassword(password)
	return app.Save(rec)
}

// AuditLog appends an audit entry (never message bodies, keys or passwords).
func AuditLog(app core.App, workspaceID, actor, action, detail string) {
	col, err := app.FindCollectionByNameOrId(Audit)
	if err != nil {
		return
	}
	r := core.NewRecord(col)
	r.Set("workspace_id", workspaceID)
	r.Set("actor", actor)
	r.Set("action", action)
	r.Set("detail", detail)
	_ = app.Save(r)
}

// Now is the PocketBase date of now.
func Now() types.DateTime { return types.NowDateTime() }
