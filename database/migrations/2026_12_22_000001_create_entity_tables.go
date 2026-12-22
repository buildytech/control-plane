package migrations

import (
	"context"

	"go.laravel.com/db"

	"github.com/buildytech/control-plane/internal/store"
)

// Entity v3 (urn:smarty-cab:entity:3) schema migration: projects all 20 Control Plane collections,
// foreign keys, indexes, and _entity_meta from the embedded entity/control-plane.entity.json document.
func init() { register("2026_12_22_000001_create_entity_tables", createEntityTables) }

func createEntityTables(ctx context.Context) error {
	return store.ApplyEntityDDL(ctx, db.From(ctx), nil)
}
