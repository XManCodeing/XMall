// Package preview checks the v51 repair baseline without initializing the app,
// opening its writable pool or running any migrations.
package preview

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/XManCodeing/XMall/internal/version"
)

const TargetSchema int64 = 51

// Report is protocol 1. The updater rejects extra JSON keys; Plan is only for
// the human-readable report. Neither errors nor arbitrary database values belong
// on the wire.
type Report struct {
	Protocol      int      `json:"protocol"`
	TargetVersion string   `json:"target_version"`
	TargetSchema  int64    `json:"target_schema"`
	SourceSchema  int64    `json:"source_schema"`
	Ready         bool     `json:"ready"`
	Blockers      []string `json:"blockers"`
	Plan          string   `json:"-"`

	// Local startup evidence only. A missing database and an empty one are
	// equivalent after InitDB, but an unversioned legacy schema is not.
	dialect        string
	legacyBaseline bool
	hasLedger      bool
	firstVersion   int64
}

type Options struct {
	ConfirmFile string
	// Only ordinary first startup, never a candidate preview or a replacement
	// binary with upgrade state, may initialize a missing SQLite database.
	AllowInstall bool
}

func newReport() Report {
	return Report{Protocol: 1, TargetVersion: version.Version, TargetSchema: TargetSchema, Blockers: []string{}}
}

// InvalidConfig provides a fail-closed protocol response when the configuration
// could not be decoded. Never copy the underlying parser message into a report.
func InvalidConfig() Report { return newReport().blocked("config_invalid") }

func (r Report) blocked(code string) Report {
	r.Ready = false
	r.Blockers = []string{code}
	return r
}

// Check is the shared startup and candidate gate. Only fixed diagnostic codes
// escape: driver errors may include the entire DSN, paths or server responses.
func Check(ctx context.Context, driver, dsn string, opts Options) (Report, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r := newReport()
	db, dialect, err := openSnapshot(driver, dsn)
	if err != nil {
		if err == errInstall && opts.AllowInstall && ctx.Err() == nil {
			r.dialect = "sqlite"
			r.Plan = "首次建库"
			return r.decide(opts), nil
		}
		return r.blocked(err.Error()), err
	}
	defer db.Close()
	var txOpts *sql.TxOptions
	if dialect != "sqlite" {
		txOpts = &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}
	}
	tx, err := db.BeginTx(ctx, txOpts)
	if err != nil {
		return r.blocked(errRead.Error()), errRead
	}
	defer tx.Rollback()
	if err := r.inspect(ctx, tx, dialect); err != nil || ctx.Err() != nil {
		return r.blocked(errRead.Error()), errRead
	}
	return r.decide(opts), nil
}

func (r Report) decide(opts Options) Report {
	if len(r.Blockers) != 0 {
		return r
	}
	// v51 has no confirmation-consuming step. Reject an attempt to apply any
	// manifest to a pending migration. A completed target must not even stat
	// the inherited path (it may have expired or disappeared after restart).
	if r.SourceSchema < TargetSchema && opts.ConfirmFile != "" {
		return r.blocked("confirmation_not_applicable")
	}
	r.Ready = true
	return r
}

// Both the read-only preview transaction and the connection holding the
// migration lock can inspect the same schema without borrowing a second one.
type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// RecheckLocked is for the in-process startup report only, never a client or
// deserialized CLI report. Re-evaluate before touching the ledger or update state.
func (r Report) RecheckLocked(ctx context.Context, conn queryer, dialect string) error {
	current := newReport()
	if conn == nil || dialect == "" || r.dialect != dialect || !r.Ready || len(r.Blockers) != 0 || r.Protocol != current.Protocol ||
		r.TargetSchema != current.TargetSchema || r.TargetVersion != current.TargetVersion {
		return errors.New("invalid startup migration preview")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := current.inspect(ctx, conn, dialect); err != nil || ctx.Err() != nil {
		return errRead
	}
	if len(current.Blockers) != 0 {
		return errors.New(current.Blockers[0])
	}
	if current.SourceSchema != r.SourceSchema || current.firstVersion != r.firstVersion ||
		current.legacyBaseline != r.legacyBaseline || current.hasLedger != r.hasLedger {
		return errors.New("database schema changed since startup preview; run preview again")
	}
	return nil
}

// Only inspect the catalog and the version ledger. Recovery tasks, credentials
// and merchant state have no bearing on admission to the repair release.
func (r *Report) inspect(ctx context.Context, tx queryer, dialect string) error {
	r.dialect = dialect
	catalog := map[string]string{
		"sqlite": `SELECT name, type = 'table' AND upper(sql) NOT LIKE 'CREATE VIRTUAL TABLE%'
			FROM main.sqlite_schema WHERE type IN ('table','view') AND name NOT GLOB 'sqlite_*'`,
		"mysql": `SELECT table_name, table_type = 'BASE TABLE' FROM information_schema.tables
			WHERE table_schema = DATABASE()`,
		"postgres": `SELECT c.relname, c.relkind IN ('r', 'p') FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = current_schema() AND c.relkind IN ('r','p','v','m','f')`,
	}
	rows, err := tx.QueryContext(ctx, catalog[dialect])
	if err != nil {
		return err
	}
	defer rows.Close()
	tables := make(map[string]bool)
	for rows.Next() {
		var name string
		var base bool
		if err := rows.Scan(&name, &base); err != nil {
			return err
		}
		// SQLite and some MySQL installs resolve differently cased names
		// to the same table; never mistake an ambiguous ledger for no ledger.
		if name != "schema_migrations" && strings.EqualFold(name, "schema_migrations") {
			*r = r.blocked("invalid_ledger")
			return nil
		}
		tables[name] = base
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if dialect == "postgres" {
		// A later search_path entry can hold the old ledger even if the
		// first schema is empty. CREATE TABLE in that case would shadow it.
		var ambiguous bool
		if err := tx.QueryRowContext(ctx, `SELECT current_schema() IS NULL OR
			(EXISTS (SELECT 1 FROM pg_catalog.pg_class c
			 JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			 WHERE n.nspname <> current_schema() AND n.nspname = ANY(current_schemas(false))
			 AND c.relname IN ('schema_migrations', 'products', 'orders', 'telegram_bot_instances')
			 AND pg_catalog.pg_table_is_visible(c.oid)))`).Scan(&ambiguous); err != nil {
			return err
		}
		if ambiguous {
			*r = r.blocked("unknown_schema")
			return nil
		}
	}
	if base, exists := tables["schema_migrations"]; exists {
		r.hasLedger = true
		delete(tables, "schema_migrations")
		if !base {
			*r = r.blocked("invalid_ledger")
			return nil
		}
		if err := r.readLedger(ctx, tx, dialect); err != nil || len(r.Blockers) != 0 {
			return err
		}
	}
	switch {
	case r.SourceSchema == TargetSchema:
		r.Plan = "已完成，无需迁移"
	case r.SourceSchema > 0:
		r.Plan = "按版本逐步升级到换机修复版"
	case len(tables) == 0:
		r.Plan = "空库初始化"
	default:
		known, err := knownBaseline(ctx, tx, tables)
		if err != nil {
			return err
		}
		if !known {
			*r = r.blocked("unknown_schema")
			return nil
		}
		r.legacyBaseline = true
		r.Plan = "保留旧库数据，执行兼容基线"
	}
	return nil
}

// The baseline may have recorded any first version. Every later row must be
// contiguous. Inspect newest first so even a blocked report identifies the
// actual source. No valid ledger can have more rows than the target version.
func (r *Report) readLedger(ctx context.Context, tx queryer, dialect string) error {
	rows, err := tx.QueryContext(ctx, "SELECT * FROM schema_migrations LIMIT 0")
	if err != nil {
		return err
	}
	cols, err := rows.ColumnTypes()
	if closeErr := rows.Close(); closeErr != nil || err != nil {
		return errRead
	}
	var hasVersion, hasCompleted bool
	for _, col := range cols {
		switch col.Name() {
		case "version":
			switch strings.ToUpper(col.DatabaseTypeName()) {
			case "INTEGER", "BIGINT", "INT", "INT8", "INT4":
				hasVersion = true
			}
		case "completed_at":
			// Initial ledgers used timestamps; current ones store RFC3339
			// text. Narrow numeric or binary lookalikes cannot record a step.
			typ := strings.ToUpper(col.DatabaseTypeName())
			hasCompleted = typ == "TEXT" || typ == "DATETIME" || strings.HasPrefix(typ, "VARCHAR") || strings.HasPrefix(typ, "TIMESTAMP")
		}
	}
	if !hasVersion || !hasCompleted {
		*r = r.blocked("invalid_ledger")
		return nil
	}
	rows, err = tx.QueryContext(ctx, "SELECT version, completed_at FROM schema_migrations ORDER BY version DESC")
	if err != nil {
		return err
	}
	defer rows.Close()
	var last int64
	for rows.Next() {
		var v int64
		var completed string
		if err := rows.Scan(&v, &completed); err != nil || v < 1 || (last != 0 && v != last-1) {
			*r = r.blocked("invalid_ledger")
			return nil
		}
		if last == 0 {
			r.SourceSchema = v
			if v > TargetSchema {
				*r = r.blocked("schema_too_new")
				return nil
			}
		}
		if strings.TrimSpace(completed) == "" {
			*r = r.blocked("invalid_ledger")
			return nil
		}
		last = v
	}
	if err := rows.Err(); err != nil {
		return err
	}
	r.firstVersion = last
	// A ledger with no unique version key may look contiguous right now but
	// cannot enforce the runner's append-once invariant after a restart.
	primaryKey := map[string]string{
		"sqlite": `SELECT COUNT(*) = 1 AND MIN(name) = 'version'
			FROM pragma_table_info('schema_migrations') WHERE pk > 0`,
		"mysql": `SELECT COUNT(*) = 1 AND MIN(column_name) = 'version'
			FROM information_schema.key_column_usage WHERE table_schema = DATABASE()
			AND table_name = 'schema_migrations' AND constraint_name = 'PRIMARY'`,
		"postgres": `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_index i
			JOIN pg_catalog.pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
			WHERE i.indrelid = 'schema_migrations'::regclass AND i.indisprimary AND i.indnatts = 1 AND a.attname = 'version')`,
	}
	var valid bool
	if err := tx.QueryRowContext(ctx, primaryKey[dialect]).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		*r = r.blocked("invalid_ledger")
	}
	return nil
}

// Unversioned databases run the current compatibility baseline, not the
// historical incremental steps. Match stable column signatures, never just
// arbitrary table names. The SQL identifiers below are compile-time constants.
func knownBaseline(ctx context.Context, tx queryer, tables map[string]bool) (bool, error) {
	anchors := map[string][]string{
		"products":                          {"id", "slug", "title_json"},
		"orders":                            {"id", "order_no", "status"},
		"admins":                            {"id", "username", "password_hash"},
		"users":                             {"id", "email", "password_hash"},
		"telegram_bot_instances":            {"id", "telegram_id", "token_cipher"},
		"telegram_recovery_tasks":           {"id", "kind", "state"},
		"telegram_group_targets":            {"id", "telegram_chat_id", "bot_instance_id"},
		"telegram_support_topic_operations": {"id", "bot_id", "session_id", "route_version"},
	}
	known := false
	for name, signature := range anchors {
		base, exists := tables[name]
		if !exists {
			continue
		}
		if !base {
			return false, nil
		}
		rows, err := tx.QueryContext(ctx, "SELECT * FROM "+name+" LIMIT 0")
		if err != nil {
			return false, err
		}
		columns, err := rows.Columns()
		if closeErr := rows.Close(); closeErr != nil || err != nil {
			return false, errRead
		}
		for _, column := range signature {
			if !slices.Contains(columns, column) {
				return false, nil
			}
		}
		known = true
	}
	return known, nil
}
