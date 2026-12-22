package store

import (
	"path/filepath"
	"testing"
)

func TestEntityStoreOpenAndCRUD(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "cp.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if got := len(s.Entity().Model.Collections); got != 20 {
		t.Fatalf("want 20 collections, got %d", got)
	}

	u := s.NewRecord(Users)
	u.SetEmail("Admin@Example.com")
	u.Set("name", "Admin")
	if err := u.SetPassword("super-secret-password"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	if err := s.Save(u); err != nil {
		t.Fatalf("Save user: %v", err)
	}
	if len(u.ID) != 26 {
		t.Fatalf("expected 26-char ULID, got %q", u.ID)
	}

	found, err := s.FindUserByEmail("admin@example.com")
	if err != nil {
		t.Fatalf("FindUserByEmail: %v", err)
	}
	if !found.ValidatePassword("super-secret-password") {
		t.Fatal("ValidatePassword failed for correct password")
	}
	if found.ValidatePassword("wrong") {
		t.Fatal("ValidatePassword accepted wrong password")
	}

	var wsID string
	err = s.RunInTransaction(func(tx *Store) error {
		ws := tx.NewRecord(Workspaces)
		ws.Set("name", "Acme")
		ws.Set("plan", "free")
		ws.Set("owner", u.ID)
		ws.Set("status", "active")
		if err := tx.Save(ws); err != nil {
			return err
		}
		wsID = ws.ID

		m := tx.NewRecord(Members)
		m.Set("workspace", ws.ID)
		m.Set("user", u.ID)
		m.Set("role", "owner")
		return tx.Save(m)
	})
	if err != nil {
		t.Fatalf("RunInTransaction: %v", err)
	}

	dup := s.NewRecord(Members)
	dup.Set("workspace", wsID)
	dup.Set("user", u.ID)
	dup.Set("role", "member")
	if err := s.Save(dup); err == nil {
		t.Fatal("expected unique constraint error on duplicate member")
	}

	for _, name := range []string{"P1", "P2"} {
		pr := s.NewRecord(Projects)
		pr.Set("workspace", wsID)
		pr.Set("name", name)
		pr.Set("template", "svelte")
		if err := s.Save(pr); err != nil {
			t.Fatalf("Save project %s: %v", name, err)
		}
	}
	cnt, err := s.Count(Projects, "workspace = ?", wsID)
	if err != nil || cnt != 2 {
		t.Fatalf("Count projects = %d, err = %v", cnt, err)
	}

	bad := s.NewRecord(Cells)
	bad.Set("workspace", "NONEXISTENT_WS")
	bad.Set("driver", "process")
	bad.Set("status", "sleeping")
	if err := s.Save(bad); err == nil {
		t.Fatal("expected foreign key error for nonexistent workspace")
	}
}
