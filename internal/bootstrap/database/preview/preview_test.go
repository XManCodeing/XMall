package preview

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/XManCodeing/XMall/internal/version"
)

const ledger = `CREATE TABLE schema_migrations(version BIGINT NOT NULL PRIMARY KEY, completed_at VARCHAR(40) NOT NULL);`

func fixture(t *testing.T, statements string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "旧库 with space.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA user_version=1;" + statements); err != nil {
		t.Fatal(err)
	}
	return path
}

func snapshot(t *testing.T, path string) map[string]string {
	t.Helper()
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[entry.Name()] = string(data)
	}
	return out
}

func TestReadOnlyRepairGate(t *testing.T) {
	const old = `CREATE TABLE products(id INTEGER PRIMARY KEY, slug TEXT, title_json TEXT); INSERT INTO products VALUES (1,'existing','{}');`
	const unfinished = `CREATE TABLE telegram_recovery_tasks(id INTEGER PRIMARY KEY, kind TEXT, state TEXT); INSERT INTO telegram_recovery_tasks VALUES(1,'bot','running');`
	for _, tc := range []struct {
		name, statements string
		source           int64
		blocker          string
	}{
		{"empty database", "", 0, ""},
		{"empty ledger", ledger, 0, ""},
		{"historical baseline", old, 0, ""},
		{"interrupted baseline", ledger + old, 0, ""},
		{"legacy recovery", unfinished, 0, ""},
		{"v1.5.0", ledger + `INSERT INTO schema_migrations VALUES(48,'historical');` + unfinished, 48, ""},
		{"v1.6.0", ledger + `INSERT INTO schema_migrations VALUES(49,'historical');`, 49, ""},
		{"v50", ledger + `INSERT INTO schema_migrations VALUES(48,'a'),(49,'b'),(50,'c');` + unfinished, 50, ""},
		{"completed", ledger + `INSERT INTO schema_migrations VALUES(51,'current');`, 51, ""},
		{"future", ledger + `INSERT INTO schema_migrations VALUES(53,'future');`, 53, "schema_too_new"},
		{"gap", ledger + `INSERT INTO schema_migrations VALUES(48,'a'),(50,'c');`, 50, "invalid_ledger"},
		{"zero", ledger + `INSERT INTO schema_migrations VALUES(0,'invalid');`, 0, "invalid_ledger"},
		{"negative", ledger + `INSERT INTO schema_migrations VALUES(-10,'invalid');`, 0, "invalid_ledger"},
		{"text", ledger + `INSERT INTO schema_migrations VALUES('secret-value','invalid');`, 0, "invalid_ledger"},
		{"duplicate", `CREATE TABLE schema_migrations(version BIGINT, completed_at TEXT); INSERT INTO schema_migrations VALUES(50,'a'),(50,'b');`, 50, "invalid_ledger"},
		{"missing primary key", `CREATE TABLE schema_migrations(version BIGINT, completed_at TEXT); INSERT INTO schema_migrations VALUES(50,'a');`, 50, "invalid_ledger"},
		{"wrong columns", `CREATE TABLE schema_migrations(broken INTEGER);` + old, 0, "invalid_ledger"},
		{"invalid completion column", `CREATE TABLE schema_migrations(version BIGINT PRIMARY KEY, completed_at INTEGER);`, 0, "invalid_ledger"},
		{"empty completion", ledger + `INSERT INTO schema_migrations VALUES(50,'');`, 50, "invalid_ledger"},
		{"legacy timestamp", `CREATE TABLE schema_migrations(version BIGINT PRIMARY KEY, completed_at TIMESTAMP NOT NULL); INSERT INTO schema_migrations VALUES(7,CURRENT_TIMESTAMP);`, 7, ""},
		{"case variant ledger", `CREATE TABLE SCHEMA_MIGRATIONS(version BIGINT, completed_at TEXT);` + old, 0, "invalid_ledger"},
		{"view ledger", `CREATE VIEW schema_migrations AS SELECT 51 AS version, 'ok' AS completed_at;`, 0, "invalid_ledger"},
		{"unrecognized", `CREATE TABLE unrelated(id INTEGER);`, 0, "unknown_schema"},
		{"lookalike", `CREATE TABLE products(id INTEGER, different TEXT);`, 0, "unknown_schema"},
		{"lookalike view", `CREATE VIEW products AS SELECT 1 AS id;`, 0, "unknown_schema"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := fixture(t, tc.statements)
			before := snapshot(t, path)
			for _, startup := range []bool{false, true} {
				r, err := Check(t.Context(), "sqlite", path, Options{AllowInstall: startup})
				if err != nil || r.Ready != (tc.blocker == "") || r.SourceSchema != tc.source || r.TargetSchema != 51 || r.Protocol != 1 || r.TargetVersion != version.Version || r.Blockers == nil || strings.Join(r.Blockers, ",") != tc.blocker {
					t.Fatalf("startup=%t report=%+v error=%v", startup, r, err)
				}
				if tc.name == "historical baseline" && !strings.Contains(r.Plan, "兼容基线") {
					t.Fatalf("existing data mistaken for a fresh install: %s", r.Plan)
				}
			}
			if !reflect.DeepEqual(before, snapshot(t, path)) {
				t.Fatal("read-only gate modified database, journal mode or sidecars")
			}
		})
	}
}

func TestPreviewExistingZeroLengthDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.sqlite")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, path)
	r, err := Check(t.Context(), "sqlite", path, Options{})
	if err != nil || !r.Ready || r.SourceSchema != 0 || !reflect.DeepEqual(before, snapshot(t, path)) {
		t.Fatalf("existing empty file: %+v %v", r, err)
	}
}

func TestSQLitePreviewDoesNotCreateOrRepairDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing.sqlite")
	for _, opts := range []Options{{}, {AllowInstall: true}} {
		r, err := Check(t.Context(), "", path, opts)
		if r.Ready != opts.AllowInstall || (err == nil) != opts.AllowInstall {
			t.Fatalf("first-install admission %+v: %+v %v", opts, r, err)
		}
		if entries := snapshot(t, path); len(entries) != 0 {
			t.Fatal("missing database or sidecar created")
		}
	}
	if err := os.WriteFile(path+"-wal", []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, err := Check(t.Context(), "sqlite", path, Options{AllowInstall: true}); err == nil || r.Ready {
		t.Fatal("orphaned WAL mistaken for first install")
	}
	bad := filepath.Join(dir, "secret-name.sqlite")
	if err := os.WriteFile(bad, bytes.Repeat([]byte("not sqlite"), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, path)
	for _, dsn := range []string{bad, dir, "file::memory:", "file:mem?mode=memory", "file:missing?mode=rw", "", "file:%00"} {
		r, err := Check(t.Context(), "sqlite", dsn, Options{})
		if err == nil || r.Ready || strings.Contains(fmt.Sprint(r, err), "secret-name") {
			t.Fatalf("fail closed and redact errors: %+v %v", r, err)
		}
	}
	if !reflect.DeepEqual(before, snapshot(t, path)) {
		t.Fatal("failed inspection modified files")
	}
}

func TestSQLitePreviewIgnoresWritablePragmasAndRejectsWrites(t *testing.T) {
	path := fixture(t, ledger)
	before := snapshot(t, path)
	uri := (&url.URL{Scheme: "file", Path: path}).String() + "?mode=rwc&_pragma=journal_mode(WAL)&_pragma=user_version(22)&_pragma=query_only(0)"
	db, _, err := openSnapshot("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "delete" {
		t.Fatalf("mode=%q: %v", mode, err)
	}
	if _, err := db.Exec("CREATE TABLE unexpected(id INTEGER)"); err == nil {
		t.Fatal("preview connection accepted DDL")
	}
	if !reflect.DeepEqual(before, snapshot(t, path)) {
		t.Fatal("DSN pragmas or writes escaped read-only boundary")
	}
}

func TestSQLitePreviewReadsCommittedWALWithoutCheckpointOrSidecarCreation(t *testing.T) {
	path := fixture(t, ledger)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("PRAGMA journal_mode=WAL; INSERT INTO schema_migrations VALUES(50,'committed');"); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, path)
	if _, ok := before[filepath.Base(path)+"-wal"]; !ok {
		t.Fatal("test needs a live WAL")
	}
	r, err := Check(t.Context(), "sqlite", path, Options{})
	if err != nil || !r.Ready || r.SourceSchema != 50 {
		t.Fatalf("missed WAL entry: %+v %v", r, err)
	}
	after := snapshot(t, path)
	for _, key := range []string{filepath.Base(path), filepath.Base(path) + "-wal"} {
		if before[key] != after[key] {
			t.Fatalf("unexpected write to %s", key)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before = snapshot(t, path)
	if r, err = Check(t.Context(), "sqlite", path, Options{}); err != nil || !r.Ready || r.SourceSchema != 50 {
		t.Fatalf("closed WAL: %+v %v", r, err)
	}
	if !reflect.DeepEqual(before, snapshot(t, path)) {
		t.Fatal("closed WAL acquired new sidecars")
	}
}

func TestConfirmationOnlyAppliesToPendingMigrations(t *testing.T) {
	for _, source := range []int{50, 51, 53} {
		path := fixture(t, ledger+fmt.Sprintf("INSERT INTO schema_migrations VALUES(%d,'synthetic');", source))
		for _, startup := range []bool{false, true} {
			r, err := Check(t.Context(), "sqlite", path, Options{ConfirmFile: filepath.Join(t.TempDir(), "no-longer-available"), AllowInstall: startup})
			if err != nil || r.Ready != (source == 51) || (source == 50 && strings.Join(r.Blockers, "") != "confirmation_not_applicable") || (source == 53 && strings.Join(r.Blockers, "") != "schema_too_new") {
				t.Fatalf("v%d startup=%t: %+v, %v", source, startup, r, err)
			}
		}
	}
}

func TestUnrecognizedManifestCannotOverrideGate(t *testing.T) {
	path := fixture(t, ledger+`INSERT INTO schema_migrations VALUES(49,'old');`)
	file := filepath.Join(t.TempDir(), "forged.json")
	if err := os.WriteFile(file, []byte(`{"target_schema":51,"token_control":"platform","ready":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := Check(t.Context(), "sqlite", path, Options{ConfirmFile: file})
	if err != nil || r.Ready || strings.Join(r.Blockers, "") != "confirmation_not_applicable" {
		t.Fatalf("unrecognized manifest accepted: %+v %v", r, err)
	}
}

func TestExecutionErrorsDoNotLeakConnectionDetails(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct{ driver, dsn string }{
		{"unsupported-secret", "secret"}, {"mysql", "secret"}, {"sqlite", fixture(t, ledger)},
	} {
		r, err := Check(ctx, tc.driver, tc.dsn, Options{})
		if err == nil || r.Ready || strings.Contains(fmt.Sprint(err, r), "secret") {
			t.Fatalf("expected a redacted execution error, got %+v %v", r, err)
		}
	}
}
