// Package ledger is the credits ledger: append-only entries per workspace, the balance is their sum, and every entry
// has a unique ref, so replaying a payment event or a metering record never counts twice.
package ledger

import (
	"errors"
	"fmt"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/buildytech/control-plane/internal/store"
)

// Entry kinds.
const (
	KindPurchase = "purchase"   // a credit pack paid
	KindPlan     = "plan_grant" // the credits of a plan period
	KindUsage    = "usage"      // metered model usage (negative)
	KindRefund   = "refund"
	KindGrant    = "grant" // operator grant (tests, goodwill)
)

// ErrDuplicate: an entry with this ref exists (idempotent replay).
var ErrDuplicate = errors.New("ledger: duplicate ref")

// Balance is the sum of the workspace's entries.
func Balance(app core.App, workspaceID string) (int64, error) {
	var row struct {
		Total float64 `db:"total"`
	}
	err := app.DB().Select("COALESCE(SUM(amount), 0) AS total").From(store.Ledger).
		Where(dbx.HashExp{"workspace": workspaceID}).One(&row)
	return int64(row.Total), err
}

// Add appends an entry; a known ref returns ErrDuplicate and changes nothing.
func Add(app core.App, workspaceID, kind string, amount int64, ref, note string) error {
	if ref == "" {
		return fmt.Errorf("ledger: empty ref")
	}
	if _, err := app.FindFirstRecordByFilter(store.Ledger, "ref = {:ref}", dbx.Params{"ref": ref}); err == nil {
		return ErrDuplicate
	}
	col, err := app.FindCollectionByNameOrId(store.Ledger)
	if err != nil {
		return err
	}
	r := core.NewRecord(col)
	r.Set("workspace", workspaceID)
	r.Set("kind", kind)
	r.Set("amount", amount)
	r.Set("ref", ref)
	r.Set("note", note)
	if err := app.Save(r); err != nil {
		if _, ferr := app.FindFirstRecordByFilter(store.Ledger, "ref = {:ref}", dbx.Params{"ref": ref}); ferr == nil {
			return ErrDuplicate
		}
		return err
	}
	return nil
}

// History lists the newest entries.
func History(app core.App, workspaceID string, limit int) ([]*core.Record, error) {
	return app.FindRecordsByFilter(store.Ledger, "workspace = {:w}", "-created", limit, 0, dbx.Params{"w": workspaceID})
}
