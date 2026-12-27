package migrationintegrationtest

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/XManCodeing/XMall/internal/bootstrap/database/migrations"
	"github.com/XManCodeing/XMall/internal/bootstrap/database/preview"
	runtime "github.com/XManCodeing/XMall/internal/modules/telegram/runtime/domain"
	"gorm.io/gorm"
)

func startupPreview(t *testing.T, db *gorm.DB) preview.Report {
	t.Helper()
	var path string
	if err := db.Raw(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path).Error; err != nil || path == "" {
		t.Fatalf("missing fixture path: %v", err)
	}
	report, err := preview.Check(t.Context(), "sqlite", path, preview.Options{})
	if err != nil || !report.Ready {
		t.Fatalf("startup preview failed: %v %v", report.Blockers, err)
	}
	return report
}

// The preflight and migration run on separate connections. Simulate a change
// between them and observe attempted DDL, not just SQLite's rolled-back state.
func TestStartupRecheckBeforeMarkerAndLedger(t *testing.T) {
	const ledger = `CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, completed_at VARCHAR(40) NOT NULL);
		INSERT INTO schema_migrations VALUES (49,'first'),(50,'last')`
	const legacy = `CREATE TABLE products (id INTEGER PRIMARY KEY, slug TEXT, title_json TEXT)`
	for _, tc := range []struct {
		name, initial, change string
	}{
		{"unknown schema", "", "CREATE TABLE unrelated (id INTEGER)"},
		{"legacy replaced with empty", legacy, "DROP TABLE products"},
		{"empty replaced with legacy", "", legacy},
		{"ledger disappeared", ledger, "DROP TABLE schema_migrations"},
		{"valid version changed", ledger, "DELETE FROM schema_migrations WHERE version = 50"},
		{"same head truncated history", ledger, "DELETE FROM schema_migrations WHERE version = 49"},
		{"future version", ledger, "INSERT INTO schema_migrations VALUES (52,'future')"},
		{"invalid completion", ledger, "UPDATE schema_migrations SET completed_at = ''"},
		{"marker failure", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openMigrationDB(t)
			apply := func(statement string) {
				t.Helper()
				if statement != "" {
					if err := db.Exec(statement).Error; err != nil {
						t.Fatal(err)
					}
				}
			}
			apply(tc.initial)
			report := startupPreview(t, db)
			apply(tc.change)
			var writes, marks int
			if err := db.Callback().Raw().Before("gorm:raw").Register("test:ledger_ddl", func(tx *gorm.DB) {
				if strings.Contains(tx.Statement.SQL.String(), "CREATE TABLE IF NOT EXISTS schema_migrations") {
					writes++
				}
			}); err != nil {
				t.Fatal(err)
			}
			fault := errors.New("marker unavailable")
			err := migrations.MigrateForStartup(report, func() error {
				marks++
				return fault
			})
			if err == nil || writes != 0 || (tc.change != "" && marks != 0) || (tc.change == "" && (marks != 1 || !errors.Is(err, fault))) {
				t.Fatalf("unexpected startup: marker=%d ledger DDL=%d err=%v", marks, writes, err)
			}
			if db.Migrator().HasTable(&runtime.DrainAttestation{}) {
				t.Fatal("migration ran after a failed guard")
			}
		})
	}
}

// TestDrainV51Replay starts from frozen, partial legacy schemas, including an
// unfinished exchange. Neither the exit ledger nor runtime ownership may change.
func TestDrainV51Replay(t *testing.T) {
	for _, version := range []int{48, 49, 50} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			db := openMigrationDB(t)
			for _, sql := range []string{
				"CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, completed_at VARCHAR(40) NOT NULL)",
				fmt.Sprintf("INSERT INTO schema_migrations VALUES (%d, 'original')", version),
				"CREATE TABLE telegram_recovery_tasks (id INTEGER PRIMARY KEY, kind TEXT, state TEXT, version INTEGER, snapshot_json TEXT)",
				"INSERT INTO telegram_recovery_tasks VALUES (13, 'bot_replace', 'fencing', 2, 'original-snapshot')",
				"CREATE TABLE telegram_bot_instances (id INTEGER PRIMARY KEY, version INTEGER, generation INTEGER, recovery_task_id INTEGER, enabled INTEGER)",
				"INSERT INTO telegram_bot_instances VALUES (1,3,5,13,1), (2,7,0,13,0)",
				"CREATE TABLE telegram_bot_generation_exits (bot_id INTEGER, generation INTEGER, version INTEGER, joined_at DATETIME, PRIMARY KEY(bot_id, generation))",
				"INSERT INTO telegram_bot_generation_exits VALUES (1,4,2,'2026-01-01 12:00:00'),(1,5,3,NULL)",
				"CREATE TABLE telegram_group_targets (id INTEGER PRIMARY KEY, name TEXT)",
				"INSERT INTO telegram_group_targets VALUES (8, 'legacy')",
			} {
				if err := db.Exec(sql).Error; err != nil {
					t.Fatal(err)
				}
			}
			if version >= 49 {
				for _, col := range []string{"target_kind TEXT NOT NULL DEFAULT 'group'", "obs_channel_visibility TEXT NOT NULL DEFAULT 'unknown'"} {
					if err := db.Exec("ALTER TABLE telegram_group_targets ADD COLUMN " + col).Error; err != nil {
						t.Fatal(err)
					}
				}
			}
			const originalSQL = `SELECT name || ':' || coalesce(sql, '') FROM sqlite_master WHERE tbl_name <> 'telegram_bot_drain_attestations' AND NOT (tbl_name='telegram_group_targets' AND ?=48) ORDER BY name`
			var before []string
			if err := db.Raw(originalSQL, version).Scan(&before).Error; err != nil {
				t.Fatal(err)
			}
			var ledger []string
			for attempt := range 2 {
				report := startupPreview(t, db)
				marks := 0
				err := migrations.MigrateForStartup(report, func() error {
					marks++
					return nil
				})
				if err != nil || marks != 1 {
					t.Fatalf("startup migration: marks=%d err=%v", marks, err)
				}
				var after, current []string
				if err := db.Raw(originalSQL, version).Scan(&after).Error; err != nil || !reflect.DeepEqual(before, after) {
					t.Fatalf("unrelated schema changed: %v %v", after, err)
				}
				if err := db.Raw("SELECT version || ':' || completed_at FROM schema_migrations ORDER BY version").Scan(&current).Error; err != nil || len(current) != 52-version || current[0] != fmt.Sprintf("%d:original", version) || (attempt > 0 && !reflect.DeepEqual(current, ledger)) {
					t.Fatalf("ledger %v: %v", current, err)
				}
				ledger = current
				var valid bool
				if err := db.Raw(`SELECT
					(SELECT max(version) FROM schema_migrations)=51 AND
					(SELECT count(*) FROM telegram_bot_drain_attestations)=0 AND
					(SELECT count(*) FROM telegram_bot_generation_exits)=2 AND
					EXISTS(SELECT 1 FROM telegram_bot_generation_exits WHERE bot_id=1 AND generation=4 AND version=2 AND joined_at='2026-01-01 12:00:00') AND
					EXISTS(SELECT 1 FROM telegram_bot_generation_exits WHERE bot_id=1 AND generation=5 AND version=3 AND joined_at IS NULL) AND
					EXISTS(SELECT 1 FROM telegram_recovery_tasks WHERE id=13 AND kind='bot_replace' AND state='fencing' AND version=2 AND snapshot_json='original-snapshot') AND
					EXISTS(SELECT 1 FROM telegram_bot_instances WHERE id=1 AND enabled=1 AND version=3 AND generation=5 AND recovery_task_id=13) AND
					EXISTS(SELECT 1 FROM telegram_bot_instances WHERE id=2 AND enabled=0 AND version=7 AND generation=0 AND recovery_task_id=13) AND
					EXISTS(SELECT 1 FROM telegram_group_targets WHERE id=8 AND name='legacy' AND target_kind='group' AND obs_channel_visibility='unknown')`).Scan(&valid).Error; err != nil || !valid {
					t.Fatalf("legacy data changed or proof fabricated: %v", err)
				}
			}
			columns := sqliteMigrationColumns(t, db, (runtime.DrainAttestation{}).TableName())
			if len(columns) != 12 || !db.Migrator().HasIndex(&runtime.DrainAttestation{}, "uidx_bot_drain_request") {
				t.Fatalf("unexpected v51 schema: %v", columns)
			}
			for _, name := range []string{"task_id", "bot_id", "config_version", "generation", "missing_ranges", "actor_id", "reason", "evidence_ref", "created_at", "task_version", "snapshot_ref", "request_key"} {
				if columns[name] == "" {
					t.Errorf("missing %s", name)
				}
			}
		})
	}
}
