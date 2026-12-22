package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

// Collection SQL table names (projected from entity/control-plane.entity.json).
const (
	Users            = "users"
	Workspaces       = "workspaces"
	Members          = "members"
	Projects         = "projects"
	Ledger           = "ledger"
	Payments         = "payments"
	Inbox            = "inbox"
	Cells            = "cells"
	Usage            = "usage"
	Audit            = "audit"
	Invites          = "invites"
	Applications     = "applications"
	Identities       = "identities"
	OIDCClients      = "oidc_clients"
	LoginLinks       = "login_links"
	ForgeEvents      = "forge_events"
	ForgeBindings    = "forge_bindings"
	DeliveryRuns     = "delivery_runs"
	Signals          = "signals"
	ContextProviders = "context_providers"
)

// ErrNotFound is returned when a requested record does not exist.
var ErrNotFound = sql.ErrNoRows

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Store is the Entity v3 SQLite store for buildytech/control-plane.
type Store struct {
	db     *sql.DB
	tx     *sql.Tx
	entity *LoadedEntity
}

// Open opens (or creates) the SQLite database at dbPath and applies the Entity v3 DDL.
func Open(dbPath string) (*Store, error) {
	if dbPath == "" {
		return nil, errors.New("store: empty db path")
	}
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
			return nil, fmt.Errorf("store mkdir: %w", err)
		}
	}
	le, err := LoadEmbeddedEntity()
	if err != nil {
		return nil, fmt.Errorf("load entity model: %w", err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	s := &Store{db: db, entity: le}
	if err := s.init(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) init() error {
	ctx := context.Background()
	for _, p := range []string{
		"PRAGMA foreign_keys = ON;",
		"PRAGMA journal_mode = WAL;",
		"PRAGMA busy_timeout = 5000;",
	} {
		if _, err := s.db.ExecContext(ctx, p); err != nil {
			return fmt.Errorf("sqlite pragma %q: %w", p, err)
		}
	}
	stmts, err := s.entity.ProjectSQLiteDDL()
	if err != nil {
		return fmt.Errorf("project entity ddl: %w", err)
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("apply entity ddl: %w; sql=%s", err, stmt)
		}
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO "_entity_meta" (id, model_name, version, fingerprint, model_json, applied_at) VALUES (1, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET model_name=excluded.model_name, version=excluded.version, fingerprint=excluded.fingerprint, model_json=excluded.model_json, applied_at=excluded.applied_at`,
		s.entity.Model.Name, s.entity.Model.Version, s.entity.Fingerprint, string(s.entity.RawJSON), NowString(),
	)
	return err
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Entity returns the loaded Entity v3 schema metadata.
func (s *Store) Entity() *LoadedEntity { return s.entity }

// DB returns the underlying *sql.DB handle.
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) q() sqlExecer {
	if s.tx != nil {
		return s.tx
	}
	return s.db
}

// RunInTransaction executes fn inside a SQLite transaction.
func (s *Store) RunInTransaction(fn func(tx *Store) error) error {
	if s.tx != nil {
		return fn(s)
	}
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	txStore := &Store{db: s.db, tx: tx, entity: s.entity}
	if err := fn(txStore); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Record represents a row in an Entity v3 collection.
type Record struct {
	ID         string
	Collection string
	isNew      bool
	data       map[string]any
}

// NewRecord initializes a new unsaved record with defaults from the Entity v3 model.
func (s *Store) NewRecord(collection string) *Record {
	data := make(map[string]any)
	if tm, ok := s.entity.Tables[collection]; ok {
		for _, cm := range tm.columns {
			if cm.hasDefault {
				data[cm.sqlName] = cm.defaultVal
			}
		}
	}
	return &Record{
		Collection: collection,
		isNew:      true,
		data:       data,
	}
}

// Set assigns a field value on the record.
func (r *Record) Set(field string, value any) {
	if r.data == nil {
		r.data = make(map[string]any)
	}
	switch field {
	case "id":
		r.ID = fmt.Sprint(value)
	case "created":
		r.data["created_at"] = value
	case "updated":
		r.data["updated_at"] = value
	default:
		r.data[field] = value
	}
}

// Email returns the user's email address.
func (r *Record) Email() string { return r.GetString("email") }

// SetEmail sets the user's normalized email address.
func (r *Record) SetEmail(email string) {
	r.Set("email", strings.ToLower(strings.TrimSpace(email)))
}

// SetPassword hashes password with bcrypt and stores it in password_hash.
func (r *Record) SetPassword(password string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	r.Set("password_hash", string(hash))
	return nil
}

// ValidatePassword checks a plaintext password against password_hash.
func (r *Record) ValidatePassword(password string) bool {
	hash := r.GetString("password_hash")
	if hash == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// Get returns the raw value of a field.
func (r *Record) Get(field string) any {
	if r == nil {
		return nil
	}
	switch field {
	case "id":
		return r.ID
	case "created":
		return r.data["created_at"]
	case "updated":
		return r.data["updated_at"]
	default:
		return r.data[field]
	}
}

// GetString returns the field value as a string.
func (r *Record) GetString(field string) string {
	v := r.Get(field)
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case time.Time:
		if x.IsZero() {
			return ""
		}
		return x.UTC().Format(time.RFC3339)
	default:
		return fmt.Sprint(x)
	}
}

// GetInt returns the field value as an int.
func (r *Record) GetInt(field string) int {
	return int(r.GetInt64(field))
}

// GetInt64 returns the field value as an int64.
func (r *Record) GetInt64(field string) int64 {
	v := r.Get(field)
	if v == nil {
		return 0
	}
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	default:
		n, _ := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(x)), 10, 64)
		return n
	}
}

// GetFloat returns the field value as a float64.
func (r *Record) GetFloat(field string) float64 {
	v := r.Get(field)
	if v == nil {
		return 0
	}
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f
	default:
		f, _ := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(x)), 64)
		return f
	}
}

// GetBool returns the field value as a bool.
func (r *Record) GetBool(field string) bool {
	v := r.Get(field)
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case int64:
		return x != 0
	case int:
		return x != 0
	case float64:
		return x != 0
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		return s == "1" || s == "true" || s == "yes"
	default:
		return false
	}
}

// UnmarshalJSONField unmarshals a JSON-encoded field into dst.
func (r *Record) UnmarshalJSONField(field string, dst any) error {
	s := strings.TrimSpace(r.GetString(field))
	if s == "" {
		return nil
	}
	return json.Unmarshal([]byte(s), dst)
}

// GetTime returns a timestamp field parsed as UTC time.Time (zero if empty or invalid).
func (r *Record) GetTime(field string) time.Time {
	v := r.Get(field)
	if v == nil {
		return time.Time{}
	}
	if t, ok := v.(time.Time); ok {
		return t.UTC()
	}
	s := strings.TrimSpace(r.GetString(field))
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999Z", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func coerceForSQLite(cm colMeta, v any) any {
	if v == nil {
		if cm.nullable {
			return nil
		}
		if cm.hasDefault {
			v = cm.defaultVal
		}
	}
	switch cm.fieldType {
	case "boolean":
		switch x := v.(type) {
		case bool:
			if x {
				return int64(1)
			}
			return int64(0)
		case int:
			if x != 0 {
				return int64(1)
			}
			return int64(0)
		case int64:
			if x != 0 {
				return int64(1)
			}
			return int64(0)
		default:
			return int64(0)
		}
	case "integer", "money":
		switch x := v.(type) {
		case int:
			return int64(x)
		case int64:
			return x
		case int32:
			return int64(x)
		case float64:
			return int64(x)
		case string:
			n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
			return n
		default:
			return int64(0)
		}
	case "decimal":
		switch x := v.(type) {
		case float64:
			return strconv.FormatFloat(x, 'f', 6, 64)
		case string:
			if strings.TrimSpace(x) == "" {
				return "0.000000"
			}
			return x
		default:
			return fmt.Sprint(x)
		}
	case "timestamp", "datetime", "date":
		switch x := v.(type) {
		case nil:
			return nil
		case time.Time:
			if x.IsZero() {
				if cm.nullable {
					return nil
				}
				return ""
			}
			return x.UTC().Format(time.RFC3339)
		case string:
			if strings.TrimSpace(x) == "" && cm.nullable {
				return nil
			}
			return x
		default:
			return fmt.Sprint(x)
		}
	case "json":
		switch x := v.(type) {
		case nil:
			return "{}"
		case string:
			if strings.TrimSpace(x) == "" {
				return "{}"
			}
			return x
		case []byte:
			if len(x) == 0 {
				return "{}"
			}
			return string(x)
		default:
			b, err := json.Marshal(x)
			if err != nil {
				return "{}"
			}
			return string(b)
		}
	default:
		if v == nil {
			if cm.nullable {
				return nil
			}
			return ""
		}
		s := fmt.Sprint(v)
		if s == "" && cm.nullable {
			return nil
		}
		return s
	}
}

// Save inserts a new record or updates an existing record in SQLite.
func (s *Store) Save(r *Record) error {
	tm, ok := s.entity.Tables[r.Collection]
	if !ok {
		return fmt.Errorf("store: unknown collection %q", r.Collection)
	}
	now := NowString()
	if r.isNew {
		if r.ID == "" {
			r.ID = NewULID()
		}
		if r.GetString("created_at") == "" {
			r.Set("created_at", now)
		}
		r.Set("updated_at", now)

		cols := make([]string, 0, len(tm.columns)+3)
		placeholders := make([]string, 0, len(tm.columns)+3)
		args := make([]any, 0, len(tm.columns)+3)

		cols = append(cols, "id")
		placeholders = append(placeholders, "?")
		args = append(args, r.ID)

		for _, cm := range tm.columns {
			cols = append(cols, quoteIdent(cm.sqlName))
			placeholders = append(placeholders, "?")
			val := coerceForSQLite(cm, r.data[cm.sqlName])
			if cm.fieldType == "json" {
				r.data[cm.sqlName] = val
			}
			args = append(args, val)
		}
		if tm.timestamps {
			cols = append(cols, "created_at", "updated_at")
			placeholders = append(placeholders, "?", "?")
			args = append(args, r.GetString("created_at"), now)
		}

		q := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)",
			quoteIdent(tm.sqlTable), strings.Join(cols, ", "), strings.Join(placeholders, ", "))
		if _, err := s.q().ExecContext(context.Background(), q, args...); err != nil {
			return err
		}
		r.isNew = false
		return nil
	}

	r.Set("updated_at", now)
	sets := make([]string, 0, len(tm.columns)+1)
	args := make([]any, 0, len(tm.columns)+2)
	for _, cm := range tm.columns {
		sets = append(sets, quoteIdent(cm.sqlName)+" = ?")
		val := coerceForSQLite(cm, r.data[cm.sqlName])
		if cm.fieldType == "json" {
			r.data[cm.sqlName] = val
		}
		args = append(args, val)
	}
	if tm.timestamps {
		sets = append(sets, "updated_at = ?")
		args = append(args, now)
	}
	args = append(args, r.ID)
	q := fmt.Sprintf("UPDATE %s SET %s WHERE id = ?", quoteIdent(tm.sqlTable), strings.Join(sets, ", "))
	_, err := s.q().ExecContext(context.Background(), q, args...)
	return err
}

// Delete removes a record by ID.
func (s *Store) Delete(r *Record) error {
	tm, ok := s.entity.Tables[r.Collection]
	if !ok {
		return fmt.Errorf("store: unknown collection %q", r.Collection)
	}
	q := fmt.Sprintf("DELETE FROM %s WHERE id = ?", quoteIdent(tm.sqlTable))
	_, err := s.q().ExecContext(context.Background(), q, r.ID)
	return err
}

func (s *Store) scanRows(tm *tableMeta, rows *sql.Rows) ([]*Record, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []*Record
	for rows.Next() {
		raw := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		rec := &Record{
			Collection: tm.sqlTable,
			isNew:      false,
			data:       make(map[string]any, len(cols)),
		}
		for i, col := range cols {
			val := raw[i]
			if b, ok := val.([]byte); ok {
				val = string(b)
			}
			if col == "id" {
				rec.ID = fmt.Sprint(val)
				continue
			}
			if cm, ok := tm.colBySQL[col]; ok && cm.fieldType == "boolean" {
				if n, ok := val.(int64); ok {
					val = n != 0
				}
			}
			rec.data[col] = val
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// FindByID fetches a single record by primary key ID.
func (s *Store) FindByID(collection, id string) (*Record, error) {
	return s.FindFirst(collection, "id = ?", id)
}

// FindUserByEmail fetches a user by email (case-insensitive).
func (s *Store) FindUserByEmail(email string) (*Record, error) {
	return s.FindFirst(Users, "LOWER(email) = LOWER(?)", strings.TrimSpace(email))
}

// FindFirst returns the first record matching the parameterized SQL WHERE clause.
func (s *Store) FindFirst(collection, where string, args ...any) (*Record, error) {
	recs, err := s.FindMany(collection, where, "", 1, 0, args...)
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, ErrNotFound
	}
	return recs[0], nil
}

// FindMany returns records matching the parameterized SQL WHERE clause.
func (s *Store) FindMany(collection, where, orderBy string, limit, offset int, args ...any) ([]*Record, error) {
	tm, ok := s.entity.Tables[collection]
	if !ok {
		return nil, fmt.Errorf("store: unknown collection %q", collection)
	}
	var b strings.Builder
	b.WriteString("SELECT * FROM ")
	b.WriteString(quoteIdent(tm.sqlTable))
	if strings.TrimSpace(where) != "" {
		b.WriteString(" WHERE ")
		b.WriteString(where)
	}
	if strings.TrimSpace(orderBy) != "" {
		b.WriteString(" ORDER BY ")
		b.WriteString(orderBy)
	}
	if limit > 0 {
		b.WriteString(" LIMIT ")
		b.WriteString(strconv.Itoa(limit))
	}
	if offset > 0 {
		b.WriteString(" OFFSET ")
		b.WriteString(strconv.Itoa(offset))
	}
	rows, err := s.q().QueryContext(context.Background(), b.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanRows(tm, rows)
}

// Count returns the number of rows matching the parameterized SQL WHERE clause.
func (s *Store) Count(collection, where string, args ...any) (int64, error) {
	tm, ok := s.entity.Tables[collection]
	if !ok {
		return 0, fmt.Errorf("store: unknown collection %q", collection)
	}
	var b strings.Builder
	b.WriteString("SELECT COUNT(*) FROM ")
	b.WriteString(quoteIdent(tm.sqlTable))
	if strings.TrimSpace(where) != "" {
		b.WriteString(" WHERE ")
		b.WriteString(where)
	}
	var n int64
	err := s.q().QueryRowContext(context.Background(), b.String(), args...).Scan(&n)
	return n, err
}

// UpsertSuperuser creates or updates an operator superuser account from environment variables.
func (s *Store) UpsertSuperuser(email, password string) error {
	if email == "" || password == "" {
		return nil
	}
	rec, err := s.FindUserByEmail(email)
	if err != nil {
		rec = s.NewRecord(Users)
		rec.SetEmail(email)
		rec.Set("name", "Operator")
	}
	rec.Set("is_superuser", true)
	if err := rec.SetPassword(password); err != nil {
		return err
	}
	return s.Save(rec)
}

// AuditLog appends an audit entry (never message bodies, keys, or passwords).
func AuditLog(s *Store, workspaceID, actor, action, detail string) {
	if s == nil {
		return
	}
	r := s.NewRecord(Audit)
	r.Set("workspace_id", workspaceID)
	r.Set("actor", actor)
	r.Set("action", action)
	r.Set("detail", detail)
	_ = s.Save(r)
}

// Now returns the current UTC time.
func Now() time.Time { return time.Now().UTC() }

// NowString returns the current UTC time formatted as RFC3339.
func NowString() string { return time.Now().UTC().Format(time.RFC3339) }

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewULID generates a Crockford Base32 ULID string matching Entity v3 idStrategy "ulid".
func NewULID() string {
	ms := uint64(time.Now().UTC().UnixMilli())
	var rnd [10]byte
	_, _ = rand.Read(rnd[:])
	var out [26]byte
	out[0] = crockford[(ms>>45)&31]
	out[1] = crockford[(ms>>40)&31]
	out[2] = crockford[(ms>>35)&31]
	out[3] = crockford[(ms>>30)&31]
	out[4] = crockford[(ms>>25)&31]
	out[5] = crockford[(ms>>20)&31]
	out[6] = crockford[(ms>>15)&31]
	out[7] = crockford[(ms>>10)&31]
	out[8] = crockford[(ms>>5)&31]
	out[9] = crockford[ms&31]
	out[10] = crockford[(rnd[0]>>3)&31]
	out[11] = crockford[((rnd[0]&7)<<2)|(rnd[1]>>6)]
	out[12] = crockford[(rnd[1]>>1)&31]
	out[13] = crockford[((rnd[1]&1)<<4)|(rnd[2]>>4)]
	out[14] = crockford[((rnd[2]&15)<<1)|(rnd[3]>>7)]
	out[15] = crockford[(rnd[3]>>2)&31]
	out[16] = crockford[((rnd[3]&3)<<3)|(rnd[4]>>5)]
	out[17] = crockford[rnd[4]&31]
	out[18] = crockford[(rnd[5]>>3)&31]
	out[19] = crockford[((rnd[5]&7)<<2)|(rnd[6]>>6)]
	out[20] = crockford[(rnd[6]>>1)&31]
	out[21] = crockford[((rnd[6]&1)<<4)|(rnd[7]>>4)]
	out[22] = crockford[((rnd[7]&15)<<1)|(rnd[8]>>7)]
	out[23] = crockford[(rnd[8]>>2)&31]
	out[24] = crockford[((rnd[8]&3)<<3)|(rnd[9]>>5)]
	out[25] = crockford[rnd[9]&31]
	return string(out[:])
}
