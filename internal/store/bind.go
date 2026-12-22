package store

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
)

// Execer is the minimal SQL execution interface shared by *sql.DB, *sql.Tx, and go.laravel.com/db connections.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Queryer is the minimal SQL query interface used by Bind to inspect live database metadata.
type Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// BindReport summarizes live database conformance against the embedded Entity v3 model.
type BindReport struct {
	OK           bool     `json:"ok"`
	ModelName    string   `json:"modelName"`
	Version      int64    `json:"version"`
	Fingerprint  string   `json:"fingerprint"`
	TableCount   int      `json:"tableCount"`
	DriftReasons []string `json:"driftReasons,omitempty"`
}

// ApplyEntityDDL executes the deterministic Entity v3 SQLite DDL and records _entity_meta.
func ApplyEntityDDL(ctx context.Context, exec Execer, le *LoadedEntity) error {
	if le == nil {
		var err error
		le, err = LoadEmbeddedEntity()
		if err != nil {
			return fmt.Errorf("load entity model: %w", err)
		}
	}
	stmts, err := le.ProjectSQLiteDDL()
	if err != nil {
		return fmt.Errorf("project entity ddl: %w", err)
	}
	for _, stmt := range stmts {
		if _, err := exec.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("apply entity ddl: %w; sql=%s", err, stmt)
		}
	}
	_, err = exec.ExecContext(ctx,
		`INSERT INTO "_entity_meta" (id, model_name, version, fingerprint, model_json, applied_at) VALUES (1, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET model_name=excluded.model_name, version=excluded.version, fingerprint=excluded.fingerprint, model_json=excluded.model_json, applied_at=excluded.applied_at`,
		le.Model.Name, le.Model.Version, le.Fingerprint, string(le.RawJSON), NowString(),
	)
	return err
}

// Bind inspects a live SQLite database and verifies that all Entity v3 tables and _entity_meta match the embedded model.
func Bind(ctx context.Context, q Queryer, le *LoadedEntity) (BindReport, error) {
	if le == nil {
		var err error
		le, err = LoadEmbeddedEntity()
		if err != nil {
			return BindReport{}, fmt.Errorf("load entity model: %w", err)
		}
	}
	rep := BindReport{
		OK:          true,
		ModelName:   le.Model.Name,
		Version:     le.Model.Version,
		Fingerprint: le.Fingerprint,
		TableCount:  len(le.Model.Collections),
	}

	rows, err := q.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		return rep, fmt.Errorf("inspect sqlite_master: %w", err)
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return rep, fmt.Errorf("scan table name: %w", err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return rep, err
	}
	_ = rows.Close()

	var missing []string
	for _, col := range le.Model.Collections {
		sqlTable := toSQLIdent(col.Name)
		if !existing[sqlTable] {
			missing = append(missing, sqlTable)
		}
	}
	sort.Strings(missing)
	for _, tbl := range missing {
		rep.DriftReasons = append(rep.DriftReasons, fmt.Sprintf("missing table %q", tbl))
	}
	if !existing["_entity_meta"] {
		rep.DriftReasons = append(rep.DriftReasons, `missing table "_entity_meta"`)
	} else {
		mRows, err := q.QueryContext(ctx, `SELECT fingerprint FROM "_entity_meta" WHERE id = 1`)
		if err != nil {
			return rep, fmt.Errorf("query _entity_meta: %w", err)
		}
		var recorded string
		hasMeta := mRows.Next()
		if hasMeta {
			_ = mRows.Scan(&recorded)
		}
		_ = mRows.Close()
		if !hasMeta {
			rep.DriftReasons = append(rep.DriftReasons, "_entity_meta row id=1 is missing")
		} else if recorded != le.Fingerprint {
			rep.DriftReasons = append(rep.DriftReasons, fmt.Sprintf("fingerprint mismatch: db=%s embedded=%s", recorded, le.Fingerprint))
		}
	}

	rep.OK = len(rep.DriftReasons) == 0
	return rep, nil
}

// Bind checks this Store's live SQLite schema against the embedded Entity v3 model.
func (s *Store) Bind(ctx context.Context) (BindReport, error) {
	return Bind(ctx, s.db, s.entity)
}
