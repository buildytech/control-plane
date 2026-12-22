// Package store implements the control plane's Entity v3 (urn:smarty-cab:entity:3) SQLite storage layer.
// The embedded entity/control-plane.entity.json document is the single source of truth for all tables,
// columns, foreign keys, and indexes.
package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	entitydoc "github.com/buildytech/control-plane/entity"
)

// EntitySchemaURI is the canonical Entity v3 schema identifier.
const EntitySchemaURI = "urn:smarty-cab:entity:3"

// EntityModel represents an Entity v3 application model.
type EntityModel struct {
	Schema      string             `json:"$schema,omitempty"`
	Version     int64              `json:"version"`
	Name        string             `json:"name"`
	Collections []EntityCollection `json:"collections"`
}

// EntityCollection maps 1:1 to a SQL table.
type EntityCollection struct {
	Name       string        `json:"name"`
	Title      string        `json:"title,omitempty"`
	IDStrategy string        `json:"idStrategy"`
	Timestamps bool          `json:"timestamps,omitempty"`
	Versioned  bool          `json:"versioned,omitempty"`
	Singleton  bool          `json:"singleton,omitempty"`
	Fields     []EntityField `json:"fields"`
	Indexes    []EntityIndex `json:"indexes,omitempty"`
}

// EntityField maps 1:1 to a SQL column.
type EntityField struct {
	Name       string `json:"name"`
	Title      string `json:"title,omitempty"`
	Type       string `json:"type"`
	Required   bool   `json:"required,omitempty"`
	Nullable   bool   `json:"nullable,omitempty"`
	Unique     bool   `json:"unique,omitempty"`
	Default    any    `json:"default,omitempty"`
	HasDefault bool   `json:"-"`
	Format     string `json:"format,omitempty"`
	Precision  *int64 `json:"precision,omitempty"`
	Scale      *int64 `json:"scale,omitempty"`
	Target     string `json:"target,omitempty"`
	ForeignKey string `json:"foreignKey,omitempty"`
	OnDelete   string `json:"onDelete,omitempty"`
}

// EntityIndex declares a SQL index on logical field names.
type EntityIndex struct {
	Fields []string `json:"fields"`
	Unique bool     `json:"unique,omitempty"`
}

type tableMeta struct {
	logicalName string
	sqlTable    string
	timestamps  bool
	columns     []colMeta
	colBySQL    map[string]colMeta
}

type colMeta struct {
	logicalName string
	sqlName     string
	fieldType   string
	required    bool
	nullable    bool
	unique      bool
	hasDefault  bool
	defaultVal  any
}

// LoadedEntity holds the parsed Entity v3 model and its SQL metadata.
type LoadedEntity struct {
	Model       EntityModel
	RawJSON     []byte
	Fingerprint string
	Tables      map[string]*tableMeta
	TableOrder  []string
}

// LoadEmbeddedEntity parses and validates the embedded control-plane.entity.json model.
func LoadEmbeddedEntity() (*LoadedEntity, error) {
	return ParseEntityModel(entitydoc.ControlPlaneJSON)
}

// ParseEntityModel parses an Entity v3 JSON document and computes its SQL projection metadata.
func ParseEntityModel(src []byte) (*LoadedEntity, error) {
	var raw map[string]any
	if err := json.Unmarshal(src, &raw); err != nil {
		return nil, fmt.Errorf("entity json: %w", err)
	}
	var m EntityModel
	if err := json.Unmarshal(src, &m); err != nil {
		return nil, fmt.Errorf("entity model: %w", err)
	}
	if m.Version != 3 {
		return nil, fmt.Errorf("unsupported entity version %d (want 3)", m.Version)
	}
	if m.Schema != "" && m.Schema != EntitySchemaURI {
		return nil, fmt.Errorf("unsupported entity $schema %q (want %q)", m.Schema, EntitySchemaURI)
	}
	if len(m.Collections) == 0 {
		return nil, errors.New("entity model has no collections")
	}

	if rawCols, ok := raw["collections"].([]any); ok {
		for ci, rc := range rawCols {
			rcObj, _ := rc.(map[string]any)
			rawFields, _ := rcObj["fields"].([]any)
			for fi, rf := range rawFields {
				rfObj, _ := rf.(map[string]any)
				if _, exists := rfObj["default"]; exists && ci < len(m.Collections) && fi < len(m.Collections[ci].Fields) {
					m.Collections[ci].Fields[fi].HasDefault = true
				}
			}
		}
	}

	tables := make(map[string]*tableMeta, len(m.Collections))
	order := make([]string, 0, len(m.Collections))
	for i := range m.Collections {
		c := &m.Collections[i]
		sqlTbl := toSQLIdent(c.Name)
		tm := &tableMeta{
			logicalName: c.Name,
			sqlTable:    sqlTbl,
			timestamps:  c.Timestamps,
			colBySQL:    make(map[string]colMeta, len(c.Fields)+3),
		}
		for _, f := range c.Fields {
			if f.Required && f.HasDefault {
				return nil, fmt.Errorf("collection %s field %s: required=true cannot have default", c.Name, f.Name)
			}
			sqlCol := toSQLIdent(f.Name)
			if f.Type == "belongsTo" && f.ForeignKey != "" {
				sqlCol = toSQLIdent(f.ForeignKey)
			}
			cm := colMeta{
				logicalName: f.Name,
				sqlName:     sqlCol,
				fieldType:   f.Type,
				required:    f.Required,
				nullable:    f.Nullable,
				unique:      f.Unique,
				hasDefault:  f.HasDefault,
				defaultVal:  f.Default,
			}
			tm.columns = append(tm.columns, cm)
			tm.colBySQL[sqlCol] = cm
		}
		tables[sqlTbl] = tm
		order = append(order, sqlTbl)
	}

	sum := sha256.Sum256(src)
	return &LoadedEntity{
		Model:       m,
		RawJSON:     src,
		Fingerprint: "3:" + hex.EncodeToString(sum[:]),
		Tables:      tables,
		TableOrder:  order,
	}, nil
}

func toSQLIdent(name string) string {
	var b strings.Builder
	for i, r := range name {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func quoteIdent(ident string) string {
	return "\"" + strings.ReplaceAll(ident, "\"", "\"\"") + "\""
}

func sqliteType(fieldType string) string {
	switch fieldType {
	case "integer", "money", "boolean":
		return "INTEGER"
	default:
		return "TEXT"
	}
}

func sqliteLiteral(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case bool:
		if x {
			return "1"
		}
		return "0"
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case string:
		return "'" + strings.ReplaceAll(x, "'", "''") + "'"
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return "'" + strings.ReplaceAll(fmt.Sprint(x), "'", "''") + "'"
		}
		return "'" + strings.ReplaceAll(string(b), "'", "''") + "'"
	}
}

func sqlOnDelete(action string) string {
	switch action {
	case "cascade":
		return "CASCADE"
	case "setNull":
		return "SET NULL"
	default:
		return "RESTRICT"
	}
}

// ProjectSQLiteDDL generates idempotent SQLite DDL statements from the Entity v3 model.
func (le *LoadedEntity) ProjectSQLiteDDL() ([]string, error) {
	colByLogical := make(map[string]*EntityCollection, len(le.Model.Collections))
	for i := range le.Model.Collections {
		c := &le.Model.Collections[i]
		colByLogical[c.Name] = c
	}

	var stmts []string
	var indexStmts []string

	for i := range le.Model.Collections {
		c := &le.Model.Collections[i]
		sqlTbl := toSQLIdent(c.Name)
		fieldSQLByLogical := make(map[string]string, len(c.Fields))

		idCol := "id TEXT PRIMARY KEY NOT NULL"
		if c.IDStrategy == "integer" {
			idCol = "id INTEGER PRIMARY KEY AUTOINCREMENT"
		}
		lines := []string{"  " + idCol}

		for _, f := range c.Fields {
			sqlCol := toSQLIdent(f.Name)
			if f.Type == "belongsTo" {
				if f.ForeignKey != "" {
					sqlCol = toSQLIdent(f.ForeignKey)
				}
				target, ok := colByLogical[f.Target]
				if !ok {
					return nil, fmt.Errorf("collection %s field %s: unknown target %q", c.Name, f.Name, f.Target)
				}
				targetTbl := toSQLIdent(target.Name)
				colType := "TEXT"
				if target.IDStrategy == "integer" {
					colType = "INTEGER"
				}
				parts := []string{quoteIdent(sqlCol), colType}
				if f.Required || !f.Nullable {
					parts = append(parts, "NOT NULL")
				}
				if f.Unique {
					parts = append(parts, "UNIQUE")
				}
				parts = append(parts, fmt.Sprintf("REFERENCES %s(id) ON DELETE %s", quoteIdent(targetTbl), sqlOnDelete(f.OnDelete)))
				lines = append(lines, "  "+strings.Join(parts, " "))
				fieldSQLByLogical[f.Name] = sqlCol
				continue
			}

			parts := []string{quoteIdent(sqlCol), sqliteType(f.Type)}
			if !f.Nullable {
				parts = append(parts, "NOT NULL")
			}
			if f.HasDefault {
				parts = append(parts, "DEFAULT "+sqliteLiteral(f.Default))
			}
			if f.Unique {
				parts = append(parts, "UNIQUE")
			}
			if f.Type == "boolean" {
				parts = append(parts, fmt.Sprintf("CHECK (%s IN (0,1))", quoteIdent(sqlCol)))
			}
			lines = append(lines, "  "+strings.Join(parts, " "))
			fieldSQLByLogical[f.Name] = sqlCol
		}

		if c.Timestamps {
			lines = append(lines, "  created_at TEXT NOT NULL", "  updated_at TEXT NOT NULL")
		}
		if c.Versioned {
			lines = append(lines, "  version INTEGER NOT NULL DEFAULT 1")
		}

		stmts = append(stmts, fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (\n%s\n);", quoteIdent(sqlTbl), strings.Join(lines, ",\n")))

		for _, ix := range c.Indexes {
			cols := make([]string, 0, len(ix.Fields))
			for _, lf := range ix.Fields {
				sc, ok := fieldSQLByLogical[lf]
				if !ok {
					return nil, fmt.Errorf("collection %s index: unknown field %q", c.Name, lf)
				}
				cols = append(cols, quoteIdent(sc))
			}
			h := sha256.Sum256([]byte(sqlTbl + ":" + strings.Join(ix.Fields, ",") + ":" + strconv.FormatBool(ix.Unique)))
			idxName := "entity_idx_" + hex.EncodeToString(h[:12])
			kind := "INDEX"
			if ix.Unique {
				kind = "UNIQUE INDEX"
			}
			indexStmts = append(indexStmts, fmt.Sprintf("CREATE %s IF NOT EXISTS %s ON %s (%s);",
				kind, quoteIdent(idxName), quoteIdent(sqlTbl), strings.Join(cols, ", ")))
		}
	}

	sort.Strings(indexStmts)
	stmts = append(stmts, indexStmts...)
	stmts = append(stmts, `CREATE TABLE IF NOT EXISTS "_entity_meta" (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  model_name TEXT NOT NULL,
  version INTEGER NOT NULL,
  fingerprint TEXT NOT NULL,
  model_json TEXT NOT NULL,
  applied_at TEXT NOT NULL
);`)
	return stmts, nil
}
