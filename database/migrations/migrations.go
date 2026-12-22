// Package migrations registers deterministic Laravel Go database migrations for Control Plane.
package migrations

import (
	"cmp"
	"context"
	"slices"

	"go.laravel.com/db"
)

// All holds every registered Control Plane migration in deterministic lexical order.
var All []db.Migration

func register(name string, run func(ctx context.Context) error) {
	All = append(All, db.Migration{Name: name, Run: run})
	slices.SortFunc(All, func(a, b db.Migration) int { return cmp.Compare(a.Name, b.Name) })
}
