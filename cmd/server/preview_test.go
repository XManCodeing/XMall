package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/XManCodeing/XMall/internal/bootstrap/database/preview"
	"github.com/XManCodeing/XMall/internal/config"
	"github.com/XManCodeing/XMall/internal/platform/database/gormdb"
	"github.com/XManCodeing/XMall/internal/version"
)

func TestPreviewDispatchNeverFallsBackToStartup(t *testing.T) {
	for _, args := range [][]string{
		{"migrate"}, {"migrate", "apply"}, {"migrate", "preview", "typo"}, {"migrate", "preview", "--mode=worker"},
		{"migrate", "preview", "--format=xml"}, {"migrate", "preview", "--format=json", "--format=json"},
		{"migrate", "preview", "--confirm-file="}, {"migrate", "preview", "--confirm-file", "--format=json"},
		{"migrate", "preview", "--confirm-file=secret", "--confirm-file=secret2"}, {"migrate", "preview", "--unknown=secret"},
		{"migrat", "preview"}, {"--mode=worker", "migrate", "preview"}, {"--format=json"}, {"-mode", "typo"},
	} {
		var out, diag bytes.Buffer
		start, code := dispatchServer(args, &out, &diag, func() (*config.Config, error) {
			t.Fatal("argument error loaded configuration")
			return nil, nil
		})
		if start != nil || code != 1 || out.Len() != 0 || diag.Len() == 0 || strings.Contains(diag.String(), "secret") {
			t.Fatalf("args=%q start=%v exit=%d stdout=%q stderr=%q", args, start, code, out.String(), diag.String())
		}
	}
}

func TestNormalStartupArguments(t *testing.T) {
	for _, tc := range []struct {
		args       []string
		mode, file string
	}{
		{nil, "all", ""}, {[]string{"-mode", "api"}, "api", ""}, {[]string{"--mode=worker"}, "worker", ""},
		{[]string{"--confirm-file=old.json", "-mode=worker"}, "worker", "old.json"},
		{[]string{"-mode=all", "--confirm-file", "old.json"}, "all", "old.json"},
	} {
		start, code := dispatchServer(tc.args, io.Discard, io.Discard, func() (*config.Config, error) {
			t.Fatal("normal startup loaded config before StartupGuard")
			return nil, nil
		})
		if code != 0 || start == nil || start.mode != tc.mode || start.confirmFile != tc.file {
			t.Fatalf("%q: %+v, exit=%d", tc.args, start, code)
		}
	}
}

func TestPreviewCLIProtocolAndExitCodes(t *testing.T) {
	before := gormdb.DB
	for _, tc := range []struct {
		name    string
		confirm bool
		exit    int
		source  int64
	}{
		{"missing", false, 1, 0},
		{"upgrade", false, 0, 48},
		{"unsupported confirmation", true, 2, 48},
		{"complete", true, 0, 51},
		{"future", false, 2, 52},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "secret-name.sqlite")
			load := func() (*config.Config, error) {
				return &config.Config{Database: config.DatabaseConfig{Driver: "sqlite", DSN: path}}, nil
			}
			if tc.source != 0 {
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err := db.Exec(`CREATE TABLE schema_migrations(version BIGINT NOT NULL PRIMARY KEY, completed_at VARCHAR(40) NOT NULL)`); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`INSERT INTO schema_migrations VALUES(?, 'synthetic')`, tc.source); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"migrate", "preview", "--format=json"}
			if tc.confirm {
				args = append(args, "--confirm-file="+filepath.Join(dir, "secret-manifest.json"))
			}
			var out, diag bytes.Buffer
			start, code := dispatchServer(args, &out, &diag, load)
			if start != nil || code != tc.exit || gormdb.DB != before || strings.Contains(out.String()+diag.String(), "secret") || (diag.Len() != 0) != (code != 0) {
				t.Fatalf("start=%v exit=%d stdout=%q stderr=%q", start, code, out.String(), diag.String())
			}
			var r preview.Report
			if err := json.Unmarshal(out.Bytes(), &r); err != nil || r.Protocol != 1 || r.TargetSchema != 51 || r.TargetVersion != version.Version || r.SourceSchema != tc.source || r.Ready != (code == 0) || r.Blockers == nil || (len(r.Blockers) == 0) != r.Ready {
				t.Fatalf("report: %+v %v", r, err)
			}
			if tc.name == "missing" {
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
					t.Fatalf("missing database created artifacts %v %v", entries, err)
				}
			}
			if tc.name == "complete" {
				release := version.Release{TagName: version.Version, Preview: version.PreviewContract{Protocol: 1, SourceSchema: 51, TargetSchema: 51}}
				if err := release.CheckPreviewReport(out.Bytes()); err != nil {
					t.Fatalf("updater rejected CLI report: %v", err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(out.Bytes(), &fields); err != nil || len(fields) != 6 || string(fields["blockers"]) != "[]" {
					t.Fatalf("unexpected wire keys or null list: %s", out.Bytes())
				}
			}
			if tc.name == "future" {
				out.Reset()
				diag.Reset()
				if start, code := dispatchServer([]string{"migrate", "preview"}, &out, &diag, load); start != nil || code != 2 || !strings.Contains(out.String(), "换机修复版") || !strings.Contains(diag.String(), "schema_too_new") {
					t.Fatalf("text report: %s %s", out.String(), diag.String())
				}
			}
		})
	}
}

func TestStartupNeverCreatesMissingDatabaseDuringReplacement(t *testing.T) {
	for _, suffix := range []string{"", ".backup", ".backup.json"} {
		dir := t.TempDir()
		exec := filepath.Join(dir, "xmall")
		if suffix != "" {
			if err := os.WriteFile(exec+suffix, []byte("untrusted"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		r, err := preview.Check(t.Context(), "sqlite", filepath.Join(dir, "db", "xmall.db"), preview.Options{AllowInstall: noUpgradeArtifacts(exec)})
		if r.Ready != (suffix == "") || (err == nil) != r.Ready {
			t.Fatalf("artifact %q: %+v, %v", suffix, r, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "db")); !os.IsNotExist(err) {
			t.Fatalf("gate created a database directory: %v", err)
		}
		if suffix != "" {
			if got, err := os.ReadFile(exec + suffix); err != nil || string(got) != "untrusted" {
				t.Fatal("preflight modified update state")
			}
		}
	}
}

func TestPreviewConfigErrorIsRedacted(t *testing.T) {
	var out, diag bytes.Buffer
	start, code := dispatchServer([]string{"migrate", "preview", "--format=json"}, &out, &diag, func() (*config.Config, error) {
		return nil, errors.New("secret diagnostic")
	})
	var r preview.Report
	if start != nil || code != 1 || json.Unmarshal(out.Bytes(), &r) != nil || r.Ready || strings.Join(r.Blockers, "") != "config_invalid" || diag.Len() == 0 || strings.Contains(diag.String()+out.String(), "secret") {
		t.Fatalf("start=%v exit=%d stdout=%q stderr=%q", start, code, out.String(), diag.String())
	}
}
