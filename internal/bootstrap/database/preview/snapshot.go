package preview

import (
	"database/sql"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "github.com/glebarez/sqlite" // register the same sqlite driver as gormdb
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

var (
	errInstall = errors.New("database_missing")
	errRead    = errors.New("database_read_failed")
	errDSN     = errors.New("invalid_database_config")
)

// Do not call gormdb.InitDB: it writes WAL pragmas, installs a global pool and
// may create the database. All remote queries run inside a read-only transaction.
func openSnapshot(driver, dsn string) (*sql.DB, string, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, "", errDSN
	}
	switch strings.ToLower(strings.TrimSpace(driver)) {
	case "", "sqlite":
		uri, err := sqliteURI(dsn)
		if err != nil {
			return nil, "", err
		}
		db, err := sql.Open("sqlite", uri)
		if err != nil {
			return nil, "", errRead
		}
		return db, "sqlite", nil
	case "mysql":
		cfg, err := mysql.ParseDSN(dsn)
		if err != nil || cfg.DBName == "" {
			return nil, "", errDSN
		}
		// The driver turns arbitrary Params into SET statements on connect.
		cfg.Params = nil
		cfg.MultiStatements = false
		cfg.Logger = &mysql.NopLogger{}
		if err := cfg.Apply(mysql.Charset("utf8mb4", "utf8mb4_bin")); err != nil {
			return nil, "", errDSN
		}
		connector, err := mysql.NewConnector(cfg)
		if err != nil {
			return nil, "", errDSN
		}
		return sql.OpenDB(connector), "mysql", nil
	case "postgres", "postgresql":
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			return nil, "", errDSN
		}
		cfg.RuntimeParams["default_transaction_read_only"] = "on"
		return stdlib.OpenDB(*cfg), "postgres", nil
	default:
		return nil, "", errors.New("unsupported_database_driver")
	}
}

// Rebuild the URI from the filename. In particular, never forward user-supplied
// _pragma, _txlock, mode=rwc, cache or VFS instructions to the read connection.
func sqliteURI(dsn string) (string, error) {
	path, raw, _ := strings.Cut(dsn, "?")
	q, err := url.ParseQuery(raw)
	if err != nil || len(q["mode"]) > 1 || q.Has("vfs") || q.Has("nolock") || q.Has("immutable") {
		return "", errDSN
	}
	uri := strings.HasPrefix(path, "file:")
	if uri {
		path = strings.TrimPrefix(path, "file:")
		if strings.Contains(path, "#") || (strings.HasPrefix(path, "//") && !strings.HasPrefix(path, "///")) {
			return "", errDSN
		}
		path, err = url.PathUnescape(path)
		if err != nil {
			return "", errDSN
		}
	}
	mode := q.Get("mode")
	if path == ":memory:" || (uri && mode == "memory") {
		return "", errInstall
	}
	if path == "" || strings.ContainsRune(path, 0) || (mode != "" && mode != "rw" && mode != "rwc" && mode != "ro") {
		return "", errDSN
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", errDSN
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) && (mode == "" || mode == "rwc") {
		// Never classify a dangling link or orphaned journal as a clean install.
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
				return "", errRead
			}
		}
		return "", errInstall
	}
	if err != nil || !info.Mode().IsRegular() {
		return "", errRead
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", errRead
	}
	params := url.Values{"mode": {"ro"}, "_pragma": {"query_only(1)", "busy_timeout(5000)"}}
	// mode=ro alone can create -wal/-shm for a checkpointed WAL database.
	// Conversely, immutable=1 on a live WAL would silently miss committed rows.
	// Require a complete sidecar pair for a live reader; never rebuild it here.
	_, walErr := os.Stat(path + "-wal")
	_, shmErr := os.Stat(path + "-shm")
	switch {
	case errors.Is(walErr, os.ErrNotExist) && errors.Is(shmErr, os.ErrNotExist):
		// Keep normal read locks for rollback-journal files. Only a closed WAL
		// requires immutable mode to avoid creating sidecars on first SELECT.
		if info.Size() > 0 {
			f, err := os.Open(path)
			if err != nil {
				return "", errRead
			}
			var header [20]byte
			_, err = io.ReadFull(f, header[:])
			if closeErr := f.Close(); closeErr != nil || err != nil {
				return "", errRead
			}
			if header[18] == 2 || header[19] == 2 {
				params.Set("immutable", "1")
			}
		}
	case walErr != nil || shmErr != nil:
		return "", errRead
	}
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: params.Encode()}).String(), nil
}
