// Package commands registers Control Plane's Laravel Go console commands for Entity v3 inspection and schema verification.
package commands

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	laravel "go.laravel.com"
	"go.laravel.com/console"
	"go.laravel.com/db"

	"github.com/buildytech/control-plane/internal/store"
)

// All lists the Control Plane console commands registered on the Laravel Go application.
var All = []laravel.Command{
	&FingerprintCommand{},
	&DDLCommand{},
	&BindCommand{},
}

// FingerprintCommand prints the canonical Entity v3 model fingerprint.
type FingerprintCommand struct{}

func (*FingerprintCommand) Name() string { return "entity:fingerprint" }
func (*FingerprintCommand) Description() string {
	return "Print the canonical Entity v3 fingerprint for control-plane.entity.json"
}
func (*FingerprintCommand) Run(_ context.Context, c *console.Console) error {
	le, err := store.LoadEmbeddedEntity()
	if err != nil {
		return err
	}
	c.Line(le.Fingerprint)
	return nil
}

// DDLCommand prints the deterministic SQLite DDL projected from the embedded Entity v3 model.
type DDLCommand struct{}

func (*DDLCommand) Name() string { return "entity:ddl" }
func (*DDLCommand) Description() string {
	return "Print the deterministic SQLite DDL projected from entity/control-plane.entity.json"
}
func (*DDLCommand) Run(_ context.Context, c *console.Console) error {
	le, err := store.LoadEmbeddedEntity()
	if err != nil {
		return err
	}
	stmts, err := le.ProjectSQLiteDDL()
	if err != nil {
		return err
	}
	c.Line(strings.Join(stmts, "\n\n"))
	return nil
}

// BindCommand verifies the live SQLite database against the embedded Entity v3 model and reports drift.
type BindCommand struct{}

func (*BindCommand) Name() string { return "entity:bind" }
func (*BindCommand) Description() string {
	return "Verify live SQLite schema conformance against entity/control-plane.entity.json"
}
func (*BindCommand) Run(ctx context.Context, c *console.Console) error {
	rep, err := store.Bind(ctx, db.From(ctx).Pool(), nil)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	c.Line(string(raw))
	if !rep.OK {
		return errors.New("entity schema drift detected")
	}
	return nil
}
