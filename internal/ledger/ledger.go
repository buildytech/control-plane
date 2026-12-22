// Package ledger is the credits ledger: append-only entries per workspace, the balance is their sum, and every entry
// has a unique ref, so replaying a payment event or a metering record never counts twice.
package ledger

import (
	"errors"
	"fmt"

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
func Balance(st *store.Store, workspaceID string) (int64, error) {
	var total int64
	err := st.DB().QueryRow("SELECT COALESCE(SUM(amount), 0) FROM ledger WHERE workspace = ?", workspaceID).Scan(&total)
	return total, err
}

// Add appends an entry; a known ref returns ErrDuplicate and changes nothing.
func Add(st *store.Store, workspaceID, kind string, amount int64, ref, note string) error {
	if ref == "" {
		return fmt.Errorf("ledger: empty ref")
	}
	if _, err := st.FindFirst(store.Ledger, "ref = ?", ref); err == nil {
		return ErrDuplicate
	}
	r := st.NewRecord(store.Ledger)
	r.Set("workspace", workspaceID)
	r.Set("kind", kind)
	r.Set("amount", amount)
	r.Set("ref", ref)
	r.Set("note", note)
	if err := st.Save(r); err != nil {
		if _, ferr := st.FindFirst(store.Ledger, "ref = ?", ref); ferr == nil {
			return ErrDuplicate
		}
		return err
	}
	return nil
}

// History lists the newest entries.
func History(st *store.Store, workspaceID string, limit int) ([]*store.Record, error) {
	return st.FindMany(store.Ledger, "workspace = ?", "created_at DESC", limit, 0, workspaceID)
}
